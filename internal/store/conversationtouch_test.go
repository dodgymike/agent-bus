package store_test

// CONV-EXPIRY-SWEEP-FU-SEND-TOUCH: a committed MESSAGE record that carries a
// conversation_id, sent by a member of that conversation, raises the
// conversation's last-activity instant to the message's SentAt, so the idle sweep
// measures from the last member send. The touch is derived from the existing
// message record (no new kind, no new fsync), so replay rebuilds it.
//
// Every message record here is written straight into the wal as the hub would
// write it (wal.Entry{Kind: store.RecordKind, Body: Message.Encode()}). The store
// is the log's Applier, so the live write path and the replay path both route the
// record to ConversationStore.Apply.

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// touchNonMember is a well-formed, fully-qualified agent id on this bus that is
// neither the creator nor any recipient of the conversations built here.
const touchNonMember = convBusID + ".mallory-9"

// touchT0 is the injected create instant for every test in this file.
var touchT0 = time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

// touchMessageEntry builds the wal entry the hub writes for a direct send from
// sender, tagged with conversation id convID (empty = untagged), stamped sentAt.
func touchMessageEntry(t *testing.T, sender string, seq uint64, sentAt time.Time, convID string) wal.Entry {
	t.Helper()
	to := convRecipient
	if sender == convRecipient {
		to = convCreator
	}
	m, err := store.NewMessage(convBusID, sender, false, []string{to}, seq, sentAt,
		[]byte("touch body"), "", testTimestampMs, testSignature(t))
	if err != nil {
		t.Fatalf("NewMessage(sender=%s seq=%d): %v", sender, seq, err)
	}
	if convID != "" {
		if m, err = m.WithConversationID(convID); err != nil {
			t.Fatalf("WithConversationID(%s): %v", convID, err)
		}
	}
	raw, err := m.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	return wal.Entry{Kind: store.RecordKind, Body: raw}
}

// touchWrite commits e through the real log. The store is the log's Applier, so
// an error here would also mean Apply rejected a committed record.
func touchWrite(t *testing.T, l *wal.Log, e wal.Entry) {
	t.Helper()
	if _, err := l.Write(e); err != nil {
		t.Fatalf("wal.Write(%s): %v", e.Kind, err)
	}
}

// touchEvicts runs EvictIdle(now) and reports whether id was collected.
func touchEvicts(t *testing.T, st *store.ConversationStore, id string, now time.Time) bool {
	t.Helper()
	evicted, err := st.EvictIdle(now)
	if err != nil {
		t.Fatalf("EvictIdle(%s): %v", now.Format(time.RFC3339), err)
	}
	for _, e := range evicted {
		if e == id {
			return true
		}
	}
	return false
}

// TestConversationTouchMemberSendResetsIdleClock: a member message at T0+500h keeps
// the conversation alive at T0+721h (create past TTL, send within it) and the
// conversation is collected once the send itself is past the TTL. Both the creator
// and a recipient count as members.
func TestConversationTouchMemberSendResetsIdleClock(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sender string
	}{
		{"creator sends", convCreator},
		{"recipient sends", convRecipient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &mutableClock{t: touchT0}
			st, l := openConvStoreClock(t, t.TempDir(), clock.now)
			defer l.Close()

			rec, err := st.Create(convCreator, "touch", []string{convRecipient})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			sentAt := touchT0.Add(500 * time.Hour)
			touchWrite(t, l, touchMessageEntry(t, tc.sender, 1, sentAt, rec.ID))

			if touchEvicts(t, st, rec.ID, afterTTL(touchT0)) {
				t.Fatalf("conversation evicted at create+721h although member %s sent into it at create+500h; a member send must reset the idle clock", tc.sender)
			}
			if !touchEvicts(t, st, rec.ID, afterTTL(sentAt)) {
				t.Fatalf("conversation NOT evicted at send+721h; once the last member send is past the TTL it must be collected")
			}
		})
	}
}

