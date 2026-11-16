package client

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Tests for the quarantine store (PLUGIN-52). Every test name starts with
// TestQuarantineStore so the task's proof, -run "^TestQuarantineStore", selects
// exactly this file.

const (
	qSenderA = "bus-a.alice"
	qSenderB = "bus-a.bob"
)

func qID(n int) string { return fmt.Sprintf("bus-a-%d", n) }

func newTestQuarantine(t *testing.T, lim QuarantineLimits) (*Store, *QuarantineStore) {
	t.Helper()
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return s, s.Quarantine(lim)
}

// qPutAt stores one body and stamps it with a chosen receive time, so the
// oldest-first order is decided by the test rather than by clock resolution.
func qPutAt(t *testing.T, q *QuarantineStore, sender, id string, body []byte, at time.Time) QuarantinePutResult {
	t.Helper()
	q.now = func() time.Time { return at }
	res, err := q.Put(sender, id, body)
	if err != nil {
		t.Fatalf("Put(%s, %s): %v", sender, id, err)
	}
	return res
}

func qMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat %s: %v", path, err)
	}
	return fi.Mode()
}

func qHasWarning(s *Store, substr string) bool {
	for _, w := range s.Warnings() {
		if strings.Contains(w, substr) {
			return true
		}
	}
	return false
}

func TestQuarantineStorePutListRoundTripAndModes(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{})
	t0 := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	res := qPutAt(t, q, qSenderA, qID(2), []byte("second"), t0.Add(time.Minute))
	if !res.Stored || res.Duplicate || len(res.Pruned) != 0 {
		t.Fatalf("first Put result = %+v, want Stored only", res)
	}
	qPutAt(t, q, qSenderA, qID(1), []byte("first"), t0)

	root := filepath.Join(s.Dir(), QuarantineDirName)
	if m := qMode(t, root); !m.IsDir() || m.Perm() != 0o700 {
		t.Fatalf("quarantine dir mode = %v, want dir 0700", m)
	}
	if m := qMode(t, filepath.Join(root, qSenderA)); !m.IsDir() || m.Perm() != 0o700 {
		t.Fatalf("sender dir mode = %v, want dir 0700", m)
	}
	if m := qMode(t, filepath.Join(root, qSenderA, qID(1)+quarantineFileSuffix)); !m.IsRegular() || m.Perm() != 0o600 {
		t.Fatalf("message file mode = %v, want regular 0600", m)
	}

	got, err := q.List(qSenderA)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 2 || got[0].MessageID != qID(1) || got[1].MessageID != qID(2) {
		t.Fatalf("List order = %+v, want oldest first [%s %s]", got, qID(1), qID(2))
	}
	if string(got[0].Body) != "first" || got[0].Sender != qSenderA || !got[0].ReceivedAt.Equal(t0) {
		t.Fatalf("List[0] = %+v", got[0])
	}
	if other, err := q.List(qSenderB); err != nil || len(other) != 0 {
		t.Fatalf("List(other sender) = %v, %v; want empty", other, err)
	}
	// No temp files remain after a successful write.
	if m, _ := filepath.Glob(filepath.Join(root, qSenderA, "*.tmp-*")); len(m) != 0 {
		t.Fatalf("temp files left behind: %v", m)
	}
}

func TestQuarantineStoreRejectsInvalidIDs(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{})
	cases := []struct{ sender, id string }{
		{"alice", qID(1)},             // not fully qualified (invariant 2)
		{"..", qID(1)},                // traversal
		{"bus-a.alice/x", qID(1)},     // separator
		{" bus-a.alice", qID(1)},      // padded
		{"", qID(1)},                  // empty
		{qSenderA, "bus-a-007"},       // second spelling of seq 7
		{qSenderA, "bus-a-0"},         // seq 0 never allocated
		{qSenderA, "../bus-a-1"},      // traversal
		{qSenderA, "bus-a-1/../../x"}, // traversal
		{qSenderA, ""},
	}
	for _, c := range cases {
		if _, err := q.Put(c.sender, c.id, []byte("x")); err == nil {
			t.Errorf("Put(%q, %q) succeeded, want refusal", c.sender, c.id)
		} else if KindOf(err) != KindUsage {
			t.Errorf("Put(%q, %q) kind = %q, want usage", c.sender, c.id, KindOf(err))
		}
	}
	if _, err := q.List("alice"); err == nil {
		t.Error("List(unqualified) succeeded")
	}
	if _, err := q.Release("..", func([]QuarantinedMessage) error { return nil }); err == nil {
		t.Error("Release(\"..\") succeeded")
	}
	// Nothing was created outside the store, and nothing inside it either.
	if _, err := os.Lstat(filepath.Join(s.Dir(), QuarantineDirName)); err == nil {
		entries, _ := os.ReadDir(filepath.Join(s.Dir(), QuarantineDirName))
		if len(entries) != 0 {
			t.Fatalf("refused Puts left entries: %v", entries)
		}
	}
}

