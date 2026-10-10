package httpapi

import (
	"errors"
	"net/http"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/ids"
)

// Operator actions on ONE ENROLLED AGENT (AUTH-7). ACTION class on the
// operator plane: a bearer operator token AND the client certificate it is
// bound to (operatormount.go). An agent credential never reaches these
// handlers; no agent can act on another agent through them.
//
// This file is the home of the operator's per-agent actions. AUTH-7 adds the
// session clear; removing an agent (ADMIN-11) is expected to add its route
// to mountOperatorAgents beside it.
const (
	// RouteOperatorAgentClearSessions drops every pending and active session
	// of one agent on the running bus (POST). The agent stays enrolled and
	// re-handshakes.
	RouteOperatorAgentClearSessions = "/v1/operator/agents/sessions/clear"
)

// MaxOperatorAgentRequestBytes bounds a per-agent action body: an agent id of
// at most ids.MaxAgentIDLen bytes and a 128-byte key, each JSON-escaped at
// worst 6 bytes per byte, plus field names, is well under 4 KiB.
const MaxOperatorAgentRequestBytes = 4 << 10

// Stable ErrorResponse.Code values for the per-agent routes (CONTRACTS-HTTP.md).
// Never renamed, never reused.
const (
	// CodeAgentUnknown: the agent id is well formed but no agent with that id
	// is enrolled on this bus.
	CodeAgentUnknown = "agent_unknown"

	// CodeIdempotencyKeyReused: this operator already used the idempotency key
	// for a different target. Nothing was changed.
	CodeIdempotencyKeyReused = "idempotency_key_reused"
)

// OperatorClearSessionsRequest is POST /v1/operator/agents/sessions/clear's
// body. The operator is the authenticated principal, never a body field.
type OperatorClearSessionsRequest struct {
	// AgentID is the fully-qualified target, "<bus-id>.<name>-<n>"
	// (invariant 2). An unqualified, padded or otherwise malformed id is 400.
	AgentID string `json:"agent_id"`

	// IdempotencyKey is REQUIRED (invariant 10): 1-128 bytes of [A-Za-z0-9._-].
	IdempotencyKey string `json:"idempotency_key"`
}

// OperatorClearSessionsResponse is the 200 body. It carries counts, never a
// token.
type OperatorClearSessionsResponse struct {
	AgentID string `json:"agent_id"`

	// ActiveSessionsCleared counts dropped live credentials;
	// PendingChallengesCleared counts dropped unsigned challenges. Both 0 is a
	// success: the agent held none.
	ActiveSessionsCleared    int `json:"active_sessions_cleared"`
	PendingChallengesCleared int `json:"pending_challenges_cleared"`

	// ClearedAt is when the ORIGINAL clear ran (RFC3339Nano UTC).
	ClearedAt string `json:"cleared_at"`

	// Replayed is true on a retry under the same idempotency key: the counts
	// are the original clear's and nothing was dropped by this request.
	Replayed bool `json:"replayed"`
}

// Fixed refusal bodies. None quotes the request.
const (
	clearSessionsBadKey   = "idempotency_key is required: 1-128 bytes of [A-Za-z0-9_.-]"
	clearSessionsBadAgent = "agent_id must be a fully-qualified agent id, <bus-id>.<name>-<n>, with no surrounding whitespace"
	clearSessionsUnknown  = "no agent with that id is enrolled on this bus"
	clearSessionsKeyReuse = "idempotency_key was already used by this operator for a different agent; nothing was cleared"
	clearSessionsFull     = "too many recent session clears are remembered; retry later"
)

// mountOperatorAgents registers the per-agent operator routes when the server
// has an operator service. The agent auth service is always present.
func (s *Server) mountOperatorAgents(mux *http.ServeMux) {
	if s.operators == nil || s.auth == nil {
		return
	}
	s.mountOperatorRoute(mux, RouteOperatorAgentClearSessions, operatorRouteAction, s.handleOperatorClearSessions)
}

// handleOperatorClearSessions serves POST /v1/operator/agents/sessions/clear.
//
// Nothing durable is written: sessions are memory-only (invariant 3), so the
// clear's effect is complete when the in-memory drop returns. The log line
// below is the attribution (DECISIONS.md 2026-10-09, AUTH-7).
func (s *Server) handleOperatorClearSessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requirePOST(w, r) {
		return
	}
	p, ok := OperatorPrincipalFromContext(r.Context())
	if !ok {
		// Unreachable: the operator arm attaches a principal or refuses.
		s.log.Error("operator session clear reached its handler without an operator principal",
			"request_id", RequestIDFromContext(r.Context()))
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	var body OperatorClearSessionsRequest
	if !s.decodeJSONRequest(w, r, &body, MaxOperatorAgentRequestBytes) {
		return
	}
	logKV := []interface{}{
		"request_id", RequestIDFromContext(r.Context()),
		"operator_id", p.OperatorID,
	}
	if _, _, _, err := ids.ParseAgentID(body.AgentID); err != nil {
		// The id is not logged: it failed validation and is untrusted input.
		s.log.Info("operator session clear refused: malformed agent id", append(logKV, "agent_id_bytes", len(body.AgentID))...)
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: clearSessionsBadAgent})
		return
	}
	logKV = append(logKV, "agent_id", body.AgentID)

	res, err := s.auth.ClearAgentSessions(auth.ClearSessionsRequest{
		OperatorID:     p.OperatorID,
		AgentID:        body.AgentID,
		IdempotencyKey: body.IdempotencyKey,
	})
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidIdempotencyKey):
			s.log.Info("operator session clear refused: invalid idempotency key", logKV...)
			s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: clearSessionsBadKey})
		case errors.Is(err, auth.ErrUnknownAgent):
			s.log.Info("operator session clear refused: agent not enrolled", logKV...)
			s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: clearSessionsUnknown, Code: CodeAgentUnknown})
		case errors.Is(err, auth.ErrIdempotencyKeyReused):
			// Invariant 10: rejected and logged, NOT disconnected. The key is
			// the operator's own.
			s.log.Warn("operator session clear refused: idempotency key reused for a different agent", logKV...)
			s.writeJSON(w, r, http.StatusConflict, ErrorResponse{Error: clearSessionsKeyReuse, Code: CodeIdempotencyKeyReused})
		case errors.Is(err, auth.ErrCapacity):
			w.Header().Set("Retry-After", capacityRetryAfterSeconds)
			s.log.Warn("operator session clear refused at capacity", append(logKV, "err", err)...)
			s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: clearSessionsFull})
		default:
			s.log.Error("operator session clear failed", append(logKV, "err", err)...)
			s.writeJSON(w, r, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		}
		return
	}

	logKV = append(logKV,
		"active_sessions_cleared", res.ActiveCleared,
		"pending_challenges_cleared", res.PendingCleared,
		"replayed", res.Replayed,
	)
	if res.Replayed {
		s.log.Info("operator session clear: idempotent retry, nothing cleared again", logKV...)
	} else {
		// WARN so it is visible at the default level: an operator dropped a
		// named agent's credentials. This line is the attribution of the
		// action; nothing is written to the bus log file for it.
		s.log.Warn("operator CLEARED an agent's sessions", logKV...)
	}
	s.writeJSON(w, r, http.StatusOK, OperatorClearSessionsResponse{
		AgentID:                  res.AgentID,
		ActiveSessionsCleared:    res.ActiveCleared,
		PendingChallengesCleared: res.PendingCleared,
		ClearedAt:                formatInstant(res.ClearedAt),
		Replayed:                 res.Replayed,
	})
}
