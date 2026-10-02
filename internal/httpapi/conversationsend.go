package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/relay"
	"github.com/dodgymike/agent-bus/internal/store"
)

// CrossBusConversationMembersQuery resolves a TRACKED conversation's authoritative
// membership from the peer bus that holds it, over the pinned relay transport. It
// is the OUTBOUND query seam the MINT path (CONV-XBUS-MINT) consumes when a
// conversation is tracked-from-a-peer and this bus therefore holds no local
// ConversationRecord to resolve membership from: given the tracking peer's bus id
// and the conversation id, it returns the origin's full fully-qualified member
// set, or one of relay's typed egress errors the handler maps to an HTTP outcome.
//
// It is satisfied at the composition root by relay.ConversationMembersQuery
// (internal/relay, NewConversationMembersQuery over the same pinned relay client
// and peer registry the egress forwarder uses): it dials ONLY the tracking peer's
// pinned, cert-verified registry address (invariant 11 — no SSRF, no new pin), it
// applies a per-call timeout so the query can NEVER hang even under an unbounded
// caller context (invariant 4), and it validates every returned id is a
// well-formed fully-qualified agent id (invariant 2) before returning it. The
// origin supplies membership DATA only; the reservation and message id are minted
// HERE by the home bus (invariant 1), never adopted from the origin's answer.
//
// It is OPTIONAL: a non-federating build (or one built before the query seam was
// wired) leaves it nil, and the mint then keeps the honest 501 for a tracked
// conversation rather than pretending cross-bus resolution is available.
type CrossBusConversationMembersQuery func(ctx context.Context, trackingPeerBusID, conversationID string) ([]string, error)

// The send-to-a-conversation surface (CONV-SEND-BY-ID): address a message by a
// conversation id and let the bus resolve WHO the members are, so a client sends
// "using the uuid rather than tracking the other participants".
//
// It is a TWO-STEP, exactly like /v1/mint + /v1/send and for the same reason:
// SIGN-6 requires every message to carry a signature, the signature covers the
// recipient SET (internal/signing.Canonicalize), and the bus never verifies it —
// so the client must SIGN the membership, which means it must first be TOLD the
// membership. RouteConversationMint resolves the conversation, checks the caller
// is a participant, and hands back the reservation PLUS the resolved member list
// to sign; RouteConversationSend re-resolves the membership server-authoritatively
// AT SEND TIME and publishes one directed multi-recipient message through the hub's
// existing fan-out.
//
// Both routes AUTHENTICATE: neither is on authMiddleware's allow-list
// (unauthenticatedRoutes), so both are protected by being registered behind the
// default-deny middleware. They are registered only when a ConversationLookup and
// a Hub are both wired; see Options.ConversationLookup.
const (
	// RouteConversationMint reserves the message id and sequence for a
	// conversation send AND returns the conversation's current membership for the
	// client to sign. A distinct exact pattern from RouteConversations — Go 1.19's
	// ServeMux matches "/v1/conversations" (create) and this by longest exact
	// pattern, so the two never shadow one another.
	RouteConversationMint = "/v1/conversations/mint"

	// RouteConversationSend sends one signed message to a conversation's resolved
	// membership.
	RouteConversationSend = "/v1/conversations/send"
)

// ConversationLookup resolves a durable conversation record by id. It is the
// seam between the send surface and internal/store.ConversationStore, kept as an
// interface so this package is testable without a real durable log and so the
// send routes register only when the composition root wired a real store. It is
// satisfied by *store.ConversationStore.
type ConversationLookup interface {
	// Get returns the retained conversation record for id and whether it exists.
	// The returned record's recipient slice is a copy, safe for the caller to
	// read and hold.
	Get(id string) (store.ConversationRecord, bool)
}

