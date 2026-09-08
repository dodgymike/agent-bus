package relay

import (
	"errors"
	"testing"

	"github.com/dodgymike/agent-bus/internal/store"
)

// The conversation-tracking primitive and its per-authenticated-peer quota live
// in internal/store (store.ConversationTracker), but the proof for
// CONV-TRACK-ON-RECEIPT and CONV-PEERQUOTA is anchored here in internal/relay
// because that is the plane the tracking is peer-triggered from: a peer relaying
// a conversation message is what asks this bus to track, and the meter must key
// on the AUTHENTICATED peer principal that ingress resolves — never on any
// peer-asserted frame field. These tests drive the store primitive with a
// relay-shaped peer identity to prove exactly that.

// convTracker builds a tracker whose local bus id is this test's bus, with the
// given per-peer bound (0 = default).
func convTracker(t *testing.T, maxPerPeer int) *store.ConversationTracker {
	t.Helper()
	tr, err := store.NewConversationTracker(store.ConversationTrackerOptions{
		LocalBusID: "localbus",
		MaxPerPeer: maxPerPeer,
	})
	if err != nil {
		t.Fatalf("NewConversationTracker: %v", err)
	}
	return tr
}

func convID(t *testing.T, busID string) string {
	t.Helper()
	id, err := store.NewConversationID(busID)
	if err != nil {
		t.Fatalf("NewConversationID(%q): %v", busID, err)
	}
	return id
}

// TestConversationTrackOnFirstReceipt is CONV-TRACK-ON-RECEIPT's proof: on first
// receipt of a message referencing an unknown conversation id, the bus starts
// tracking it (keyed on the authenticated peer), a local client can then discover
// it by id, and a peer cannot impersonate a locally-minted conversation.
func TestConversationTrackOnFirstReceipt(t *testing.T) {
	tr := convTracker(t, 0)
	// The authenticated peer principal is a BUS id — what RequirePeerPrincipal
	// resolves from the client certificate — never a qualified agent id.
	const peer = "peerbus"
	conv := convID(t, peer)

	created, err := tr.Track(peer, conv)
	if err != nil {
		t.Fatalf("first receipt: %v", err)
	}
	if !created {
		t.Fatalf("first receipt did not create a tracking record")
	}
	if !tr.IsTracked(conv) {
		t.Fatalf("conversation %q is not tracked after first receipt; a local client cannot address it by id", conv)
	}

	// Idempotent on a repeat receipt (the steady state of a cyclic federation):
	// no second record, no disconnect, no double count.
	created, err = tr.Track(peer, conv)
	if err != nil {
		t.Fatalf("repeat receipt: %v", err)
	}
	if created {
		t.Fatalf("repeat receipt created a second record")
	}
	if got := tr.Len(); got != 1 {
		t.Fatalf("Len()=%d after a repeat receipt, want 1", got)
	}

	// A peer may not assert an id in OUR namespace (invariant 1): a tracked record
	// must never collide with a locally-minted conversation.
	if _, err := tr.Track(peer, convID(t, "localbus")); !errors.Is(err, store.ErrConversationTrackingCollision) {
		t.Fatalf("tracking a local-namespace id: err=%v, want ErrConversationTrackingCollision", err)
	}
}

// TestConversationTrackingBoundedByPeer is CONV-PEERQUOTA's proof: one
// authenticated peer cannot exhaust the tracking table by asserting many distinct
// conversation ids (the 8774f265 shape), the bound is per-peer so an honest
// peer's share survives an adversary at its cap, and over-quota is refused
// without disconnect.
func TestConversationTrackingBoundedByPeer(t *testing.T) {
	const (
		bound   = 8
		attempt = 50 // well past the bound
	)

	// RED-FIRST, made observable: a tracker with an effectively unbounded per-peer
	// limit grows one record per distinct id — exactly the 8774f265 shape. This is
	// what the bounded tracker below must NOT do; running both in one test makes
	// the bound's effect the difference between the two counts.
	unbounded := convTracker(t, attempt*4)
	for i := 0; i < attempt; i++ {
		if _, err := unbounded.Track("floodpeer", convID(t, "floodpeer")); err != nil {
			t.Fatalf("unbounded track %d: %v", i, err)
		}
	}
	if got := unbounded.CountForPeer("floodpeer"); got != attempt {
		t.Fatalf("unbounded grew to %d, want %d (the RED, unbounded shape must grow one record per distinct id)", got, attempt)
	}

	// BOUNDED: the same flood against a per-peer bound of `bound`. The count stops
	// growing at the bound and every further distinct id is refused with
	// ErrConversationTrackingPeerQuota — no disconnect, nothing evicted.
	tr := convTracker(t, bound)
	refused := 0
	for i := 0; i < attempt; i++ {
		created, err := tr.Track("floodpeer", convID(t, "floodpeer"))
		switch {
		case err == nil && created:
			// admitted
		case errors.Is(err, store.ErrConversationTrackingPeerQuota):
			refused++
		default:
			t.Fatalf("track %d: unexpected created=%v err=%v", i, created, err)
		}
	}
	if got := tr.CountForPeer("floodpeer"); got != bound {
		t.Fatalf("bounded peer holds %d, want exactly the bound %d (the count must STOP growing)", got, bound)
	}
	if want := attempt - bound; refused != want {
		t.Fatalf("refused %d distinct ids, want %d", refused, want)
	}
	if got := tr.Len(); got != bound {
		t.Fatalf("table holds %d records, want %d; one peer must not exhaust it past its share", got, bound)
	}

	// FAIR SHARE: an honest peer's full share survives the adversary sitting at its
	// cap. peerHonest gets its own `bound` records, untouched by floodpeer.
	for i := 0; i < bound; i++ {
		created, err := tr.Track("honestpeer", convID(t, "honestpeer"))
		if err != nil || !created {
			t.Fatalf("honest peer track %d: created=%v err=%v; the bound must be PER-PEER, not global", i, created, err)
		}
	}
	if got := tr.CountForPeer("honestpeer"); got != bound {
		t.Fatalf("honest peer holds %d, want %d (its share must be independent of the adversary)", got, bound)
	}

	// KEYS ON THE AUTHENTICATED PEER, not any asserted field: the SAME asserted
	// origin namespace ("floodpeer") tracked under a DIFFERENT authenticated peer
	// principal gets that other peer's own fresh share — the meter denominator is
	// the peer principal, so a peer cannot spend another peer's quota by spoofing a
	// conversation-id namespace.
	created, err := tr.Track("thirdpeer", convID(t, "floodpeer"))
	if err != nil || !created {
		t.Fatalf("third peer tracking a floodpeer-namespaced id: created=%v err=%v; the quota must key on the authenticated peer, not the asserted id", created, err)
	}
}
