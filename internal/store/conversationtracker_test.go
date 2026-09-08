package store_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
)

// mustConvID mints a valid conversation id in busID's namespace ("<busID>.<uuid-v4>").
func mustConvID(t *testing.T, busID string) string {
	t.Helper()
	id, err := store.NewConversationID(busID)
	if err != nil {
		t.Fatalf("NewConversationID(%q): %v", busID, err)
	}
	return id
}

func newTracker(t *testing.T, maxPerPeer, maxTotal int) *store.ConversationTracker {
	t.Helper()
	tr, err := store.NewConversationTracker(store.ConversationTrackerOptions{
		LocalBusID: "testbus",
		MaxPerPeer: maxPerPeer,
		MaxTotal:   maxTotal,
		Logger:     logging.New(&bytes.Buffer{}, logging.LevelError),
	})
	if err != nil {
		t.Fatalf("NewConversationTracker: %v", err)
	}
	return tr
}

// TestConversationTrackerTracksAndDiscovers covers CONV-TRACK-ON-RECEIPT's happy
// path: a first receipt creates a record, a local client can then discover the
// conversation by id, and a repeat receipt is an idempotent no-op that consumes
// no further quota.
func TestConversationTrackerTracksAndDiscovers(t *testing.T) {
	tr := newTracker(t, 0, 0)
	conv := mustConvID(t, "peera")

	created, err := tr.Track("peera", conv)
	if err != nil {
		t.Fatalf("Track first receipt: %v", err)
	}
	if !created {
		t.Fatalf("first receipt created=false, want true")
	}
	// A local client can discover and address the conversation by id thereafter.
	if !tr.IsTracked(conv) {
		t.Fatalf("IsTracked(%q)=false after tracking; a local client cannot discover it", conv)
	}
	if peer, ok := tr.TrackingPeer(conv); !ok || peer != "peera" {
		t.Fatalf("TrackingPeer=%q,%v; want peera,true", peer, ok)
	}
	if got := tr.CountForPeer("peera"); got != 1 {
		t.Fatalf("CountForPeer(peera)=%d, want 1", got)
	}

	// Idempotent retry: no second record, no second quota consumed.
	created, err = tr.Track("peera", conv)
	if err != nil {
		t.Fatalf("Track retry: %v", err)
	}
	if created {
		t.Fatalf("retry created=true, want false (idempotent)")
	}
	if got := tr.CountForPeer("peera"); got != 1 {
		t.Fatalf("CountForPeer(peera)=%d after retry, want 1 (no double-count)", got)
	}
	if got := tr.Len(); got != 1 {
		t.Fatalf("Len()=%d, want 1", got)
	}
}

// TestConversationTrackerFirstWriterWinsAttribution proves a second peer
// referencing an already-tracked id does not re-attribute it and does not consume
// the second peer's quota — so one peer cannot inflate another's count or steal
// its record.
func TestConversationTrackerFirstWriterWinsAttribution(t *testing.T) {
	tr := newTracker(t, 0, 0)
	conv := mustConvID(t, "peera")

	if _, err := tr.Track("peera", conv); err != nil {
		t.Fatalf("Track by peera: %v", err)
	}
	created, err := tr.Track("peerb", conv)
	if err != nil {
		t.Fatalf("Track by peerb: %v", err)
	}
	if created {
		t.Fatalf("peerb created=true for an already-tracked id, want false")
	}
	if peer, _ := tr.TrackingPeer(conv); peer != "peera" {
		t.Fatalf("attribution=%q after peerb referenced it, want peera (first-writer-wins)", peer)
	}
	if got := tr.CountForPeer("peerb"); got != 0 {
		t.Fatalf("CountForPeer(peerb)=%d, want 0 (a duplicate reference consumes no quota)", got)
	}
}

// TestConversationTrackerCollisionGuard proves a peer cannot track (or
// impersonate) a conversation id in THIS bus's own namespace (invariant 1).
func TestConversationTrackerCollisionGuard(t *testing.T) {
	tr := newTracker(t, 0, 0)
	// An id minted in OUR namespace, exactly what a peer must not be allowed to
	// assert as a tracked conversation.
	local := mustConvID(t, "testbus")

	created, err := tr.Track("peera", local)
	if !errors.Is(err, store.ErrConversationTrackingCollision) {
		t.Fatalf("Track local-namespace id: err=%v, want ErrConversationTrackingCollision", err)
	}
	if created {
		t.Fatalf("collision created=true, want false")
	}
	if tr.IsTracked(local) {
		t.Fatalf("a local-namespace id was tracked; the collision guard failed")
	}
	// A confusable spelling of our bus id is still a claim on our namespace.
	confusable := strings.Replace(local, "testbus.", "TestBus.", 1)
	if _, err := tr.Track("peera", confusable); !errors.Is(err, store.ErrConversationTrackingCollision) {
		t.Fatalf("Track case-folded local id: err=%v, want ErrConversationTrackingCollision", err)
	}
}

// TestConversationTrackerRejectsSpoofablePeerKey proves the meter refuses a peer
// principal that is not a bare bus id — the caller must pass the cert-derived
// principal, never a fully-qualified agent id or other peer-asserted field.
func TestConversationTrackerRejectsSpoofablePeerKey(t *testing.T) {
	tr := newTracker(t, 0, 0)
	conv := mustConvID(t, "peera")
	// A fully-qualified agent id is NOT a bus id and must be refused as a key.
	if _, err := tr.Track("peera.planner-3", conv); err == nil {
		t.Fatalf("Track with a qualified agent id as the peer key succeeded; the key must be a bare bus id (invariant 3)")
	}
	if _, err := tr.Track("", conv); err == nil {
		t.Fatalf("Track with an empty peer key succeeded; the key must be a valid bus id")
	}
}

// TestConversationTrackerMalformedConvIDRefused proves an unparseable
// peer-asserted conversation id is refused before it is tracked (invariant 1).
func TestConversationTrackerMalformedConvIDRefused(t *testing.T) {
	tr := newTracker(t, 0, 0)
	for _, bad := range []string{"", "no-dot", "peera.not-a-uuid"} {
		if created, err := tr.Track("peera", bad); err == nil || created {
			t.Fatalf("Track(%q) created=%v err=%v; want refused", bad, created, err)
		}
	}
}
