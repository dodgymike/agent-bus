package client

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// PLUGIN-58: Inbox releases quarantined messages once their sender is trusted.

const releaseSender = "bus-x.bob-1"

// releaseFixture is a stub bus that serves msgs once from the start of the
// log, and a client whose trust store pins nobody until the test pins bob.
type releaseFixture struct {
	bus *stubBus
	log *inboxLog
	c   *Client
}

func newReleaseFixture(t *testing.T, msgs ...Message) *releaseFixture {
	t.Helper()
	l := &inboxLog{t: t, rejectAt: -1, msgs: msgs}
	b := newStubBus(t, inboxAgent, l.handler)
	b.NoAutoPin = true
	return &releaseFixture{bus: b, log: l, c: b.client(t, nil)}
}

// fresh returns a new Client on the same store: a new process after a crash.
func (f *releaseFixture) fresh(t *testing.T) *Client { return f.bus.client(t, nil) }

func (f *releaseFixture) pinBob(t *testing.T) {
	t.Helper()
	pub, _ := stubSenderKey(releaseSender)
	if _, err := NewDirKeyRing(filepath.Join(f.bus.Dir, TrustedKeysDirName)).PinIfAbsent(releaseSender, pub); err != nil {
		t.Fatalf("PinIfAbsent(%s): %v", releaseSender, err)
	}
}

// deliveries counts every released message id handed to Deliver.
type deliveries struct {
	mu  sync.Mutex
	ids map[string]int
}

func (d *deliveries) deliver(r InboxResult) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.ids == nil {
		d.ids = map[string]int{}
	}
	for _, m := range r.Released {
		d.ids[m.MessageID]++
	}
	return nil
}

func (d *deliveries) count(id string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.ids[id]
}

func releaseInbox(t *testing.T, c *Client, d *deliveries) InboxResult {
	t.Helper()
	res, err := c.Inbox(context.Background(), InboxOptions{ReleaseQuarantine: true, Deliver: d.deliver})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	return res
}

func heldFiles(t *testing.T, c *Client) []string {
	t.Helper()
	dir := filepath.Join(c.Store().Dir(), QuarantineDirName, releaseSender)
	ents, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("ReadDir %s: %v", dir, err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

// tamperHeldBody rewrites the body of a held message on disk, leaving the
// signature and the rest of the envelope alone.
//
// With rehashed the envelope's size and content hash are updated to match, so
// the file passes the read path's field checks and is refused by the
// SIGNATURE check; without it, the content hash check refuses it first.
func tamperHeldBody(t *testing.T, c *Client, id, body string, rehashed bool) {
	t.Helper()
	path := filepath.Join(c.Store().Dir(), QuarantineDirName, releaseSender, id+quarantineFileSuffix)
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read held %s: %v", id, err)
	}
	var d quarantineDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("decode held %s: %v", id, err)
	}
	if d.Version != quarantineFormatV2 || d.Envelope == nil || d.Envelope.Signature == "" {
		t.Fatalf("held %s is version %d with envelope %v; the read path must hold the signed envelope", id, d.Version, d.Envelope != nil)
	}
	d.Body = []byte(body)
	if rehashed {
		e := rehash(Message{Body: d.Body})
		d.Envelope.Size, d.Envelope.ContentSHA256 = e.Size, e.ContentSHA256
	}
	out, _ := json.Marshal(d)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("write held %s: %v", id, err)
	}
}

func hasWarning(c *Client, substr string) bool {
	for _, w := range c.Store().Warnings() {
		if strings.Contains(w, substr) {
			return true
		}
	}
	return false
}

