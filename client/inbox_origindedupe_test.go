package client

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// SIGN-9-FU-ORIGIN-DEDUPE: Inbox deduplicates a relayed message on the id its
// signature covers (the origin id, Message.DedupeKey), not on the local
// MessageID a bus can re-mint at will.

const dedupeRelaySender = "bus-o.carol-1" // on another bus: its messages arrive relayed

// relayedMessage is a message relayed to bus-x from bus-o: local id
// bus-x-<localSeq>, origin id bus-o-<originSeq> in the correlation key,
// signed over the ORIGIN pair by the sender's stub key.
func relayedMessage(localSeq, originSeq uint64, body string) Message {
	m := Message{
		MessageID:      "bus-x-" + itoaU(localSeq),
		Seq:            localSeq,
		CorrelationKey: "bus-o-" + itoaU(originSeq),
		From:           dedupeRelaySender,
		To:             []string{inboxAgent},
		BusPath:        []string{"bus-o", "bus-x"},
		SentAt:         time.Now().UTC().Format(time.RFC3339Nano),
		TimestampMS:    1754130896789,
		Body:           []byte(body),
	}
	return stubResign(rehash(m))
}

func itoaU(n uint64) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// reserve returns m re-served by the bus under a new local id and sequence.
// Nothing the signature covers changes, so the signature is copied as is: it
// is the SAME signed bytes.
func reserve(m Message, localSeq uint64) Message {
	m.MessageID, m.Seq = "bus-x-"+itoaU(localSeq), localSeq
	return m
}

func (l *inboxLog) appendMsgs(ms ...Message) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, ms...)
}

func inboxOnce(t *testing.T, c *Client, opts InboxOptions) InboxResult {
	t.Helper()
	res, err := c.Inbox(context.Background(), opts)
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	return res
}

// TestOriginDedupeRelayedReplay is the task's proof. It drives the real
// Client.Read and Client.Inbox against an httptest bus. A relayed signed
// message is delivered once; the same signed bytes re-served under fresh local
// ids are not delivered again — in the same read, in a later read, and after
// a restart (a new Client on the same store, so only the on-disk seen-set
// carries the state). Each copy verifies on its own; the dedupe, not the
// signature check, is what stops it.
func TestOriginDedupeRelayedReplay(t *testing.T) {
	orig := relayedMessage(1, 5, "relayed from carol")
	if !stubVerifiesUnderStubKey(orig) {
		t.Fatal("fixture: the relayed message does not verify")
	}
	if r := reserve(orig, 2); !stubVerifiesUnderStubKey(r) {
		t.Fatal("fixture: the re-served copy does not verify; the test would pass for the wrong reason")
	}

	l := &inboxLog{t: t, rejectAt: -1, msgs: []Message{orig}}
	b, c := newInboxBus(t, l)

	res := inboxOnce(t, c, InboxOptions{})
	if got := messageIDs(res.Messages); len(got) != 1 || got[0] != orig.MessageID {
		t.Fatalf("first read delivered %v, want [%s]", got, orig.MessageID)
	}

	// The same signed bytes under two fresh local ids, in one read.
	l.appendMsgs(reserve(orig, 2), reserve(orig, 3))
	res = inboxOnce(t, c, InboxOptions{})
	if len(res.Messages) != 0 || len(res.Rejected) != 0 {
		t.Fatalf("re-served copies: delivered %v, rejected %v; want nothing delivered and nothing rejected", messageIDs(res.Messages), res.Rejected)
	}
	if res.Duplicates != 2 {
		t.Fatalf("Duplicates = %d, want 2", res.Duplicates)
	}
	if !hasWarning(c, "signed origin id bus-o-5") {
		t.Fatalf("no store warning names the replayed origin id; warnings: %q", c.Store().Warnings())
	}

	// Restart: a new client on the same store, and the replay again.
	l.appendMsgs(reserve(orig, 4))
	c2 := b.client(t, nil)
	res = inboxOnce(t, c2, InboxOptions{})
	if len(res.Messages) != 0 || res.Duplicates != 1 {
		t.Fatalf("after restart: delivered %v, Duplicates %d; want nothing delivered and 1 duplicate", messageIDs(res.Messages), res.Duplicates)
	}

	// A different origin message from the same sender is still delivered.
	other := relayedMessage(5, 6, "another relayed message")
	l.appendMsgs(other)
	res = inboxOnce(t, c2, InboxOptions{})
	if got := messageIDs(res.Messages); len(got) != 1 || got[0] != other.MessageID {
		t.Fatalf("a new origin id was delivered as %v, want [%s]", got, other.MessageID)
	}
}

