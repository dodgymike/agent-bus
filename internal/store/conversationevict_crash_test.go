//go:build linux || darwin

// CONV-EXPIRY-SWEEP's CRASH-INJECTION EVIDENCE: a real SIGKILL inside the
// two-phase write path of a conversation EVICTION, and what recovery then yields.
//
// The child creates ONE conversation for real (the record eviction acts on), then
// crashes an EvictIdle at a chosen point in the tombstone write:
//
//	evictCrashBeforeWrite  killed before any eviction byte reaches the file.
//	                       Recovery yields the conversation STILL PRESENT — it was
//	                       never collected (invariant 5: a prefix, not a
//	                       half-eviction).
//	evictCrashPrepare      killed after the eviction PREPARE record is fsynced,
//	                       before any COMMIT. The eviction is NOT accepted history,
//	                       so recovery yields the conversation STILL PRESENT, and
//	                       the burned index is never re-used (invariant 1).
//	evictCrashCommit       killed after the eviction COMMIT record is fsynced,
//	                       before EvictIdle returns and before foldOut runs.
//	                       Recovery MUST yield the conversation GONE: the tombstone
//	                       is durable, so the collection is history whether or not
//	                       any caller was told (invariant 4).
//
// Together these prove eviction is crash-consistent: a crash never leaves a
// half-evicted conversation, never loses an un-evicted one, and never resurrects a
// durably-collected one; and the evicted id's index is never handed back.
package store_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	envEvictCrashPoint = "CONV_EVICT_CRASH_POINT"
	envEvictCrashDir   = "CONV_EVICT_CRASH_DIR"

	evictCrashBeforeWrite = "before-write"
	evictCrashPrepare     = "prepare"
	evictCrashCommit      = "commit"
)

// TestConversationEvictCrashChild is the child half of every eviction crash test.
// Without envEvictCrashPoint it skips immediately, so it costs nothing normally.
func TestConversationEvictCrashChild(t *testing.T) {
	point := os.Getenv(envEvictCrashPoint)
	if point == "" {
		t.Skip("not an eviction crash child: " + envEvictCrashPoint + " is unset")
	}
	dir := os.Getenv(envEvictCrashDir)
	if dir == "" {
		t.Fatalf("child: %s=%q but %s is empty", envEvictCrashPoint, point, envEvictCrashDir)
	}

	// NO defer Close and NO t.Cleanup that closes: a graceful Close is exactly what
	// this file exists to rule out.
	st, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: convBusID})
	if err != nil {
		t.Fatalf("child: NewConversationStore: %v", err)
	}
	l, err := wal.Open(wal.LogOptions{Dir: dir, Applier: st})
	if err != nil {
		t.Fatalf("child: wal.Open: %v", err)
	}

	// The kill wrapper crashes the FIRST eviction write; the conversation Create
	// (a ConversationRecordKind write) passes through untouched.
	durable := &evictKillOnWrite{l: l, at: point}
	if err := st.Attach(durable); err != nil {
		t.Fatalf("child: Attach: %v", err)
	}

	rec, err := st.Create(convCreator, "doomed", []string{convRecipient})
	if err != nil {
		t.Fatalf("child: Create must succeed before the eviction can be crashed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, convFirstIDFile), []byte(rec.ID), 0o600); err != nil {
		t.Fatalf("child: recording the conversation id: %v", err)
	}

	// Evict at a moment past the TTL so the conversation is a candidate; the kill
	// wrapper fires inside the tombstone write.
	_, err = st.EvictIdle(rec.CreatedAt.Add(store.MaxConversationIdle + time.Hour))
	t.Fatalf("child: EvictIdle returned %v but the durable log kills this process at %q; THE CRASH WAS NEVER INJECTED and any parent assertion built on it would be meaningless", err, point)
}

// evictKillOnWrite kills the process at a chosen point in the write path, on the
// first ConversationEvictKind write. Every other kind — the conversation Create
// above included — is passed through untouched.
type evictKillOnWrite struct {
	l     *wal.Log
	at    string
	fired bool
}

func (k *evictKillOnWrite) Write(e wal.Entry) (wal.Committed, error) {
	if e.Kind != store.ConversationEvictKind || k.fired {
		return k.l.Write(e)
	}
	k.fired = true
	switch k.at {
	case evictCrashBeforeWrite:
		convKillSelf()
	case evictCrashPrepare:
		if _, err := k.l.Begin(e); err != nil {
			return wal.Committed{}, err
		}
		// Begin returns only once the PREPARE record is FSYNCED. The Txn is never
		// resolved and the lock never released: nothing runs after the kill.
		convKillSelf()
	}
	c, err := k.l.Write(e)
	if err != nil {
		return wal.Committed{}, err
	}
	// Write returns only once the COMMIT record is fsynced. The eviction is
	// accepted history; the caller is about to not be told.
	convKillSelf()
	return c, nil
}

// Begin forwards to the real log (AUTH-17): Attach now refuses any
// ConversationDurableLog that lacks Begin, unconditionally. evictKillOnWrite is
// only ever exercised through Create and EvictIdle (never
// CreateIdempotentAdmitted with a non-nil enrolled), so writeAdmitted's
// admit==nil branch never calls this — it exists solely to satisfy Attach's
// gate.
func (k *evictKillOnWrite) Begin(e wal.Entry) (*wal.Txn, error) { return k.l.Begin(e) }