// ConversationMintRequestBody is the body of POST /v1/conversations/mint.
//
// THERE IS NO SENDER FIELD and there never may be one: the reservation is minted
// for the AUTHENTICATED principal taken from the request context, exactly as
// MintRequestBody states (invariant 1).
type ConversationMintRequestBody struct {
	// ConversationID is the server-minted conversation id to send to. It is
	// resolved against the durable conversation table; the caller must be a
	// member of the conversation it names.
	ConversationID string `json:"conversation_id"`

	// IdempotencyKey is the key the SUBSEQUENT send will carry. Re-minting under
	// it returns the SAME assignment and burns no further sequence (invariant 10),
	// exactly as /v1/mint does.
	IdempotencyKey string `json:"idempotency_key"`
}

// ConversationMintResponseBody is the 201 body of POST /v1/conversations/mint.
//
// It carries everything /v1/mint returns PLUS Recipients — the resolved
// membership the client must sign over. The membership is what makes a
// conversation send possible without the client tracking participants itself: the
// bus tells the client who the members are so it can produce a signature covering
// exactly the set the send will deliver to.
type ConversationMintResponseBody struct {
	MessageID string `json:"message_id"`
	Seq       uint64 `json:"seq"`

	// Sender is the AUTHENTICATED principal echoed back.
	Sender string `json:"sender"`

	// Op is the operation this reservation may be spent on — always "send", since
	// a conversation send is an ordinary directed send under the hood.
	Op string `json:"op"`

	// ConversationID is echoed back so a client that pipelines several mints can
	// pair each reservation with its conversation.
	ConversationID string `json:"conversation_id"`

	// Recipients is the conversation's DELIVERABLE membership resolved at mint
	// time, the SET the client must sign: the durable record's creator plus its
	// recipients, de-duplicated (see conversationMembers), minus every member that
	// has left the bus (CONV-DOCS-FU-DEPARTED-MEMBER). The caller is always in it.
	Recipients []string `json:"recipients"`

	// Skipped is the members left out of Recipients because they have left the
	// bus; [] when none. ALWAYS PRESENT, never omitted: its presence is also how a
	// client learns this bus accepts signed_recipients on the send leg (an older
	// bus rejects the unknown field with a 400), so a newer client talking to an
	// older bus does not break.
	Skipped []string `json:"skipped"`

	// ExpiresAt is when the reservation stops being honoured (hub.MintTTL).
	ExpiresAt string `json:"expires_at"`
}

// ConversationSendRequestBody is the body of POST /v1/conversations/send.
//
// It is /v1/send's body with the single To replaced by a ConversationID: the
// recipient SET is resolved by the bus from the conversation record, never
// supplied by the client, so there is deliberately no recipients field here
// (invariant 1 — the server is authoritative on who the members are). The signed
// fields mirror SendRequestBody exactly and are checked by the SAME ingest policy
// (checkSignedMint).
type ConversationSendRequestBody struct {
	// ConversationID names the conversation to send to. Resolved server-side; the
	// caller must be a member.
	ConversationID string `json:"conversation_id"`

	Body           string `json:"body"`
	IdempotencyKey string `json:"idempotency_key"`

	// Sender EXISTS ONLY SO SIGN-6 CHECK (d) CAN BE MADE. IT IS INPUT TO
	// VALIDATE, NEVER AN IDENTITY — see SendRequestBody.Sender for the whole
	// argument. It is compared against the authenticated principal in
	// checkSignedMint and then discarded.
	Sender string `json:"sender"`

	// MessageID and Seq are the reservation minted by POST /v1/conversations/mint
	// and covered by Signature. Checked for SHAPE here and against the reservation
	// in the hub, which wins on any disagreement.
	MessageID string `json:"message_id"`
	Seq       uint64 `json:"seq"`

	// TimestampMs is the SENDER's clock, Unix milliseconds UTC, covered by the
	// signature.
	TimestampMs int64 `json:"timestamp_ms"`

	// Signature is the sender's detached Ed25519 signature over the canonical
	// message, standard base64 of exactly 64 bytes. The signed recipient set is
	// the conversation's membership the mint returned.
	Signature string `json:"signature"`

	// SignedRecipients is OPTIONAL: the recipient set the client signed (the
	// mint's Recipients), echoed back. It is INPUT TO VALIDATE, never a delivery
	// target — delivery is always to the server-resolved membership minus the
	// departed (invariant 1). When present and not equal (as a set) to what this
	// send would deliver to, the send is refused 409
	// conversation_membership_changed, because recipients would otherwise get a
	// message whose signature does not cover the set it was delivered to.
	SignedRecipients []string `json:"signed_recipients,omitempty"`
}

