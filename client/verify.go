package client

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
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
//     discarded and the message is reported in Batch.Rejected. If the bus
//     now attests a different key for that sender, the reason is key_changed
//     (PLUGIN-60, "Sender-key check" below); the pin is never changed.
//   - NOT ADDRESSED TO THE READER: the message verified, or its sender has no
//     pin, but its To list does not contain the reader's exact
//     fully-qualified id (releaseAddressedTo). The body is discarded and the
//     message is reported in Batch.Rejected as not_addressed_to_reader; it is
//     never quarantined (SIGN-9-FU-READ-RECIPIENT).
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
	reason, _, err := verifyReceivedMessageKey(ring, ownBus, m)
	return reason, err
}

// verifyReceivedMessageKey is verifyReceivedMessage that also returns the
// pinned key the message was checked against. pin is non-nil exactly when a
// usable key was pinned for m.From, so a non-"" reason with a non-nil pin
// means "a pinned sender's message failed verification", the case the
// key-change check (PLUGIN-60) applies to.
func verifyReceivedMessageKey(ring KeyRing, ownBus string, m Message) (RejectionReason, ed25519.PublicKey, error) {
	// An unqualified sender can never verify (validateSignedMessage requires
	// the sender's bus to have minted the id), and it is not a name a trust
	// store can hold. Refuse it before the lookup so a bad id is not reported
	// as a damaged trust store.
	if _, err := qualifyingBusID(m.From); err != nil {
		return RejectedNotCanonical, nil, fmt.Errorf("the sender id is not a fully-qualified agent id: %v", err)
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
	// not caught here: it verifies. Inbox deduplicates it on the signed origin
	// id (Message.DedupeKey, SIGN-9-FU-ORIGIN-DEDUPE); a Watch or Read caller
	// that deduplicates must key on DedupeKey too.
	if m.CorrelationKey != "" && m.CorrelationKey != m.MessageID {
		if originBus, _, oerr := parseSignedMessageID(m.CorrelationKey); oerr == nil {
			home := ownBus
			if home == "" {
				home, _, _ = parseSignedMessageID(m.MessageID)
			}
			if home != "" && strings.EqualFold(originBus, home) {
				return RejectedNotCanonical, nil, fmt.Errorf("the correlation key %s names this reader's own bus %s but differs from the message id %s; a message this bus originated carries its own id as its correlation key",
					safeText(m.CorrelationKey, 90), safeText(home, 64), safeText(m.MessageID, 90))
			}
		}
	}
	if ring == nil {
		// Fail closed: a nil ring trusts nobody (Config.KeyRing).
		return RejectedNoTrustedKey, nil, fmt.Errorf("%w: %s", ErrNoTrustedKey, safeText(m.From, 60))
	}
	pub, err := ring.MessagingKey(m.From)
	if errors.Is(err, ErrNoTrustedKey) {
		return RejectedNoTrustedKey, nil, err
	}
	if err != nil {
		// The pin exists but cannot be used: a damaged or unreadable trust
		// store entry. An operator fault, reported as such.
		return RejectedMalformedKey, nil, err
	}

	sig, err := base64.StdEncoding.Strict().DecodeString(m.Signature)
	if err != nil {
		return RejectedSignatureEncoded, pub, errors.New("the signature is not standard base64")
	}
	sm, err := m.signingMessage()
	if err != nil {
		return RejectedNotCanonical, pub, err
	}
	reason, verr := verifySignedMessage(pub, sm, sig)
	return reason, pub, verr
}

// maxRejectionDetail bounds RejectedMessage.Detail.
const maxRejectionDetail = 300

// verifyBatch applies verifyReceivedMessage to every message in b, in order,
// and splits b.Messages into delivered, quarantined and rejected. b has
// already passed validateBatch, so every id in it is printable and bounded.
//
// ctx is the CALLER's context (not the poll's). It is used only to bound the
// key-bundle fetches of the sender-key check (senderKeyChecks).
func (c *Client) verifyBatch(ctx context.Context, b *Batch) {
	ring := c.keyRing()
	// One budget per Read, unless the caller (Client.Inbox) put a shared one
	// in ctx for all the Reads of one call (PLUGIN-60-FU-INBOX-BUDGET).
	keys := c.sharedSenderKeyChecks(ctx)
	if keys == nil {
		keys = c.newSenderKeyChecks(ctx)
	}
	// The reader's own bus, from its credential (never from the batch). Read
	// has just authenticated, so the credential is normally present; if it is
	// not, verifyReceivedMessage falls back to the message id's bus.
	//
	// self is the reader's fully-qualified id from the same credential, for
	// the recipient check (SIGN-9-FU-READ-RECIPIENT). If the credential
	// cannot be resolved, self is "" and releaseAddressedTo matches nobody:
	// every addressed message is rejected rather than delivered unchecked.
	ownBus, self := "", ""
	if cred, err := c.credential(); err == nil {
		ownBus, _ = qualifyingBusID(cred.AgentID)
		self = cred.AgentID
	}
	in := b.Messages
	delivered := make([]Message, 0, len(in))
	rawPos := make([]int, 0, len(in))

	for i, m := range in {
		reason, pin, verr := verifyReceivedMessageKey(ring, ownBus, m)
		if reason == "" && verr == nil {
			// Verified, so To is the list the sender signed (canonicalize
			// refuses an empty one). It must name this reader.
			if !releaseAddressedTo(m, self) {
				c.rejectNotAddressed(b, m, self, true)
				continue
			}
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
			// No pin, so To is unproven. A message that names other
			// recipients is not this reader's to hold: the quarantine is
			// shared by every identity in the store and release would refuse
			// it anyway (releaseAddressedTo). Rejecting on an unproven list
			// gives a bus no power it lacks already: it can always withhold
			// a message. An empty To (a broadcast) passes here and is
			// quarantined as before; release rejects it (not canonicalizable).
			if !releaseAddressedTo(m, self) {
				c.rejectNotAddressed(b, m, self, false)
				continue
			}
			// Held in the quarantine, or (if that failed) recorded as a
			// rejection by quarantineReceived itself. Either way, not here.
			c.quarantineReceived(b, m, keys)
			continue
		}
		detail := "verification failed"
		if verr != nil {
			detail = verr.Error()
		}
		rj := RejectedMessage{
			MessageID: m.MessageID,
			Seq:       m.Seq,
			From:      m.From,
			Reason:    reason,
			Detail:    safeText(detail, maxRejectionDetail),
		}
		if pin != nil {
			// A PINNED sender's message failed. If the bus now attests a
			// different key for that sender, report key_changed; otherwise
			// keep the reason the check produced. Never re-pin either way.
			c.applyKeyChange(&rj, pin, keys.lookup(m.From))
		}
		b.Rejected = append(b.Rejected, rj)
	}
	b.Messages = delivered
	b.rawPos = rawPos
}

// rejectNotAddressed records m in b.Rejected with reason
// not_addressed_to_reader, discards its body and logs a warning. verified says
// whether To was proven by the sender's signature. It never disconnects
// (invariant 10): a buggy bus or relay can reach this line.
func (c *Client) rejectNotAddressed(b *Batch, m Message, self string, verified bool) {
	proof := "the signature verified, so the sender addressed it to"
	if !verified {
		proof = "no key is pinned for the sender, so the list is unproven; it names"
	}
	reader := self
	if reader == "" {
		reader = "(unknown: this client's credential could not be resolved)"
	}
	to := recipientSummary(m.To)
	b.Rejected = append(b.Rejected, RejectedMessage{
		MessageID: m.MessageID, Seq: m.Seq, From: m.From, Reason: RejectedNotAddressedToReader,
		Detail: safeText("not addressed to this reader "+reader+": "+proof+" "+to+
			". The body was discarded; report it to the bus operator", maxRejectionDetail),
	})
	if c.store != nil {
		// A bus can send many of these, so the warning is deduplicated by
		// message id and capped on its own budget, separate from the
		// quarantine's warnings (warnNotAddressed,
		// SIGN-9-FU-READ-RECIPIENT-WARN-CAP). Nothing is held, and the
		// text says so.
		c.quarantineStore().warnNotAddressed(m.MessageID, "NOT HELD: message %s from %s is not addressed to this reader %s (recipients %s; signature verified: %t); rejected as not_addressed_to_reader and the body was discarded",
			safeText(m.MessageID, 60), safeText(m.From, 60), safeText(reader, 80), to, verified)
	}
}

// recipientSummary renders at most the first three recipients and a count, so
// a 4096-entry list cannot flood a detail line or the warnings.
func recipientSummary(to []string) string {
	const show = 3
	parts := make([]string, 0, show)
	for i, r := range to {
		if i == show {
			break
		}
		parts = append(parts, safeText(r, 60))
	}
	s := "[" + strings.Join(parts, " ") + "]"
	if len(to) > show {
		s += fmt.Sprintf(" and %d more", len(to)-show)
	}
	return s
}

// quarantineReceived holds m's body in the quarantine and records a
// QuarantineNotice in b. It reports whether the body was held. When it was
// not, the body is discarded and m is recorded in b.Rejected with reason
// no_trusted_key and the cause — fail closed, never delivered, and the cursor
// still advances (a store that cannot be written must not wedge the reader).
//
// keys supplies the bus-attested fingerprint for the notice (PLUGIN-60). It is
// consulted only after the body is held, and its failure never prevents the
// quarantine: the notice then has FingerprintStatus "unavailable".
func (c *Client) quarantineReceived(b *Batch, m Message, keys *senderKeyChecks) bool {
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
	res, err := store.PutMessage(m)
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
	n := QuarantineNotice{
		MessageID:   m.MessageID,
		Seq:         m.Seq,
		From:        m.From,
		SentAt:      m.SentAt,
		Size:        len(m.Body),
		AlreadyHeld: res.Duplicate,
	}
	if r := keys.lookup(m.From); r.errCode == "" {
		n.Fingerprint, n.FingerprintStatus = r.fingerprint, FingerprintBusAssertedUnapproved
	} else {
		n.FingerprintStatus, n.FingerprintError = FingerprintUnavailable, r.errCode
	}
	b.Quarantined = append(b.Quarantined, n)
	return true
}

// ---------------------------------------------------------------------------
// Sender-key check (PLUGIN-60).
//
// Two uses of the bus-attested key bundle (CRYPTO-4, keybundle.go). Neither
// writes the trust store:
//
//  1. A QUARANTINED message (no pin for the sender) carries the fingerprint of
//     the key the bus attests for the sender, labelled bus-asserted and
//     unapproved. It tells a human which value to compare with the sender; it
//     is never pinned (DECISIONS.md 2026-11-15, orchestrator decision 1).
//  2. A PINNED sender's message that FAILED verification is checked against
//     the attested key. A verified bundle whose key differs from the pin turns
//     the rejection into key_changed. The body is discarded as for any
//     rejection and the pin is left alone.
//
// Only a bundle that verifies under the invite's bus signing key is used. Any
// failure to get one (no bus signing key in the credential, a sender on
// another bus, a refused or invalid bundle, a slow or unreachable bus, the
// per-Read budget spent) leaves the quarantine notice without a fingerprint
// and leaves a rejection with the reason its own check produced. It never
// blocks the quarantine, never delivers anything, never changes how the cursor
// moves and never disconnects (invariant 10).
//
// Bounds: at most one fetch per distinct sender per Read call (cached in
// senderKeyChecks), at most keyCheckMaxFetches fetches per Read, each bounded
// by keyCheckFetchTimeout (or Config.Timeout if shorter), all of them together
// by keyCheckBudget and by half of the caller's remaining deadline, so a slow
// bus cannot hold up the verified messages of the batch for long.
//
// Client.Inbox reads up to maxInboxReads pages. It starts ONE budget when it
// begins (withSharedSenderKeyChecks) and every Read it makes, the commit
// re-read included, draws on it: the fetch count, the total time, the half of
// the deadline (measured when Inbox starts) and the per-sender cache all cover
// the whole Inbox call (PLUGIN-60-FU-INBOX-BUDGET). Other callers of Read
// (watch, an embedder) get a budget per Read call.
//
// Invariant 9: no cryptography here. The bundle is verified by
// verifyAttestation (crypto/ed25519.Verify); the fingerprint is
// MessagingKeyFingerprint (crypto/sha256); two PUBLIC keys are compared with
// crypto/subtle, as FetchKeyBundle does.

// QuarantineNotice.FingerprintStatus values.
const (
	// FingerprintBusAssertedUnapproved: Fingerprint is the fingerprint of the
	// key the bus attests in a verified bundle. Nobody has approved it.
	FingerprintBusAssertedUnapproved = "bus_asserted_unapproved"
	// FingerprintUnavailable: Fingerprint is ""; FingerprintError says why.
	FingerprintUnavailable = "unavailable"
)

// QuarantineNotice.FingerprintError values, a closed vocabulary. None of them
// carries bus-supplied text.
const (
	// The credential holds no bus signing key (enrolled before CRYPTO-4), so
	// no bundle can be verified. No request was sent.
	FingerprintErrorNoBusSigningKey = "no_bus_signing_key"
	// The sender is on another bus; a bus attests only its own agents. No
	// request was sent.
	FingerprintErrorOtherBus = "sender_on_other_bus"
	// The bus answered with a bundle that did not verify under the invite's
	// bus signing key.
	FingerprintErrorBundleInvalid = "bundle_invalid"
	// The bus refused the request with a key_bundle_* code (unknown agent,
	// no messaging key).
	FingerprintErrorBusRefused = "bus_refused"
	// The request failed: timeout, transport error, an older bus without the
	// route, or the caller's context ended.
	FingerprintErrorFetchFailed = "fetch_failed"
	// This Read call (or, under Client.Inbox, this Inbox call) had already
	// spent its fetch budget (count or time).
	FingerprintErrorBudgetExhausted = "fetch_budget_exhausted"
)

const (
	// keyCheckMaxFetches bounds the bundle requests of one Read call.
	keyCheckMaxFetches = 8
	// keyCheckFetchTimeout bounds one bundle request.
	keyCheckFetchTimeout = 3 * time.Second
	// keyCheckBudget bounds all bundle requests of one Read call together.
	keyCheckBudget = 5 * time.Second
)

// senderKeyResult is the outcome of the bundle fetch for one sender.
type senderKeyResult struct {
	pub         ed25519.PublicKey // the attested key; nil on failure
	fingerprint string            // MessagingKeyFingerprint(pub)
	errCode     string            // a FingerprintError* value; "" on success
}

// senderKeyChecks caches one bundle fetch per sender for one Read call, or for
// every Read of one Client.Inbox call (withSharedSenderKeyChecks). mu
// serializes lookups; Inbox makes its Reads one after another, so it is never
// contended there.
type senderKeyChecks struct {
	mu       sync.Mutex
	c        *Client
	ctx      context.Context
	deadline time.Time
	fetches  int
	cache    map[string]senderKeyResult
}

// newSenderKeyChecks starts the budget for one Read call. ctx is the caller's
// context; nil means context.Background().
func (c *Client) newSenderKeyChecks(ctx context.Context) *senderKeyChecks {
	if ctx == nil {
		ctx = context.Background()
	}
	now := time.Now()
	budget := keyCheckBudget
	if dl, ok := ctx.Deadline(); ok {
		// Leave at least half of the caller's remaining time to the caller
		// (a 3s hook budget, an Inbox commit after the read).
		if half := dl.Sub(now) / 2; half < budget {
			budget = half
		}
	}
	return &senderKeyChecks{c: c, ctx: ctx, deadline: now.Add(budget), cache: map[string]senderKeyResult{}}
}

// sharedKeyChecksKey is the context key of the budget Client.Inbox shares
// across its Reads. It is unexported, so only this package can set it.
type sharedKeyChecksKey struct{}

// withSharedSenderKeyChecks starts ONE sender-key-check budget for every Read
// made with the returned context (Client.Inbox). The budget is computed from
// ctx now, so its half-of-the-deadline bound is half of what remains when the
// Inbox call begins, not when each page is read.
func (c *Client) withSharedSenderKeyChecks(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, sharedKeyChecksKey{}, c.newSenderKeyChecks(ctx))
}