// TestConversationTouchNonMemberDoesNotTouch: a send from a well-formed
// fully-qualified id that is neither creator nor recipient does not keep the
// conversation alive. Also covers a recipient REMOVED by a membership change
// before the message: membership is evaluated at that point in commit order,
// on the live path and again on replay.
func TestConversationTouchNonMemberDoesNotTouch(t *testing.T) {
	t.Run("stranger", func(t *testing.T) {
		clock := &mutableClock{t: touchT0}
		st, l := openConvStoreClock(t, t.TempDir(), clock.now)
		defer l.Close()

		rec, err := st.Create(convCreator, "touch", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		touchWrite(t, l, touchMessageEntry(t, touchNonMember, 1, touchT0.Add(500*time.Hour), rec.ID))

		if !touchEvicts(t, st, rec.ID, afterTTL(touchT0)) {
			t.Fatalf("a send from non-member %s kept the conversation alive; the conversation_id is unsigned and advisory, so a non-member must not reset the idle clock", touchNonMember)
		}
	})

	t.Run("removed member, live and after replay", func(t *testing.T) {
		dir := t.TempDir()
		clock := &mutableClock{t: touchT0}
		changedAt := touchT0.Add(time.Hour)
		var id string
		func() {
			st, l := openConvStoreClock(t, dir, clock.now)
			defer l.Close()
			rec, err := st.Create(convCreator, "touch", []string{convRecipient, convBob})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			id = rec.ID
			clock.set(changedAt)
			if _, _, err := st.ChangeMembership(convCreator, rec.ID, []string{convRecipient}, "touch-remove-bob", func([]string) error { return nil }); err != nil {
				t.Fatalf("ChangeMembership (remove %s): %v", convBob, err)
			}
			touchWrite(t, l, touchMessageEntry(t, convBob, 1, touchT0.Add(500*time.Hour), rec.ID))
		}()

		// Replay re-applies create, change, message in commit order: convBob is
		// no longer a recipient when the message is applied.
		st2, l2 := openConvStoreClock(t, dir, clock.now)
		defer l2.Close()
		if !touchEvicts(t, st2, id, afterTTL(changedAt)) {
			t.Fatalf("a send from %s, removed before the message was committed, kept the conversation alive after replay; membership must be evaluated at the message's point in commit order", convBob)
		}
	})

	t.Run("removed member, live", func(t *testing.T) {
		clock := &mutableClock{t: touchT0}
		st, l := openConvStoreClock(t, t.TempDir(), clock.now)
		defer l.Close()
		rec, err := st.Create(convCreator, "touch", []string{convRecipient, convBob})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		changedAt := touchT0.Add(time.Hour)
		clock.set(changedAt)
		if _, _, err := st.ChangeMembership(convCreator, rec.ID, []string{convRecipient}, "touch-remove-bob", func([]string) error { return nil }); err != nil {
			t.Fatalf("ChangeMembership (remove %s): %v", convBob, err)
		}
		touchWrite(t, l, touchMessageEntry(t, convBob, 1, touchT0.Add(500*time.Hour), rec.ID))
		if !touchEvicts(t, st, rec.ID, afterTTL(changedAt)) {
			t.Fatalf("a send from removed member %s kept the conversation alive", convBob)
		}
	})
}

// TestConversationTouchNoOps: message records that must not touch, each applied
// both through the real log and directly through Apply, which must return nil.
func TestConversationTouchNoOps(t *testing.T) {
	t.Run("untagged message", func(t *testing.T) {
		clock := &mutableClock{t: touchT0}
		st, l := openConvStoreClock(t, t.TempDir(), clock.now)
		defer l.Close()
		rec, err := st.Create(convCreator, "touch", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		e := touchMessageEntry(t, convCreator, 1, touchT0.Add(500*time.Hour), "")
		touchWrite(t, l, e)
		if err := st.Apply(wal.Committed{Entry: e, PrepareIndex: 900, CommitIndex: 901}); err != nil {
			t.Fatalf("Apply(untagged message) = %v, want nil", err)
		}
		if !touchEvicts(t, st, rec.ID, afterTTL(touchT0)) {
			t.Fatalf("a message with no conversation_id kept the conversation alive")
		}
	})

	t.Run("unknown conversation id", func(t *testing.T) {
		clock := &mutableClock{t: touchT0}
		st, l := openConvStoreClock(t, t.TempDir(), clock.now)
		defer l.Close()
		rec, err := st.Create(convCreator, "touch", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		unknown, err := store.NewConversationID(convBusID)
		if err != nil {
			t.Fatalf("NewConversationID: %v", err)
		}
		e := touchMessageEntry(t, convCreator, 1, touchT0.Add(500*time.Hour), unknown)
		touchWrite(t, l, e)
		if err := st.Apply(wal.Committed{Entry: e, PrepareIndex: 900, CommitIndex: 901}); err != nil {
			t.Fatalf("Apply(unknown conversation id) = %v, want nil", err)
		}
		if _, ok := st.Get(unknown); ok {
			t.Fatalf("a message naming an unknown conversation id created it")
		}
		if n := st.Len(); n != 1 {
			t.Fatalf("Len = %d, want 1: a message must never add a conversation", n)
		}
		if !touchEvicts(t, st, rec.ID, afterTTL(touchT0)) {
			t.Fatalf("a message naming a different (unknown) conversation kept this one alive")
		}
	})

	t.Run("earlier SentAt does not lower", func(t *testing.T) {
		clock := &mutableClock{t: touchT0}
		st, l := openConvStoreClock(t, t.TempDir(), clock.now)
		defer l.Close()
		rec, err := st.Create(convCreator, "touch", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		late := touchT0.Add(500 * time.Hour)
		touchWrite(t, l, touchMessageEntry(t, convCreator, 1, late, rec.ID))
		e := touchMessageEntry(t, convRecipient, 2, touchT0.Add(100*time.Hour), rec.ID)
		touchWrite(t, l, e)
		if err := st.Apply(wal.Committed{Entry: e, PrepareIndex: 900, CommitIndex: 901}); err != nil {
			t.Fatalf("Apply(earlier message) = %v, want nil", err)
		}
		// Measured from the later send: 100h+721h is still inside the TTL of 500h.
		if touchEvicts(t, st, rec.ID, afterTTL(touchT0.Add(100*time.Hour))) {
			t.Fatalf("an earlier-stamped member message LOWERED last activity from create+500h to create+100h; the touch must be a monotonic max")
		}
		if !touchEvicts(t, st, rec.ID, afterTTL(late)) {
			t.Fatalf("conversation not evicted once the latest member send is past the TTL")
		}
	})

	t.Run("undecodable body naming a real conversation", func(t *testing.T) {
		clock := &mutableClock{t: touchT0}
		st, l := openConvStoreClock(t, t.TempDir(), clock.now)
		defer l.Close()
		rec, err := st.Create(convCreator, "touch", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		// A real member message for this conversation, then made undecodable by
		// an unknown schema version. Every other field still names the
		// conversation and a member sender.
		good := touchMessageEntry(t, convCreator, 1, touchT0.Add(500*time.Hour), rec.ID)
		var fields map[string]any
		if err := json.Unmarshal(good.Body, &fields); err != nil {
			t.Fatalf("unmarshal encoded message: %v", err)
		}
		fields["v"] = 999
		bad, err := json.Marshal(fields)
		if err != nil {
			t.Fatalf("marshal mutated message: %v", err)
		}
		if _, derr := store.Decode(bad); derr == nil {
			t.Fatalf("fixture error: the mutated body still decodes, so this case would not test the decode-failure path")
		}
		e := wal.Entry{Kind: store.RecordKind, Body: bad}

		// Through the log: an Apply error here would surface as a Write error.
		touchWrite(t, l, e)
		if err := st.Apply(wal.Committed{Entry: e, PrepareIndex: 900, CommitIndex: 901}); err != nil {
			t.Fatalf("Apply(undecodable message) = %v, want nil: an applier error on a committed record diverges the log", err)
		}
		if !touchEvicts(t, st, rec.ID, afterTTL(touchT0)) {
			t.Fatalf("an undecodable message record touched the conversation; only a record the message decoder accepts may touch")
		}
	})
}

// TestConversationTouchSurvivesRestart: after a clean Close and reopen, replay
// rebuilds the touch from the message record, so the conversation is still
// measured from the member send, not from its create.
func TestConversationTouchSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	clock := &mutableClock{t: touchT0}
	sentAt := touchT0.Add(500 * time.Hour)
	var id string
	func() {
		st, l := openConvStoreClock(t, dir, clock.now)
		defer l.Close()
		rec, err := st.Create(convCreator, "touch", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		id = rec.ID
		touchWrite(t, l, touchMessageEntry(t, convRecipient, 1, sentAt, rec.ID))
	}()

	st2, l2, _ := openConvStore(t, dir)
	defer l2.Close()
	if _, ok := st2.Get(id); !ok {
		t.Fatalf("conversation missing after reopen")
	}
	if touchEvicts(t, st2, id, afterTTL(touchT0)) {
		t.Fatalf("after restart the conversation was evicted on its CREATE time; replay must rebuild the member-send touch from the message record")
	}
	if !touchEvicts(t, st2, id, afterTTL(sentAt)) {
		t.Fatalf("after restart the conversation was not evicted once the member send is past the TTL")
	}
}