// handleConversationMint serves POST /v1/conversations/mint (CONV-SEND-BY-ID):
// resolve the conversation, check the caller is a participant, and hand back the
// reservation together with the membership to sign.
func (s *Server) handleConversationMint(w http.ResponseWriter, r *http.Request) {
	if !s.requirePOST(w, r) {
		return
	}
	sender, ok := s.conversationSendPrincipal(w, r)
	if !ok {
		return
	}
	var body ConversationMintRequestBody
	if !s.decodeJSONRequest(w, r, &body, MaxConversationRequestBytes) {
		return
	}
	// allowCrossBus = true: on the MINT path a conversation TRACKED from a peer is
	// resolved cross-bus through the outbound query seam (CONV-XBUS-MINT), instead
	// of the honest 501 the SEND path still returns. The resolve runs strictly
	// BEFORE hub.Mint below, so a failed query burns NO sequence and mints NO id
	// (invariants 1, 4).
	members, ok := s.resolveConversationMembers(w, r, sender, body.ConversationID, true)
	if !ok {
		return
	}
	// Departed members are left out of the set to sign (CONV-DOCS-FU-DEPARTED-
	// MEMBER): the send will skip them, and the signature must cover exactly the
	// set the send delivers to. The mint does NOT refuse a conversation whose
	// every other member has left — the send does, after its retry check, so a
	// retry of a send that was accepted before they left still gets its original
	// result (invariant 10).
	deliver, skipped := s.hub.PartitionConversationMembers(sender, members)

	m, err := s.hub.Mint(hub.MintRequest{
		// The AUTHENTICATED principal, from the context. The body has no sender
		// field and never may (invariant 1). A conversation send is an ordinary
		// directed send, so the reservation is scoped to "send".
		Sender:         sender,
		Op:             string(idem.OpSend),
		IdempotencyKey: body.IdempotencyKey,
	})
	if err != nil {
		s.writeHubError(w, r, "conversation mint", err)
		return
	}

	if m.Replayed {
		w.Header().Set(IdempotencyReplayedHeader, "true")
		s.log.Info("conversation mint replayed from the outstanding-reservation table; no sequence was allocated",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", m.Sender,
			"conversation_id", body.ConversationID,
			"message_id", m.MessageID,
		)
	} else {
		s.log.Info("conversation send reservation minted",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", m.Sender,
			"conversation_id", body.ConversationID,
			"message_id", m.MessageID,
			"seq", m.Seq,
			"members", len(members),
			"skipped", len(skipped),
		)
	}

	s.writeJSON(w, r, http.StatusCreated, ConversationMintResponseBody{
		MessageID:      m.MessageID,
		Seq:            m.Seq,
		Sender:         m.Sender,
		Op:             m.Op,
		ConversationID: body.ConversationID,
		Recipients:     deliver,
		Skipped:        nonNilStrings(skipped),
		ExpiresAt:      formatInstant(m.ExpiresAt),
	})
}

