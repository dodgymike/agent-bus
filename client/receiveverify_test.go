package client

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
)

// rehash recomputes Size and ContentSHA256 after a test changed Body, so the
// message passes the read path's integrity check (verifyMessageBody) and
// reaches signature verification. The SIGNATURE is not touched.
func rehash(m Message) Message {
	sum := sha256.Sum256(m.Body)
	m.Size = len(m.Body)
	m.ContentSHA256 = hex.EncodeToString(sum[:])
	return m
}

// TestReceiveRejectsBadSignature is SIGN-9's proof. It drives the REAL
// Client.Read over an httptest bus (the stub answers the session handshake
// with real Ed25519 verification) and asserts each outcome of read-path
// verification:
//
//   - a pinned sender's valid message, local or relayed, is DELIVERED;
//   - a pinned sender's unsigned, tampered, wrong-key, stale-key and
//     re-labelled messages are REJECTED with the right reason, their bodies
//     absent. Re-labelled covers two replays of a verified message under a
//     new local id: with no correlation key (the signed id no longer
//     matches), and with the OLD id as an "origin" correlation key on the
//     READER's own bus, whatever bus label the new local id carries
//     (security gate, SIGN-9). A replay of a message relayed from ANOTHER bus
//     under a new local id still verifies; Inbox deduplicates it on the
//     signed origin id (inbox_origindedupe_test.go, SIGN-9-FU-ORIGIN-DEDUPE);
//   - a message from a sender with NO pinned key is QUARANTINED: not
//     delivered, metadata in Batch.Quarantined, body on disk in the
//     quarantine store;
//   - the cursor advances past all of them.
func TestReceiveRejectsBadSignature(t *testing.T) {
	const (
		alice  = "bus-x.alice-1" // pinned
		bob    = "bus-x.bob-1"   // never pinned
		carolO = "bus-o.carol-1" // pinned, on another bus (relayed)
		poison = "POISON-BODY-SIGN9"
	)
	_, malloryPriv := stubSenderKey("bus-x.mallory-1")
	staleAlicePub, staleAlicePriv := newWedgeKeypair(t)

	good := stubMessage(1, alice, "hello from alice")

	unsigned := stubMessage(2, alice, poison+" unsigned")
	unsigned.Signature = ""

	tampered := stubMessage(3, alice, "original body")
	tampered.Body = []byte(poison + " tampered")
	tampered = rehash(tampered)

	wrongKey := signedWireMessage(t, malloryPriv, 4, alice, poison+" wrong key")
	wrongKey.To = []string{"bus-x.agent-1"}
	wrongKey = resignWith(t, malloryPriv, wrongKey)

	// Signed by alice's PREVIOUS key: valid once, but the pin was replaced
	// (trust remove, then trust add of the new key) before it arrived.
	stale := resignWith(t, staleAlicePriv, stubMessage(5, alice, poison+" stale key"))

	// A valid alice message (signed over id bus-x-1, seq 1) replayed by the
	// bus under a new id and sequence. The id and seq are signed, so it does
	// not verify.
	relabelled := good
	relabelled.MessageID, relabelled.Seq = "bus-x-6", 6

	// The same replay with the old id offered as a relay "origin" on the SAME
	// bus. It would verify (the signature covers bus-x-1), so it must be
	// refused before verification.
	relabelledOrigin := good
	relabelledOrigin.MessageID, relabelledOrigin.Seq, relabelledOrigin.CorrelationKey = "bus-x-11", 11, good.MessageID
	// The same, with the LOCAL id under a bus label the bus chose to differ
	// from the reader's (security gate round 2): the check compares the
	// origin with the READER's bus from its credential, not with the id.
	relabelledUpper := relabelledOrigin
	relabelledUpper.MessageID, relabelledUpper.Seq = "BUS-X-12", 12
	relabelledOther := relabelledOrigin
	relabelledOther.MessageID, relabelledOther.Seq = "zzz-13", 13

	mangled := stubMessage(7, alice, poison+" mangled")
	mangled.Signature = "!!!not-base64!!!"

	short := stubMessage(8, alice, poison+" short")
	short.Signature = base64.StdEncoding.EncodeToString([]byte("too short"))

	unknown := stubMessage(9, bob, "from an unknown sender")

	// A relayed message: local id bus-x-10, origin id bus-o-5 in the
	// correlation key, sender on the origin bus, signed over the origin pair.
	relayed := Message{
		MessageID: "bus-x-10", Seq: 10, CorrelationKey: "bus-o-5",
		From: carolO, To: []string{"bus-x.agent-1"}, BusPath: []string{"bus-o", "bus-x"},
		SentAt: good.SentAt, TimestampMS: 1754130896789, Body: []byte("relayed from carol"),
	}
	relayed = rehash(relayed)
	relayed = stubResign(relayed)

	served := []Message{good, unsigned, tampered, wrongKey, stale, relabelled, mangled, short, unknown, relayed, relabelledOrigin, relabelledUpper, relabelledOther}
	bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
		stubWriteJSON(w, http.StatusOK, Batch{Messages: served, Cursor: "cursor-after-10"})
	})
	bus.NoAutoPin = true

	c := bus.client(t, nil)
	ring, ok := c.Config().KeyRing.(*DirKeyRing)
	if !ok {
		t.Fatalf("default KeyRing is %T, want *DirKeyRing", c.Config().KeyRing)
	}
	// alice: pin the OLD key, remove it, pin the current one — the real
	// key-change sequence (PinIfAbsent reports key_change).
	if _, err := ring.PinIfAbsent(alice, staleAlicePub); err != nil {
		t.Fatalf("pin stale alice: %v", err)
	}
	if _, _, err := ring.Remove(alice); err != nil {
		t.Fatalf("remove stale alice: %v", err)
	}
	alicePub, _ := stubSenderKey(alice)
	if res, err := ring.PinIfAbsent(alice, alicePub); err != nil || res.Outcome != PinKeyChange {
		t.Fatalf("pin alice: outcome %q, err %v; want key_change", res.Outcome, err)
	}
	carolPub, _ := stubSenderKey(carolO)
	if _, err := ring.PinIfAbsent(carolO, carolPub); err != nil {
		t.Fatalf("pin carol: %v", err)
	}

	batch, err := c.Read(context.Background(), ReadOptions{})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	// Delivered: exactly the two valid messages, in order.
	var gotIDs []string
	for _, m := range batch.Messages {
		gotIDs = append(gotIDs, m.MessageID)
		if bytes.Contains(m.Body, []byte(poison)) {
			t.Errorf("a POISON body reached Batch.Messages in %s: %q", m.MessageID, m.Body)
		}
	}
	if strings.Join(gotIDs, ",") != "bus-x-1,bus-x-10" {
		t.Fatalf("delivered %v, want [bus-x-1 bus-x-10] (alice's valid message and carol's relayed one)", gotIDs)
	}

	wantRejected := map[string]RejectionReason{
		"bus-x-2":  RejectedNoSignature,
		"bus-x-3":  RejectedSignatureInvalid,
		"bus-x-4":  RejectedSignatureInvalid,
		"bus-x-5":  RejectedSignatureInvalid,
		"bus-x-6":  RejectedSignatureInvalid,
		"bus-x-7":  RejectedSignatureEncoded,
		"bus-x-8":  RejectedSignatureLength,
		"bus-x-11": RejectedNotCanonical,
		"BUS-X-12": RejectedNotCanonical,
		"zzz-13":   RejectedNotCanonical,
	}
	if len(batch.Rejected) != len(wantRejected) {
		t.Fatalf("Rejected has %d entries, want %d: %+v", len(batch.Rejected), len(wantRejected), batch.Rejected)
	}
	for _, rj := range batch.Rejected {
		want, ok := wantRejected[rj.MessageID]
		if !ok {
			t.Errorf("unexpected rejection %+v", rj)
			continue
		}
		if rj.Reason != want {
			t.Errorf("%s rejected as %q, want %q (detail %q)", rj.MessageID, rj.Reason, want, rj.Detail)
		}
		if rj.From != alice {
			t.Errorf("%s From = %q, want the claimed sender %q", rj.MessageID, rj.From, alice)
		}
		if strings.Contains(rj.Detail, poison) {
			t.Errorf("%s Detail carries the body: %q", rj.MessageID, rj.Detail)
		}
	}

	// Quarantined: bob's message, metadata only, body on disk.
	if len(batch.Quarantined) != 1 {
		t.Fatalf("Quarantined = %+v, want exactly bob's message", batch.Quarantined)
	}
	q := batch.Quarantined[0]
	if q.MessageID != "bus-x-9" || q.From != bob || q.Seq != 9 || q.Size != len(unknown.Body) || q.Fingerprint != "" || q.AlreadyHeld {
		t.Fatalf("quarantine notice = %+v", q)
	}
	held, err := c.Store().Quarantine(QuarantineLimits{}).List(bob)
	if err != nil {
		t.Fatalf("quarantine List: %v", err)
	}
	if len(held) != 1 || held[0].MessageID != "bus-x-9" || string(held[0].Body) != "from an unknown sender" {
		t.Fatalf("quarantine on disk = %+v, want bob's body under bus-x-9", held)
	}

	if batch.Cursor != "cursor-after-10" {
		t.Fatalf("cursor = %q: the cursor must advance past rejected and quarantined messages", batch.Cursor)
	}

	// Reading the same position again re-verifies and does not duplicate the
	// held body (invariant 10: same id, same bytes is a retry).
	again, err := c.Read(context.Background(), ReadOptions{})
	if err != nil {
		t.Fatalf("second Read: %v", err)
	}
	if len(again.Quarantined) != 1 || !again.Quarantined[0].AlreadyHeld {
		t.Fatalf("second read Quarantined = %+v, want the same message reported as already held", again.Quarantined)
	}
	if len(again.Messages) != 2 || len(again.Rejected) != len(wantRejected) {
		t.Fatalf("second read: %d delivered, %d rejected; want the same verdicts", len(again.Messages), len(again.Rejected))
	}
}

// resignWith signs m (after the caller changed covered fields) with priv.
func resignWith(t *testing.T, priv []byte, m Message) Message {
	t.Helper()
	raw, err := signSignedMessage(priv, mustSigningMessage(t, m))
	if err != nil {
		t.Fatalf("signing: %v", err)
	}
	m.Signature = base64.StdEncoding.EncodeToString(raw)
	return m
}