// TestOriginDedupeFirstReadReplay: the original and its re-served copy in the
// FIRST read (empty seen-set) deliver one message.
func TestOriginDedupeFirstReadReplay(t *testing.T) {
	orig := relayedMessage(1, 5, "relayed")
	l := &inboxLog{t: t, rejectAt: -1, msgs: []Message{orig, reserve(orig, 2)}}
	_, c := newInboxBus(t, l)
	res := inboxOnce(t, c, InboxOptions{})
	if len(res.Messages) != 1 || res.Duplicates != 1 {
		t.Fatalf("delivered %v, Duplicates %d; want 1 delivered, 1 duplicate", messageIDs(res.Messages), res.Duplicates)
	}
}

// TestOriginDedupeKeyMatchesSignedID pins DedupeKey to the id signingMessage
// puts under the signature, on both arms. If the two ever disagree, dedupe
// keys on an id the sender did not sign.
func TestOriginDedupeKeyMatchesSignedID(t *testing.T) {
	local := stubMessage(3, "bus-x.alice", "local")
	legacy := local
	legacy.CorrelationKey = ""
	for name, m := range map[string]Message{
		"relayed":            relayedMessage(7, 9, "relayed"),
		"local":              local,
		"no correlation key": legacy,
	} {
		sm, err := m.signingMessage()
		if err != nil {
			t.Fatalf("%s: signingMessage: %v", name, err)
		}
		if got := m.DedupeKey(); got != sm.MessageID {
			t.Errorf("%s: DedupeKey() = %q, signed id = %q", name, got, sm.MessageID)
		}
	}
}

// TestOriginDedupeLegacySeenSet: a seen-set written before this change holds
// only local MessageIDs. Those entries still suppress the message they name,
// and the file keeps format version 1 after this build writes to it.
func TestOriginDedupeLegacySeenSet(t *testing.T) {
	orig := relayedMessage(1, 5, "relayed")
	l := &inboxLog{t: t, rejectAt: -1, msgs: []Message{orig}}
	_, c := newInboxBus(t, l)
	legacy := `{"version":1,"records":[{"agent_id":"` + inboxAgent + `","bus_id":"bus-x","message_ids":["bus-x-1"],"updated_at":"2026-11-01T00:00:00Z"}]}`
	if err := os.WriteFile(filepath.Join(c.Store().Dir(), inboxSeenFileName), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	res := inboxOnce(t, c, InboxOptions{})
	if len(res.Messages) != 0 || res.Duplicates != 1 {
		t.Fatalf("legacy entry: delivered %v, Duplicates %d; want the legacy id to suppress it", messageIDs(res.Messages), res.Duplicates)
	}

	other := relayedMessage(2, 6, "new")
	l.appendMsgs(other)
	if res = inboxOnce(t, c, InboxOptions{}); len(res.Messages) != 1 {
		t.Fatalf("delivered %v, want [%s]", messageIDs(res.Messages), other.MessageID)
	}
	d, ok := c.Store().loadInboxSeen()
	if !ok || d.Version != inboxSeenFormatVersion || inboxSeenFormatVersion != 1 {
		t.Fatalf("seen-set version %d (ok %v), want 1", d.Version, ok)
	}
	set := c.Store().inboxSeen(inboxAgent, "bus-x")
	for _, id := range []string{"bus-x-1", "bus-x-2", "bus-o-6"} {
		if !set[id] {
			t.Errorf("seen-set lacks %s: %v", id, set)
		}
	}
}

// TestOriginDedupePeekSeen: ids recorded through PeekSeen (a wake read)
// include the origin id, so a re-served copy is not shown again.
func TestOriginDedupePeekSeen(t *testing.T) {
	orig := relayedMessage(1, 5, "relayed")
	l := &inboxLog{t: t, rejectAt: -1, msgs: []Message{orig}}
	_, c := newInboxBus(t, l)
	res := inboxOnce(t, c, InboxOptions{Peek: true, PeekSeen: func(r InboxResult) []string { return messageIDs(r.Messages) }})
	if len(res.Messages) != 1 {
		t.Fatalf("peek delivered %v", messageIDs(res.Messages))
	}
	// The cursor did not move; the original is suppressed by its local id and
	// the re-served copy by its origin id.
	l.appendMsgs(reserve(orig, 2))
	res = inboxOnce(t, c, InboxOptions{})
	if len(res.Messages) != 0 || res.Duplicates != 2 {
		t.Fatalf("after peek: delivered %v, Duplicates %d; want 0 delivered, 2 duplicates", messageIDs(res.Messages), res.Duplicates)
	}
}

// TestOriginDedupeReleasedQuarantine covers PLUGIN-58 released messages. Two
// copies of one relayed message (the original and a re-served one) are held
// while the sender is unpinned. Once pinned, exactly one is released; the
// other is removed from the quarantine without delivery on the next call and
// counted as a duplicate. A later bus copy of the same origin id is a
// duplicate too, including after a restart.
func TestOriginDedupeReleasedQuarantine(t *testing.T) {
	orig := relayedMessage(1, 5, "relayed")
	l := &inboxLog{t: t, rejectAt: -1, msgs: []Message{orig, reserve(orig, 2)}}
	b := newStubBus(t, inboxAgent, l.handler)
	b.NoAutoPin = true
	c := b.client(t, nil)
	d := &deliveries{}

	res := releaseInbox(t, c, d)
	if len(res.Quarantined) != 2 || len(res.Messages) != 0 {
		t.Fatalf("unpinned: quarantined %d, delivered %v; want 2 held, none delivered", len(res.Quarantined), messageIDs(res.Messages))
	}
	pub, _ := stubSenderKey(dedupeRelaySender)
	if _, err := NewDirKeyRing(filepath.Join(b.Dir, TrustedKeysDirName)).PinIfAbsent(dedupeRelaySender, pub); err != nil {
		t.Fatal(err)
	}

	res = releaseInbox(t, c, d)
	if len(res.Released) != 1 {
		t.Fatalf("released %v, want exactly one", messageIDs(res.Released))
	}
	res = releaseInbox(t, c, d)
	if len(res.Released) != 0 || res.Duplicates != 1 {
		t.Fatalf("second release: released %v, Duplicates %d; want none and 1 duplicate", messageIDs(res.Released), res.Duplicates)
	}
	if !hasWarning(c, "signed origin id bus-o-5 was already delivered") {
		t.Fatalf("no warning for the removed held copy; warnings %q", c.Store().Warnings())
	}
	if got := d.count("bus-x-1") + d.count("bus-x-2"); got != 1 {
		t.Fatalf("origin bus-o-5 delivered %d times, want 1", got)
	}
	dir := filepath.Join(c.Store().Dir(), QuarantineDirName, dedupeRelaySender)
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		var names []string
		for _, e := range ents {
			names = append(names, e.Name())
		}
		t.Fatalf("quarantine still holds %v", names)
	}

	// A third copy from the bus after a restart.
	l.appendMsgs(reserve(orig, 3))
	c2 := b.client(t, nil)
	res = releaseInbox(t, c2, d)
	if len(res.Messages) != 0 || len(res.Released) != 0 || res.Duplicates != 1 {
		t.Fatalf("after restart: delivered %v released %v Duplicates %d; want 1 duplicate only", messageIDs(res.Messages), messageIDs(res.Released), res.Duplicates)
	}
}

