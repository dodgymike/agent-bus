package client

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func senderPolicyStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// pinFor pins id's stub messaging key in s's trust store, as `trust add`
// would. Since PLUGIN-70 a wake-senders entry cannot be added without a pin.
func pinFor(t *testing.T, s *Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		pub, _ := stubSenderKey(id)
		if _, err := NewDirKeyRing(filepath.Join(s.Dir(), TrustedKeysDirName)).PinIfAbsent(id, pub); err != nil {
			t.Fatalf("pin %s: %v", id, err)
		}
	}
}

func wantKind(t *testing.T, err error, kind Kind) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Kind != kind {
		t.Fatalf("want *Error kind %q, got %T %v", kind, err, err)
	}
}

// Off by default: a store with no policy file has an empty list, and an empty
// list wakes nobody. Delivery is not the policy's business; only wake is.
func TestSenderPolicyDefaultWakesNobody(t *testing.T) {
	s := senderPolicyStore(t)
	p, err := s.LoadSenderPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Allowed()) != 0 {
		t.Fatalf("default list not empty: %v", p.Allowed())
	}
	d := p.Decide(Message{From: "bus1.alice"})
	if d.Wake || d.Verdict != SenderMetadataOnly || d.Reason != SenderReasonAllowlistEmpty {
		t.Fatalf("default decision: %+v", d)
	}
	if d.Sender != "bus1.alice" {
		t.Fatalf("decision must carry the bus-asserted sender as a label: %+v", d)
	}
	if _, err := os.Stat(filepath.Join(s.Dir(), senderPolicyFileName)); !os.IsNotExist(err) {
		t.Fatalf("load must not create the file: %v", err)
	}
	var zero SenderPolicy
	if zero.Decide(Message{From: "bus1.alice"}).Wake {
		t.Fatal("zero SenderPolicy must wake nobody")
	}
}

func TestSenderPolicyAddListRemove(t *testing.T) {
	s := senderPolicyStore(t)
	pinFor(t, s, "bus2.zed", "bus1.alice")
	p, added, err := s.AddAllowedSender("bus2.zed")
	if err != nil || added.Outcome != SenderAddAdded {
		t.Fatalf("add: %v %v", added, err)
	}
	if _, added, err = s.AddAllowedSender("bus1.alice"); err != nil || added.Outcome != SenderAddAdded {
		t.Fatalf("add 2: %v %v", added, err)
	}
	// Re-adding with the same pin is idempotent and reports unchanged.
	p, added, err = s.AddAllowedSender("bus1.alice")
	if err != nil || added.Changed() {
		t.Fatalf("re-add: %v %v", added, err)
	}
	if want := []string{"bus1.alice", "bus2.zed"}; !reflect.DeepEqual(p.Allowed(), want) {
		t.Fatalf("after re-add: %v", p.Allowed())
	}
	got, err := s.ListAllowedSenders()
	if err != nil || !reflect.DeepEqual(got, []string{"bus1.alice", "bus2.zed"}) {
		t.Fatalf("list: %v %v", got, err)
	}
	// Persisted: a fresh Store over the same dir sees it.
	s2, err := OpenStore(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s2.ListAllowedSenders(); !reflect.DeepEqual(got, []string{"bus1.alice", "bus2.zed"}) {
		t.Fatalf("reopen list: %v", got)
	}
	fi, err := os.Stat(filepath.Join(s.Dir(), senderPolicyFileName))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	if m, _ := filepath.Glob(filepath.Join(s.Dir(), senderPolicyFileName+".tmp-*")); len(m) != 0 {
		t.Fatalf("temp files left: %v", m)
	}

	p, removed, err := s.RemoveAllowedSender("bus2.zed")
	if err != nil || !removed || !reflect.DeepEqual(p.Allowed(), []string{"bus1.alice"}) {
		t.Fatalf("remove: %v %v %v", p.Allowed(), removed, err)
	}
	if _, removed, err = s.RemoveAllowedSender("bus2.zed"); err != nil || removed {
		t.Fatalf("remove absent: %v %v", removed, err)
	}
}

// Invariant 2: entries are fully qualified, and a shortened or padded id is
// REFUSED, never trimmed or completed into something that would match.
func TestSenderPolicyRefusesMalformedIDs(t *testing.T) {
	bad := []string{
		"",
		"alice",          // shortened: no bus id
		".alice",         // empty bus id
		"bus1.",          // empty agent id
		" bus1.alice",    // leading space
		"bus1.alice ",    // trailing space
		"bus1.alice\n",   // trailing newline
		"\tbus1.alice",   // tab
		"bus1. alice",    // inner space
		"bus1/alice",     // not an id character
		"bus1.alice\x00", // NUL
		"bus1.ali​ce",    // zero-width space
		string(make([]byte, 300)),
	}
	for i, id := range bad {
		t.Run(fmt.Sprintf("case%02d", i), func(t *testing.T) {
			s := senderPolicyStore(t)
			t.Logf("id %q", safeText(id, 40))
			_, _, err := s.AddAllowedSender(id)
			wantKind(t, err, KindUsage)
			_, _, err = s.RemoveAllowedSender(id)
			wantKind(t, err, KindUsage)
			if _, err := os.Stat(filepath.Join(s.Dir(), senderPolicyFileName)); !os.IsNotExist(err) {
				t.Fatalf("refused add must not write the file: %v", err)
			}
		})
	}
}

func TestSenderPolicyDecide(t *testing.T) {
	s := senderPolicyStore(t)
	const alice = "bus-x.alice-1"
	pinFor(t, s, alice)
	p, _, err := s.AddAllowedSender(alice)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		from   string
		wake   bool
		reason SenderReason
	}{
		{alice, true, SenderReasonAllowed},
		{"bus-x.bob-2", false, SenderReasonNotAllowed},
		{"bus-y.alice-1", false, SenderReasonNotAllowed}, // same name, other bus
		{"alice-1", false, SenderReasonSenderMalformed},
		{" " + alice, false, SenderReasonSenderMalformed},
		{alice + " ", false, SenderReasonSenderMalformed},
		{"BUS-X.alice-1", false, SenderReasonNotAllowed}, // exact match, no case folding
		{"", false, SenderReasonSenderMalformed},
	}
	for _, c := range cases {
		m := stubMessage(7, alice, "secret")
		m.From = c.from // only the allowed case keeps a valid signature
		d := p.Decide(m)
		if d.Wake != c.wake || d.Reason != c.reason || d.Sender != c.from {
			t.Errorf("Decide(%q) = %+v, want wake=%v reason=%q", c.from, d, c.wake, c.reason)
		}
		wantVerdict := SenderMetadataOnly
		if c.wake {
			wantVerdict = SenderWake
		}
		if d.Verdict != wantVerdict {
			t.Errorf("Decide(%q) verdict %q, want %q", c.from, d.Verdict, wantVerdict)
		}
	}
	if !p.Allows(alice) || p.Allows("alice-1") || p.Allows(" "+alice) {
		t.Fatal("Allows disagrees with Decide")
	}
}

