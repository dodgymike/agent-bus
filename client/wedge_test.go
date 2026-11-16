package client

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// THE WEDGE — SIGN-6(5), and the reason fail-closed applies to the BODY and NOT
// to the CURSOR.
//
// The settled policy, which must not be re-decided here: on verification failure
// the CURSOR ADVANCES, the BODY IS DISCARDED and never handed to the calling
// agent, and the event is RECORDED with which check failed. Blocking the cursor
// on an unverifiable message would hand anyone who can inject a single bad
// message a PERMANENT denial of service against that agent — it would never read
// anything again, from anyone, for the price of one bad message. Discard the
// body, record the event, move on.
//
// # WHAT THIS FILE PROVES (updated for SIGN-9)
//
// Recipient-side verification IS wired into Client.Read (verify.go,
// verifyBatch). drainVerified below drives the SAME per-message check
// (verifyReceivedMessage) in the loop shape the wedge policy needs, so the
// wedge cases here exercise production code. The end-to-end proof through
// Client.Read over an httptest bus, including the quarantine arm for a sender
// with no pinned key, is TestReceiveRejectsBadSignature
// (receiveverify_test.go). TestReadVerifiesReceivedMessages at the bottom of
// this file replaced TestReadDoesNotYetVerifyReceivedMessages, which pinned the
// gap until SIGN-9 closed it.

// wedgeRecipient is the `to` every fixture below is addressed to. It is a
// constant because it is INSIDE the signed bytes: changing it changes the
// canonical encoding, so a fixture that used a different one would simply fail
// to verify for a reason that has nothing to do with the case under test.
const wedgeRecipient = "bus-x.beta-1"

// newWedgeKeypair mints a messaging keypair.
func newWedgeKeypair(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating a messaging keypair: %v", err)
	}
	return pub, priv
}

// signedWireMessage builds one wire-shaped message and SIGNS it with priv,
// through the same encoder a real send uses.
//
// It goes through signSignedMessage rather than hand-assembling bytes for the
// obvious reason: a fixture built by a second encoder proves that the second
// encoder agrees with itself.
func signedWireMessage(t *testing.T, priv ed25519.PrivateKey, seq uint64, from, body string) Message {
	t.Helper()
	sum := sha256.Sum256([]byte(body))
	m := Message{
		MessageID:     fmt.Sprintf("bus-x-%d", seq),
		Seq:           seq,
		From:          from,
		To:            []string{wedgeRecipient},
		BusPath:       []string{"bus-x"},
		SentAt:        time.Now().UTC().Format(time.RFC3339Nano),
		TimestampMS:   1754130896789,
		Size:          len(body),
		ContentSHA256: hex.EncodeToString(sum[:]),
		Body:          []byte(body),
	}
	raw, err := signSignedMessage(priv, mustSigningMessage(t, m))
	if err != nil {
		t.Fatalf("signing the fixture for seq %d: %v", seq, err)
	}
	m.Signature = base64.StdEncoding.EncodeToString(raw)
	return m
}

// mustSigningMessage is signingMessage's two returns collapsed for a fixture
// this file KNOWS is well-formed.
//
// Every fixture here is locally-originated (correlation_key equal to message_id,
// or absent), so the error arm is unreachable — a t.Fatal rather than a rejection
// is therefore correct HERE and would be wrong on the read path, where the
// correlation key is bus-supplied. drainVerified below takes the other branch,
// and relayverify_test.go covers the relayed and malformed-key arms.
func mustSigningMessage(t *testing.T, m Message) signedMessage {
	t.Helper()
	sm, err := m.signingMessage()
	if err != nil {
		t.Fatalf("a locally-originated fixture would not map to its signed fields: %v", err)
	}
	return sm
}