// handleConversationSend serves POST /v1/conversations/send (CONV-SEND-BY-ID):
// resolve the membership AT SEND TIME, apply SIGN-6's ingest policy, and publish
// one directed multi-recipient message through the hub's existing fan-out.
func (s *Server) handleConversationSend(w http.ResponseWriter, r *http.Request) {
	if !s.requirePOST(w, r) {
		return
	}
	sender, ok := s.conversationSendPrincipal(w, r)
	if !ok {
		return
	}
	var body ConversationSendRequestBody
	if !s.decodeJSONRequest(w, r, &body, MaxMessageRequestBytes) {
		return
	}
	// Membership is resolved HERE, server-authoritative, at send time — never
	// from the request. The mint returned this same set for the client to sign;
	// membership is fixed at create today, so the two agree, and the durable
	// record freezes the send-time membership, which is exactly what authorised
	// delivery (DECISIONS.md, CONV-SEND-BY-ID).
	// allowCrossBus = true (CONV-XBUS-SEND): a conversation TRACKED from a peer is
	// resolved cross-bus through the SAME outbound query seam the MINT path uses, so
	// the send delivers end-to-end to remote members instead of returning the honest
	// 501. The resolve runs strictly BEFORE checkSignedMint and hub.SendConversation
	// below, so a failed query writes nothing, acknowledges nothing and burns no id
	// (invariants 1, 4). The client signed exactly this resolved set at mint; the
	// send delivers to it, and remote members egress over the existing pinned relay
	// path (invariants 2, 11).
	members, ok := s.resolveConversationMembers(w, r, sender, body.ConversationID, true)
	if !ok {
		return
	}
	payload, ok := s.decodeBase64Field(w, r, "body", body.Body)
	if !ok {
		return
	}
	// The SAME SIGN-6 ingest policy /v1/send uses, including the replay
	// disconnect: the signed fields are lifted into a SendRequestBody so the one
	// implementation adjudicates both routes and cannot drift.
	signed, ok := s.checkSignedMint(w, r, sender, SendRequestBody{
		Sender:      body.Sender,
		MessageID:   body.MessageID,
		Seq:         body.Seq,
		TimestampMs: body.TimestampMs,
		Signature:   body.Signature,
	})
	if !ok {
		return
	}

	res, err := s.hub.SendConversation(hub.ConversationSendRequest{
		// STILL the authenticated principal from the context, NOT body.Sender.
		Sender:         sender,
		Recipients:     members,
		Body:           payload,
		IdempotencyKey: body.IdempotencyKey,
		SignedMint:     signed,
		// The conversation this send is addressed to, stamped onto the durable
		// message as ADVISORY metadata so that a cross-bus member's relay egress
		// carries it and the receiving bus can TRACK the conversation
		// (CONV-TRACK-WIRE). It is the id we RESOLVED membership against above — a
		// durable conversation this caller is a member of — never a free-form field,
		// and it is excluded from the signature (invariant 9).
		ConversationID: body.ConversationID,
		// The set the client says it signed; validated against the deliverable
		// set, never used as a delivery target (CONV-DOCS-FU-DEPARTED-MEMBER).
		SignedRecipients: body.SignedRecipients,
	})
	if err != nil {
		s.writeHubError(w, r, "conversation send", err)
		return
	}
	if len(res.Skipped) > 0 {
		// Skipping is reported, never silent: in the response and here.
		s.log.Info("conversation send skipped members that have left the bus",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", body.ConversationID,
			"message_id", res.MessageID,
			"skipped", res.Skipped,
		)
	}
	s.writeSendResult(w, r, res, store.ContentHash(payload))
}

