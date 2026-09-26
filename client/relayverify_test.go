package client

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

const (
	relayVerifyOriginBus = "bus-origin"
	relayVerifyLocalBus  = "bus-dest"
	relayVerifySender    = relayVerifyOriginBus + ".alice-1"
	relayVerifyRecipient = relayVerifyLocalBus + ".beta-1"
	relayVerifyOriginID  = relayVerifyOriginBus + "-7"
	relayVerifyOriginSeq = 7
	relayVerifyLocalID   = relayVerifyLocalBus + "-99"
	relayVerifyLocalSeq  = 99
	relayVerifyStamp     = 1754130896789
)

// relayedWireMessage is one message as a DESTINATION bus serves it after a relay
// hop: a LOCAL message_id/seq that this bus minted (invariant 1 — every bus
// mints its own), and a correlation_key carrying the ORIGIN bus's id.
func relayedWireMessage(body string) Message {
	return Message{
		MessageID:      relayVerifyLocalID,
		Seq:            relayVerifyLocalSeq,
		CorrelationKey: relayVerifyOriginID,
		From:           relayVerifySender,
		To:             []string{relayVerifyRecipient},
		BusPath:        []string{relayVerifyOriginBus, relayVerifyLocalBus},
		TimestampMS:    relayVerifyStamp,
		Body:           []byte(body),
	}
}

// relayVerifyOriginPreimage is the signed field set the SENDER covered on the
// origin bus, before any hop existed. It is spelled out here rather than taken
// from signingMessage because signingMessage is the thing under test.
//
// It mirrors internal/relay/signed.go's RelayedMessage.CanonicalBytes field for
// field: MessageID is the ORIGIN id, Sequence is the ORIGIN sequence, and the
// destination bus's local pair appears nowhere.
func relayVerifyOriginPreimage(m Message) signedMessage {
	return signedMessage{
		MessageID:          relayVerifyOriginID,
		Sequence:           relayVerifyOriginSeq,
		Sender:             m.From,
		Recipients:         m.To,
		TimestampUnixMilli: m.TimestampMS,
		Body:               m.Body,
	}
}

func relayVerifyKeypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating a messaging keypair: %v", err)
	}
	return pub, priv
}

