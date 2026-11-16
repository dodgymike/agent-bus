package client

import (
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// Read-path verification (SIGN-9).
//
// Every message the bus delivers is checked against the key the trust store
// pins for its sender before it reaches a caller. There are three outcomes:
//
//   - VERIFIED: the message stays in Batch.Messages.
//   - NO PINNED KEY for the sender: the body goes to the quarantine
//     (quarantine.go, PLUGIN-52) and only metadata goes to Batch.Quarantined.
//     DECISIONS.md "2026-11-15 — Sender trust", user decision (a).
//   - A PINNED KEY and any failure (unsigned, mangled signature, not
//     canonicalizable, a signature that does not verify): the body is
//     discarded and the message is reported in Batch.Rejected.
//
// In every case the CURSOR ADVANCES past the message (the wedge policy in
// wedge_test.go): blocking it would let one bad message stop this agent from
// reading anything again. Nothing here disconnects (invariant 10): a message
// that fails verification is not a protocol violation by this client.
//
// There is no switch that turns any of this off (keyring.go, PLUGIN-50: no
// verification-optional mode, no --insecure). A test that needs a message
// delivered pins the sender's key; it does not skip the check.
//
// Invariant 9: this file adds callers of verifySignedMessage
// (crypto/ed25519.Verify) and nothing else. No hashing, no new construction.

// verifyReceivedMessage checks one delivered message against the key pinned
// for its sender. A "" reason with a nil error is the ONLY outcome on which
// the body may reach the caller.
//
// RejectedNoTrustedKey means "no key is pinned for m.From"; the caller
// quarantines the body instead of discarding it. Every other reason rejects.
//
// THE KEY COMES FROM m.From THROUGH ring AND FROM NOTHING ELSE (see
// verifySignedMessage, "WHICH KEY"). For a RELAYED message m.From is the
// ORIGIN sender and signingMessage binds the origin message id, so a relayed
// message is verified exactly as a local one (SIGN-7). The bus-level relay
// attestation (internal/relay) is a separate check and is not repeated here.
//
// ownBus is the READER's bus id, taken from this client's own credential
// (never from the message). "" means unknown; the replay check below then
// falls back to the bus named in the message id.
func verifyReceivedMessage(ring KeyRing, ownBus string, m Message) (RejectionReason, error) {
	// An unqualified sender can never verify (validateSignedMessage requires
	// the sender's bus to have minted the id), and it is not a name a trust
	// store can hold. Refuse it before the lookup so a bad id is not reported
	// as a damaged trust store.
	if _, err := qualifyingBusID(m.From); err != nil {
		return RejectedNotCanonical, fmt.Errorf("the sender id is not a fully-qualified agent id: %v", err)
	}
	// A correlation key that differs from the message id marks a RELAYED
	// message, and the signature then covers the ORIGIN id, not the local one.
	// An origin on the READER's own bus is impossible for an honest bus: a
	// message the reader's bus originated has correlation key == message id,
	// and loop prevention stops a relayed message returning to its origin.
	// Without this check the bus could re-serve a verified message under a
	// fresh local id with the old id as its "origin", and it would verify and
	// be delivered again under an id no dedupe has seen (security gate,
	// SIGN-9). The comparison is against ownBus from the reader's credential,
	// not against the bus label inside m.MessageID, which the bus chooses.
	// A replay of a message relayed from ANOTHER bus under a new local id is
	// not caught here; deduplicating on the signed origin id is the follow-up
	// SIGN-9-FU-ORIGIN-DEDUPE.
	if m.CorrelationKey != "" && m.CorrelationKey != m.MessageID {
		if originBus, _, oerr := parseSignedMessageID(m.CorrelationKey); oerr == nil {
			home := ownBus
			if home == "" {
				home, _, _ = parseSignedMessageID(m.MessageID)
			}
			if home != "" && strings.EqualFold(originBus, home) {
				return RejectedNotCanonical, fmt.Errorf("the correlation key %s names this reader's own bus %s but differs from the message id %s; a message this bus originated carries its own id as its correlation key",
					safeText(m.CorrelationKey, 90), safeText(home, 64), safeText(m.MessageID, 90))
			}
		}
	}
	if ring == nil {
		// Fail closed: a nil ring trusts nobody (Config.KeyRing).
		return RejectedNoTrustedKey, fmt.Errorf("%w: %s", ErrNoTrustedKey, safeText(m.From, 60))
	}
	pub, err := ring.MessagingKey(m.From)
	if errors.Is(err, ErrNoTrustedKey) {
		return RejectedNoTrustedKey, err
	}
	if err != nil {
		// The pin exists but cannot be used: a damaged or unreadable trust
		// store entry. An operator fault, reported as such.
		return RejectedMalformedKey, err
	}

	sig, err := base64.StdEncoding.Strict().DecodeString(m.Signature)
	if err != nil {
		return RejectedSignatureEncoded, errors.New("the signature is not standard base64")
	}
	sm, err := m.signingMessage()
	if err != nil {
		return RejectedNotCanonical, err
	}
	return verifySignedMessage(pub, sm, sig)
}

// maxRejectionDetail bounds RejectedMessage.Detail.
const maxRejectionDetail = 300

// verifyBatch applies verifyReceivedMessage to every message in b, in order,
// and splits b.Messages into delivered, quarantined and rejected. b has
// already passed validateBatch, so every id in it is printable and bounded.
func (c *Client) verifyBatch(b *Batch) {
	ring := c.keyRing()
	// The reader's own bus, from its credential (never from the batch). Read
	// has just authenticated, so the credential is normally present; if it is
	// not, verifyReceivedMessage falls back to the message id's bus.
	ownBus := ""
	if cred, err := c.credential(); err == nil {
		ownBus, _ = qualifyingBusID(cred.AgentID)
	}
	in := b.Messages
	delivered := make([]Message, 0, len(in))
	rawPos := make([]int, 0, len(in))

	for i, m := range in {
		reason, verr := verifyReceivedMessage(ring, ownBus, m)
		if reason == "" && verr == nil {
			delivered = append(delivered, m)
			rawPos = append(rawPos, i)
			continue
		}
		if reason == "" {
			// verifySignedMessage never does this; refuse rather than
			// deliver on an outcome the contract does not define.
			reason = RejectedSignatureInvalid
		}
		if reason == RejectedNoTrustedKey {
			// Held in the quarantine, or (if that failed) recorded as a
			// rejection by quarantineReceived itself. Either way, not here.
			c.quarantineReceived(b, m)
			continue
		}
		detail := "verification failed"
		if verr != nil {
			detail = verr.Error()
		}
		b.Rejected = append(b.Rejected, RejectedMessage{
			MessageID: m.MessageID,
			Seq:       m.Seq,
			From:      m.From,
			Reason:    reason,
			Detail:    safeText(detail, maxRejectionDetail),
		})
	}
	b.Messages = delivered
	b.rawPos = rawPos
}

// quarantineReceived holds m's body in the quarantine and records a
// QuarantineNotice in b. It reports whether the body was held. When it was
// not, the body is discarded and m is recorded in b.Rejected with reason
// no_trusted_key and the cause — fail closed, never delivered, and the cursor
// still advances (a store that cannot be written must not wedge the reader).
func (c *Client) quarantineReceived(b *Batch, m Message) bool {
	var store *QuarantineStore
	if c.store != nil {
		store = c.quarantineStore()
	}
	if store == nil {
		b.Rejected = append(b.Rejected, RejectedMessage{
			MessageID: m.MessageID, Seq: m.Seq, From: m.From, Reason: RejectedNoTrustedKey,
			Detail: "no trusted key is pinned for this sender and this client has no store to quarantine the body in; the body was discarded",
		})
		return false
	}
	res, err := store.Put(m.From, m.MessageID, m.Body)
	// Put reports every prune it made, even alongside an error.
	b.QuarantinePruned = append(b.QuarantinePruned, res.Pruned...)
	if err != nil && !res.Stored {
		store.warn("", "message %s from %s: no trusted key is pinned for the sender and the body could NOT be quarantined (%v); the body was discarded",
			safeText(m.MessageID, 60), safeText(m.From, 60), safeText(err.Error(), maxRejectionDetail))
		b.Rejected = append(b.Rejected, RejectedMessage{
			MessageID: m.MessageID, Seq: m.Seq, From: m.From, Reason: RejectedNoTrustedKey,
			Detail: safeText("no trusted key is pinned for this sender and the body could not be quarantined, so it was discarded: "+err.Error(), maxRejectionDetail),
		})
		return false
	}
	if err != nil {
		// Stored, but the prune after it failed. The body is held; the prune
		// failure is reported and the next Put or Prune retries it.
		store.warn("", "message %s from %s was quarantined, but enforcing the quarantine bounds afterwards failed: %v",
			safeText(m.MessageID, 60), safeText(m.From, 60), safeText(err.Error(), maxRejectionDetail))
	}
	b.Quarantined = append(b.Quarantined, QuarantineNotice{
		MessageID:   m.MessageID,
		Seq:         m.Seq,
		From:        m.From,
		SentAt:      m.SentAt,
		Size:        len(m.Body),
		AlreadyHeld: res.Duplicate,
	})
	return true
}
