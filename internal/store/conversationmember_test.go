package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/store"
)

// convBob is a third fully-qualified id, added to / removed from the membership
// in the tests below. convCreator and convRecipient are defined in
// conversation_test.go.
const convBob = convBusID + ".carol-2"

// recordUnion captures the union recipient set ChangeMembership hands its
// publisher, and how many times the publisher was invoked, so a test can assert
// both the change-event audience and that a retry does NOT re-publish.
type recordUnion struct {
	calls  int
	unions [][]string
}

func (r *recordUnion) publish(union []string) error {
	r.calls++
	r.unions = append(r.unions, append([]string(nil), union...))
	return nil
}

// TestConversationJoinPointNoBackfill is CONV-JOINPOINT's proof at the store and
// delivery layer.
//
// # THE Seq / Pos / OriginMessageID CONFLATION, NAMED SO THE NEXT READER DOES NOT
// # RE-MAKE IT
//
// A join point is a POSITION question. The position is store.Message.Pos — the
// wal.Committed.CommitIndex of the entry that made a record durable — NEVER
// store.Message.Seq (the pre-assigned signed IDENTITY, not a position) and NEVER
// OriginMessageID (a correlation key, inert in every ordering decision). The join
// point of the member this change adds IS the convmember record's commit index,
// derived BY LOCATION, not stored as a field. No filtering machinery is needed:
// a conversation send freezes a per-message recipient set at send time, so an
// added member is simply absent from the recipient set of every message committed
// before the change (no backfill), which store.Message.VisibleTo enforces.
//
// The membership asymmetry: joining is EXCLUSIVE of prior history; leaving is
// INCLUSIVE of exactly one subsequent message (the change event). This test
// covers the joining edge.
func TestConversationJoinPointNoBackfill(t *testing.T) {
	dir := t.TempDir()
	st, l, spy := openConvStoreSpy(t, dir)

	// Membership starts {convCreator, convRecipient}. convBob is NOT a member.
	conv, err := st.Create(convCreator, "joinpoint", []string{convRecipient})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	createIndex := spy.lastCommitted().CommitIndex

	// A message SENT BEFORE the change resolves the pre-change membership, which
	// does not include convBob. store.Message.VisibleTo therefore hides it from
	// convBob — the no-backfill guarantee at the delivery layer.
	msgBefore := store.Message{
		Sender:     convCreator,
		Recipients: []string{convCreator, convRecipient},
		SentAt:     time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC),
	}
	if msgBefore.VisibleTo(convBob, time.Time{}) {
		t.Fatalf("a message sent BEFORE convBob joined is visible to him; a newly-added member must see nothing sent before the join point (no backfill)")
	}

	// The change ADDS convBob: {convRecipient, convBob}.
	var pub recordUnion
	updated, replayed, err := st.ChangeMembership(convCreator, conv.ID, []string{convRecipient, convBob}, "jp-key", pub.publish)
	if err != nil {
		t.Fatalf("ChangeMembership(add convBob): %v", err)
	}
	if replayed {
		t.Fatalf("a fresh change reported replayed=true")
	}
	joinPoint := spy.lastCommitted().CommitIndex

	// The join point is a POSITION derived by location: the convmember record sits
	// strictly after the create record in the append-only log.
	if joinPoint <= createIndex {
		t.Fatalf("the convmember commit index %d is not after the create index %d; the join point is a monotonic position derived by location", joinPoint, createIndex)
	}
	// The change event reaches the UNION of old and new membership. For an ADD the
	// union is {creator, recipient, bob} — every current member learns bob joined,
	// and bob himself receives the announcement.
	if pub.calls != 1 {
		t.Fatalf("the change-event publisher was called %d times, want exactly 1", pub.calls)
	}
	if got := pub.unions[0]; !sameSet(got, []string{convCreator, convRecipient, convBob}) {
		t.Fatalf("change-event union = %v, want {creator, recipient, bob}", got)
	}
	if !sameSet(updated.Recipients, []string{convRecipient, convBob}) {
		t.Fatalf("post-change recipients = %v, want {recipient, bob}", updated.Recipients)
	}

	// A message SENT AT/AFTER the change resolves the new membership, which DOES
	// include convBob — he receives it (no silent drop forwards).
	msgAfter := store.Message{
		Sender:     convCreator,
		Recipients: []string{convCreator, convRecipient, convBob},
		SentAt:     time.Date(2026, 9, 6, 13, 0, 0, 0, time.UTC),
	}
	if !msgAfter.VisibleTo(convBob, time.Time{}) {
		t.Fatalf("a message sent AFTER convBob joined is NOT visible to him; a member added at the join point must receive the first message at/after it")
	}

	// RESTART: the join point survives, established atomically with the membership
	// change and durable BY LOCATION — a fresh store replaying the same log
	// reconstructs {recipient, bob}, not the pre-change {recipient}.
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	st2, l2, _ := openConvStoreSpy(t, dir)
	defer l2.Close()
	got, ok := st2.Get(conv.ID)
	if !ok {
		t.Fatalf("the conversation did not survive the restart")
	}
	if !sameSet(got.Recipients, []string{convRecipient, convBob}) {
		t.Fatalf("after restart recipients = %v, want {recipient, bob}; the membership change did not survive by location", got.Recipients)
	}
}

