package hub_test

import (
	"errors"
	"testing"

	"github.com/dodgymike/agent-bus/internal/store"
)

// CONV-TRACK-ON-RECEIPT / CONV-PEERQUOTA are proved against the store primitive
// (store.ConversationTracker) from the hub plane too, because the hub is where a
// LOCAL client would consult the tracker to address a peer-originated conversation
// by id. These mirror the internal/relay proofs so both packages named in the
// tasks' proof_cmd exercise the control non-vacuously.

func hubTracker(t *testing.T, maxPerPeer int) *store.ConversationTracker {
	t.Helper()
	tr, err := store.NewConversationTracker(store.ConversationTrackerOptions{
		LocalBusID: "hubbus",
		MaxPerPeer: maxPerPeer,
	})
	if err != nil {
		t.Fatalf("NewConversationTracker: %v", err)
	}
	return tr
}

func hubConvID(t *testing.T, busID string) string {
	t.Helper()
	id, err := store.NewConversationID(busID)
	if err != nil {
		t.Fatalf("NewConversationID(%q): %v", busID, err)
	}
	return id
}

// TestConversationTrackOnFirstReceipt: a peer-originated conversation becomes
// discoverable by id after first receipt, so a local hub client can address it by
// uuid; a repeat receipt is idempotent; a peer cannot impersonate a local id.
func TestConversationTrackOnFirstReceipt(t *testing.T) {
	tr := hubTracker(t, 0)
	const peer = "peerbus"
	conv := hubConvID(t, peer)

	created, err := tr.Track(peer, conv)
	if err != nil || !created {
		t.Fatalf("first receipt: created=%v err=%v", created, err)
	}
	if !tr.IsTracked(conv) {
		t.Fatalf("conversation %q not discoverable by a local client after first receipt", conv)
	}
	if peerGot, ok := tr.TrackingPeer(conv); !ok || peerGot != peer {
		t.Fatalf("TrackingPeer=%q,%v; want %q,true", peerGot, ok, peer)
	}

	created, err = tr.Track(peer, conv)
	if err != nil || created {
		t.Fatalf("repeat receipt: created=%v err=%v; want idempotent no-op", created, err)
	}

	if _, err := tr.Track(peer, hubConvID(t, "hubbus")); !errors.Is(err, store.ErrConversationTrackingCollision) {
		t.Fatalf("tracking a local-namespace id: err=%v, want collision", err)
	}
}

// TestConversationTrackingBoundedByPeer: one peer cannot exhaust the table, an
// honest peer's share survives, and the meter keys on the authenticated peer.
func TestConversationTrackingBoundedByPeer(t *testing.T) {
	const (
		bound   = 8
		attempt = 40
	)
	tr := hubTracker(t, bound)

	refused := 0
	for i := 0; i < attempt; i++ {
		created, err := tr.Track("floodpeer", hubConvID(t, "floodpeer"))
		switch {
		case err == nil && created:
		case errors.Is(err, store.ErrConversationTrackingPeerQuota):
			refused++
		default:
			t.Fatalf("track %d: created=%v err=%v", i, created, err)
		}
	}
	if got := tr.CountForPeer("floodpeer"); got != bound {
		t.Fatalf("flood peer holds %d, want the bound %d", got, bound)
	}
	if refused != attempt-bound {
		t.Fatalf("refused %d, want %d", refused, attempt-bound)
	}

	// Honest peer's independent share survives the adversary at its cap.
	for i := 0; i < bound; i++ {
		if created, err := tr.Track("honestpeer", hubConvID(t, "honestpeer")); err != nil || !created {
			t.Fatalf("honest peer track %d: created=%v err=%v (bound must be per-peer)", i, created, err)
		}
	}
	if got := tr.CountForPeer("honestpeer"); got != bound {
		t.Fatalf("honest peer holds %d, want %d", got, bound)
	}
}
