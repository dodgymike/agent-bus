package relay

// CONV-TRACK-WIRE — the advisory conversation_id on the relay envelope.
//
// These tests prove the field FLOWS through the relay ingress and egress and that
// it is EXCLUDED from the signed bytes (invariant 9): a message signed WITHOUT a
// conversation tag verifies unchanged when the tag is added, because
// signing.Canonicalize (and therefore the signature) never covers it.

import (
	"crypto/ed25519"
	"errors"
	"testing"

	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/store"
)

// signedConvRequest builds a signed, verifiable relay envelope addressed from
// peerBus to localBus, optionally carrying a conversation tag. The signature is
// computed over canonicalizeRelay, which does NOT include the conversation id.
func signedConvRequest(t *testing.T, conversationID string) RelayRequest {
	t.Helper()
	const originSeq = 7
	messageID, err := ids.MessageID(peerBus, originSeq)
	if err != nil {
		t.Fatalf("ids.MessageID: %v", err)
	}
	sender := peerBus + ".beta-1"
	body := []byte("conversation-tagged, relayed")
	req := RelayRequest{
		OriginBus:          peerBus,
		MessageID:          messageID,
		Sender:             sender,
		Recipients:         []string{localBus + ".alpha-1"},
		BusPath:            []string{peerBus},
		TimestampUnixMilli: 1754500000000,
		Size:               len(body),
		ContentSHA256:      store.ContentHash(body),
		Body:               body,
		ConversationID:     conversationID,
	}
	signedBytes, err := canonicalizeRelay(req)
	if err != nil {
		t.Fatalf("canonicalizeRelay: %v", err)
	}
	a := testKeys.agent(sender)
	req.OriginAttestation = cloneAttestation(a.attestation)
	req.Signature = ed25519.Sign(a.priv, signedBytes)
	return req
}

// TestConvTrackWireCarriedThroughIngestAndUnsigned proves the advisory
// conversation_id (a) is carried onto the validated RelayedMessage, (b) is NOT
// part of the signed bytes — a signature made without it verifies with it — and
// (c) is carried verbatim onto an onward Forward.
func TestConvTrackWireCarriedThroughIngestAndUnsigned(t *testing.T) {
	conv, err := store.NewConversationID(peerBus)
	if err != nil {
		t.Fatalf("NewConversationID: %v", err)
	}

	// INVARIANT 9 AT THE WIRE: the signed bytes are identical with and without the
	// tag. Sign an untagged request, then set the tag and re-canonicalize — the
	// bytes the signature covers must not move.
	untagged := signedConvRequest(t, "")
	tagged := untagged
	tagged.ConversationID = conv
	uBytes, err := canonicalizeRelay(untagged)
	if err != nil {
		t.Fatalf("canonicalizeRelay(untagged): %v", err)
	}
	tBytes, err := canonicalizeRelay(tagged)
	if err != nil {
		t.Fatalf("canonicalizeRelay(tagged): %v", err)
	}
	if string(uBytes) != string(tBytes) {
		t.Fatal("the signed bytes changed when a conversation tag was added; conversation_id has leaked into the signed form (invariant 9)")
	}

	// The untagged signature still verifies on the tagged envelope: ingest accepts
	// it and carries the tag through unverified.
	trust := newTestTrust(t)
	m, err := ValidateRelayRequest(localBus, tagged.MessageID, tagged, trust)
	if err != nil {
		t.Fatalf("a conversation-tagged, correctly-signed message was refused: %v", err)
	}
	if m.ConversationID != conv {
		t.Fatalf("RelayedMessage.ConversationID = %q, want %q (the advisory tag must be carried through)", m.ConversationID, conv)
	}

	// Carried verbatim onto an onward hop.
	fwd, err := m.Forward(localBus)
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	if fwd.ConversationID != conv {
		t.Fatalf("Forward().ConversationID = %q, want %q (an onward hop must carry the tag)", fwd.ConversationID, conv)
	}
}

// TestConvTrackWireRejectsMalformedTag proves a malformed conversation_id is
// refused at ingest with ErrInvalidRelay — the same shape refusal every other
// structured field gets, so a damaged tag never reaches the durable record.
func TestConvTrackWireRejectsMalformedTag(t *testing.T) {
	req := signedConvRequest(t, "")
	req.ConversationID = "not-a-valid-conversation-id"
	// Re-sign is unnecessary: the tag is not covered by the signature, so the
	// signature made without it is still valid. The refusal is a SHAPE refusal,
	// reached before verification would matter.
	trust := newTestTrust(t)
	_, err := ValidateRelayRequest(localBus, req.MessageID, req, trust)
	if !errors.Is(err, ErrInvalidRelay) {
		t.Fatalf("ValidateRelayRequest error = %v, want ErrInvalidRelay for a malformed conversation tag", err)
	}
}
