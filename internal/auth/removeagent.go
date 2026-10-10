package auth

import (
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/dodgymike/agent-bus/internal/ids"
)

// OPERATOR-INITIATED removal of ANOTHER agent from the roster (ADMIN-11).
//
// # WHY THIS EXISTS, AND WHY ON THE OPERATOR PLANE
//
// AUTH-4 shipped self-leave only (POST /v1/leave acts on the authenticated
// principal) and deferred removing ANOTHER agent to "a different authority
// model" (DECISIONS.md 2026-08-22). That model is the operator principal
// (INVMINT-1). The only caller of RemoveAgent is the operator ACTION route in
// internal/httpapi/operatoragents.go; no agent credential reaches it.
//
// # WHAT IT REUSES, AND WHAT IT DOES NOT ADD
//
// The removal is Roster.Remove — AUTH-4's durable tombstone (the "agent" wal
// kind with left_at set), written through the two-phase path and fsynced
// before Remove returns (invariants 4, 5). Then the agent's sessions are swept
// (revokeAgentSessions) and the agent-removed hook fires (notifyAgentRemoved,
// which tombstones liveness: LIVE-6-FU-REVOKE-TOMBSTONE). This is Leave's
// sequence, in Leave's order. No new record type, no new field on disk.
//
// The removal frees the ROSTER SLOT, never the id: the per-name suffix floor
// is durable in ids.OpenNameSuffixes and never reclaimed, so a re-enrolment
// under the same name gets a strictly higher suffix (invariant 1). Distinct-
// name growth stays bounded by invites redeemed, exactly as AUTH-4 argued:
// operator removal is one more way to free a slot, and filling a slot still
// costs an operator-minted invite.
//
// # ATTRIBUTION
//
// The operator id and the reason are NOT written to disk. This follows
// INVMINT-5 (DECISIONS.md 2026-10-04, item 1: "no revoker field on disk") and
// AUTH-4's tombstone, which carries no actor: adding an optional field to the
// tombstone would make it undecodable by every older binary (strict decode),
// for attribution the log line already provides. The route's WARN line
// carries operator_id, agent_id, reason and sessions_dropped.
//
// # IDEMPOTENCY (invariant 10)
//
//   - Same operator + same key + same agent + same reason: a retry. It returns
//     the ORIGINAL result with Replayed set and removes nothing again.
//   - Same operator + same key + different agent or reason:
//     ErrIdempotencyKeyReused. Nothing changes; the caller is not disconnected.
//   - A DIFFERENT key naming an agent that is already gone (removed by an
//     operator or by its own leave): AlreadyRemoved, with the ORIGINAL
//     departure instant from the durable tombstone (DepartureLookup). This is
//     also what a retry that straddles a restart gets, because the key table
//     is memory-only (like AUTH-7's) but the departure itself is durable.
//   - An agent that was never enrolled here: ErrUnknownAgent.

// MaxRemoveKeyEntries bounds the remembered removal idempotency keys. The table
// FAILS CLOSED at this size (ErrCapacity) once expired entries are swept:
// evicting a live key would turn a retry of it into a fresh request.
const MaxRemoveKeyEntries = 1024

// removeKeyRetention is how long a removal idempotency key is remembered. It
// matches AUTH-7's clearKeyRetention: far longer than any client retry
// window. After it, a retry still cannot re-apply anything — the agent is
// gone, so it answers AlreadyRemoved.
const removeKeyRetention = SessionLifetime

// MaxRemoveReasonLen is the longest operator-supplied removal reason, in
// bytes. The same limit as an invite revoke reason.
const MaxRemoveReasonLen = 128

// ErrInvalidRemoveReason is returned when the reason is empty, too long, not
// UTF-8, or contains a control character.
var ErrInvalidRemoveReason = errors.New("auth: invalid removal reason")

