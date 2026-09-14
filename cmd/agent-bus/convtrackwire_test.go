package main

// CONV-TRACK-WIRE — the relay-ingest Track-on-receipt seam.
//
// These tests drive federation.acceptRelayFrom with an EXPLICIT peerBusID (the
// same shape the RELAY-24 tests use) so the keying and refusal rules are provable
// without standing up mutual TLS. The store primitive's own per-peer bound is
// proved in internal/relay/conversationtrack_relay_test.go and
// internal/store/conversationtracker_test.go; what is proved HERE is that the wire
// field flows to Track, that Track keys on the AUTHENTICATED PEER (not the
// peer-asserted conversation-id namespace), and that a tracking refusal STILL
// DELIVERS the message and never disconnects (invariant 10).

import (
	"context"
	"testing"

	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/store"
)

// newWiringFederationBounded is newWiringFederation with a custom per-peer
// conversation-tracking bound, so a quota refusal can be demonstrated at a bound of
// 1 rather than asserted at 1024.
func newWiringFederationBounded(t *testing.T, local *stubIngest, trackerMaxPerPeer int) *federation {
	t.Helper()
	fed, err := newFederation(federationOptions{
		BusID:               wiringLocalBus,
		Registry:            newWiringRegistry(t),
		Local:               local,
		Peers:               newWiringPeerStore(t),
		Outbox:              newWiringOutbox(t, wiringLocalBus),
		AckLifecycle:        newWiringAckStore(t),
		ConversationMembers: wiringConvMembers,
		LocalAgents:         func() []string { return nil },
		TrackerMaxPerPeer:   trackerMaxPerPeer,
	})
	if err != nil {
		t.Fatalf("newFederation: %v", err)
	}
	return fed
}

func convIDIn(t *testing.T, busID string) string {
	t.Helper()
	id, err := store.NewConversationID(busID)
	if err != nil {
		t.Fatalf("NewConversationID(%q): %v", busID, err)
	}
	return id
}

// TestConversationTrackedOnFirstReceiptKeyedOnCertPeer is CONV-TRACK-ON-RECEIPT's
// wiring proof: a conversation-tagged relayed message causes Track on first
// receipt, KEYED ON THE AUTHENTICATED PEER (the peerBusID acceptRelayFrom was
// called with) and NOT on the conversation id's own bus namespace — and a repeat
// receipt is idempotent.
func TestConversationTrackedOnFirstReceiptKeyedOnCertPeer(t *testing.T) {
	to := localAgent(t, "bob")
	local := &stubIngest{enrolled: map[string]bool{to: true}, outcome: idem.OutcomeNew}
	fed := newWiringFederationBounded(t, local, 0)

	// THREE DISTINCT NAMESPACES, so keying on any FRAME field is caught:
	//   - the AUTHENTICATED peer (last hop) is wiringThirdBus — this is the meter key
	//   - the ORIGIN bus (a frame field, BusPath[0]) is wiringPeerBus
	//   - the conversation-id namespace (a frame field) is "fourthbus"
	// A message that originated at wiringPeerBus and was forwarded to us by
	// wiringThirdBus, tagged with a conversation minted on a fourth bus.
	const peer = wiringThirdBus
	conv := convIDIn(t, "fourthbus")
	m := relayedTo(t, to, wiringPeerBus, peer)
	m.ConversationID = conv

	if _, err := fed.acceptRelayFrom(context.Background(), peer, m); err != nil {
		t.Fatalf("acceptRelayFrom: %v", err)
	}
	if local.callCount() != 1 {
		t.Fatalf("message was not delivered: AcceptRelayed called %d times, want 1", local.callCount())
	}
	if !fed.tracker.IsTracked(conv) {
		t.Fatalf("conversation %q is not tracked after first receipt; a local client cannot discover it by id", conv)
	}
	gotPeer, ok := fed.tracker.TrackingPeer(conv)
	if !ok || gotPeer != peer {
		t.Fatalf("tracking peer = (%q,%v), want (%q,true); Track must key on the AUTHENTICATED peer, not a frame field", gotPeer, ok, peer)
	}
	if got := fed.tracker.CountForPeer(peer); got != 1 {
		t.Fatalf("CountForPeer(%q)=%d, want 1 (the authenticated peer is the meter key)", peer, got)
	}
	if got := fed.tracker.CountForPeer(wiringPeerBus); got != 0 {
		t.Fatalf("CountForPeer(%q)=%d, want 0; the ORIGIN bus is a frame field and must NOT be the meter key", wiringPeerBus, got)
	}
	if got := fed.tracker.CountForPeer("fourthbus"); got != 0 {
		t.Fatalf("CountForPeer(%q)=%d, want 0; the conversation-id namespace is a frame field and must NOT be the meter key (that is the 8774f265 attack)", "fourthbus", got)
	}

	// Idempotent re-receipt: same conversation, same peer. No second tracking
	// record, and the message is still delivered (message idempotency is the hub's
	// job; here the stub reports OutcomeNew each time, so delivery happens twice).
	if _, err := fed.acceptRelayFrom(context.Background(), peer, m); err != nil {
		t.Fatalf("acceptRelayFrom (repeat): %v", err)
	}
	if got := fed.tracker.Len(); got != 1 {
		t.Fatalf("tracker holds %d records after a repeat receipt, want 1", got)
	}
	if local.callCount() != 2 {
		t.Fatalf("repeat receipt was not delivered: AcceptRelayed called %d times, want 2", local.callCount())
	}
}

