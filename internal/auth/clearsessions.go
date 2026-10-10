package auth

import (
	"fmt"
	"time"

	"github.com/dodgymike/agent-bus/internal/ids"
)

// OPERATOR-TRIGGERED session clear for ONE agent (AUTH-7).
//
// # WHY THIS EXISTS
//
// An agent that holds maxActiveSessionsPerAgent active sessions is refused a
// new one until its own oldest session expires, up to SessionLifetime later,
// because nothing evicts (DefaultMaxActiveSessionsPerAgent). On 2026-08-15 an
// agent reached that cap and the only remedy was restarting the bus, which
// dropped every agent's sessions. This call drops ONE agent's sessions, so the
// agent can handshake again at once and nobody else is affected.
//
// # WHY THIS IS NOT AUTOMATIC EVICTION
//
// Automatic eviction on a full per-agent bucket stays REFUSED (see the doc on
// DefaultMaxActiveSessionsPerAgent and the CompleteSession cap check): a thief
// holding the agent's private key could then destroy the legitimate holder's
// live sessions on demand. Here a human OPERATOR decides, authenticated as an
// operator principal (DECISIONS.md 2026-10-04 "INVMINT-1"); the bus never
// clears anything on its own. Nothing in this file is reachable from the agent
// plane: the only caller is the operator ACTION route in
// internal/httpapi/operatoragents.go.
//
// # WHAT IT DOES NOT DO
//
//   - It does not de-enrol. The roster is not touched and nothing is written to
//     the log; the agent keeps its id and its keys, and re-handshakes.
//   - It does not tombstone liveness. hub.Liveness.Remove is TERMINAL and is
//     for an agent removed from the roster (LIVE-6-FU-REVOKE-TOMBSTONE); an
//     agent whose sessions were cleared is still enrolled. notifyAgentRemoved
//     is therefore NOT called.
//   - It does not cut a request that already authenticated. A request (a
//     parked long-poll, say) that passed Authenticate before the clear runs to
//     completion; the NEXT request presenting a cleared token is refused.
//
// # IDEMPOTENCY (invariant 10)
//
// The request carries the operator's idempotency key. The same key with the
// same target is a retry: it returns the ORIGINAL result and clears nothing
// again (a retry that cleared again would drop the sessions the agent
// re-established after the first clear). The same key with a DIFFERENT target
// is ErrIdempotencyKeyReused: refused, not applied, and not a disconnect.
// Keys are scoped to the operator that sent them.
//
// The remembered keys are IN MEMORY ONLY, like the sessions they guard, and
// are kept for clearKeyRetention. A restart drops every session, so a retry
// that straddles a restart has nothing of the original clear left to protect;
// see DECISIONS.md (2026-10-09, AUTH-7) for the trade.

// MaxClearKeyEntries bounds the remembered clear-sessions idempotency keys.
// The table FAILS CLOSED at this size (ErrCapacity) once expired entries are
// swept, like every other bound in this package: evicting a live key would turn
// a retry of it into a second clear.
const MaxClearKeyEntries = 1024

// clearKeyRetention is how long a clear-sessions idempotency key is
// remembered. It is SessionLifetime: far longer than any client retry window
// (the operator CLI's whole command is bounded by its -timeout, 30s by
// default), and long enough that every session that existed at the original
// clear has expired by the time the key is forgotten.
const clearKeyRetention = SessionLifetime

// ClearSessionsRequest is one operator-triggered clear.
type ClearSessionsRequest struct {
	// OperatorID is the AUTHENTICATED operator principal's id, never a body
	// field. It scopes the idempotency key.
	OperatorID string

	// AgentID is the fully-qualified target agent id (invariant 2).
	AgentID string

	// IdempotencyKey is the operator's key for this clear (invariant 10).
	IdempotencyKey string
}

// ClearSessionsResult reports one clear. It carries counts, never a token.
type ClearSessionsResult struct {
	// AgentID is the agent whose sessions were cleared.
	AgentID string

	// ActiveCleared is how many ACTIVE sessions (live credentials) were
	// dropped. PendingCleared is how many unsigned challenges were dropped.
	// Both are 0 for an agent that held none, which is a success.
	ActiveCleared  int
	PendingCleared int

	// ClearedAt is when the ORIGINAL clear ran.
	ClearedAt time.Time

	// Replayed is true when this call was a retry of an earlier clear under
	// the same key: the counts and ClearedAt are the original's and nothing
	// was dropped by this call.
	Replayed bool
}