// drainVerified is the read-side policy, written once: verify each message in
// order, hand on the ones that verify, DISCARD the bodies of the ones that do
// not, record why, and ADVANCE PAST BOTH.
//
// The key is resolved from m.From through the ring and from NOTHING ELSE. That
// is the single most abusable property of a detached-signature API: a verifier
// that took the key from beside the signature, or from the bus, would be
// self-signed and worth nothing while every test still passed.
//
// cursor is the sequence the caller would resume after — the thing a wedge would
// freeze.
func drainVerified(ring KeyRing, batch []Message) (delivered []Message, rejected []RejectedMessage, cursor uint64) {
	for _, m := range batch {
		// THE CURSOR MOVES FIRST, unconditionally. Writing it here rather than
		// on each success path is the whole policy in one line: there is no
		// branch below that can leave the cursor behind.
		cursor = m.Seq

		reject := func(reason RejectionReason, detail string) {
			rejected = append(rejected, RejectedMessage{
				MessageID: m.MessageID,
				Seq:       m.Seq,
				// UNPROVEN by definition — the message did not verify, so this
				// is the id the key was looked up under, a lead and never an
				// attribution.
				From:   m.From,
				Reason: reason,
				Detail: detail,
			})
		}

		// The PRODUCTION check (verify.go), the one Client.Read runs. A
		// seam-level copy of it would prove only that the copy agrees with
		// itself. A missing key is rejected here; Read quarantines it instead
		// (TestReceiveRejectsBadSignature covers that arm).
		if reason, verr := verifyReceivedMessage(ring, "", m); reason != "" || verr != nil {
			detail := "verification failed"
			if verr != nil {
				detail = verr.Error()
			}
			reject(reason, detail)
			continue
		}
		delivered = append(delivered, m)
	}
	return delivered, rejected, cursor
}