// TestConversationTrackingCollisionStillDelivers proves the invariant-1 collision
// refusal (a peer asserting a conversation id in THIS bus's own namespace) does not
// track, but STILL DELIVERS the message and does not disconnect (invariant 10).
func TestConversationTrackingCollisionStillDelivers(t *testing.T) {
	to := localAgent(t, "bob")
	local := &stubIngest{enrolled: map[string]bool{to: true}, outcome: idem.OutcomeNew}
	fed := newWiringFederationBounded(t, local, 0)

	// A conversation id in OUR namespace: the collision guard refuses to track it.
	conv := convIDIn(t, wiringLocalBus)
	m := relayedTo(t, to, wiringPeerBus)
	m.ConversationID = conv

	acc, err := fed.acceptRelayFrom(context.Background(), wiringPeerBus, m)
	if err != nil {
		t.Fatalf("acceptRelayFrom returned an error on a tracking collision; the message must still be delivered and the peer must not be dropped (invariant 10): %v", err)
	}
	if acc.LocalMessageID == "" {
		t.Fatal("no local message id: the message was not accepted despite the tracking collision")
	}
	if local.callCount() != 1 {
		t.Fatalf("message was not delivered: AcceptRelayed called %d times, want 1", local.callCount())
	}
	if fed.tracker.IsTracked(conv) {
		t.Fatalf("a conversation id in this bus's own namespace was tracked; the collision guard (invariant 1) must refuse it")
	}
}

// TestConversationTrackingQuotaStillDelivers proves the per-peer quota refusal does
// not track past the bound, but STILL DELIVERS every message and does not
// disconnect (invariant 10). It uses a per-peer bound of 1 so the SECOND distinct
// conversation from one peer is refused.
func TestConversationTrackingQuotaStillDelivers(t *testing.T) {
	to := localAgent(t, "bob")
	local := &stubIngest{enrolled: map[string]bool{to: true}, outcome: idem.OutcomeNew}
	fed := newWiringFederationBounded(t, local, 1)

	first := convIDIn(t, wiringPeerBus)
	second := convIDIn(t, wiringPeerBus)

	m1 := relayedTo(t, to, wiringPeerBus)
	m1.ConversationID = first
	if _, err := fed.acceptRelayFrom(context.Background(), wiringPeerBus, m1); err != nil {
		t.Fatalf("acceptRelayFrom(first): %v", err)
	}
	if !fed.tracker.IsTracked(first) {
		t.Fatal("first conversation was not tracked")
	}

	// A SECOND distinct conversation from the same peer is over the per-peer quota.
	// The tracking is refused, but the message is still delivered and no error is
	// returned to the caller (no disconnect).
	m2 := relayedTo(t, to, wiringPeerBus)
	m2.ConversationID = second
	acc, err := fed.acceptRelayFrom(context.Background(), wiringPeerBus, m2)
	if err != nil {
		t.Fatalf("acceptRelayFrom returned an error on a quota refusal; the message must still be delivered and the peer must not be dropped (invariant 10): %v", err)
	}
	if acc.LocalMessageID == "" {
		t.Fatal("no local message id: the over-quota message was not accepted")
	}
	if local.callCount() != 2 {
		t.Fatalf("both messages must be delivered: AcceptRelayed called %d times, want 2", local.callCount())
	}
	if fed.tracker.IsTracked(second) {
		t.Fatal("the over-quota conversation was tracked; the per-peer bound must refuse it")
	}
	if got := fed.tracker.CountForPeer(wiringPeerBus); got != 1 {
		t.Fatalf("CountForPeer(%q)=%d after an over-quota receipt, want exactly the bound 1", wiringPeerBus, got)
	}
}