// sharedSenderKeyChecks returns the budget withSharedSenderKeyChecks put in
// ctx for this client, or nil.
func (c *Client) sharedSenderKeyChecks(ctx context.Context) *senderKeyChecks {
	if ctx == nil {
		return nil
	}
	k, _ := ctx.Value(sharedKeyChecksKey{}).(*senderKeyChecks)
	if k == nil || k.c != c {
		return nil
	}
	return k
}

// lookup returns the result for sender, fetching it on first use.
func (k *senderKeyChecks) lookup(sender string) senderKeyResult {
	if k == nil {
		return senderKeyResult{errCode: FingerprintErrorFetchFailed}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if r, ok := k.cache[sender]; ok {
		return r
	}
	r := k.fetch(sender)
	k.cache[sender] = r
	return r
}

// fetch gets and verifies one sender's bundle within the remaining budget.
func (k *senderKeyChecks) fetch(sender string) senderKeyResult {
	// Refusals that need no request are decided first, so they never spend
	// the budget. fetchAttestedKey repeats them.
	cred, err := k.c.credential()
	if err != nil {
		return senderKeyResult{errCode: FingerprintErrorFetchFailed}
	}
	if cred.BusSigningPublicKey == "" {
		return senderKeyResult{errCode: FingerprintErrorNoBusSigningKey}
	}
	if bus, err := qualifyingBusID(sender); err != nil || bus != cred.BusID {
		return senderKeyResult{errCode: FingerprintErrorOtherBus}
	}
	if k.ctx.Err() != nil {
		// The caller's context ended: fetch_failed, as documented.
		return senderKeyResult{errCode: FingerprintErrorFetchFailed}
	}
	remaining := time.Until(k.deadline)
	if k.fetches >= keyCheckMaxFetches || remaining <= 0 {
		return senderKeyResult{errCode: FingerprintErrorBudgetExhausted}
	}
	k.fetches++
	timeout := keyCheckFetchTimeout
	if t := k.c.cfg.Timeout; t > 0 && t < timeout {
		timeout = t
	}
	if remaining < timeout {
		timeout = remaining
	}
	ctx, cancel := context.WithTimeout(k.ctx, timeout)
	defer cancel()
	_, pub, err := k.c.fetchAttestedKey(ctx, sender)
	switch {
	case err == nil:
		return senderKeyResult{pub: pub, fingerprint: MessagingKeyFingerprint(pub)}
	case errors.Is(err, ErrNoBusSigningKey):
		return senderKeyResult{errCode: FingerprintErrorNoBusSigningKey}
	case errors.Is(err, ErrKeyBundleInvalid):
		return senderKeyResult{errCode: FingerprintErrorBundleInvalid}
	}
	var e *Error
	if errors.As(err, &e) && strings.HasPrefix(e.Code, "key_bundle_") {
		return senderKeyResult{errCode: FingerprintErrorBusRefused}
	}
	return senderKeyResult{errCode: FingerprintErrorFetchFailed}
}

// applyKeyChange rewrites rj as key_changed when r holds a verified bundle
// whose key differs from pin. Otherwise rj keeps its reason. It never touches
// the trust store.
func (c *Client) applyKeyChange(rj *RejectedMessage, pin ed25519.PublicKey, r senderKeyResult) {
	if r.errCode != "" || r.pub == nil {
		return
	}
	// A pin that is not a usable Ed25519 key is an operator fault
	// (malformed_trusted_key), not a key change. DirKeyRing never returns
	// one, but an embedder's KeyRing can (security gate, PLUGIN-60).
	if rj.Reason == RejectedMalformedKey || len(pin) != ed25519.PublicKeySize {
		return
	}
	if len(r.pub) == len(pin) && subtle.ConstantTimeCompare(r.pub, pin) == 1 {
		return
	}
	orig := rj.Reason
	rj.Reason = RejectedKeyChanged
	rj.PinnedFingerprint = MessagingKeyFingerprint(pin)
	rj.AttestedFingerprint = r.fingerprint
	rj.Detail = safeText("KEY CHANGED: the bus now attests a different messaging key for this sender than the pinned one, and the message failed verification against the pin ("+
		string(orig)+"). The body was discarded and nothing was re-pinned. Confirm the new key with the sender out of band", maxRejectionDetail)
	if c.store != nil {
		c.quarantineStore().warn("key_changed\x00"+rj.From+"\x00"+rj.AttestedFingerprint,
			"KEY CHANGED for %s: pinned messaging key %s, the bus now attests %s; message %s failed verification against the pin and was discarded; nothing was re-pinned",
			safeText(rj.From, 60), rj.PinnedFingerprint, rj.AttestedFingerprint, safeText(rj.MessageID, 60))
	}
}
