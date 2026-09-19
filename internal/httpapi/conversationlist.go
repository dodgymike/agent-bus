package httpapi

import (
	"net/http"

	"github.com/dodgymike/agent-bus/internal/store"
)

// The PARTICIPANT-SCOPED CONVERSATION READ surface (CONV-LIST-CLI): an agent
// enumerates the conversations it is IN and inspects one by id.
//
// GET /v1/conversations lists the conversations where the AUTHENTICATED principal
// is the creator OR a current recipient. GET /v1/conversations/show inspects one
// by id, returning the record IF the caller is a participant and otherwise the
// SAME leak-less 404 an unknown id returns (see resolveConversationMembers).
//
// Both are AUTHENTICATED by being registered behind the default-deny
// authMiddleware and are NOT on unauthenticatedRoutes (invariant 3). The principal
// is taken from the request context (AgentIDFromContext), never a body or query
// field — a caller can never list or inspect "as" another agent, and the list
// reveals nothing about conversations the caller is not in (no roster or existence
// oracle over other agents' conversations).
//
// LIST is method-dispatched onto RouteConversations: Go 1.19's http.ServeMux binds
// one handler per exact pattern, so POST (create, handleConversationCreate) and GET
// (list) share "/v1/conversations" through handleConversationsCollection.
//
// SHOW is a distinct exact path with a ?conversation_id= query parameter, matching
// GET /v1/conversations/tracked — Go 1.19's ServeMux has no path parameters, so a
// "/v1/conversations/{id}" shape is not available and the query-parameter form is
// the established convention on this surface.
//
// SCOPE: LOCAL conversation records only. A peer-originated (tracked) conversation
// holds no local record here and is probed by id through GET
// /v1/conversations/tracked; it is deliberately absent from both routes.
const RouteConversationShow = "/v1/conversations/show"

// ConversationLister enumerates the conversations a principal participates in. It
// is the read seam between this surface and internal/store.ConversationStore, kept
// as an interface so this package is testable without a real durable log and so
// the routes register only when the composition root wired a real store. It is
// satisfied by *store.ConversationStore.
//
// It carries the SAME typed-nil trap as ConversationLookup: assign a nil
// *store.ConversationStore to it and the routes register over a nil store. Pass a
// store or pass nothing.
type ConversationLister interface {
	// ListForParticipant returns the retained conversations where principal is the
	// creator or a current recipient. It is PARTICIPANT-SCOPED: a conversation the
	// principal is not in is never returned or counted (invariant 3). Each record's
	// recipient slice is a copy, safe for the caller to read and hold.
	ListForParticipant(principal string) []store.ConversationRecord

	// Get resolves one conversation by id and whether it exists. It is the same
	// method ConversationLookup carries; the show route needs it to fetch one record
	// before applying the leak-less participant check. The returned record's
	// recipient slice is a copy.
	Get(id string) (store.ConversationRecord, bool)
}

// ConversationSummary is one conversation as this surface reports it: metadata and
// routing only (invariant 6 — never a message body). Every id is fully qualified
// (invariant 2). It is the element type of both the list response and the show
// response, so the two never disagree about a conversation's shape.
type ConversationSummary struct {
	// ConversationID is the server-minted "<bus-id>.<uuid-v4>" id (invariant 1).
	ConversationID string `json:"conversation_id"`

	// Name is the optional single-line label; omitted when empty.
	Name string `json:"name,omitempty"`

	// Creator is the fully-qualified id of the agent that created it (invariant 2).
	Creator string `json:"creator"`

	// Recipients is the membership as fully-qualified ids. It is always an array in
	// the JSON, never null — a client parser reads an empty and an absent list the
	// same way otherwise.
	Recipients []string `json:"recipients"`

	// CreatedAt is when this bus minted the conversation, RFC3339Nano UTC.
	CreatedAt string `json:"created_at"`
}

// ConversationListResponseBody is the 200 body of GET /v1/conversations. It mirrors
// AgentsResponseBody: a named array plus a count, so a client can detect a
// truncated response without counting and a bare empty array does not read
// ambiguously in a log. A caller in zero conversations gets an empty array and
// count 0, never an error and never a leak.
type ConversationListResponseBody struct {
	Conversations []ConversationSummary `json:"conversations"`
	Count         int                   `json:"count"`
}

// conversationSummary builds the wire summary from a durable record. Recipients is
// normalised to a non-nil slice so the field is always a JSON array.
func conversationSummary(rec store.ConversationRecord) ConversationSummary {
	recipients := rec.Recipients
	if recipients == nil {
		recipients = []string{}
	}
	return ConversationSummary{
		ConversationID: rec.ID,
		Name:           rec.Name,
		Creator:        rec.Creator,
		Recipients:     recipients,
		CreatedAt:      formatInstant(rec.CreatedAt),
	}
}

