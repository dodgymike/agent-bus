package hub

import (
	"errors"
	"fmt"

	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/ids"
)

// ConversationSendRequest is a directed send to an EXPLICIT, server-resolved
// recipient set — the membership of a conversation (CONV-SEND-BY-ID).
//
// It is the multi-recipient sibling of SendRequest. The two differ ONLY in
// their addressing: SendRequest carries a single To, this carries the whole
// recipient list the httpapi layer resolved from a conversation record at send
// time. They share SignedMint, the same durability, the same idempotency and the
// same wake-up, because they share the ONE write path (publish) — see
// SendConversation.
//
// Recipients is NEVER client input as a set the client may choose: the httpapi
// handler resolves it from the durable conversation record (invariant 1 keeps
// the server authoritative on who the members are), and only then hands it here.
// Every id is a fully-qualified "<bus-id>.<agent-id>" (invariant 2).
type ConversationSendRequest struct {
	// Sender is the AUTHENTICATED principal, fully qualified (invariant 2),
	// supplied by the caller from the request context and never from a request
	// body field.
	Sender string

	// Recipients is the conversation's membership, resolved server-side. It is a
	// directed recipient list exactly like SendRequest.To, just with more than
	// one entry; publish delivers to each member's waiters through the same
	// per-recipient fan-out, and store.Message.VisibleTo excludes the sender from
	// its own copy.
	Recipients []string

	Body           []byte
	IdempotencyKey string
	SignedMint

	// ConversationID is the server-minted conversation this send is addressed to
	// (CONV-TRACK-WIRE). It is ADVISORY metadata: publish stamps it onto the durable
	// store.Message so that, if a member lives on another bus, the relay egress can
	// carry it and the receiving bus can TRACK the conversation. It is NOT covered by
	// the signature (invariant 9) and never changes the signed bytes — see
	// store.Message.ConversationID. The httpapi layer resolved the membership from
	// this same id, so it is server-authoritative, not a free-form client field.
	ConversationID string

	// SignedRecipients is the recipient set the client SIGNED — the deliverable
	// set the mint returned — echoed back so the hub can detect that it is no
	// longer the set this send would deliver to (CONV-DOCS-FU-DEPARTED-MEMBER).
	// It is INPUT TO VALIDATE, never a delivery target: delivery is always to the
	// server-resolved Recipients minus the departed. Nil means the client did not
	// echo it (an older client) and the check is not made.
	SignedRecipients []string

	// AllowSenderOnly lets the send proceed when every member other than the
	// sender has left. It is set ONLY by the membership-change event path: that
	// event is a side effect of a durable state change the creator must be able
	// to make (for example, removing the last departed member), so it must not be
	// refused for having no other live recipient. An ordinary conversation send
	// leaves it false and gets ErrNoDeliverableRecipients instead.
	AllowSenderOnly bool
}