// TestVerificationSeamCannotBeWedged is the wedge proof.
//
// Each case puts ONE unverifiable message in front of a good one and insists the
// reader still reaches the good one. That ordering is the point: a fail-closed
// implementation that stopped at the first failure would pass every "bad message
// is rejected" test ever written and still be permanently DoS-able.
func TestVerificationSeamCannotBeWedged(t *testing.T) {
	goodPub, goodPriv := newWedgeKeypair(t)
	strangerPub, strangerPriv := newWedgeKeypair(t)

	const (
		trusted   = "bus-x.alpha-1"
		untrusted = "bus-x.stranger-1"
		poison    = "POISON: this body must never reach the caller"
		wanted    = "the good one, which must still arrive"
	)

	for _, tc := range []struct {
		name string
		// bad is built fresh per case so a mutation cannot leak between them.
		bad func(t *testing.T) Message
		// trustStranger records the stranger's key too, for the cases where the
		// failure must NOT be "no trusted key".
		trustStranger bool
		wantReason    RejectionReason
	}{
		{
			// The ORDINARY case today, and it is not an attack: no messaging key
			// is registered at enrolment and CRYPTO-4 does not exist, so on a bus
			// where nobody has exchanged keys EVERY message lands here. If this
			// wedged the cursor, the bus would be unusable out of the box.
			name:       "no trusted key for the sender",
			bad:        func(t *testing.T) Message { return signedWireMessage(t, strangerPriv, 1, untrusted, poison) },
			wantReason: RejectedNoTrustedKey,
		},
		{
			name:          "the signature was made by a different key",
			bad:           func(t *testing.T) Message { return signedWireMessage(t, strangerPriv, 1, trusted, poison) },
			trustStranger: true,
			wantReason:    RejectedSignatureInvalid,
		},
		{
			name: "the signature is corrupted in flight",
			bad: func(t *testing.T) Message {
				m := signedWireMessage(t, goodPriv, 1, trusted, poison)
				raw, err := base64.StdEncoding.DecodeString(m.Signature)
				if err != nil {
					t.Fatalf("decoding the fixture signature: %v", err)
				}
				raw[0] ^= 0xFF
				m.Signature = base64.StdEncoding.EncodeToString(raw)
				return m
			},
			wantReason: RejectedSignatureInvalid,
		},
		{
			name: "the body was tampered with after signing",
			bad: func(t *testing.T) Message {
				m := signedWireMessage(t, goodPriv, 1, trusted, "innocuous")
				m.Body = []byte(poison)
				return m
			},
			wantReason: RejectedSignatureInvalid,
		},
		{
			// The exact case SIGN-6 exists to close. "Unsigned" must never read
			// as "unsigned but fine", and it must not wedge either.
			name: "the signature was stripped",
			bad: func(t *testing.T) Message {
				m := signedWireMessage(t, goodPriv, 1, trusted, poison)
				m.Signature = ""
				return m
			},
			wantReason: RejectedNoSignature,
		},
		{
			name: "the signature is 63 bytes",
			bad: func(t *testing.T) Message {
				m := signedWireMessage(t, goodPriv, 1, trusted, poison)
				raw, err := base64.StdEncoding.DecodeString(m.Signature)
				if err != nil {
					t.Fatalf("decoding the fixture signature: %v", err)
				}
				m.Signature = base64.StdEncoding.EncodeToString(raw[:SignatureSize-1])
				return m
			},
			wantReason: RejectedSignatureLength,
		},
		{
			name: "the signature is 65 bytes",
			bad: func(t *testing.T) Message {
				m := signedWireMessage(t, goodPriv, 1, trusted, poison)
				raw, err := base64.StdEncoding.DecodeString(m.Signature)
				if err != nil {
					t.Fatalf("decoding the fixture signature: %v", err)
				}
				m.Signature = base64.StdEncoding.EncodeToString(append(raw, 0x00))
				return m
			},
			wantReason: RejectedSignatureLength,
		},
		{
			name: "the signature is not base64 at all",
			bad: func(t *testing.T) Message {
				m := signedWireMessage(t, goodPriv, 1, trusted, poison)
				m.Signature = "not base64 !!!"
				return m
			},
			wantReason: RejectedSignatureEncoded,
		},
		{
			// A BROADCAST. It has an empty recipient set, so it has no canonical
			// audience under signing format v1 and cannot be canonicalized —
			// which means it can never be verified, which means it must never be
			// delivered, and it must not wedge the cursor either. SIGN-3 settles
			// what a broadcast's audience is.
			name: "a broadcast, which has no canonical audience under format v1",
			bad: func(t *testing.T) Message {
				m := signedWireMessage(t, goodPriv, 1, trusted, poison)
				m.Broadcast = true
				m.To = nil
				return m
			},
			wantReason: RejectedNotCanonical,
		},
		{
			name: "the seq disagrees with the sequence inside the message id",
			bad: func(t *testing.T) Message {
				m := signedWireMessage(t, goodPriv, 1, trusted, poison)
				m.Seq = 99
				return m
			},
			wantReason: RejectedNotCanonical,
		},
		{
			name: "the sender belongs to a different bus than minted the id",
			bad: func(t *testing.T) Message {
				m := signedWireMessage(t, goodPriv, 1, trusted, poison)
				m.From = "bus-elsewhere.alpha-1"
				return m
			},
			// The key is looked up under the CLAIMED sender, and no key is held
			// for a stranger on another bus — so this fails at the trust-store
			// step, before the origin binding is ever reached. That ordering is
			// itself worth pinning: the lookup must use the id in the message and
			// nothing else.
			wantReason: RejectedNoTrustedKey,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ring := NewDirKeyRing(t.TempDir())
			if err := ring.Trust(trusted, goodPub); err != nil {
				t.Fatalf("seeding the trust store: %v", err)
			}
			if tc.trustStranger {
				if err := ring.Trust(untrusted, strangerPub); err != nil {
					t.Fatalf("seeding the trust store: %v", err)
				}
			}

			bad := tc.bad(t)
			good := signedWireMessage(t, goodPriv, 2, trusted, wanted)

			delivered, rejected, cursor := drainVerified(ring, []Message{bad, good})

			// (1) PROGRESS. The cursor is past BOTH messages. A reader that
			// stopped at the bad one would report cursor 1 and never advance
			// again — a permanent DoS for the price of one injected message.
			if cursor != good.Seq {
				t.Fatalf("cursor = %d, want %d: the reader WEDGED on an unverifiable message and will never make progress again", cursor, good.Seq)
			}

			// (2) THE GOOD MESSAGE ARRIVED.
			if len(delivered) != 1 {
				t.Fatalf("delivered %d messages, want exactly the good one; %+v", len(delivered), delivered)
			}
			if string(delivered[0].Body) != wanted {
				t.Fatalf("delivered body = %q, want %q", delivered[0].Body, wanted)
			}
			if delivered[0].Seq != good.Seq {
				t.Fatalf("delivered seq %d, want %d", delivered[0].Seq, good.Seq)
			}

			// (3) THE BAD BODY WAS NEVER HANDED OVER. Not flagged, not
			// accompanied by a warning — ABSENT. A body that reaches an agent has
			// been acted on whatever the warning beside it said.
			for _, m := range delivered {
				if strings.Contains(string(m.Body), poison) {
					t.Fatalf("the unverifiable body reached the caller: %q", m.Body)
				}
			}

			// (4) THE EVENT WAS RECORDED, naming WHICH check failed — and
			// carrying no body.
			if len(rejected) != 1 {
				t.Fatalf("recorded %d rejections, want exactly 1: a discard that is not recorded is a silent discard", len(rejected))
			}
			r := rejected[0]
			if r.Reason != tc.wantReason {
				t.Errorf("reason = %q, want %q (detail: %s)", r.Reason, tc.wantReason, r.Detail)
			}
			if r.MessageID != bad.MessageID || r.Seq != bad.Seq {
				t.Errorf("the rejection names %q/%d, want the offending %q/%d", r.MessageID, r.Seq, bad.MessageID, bad.Seq)
			}
			if r.Detail == "" {
				t.Error("the rejection carries no detail; an operator cannot investigate a bare reason code")
			}
			if strings.Contains(r.Detail, poison) {
				t.Errorf("the rejection's detail leaks the discarded body: %q", r.Detail)
			}
		})
	}
}