// TestInboxReleasesQuarantineAfterTrust is PLUGIN-58's proof. It runs the
// real path: Client.Read quarantines messages from an unknown sender, the
// sender is pinned with DirKeyRing.PinIfAbsent (what `trust add` calls), and
// the next Inbox delivers the held message exactly once, re-verified; a
// re-read does not deliver it again. Subtests cover a tampered held body and
// a body that never verified (both rejected), the crash windows on either
// side of the hand-off, a failed hand-off, a removed pin, an unreleasable
// version-1 file and a peek.
func TestInboxReleasesQuarantineAfterTrust(t *testing.T) {
	_, malloryPriv := stubSenderKey("bus-x.mallory-1")
	good := stubMessage(1, releaseSender, "held until bob is trusted")
	forged := resignWith(t, malloryPriv, stubMessage(2, releaseSender, "POISON forged by mallory"))
	tampered := stubMessage(3, releaseSender, "original body")
	unhashed := stubMessage(4, releaseSender, "another original body")

	t.Run("deliver_once", func(t *testing.T) {
		f := newReleaseFixture(t, good, forged, tampered, unhashed)
		d := &deliveries{}

		r1 := releaseInbox(t, f.c, d)
		if len(r1.Messages) != 0 || len(r1.Released) != 0 || len(r1.Quarantined) != 4 {
			t.Fatalf("first read: messages %d released %d quarantined %d; want 0, 0, 4", len(r1.Messages), len(r1.Released), len(r1.Quarantined))
		}
		tamperHeldBody(t, f.c, tampered.MessageID, "POISON tampered on disk", true)
		tamperHeldBody(t, f.c, unhashed.MessageID, "POISON tampered, hash not updated", false)

		// No pin yet: a second read releases nothing.
		if r := releaseInbox(t, f.c, d); len(r.Released) != 0 || len(r.Rejected) != 0 {
			t.Fatalf("before trust: released %v rejected %+v; want nothing", messageIDs(r.Released), r.Rejected)
		}

		f.pinBob(t)
		r2 := releaseInbox(t, f.c, d)
		wantIDs(t, "released after trust", r2.Released, good.MessageID)
		if string(r2.Released[0].Body) != "held until bob is trusted" || r2.Released[0].From != releaseSender {
			t.Fatalf("released message = %+v", r2.Released[0])
		}
		if len(r2.Messages) != 0 {
			t.Fatalf("bus messages = %v; the bus served nothing new", messageIDs(r2.Messages))
		}
		rej := map[string]RejectionReason{}
		for _, rj := range r2.Rejected {
			rej[rj.MessageID] = rj.Reason
			if strings.Contains(rj.Detail, "POISON") {
				t.Errorf("rejection detail carries the body: %q", rj.Detail)
			}
		}
		if rej[forged.MessageID] != RejectedSignatureInvalid || rej[tampered.MessageID] != RejectedSignatureInvalid ||
			rej[unhashed.MessageID] != RejectedNotCanonical || len(rej) != 3 {
			t.Fatalf("rejected = %+v; want %s and %s as %s, %s as %s", r2.Rejected, forged.MessageID, tampered.MessageID,
				RejectedSignatureInvalid, unhashed.MessageID, RejectedNotCanonical)
		}
		if !hasWarning(f.c, "REJECTED held message "+tampered.MessageID) {
			t.Errorf("no loud warning for the tampered held body; warnings: %q", f.c.Store().Warnings())
		}
		if files := heldFiles(t, f.c); len(files) != 0 {
			t.Fatalf("quarantine still holds %v after the release", files)
		}

		r3 := releaseInbox(t, f.c, d)
		if len(r3.Released) != 0 || len(r3.Rejected) != 0 {
			t.Fatalf("re-read: released %v rejected %+v; want nothing", messageIDs(r3.Released), r3.Rejected)
		}
		if n := d.count(good.MessageID); n != 1 {
			t.Fatalf("%s handed to Deliver %d times; want exactly 1", good.MessageID, n)
		}

		// The bus serves the log again (another process moved the cursor
		// back). bob is pinned now, so Read verifies it: the released message
		// is a duplicate by the seen-set, the forgery is rejected again, and
		// the bus's own copy of message 3, whose signature is intact (only
		// the held copy was tampered with), is delivered.
		if err := f.c.Store().SetCursor(inboxAgent, "bus-x", ""); err != nil {
			t.Fatal(err)
		}
		r4 := releaseInbox(t, f.c, d)
		if r4.Duplicates != 1 || len(r4.Released) != 0 {
			t.Fatalf("bus redelivery after release: duplicates %d released %v; want 1 and none", r4.Duplicates, messageIDs(r4.Released))
		}
		wantIDs(t, "bus redelivery after release", r4.Messages, tampered.MessageID, unhashed.MessageID)
	})

	t.Run("crash_after_mark_before_handoff", func(t *testing.T) {
		f := newReleaseFixture(t, good)
		d := &deliveries{}
		releaseInbox(t, f.c, d)
		f.pinBob(t)

		crash := errors.New("injected crash after the released marker")
		t.Cleanup(func() { inboxReleaseCrash = func(string) error { return nil } })
		inboxReleaseCrash = func(stage string) error {
			if stage == "marked" {
				return crash
			}
			return nil
		}
		_, err := f.c.Inbox(context.Background(), InboxOptions{ReleaseQuarantine: true, Deliver: d.deliver})
		inboxReleaseCrash = func(string) error { return nil }
		if !errors.Is(err, crash) {
			t.Fatalf("Inbox error = %v; want the injected crash", err)
		}
		if files := heldFiles(t, f.c); len(files) != 1 || files[0] != good.MessageID+quarantineReleasedSuffix {
			t.Fatalf("after the crash the quarantine holds %v; want only the released marker", files)
		}

		// A new process, at once: the marker is young, may belong to a live
		// release elsewhere, and is not delivered.
		c2 := f.fresh(t)
		if r := releaseInbox(t, c2, d); len(r.Released) != 0 {
			t.Fatalf("new process delivered %v from a released marker", messageIDs(r.Released))
		}
		// Later: the stale marker is removed and logged, never delivered.
		c3 := f.fresh(t)
		c3.quarantineStore().now = func() time.Time { return time.Now().Add(2 * lockStaleAfter) }
		if r := releaseInbox(t, c3, d); len(r.Released) != 0 {
			t.Fatalf("stale marker delivered %v", messageIDs(r.Released))
		}
		if !hasWarning(c3, "marked released by a run that did not finish") {
			t.Errorf("stale marker removed without a warning; warnings: %q", c3.Store().Warnings())
		}
		if files := heldFiles(t, c3); len(files) != 0 {
			t.Fatalf("stale marker not removed: %v", files)
		}
		if n := d.count(good.MessageID); n != 0 {
			t.Fatalf("%s delivered %d times after a crash before the hand-off; want 0 (at most once)", good.MessageID, n)
		}
	})

	t.Run("crash_after_handoff_before_removal", func(t *testing.T) {
		f := newReleaseFixture(t, good)
		d := &deliveries{}
		releaseInbox(t, f.c, d)
		f.pinBob(t)

		crash := errors.New("injected crash after the hand-off")
		t.Cleanup(func() { inboxReleaseCrash = func(string) error { return nil } })
		inboxReleaseCrash = func(stage string) error {
			if stage == "delivered" {
				return crash
			}
			return nil
		}
		_, err := f.c.Inbox(context.Background(), InboxOptions{ReleaseQuarantine: true, Deliver: d.deliver})
		inboxReleaseCrash = func(string) error { return nil }
		if !errors.Is(err, crash) {
			t.Fatalf("Inbox error = %v; want the injected crash", err)
		}
		if n := d.count(good.MessageID); n != 1 {
			t.Fatalf("hand-off count %d; want 1 before the crash", n)
		}
		for _, c := range []*Client{f.fresh(t), f.fresh(t)} {
			if r := releaseInbox(t, c, d); len(r.Released) != 0 {
				t.Fatalf("redelivered %v after a crash between hand-off and removal", messageIDs(r.Released))
			}
		}
		c3 := f.fresh(t)
		c3.quarantineStore().now = func() time.Time { return time.Now().Add(2 * lockStaleAfter) }
		releaseInbox(t, c3, d)
		if n := d.count(good.MessageID); n != 1 {
			t.Fatalf("%s delivered %d times; want exactly 1", good.MessageID, n)
		}
		if files := heldFiles(t, c3); len(files) != 0 {
			t.Fatalf("marker not removed: %v", files)
		}
	})

	t.Run("failed_handoff_returns_to_quarantine", func(t *testing.T) {
		f := newReleaseFixture(t, good)
		d := &deliveries{}
		releaseInbox(t, f.c, d)
		f.pinBob(t)
		werr := errors.New("stdout closed")
		_, err := f.c.Inbox(context.Background(), InboxOptions{ReleaseQuarantine: true, Deliver: func(InboxResult) error { return werr }})
		if !errors.Is(err, werr) {
			t.Fatalf("Inbox error = %v; want the Deliver error", err)
		}
		if files := heldFiles(t, f.c); len(files) != 1 || files[0] != good.MessageID+quarantineFileSuffix {
			t.Fatalf("after a failed hand-off the quarantine holds %v; want the message back as held", files)
		}
		r := releaseInbox(t, f.c, d)
		wantIDs(t, "release after a failed hand-off", r.Released, good.MessageID)
		if n := d.count(good.MessageID); n != 1 {
			t.Fatalf("delivered %d times; want 1", n)
		}
	})

	t.Run("removed_pin_releases_nothing", func(t *testing.T) {
		f := newReleaseFixture(t, good)
		d := &deliveries{}
		releaseInbox(t, f.c, d)
		f.pinBob(t)
		if _, _, err := NewDirKeyRing(filepath.Join(f.bus.Dir, TrustedKeysDirName)).Remove(releaseSender); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		r := releaseInbox(t, f.c, d)
		if len(r.Released) != 0 || len(r.Rejected) != 0 {
			t.Fatalf("tombstoned pin: released %v rejected %+v; want nothing", messageIDs(r.Released), r.Rejected)
		}
		if files := heldFiles(t, f.c); len(files) != 1 {
			t.Fatalf("held = %v; want the message still held", files)
		}
	})

	t.Run("version1_unreleasable", func(t *testing.T) {
		f := newReleaseFixture(t)
		d := &deliveries{}
		if _, err := f.c.Store().Quarantine(QuarantineLimits{}).Put(releaseSender, "bus-x-20", []byte("held without a signature")); err != nil {
			t.Fatalf("Put: %v", err)
		}
		f.pinBob(t)
		for i := 0; i < 2; i++ {
			r := releaseInbox(t, f.c, d)
			if len(r.Released) != 0 || len(r.Rejected) != 0 {
				t.Fatalf("v1 file: released %v rejected %+v; want neither", messageIDs(r.Released), r.Rejected)
			}
			if len(r.QuarantineUnreleasable) != 1 || r.QuarantineUnreleasable[0].MessageID != "bus-x-20" ||
				r.QuarantineUnreleasable[0].Reason != QuarantineUnreleasableNoSignature {
				t.Fatalf("unreleasable = %+v", r.QuarantineUnreleasable)
			}
		}
		if !hasWarning(f.c, "CANNOT be released") {
			t.Errorf("no loud warning for the unreleasable file; warnings: %q", f.c.Store().Warnings())
		}
		if files := heldFiles(t, f.c); len(files) != 1 {
			t.Fatalf("v1 file removed early: %v", files)
		}
	})

	t.Run("only_to_an_addressee", func(t *testing.T) {
		// The quarantine is shared by every identity in the store. The reader
		// is bus-x.agent-1. A held message signed for agent-2 only stays held
		// and is not shown or rejected; one signed for both agents is
		// released; one with no recipients (a broadcast, which signing format
		// v1 cannot sign) is rejected, never released.
		other := stubMessage(5, releaseSender, "POISON for agent-2 only")
		other.To = []string{"bus-x.agent-2"}
		other = stubResign(other)
		both := stubMessage(8, releaseSender, "for agent-1 and agent-2")
		both.To = []string{"bus-x.agent-1", "bus-x.agent-2"}
		both = stubResign(both)
		bcast := stubMessage(6, releaseSender, "POISON a broadcast to bus-x")
		bcast.To, bcast.Broadcast = nil, true
		bcast = stubResign(bcast)
		// agent-1's Read no longer quarantines a message for agent-2 only
		// (SIGN-9-FU-READ-RECIPIENT rejects it as not_addressed_to_reader),
		// so the held copy is placed the way agent-2's own Read would place
		// it: directly in the shared quarantine.
		f := newReleaseFixture(t, both, bcast)
		if res, err := f.c.Store().Quarantine(QuarantineLimits{}).PutMessage(other); err != nil || !res.Stored {
			t.Fatalf("PutMessage(%s): stored %v, err %v", other.MessageID, res.Stored, err)
		}
		d := &deliveries{}
		releaseInbox(t, f.c, d)
		f.pinBob(t)
		r := releaseInbox(t, f.c, d)
		wantIDs(t, "released to agent-1", r.Released, both.MessageID)
		if len(r.Rejected) != 1 || r.Rejected[0].MessageID != bcast.MessageID {
			t.Fatalf("rejected %+v; want only the recipient-less %s", r.Rejected, bcast.MessageID)
		}
		if files := heldFiles(t, f.c); len(files) != 1 || files[0] != other.MessageID+quarantineFileSuffix {
			t.Fatalf("held = %v; want only %s, still held for its addressee", files, other.MessageID)
		}
	})

	t.Run("partial_admit_keeps_rest", func(t *testing.T) {
		f := newReleaseFixture(t, good)
		d := &deliveries{}
		releaseInbox(t, f.c, d)
		f.pinBob(t)
		cur := storedCursor(t, f.c)
		later := stubMessage(7, releaseSender, "sent after the pin")
		f.log.mu.Lock()
		f.log.msgs = append(f.log.msgs, later)
		f.log.mu.Unlock()

		var offered []string
		r, err := f.c.Inbox(context.Background(), InboxOptions{
			ReleaseQuarantine: true,
			Deliver:           d.deliver,
			Admit: func(ms []Message) int {
				offered = messageIDs(ms)
				return 1
			},
		})
		if err != nil {
			t.Fatalf("Inbox: %v", err)
		}
		if strings.Join(offered, ",") != good.MessageID+","+later.MessageID {
			t.Fatalf("Admit offered %v; want the released message first, then the bus's", offered)
		}
		wantIDs(t, "released", r.Released, good.MessageID)
		if len(r.Messages) != 0 || r.Unread != 1 || storedCursor(t, f.c) != cur {
			t.Fatalf("messages %v unread %d cursor %q (was %q); want none, 1 and unchanged", messageIDs(r.Messages), r.Unread, storedCursor(t, f.c), cur)
		}
		r2 := releaseInbox(t, f.c, d)
		wantIDs(t, "next read", r2.Messages, later.MessageID)
		if len(r2.Released) != 0 || d.count(good.MessageID) != 1 {
			t.Fatalf("released again: %v (count %d)", messageIDs(r2.Released), d.count(good.MessageID))
		}
	})

	t.Run("peek_cannot_release", func(t *testing.T) {
		f := newReleaseFixture(t, good)
		_, err := f.c.Inbox(context.Background(), InboxOptions{ReleaseQuarantine: true, Peek: true})
		if KindOf(err) != KindUsage {
			t.Fatalf("Peek with ReleaseQuarantine: err %v; want a usage error", err)
		}
		// And a plain peek after trust delivers no held body.
		d := &deliveries{}
		releaseInbox(t, f.c, d)
		f.pinBob(t)
		r, err := f.c.Inbox(context.Background(), InboxOptions{Peek: true})
		if err != nil || len(r.Released) != 0 {
			t.Fatalf("peek after trust: released %v err %v; want nothing", messageIDs(r.Released), err)
		}
		if files := heldFiles(t, f.c); len(files) != 1 {
			t.Fatalf("peek moved the held message: %v", files)
		}
	})
}

// TestQuarantinePutMessageIdempotencyCoversEnvelope: the same id with the same
// body but a different signed field is a conflict, not a duplicate.
func TestQuarantinePutMessageIdempotencyCoversEnvelope(t *testing.T) {
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	q := s.Quarantine(QuarantineLimits{})
	m := stubMessage(1, releaseSender, "same body")
	if res, err := q.PutMessage(m); err != nil || !res.Stored {
		t.Fatalf("first PutMessage: %+v %v", res, err)
	}
	if res, err := q.PutMessage(m); err != nil || !res.Duplicate {
		t.Fatalf("same message again: %+v %v; want Duplicate", res, err)
	}
	other := m
	other.TimestampMS++
	if _, err := q.PutMessage(other); !errors.Is(err, ErrQuarantineConflict) {
		t.Fatalf("different envelope: err %v; want ErrQuarantineConflict", err)
	}
}
