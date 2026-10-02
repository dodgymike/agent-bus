package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/store"
)

// The change-a-conversation's-membership surface (CONV-MEMBER-CHANGE,
// CONV-AUTHZ-CREATOR, CONV-JOINPOINT, CONV-IDEM).
//
// It is a TWO-STEP, exactly like /v1/conversations/mint + /v1/conversations/send
// and for the same SIGN-6 reason: the change event is an ordinary signed message,
// its signature covers the recipient SET, and the bus never verifies it — so the
// client must first be TOLD the recipient set (the UNION of old and new
// membership) and given the server-minted id/sequence to sign. The mint resolves
// the conversation, checks the caller is the CREATOR, and returns the reservation
// PLUS the union to sign; the change durably applies the new recipient list AND
// publishes the signed change event to the union so a REMOVED participant gets
// exactly one final message.
//
// Both routes AUTHENTICATE: neither is on authMiddleware's allow-list
// (unauthenticatedRoutes), so both are protected by being registered behind the
// default-deny middleware. They register only when a ConversationLookup, a
// ConversationMemberChanger and a Hub are all wired.
const (
	// RouteConversationMembersMint reserves the message id and sequence for the
	// change event AND returns the UNION of old and new membership for the creator
	// to sign. A distinct exact pattern from RouteConversationMint — Go 1.19's
	// ServeMux matches by longest exact pattern, so the two never shadow.
	RouteConversationMembersMint = "/v1/conversations/members/mint"

	// RouteConversationMembers changes a conversation's recipient list and
	// delivers the one final change event to the union.
	RouteConversationMembers = "/v1/conversations/members"
)

// ConversationMemberChanger changes a conversation's recipient list durably and
// idempotently, delivering the change event through the supplied publisher. It is
// the seam between the HTTP surface and internal/store.ConversationStore, kept as
// an interface so this package is testable without a real durable log and so the
// routes register only when the composition root wired a real store. It is
// satisfied by *store.ConversationStore.
type ConversationMemberChanger interface {
	ChangeMembership(creator, conversationID string, newRecipients []string, idemKey string, publish store.ConversationEventPublisher) (store.ConversationRecord, bool, error)
}

// ConversationMembersMintRequestBody is the body of POST
// /v1/conversations/members/mint.
//
// THERE IS NO SENDER FIELD and there never may be one: the reservation is minted
// for the AUTHENTICATED principal from the request context (invariant 1).
type ConversationMembersMintRequestBody struct {
	// ConversationID is the server-minted conversation whose membership is
	// changing. The caller must be its creator.
	ConversationID string `json:"conversation_id"`

	// Recipients is the NEW recipient list the change will install:
	// 1..store.MaxConversationRecipients fully-qualified ids (invariant 2),
	// validated by the store on the change leg. The mint uses it only to compute
	// the union to sign.
	Recipients []string `json:"recipients"`

	// IdempotencyKey is the key the SUBSEQUENT change (and its change event) will
	// carry. Re-minting under it returns the SAME assignment (invariant 10).
	IdempotencyKey string `json:"idempotency_key"`
}

// ConversationMembersChangeRequestBody is the body of POST
// /v1/conversations/members. It mirrors ConversationSendRequestBody: the signed
// fields are the reservation the mint returned, and the recipient SET is NOT
// supplied here as a delivery target — the bus resolves the union server-side
// (invariant 1). Recipients here is the NEW membership to INSTALL, which the store
// validates and records.
type ConversationMembersChangeRequestBody struct {
	ConversationID string   `json:"conversation_id"`
	Recipients     []string `json:"recipients"`

	// Body is the change event's payload, standard base64. It is a normal signed
	// message body; the client constructs a descriptor of the change (see the CLI).
	Body           string `json:"body"`
	IdempotencyKey string `json:"idempotency_key"`

	// Sender EXISTS ONLY SO SIGN-6 CHECK (d) CAN BE MADE — it is input to
	// validate, never an identity (see SendRequestBody.Sender). It is compared to
	// the authenticated principal in checkSignedMint and then discarded.
	Sender string `json:"sender"`

	MessageID   string `json:"message_id"`
	Seq         uint64 `json:"seq"`
	TimestampMs int64  `json:"timestamp_ms"`
	Signature   string `json:"signature"`

	// SignedRecipients is OPTIONAL: the change event's recipient set the client
	// signed (the members mint's Recipients), echoed back for validation only —
	// see ConversationSendRequestBody.SignedRecipients. A mismatch is 409
	// conversation_membership_changed.
	SignedRecipients []string `json:"signed_recipients,omitempty"`
}