func runEvictCrashChild(t *testing.T, dir, point string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConversationEvictCrashChild$", "-test.v")
	cmd.Env = append(os.Environ(),
		envEvictCrashPoint+"="+point,
		envEvictCrashDir+"="+dir,
	)
	out, err := cmd.CombinedOutput()

	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("eviction crash child at %q returned err=%v, want an ExitError from SIGKILL.\nIf it exited cleanly the crash was never injected and nothing below is evidence.\nchild output:\n%s", point, err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("eviction crash child at %q did not die of SIGKILL (waitstatus %v).\nchild output:\n%s", point, ee.Sys(), out)
	}
	if strings.Contains(string(out), "--- SKIP") {
		t.Fatalf("eviction crash child at %q SKIPPED; the crash window was never entered.\nchild output:\n%s", point, out)
	}
}

// TestConversationEvictionCrashedAfterCommitIsGone — invariant 4. The eviction
// COMMIT record is fsynced and the process dies before EvictIdle returns and
// before foldOut touches the serving copy. The tombstone is nonetheless on stable
// storage, so recovery MUST reflect the collection: the conversation is GONE.
func TestConversationEvictionCrashedAfterCommitIsGone(t *testing.T) {
	dir := t.TempDir()
	runEvictCrashChild(t, dir, evictCrashCommit)
	evictedID := readFirstConvID(t, dir)

	st, l, _ := openConvStoreSpy(t, dir)
	defer l.Close()

	if _, ok := st.Get(evictedID); ok {
		t.Errorf("the conversation is present after recovery; its eviction COMMIT was fsynced before the kill, so the collection is accepted history and recovery must reflect it (invariant 4)")
	}
	if n := st.Len(); n != 0 {
		t.Errorf("Len = %d, want 0: the sole conversation was durably evicted", n)
	}
}

// TestConversationEvictionCrashedAtPrepareIsNotApplied — invariants 5 and 1. The
// eviction PREPARE record is fsynced; no COMMIT is written. The eviction is not
// accepted history, so recovery yields the conversation STILL PRESENT (not a
// half-eviction), and the burned index is never re-used.
func TestConversationEvictionCrashedAtPrepareIsNotApplied(t *testing.T) {
	dir := t.TempDir()
	runEvictCrashChild(t, dir, evictCrashPrepare)
	evictedID := readFirstConvID(t, dir)

	st, l, spy := openConvStoreSpy(t, dir)
	defer l.Close()

	if _, ok := st.Get(evictedID); !ok {
		t.Errorf("the conversation is MISSING after a crash at the eviction PREPARE; no COMMIT was written, so the eviction is not accepted history and must not remove the conversation (invariant 5). A half-eviction here would be the exact torn state this test exists to forbid")
	}
	if n := st.Len(); n != 1 {
		t.Errorf("Len = %d, want 1: the conversation must still be served after an un-committed eviction", n)
	}

	rec := l.Recovered()
	if len(rec.Dangling) == 0 {
		t.Fatalf("recovery reports NO dangling prepare, but the child was killed between the eviction prepare fsync and its commit. Either the crash was not injected where this test believes, or the discarded prepare left no trace")
	}
	burned := rec.Dangling[len(rec.Dangling)-1]
	if rec.NextIndex <= burned {
		t.Errorf("Recovered().NextIndex = %d but index %d was burned by the discarded eviction prepare. Invariant 1: the sequence ADVANCES PAST THE HOLE; it never rewinds", rec.NextIndex, burned)
	}

	// Prove it with a real append: the first write after recovery must take an
	// index past the burned one.
	if _, err := st.Create(convCreator, "after-recovery", []string{convRecipient}); err != nil {
		t.Fatalf("creating a conversation after recovery: %v", err)
	}
	if got := spy.lastCommitted().PrepareIndex; got <= burned {
		t.Errorf("the first write after recovery took prepare index %d, but the discarded eviction prepare had already burned %d; a salvage path that re-uses a discarded index is a DEFECT, not a licence to narrow invariant 1", got, burned)
	}
}

// TestConversationEvictionCrashedBeforeAnyWriteLeavesIt is the control: killed
// before a single eviction byte reaches the file, so recovery yields the
// conversation intact and no dangling prepare. It pins the boundary from the other
// side so the prepare case cannot pass for the wrong reason.
func TestConversationEvictionCrashedBeforeAnyWriteLeavesIt(t *testing.T) {
	dir := t.TempDir()
	runEvictCrashChild(t, dir, evictCrashBeforeWrite)
	evictedID := readFirstConvID(t, dir)

	st, l, _ := openConvStoreSpy(t, dir)
	defer l.Close()

	if _, ok := st.Get(evictedID); !ok {
		t.Errorf("the conversation is missing; the child died before any eviction byte was written, so it must be intact")
	}
	if n := st.Len(); n != 1 {
		t.Errorf("Len = %d, want exactly 1", n)
	}
	if d := l.Recovered().Dangling; len(d) != 0 {
		t.Errorf("recovery reports dangling prepares %v, want none: the child died before the eviction Write was called at all", d)
	}
}
