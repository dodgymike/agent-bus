package store_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/signing"
	"github.com/dodgymike/agent-bus/internal/store"
)

// TestSigningMessageExcludesConversationID is CONV-TRACK-WIRE's load-bearing proof
// (invariant 9): the advisory conversation_id is NOT part of the signed canonical
// bytes. Two messages that differ ONLY in ConversationID must produce byte-identical
// signable bytes — otherwise adding the field would have been a signing-format
// change and would break every existing signature.
//
// It proves the property at the exact seam that maps a stored message to its signed
// bytes (Message.SigningMessage -> signing.Canonicalize), which is the ONE place the
// mapping is written down.
func TestSigningMessageExcludesConversationID(t *testing.T) {
	a := agentIDFor(t, "alpha")
	b := agentIDFor(t, "beta")
	sentAt := time.Date(2026, 8, 2, 12, 34, 56, 789000000, time.UTC)

	base, err := store.NewMessage(testBusID, a, false, []string{b}, 1, sentAt,
		[]byte("hello beta"), "k", testTimestampMs, testSignature(t))
	if err != nil {
		t.Fatalf("NewMessage: %v", err)
	}

	// The SAME message, tagged with a conversation id. The id's namespace is
	// irrelevant to signing; what matters is that it is present on one and absent on
	// the other.
	conv, err := store.NewConversationID(testBusID)
	if err != nil {
		t.Fatalf("NewConversationID: %v", err)
	}
	tagged, err := base.WithConversationID(conv)
	if err != nil {
		t.Fatalf("WithConversationID: %v", err)
	}

	// Sanity: the field really did change, so the test is not comparing a value to
	// itself.
	if base.ConversationID != "" {
		t.Fatalf("base message unexpectedly carries a conversation id %q", base.ConversationID)
	}
	if tagged.ConversationID != conv {
		t.Fatalf("tagged message carries conversation id %q, want %q", tagged.ConversationID, conv)
	}

	// THE CRUX: identical signable bytes despite the differing conversation id.
	baseBytes, err := signing.Canonicalize(base.SigningMessage())
	if err != nil {
		t.Fatalf("Canonicalize(base): %v", err)
	}
	taggedBytes, err := signing.Canonicalize(tagged.SigningMessage())
	if err != nil {
		t.Fatalf("Canonicalize(tagged): %v", err)
	}
	if !bytes.Equal(baseBytes, taggedBytes) {
		t.Fatalf("signable bytes DIFFER when only conversation_id changed; conversation_id has leaked into the signed canonical form (invariant 9 violated)\n base:   %x\n tagged: %x", baseBytes, taggedBytes)
	}

	// And the digest (what any content-hash / signature would cover) is identical.
	baseDigest, err := signing.CanonicalDigest(base.SigningMessage())
	if err != nil {
		t.Fatalf("CanonicalDigest(base): %v", err)
	}
	taggedDigest, err := signing.CanonicalDigest(tagged.SigningMessage())
	if err != nil {
		t.Fatalf("CanonicalDigest(tagged): %v", err)
	}
	if baseDigest != taggedDigest {
		t.Fatalf("canonical digest DIFFERS when only conversation_id changed; the signature would not verify across the tag (invariant 9 violated)")
	}
}

// TestConversationIDDurableRoundTrip proves the advisory conversation id survives
// the durable Record round-trip and that an absent one stays absent (untagged).
func TestConversationIDDurableRoundTrip(t *testing.T) {
	a := agentIDFor(t, "alpha")
	b := agentIDFor(t, "beta")
	sentAt := time.Date(2026, 8, 2, 12, 34, 56, 789000000, time.UTC)

	conv, err := store.NewConversationID("peerbus")
	if err != nil {
		t.Fatalf("NewConversationID: %v", err)
	}
	m, err := store.NewMessage(testBusID, a, false, []string{b}, 1, sentAt,
		[]byte("hi"), "k", testTimestampMs, testSignature(t))
	if err != nil {
		t.Fatalf("NewMessage: %v", err)
	}
	m, err = m.WithConversationID(conv)
	if err != nil {
		t.Fatalf("WithConversationID: %v", err)
	}

	// Present on disk, and recovered verbatim.
	rec := m.Record()
	if rec.ConversationID != conv {
		t.Fatalf("Record().ConversationID = %q, want %q", rec.ConversationID, conv)
	}
	raw, err := m.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	got, err := store.Decode(raw)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.ConversationID != conv {
		t.Fatalf("Decode().ConversationID = %q, want %q", got.ConversationID, conv)
	}

	// An untagged message carries none through the round trip.
	untagged, err := store.NewMessage(testBusID, a, false, []string{b}, 2, sentAt,
		[]byte("hi"), "k2", testTimestampMs, testSignature(t))
	if err != nil {
		t.Fatalf("NewMessage(untagged): %v", err)
	}
	if untagged.Record().ConversationID != "" {
		t.Fatalf("untagged message carries a conversation id on disk: %q", untagged.Record().ConversationID)
	}

	// A malformed conversation id off disk is refused (Decode boundary).
	bad := m.Record()
	bad.ConversationID = "not-a-valid-conversation-id"
	if _, err := store.Decode(encodeRecord(t, bad)); err == nil {
		t.Fatal("Decode accepted a record with a malformed conversation id; a value on our disk must be well-formed")
	}
}