// TestVerificationSeamSurvivesAnAllBadBatch is the degenerate case of the same
// property: EVERY message unverifiable.
//
// This is not hypothetical, it is the state of the world today — no messaging
// key is registered at enrolment, so before any out-of-band exchange every
// sender is unverifiable. The cursor must still reach the end of the batch, or a
// fresh agent's first poll wedges it for ever and it never sees the message that
// arrives after somebody finally calls Client.TrustPeer.
func TestVerificationSeamSurvivesAnAllBadBatch(t *testing.T) {
	_, strangerPriv := newWedgeKeypair(t)
	ring := NewDirKeyRing(t.TempDir()) // trusts NOBODY

	batch := []Message{
		signedWireMessage(t, strangerPriv, 1, "bus-x.stranger-1", "one"),
		signedWireMessage(t, strangerPriv, 2, "bus-x.stranger-1", "two"),
		signedWireMessage(t, strangerPriv, 3, "bus-x.stranger-1", "three"),
	}
	delivered, rejected, cursor := drainVerified(ring, batch)

	if cursor != 3 {
		t.Fatalf("cursor = %d, want 3: an agent that trusts nobody must still make progress, or its very first poll wedges it permanently", cursor)
	}
	if len(delivered) != 0 {
		t.Fatalf("delivered %d messages from a trust store holding no keys; every one of them is unverifiable", len(delivered))
	}
	if len(rejected) != 3 {
		t.Fatalf("recorded %d rejections, want 3: every discard is recorded", len(rejected))
	}
	for _, r := range rejected {
		if r.Reason != RejectedNoTrustedKey {
			t.Errorf("reason = %q for %s, want %q", r.Reason, r.MessageID, RejectedNoTrustedKey)
		}
	}

	t.Run("a nil KeyRing trusts nobody and still does not wedge", func(t *testing.T) {
		delivered, rejected, cursor := drainVerified(nil, batch)
		if cursor != 3 {
			t.Fatalf("cursor = %d, want 3", cursor)
		}
		if len(delivered) != 0 || len(rejected) != 3 {
			t.Fatalf("delivered %d / rejected %d, want 0 / 3: a nil ring means \"trusts nobody\", never \"trusts everybody\"", len(delivered), len(rejected))
		}
	})
}