func TestQuarantineStoreIdempotentSameBytes(t *testing.T) {
	_, q := newTestQuarantine(t, QuarantineLimits{})
	t0 := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	qPutAt(t, q, qSenderA, qID(1), []byte("body"), t0)
	res := qPutAt(t, q, qSenderA, qID(1), []byte("body"), t0.Add(time.Hour))
	if res.Stored || !res.Duplicate {
		t.Fatalf("retry result = %+v, want Duplicate and not Stored", res)
	}
	got, err := q.List(qSenderA)
	if err != nil || len(got) != 1 {
		t.Fatalf("List = %v, %v; want one entry", got, err)
	}
	// The original record is untouched: the retry did not re-stamp it.
	if !got[0].ReceivedAt.Equal(t0) {
		t.Fatalf("ReceivedAt = %v, want the original %v", got[0].ReceivedAt, t0)
	}
}

func TestQuarantineStoreConflictDifferentBytesRefusedAndLogged(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{})
	t0 := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	qPutAt(t, q, qSenderA, qID(1), []byte("original"), t0)
	_, err := q.Put(qSenderA, qID(1), []byte("replacement"))
	if !errors.Is(err, ErrQuarantineConflict) {
		t.Fatalf("Put with different bytes = %v, want ErrQuarantineConflict", err)
	}
	if KindOf(err) != KindRejected {
		t.Fatalf("kind = %q, want rejected", KindOf(err))
	}
	if !qHasWarning(s, qID(1)) {
		t.Fatalf("conflict not logged; warnings = %q", s.Warnings())
	}
	got, _ := q.List(qSenderA)
	if len(got) != 1 || string(got[0].Body) != "original" {
		t.Fatalf("stored body after conflict = %+v, want the original", got)
	}
	// The same id under a DIFFERENT sender is a different entry, not a conflict.
	if _, err := q.Put(qSenderB, qID(1), []byte("replacement")); err != nil {
		t.Fatalf("Put same id other sender: %v", err)
	}
}

func TestQuarantineStoreRefusesOversizeBody(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{MaxBodyBytes: 8})
	if _, err := q.Put(qSenderA, qID(1), []byte("123456789")); err == nil {
		t.Fatal("Put of a 9-byte body under an 8-byte bound succeeded")
	}
	if _, err := q.Put(qSenderA, qID(1), []byte("12345678")); err != nil {
		t.Fatalf("Put at the bound: %v", err)
	}
	_ = s
}