// The decision carries metadata only: its encoded form has exactly these
// scalar fields, so a body (or a whole Message) cannot be added unnoticed.
// (JSON rather than reflect field-by-index: the no-prompt guard, TUI-13, bans
// the latter across the module.)
func TestSenderPolicyDecisionHasNoBody(t *testing.T) {
	var zero SenderPolicy
	d := zero.Decide(Message{From: "bus1.alice", MessageID: "bus1-1", Body: []byte("secret-body")})
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("secret")) || bytes.Contains(b, []byte(base64.StdEncoding.EncodeToString([]byte("secret-body")))) {
		t.Fatalf("decision carries the body: %s", b)
	}
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"sender": true, "message_id": true, "verdict": true, "wake": true, "reason": true}
	if len(m) != len(want) {
		t.Fatalf("decision fields changed: %s", b)
	}
	for k, v := range m {
		if !want[k] {
			t.Fatalf("unexpected decision field %q: %s", k, b)
		}
		switch v.(type) {
		case string, bool:
		default:
			t.Fatalf("decision field %q is not a scalar: %s", k, b)
		}
	}
}

// Allowed returns a copy: a caller cannot mutate the policy through it.
func TestSenderPolicyAllowedIsACopy(t *testing.T) {
	s := senderPolicyStore(t)
	pinFor(t, s, "bus1.alice")
	p, _, err := s.AddAllowedSender("bus1.alice")
	if err != nil {
		t.Fatal(err)
	}
	a := p.Allowed()
	a[0] = "bus1.mallory"
	if p.Allows("bus1.mallory") || !p.Allows("bus1.alice") {
		t.Fatal("Allowed() exposed internal state")
	}
}