// TestOriginDedupeHeldAndBusCopySameCall: a held copy and a bus copy of the
// same origin id in ONE call. The bus copy is delivered; the held copy stays
// held for that call and is removed as a duplicate by the next one.
func TestOriginDedupeHeldAndBusCopySameCall(t *testing.T) {
	orig := relayedMessage(1, 5, "relayed")
	l := &inboxLog{t: t, rejectAt: -1, msgs: []Message{orig}}
	b := newStubBus(t, inboxAgent, l.handler)
	b.NoAutoPin = true
	c := b.client(t, nil)
	d := &deliveries{}

	if res := releaseInbox(t, c, d); len(res.Quarantined) != 1 {
		t.Fatalf("unpinned: quarantined %d, want 1", len(res.Quarantined))
	}
	pub, _ := stubSenderKey(dedupeRelaySender)
	if _, err := NewDirKeyRing(filepath.Join(b.Dir, TrustedKeysDirName)).PinIfAbsent(dedupeRelaySender, pub); err != nil {
		t.Fatal(err)
	}
	l.appendMsgs(reserve(orig, 2))

	res := releaseInbox(t, c, d)
	if got := messageIDs(res.Messages); len(got) != 1 || got[0] != "bus-x-2" || len(res.Released) != 0 {
		t.Fatalf("same call: delivered %v released %v; want [bus-x-2] and nothing released", got, messageIDs(res.Released))
	}
	dir := filepath.Join(c.Store().Dir(), QuarantineDirName, dedupeRelaySender)
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Fatalf("held copies after the same-call read: %d, want 1 (left held)", len(ents))
	}

	res = releaseInbox(t, c, d)
	if len(res.Released) != 0 || len(res.Messages) != 0 || res.Duplicates != 1 {
		t.Fatalf("next call: released %v delivered %v Duplicates %d; want only 1 duplicate", messageIDs(res.Released), messageIDs(res.Messages), res.Duplicates)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Fatalf("the held copy is still present after the duplicate removal")
	}
}