// ConversationMembersChangeResponseBody is the 200 body of POST
// /v1/conversations/members. It describes the NEW membership; the change event
// delivery is a side effect. On an idempotent replay it is the current record and
// the replay fact travels out of band in IdempotencyReplayedHeader.
type ConversationMembersChangeResponseBody struct {
	ConversationID string   `json:"conversation_id"`
	Creator        string   `json:"creator"`
	Name           string   `json:"name,omitempty"`
	Recipients     []string `json:"recipients"`

	// Skipped is the members of the change event's recipient set (old ∪ new) the
	// event was NOT delivered to because they have left the bus
	// (CONV-DOCS-FU-DEPARTED-MEMBER). Absent when none were skipped, and on a
	// replay (a replay delivers nothing, so there is nothing to report).
	Skipped []string `json:"skipped,omitempty"`
}

// conversationEventPublishError marks an error that came from publishing the
// membership-change event through the hub, so writeConversationError can map it
// with writeHubError instead of falling through to a 500. Before
// CONV-DOCS-FU-DEPARTED-MEMBER every hub refusal on this path — including the
// unknown-recipient refusal a departed member caused — was answered 500.
type conversationEventPublishError struct{ err error }

func (e *conversationEventPublishError) Error() string { return e.err.Error() }
func (e *conversationEventPublishError) Unwrap() error { return e.err }