// resolveConversationMembers resolves the conversation and enforces the
// participant rule, answering the client itself on failure.
//
// # 404 FOR BOTH "NOT FOUND" AND "NOT A MEMBER" (the leak-less choice)
//
// A caller that is not a member of a conversation gets the SAME 404 as one that
// named a conversation that does not exist. That is deliberate: a 403 would
// confirm the conversation exists, letting a non-participant probe for valid
// conversation ids it has no business knowing about. The distinction is recorded
// in the SERVER log at Debug so an operator can still tell the two apart
// (invariants 1, 2, 3; DECISIONS.md, CONV-SEND-BY-ID).
//
// It also bounds the membership: a conversation whose creator-plus-recipients
// exceeds store.MaxRecipients cannot be delivered as one message, and that is
// refused with a clear 400 rather than a framing-flavoured error deeper down. A
// conversation create bounds recipients at store.MaxConversationRecipients (64),
// and the creator can be one more, so the only way to reach this is a full 64
// recipients none of which is the creator.
//
// # A TRACKED (PEER-ORIGINATED) CONVERSATION IS 501, NOT 404 (CONV-TRACK-WIRE-FU-SENDROUTING)
//
// When there is no LOCAL record but this bus is TRACKING the conversation because
// a peer relayed it (store.ConversationTracker, wired via s.conversationTracking),
// the conversation is real but this bus is NOT AUTHORITATIVE on its membership: it
// holds only conv-id -> tracking-peer, never the member set. It therefore cannot
// resolve recipients locally and — critically — cannot hand a mint the membership
// the client must SIGN (SIGN-6 covers the recipient set, signing.Canonicalize),
// so a signed send from here is not yet constructible. Rather than a misleading
// 404 ("no such conversation") or a faked delivery, this is answered with a
// distinct 501 Not Implemented that names the situation: the conversation lives on
// a peer and cross-bus conversation-send routing is not yet available on this bus.
// 501 is the same fail-closed posture /v1/broadcast uses (a deliberate, permanent,
// non-retryable refusal — the client maps it to KindRejected "do not retry", NOT
// to a transient 5xx). Reaching the conversation's members requires resolving
// membership at the authoritative bus, tracked as a follow-up
// (CONV-TRACK-WIRE-FU-SENDROUTING-XBUS; DECISIONS.md).
//
// This distinction leaks nothing new: any enrolled agent can already learn whether
// a conversation id is tracked, and by which peer, from GET
// /v1/conversations/tracked. The leak-LESS 404 for a genuinely-unknown id AND for a
// NON-MEMBER of a LOCAL conversation is preserved exactly — the 501 arm fires only
// for a conversation this bus is provably tracking from a peer, and only on a bus
// with federation wired (s.conversationTracking != nil).
func (s *Server) resolveConversationMembers(w http.ResponseWriter, r *http.Request, sender, conversationID string, allowCrossBus bool) ([]string, bool) {
	rec, found := s.conversationLookup.Get(conversationID)
	if !found {
		// No local record. Before answering the leak-less 404, check whether this
		// bus is TRACKING the conversation from a peer: a tracked conversation is
		// real but not locally authoritative. On the MINT path (allowCrossBus) with
		// an outbound query seam wired, resolve its membership cross-bus; otherwise
		// it gets the distinct, honest 501. On a non-federated bus
		// s.conversationTracking is nil and this collapses to the 404 below.
		if s.conversationTracking != nil {
			if peer, tracked := s.conversationTracking.TrackingPeer(conversationID); tracked {
				if allowCrossBus && s.conversationMembersQuery != nil {
					return s.resolveTrackedConversationMembers(w, r, sender, conversationID, peer)
				}
				s.log.Info("conversation send refused: the conversation is TRACKED from a peer bus, not local; this bus is not authoritative on its membership and cross-bus conversation-send routing is not yet available (CONV-TRACK-WIRE-FU-SENDROUTING-XBUS). Nothing was written — the local send is neither delivered nor lost",
					"request_id", RequestIDFromContext(r.Context()),
					"agent_id", sender,
					"conversation_id", conversationID,
					"tracking_peer", peer,
				)
				s.writeJSON(w, r, http.StatusNotImplemented, ErrorResponse{Error: "conversation is tracked from a peer bus; cross-bus conversation send is not yet available on this bus"})
				return nil, false
			}
		}
		s.log.Debug("conversation send refused: no such conversation",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", conversationID,
		)
		s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: "conversation not found"})
		return nil, false
	}
	members := conversationMembers(rec)
	if !containsString(members, sender) {
		// Not a member. Answered as 404, not 403, so it is indistinguishable from
		// "no such conversation" to the caller — see the function doc.
		s.log.Debug("conversation send refused: the caller is not a member of this conversation (answered 404 so it cannot be told apart from a nonexistent conversation)",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", conversationID,
		)
		s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: "conversation not found"})
		return nil, false
	}
	if len(members) > store.MaxRecipients {
		s.log.Warn("conversation send refused: the membership exceeds the durable message recipient bound",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", conversationID,
			"members", len(members),
			"limit", store.MaxRecipients,
		)
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: "conversation has more than " + strconv.Itoa(store.MaxRecipients) + " members and cannot be delivered as a single message"})
		return nil, false
	}
	return members, true
}