// SendConversation durably records a message addressed to an explicit recipient
// SET and wakes each recipient's waiters. It returns only once the message is
// committed and fsynced (invariant 4).
//
// It is a THIN wrapper over publish — the SAME single durable write path Send
// and Broadcast use — with recipients supplied as a list rather than a single
// To. There is deliberately NO second delivery mechanism: a conversation message
// is an ordinary directed message whose recipient list happens to be more than
// one id, so it must share the write path, the ordering and the idempotency of
// every other send (invariants 4, 10).
//
// # DEPARTED MEMBERS ARE SKIPPED (CONV-DOCS-FU-DEPARTED-MEMBER, operator ruling 2026-10-02)
//
// req.Recipients is the conversation's FULL membership. A member that is no
// longer addressable — a local id no longer on the roster (it left), or a
// foreign id no peer bus advertises any more — is SKIPPED: the message is
// recorded and delivered to the remaining members only, and the skipped ids are
// returned in Result.Skipped. Skipping is reported, never silent. The durable
// record names only the delivered set, which is the set the client signed (the
// mint returned it), so every recipient can verify the signature and a relayed
// copy never names an id the receiving bus would refuse. Each of these refusals
// writes nothing:
//
//   - ErrNoDeliverableRecipients when at least one member was skipped and no
//     member other than the sender is left (unless AllowSenderOnly);
//   - ErrConversationMembershipChanged when the client echoed the set it signed
//     and it is not the set this send would deliver to, or when a member left
//     between this partition and the durable write (publish's roster checks);
//   - every refusal publish itself makes.
//
// # A RETRY IS ANSWERED BEFORE THE PARTITION (invariant 10)
//
// The applied-key fingerprint covers the recipient set. If a member left between
// an original send and its retry, the partition would produce a smaller set, a
// different fingerprint, and a 409 for a legitimate retry. So an already-applied
// key is looked up FIRST, against the recipients the original was recorded
// with; a match returns the ORIGINAL result. See replayConversationSend.
func (h *Hub) SendConversation(req ConversationSendRequest) (Result, error) {
	if len(req.Recipients) == 0 {
		// A conversation always has at least the creator, so the httpapi layer
		// never hands an empty set here; this fails closed rather than reaching
		// signing.Canonicalize's own empty-set refusal a step later with a
		// framing-flavoured message.
		return Result{}, fmt.Errorf("%w: a conversation send needs at least one recipient", ErrInvalidRecipient)
	}
	for _, to := range req.Recipients {
		if _, _, _, err := ids.ParseAgentID(to); err != nil {
			return Result{}, fmt.Errorf("%w: %s", ErrInvalidRecipient, err)
		}
	}
	if res, ok := h.replayConversationSend(req); ok {
		return res, nil
	}

	deliver, skipped := h.PartitionConversationMembers(req.Sender, req.Recipients)
	if !req.AllowSenderOnly {
		if err := CheckConversationDeliverable(req.Sender, deliver, skipped); err != nil {
			return Result{}, err
		}
	}
	if req.SignedRecipients != nil && !sameMemberSet(req.SignedRecipients, deliver) {
		return Result{}, fmt.Errorf("%w: the client signed %d recipients and %d are deliverable now", ErrConversationMembershipChanged, len(req.SignedRecipients), len(deliver))
	}

	// See Broadcast for why the idempotency outcome is dropped on this route: a
	// retry is reported through Result.Replayed and a violation through
	// ErrIdempotencyKeyReused, which is the whole of what this caller needs.
	res, _, err := h.publish(publishRequest{
		sender:     req.Sender,
		broadcast:  false,
		recipients: deliver,
		body:       req.Body,
		key:        req.IdempotencyKey,
		signedMint: req.SignedMint,
		// Advisory, stamped onto the durable record so a cross-bus member's relay
		// egress carries it (CONV-TRACK-WIRE). Empty on every non-conversation send.
		conversationID: req.ConversationID,
	})
	if err != nil {
		if errors.Is(err, ErrUnknownRecipient) {
			// A member that was addressable at the partition above left before the
			// durable write (publish's pre-check, or its re-check under the wal lock,
			// AUTH-11). Nothing was written and the reservation is not spent. The
			// deliverable set is now smaller than the one the client signed, so the
			// answer is the same as a detected change: re-mint, re-sign, re-send.
			return Result{}, fmt.Errorf("%w: a member left while this send was being written (%s)", ErrConversationMembershipChanged, err.Error())
		}
		return Result{}, err
	}
	res.Skipped = skipped
	return res, nil
}