// TestVerifySignedMessageDoesNotPanicOnMalformedPublicKey is SIGN-2's named
// acceptance criterion, on the CLIENT's mirrored verifier.
//
// crypto/ed25519.Verify PANICS when len(publicKey) != 32. It does not return
// false. That asymmetry is a remote denial of service the moment a key reaches
// this path from anywhere an attacker or a damaged disk influences: a MALFORMED
// SIGNATURE is handled safely and returns false, while a MALFORMED KEY takes the
// process down. internal/signing.Verify pins this on the server side; the
// mirrored client-side verifier needs its own, because the mirror is where a
// re-ordering would go unnoticed.
//
// The order inside verifySignedMessage is load-bearing and this test is what
// keeps it: KEY LENGTH FIRST, before the signature length, before
// canonicalization, before ed25519.Verify.
func TestVerifySignedMessageDoesNotPanicOnMalformedPublicKey(t *testing.T) {
	_, priv := newWedgeKeypair(t)
	m := signedWireMessage(t, priv, 1, "bus-x.alpha-1", "hello")
	sig, err := base64.StdEncoding.DecodeString(m.Signature)
	if err != nil {
		t.Fatalf("decoding the fixture signature: %v", err)
	}

	for _, tc := range []struct {
		name string
		pub  ed25519.PublicKey
	}{
		{name: "nil", pub: nil},
		{name: "empty", pub: ed25519.PublicKey{}},
		{name: "one byte short", pub: make([]byte, MessagingPublicKeySize-1)},
		{name: "one byte long", pub: make([]byte, MessagingPublicKeySize+1)},
		{name: "a single byte", pub: ed25519.PublicKey{0x01}},
		// The shape an operator produces by pasting a PRIVATE key, or by
		// pasting a signature, into Client.TrustPeer.
		{name: "a 64-byte value", pub: make([]byte, 64)},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("verifySignedMessage PANICKED on a %d-byte public key: %v\n"+
						"ed25519.Verify panics rather than returning false on a wrong-size key, so this is a remote DoS: "+
						"the key must be length-checked BEFORE it reaches crypto/ed25519", len(tc.pub), r)
				}
			}()
			reason, err := verifySignedMessage(tc.pub, mustSigningMessage(t, m), sig)
			if reason != RejectedMalformedKey {
				t.Fatalf("reason = %q, want %q: a damaged trust store is an OPERATOR fault and must not be reported as an attack", reason, RejectedMalformedKey)
			}
			if err == nil {
				t.Fatal("a malformed key was rejected with a nil error; a nil error is the ONLY outcome on which a caller may deliver the body")
			}
		})
	}

	// The control: with the RIGHT key the same fixture verifies. Without it the
	// table above would pass against a verifier that rejected everything.
	t.Run("control: the correct key verifies", func(t *testing.T) {
		pub := priv.Public().(ed25519.PublicKey)
		reason, err := verifySignedMessage(pub, mustSigningMessage(t, m), sig)
		if reason != "" || err != nil {
			t.Fatalf("the fixture does not verify under its own key: reason %q, err %v", reason, err)
		}
	})
}

// TestReadVerifiesReceivedMessages is the INVERSION of the former
// TestReadDoesNotYetVerifyReceivedMessages, which pinned the gap that
// Client.Read handed every message to the caller without calling
// verifySignedMessage. SIGN-9 closed it, and that test went RED as it said it
// would. This asserts the closed state on the same fixture:
//
//   - an UNSIGNED message from a sender with NO pinned key is not delivered:
//     its body goes to the quarantine and only metadata to Batch.Quarantined;
//   - the same unsigned message from a sender whose key IS pinned is rejected
//     with no_signature, and its body is discarded;
//   - in both cases the cursor advances.
//
// Do not delete it: it is the record that the read path verifies.
func TestReadVerifiesReceivedMessages(t *testing.T) {
	unsigned := stubMessage(1, "bus-x.stranger-1", "nobody signed this")
	unsigned.Signature = ""
	unsigned.TimestampMS = 0

	for _, tc := range []struct {
		name string
		pin  bool
	}{
		{name: "sender with no pinned key: quarantined", pin: false},
		{name: "pinned sender: rejected", pin: true},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
				stubWriteJSON(w, http.StatusOK, Batch{Messages: []Message{unsigned}, Cursor: "cursor-1"})
			})
			ring := NewDirKeyRing(t.TempDir())
			if tc.pin {
				pub, _ := stubSenderKey(unsigned.From)
				if _, err := ring.PinIfAbsent(unsigned.From, pub); err != nil {
					t.Fatalf("PinIfAbsent: %v", err)
				}
			}
			c := bus.client(t, func(cfg *Config) { cfg.KeyRing = ring })

			batch, err := c.Read(context.Background(), ReadOptions{})
			if err != nil {
				t.Fatalf("Read: %v", err)
			}
			if len(batch.Messages) != 0 {
				t.Fatalf("Read DELIVERED an unsigned message (%q): the read path is not verifying", batch.Messages[0].Body)
			}
			if batch.Cursor != "cursor-1" {
				t.Fatalf("cursor = %q, want cursor-1: the cursor must advance past an unverifiable message", batch.Cursor)
			}
			if tc.pin {
				if len(batch.Rejected) != 1 || batch.Rejected[0].Reason != RejectedNoSignature || len(batch.Quarantined) != 0 {
					t.Fatalf("Rejected = %+v, Quarantined = %+v; want one %q rejection and nothing quarantined", batch.Rejected, batch.Quarantined, RejectedNoSignature)
				}
				return
			}
			if len(batch.Quarantined) != 1 || batch.Quarantined[0].MessageID != unsigned.MessageID || len(batch.Rejected) != 0 {
				t.Fatalf("Quarantined = %+v, Rejected = %+v; want the message quarantined and nothing rejected", batch.Quarantined, batch.Rejected)
			}
		})
	}
}