// clearKey is one remembered clear.
type clearKey struct {
	agentID string
	result  ClearSessionsResult
}

// ClearAgentSessions drops every pending and active session of one agent, on
// an operator's authority. See the comment at the top of this file.
//
// Errors:
//   - ErrInvalidIdempotencyKey: the key is missing or malformed.
//   - ErrUnknownAgent: the id is malformed (invariant 2: unqualified, padded or
//     otherwise not a server-minted id), or well-formed but not enrolled.
//     Checked AFTER the key lookup, so a retry of a clear whose agent has since
//     left still returns the original result.
//   - ErrIdempotencyKeyReused: the key was used by this operator for a
//     different agent. Nothing is cleared.
//   - ErrCapacity: the remembered-key table is full of unexpired keys.
//     Nothing is cleared.
func (s *Service) ClearAgentSessions(req ClearSessionsRequest) (ClearSessionsResult, error) {
	if err := validateIdempotencyKey(req.IdempotencyKey); err != nil {
		return ClearSessionsResult{}, err
	}
	if req.OperatorID == "" {
		// Unreachable from the route, which passes the authenticated
		// principal. Refused rather than letting every operator share one key
		// space.
		return ClearSessionsResult{}, fmt.Errorf("%w: no operator id scopes this clear", ErrInvalidIdempotencyKey)
	}
	if _, _, _, err := ids.ParseAgentID(req.AgentID); err != nil {
		return ClearSessionsResult{}, fmt.Errorf("%w: %s", ErrUnknownAgent, err)
	}

	now := s.now()
	scoped := req.OperatorID + "\x00" + req.IdempotencyKey

	// sessMu covers the key lookup, the roster check, the drop and the key
	// record, so two concurrent requests under one key cannot both clear. The
	// order sessMu -> Roster is the one CompleteSession already takes.
	s.sessMu.Lock()
	defer s.sessMu.Unlock()

	if prev, ok := s.clearKeys[scoped]; ok && now.Sub(prev.result.ClearedAt) < clearKeyRetention {
		if prev.agentID != req.AgentID {
			return ClearSessionsResult{}, fmt.Errorf("%w: the key was used for a session clear of a different agent", ErrIdempotencyKeyReused)
		}
		out := prev.result
		out.Replayed = true
		return out, nil
	}

	if _, ok := s.roster.Get(req.AgentID); !ok {
		return ClearSessionsResult{}, fmt.Errorf("%w: %s is not enrolled on this bus", ErrUnknownAgent, req.AgentID)
	}

	// Make room for the key BEFORE dropping anything, so a full table refuses
	// the whole clear rather than clearing and then forgetting the key.
	if _, ok := s.clearKeys[scoped]; !ok && len(s.clearKeys) >= MaxClearKeyEntries {
		for k, v := range s.clearKeys {
			if now.Sub(v.result.ClearedAt) >= clearKeyRetention {
				delete(s.clearKeys, k)
			}
		}
		if len(s.clearKeys) >= MaxClearKeyEntries {
			return ClearSessionsResult{}, fmt.Errorf("%w: %d session-clear idempotency keys are remembered, at the limit of %d; one must age out (after %s) before another clear is accepted",
				ErrCapacity, len(s.clearKeys), MaxClearKeyEntries, clearKeyRetention)
		}
	}

	res := ClearSessionsResult{AgentID: req.AgentID, ClearedAt: now}
	for hash, sess := range s.sessions {
		if sess.AgentID != req.AgentID {
			continue
		}
		delete(s.sessions, hash)
		// An expired entry the sweep has not reached yet is not a credential
		// and is not counted: the counts say what this clear took away.
		if expired(sess, now) {
			continue
		}
		if sess.State == SessionActive {
			res.ActiveCleared++
		} else {
			res.PendingCleared++
		}
	}
	if s.clearKeys == nil {
		s.clearKeys = make(map[string]clearKey)
	}
	s.clearKeys[scoped] = clearKey{agentID: req.AgentID, result: res}
	return res, nil
}
