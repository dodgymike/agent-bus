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
// This file is the home of the operator's per-agent actions. AUTH-7 added the
// session clear; ADMIN-11 adds removing an agent from the roster.
const (
	// RouteOperatorAgentClearSessions drops every pending and active session
	// of one agent on the running bus (POST). The agent stays enrolled and
	// re-handshakes.
	RouteOperatorAgentClearSessions = "/v1/operator/agents/sessions/clear"

	// RouteOperatorAgentRemove durably removes one agent from the roster of
	// the running bus (POST, ADMIN-11): AUTH-4's tombstone, then a session
	// sweep and a liveness tombstone. The slot is freed; the id never is.
	RouteOperatorAgentRemove = "/v1/operator/agents/remove"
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

// OperatorRemoveAgentRequest is POST /v1/operator/agents/remove's body. The
// operator is the authenticated principal, never a body field.
type OperatorRemoveAgentRequest struct {
	// AgentID is the fully-qualified target, "<bus-id>.<name>-<n>"
	// (invariant 2). An unqualified, padded or otherwise malformed id is 400.
	AgentID string `json:"agent_id"`

	// Reason is REQUIRED: 1-128 bytes of UTF-8 with no control characters.
	// It is written to the bus log, never to disk.
	Reason string `json:"reason"`

	// IdempotencyKey is REQUIRED (invariant 10): 1-128 bytes of [A-Za-z0-9._-].
	IdempotencyKey string `json:"idempotency_key"`
}

// OperatorRemoveAgentResponse is the 200 body.
type OperatorRemoveAgentResponse struct {
	AgentID string `json:"agent_id"`

	// RemovedAt is when the agent left the roster (RFC3339Nano UTC): this
	// removal's durable tombstone or, when AlreadyRemoved, the earlier one's.
	RemovedAt string `json:"removed_at"`

	// SessionsDropped counts the pending and active sessions this request
	// (or, when Replayed, the original request) dropped.
	SessionsDropped int `json:"sessions_dropped"`

	// AlreadyRemoved is true when the agent had already left the roster (an
	// earlier removal or its own leave). Nothing was written.
	AlreadyRemoved bool `json:"already_removed"`

	// Replayed is true on a retry under the same idempotency key: every field
	// is the original removal's and nothing was done by this request.
	Replayed bool `json:"replayed"`
}

// Fixed refusal bodies for the removal route. None quotes the request.
const (
	removeAgentBadReason = "reason is required: 1-128 bytes of UTF-8 with no control characters"
	removeAgentKeyReuse  = "idempotency_key was already used by this operator for a removal with a different agent_id or reason; nothing was removed"
	removeAgentFull      = "too many recent agent removals are remembered; retry later"
)

// mountOperatorAgents registers the per-agent operator routes when the server
// has an operator service. The agent auth service is always present. The
// roster list (TUI-36, operatoragentslist.go) needs a hub instead.
func (s *Server) mountOperatorAgents(mux *http.ServeMux) {
	s.mountOperatorAgentList(mux)
	if s.operators == nil || s.auth == nil {
		return
	}
	s.mountOperatorRoute(mux, RouteOperatorAgentClearSessions, operatorRouteAction, s.handleOperatorClearSessions)
	s.mountOperatorRoute(mux, RouteOperatorAgentRemove, operatorRouteAction, s.handleOperatorRemoveAgent)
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

// handleOperatorRemoveAgent serves POST /v1/operator/agents/remove (ADMIN-11).
//
// The 200 is written only after auth.Service.RemoveAgent returns, which is
// after Roster.Remove's tombstone is prepared, committed and fsynced
// (invariant 4). The operator id and reason are in the log line below, never
// on disk (DECISIONS.md 2026-10-10, ADMIN-11).
func (s *Server) handleOperatorRemoveAgent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requirePOST(w, r) {
		return
	}
	p, ok := OperatorPrincipalFromContext(r.Context())
	if !ok {
		// Unreachable: the operator arm attaches a principal or refuses.
		s.log.Error("operator agent removal reached its handler without an operator principal",
			"request_id", RequestIDFromContext(r.Context()))
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	var body OperatorRemoveAgentRequest
	if !s.decodeJSONRequest(w, r, &body, MaxOperatorAgentRequestBytes) {
		return
	}
	logKV := []interface{}{
		"request_id", RequestIDFromContext(r.Context()),
		"operator_id", p.OperatorID,
	}
	if _, _, _, err := ids.ParseAgentID(body.AgentID); err != nil {
		// The id is not logged: it failed validation and is untrusted input.
		s.log.Info("operator agent removal refused: malformed agent id", append(logKV, "agent_id_bytes", len(body.AgentID))...)
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: clearSessionsBadAgent})
		return
	}
	logKV = append(logKV, "agent_id", body.AgentID)

	res, err := s.auth.RemoveAgent(auth.RemoveAgentRequest{
		OperatorID:     p.OperatorID,
		AgentID:        body.AgentID,
		Reason:         body.Reason,
		IdempotencyKey: body.IdempotencyKey,
	})
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrInvalidIdempotencyKey):
			s.log.Info("operator agent removal refused: invalid idempotency key", logKV...)
			s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: clearSessionsBadKey})
		case errors.Is(err, auth.ErrInvalidRemoveReason):
			// The reason is not logged: it failed validation.
			s.log.Info("operator agent removal refused: invalid reason", append(logKV, "reason_bytes", len(body.Reason))...)
			s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: removeAgentBadReason})
		case errors.Is(err, auth.ErrUnknownAgent):
			s.log.Info("operator agent removal refused: agent not enrolled", logKV...)
			s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: clearSessionsUnknown, Code: CodeAgentUnknown})
		case errors.Is(err, auth.ErrIdempotencyKeyReused):
			// Invariant 10: rejected and logged, NOT disconnected. The key is
			// the operator's own.
			s.log.Warn("operator agent removal refused: idempotency key reused for a different agent or reason", logKV...)
			s.writeJSON(w, r, http.StatusConflict, ErrorResponse{Error: removeAgentKeyReuse, Code: CodeIdempotencyKeyReused})
		case errors.Is(err, auth.ErrCapacity):
			w.Header().Set("Retry-After", capacityRetryAfterSeconds)
			s.log.Warn("operator agent removal refused at capacity", append(logKV, "err", err)...)
			s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: removeAgentFull})
		default:
			// The reason passed validation in RemoveAgent before any write, so
			// it is safe to log here. tombstone_durable says whether the agent
			// IS removed on disk (and its sessions dropped) despite the error;
			// the error text alone cannot say it (ADMIN-11 reliability F1).
			s.log.Error("operator agent removal FAILED; tombstone_durable=true means the agent is removed on disk and its sessions were dropped, false means nothing was removed",
				append(logKV, "reason", body.Reason, "tombstone_durable", res.TombstoneDurable, "sessions_dropped", res.SessionsDropped, "err", err)...)
			s.writeJSON(w, r, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		}
		return
	}

	logKV = append(logKV,
		"reason", body.Reason,
		"removed_at", formatInstant(res.RemovedAt),
		"sessions_dropped", res.SessionsDropped,
		"already_removed", res.AlreadyRemoved,
		"replayed", res.Replayed,
	)
	switch {
	case res.Replayed:
		s.log.Info("operator agent removal: idempotent retry, nothing removed again", logKV...)
	case res.AlreadyRemoved:
		s.log.Info("operator agent removal: the agent had already left the roster; nothing written", logKV...)
	default:
		// WARN so it is visible at the default level. This line is the
		// attribution of the removal: the durable tombstone names the agent
		// but not the operator or the reason.
		s.log.Warn("operator REMOVED an agent from the roster; its id is never reissued", logKV...)
	}
	s.writeJSON(w, r, http.StatusOK, OperatorRemoveAgentResponse{
		AgentID:         res.AgentID,
		RemovedAt:       formatInstant(res.RemovedAt),
		SessionsDropped: res.SessionsDropped,
		AlreadyRemoved:  res.AlreadyRemoved,
		Replayed:        res.Replayed,
	})
}