// A damaged or hand-edited file is an error, not an empty list: silently
// treating it as empty would make the next add overwrite the operator's list.
func TestSenderPolicyLoadRejectsDamagedFile(t *testing.T) {
	cases := map[string]string{
		"not json":      "{nope",
		"short id":      `{"allowed":["alice"]}`,
		"padded id":     `{"allowed":[" bus1.alice"]}`,
		"unknown field": `{"allowed":[],"enabled":true}`,
		"trailing data": `{"allowed":[]} {}`,
		"duplicate":     `{"allowed":["bus1.a","bus1.a"]}`,
		"null entry":    `{"allowed":[null]}`,
		"wrong type":    `{"allowed":"bus1.alice"}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s := senderPolicyStore(t)
			if err := os.WriteFile(filepath.Join(s.Dir(), senderPolicyFileName), []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := s.LoadSenderPolicy()
			wantKind(t, err, KindConfig)
			_, _, err = s.AddAllowedSender("bus1.bob")
			wantKind(t, err, KindConfig)
			b, _ := os.ReadFile(filepath.Join(s.Dir(), senderPolicyFileName))
			if string(b) != body {
				t.Fatalf("damaged file was overwritten: %q", b)
			}
		})
	}
}

func TestSenderPolicyCap(t *testing.T) {
	s := senderPolicyStore(t)
	ids := make([]string, maxAllowedSenders)
	for i := range ids {
		ids[i] = fmt.Sprintf("bus1.a%d", i)
	}
	if err := s.saveJSON(senderPolicyFile, senderPolicyDoc{Allowed: ids}); err != nil {
		t.Fatal(err)
	}
	pinFor(t, s, "bus1.one-too-many")
	_, _, err := s.AddAllowedSender("bus1.one-too-many")
	wantKind(t, err, KindUsage)
	// Removing still works at the cap.
	if _, removed, err := s.RemoveAllowedSender("bus1.a0"); err != nil || !removed {
		t.Fatalf("remove at cap: %v %v", removed, err)
	}
	// A file over the cap is refused on load.
	if err := s.saveJSON(senderPolicyFile, senderPolicyDoc{Allowed: append(ids, "bus1.extra")}); err != nil {
		t.Fatal(err)
	}
	_, err = s.LoadSenderPolicy()
	wantKind(t, err, KindConfig)
}

// Leftover temp files from a killed save are swept on the next write.
func TestSenderPolicySweepsTempFiles(t *testing.T) {
	s := senderPolicyStore(t)
	stale := filepath.Join(s.Dir(), senderPolicyFileName+".tmp-deadbeef")
	if err := os.WriteFile(stale, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	pinFor(t, s, "bus1.alice")
	if _, _, err := s.AddAllowedSender("bus1.alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale temp file not swept: %v", err)
	}
}

// Concurrent adds from separate Store handles do not lose an update: the
// read-modify-write runs under the policy's own lock.
func TestSenderPolicyConcurrentAdds(t *testing.T) {
	dir := t.TempDir()
	// Kept small: each save fsyncs, and every writer must get the lock within
	// lockAcquireTimeout (2s) on a slow disk under -race.
	const n = 4
	ps, err := OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		pinFor(t, ps, fmt.Sprintf("bus1.a%02d", i))
	}
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := OpenStore(dir)
			if err != nil {
				errs <- err
				return
			}
			if _, _, err := s.AddAllowedSender(fmt.Sprintf("bus1.a%02d", i)); err != nil {
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	s, _ := OpenStore(dir)
	got, err := s.ListAllowedSenders()
	if err != nil || len(got) != n {
		t.Fatalf("lost update: %d entries, %v", len(got), err)
	}
}

// Removing the last sender writes an empty list (wake turns off); it is not
// treated as "no change".
func TestSenderPolicyRemoveLastTurnsWakeOff(t *testing.T) {
	s := senderPolicyStore(t)
	pinFor(t, s, "bus1.alice")
	if _, _, err := s.AddAllowedSender("bus1.alice"); err != nil {
		t.Fatal(err)
	}
	if _, removed, err := s.RemoveAllowedSender("bus1.alice"); err != nil || !removed {
		t.Fatalf("remove: %v %v", removed, err)
	}
	s2, err := OpenStore(s.Dir())
	if err != nil {
		t.Fatal(err)
	}
	p, err := s2.LoadSenderPolicy()
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Allowed()) != 0 || p.Decide(Message{From: "bus1.alice"}).Wake {
		t.Fatalf("last remove did not persist: %v", p.Allowed())
	}
}

// A file over the byte cap is refused even when its content would otherwise
// parse (trailing whitespace is valid JSON).
func TestSenderPolicyLoadRejectsOversizedFile(t *testing.T) {
	s := senderPolicyStore(t)
	body := append([]byte(`{"allowed":["bus1.alice"]}`), bytes.Repeat([]byte(" "), maxSenderPolicyFileBytes)...)
	if err := os.WriteFile(filepath.Join(s.Dir(), senderPolicyFileName), body, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := s.LoadSenderPolicy()
	wantKind(t, err, KindConfig)
}

// A refused id is shown exactly, padding included, so the error says why.
func TestSenderPolicyErrorShowsRawID(t *testing.T) {
	s := senderPolicyStore(t)
	_, _, err := s.AddAllowedSender(" bus1.alice")
	if err == nil || !strings.Contains(err.Error(), `" bus1.alice"`) {
		t.Fatalf("padding hidden in error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir(), senderPolicyFileName), []byte(`{"allowed":["bus1.alice\u202e"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = s.LoadSenderPolicy()
	if err == nil || !strings.Contains(err.Error(), `\u202e`) || strings.ContainsRune(err.Error(), '\u202e') {
		t.Fatalf("bidi control not escaped in error: %v", err)
	}
}