// RemoveAgentRequest is one operator removal.
type RemoveAgentRequest struct {
	// OperatorID is the AUTHENTICATED operator principal's id, never a body
	// field. It scopes the idempotency key.
	OperatorID string

	// AgentID is the fully-qualified target agent id (invariant 2).
	AgentID string

	// Reason is the operator's stated reason: 1-MaxRemoveReasonLen bytes of
	// UTF-8 with no control characters. It is logged, never stored on disk.
	Reason string

	// IdempotencyKey is the operator's key for this removal (invariant 10).
	IdempotencyKey string
}

// RemoveAgentResult reports one removal.
type RemoveAgentResult struct {
	// AgentID is the removed agent.
	AgentID string

	// RemovedAt is when the agent left the roster: this call's durable
	// tombstone, or, when AlreadyRemoved, the earlier tombstone's instant.
	RemovedAt time.Time

	// SessionsDropped is how many pending and active sessions this call
	// dropped. Normally 0 when AlreadyRemoved; non-zero there only when an
	// earlier attempt's tombstone committed but its sweep never ran.
	SessionsDropped int

	// AlreadyRemoved is true when the agent was already absent from the
	// roster because an earlier removal or its own leave had committed. No
	// tombstone was written by this call.
	AlreadyRemoved bool

	// Replayed is true when this call was a retry under the same key: every
	// other field is the original call's and nothing was done by this one.
	Replayed bool

	// TombstoneDurable is meaningful only alongside a non-nil error: true
	// when the durable removal committed even though Roster.Remove reported
	// an error (wal.ErrDiverged from this write), so the agent IS removed on
	// disk and its sessions were dropped; false when nothing was removed.
	TombstoneDurable bool
}

// removeKey is one remembered removal.
type removeKey struct {
	agentID    string
	reason     string
	recordedAt time.Time
	result     RemoveAgentResult
}

// validRemoveReason reports whether reason is 1-MaxRemoveReasonLen bytes of
// UTF-8 with no C0, DEL or C1 control character (the same rule as an invite
// label or revoke reason), so it is safe to write into a log line.
func validRemoveReason(reason string) bool {
	if reason == "" || len(reason) > MaxRemoveReasonLen || !utf8.ValidString(reason) {
		return false
	}
	for _, c := range reason {
		if c < 0x20 || c == 0x7f || (c >= 0x80 && c < 0xa0) {
			return false
		}
	}
	return true
}