// resolveTrackedConversationMembers resolves a peer-tracked conversation's
// membership CROSS-BUS. It is shared by BOTH cross-bus paths — the MINT
// (CONV-XBUS-MINT), which returns the set for the client to sign, and the SEND
// (CONV-XBUS-SEND), which re-resolves the same set server-authoritatively at send
// time before delivering to it. It is reached only when the conversation has no
// local record, this bus tracks it from trackingPeer, the outbound query seam is
// wired, and the caller asked for cross-bus resolution. It queries the tracking
// peer — which chain-forwards toward the origin when it is not itself
// authoritative — and returns the origin's authoritative member set.
//
// # IT RUNS BEFORE ANY WRITE — SO A FAILURE BURNS NOTHING (invariants 1, 4)
//
// The query writes and acknowledges nothing, and it runs strictly before the
// handler mints or sends: on the mint path before hub.Mint, and on the send path
// before checkSignedMint and hub.SendConversation. Every failure path here returns
// (nil, false), so the handler returns WITHOUT allocating a sequence, minting a
// message id or committing a message: no id is burned, and there is no
// acknowledged-but-lost state (invariant 4). The reservation and message id are
// always minted by THIS (the home) bus from the members returned here (invariant
// 1); the origin supplies membership DATA only and is never trusted for an id.
//
// # THE RELIABILITY / STATUS MAPPING
//
// The query is a bounded synchronous RPC that can never hang (the seam applies a
// per-call timeout; invariant 4). Its typed outcomes map to statuses distinct from
// both the permanent 501 (KindRejected, do-not-retry) and the bare 503 (durability
// fault, invariant 4):
//
//   - success → the authoritative member set, after the same caller-is-member and
//     recipient-bound checks the local path applies.
//   - relay.ErrConvQueryUnavailable (unreachable / refused / elapsed deadline /
//     peer "not now") → 503 WITH Retry-After: a CLEAN RETRYABLE "try again", which
//     the CLI maps to retry-in-a-few-seconds (client/transport.go), never the bare
//     503's fatal durability verdict.
//   - any other typed error (ErrConvQueryNotAuthoritative,
//     ErrConvQueryHopBudgetExhausted, a *relay.PeerRefusedError, or a malformed
//     answer) → 502 Bad Gateway: a permanent federation-topology fault the chain
//     could not resolve, logged loudly for an operator (invariant 6). Not
//     retryable, and never conflated with the transient sentinel.
//
// Nothing here closes a connection (invariant 10): every refusal is an ordinary
// HTTP response a merely-buggy client can reach.
func (s *Server) resolveTrackedConversationMembers(w http.ResponseWriter, r *http.Request, sender, conversationID, trackingPeer string) ([]string, bool) {
	members, err := s.conversationMembersQuery(r.Context(), trackingPeer, conversationID)
	if err != nil {
		if errors.Is(err, relay.ErrConvQueryUnavailable) {
			// TRANSIENT: the origin could not be reached in time or answered "not
			// now". Nothing was written anywhere and no id was minted, so this is a
			// clean retry (invariant 4). Logged loudly (invariant 6); the wire body
			// carries no peer bytes.
			s.log.Warn("conversation membership query: cross-bus resolution failed transiently; nothing was written and no reservation or message was minted — the client should retry (CONV-XBUS-MINT/SEND)",
				"request_id", RequestIDFromContext(r.Context()),
				"agent_id", sender,
				"conversation_id", conversationID,
				"tracking_peer", trackingPeer,
				"err", err.Error(),
			)
			w.Header().Set("Retry-After", capacityRetryAfterSeconds)
			s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: "the conversation's membership could not be resolved from its origin bus right now; retry shortly"})
			return nil, false
		}
		// PERMANENT: the tracking chain dead-ended (not-authoritative), exhausted its
		// hop budget, the origin refused, or returned a malformed set. The request
		// cannot be satisfied and retrying will not help; logged loudly (invariant 6)
		// as a federation-topology fault. Distinct from the retryable sentinel above.
		s.log.Warn("conversation membership query: cross-bus resolution permanently failed; the conversation's membership could not be resolved through the tracking chain (CONV-XBUS-MINT/SEND). Nothing was written and no reservation or message was minted",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", conversationID,
			"tracking_peer", trackingPeer,
			"err", err.Error(),
		)
		s.writeJSON(w, r, http.StatusBadGateway, ErrorResponse{Error: "the conversation's membership could not be resolved from its origin bus"})
		return nil, false
	}
	// The origin's answer is DATA (invariant 1): the seam already validated every id
	// is a well-formed fully-qualified agent id (invariant 2). Apply the SAME
	// caller-is-member and recipient-bound checks the local path applies, so a
	// non-member gets the leak-less 404 and an over-large membership is refused
	// before it reaches the hub.
	if !containsString(members, sender) {
		s.log.Debug("conversation membership query refused: the caller is not a member of this cross-bus conversation (answered 404 so it cannot be told apart from a nonexistent conversation)",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", conversationID,
			"tracking_peer", trackingPeer,
		)
		s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: "conversation not found"})
		return nil, false
	}
	if len(members) > store.MaxRecipients {
		s.log.Warn("conversation membership query refused: the cross-bus membership exceeds the durable message recipient bound",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", conversationID,
			"tracking_peer", trackingPeer,
			"members", len(members),
			"limit", store.MaxRecipients,
		)
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: "conversation has more than " + strconv.Itoa(store.MaxRecipients) + " members and cannot be delivered as a single message"})
		return nil, false
	}
	s.log.Info("conversation membership query: resolved membership cross-bus from the origin (CONV-XBUS-MINT/SEND)",
		"request_id", RequestIDFromContext(r.Context()),
		"agent_id", sender,
		"conversation_id", conversationID,
		"tracking_peer", trackingPeer,
		"members", len(members),
	)
	return members, true
}