// replayConversationSend answers a RETRY of an already-applied conversation send
// with its ORIGINAL result, before the departed-member partition can change the
// recipient set the fingerprint is computed over (invariant 10).
//
// It reads the applied-key table for (sender, send, key) and replays only when
// the stored recipients include the sender, are a subset of the conversation's
// current full membership, every member it left out is NOT deliverable now,
// AND the fingerprint over (stored recipients, this body) equals the
// stored one. Anything else returns ok=false and publish adjudicates it exactly
// as before: an unknown key is a new send, and the same key with a different
// body, or naming a conversation with a live member the original did not reach,
// is ErrIdempotencyKeyReused. The applied-key record does not carry the
// conversation id, so the same key and body sent to a DIFFERENT conversation
// whose only extra members have all left is answered as a replay; that is the
// sender's own key scope and nothing is under- or mis-delivered (DECISIONS.md,
// 2026-10-02).
//
// Reading the table outside writeMu is safe: a record is remembered only after
// its message is durable, so a hit names a committed message, and a miss falls
// through to publish, which repeats the lookup under writeMu.
func (h *Hub) replayConversationSend(req ConversationSendRequest) (Result, bool) {
	if h.idem == nil {
		return Result{}, false
	}
	// publish refuses a sender that has left BEFORE its own retry lookup; keep
	// that order here so this route answers a departed sender exactly as /v1/send
	// does (reliability review F3, 2026-10-02).
	if !h.Enrolled(req.Sender) {
		return Result{}, false
	}
	sc, err := idem.NewAgentScope(req.Sender, idem.OpSend, req.IdempotencyKey)
	if err != nil {
		// A malformed key or sender: publish reports it properly.
		return Result{}, false
	}
	// The zero fingerprint never equals a computed one, so a present record comes
	// back as OutcomeViolation with the record attached; OutcomeNew means absent.
	prev, outcome := h.idem.Lookup(sc, idem.Fingerprint{})
	if outcome == idem.OutcomeNew {
		return Result{}, false
	}
	orig, err := decodeStoredResult(prev)
	if err != nil {
		return Result{}, false
	}
	// A conversation send always names its sender among its recipients (the
	// partition keeps it), so a stored result without the sender was a direct
	// send under the same key, not this conversation's message.
	if !subsetOf(orig.Recipients, req.Recipients) || !subsetOf([]string{req.Sender}, orig.Recipients) {
		return Result{}, false
	}
	if publishFingerprint(idem.OpSend, orig.Recipients, req.Body) != prev.Fingerprint {
		return Result{}, false
	}
	// Every member the original did NOT deliver to must be one that is NOT
	// deliverable now. Otherwise the stored message did not cover a live member
	// of THIS membership: either the key was used for a different (smaller)
	// conversation with the same body, or a member was added since. Neither is a
	// retry of this send; publish adjudicates it (ErrIdempotencyKeyReused), so a
	// live member is never reported as departed and never silently left out
	// (invariant 10; security gate finding, 2026-10-02).
	missing := differenceOf(req.Recipients, orig.Recipients)
	if len(missing) > 0 {
		_, skippedNow := h.PartitionConversationMembers(req.Sender, missing)
		if len(skippedNow) != len(missing) {
			return Result{}, false
		}
	}
	orig.Replayed = true
	orig.Skipped = missing
	return orig, true
}

// PartitionConversationMembers splits a conversation's full membership into the
// members a send can deliver to now and the members it must skip because they
// have left the bus. Order is preserved in both. The sender is always placed in
// deliver: it authenticated, and publish refuses it with ErrUnknownSender if it
// has itself left.
//
// A member is deliverable when it is on this bus's roster, or when it is a
// foreign id a peer bus advertises — the same two authorities publish consults.
func (h *Hub) PartitionConversationMembers(sender string, members []string) (deliver, skipped []string) {
	deliver = make([]string, 0, len(members))
	for _, m := range members {
		if m == sender || h.Enrolled(m) {
			deliver = append(deliver, m)
			continue
		}
		if _, ok := h.routeRemote(m); ok {
			deliver = append(deliver, m)
			continue
		}
		skipped = append(skipped, m)
	}
	return deliver, skipped
}

// CheckConversationDeliverable returns ErrNoDeliverableRecipients when at least
// one member was skipped and no member other than the sender remains. A
// conversation with no departed member is never refused here, so a send's
// behaviour is unchanged until a member actually leaves.
func CheckConversationDeliverable(sender string, deliver, skipped []string) error {
	if len(skipped) == 0 {
		return nil
	}
	for _, d := range deliver {
		if d != sender {
			return nil
		}
	}
	return fmt.Errorf("%w: %d member(s) left", ErrNoDeliverableRecipients, len(skipped))
}

// sameMemberSet reports whether a and b hold the same ids, ignoring order
// (signing.Canonicalize sorts the recipient set, so order is not signed).
func sameMemberSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	return subsetOf(a, b) && subsetOf(b, a)
}

// subsetOf reports whether every id in a is in b.
func subsetOf(a, b []string) bool {
	in := make(map[string]struct{}, len(b))
	for _, x := range b {
		in[x] = struct{}{}
	}
	for _, x := range a {
		if _, ok := in[x]; !ok {
			return false
		}
	}
	return true
}

// differenceOf returns the ids of a that are not in b, in a's order; nil when
// there are none.
func differenceOf(a, b []string) []string {
	in := make(map[string]struct{}, len(b))
	for _, x := range b {
		in[x] = struct{}{}
	}
	var out []string
	for _, x := range a {
		if _, ok := in[x]; !ok {
			out = append(out, x)
		}
	}
	return out
}