func TestQuarantineStoreRefusesOversizeFile(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{MaxBodyBytes: 16})
	qPutAt(t, q, qSenderA, qID(1), []byte("ok"), time.Now())
	path := filepath.Join(s.Dir(), QuarantineDirName, qSenderA, qID(2)+quarantineFileSuffix)
	if err := os.WriteFile(path, bytes.Repeat([]byte("A"), 1<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := q.List(qSenderA)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 || got[0].MessageID != qID(1) {
		t.Fatalf("List returned %+v; the oversize file must be refused, not read", got)
	}
	if !qHasWarning(s, "bytes") {
		t.Fatalf("oversize file not reported; warnings = %q", s.Warnings())
	}
	// A Put onto the oversize file's id must refuse, not overwrite it.
	if _, err := q.Put(qSenderA, qID(2), []byte("x")); err == nil {
		t.Fatal("Put over an oversize file succeeded")
	}
}

func TestQuarantineStoreRefusesSymlinks(t *testing.T) {
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte(`{"body":"c2VjcmV0"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("message file", func(t *testing.T) {
		s, q := newTestQuarantine(t, QuarantineLimits{})
		qPutAt(t, q, qSenderA, qID(1), []byte("ok"), time.Now())
		link := filepath.Join(s.Dir(), QuarantineDirName, qSenderA, qID(2)+quarantineFileSuffix)
		if err := os.Symlink(secret, link); err != nil {
			t.Fatal(err)
		}
		got, err := q.List(qSenderA)
		if err != nil || len(got) != 1 {
			t.Fatalf("List = %+v, %v; want the symlink skipped", got, err)
		}
		if !qHasWarning(s, "symlink") {
			t.Fatalf("symlink not reported; warnings = %q", s.Warnings())
		}
		if _, err := q.Put(qSenderA, qID(2), []byte("x")); err == nil {
			t.Fatal("Put through a symlinked message file succeeded")
		}
		if b, _ := os.ReadFile(secret); !bytes.Contains(b, []byte("c2VjcmV0")) {
			t.Fatal("the symlink target was modified")
		}
	})

	t.Run("sender dir", func(t *testing.T) {
		s, q := newTestQuarantine(t, QuarantineLimits{})
		root := filepath.Join(s.Dir(), QuarantineDirName)
		if err := os.Mkdir(root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, filepath.Join(root, qSenderA)); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Put(qSenderA, qID(1), []byte("x")); err == nil {
			t.Fatal("Put through a symlinked sender dir succeeded")
		}
		if _, err := q.List(qSenderA); err == nil {
			t.Fatal("List through a symlinked sender dir succeeded")
		}
		if entries, _ := os.ReadDir(outside); len(entries) != 1 {
			t.Fatalf("files written outside the store: %v", entries)
		}
	})

	t.Run("quarantine root", func(t *testing.T) {
		s, q := newTestQuarantine(t, QuarantineLimits{})
		if err := os.Symlink(outside, filepath.Join(s.Dir(), QuarantineDirName)); err != nil {
			t.Fatal(err)
		}
		if _, err := q.Put(qSenderA, qID(1), []byte("x")); err == nil {
			t.Fatal("Put through a symlinked quarantine root succeeded")
		}
		if _, err := q.List(qSenderA); err == nil {
			t.Fatal("List through a symlinked quarantine root succeeded")
		}
	})
}

func TestQuarantineStorePerSenderBoundPrunesOldestAndReports(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{MaxPerSender: 2, MaxTotal: 100})
	t0 := time.Now().Add(-time.Hour)
	qPutAt(t, q, qSenderA, qID(1), []byte("1"), t0)
	qPutAt(t, q, qSenderA, qID(2), []byte("2"), t0.Add(time.Second))
	qPutAt(t, q, qSenderB, qID(9), []byte("b"), t0) // another sender: not counted
	res := qPutAt(t, q, qSenderA, qID(3), []byte("3"), t0.Add(2*time.Second))
	if !res.Stored || len(res.Pruned) != 1 {
		t.Fatalf("result = %+v, want Stored with one pruned", res)
	}
	p := res.Pruned[0]
	if p.Sender != qSenderA || p.MessageID != qID(1) || p.Reason != QuarantinePrunedSenderLimit {
		t.Fatalf("pruned = %+v, want %s/%s for the per-sender limit", p, qSenderA, qID(1))
	}
	if !qHasWarning(s, qID(1)) {
		t.Fatalf("prune not logged; warnings = %q", s.Warnings())
	}
	got, _ := q.List(qSenderA)
	if len(got) != 2 || got[0].MessageID != qID(2) || got[1].MessageID != qID(3) {
		t.Fatalf("List = %+v, want [%s %s]", got, qID(2), qID(3))
	}
	if b, _ := q.List(qSenderB); len(b) != 1 {
		t.Fatalf("other sender's entry was touched: %+v", b)
	}
}

func TestQuarantineStoreTotalBoundPrunesOldestAcrossSenders(t *testing.T) {
	_, q := newTestQuarantine(t, QuarantineLimits{MaxPerSender: 10, MaxTotal: 3})
	t0 := time.Now().Add(-time.Hour)
	qPutAt(t, q, qSenderB, qID(1), []byte("b1"), t0)
	qPutAt(t, q, qSenderA, qID(2), []byte("a2"), t0.Add(time.Second))
	qPutAt(t, q, qSenderB, qID(3), []byte("b3"), t0.Add(2*time.Second))
	res := qPutAt(t, q, qSenderA, qID(4), []byte("a4"), t0.Add(3*time.Second))
	if len(res.Pruned) != 1 || res.Pruned[0].Sender != qSenderB || res.Pruned[0].MessageID != qID(1) ||
		res.Pruned[0].Reason != QuarantinePrunedTotalLimit {
		t.Fatalf("pruned = %+v, want %s/%s for the total limit", res.Pruned, qSenderB, qID(1))
	}
	a, _ := q.List(qSenderA)
	b, _ := q.List(qSenderB)
	if len(a)+len(b) != 3 {
		t.Fatalf("total after prune = %d, want 3", len(a)+len(b))
	}
}

func TestQuarantineStoreMaxAgePrunesAndReports(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{MaxAge: time.Hour})
	now := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	// Stored newest first, so neither Put sees the other as expired.
	qPutAt(t, q, qSenderB, qID(2), []byte("fresh"), now.Add(-30*time.Minute))
	qPutAt(t, q, qSenderA, qID(1), []byte("old"), now.Add(-2*time.Hour))

	q.now = func() time.Time { return now }
	pruned, err := q.Prune()
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if len(pruned) != 1 || pruned[0].MessageID != qID(1) || pruned[0].Reason != QuarantinePrunedExpired {
		t.Fatalf("pruned = %+v, want only %s as expired", pruned, qID(1))
	}
	if !qHasWarning(s, qID(1)) {
		t.Fatalf("expiry not logged; warnings = %q", s.Warnings())
	}
	if a, _ := q.List(qSenderA); len(a) != 0 {
		t.Fatalf("expired entry still listed: %+v", a)
	}
	// Put applies the same age bound.
	q.now = func() time.Time { return now.Add(-3 * time.Hour) }
	if _, err := q.Put(qSenderA, qID(5), []byte("x")); err != nil {
		t.Fatal(err)
	}
	q.now = func() time.Time { return now }
	res, err := q.Put(qSenderA, qID(6), []byte("y"))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Pruned) != 1 || res.Pruned[0].MessageID != qID(5) || res.Pruned[0].Reason != QuarantinePrunedExpired {
		t.Fatalf("Put pruned = %+v, want %s as expired", res.Pruned, qID(5))
	}
}

func TestQuarantineStoreReleaseDeliversThenRemoves(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{})
	t0 := time.Now().Add(-time.Minute)
	qPutAt(t, q, qSenderA, qID(1), []byte("one"), t0)
	qPutAt(t, q, qSenderA, qID(2), []byte("two"), t0.Add(time.Second))
	qPutAt(t, q, qSenderB, qID(3), []byte("b"), t0)

	// A failing delivery keeps everything.
	boom := errors.New("boom")
	if _, err := q.Release(qSenderA, func([]QuarantinedMessage) error { return boom }); !errors.Is(err, boom) {
		t.Fatalf("Release with failing deliver = %v, want boom", err)
	}
	if a, _ := q.List(qSenderA); len(a) != 2 {
		t.Fatalf("failed release removed entries: %+v", a)
	}
	if _, err := q.Release(qSenderA, nil); err == nil {
		t.Fatal("Release with nil deliver succeeded")
	}

	var delivered []QuarantinedMessage
	released, err := q.Release(qSenderA, func(m []QuarantinedMessage) error {
		delivered = append(delivered, m...)
		return nil
	})
	if err != nil {
		t.Fatalf("Release: %v", err)
	}
	if len(released) != 2 || len(delivered) != 2 || string(delivered[0].Body) != "one" {
		t.Fatalf("released = %+v delivered = %+v", released, delivered)
	}
	if a, _ := q.List(qSenderA); len(a) != 0 {
		t.Fatalf("entries remain after release: %+v", a)
	}
	if _, err := os.Lstat(filepath.Join(s.Dir(), QuarantineDirName, qSenderA)); err == nil {
		t.Fatal("empty sender dir not removed after release")
	}
	if b, _ := q.List(qSenderB); len(b) != 1 {
		t.Fatalf("release touched another sender: %+v", b)
	}
	// Releasing a sender with nothing held is not an error.
	if r, err := q.Release(qSenderA, func([]QuarantinedMessage) error { return nil }); err != nil || len(r) != 0 {
		t.Fatalf("empty release = %v, %v", r, err)
	}
}

func TestQuarantineStoreSweepsTempFiles(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{})
	qPutAt(t, q, qSenderA, qID(1), []byte("x"), time.Now())
	stale := filepath.Join(s.Dir(), QuarantineDirName, qSenderA, qID(9)+quarantineFileSuffix+".tmp-deadbeef")
	if err := os.WriteFile(stale, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	qPutAt(t, q, qSenderB, qID(2), []byte("y"), time.Now())
	if _, err := os.Lstat(stale); err == nil {
		t.Fatal("abandoned temp file was not swept")
	}
}

func TestQuarantineStoreConcurrentPutsHoldBounds(t *testing.T) {
	_, q := newTestQuarantine(t, QuarantineLimits{MaxPerSender: 5, MaxTotal: 8})
	var wg sync.WaitGroup
	var mu sync.Mutex
	pruned := 0
	for i := 1; i <= 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sender := qSenderA
			if i%2 == 0 {
				sender = qSenderB
			}
			res, err := q.Put(sender, qID(i), []byte(fmt.Sprint(i)))
			if err != nil {
				t.Errorf("Put %d: %v", i, err)
				return
			}
			mu.Lock()
			pruned += len(res.Pruned)
			mu.Unlock()
		}(i)
	}
	wg.Wait()
	a, _ := q.List(qSenderA)
	b, _ := q.List(qSenderB)
	if len(a) > 5 || len(b) > 5 || len(a)+len(b) > 8 {
		t.Fatalf("bounds exceeded: %d + %d", len(a), len(b))
	}
	// Every Put either remains or was reported pruned: nothing vanished silently.
	if len(a)+len(b)+pruned != 20 {
		t.Fatalf("held %d + pruned %d != 20 stored", len(a)+len(b), pruned)
	}
}

// The temp-file sweep must not follow a symlinked sender directory: a glob
// over quarantine/*/ would otherwise delete *.tmp-* files outside the store.
func TestQuarantineStoreSweepDoesNotFollowSymlinkedSenderDir(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{})
	qPutAt(t, q, qSenderA, qID(1), []byte("x"), time.Now())
	outside := t.TempDir()
	keep := filepath.Join(outside, "important.tmp-keep")
	if err := os.WriteFile(keep, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(s.Dir(), QuarantineDirName, "bus-a.evil")); err != nil {
		t.Fatal(err)
	}
	qPutAt(t, q, qSenderB, qID(2), []byte("y"), time.Now())
	if _, err := q.Prune(); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if _, err := os.Lstat(keep); err != nil {
		t.Fatalf("a file outside the store was deleted through a symlinked sender dir: %v", err)
	}
	if !qHasWarning(s, "bus-a.evil") {
		t.Fatalf("symlinked sender dir not reported; warnings = %q", s.Warnings())
	}
}

// A Put whose own message is the oldest of its sender can store it and prune
// it in the same call. The prune must be reported, not silent.
func TestQuarantineStoreStoredAndPrunedInOneCallIsReported(t *testing.T) {
	_, q := newTestQuarantine(t, QuarantineLimits{MaxPerSender: 1})
	now := time.Now()
	qPutAt(t, q, qSenderA, qID(2), []byte("newer"), now)
	res := qPutAt(t, q, qSenderA, qID(1), []byte("older"), now.Add(-time.Minute))
	if !res.Stored || len(res.Pruned) != 1 || res.Pruned[0].MessageID != qID(1) ||
		res.Pruned[0].Reason != QuarantinePrunedSenderLimit {
		t.Fatalf("result = %+v, want Stored with %s reported pruned", res, qID(1))
	}
}

// Every refused conflict is logged (up to the cap), and the warning
// bookkeeping stops growing at the cap.
func TestQuarantineStoreWarningCapBoundsGrowth(t *testing.T) {
	s, q := newTestQuarantine(t, QuarantineLimits{})
	qPutAt(t, q, qSenderA, qID(1), []byte("a"), time.Now())
	for i := 0; i < 3; i++ {
		if _, err := q.Put(qSenderA, qID(1), []byte(fmt.Sprint("b", i))); !errors.Is(err, ErrQuarantineConflict) {
			t.Fatalf("conflict %d: %v", i, err)
		}
	}
	n := 0
	for _, w := range s.Warnings() {
		if strings.Contains(w, "different body") {
			n++
		}
	}
	if n != 3 {
		t.Fatalf("logged %d conflicts, want 3 (each refusal is logged)", n)
	}
	for i := 0; i < quarantineMaxWarnings+50; i++ {
		q.warn(fmt.Sprint("k", i), "w %d", i)
	}
	got := 0
	for _, w := range s.Warnings() {
		if strings.HasPrefix(w, "quarantine: ") {
			got++
		}
	}
	if got != quarantineMaxWarnings {
		t.Fatalf("warnings = %d, want capped at %d", got, quarantineMaxWarnings)
	}
	q.warnMu.Lock()
	keys := len(q.warned)
	q.warnMu.Unlock()
	if keys > quarantineMaxWarnings {
		t.Fatalf("dedupe map has %d keys after the cap, want <= %d", keys, quarantineMaxWarnings)
	}
}
