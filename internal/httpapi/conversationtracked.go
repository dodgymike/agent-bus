package httpapi

import (
	"net/http"

	"github.com/dodgymike/agent-bus/internal/store"
)

// The TRACKED-CONVERSATION LOOKUP surface (CONV-TRACK-WIRE): a local client asks
// this bus whether a conversation id it saw on an incoming message is one this bus
// is TRACKING because a peer relayed it (CONV-TRACK-ON-RECEIPT), and which
// authenticated peer first caused that tracking.
//
// It is the READ half of the tracking table. The WRITE half is peer-triggered and
// lives at the relay ingress (cmd/agent-bus federation.trackConversation), keyed on
// the CERT-resolved peer principal (invariant 3). This route reads the SAME
// in-memory table; it mutates nothing.
//
// It authenticates by being registered behind the default-deny middleware and is
// NOT on unauthenticatedRoutes: any enrolled agent may ask, and the answer carries
// no message content (invariant 6) — only whether the id is tracked and, if so, the
// bus id of the tracking peer. Conversation ids are unguessable UUIDs, so this is
// not an enumeration oracle.
const RouteConversationTracked = "/v1/conversations/tracked"

// ConversationTracking is the read seam over the conversation tracking table
// (store.ConversationTracker). It is satisfied by *store.ConversationTracker,
// wired from the federation's single tracker instance so the table a peer-triggered
// Track writes is exactly the one this route reads.
//
// It carries the TYPED-NIL TRAP that Conversations and ConversationLookup do: assign
// a nil *store.ConversationTracker to the interface and the route registers over a
// nil table. cmd/agent-bus assigns it only on the branch that built a federation.
type ConversationTracking interface {
	// IsTracked reports whether this bus is tracking conversationID because a peer
	// relayed a message referencing it.
	IsTracked(conversationID string) bool

	// TrackingPeer returns the authenticated peer principal (a bus id) that first
	// caused conversationID to be tracked, and whether it is tracked at all.
	TrackingPeer(conversationID string) (string, bool)
}

// ConversationTrackedResponseBody is the 200 body of GET
// /v1/conversations/tracked?conversation_id=…
type ConversationTrackedResponseBody struct {
	// ConversationID echoes the id that was queried, so a client batching lookups
	// can correlate the answer.
	ConversationID string `json:"conversation_id"`

	// Tracked reports whether this bus is currently tracking the conversation.
	Tracked bool `json:"tracked"`

	// TrackingPeer is the authenticated peer principal (a bus id) that first caused
	// the conversation to be tracked, or "" when Tracked is false. It is a bus id,
	// never message content — the tracking table holds metadata only (invariant 6).
	TrackingPeer string `json:"tracking_peer,omitempty"`
}

// handleConversationTracked serves GET /v1/conversations/tracked: report whether a
// conversation id is tracked and, if so, which peer originated the tracking.
func (s *Server) handleConversationTracked(w http.ResponseWriter, r *http.Request) {
	if !s.requireGET(w, r) {
		return
	}
	if s.conversationTracking == nil {
		// Unreachable: the route registers only when the tracking table is wired.
		// Checked anyway, because "the route exists so the dependency must" is the
		// assumption that turns a wiring change into a nil dereference on a live
		// server.
		s.log.Error("the tracked-conversation route was reached on a server with no conversation tracking table",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: "conversation tracking is not available on this server"})
		return
	}
	// Authenticated by default-deny: this route is off the allow-list, so a request
	// without a principal cannot reach here. Checked so it fails CLOSED rather than
	// answering an anonymous caller.
	if AgentIDFromContext(r.Context()) == "" {
		s.log.Error("the tracked-conversation route was reached with no authenticated principal",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "authentication required")
		return
	}

	conversationID := r.URL.Query().Get("conversation_id")
	// SHAPE is validated with the SAME rule the wire and the durable record use
	// (store.ValidateConversationID) — length first, so an oversized id is bounded
	// before it reaches a log line, then "<bus-id>.<uuid-v4>". A malformed one is a
	// 400 rather than a "not tracked" 200, so a client can tell a bad query from a
	// genuine miss.
	if err := store.ValidateConversationID(conversationID); err != nil {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: "conversation_id is missing or malformed"})
		return
	}

	peer, tracked := s.conversationTracking.TrackingPeer(conversationID)
	s.writeJSON(w, r, http.StatusOK, ConversationTrackedResponseBody{
		ConversationID: conversationID,
		Tracked:        tracked,
		TrackingPeer:   peer,
	})
}