// conversationMembers is the conversation's delivery/participant set: the
// creator plus the recipients, de-duplicated, creator first.
//
// The creator is a first-class member — it may send to the conversation and it
// receives every other member's messages. De-duplication matters because a
// creator that is ALSO in its own recipient list must appear once, or the
// durable message record would carry a duplicate recipient (store.NewMessage
// rejects duplicates) and the signed set would disagree with it. The sender is
// NOT removed here: store.Message.VisibleTo already excludes a sender from its
// own copy, so the member set is the same for everyone and delivery is decided at
// read time.
func conversationMembers(rec store.ConversationRecord) []string {
	out := make([]string, 0, len(rec.Recipients)+1)
	seen := make(map[string]struct{}, len(rec.Recipients)+1)
	add := func(id string) {
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	add(rec.Creator)
	for _, r := range rec.Recipients {
		add(r)
	}
	return out
}

// nonNilStrings returns xs, or an empty slice when xs is nil, so the field
// encodes as [] rather than null.
func nonNilStrings(xs []string) []string {
	if xs == nil {
		return []string{}
	}
	return xs
}

func containsString(xs []string, want string) bool {
	for _, x := range xs {
		if x == want {
			return true
		}
	}
	return false
}

// conversationSendPrincipal resolves the authenticated caller for the
// conversation SEND surface and checks the dependencies it needs are wired,
// answering the client itself on failure. It mirrors conversationPrincipal but
// also requires the hub, because a conversation send both resolves a
// conversation and publishes a message.
func (s *Server) conversationSendPrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.conversationLookup == nil || s.hub == nil {
		// Unreachable: these routes are registered only when BOTH are wired.
		// Checked anyway, because "the route exists so the dependency must" is the
		// assumption that turns a wiring change into a nil dereference on a live
		// server.
		s.log.Error("a conversation send route was reached on a server missing the conversation store or the hub",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: "conversations are not available on this server"})
		return "", false
	}
	agentID := AgentIDFromContext(r.Context())
	if agentID == "" {
		// Also unreachable: authMiddleware is default-deny and these routes are
		// off the allow-list, so a request without a principal cannot get here. It
		// fails CLOSED rather than sending as an empty subject.
		s.log.Error("a conversation send route was reached with no authenticated principal",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "authentication required")
		return "", false
	}
	return agentID, true
}