// RemoveAgent durably removes ANOTHER agent from the roster on an operator's
// authority, then drops its sessions and tombstones its liveness. See the
// comment at the top of this file.
//
// Errors:
//   - ErrInvalidIdempotencyKey: the key is missing or malformed, or no
//     operator id scopes it.
//   - ErrInvalidRemoveReason: the reason is empty, too long or unsafe.
//   - ErrUnknownAgent: the id is malformed (invariant 2), or well-formed but
//     never enrolled here (another bus's id included).
//   - ErrIdempotencyKeyReused: this operator used the key for a different
//     agent or reason. Nothing is removed.
//   - ErrCapacity: the remembered-key table is full of unexpired keys.
//     Nothing is removed.
//   - any error from Roster.Remove. If the tombstone nevertheless committed
//     (Remove reported removed=true with wal.ErrDiverged), the sessions are
//     still dropped and the hook still fires before the error is returned, so
//     the running bus matches disk, and the returned result carries
//     TombstoneDurable=true. On an already-poisoned log nothing is written,
//     Remove reports removed=false, and nothing is dropped.
func (s *Service) RemoveAgent(req RemoveAgentRequest) (RemoveAgentResult, error) {
	if err := validateIdempotencyKey(req.IdempotencyKey); err != nil {
		return RemoveAgentResult{}, err
	}
	if req.OperatorID == "" {
		// Unreachable from the route, which passes the authenticated
		// principal. Refused rather than letting every operator share one key
		// space.
		return RemoveAgentResult{}, fmt.Errorf("%w: no operator id scopes this removal", ErrInvalidIdempotencyKey)
	}
	if _, _, _, err := ids.ParseAgentID(req.AgentID); err != nil {
		return RemoveAgentResult{}, fmt.Errorf("%w: %s", ErrUnknownAgent, err)
	}
	if !validRemoveReason(req.Reason) {
		return RemoveAgentResult{}, fmt.Errorf("%w: a reason is required: 1-%d bytes of UTF-8 with no control characters", ErrInvalidRemoveReason, MaxRemoveReasonLen)
	}

	scoped := req.OperatorID + "\x00" + req.IdempotencyKey

	s.removeMu.Lock()
	defer s.removeMu.Unlock()

	now := s.now()
	if prev, ok := s.removeKeys[scoped]; ok && now.Sub(prev.recordedAt) < removeKeyRetention {
		if prev.agentID != req.AgentID || prev.reason != req.Reason {
			return RemoveAgentResult{}, fmt.Errorf("%w: the key was used for a removal with a different agent or reason", ErrIdempotencyKeyReused)
		}
		out := prev.result
		out.Replayed = true
		return out, nil
	}

	// Make room for the key BEFORE removing anything, so a full table refuses
	// the whole removal rather than removing and then forgetting the key.
	if _, ok := s.removeKeys[scoped]; !ok && len(s.removeKeys) >= MaxRemoveKeyEntries {
		for k, v := range s.removeKeys {
			if now.Sub(v.recordedAt) >= removeKeyRetention {
				delete(s.removeKeys, k)
			}
		}
		if len(s.removeKeys) >= MaxRemoveKeyEntries {
			return RemoveAgentResult{}, fmt.Errorf("%w: %d agent-removal idempotency keys are remembered, at the limit of %d; one must age out (after %s) before another removal is accepted",
				ErrCapacity, len(s.removeKeys), MaxRemoveKeyEntries, removeKeyRetention)
		}
	}

	// The durable removal, under enrolMu exactly as Leave takes it, so it
	// cannot interleave with an enrolment's admission check.
	s.enrolMu.Lock()
	removed, err := s.roster.Remove(req.AgentID, now)
	s.enrolMu.Unlock()
	if err != nil {
		if removed {
			// The tombstone is on disk. Make the running bus match it before
			// reporting the failure: drop the sessions and fire the hook. The
			// key is not recorded; a retry finds the agent gone and answers
			// AlreadyRemoved.
			dropped := s.revokeAgentSessions(req.AgentID)
			s.notifyAgentRemoved(req.AgentID)
			return RemoveAgentResult{AgentID: req.AgentID, RemovedAt: now, SessionsDropped: dropped, TombstoneDurable: true}, err
		}
		return RemoveAgentResult{}, err
	}

	res := RemoveAgentResult{AgentID: req.AgentID, RemovedAt: now}
	if !removed {
		at, gone := s.departedAt(req.AgentID)
		if !gone {
			// Never on this roster (or its tombstone is unknown to a roster
			// without DepartureLookup). Nothing changed, so no key is recorded.
			return RemoveAgentResult{}, fmt.Errorf("%w: %s is not enrolled on this bus", ErrUnknownAgent, req.AgentID)
		}
		res.AlreadyRemoved = true
		res.RemovedAt = at
	}

	// AFTER the durable removal, never before (Leave's ordering, and its
	// reasoning): a session dropped for a removal that then failed to commit
	// would be a credential revoked with no durable record behind it. Run on
	// AlreadyRemoved too: both calls are idempotent, and they cover a first
	// attempt whose removal committed but whose response was lost.
	res.SessionsDropped = s.revokeAgentSessions(req.AgentID)
	s.notifyAgentRemoved(req.AgentID)

	if s.removeKeys == nil {
		s.removeKeys = make(map[string]removeKey)
	}
	s.removeKeys[scoped] = removeKey{agentID: req.AgentID, reason: req.Reason, recordedAt: now, result: res}
	return res, nil
}

// departedAt asks the roster when agentID left, if the roster can say.
func (s *Service) departedAt(agentID string) (time.Time, bool) {
	if d, ok := s.roster.(DepartureLookup); ok {
		return d.DepartedAt(agentID)
	}
	return time.Time{}, false
}