// handleConversationsCollection dispatches the collection path "/v1/conversations"
// by method: POST creates (CONV-CREATE-CLI), GET lists (CONV-LIST-CLI). Go 1.19's
// http.ServeMux binds one handler per exact pattern, so the two verbs share this
// one registration. Any other method is 405 with an Allow header naming both.
//
// Each arm checks its OWN dependency (the creator for POST, the lister for GET),
// so a build that wired only one of the two still fails closed on the other rather
// than nil-dereferencing.
func (s *Server) handleConversationsCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.handleConversationList(w, r)
	case http.MethodPost:
		s.handleConversationCreate(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		s.writeJSON(w, r, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
	}
}

// handleConversationList serves GET /v1/conversations (CONV-LIST-CLI): the
// conversations the AUTHENTICATED principal participates in, as creator or current
// recipient. It is a pure read and mutates nothing.
func (s *Server) handleConversationList(w http.ResponseWriter, r *http.Request) {
	principal, ok := s.conversationReadPrincipal(w, r)
	if !ok {
		return
	}
	records := s.conversationLister.ListForParticipant(principal)
	out := make([]ConversationSummary, 0, len(records))
	for _, rec := range records {
		out = append(out, conversationSummary(rec))
	}
	s.log.Debug("conversation list served",
		"request_id", RequestIDFromContext(r.Context()),
		"agent_id", principal,
		"count", len(out),
	)
	s.writeJSON(w, r, http.StatusOK, ConversationListResponseBody{Conversations: out, Count: len(out)})
}

// handleConversationShow serves GET /v1/conversations/show?conversation_id=<id>
// (CONV-LIST-CLI): one conversation's record IF the caller is a participant.
//
// A conversation the caller is NOT in, and one that does not exist, both answer the
// SAME 404 with the SAME body ("conversation not found") the send/mint path emits
// (resolveConversationMembers), so a non-member cannot distinguish "not found" from
// "not a member" and cannot probe for conversation ids it has no business knowing
// (invariant 3). The distinction is recorded in the server log at Debug for an
// operator, exactly as the send path records it.
func (s *Server) handleConversationShow(w http.ResponseWriter, r *http.Request) {
	if !s.requireGET(w, r) {
		return
	}
	principal, ok := s.conversationReadPrincipal(w, r)
	if !ok {
		return
	}
	conversationID := r.URL.Query().Get("conversation_id")
	// SHAPE is validated with the SAME rule the wire and the durable record use
	// (store.ValidateConversationID), length first so an oversized id is bounded
	// before it reaches a log line, then "<bus-id>.<uuid-v4>". A malformed id is a
	// 400 rather than a "not found" 404, matching the tracked route — a bad query is
	// told apart from a genuine miss, and neither reveals whether any id exists.
	if err := store.ValidateConversationID(conversationID); err != nil {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: "conversation_id is missing or malformed"})
		return
	}

	rec, found := s.conversationLister.Get(conversationID)
	if !found || !conversationHasMember(rec, principal) {
		// Leak-less 404: byte-identical for an unknown id AND for a conversation the
		// caller is not a member of, so a non-member cannot tell the two apart. Reuses
		// the exact body resolveConversationMembers emits.
		s.log.Debug("conversation show refused: no such conversation, or the caller is not a member (answered 404 so the two cannot be told apart)",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", principal,
			"conversation_id", conversationID,
			"found", found,
		)
		s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: "conversation not found"})
		return
	}
	s.writeJSON(w, r, http.StatusOK, conversationSummary(rec))
}

// conversationHasMember reports whether principal is the creator or a current
// recipient of rec — the same participant rule ListForParticipant applies, so the
// list and the show authorisation can never drift apart.
func conversationHasMember(rec store.ConversationRecord, principal string) bool {
	if principal == "" {
		return false
	}
	if rec.Creator == principal {
		return true
	}
	return containsString(rec.Recipients, principal)
}

// conversationReadPrincipal resolves the authenticated caller for the
// participant-scoped conversation READ surface and checks the lister is wired,
// answering the client itself on failure. It mirrors conversationPrincipal but
// gates on the lister rather than the creator, because a read needs to enumerate
// and resolve records, not mint them.
func (s *Server) conversationReadPrincipal(w http.ResponseWriter, r *http.Request) (string, bool) {
	if s.conversationLister == nil {
		// Unreachable: the read routes register only when the lister is wired.
		// Checked anyway, because "the route exists so the dependency must" is the
		// assumption that turns a wiring change into a nil dereference on a live
		// server.
		s.log.Error("a conversation read route was reached on a server with no conversation store",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: "conversations are not available on this server"})
		return "", false
	}
	agentID := AgentIDFromContext(r.Context())
	if agentID == "" {
		// Also unreachable: authMiddleware is default-deny and these routes are off
		// the allow-list, so a request without a principal cannot get here. It fails
		// CLOSED rather than listing an anonymous caller's (nonexistent) conversations.
		s.log.Error("a conversation read route was reached with no authenticated principal",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "authentication required")
		return "", false
	}
	return agentID, true
}