// handleConversationMembersMint serves POST /v1/conversations/members/mint:
// resolve the conversation, check the caller is the CREATOR, and hand back the
// reservation together with the UNION of old and new membership to sign.
func (s *Server) handleConversationMembersMint(w http.ResponseWriter, r *http.Request) {
	if !s.requirePOST(w, r) {
		return
	}
	sender, ok := s.conversationMembersPrincipal(w, r)
	if !ok {
		return
	}
	var body ConversationMembersMintRequestBody
	if !s.decodeJSONRequest(w, r, &body, MaxConversationRequestBytes) {
		return
	}
	rec, ok := s.resolveConversationCreator(w, r, sender, body.ConversationID)
	if !ok {
		return
	}
	union := conversationChangeUnion(rec, body.Recipients)
	if len(union) > store.MaxRecipients {
		s.log.Warn("conversation membership change refused: the change event's recipient set (old members plus new members) exceeds the durable message recipient bound",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", body.ConversationID,
			"union", len(union),
			"limit", store.MaxRecipients,
		)
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: "the membership change event would need to reach more than " + strconv.Itoa(store.MaxRecipients) + " members (old plus new) and cannot be delivered as a single message"})
		return
	}
	// Departed members are left out of the set to sign; the change event skips
	// them (CONV-DOCS-FU-DEPARTED-MEMBER). Never refused for having no other live
	// member: removing the last departed member must stay possible.
	deliver, skipped := s.hub.PartitionConversationMembers(sender, union)

	m, err := s.hub.Mint(hub.MintRequest{
		Sender:         sender,
		Op:             string(idem.OpSend),
		IdempotencyKey: body.IdempotencyKey,
	})
	if err != nil {
		s.writeHubError(w, r, "conversation membership mint", err)
		return
	}

	if m.Replayed {
		w.Header().Set(IdempotencyReplayedHeader, "true")
		s.log.Info("conversation membership mint replayed from the outstanding-reservation table; no sequence was allocated",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", m.Sender,
			"conversation_id", body.ConversationID,
			"message_id", m.MessageID,
		)
	} else {
		s.log.Info("conversation membership change reservation minted",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", m.Sender,
			"conversation_id", body.ConversationID,
			"message_id", m.MessageID,
			"seq", m.Seq,
			"union", len(union),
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

// handleConversationMembersChange serves POST /v1/conversations/members: apply
// the new recipient list durably (creator-only, idempotent) and publish the one
// final change event to the union of old and new membership.
func (s *Server) handleConversationMembersChange(w http.ResponseWriter, r *http.Request) {
	if !s.requirePOST(w, r) {
		return
	}
	sender, ok := s.conversationMembersPrincipal(w, r)
	if !ok {
		return
	}
	var body ConversationMembersChangeRequestBody
	if !s.decodeJSONRequest(w, r, &body, MaxMessageRequestBytes) {
		return
	}
	// Authorize BEFORE the signing check, exactly as the send route resolves
	// membership before checkSignedMint: a non-creator (or a nonexistent
	// conversation) gets the leak-less 404 here rather than a 400 about the
	// fabricated reservation, so the refusal cannot be told apart from "no such
	// conversation". ChangeMembership re-checks the creator authoritatively.
	if _, ok := s.resolveConversationCreator(w, r, sender, body.ConversationID); !ok {
		return
	}
	payload, ok := s.decodeBase64Field(w, r, "body", body.Body)
	if !ok {
		return
	}
	// The SAME SIGN-6 ingest policy /v1/send uses, including the replay
	// disconnect: the signed fields are lifted into a SendRequestBody so the one
	// implementation adjudicates every route and cannot drift.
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

	// publish delivers the change event to the union the store computes (old ∪
	// new). It is invoked by ChangeMembership under createMu, BEFORE the durable
	// membership change, ONLY on a fresh change — a replay short-circuits and never
	// calls this. The hub's own idempotency (keyed on body.IdempotencyKey) replays
	// the ORIGINAL change event on a retry rather than delivering a second, so a
	// removed member gets exactly one final message (CONV-IDEM case 3).
	//
	// Departed members of the union are SKIPPED by the hub, and the event is
	// published even when no member other than the creator remains
	// (AllowSenderOnly): the change is a durable state change the creator must be
	// able to make, including removing the last departed member
	// (CONV-DOCS-FU-DEPARTED-MEMBER).
	var skipped []string
	publish := func(union []string) error {
		res, perr := s.hub.SendConversation(hub.ConversationSendRequest{
			Sender:           sender,
			Recipients:       union,
			Body:             payload,
			IdempotencyKey:   body.IdempotencyKey,
			SignedMint:       signed,
			SignedRecipients: body.SignedRecipients,
			AllowSenderOnly:  true,
		})
		if perr != nil {
			return &conversationEventPublishError{err: perr}
		}
		skipped = res.Skipped
		return nil
	}

	rec, replayed, err := s.conversationMembers.ChangeMembership(sender, body.ConversationID, body.Recipients, body.IdempotencyKey, publish)
	if err != nil {
		var pe *conversationEventPublishError
		if errors.As(err, &pe) {
			// A hub refusal of the change event (membership changed since the
			// mint, a reused key, an unspent reservation, capacity, durability).
			// Nothing was applied; map it as the send route would.
			s.writeHubError(w, r, "conversation membership change event", pe.err)
			return
		}
		s.writeConversationError(w, r, err)
		return
	}
	if len(skipped) > 0 {
		s.log.Info("conversation membership change event skipped members that have left the bus",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", rec.ID,
			"skipped", skipped,
		)
	}

	if replayed {
		w.Header().Set(IdempotencyReplayedHeader, "true")
		s.log.Info("conversation membership change replayed from the applied-key table; nothing was changed and no change event was re-delivered",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", rec.ID,
		)
	} else {
		s.log.Info("conversation membership changed",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", rec.ID,
			"recipients", len(rec.Recipients),
		)
	}

	to := rec.Recipients
	if to == nil {
		to = []string{}
	}
	s.writeJSON(w, r, http.StatusOK, ConversationMembersChangeResponseBody{
		ConversationID: rec.ID,
		Creator:        rec.Creator,
		Name:           rec.Name,
		Recipients:     to,
		Skipped:        skipped,
	})
}

// resolveConversationCreator resolves the conversation and enforces the
// CREATOR-ONLY rule (CONV-AUTHZ-CREATOR), answering the client itself on failure.
//
// # 404 FOR BOTH "NOT FOUND" AND "NOT THE CREATOR" (the leak-less choice)
//
// A caller that is not the creator gets the SAME 404 as one that named a
// conversation that does not exist — deliberately, and matching the send route: a
// 403 would confirm the conversation exists, letting a non-creator probe for
// valid ids. The distinction is recorded in the SERVER log at Debug. The
// comparison is FULLY QUALIFIED (invariant 2): a bare or unqualified principal, or
// "<bus>.planner-4" where "<bus>.planner-3" created it, is refused.
func (s *Server) resolveConversationCreator(w http.ResponseWriter, r *http.Request, sender, conversationID string) (store.ConversationRecord, bool) {
	rec, found := s.conversationLookup.Get(conversationID)
	if !found {
		s.log.Debug("conversation membership change refused: no such conversation",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", conversationID,
		)
		s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: "conversation not found"})
		return store.ConversationRecord{}, false
	}
	if rec.Creator != sender {
		// Not the creator. Answered 404, not 403, so it cannot be told apart from a
		// nonexistent conversation. The admin path that would let a non-creator
		// change membership is not yet available (CONV-AUTHZ-ADMIN, blocked on
		// INVMINT-2); until it lands this fails CLOSED.
		s.log.Debug("conversation membership change refused: the caller is not the creator (answered 404 so it cannot be told apart from a nonexistent conversation); the admin path is not yet available (CONV-AUTHZ-ADMIN)",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", sender,
			"conversation_id", conversationID,
			"creator", rec.Creator,
		)
		s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: "conversation not found"})
		return store.ConversationRecord{}, false
	}
	return rec, true
}