// TestConversationMembershipChangeAuthzAndIdempotency covers CONV-AUTHZ-CREATOR
// and CONV-IDEM at the store layer: creator-only authorization, and the three
// invariant-10 cases NOT collapsed, including durability across restart.
func TestConversationMembershipChangeAuthzAndIdempotency(t *testing.T) {
	t.Run("only the creator may change the recipient list; a non-creator and an unknown conversation both fail with distinct, mappable sentinels", func(t *testing.T) {
		dir := t.TempDir()
		st, l, _ := openConvStore(t, dir)
		defer l.Close()

		conv, err := st.Create(convCreator, "authz", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		var pub recordUnion
		// convRecipient is a MEMBER but not the creator: refused.
		_, _, err = st.ChangeMembership(convRecipient, conv.ID, []string{convRecipient, convBob}, "k1", pub.publish)
		if !errors.Is(err, store.ErrConversationNotCreator) {
			t.Fatalf("non-creator change err = %v, want ErrConversationNotCreator", err)
		}
		// An unknown conversation: refused with the not-found sentinel.
		unknown := convBusID + ".00000000-0000-4000-8000-000000000000"
		_, _, err = st.ChangeMembership(convCreator, unknown, []string{convRecipient}, "k2", pub.publish)
		if !errors.Is(err, store.ErrConversationNotFound) {
			t.Fatalf("unknown-conversation change err = %v, want ErrConversationNotFound", err)
		}
		if pub.calls != 0 {
			t.Fatalf("a refused change published a change event (%d calls); nothing must be delivered on a refusal", pub.calls)
		}
	})

	t.Run("same key + same payload replays without re-publishing; same key + different payload is a violation", func(t *testing.T) {
		dir := t.TempDir()
		st, l, _ := openConvStore(t, dir)
		defer l.Close()

		conv, err := st.Create(convCreator, "idem", []string{convRecipient, convBob})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		var pub recordUnion
		// First change: remove convBob -> {convRecipient}.
		_, replayed, err := st.ChangeMembership(convCreator, conv.ID, []string{convRecipient}, "chg", pub.publish)
		if err != nil {
			t.Fatalf("first change: %v", err)
		}
		if replayed || pub.calls != 1 {
			t.Fatalf("first change replayed=%v calls=%d, want replayed=false calls=1", replayed, pub.calls)
		}

		// CASE 1: same key + same new-recipient list -> replay, no re-publish, no
		// re-apply. The publisher count MUST stay 1 (no second change event).
		rec, replayed, err := st.ChangeMembership(convCreator, conv.ID, []string{convRecipient}, "chg", pub.publish)
		if err != nil {
			t.Fatalf("retry: %v", err)
		}
		if !replayed {
			t.Fatalf("a same-key same-payload retry reported replayed=false")
		}
		if pub.calls != 1 {
			t.Fatalf("a retry re-published the change event: publisher calls=%d, want 1 (CONV-IDEM case 3: no second delivery)", pub.calls)
		}
		if !sameSet(rec.Recipients, []string{convRecipient}) {
			t.Fatalf("retry recipients = %v, want {recipient}", rec.Recipients)
		}

		// CASE 2: same key + DIFFERENT new-recipient list -> ErrConversationKeyReused,
		// nothing changed, nothing published, NO disconnect (the store just returns
		// the sentinel).
		_, _, err = st.ChangeMembership(convCreator, conv.ID, []string{convRecipient, convBob}, "chg", pub.publish)
		if !errors.Is(err, store.ErrConversationKeyReused) {
			t.Fatalf("key reuse with a different payload err = %v, want ErrConversationKeyReused", err)
		}
		if pub.calls != 1 {
			t.Fatalf("a violation published a change event: publisher calls=%d, want 1", pub.calls)
		}
		if cur, _ := st.Get(conv.ID); !sameSet(cur.Recipients, []string{convRecipient}) {
			t.Fatalf("a violation changed the membership to %v, want {recipient} unchanged", cur.Recipients)
		}
	})

	t.Run("the change and its idempotency key are durable across restart", func(t *testing.T) {
		dir := t.TempDir()
		st, l, _ := openConvStore(t, dir)

		conv, err := st.Create(convCreator, "durable", []string{convRecipient, convBob})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		var pub recordUnion
		if _, _, err := st.ChangeMembership(convCreator, conv.ID, []string{convRecipient}, "restart-chg", pub.publish); err != nil {
			t.Fatalf("change: %v", err)
		}
		if err := l.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		// REOPEN: replay rebuilds the new membership AND the applied key.
		st2, l2, _ := openConvStore(t, dir)
		defer l2.Close()
		if got, ok := st2.Get(conv.ID); !ok || !sameSet(got.Recipients, []string{convRecipient}) {
			t.Fatalf("after restart recipients = %+v ok=%v, want {recipient}", got, ok)
		}

		// A retry after the restart, same key + same payload, replays without
		// re-publishing — the applied key was recovered from the log.
		var pub2 recordUnion
		_, replayed, err := st2.ChangeMembership(convCreator, conv.ID, []string{convRecipient}, "restart-chg", pub2.publish)
		if err != nil {
			t.Fatalf("retry after restart: %v", err)
		}
		if !replayed {
			t.Fatalf("retry after restart reported replayed=false; the idempotency key did not survive the restart (invariant 10)")
		}
		if pub2.calls != 0 {
			t.Fatalf("retry after restart re-published the change event: calls=%d, want 0", pub2.calls)
		}
		// And a DIFFERENT payload under the same key is still a violation after the
		// restart — the recovered key remembers its fingerprint.
		if _, _, err := st2.ChangeMembership(convCreator, conv.ID, []string{convRecipient, convBob}, "restart-chg", pub2.publish); !errors.Is(err, store.ErrConversationKeyReused) {
			t.Fatalf("post-restart key reuse with a different payload err = %v, want ErrConversationKeyReused", err)
		}
	})
}

// sameSet reports whether two id slices hold the same set of ids, ignoring order.
// The recipient list's stored order is an implementation detail here; membership
// is a set.
func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := make(map[string]int, len(a))
	for _, x := range a {
		seen[x]++
	}
	for _, y := range b {
		seen[y]--
		if seen[y] < 0 {
			return false
		}
	}
	return true
}
