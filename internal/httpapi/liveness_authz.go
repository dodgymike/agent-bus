package httpapi

// LIVE-7 — who may see agent liveness, and exactly what they see.
//
// This file is the authorization and privacy rule for the liveness route that
// LIVE-6 will add. It is written and tested BEFORE that route exists so the
// route cannot ship a weaker rule: LIVE-6's handler must build its response by
// calling LivenessView with the authenticated principal and s.hub.Agents(), and
// must not assemble entries any other way.
//
// The rule, from the operator ruling Q2 (DECISIONS.md 2026-10-02, LIVE-1;
// docs/live/LIVE-1-DECISION.md §D8):
//
//   - AUDIENCE. Exactly the audience of GET /v1/agents: an authenticated agent
//     that is on THIS bus's roster. A caller that is absent from the roster (it
//     left, or was revoked) is refused, even if a request from it reached the
//     handler; D9 requires a parked liveness poll to re-check this on wake.
//   - SUBJECTS. Exactly the ids GET /v1/agents lists for the same caller, and
//     only the LOCAL ones (bus-id prefix equals this bus, invariant 2). Foreign
//     (relayed) agents are absent in Phase 1, not refused. An agent that left is
//     absent, because it is absent from the roster. No id outside the roster set
//     ever appears, so the view is not an enumeration oracle beyond /v1/agents.
//   - FIELDS. agent_id, state, age_s, and nothing else. No reason field ("left",
//     "revoked", "expired", "TLS reset"), no name, no enrolment time, no wall
//     clock. age_s is whole seconds, floored, and present only for alive and
//     stale. TestLivenessSubscriptionAuthorizationAndPrivacy pins the set.
//   - NO PER-ID LOOKUP. This function takes no subject argument. There is
//     deliberately no way to ask about one agent id, so there is no answer that
//     distinguishes an unknown id from a foreign one from a departed one.
//   - ONE REFUSAL. Every refusal returns the same error value, whatever the
//     reason, so a caller cannot learn why it was refused.
//
// The handler maps ErrLivenessRefused to the same 401 a request with a
// revoked session gets from authMiddleware (wwwAuthenticateInvalidToken). It
// is not a distinct status or body.
//
// The route must also stay OFF unauthenticatedRoutes (invariant 3);
// liveness_guard_test.go fails if any path containing "liveness" is added there.
//
// Bounding rule (DECISIONS.md 2026-10-02): liveness is read-only presentation.
// Nothing here is an input to send, relay, ACK, id allocation or any log record.

import (
	"errors"
	"sort"
	"time"

	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
)

// Liveness states on the wire (LIVE-1 RULING_STATES). "removed" is an event on
// the watch, not a state, and is not produced here.
const (
	LivenessStateUnknown = "unknown"
	LivenessStateAlive   = "alive"
	LivenessStateStale   = "stale"
)

// ErrLivenessRefused is the ONLY error LivenessView returns. It is one value
// for every refusal reason on purpose: see the file comment.
var ErrLivenessRefused = errors.New("liveness: caller is not permitted to view this bus's liveness")

// LivenessEntry is one agent's liveness as a caller sees it. These three fields
// are the complete wire field set (LIVE-1 §D8). Adding a field is a privacy
// decision that needs a DECISIONS.md entry, and the field-set test will fail
// until it is made.
type LivenessEntry struct {
	// AgentID is the fully-qualified "<bus-id>.<agent-id>" (invariant 2).
	AgentID string `json:"agent_id"`

	// State is one of LivenessStateUnknown, LivenessStateAlive,
	// LivenessStateStale.
	State string `json:"state"`

	// AgeS is whole seconds since the agent was last observed, floored. It is
	// nil (absent on the wire) when State is unknown.
	AgeS *int64 `json:"age_s,omitempty"`
}

// LivenessObservation is what the liveness tracker (LIVE-2) reports for one
// agent. Age is measured on the monotonic clock and is meaningful only for
// alive and stale.
type LivenessObservation struct {
	State string
	Age   time.Duration
}

// LivenessLookup returns the tracker's observation for agentID, and false when
// it has none. It is called only with ids already taken from the roster, so it
// cannot be used to probe an id the caller supplied.
type LivenessLookup func(agentID string) (LivenessObservation, bool)

// LivenessView returns the liveness entries caller may see, sorted by AgentID,
// or ErrLivenessRefused.
//
// localBusID is this bus's id. caller is the authenticated principal's agent
// id (AgentIDFromContext). roster must be this bus's roster as GET /v1/agents
// reads it (s.hub.Agents()); passing any other list breaks the "same audience,
// same ids" rule. lookup may be nil, in which case every entry is unknown.
//
// The function is pure: it reads only its arguments and holds no state.
func LivenessView(localBusID, caller string, roster []hub.Agent, lookup LivenessLookup) ([]LivenessEntry, error) {
	if localBusID == "" || !livenessLocalAgent(localBusID, caller) {
		return nil, ErrLivenessRefused
	}

	callerOnRoster := false
	seen := make(map[string]struct{}, len(roster))
	out := make([]LivenessEntry, 0, len(roster))
	for _, a := range roster {
		if !livenessLocalAgent(localBusID, a.AgentID) {
			// Foreign (relayed) or malformed: absent, not refused (Phase 1).
			continue
		}
		if _, dup := seen[a.AgentID]; dup {
			continue
		}
		seen[a.AgentID] = struct{}{}
		if a.AgentID == caller {
			callerOnRoster = true
		}
		out = append(out, livenessEntryFor(a.AgentID, lookup))
	}
	if !callerOnRoster {
		// Left, revoked, or never enrolled here. Nothing is returned, not even
		// the size of the roster.
		return nil, ErrLivenessRefused
	}

	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out, nil
}

// livenessLocalAgent reports whether id is a well-formed fully-qualified agent
// id whose bus prefix is exactly localBusID. The comparison is exact, not
// case-folded: every local id is minted by this bus from localBusID, so an id
// that differs only in case was not minted here, and excluding it fails closed.
func livenessLocalAgent(localBusID, id string) bool {
	if id == "" {
		return false
	}
	busID, _, _, err := ids.ParseAgentID(id)
	if err != nil {
		return false
	}
	return busID == localBusID
}

// livenessEntryFor builds one entry. Anything the tracker reports that is not
// one of the two timed states becomes unknown with no age, so an unexpected
// state string (for example a reason) can never reach the wire.
func livenessEntryFor(agentID string, lookup LivenessLookup) LivenessEntry {
	e := LivenessEntry{AgentID: agentID, State: LivenessStateUnknown}
	if lookup == nil {
		return e
	}
	obs, ok := lookup(agentID)
	if !ok {
		return e
	}
	switch obs.State {
	case LivenessStateAlive, LivenessStateStale:
		age := int64(obs.Age / time.Second) // floors for non-negative durations
		if age < 0 {
			age = 0
		}
		e.State = obs.State
		e.AgeS = &age
	}
	return e
}