// conversationChangeUnion is the change-event recipient set: the current
// membership (creator plus old recipients) UNIONED with the new membership
// (creator plus new recipients), de-duplicated, creator first, old before new. It
// mirrors internal/store's unionMembers/conversationMembersOf so the set the mint
// returns for signing equals the set the store's ChangeMembership delivers to.
func conversationChangeUnion(rec store.ConversationRecord, newRecipients []string) []string {
	seen := make(map[string]struct{}, len(rec.Recipients)+len(newRecipients)+1)
	out := make([]string, 0, len(rec.Recipients)+len(newRecipients)+1)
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
	for _, id := range rec.Recipients {
		add(id)
	}
	for _, id := range newRecipients {
		add(id)
	}
	return out
}

// conversationMembersPrincipal resolves the authenticated caller for the
// membership-change surface and checks the dependencies are wired, answering the
// client itself on failure. It mirrors conversationSendPrincipal but also requires
// the changer.
func (s *Server) conversationMembersPrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.conversationLookup == nil || s.conversationMembers == nil || s.hub == nil {
		s.log.Error("a conversation membership route was reached on a server missing the conversation store, the changer or the hub",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: "conversations are not available on this server"})
		return "", false
	}
	agentID := AgentIDFromContext(r.Context())
	if agentID == "" {
		s.log.Error("a conversation membership route was reached with no authenticated principal",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "authentication required")
		return "", false
	}
	return agentID, true
}