func TestRelayedMessageSignatureVerifies(t *testing.T) {
	pub, priv := relayVerifyKeypair(t)

	t.Run("relayed", func(t *testing.T) {
		m := relayedWireMessage("a message that crossed a relay hop")
		sig, err := signSignedMessage(priv, relayVerifyOriginPreimage(m))
		if err != nil {
			t.Fatalf("signing the origin preimage: %v", err)
		}
		m.Signature = base64.StdEncoding.EncodeToString(sig)

		sm, err := m.signingMessage()
		if err != nil {
			t.Fatalf("mapping a relayed message to its signed fields: %v", err)
		}
		if sm.MessageID != relayVerifyOriginID {
			t.Errorf("signingMessage().MessageID = %q, want the ORIGIN id %q", sm.MessageID, relayVerifyOriginID)
		}
		if sm.Sequence != relayVerifyOriginSeq {
			t.Errorf("signingMessage().Sequence = %d, want the ORIGIN sequence %d", sm.Sequence, uint64(relayVerifyOriginSeq))
		}
		reason, verr := verifySignedMessage(pub, sm, sig)
		if reason != "" || verr != nil {
			t.Fatalf("a relayed message's signature did not verify: reason=%q err=%v", reason, verr)
		}
	})

	t.Run("local", func(t *testing.T) {
		m := Message{
			MessageID:      "bus-x-42",
			Seq:            42,
			CorrelationKey: "bus-x-42",
			From:           "bus-x.alice-1",
			To:             []string{"bus-x.beta-1"},
			BusPath:        []string{"bus-x"},
			TimestampMS:    relayVerifyStamp,
			Body:           []byte("a message that never left its bus"),
		}
		sm, err := m.signingMessage()
		if err != nil {
			t.Fatalf("mapping a local message to its signed fields: %v", err)
		}
		if sm.MessageID != m.MessageID || sm.Sequence != m.Seq {
			t.Errorf("signingMessage() = %q/%d, want the LOCAL pair %q/%d", sm.MessageID, sm.Sequence, m.MessageID, m.Seq)
		}
		sig, serr := signSignedMessage(priv, sm)
		if serr != nil {
			t.Fatalf("signing a local message: %v", serr)
		}
		reason, verr := verifySignedMessage(pub, sm, sig)
		if reason != "" || verr != nil {
			t.Fatalf("a local message's signature did not verify: reason=%q err=%v", reason, verr)
		}
	})

	t.Run("relayed signed over the LOCAL pair does not verify", func(t *testing.T) {
		m := relayedWireMessage("signed over the wrong pair")
		wrong, err := signSignedMessage(priv, signedMessage{
			MessageID:          relayVerifyLocalID,
			Sequence:           relayVerifyLocalSeq,
			Sender:             relayVerifyLocalBus + ".alice-1",
			Recipients:         m.To,
			TimestampUnixMilli: m.TimestampMS,
			Body:               m.Body,
		})
		if err != nil {
			t.Fatalf("signing the local-pair preimage: %v", err)
		}
		sm, smerr := m.signingMessage()
		if smerr != nil {
			t.Fatalf("mapping a relayed message to its signed fields: %v", smerr)
		}
		reason, verr := verifySignedMessage(pub, sm, wrong)
		if reason != RejectedSignatureInvalid {
			t.Fatalf("reason = %q (err=%v), want %q: a signature over the DESTINATION bus's pair must not be accepted for a relayed message", reason, verr, RejectedSignatureInvalid)
		}
	})

	// A MALFORMED correlation key is REFUSED, never defaulted. Each case below
	// would otherwise be a candidate for a "best effort" sequence — 0, the local
	// Seq, or a re-spelled number — and any of those produces a preimage nobody
	// signed while looking like a working verifier.
	t.Run("a malformed correlation key is refused", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			key  string
			want string
		}{
			{"no separator", "notamessageid", "has no \"-\" separator"},
			{"an empty sequence half", relayVerifyOriginBus + "-", "is empty"},
			{"a leading zero", relayVerifyOriginBus + "-007", "leading zero"},
			{"a signed sequence", relayVerifyOriginBus + "-+7", "decimal digits only"},
			{"whitespace in the sequence", relayVerifyOriginBus + "- 7", "decimal digits only"},
			{"sequence 0, which is never allocated", relayVerifyOriginBus + "-0", "sequence 0 is never allocated"},
			{"a bus id with a dot", "bus.origin-7", "must match"},
			{"past 64 bits", relayVerifyOriginBus + "-18446744073709551616", "not a 64-bit decimal number"},
			{"oversized", strings.Repeat("b", maxSignedMessageIDLen) + "-7", "is not echoed here because it is oversized"},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				m := relayedWireMessage("a relayed message with a malformed correlation key")
				m.CorrelationKey = tc.key
				sm, err := m.signingMessage()
				if err == nil {
					t.Fatalf("signingMessage accepted correlation key %q and returned %q/%d; a malformed key must be refused, not defaulted",
						tc.key, sm.MessageID, sm.Sequence)
				}
				if !errors.Is(err, errNotCanonical) {
					t.Errorf("error does not wrap errNotCanonical: %v", err)
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("error = %v, want it to mention %q", err, tc.want)
				}
				if sm.MessageID != "" || sm.Sequence != 0 || sm.Sender != "" || sm.Recipients != nil || sm.TimestampUnixMilli != 0 || sm.Body != nil {
					t.Errorf("a refused mapping returned fields %+v; it must return nothing to sign or verify", sm)
				}
			})
		}
	})

	// The correlation key is bus-supplied, so an absent one must not be guessed
	// past. An older bus that sends none leaves a relayed message on the LOCAL
	// arm, where the origin-binding check refuses it — the fail-closed direction,
	// not a verification against an invented origin id.
	t.Run("an absent correlation key does not invent an origin id", func(t *testing.T) {
		m := relayedWireMessage("a relayed message from a bus that predates correlation_key")
		m.CorrelationKey = ""
		sm, err := m.signingMessage()
		if err != nil {
			t.Fatalf("mapping with no correlation key: %v", err)
		}
		if sm.MessageID != relayVerifyLocalID || sm.Sequence != relayVerifyLocalSeq {
			t.Fatalf("signingMessage() = %q/%d, want the LOCAL pair %q/%d untouched",
				sm.MessageID, sm.Sequence, relayVerifyLocalID, uint64(relayVerifyLocalSeq))
		}
		if _, cerr := canonicalize(sm); cerr == nil {
			t.Fatal("canonicalization succeeded; a relayed message with no correlation key must be refused by the origin binding, never verified")
		}
	})
}
