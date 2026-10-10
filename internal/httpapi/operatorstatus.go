package httpapi

import (
	"math"
	"net/http"

	"github.com/dodgymike/agent-bus/internal/invite"
)

// GET /v1/operator/status (ADMIN-8): in-process counters for an authenticated
// OPERATOR. ACTION class on the operator plane (operatormount.go): a bearer
// operator token AND the client certificate it is bound to. An agent
// credential never reaches it (DECISIONS.md 2026-10-04 "INVMINT-1": operator
// actions authenticate the operator principal).
//
// # WHAT IT DISCLOSES
//
// AGGREGATES ONLY. Every field is a count, a sequence number, a duration, the
// build version or the bus id (which /v1/info already serves anonymously). It
// carries no agent id, operator id, invite id, token, key, certificate
// fingerprint, file path, listen address, peer bus or other configuration
// value. TestOperatorStatusFieldSetIsExhaustive pins the exact JSON key set,
// nested sections included, so adding a field is a deliberate change that the
// security gate sees; TestOperatorStatusLeaksNoConfiguration checks the body
// against the identifying values a populated server holds.
//
// # WHY A SECTION CAN BE NULL
//
// Each section reads a source the composition root may not have wired (the
// zero Options wires none). A section whose source is absent is JSON null, not
// zeros: a zero would claim "this bus holds no messages" when the truth is
// "this build does not serve messages". The KEY is always present, so the key
// set does not depend on configuration.
//
// # READ-ONLY
//
// Nothing here writes the durable log or changes any table. invite.Store.Len
// drops retention-expired records from the in-memory map (sweepLocked), which
// every other invite read already does; it writes nothing to disk.
const RouteOperatorStatus = "/v1/operator/status"

// OperatorStatusResponse is GET /v1/operator/status' body.
//
// Every key is always present. TestOperatorStatusFieldSetIsExhaustive pins the
// set; do not add a field without updating that test and CONTRACTS-HTTP.md.
type OperatorStatusResponse struct {
	// BusID is this bus's server-minted id (the value /v1/info serves).
	BusID string `json:"bus_id"`
	// Version is the build version (the value /v1/info serves).
	Version string `json:"version"`
	// UptimeSeconds is seconds since this process started, millisecond
	// precision.
	UptimeSeconds float64 `json:"uptime_seconds"`

	// Messages is the in-memory message store; null when this build serves no
	// messaging (Options.Hub nil).
	Messages *OperatorStatusMessages `json:"messages"`
	// Agents is the enrolment roster and the agent session table; null when
	// either source is not wired (Options.Auth or Options.RosterSize nil).
	Agents *OperatorStatusAgents `json:"agents"`
	// OperatorSessions is how many operator sessions are held, pending and
	// active together. The route is mounted only with an operator service, so
	// this is never absent.
	OperatorSessions int `json:"operator_sessions"`
	// Invites is the invite table; null when this build does not redeem
	// invites (Options.Invites nil).
	Invites *OperatorStatusInvites `json:"invites"`
}

// OperatorStatusMessages is store.Store.Stats. Sequences are not cursor
// positions (see store.Store.Stats).
type OperatorStatusMessages struct {
	// Retained is how many messages the store holds.
	Retained int `json:"retained"`
	// RetainedBytes is the body bytes those messages hold.
	RetainedBytes int64 `json:"retained_bytes"`
	// OldestSeq is the sequence of the oldest retained message; 0 when none.
	OldestSeq uint64 `json:"oldest_seq"`
	// HeadSeq is the highest sequence ever appended; 0 for an empty store.
	HeadSeq uint64 `json:"head_seq"`
	// Dropped is how many messages retention has evicted since start.
	Dropped uint64 `json:"dropped"`
}

// OperatorStatusAgents counts the agent plane.
type OperatorStatusAgents struct {
	// Enrolled is the roster size.
	Enrolled int `json:"enrolled"`
	// Sessions is how many agent sessions are held, pending and active
	// together (auth.Service.SessionCount).
	Sessions int `json:"sessions"`
}

// OperatorStatusInvites counts the invite table.
type OperatorStatusInvites struct {
	// Retained is invite.Store.Len: records held in any state (open,
	// redeemed, revoked) until their retention window passes. It is NOT a
	// count of usable invites.
	Retained int `json:"retained"`
	// ReplayDiscards is what startup replay discarded from the invite table
	// (invite.Store.Discards; invariant 6 requires each discard to be logged,
	// this is the count of those log lines' subjects).
	ReplayDiscards OperatorStatusInviteDiscards `json:"replay_discards"`
}

// OperatorStatusInviteDiscards mirrors invite.DiscardCounts field for field.
type OperatorStatusInviteDiscards struct {
	Undecodable  int `json:"undecodable"`
	Unattributed int `json:"unattributed"`
	Refused      int `json:"refused"`
	Withdrawn    int `json:"withdrawn"`
	Unremembered int `json:"unremembered"`
}

// operatorStatusBadQuery is the fixed 400 body for a request with a query
// string. It does not quote the request.
const operatorStatusBadQuery = "this route takes no query parameters"

// mountOperatorStatus registers the status route whenever an operator service
// is present. It needs no other source: each section it cannot fill is null.
func (s *Server) mountOperatorStatus(mux *http.ServeMux) {
	if s.operators == nil {
		return
	}
	s.mountOperatorRoute(mux, RouteOperatorStatus, operatorRouteAction, s.handleOperatorStatus)
}

// handleOperatorStatus serves GET /v1/operator/status.
func (s *Server) handleOperatorStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireGET(w, r) {
		return
	}
	if _, ok := OperatorPrincipalFromContext(r.Context()); !ok {
		// Unreachable: the operator arm attaches a principal or refuses.
		s.log.Error("operator status reached its handler without an operator principal",
			"request_id", RequestIDFromContext(r.Context()))
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}
	if r.URL.RawQuery != "" {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: operatorStatusBadQuery})
		return
	}
	s.writeJSON(w, r, http.StatusOK, s.operatorStatus())
}

// operatorStatus reads every source once. Each source takes its own lock;
// the sections are therefore not one atomic snapshot, which a status display
// does not need.
func (s *Server) operatorStatus() OperatorStatusResponse {
	uptime := s.now().Sub(s.startedAt).Seconds()
	if uptime < 0 {
		uptime = 0
	}
	out := OperatorStatusResponse{
		BusID:            s.identity.BusID(),
		Version:          s.version,
		UptimeSeconds:    math.Round(uptime*1000) / 1000,
		OperatorSessions: s.operators.SessionCount(),
	}
	if s.hub != nil {
		if st := s.hub.Store(); st != nil {
			count, bytes, oldest, head, dropped := st.Stats()
			out.Messages = &OperatorStatusMessages{
				Retained:      count,
				RetainedBytes: bytes,
				OldestSeq:     oldest,
				HeadSeq:       head,
				Dropped:       dropped,
			}
		}
	}
	if s.auth != nil && s.rosterSize != nil {
		out.Agents = &OperatorStatusAgents{
			Enrolled: s.rosterSize(),
			Sessions: s.auth.SessionCount(),
		}
	}
	if s.invites != nil {
		out.Invites = &OperatorStatusInvites{
			Retained:       s.invites.Len(),
			ReplayDiscards: inviteDiscardsView(s.invites.Discards()),
		}
	}
	return out
}

// inviteDiscardsView copies invite.DiscardCounts field by field, so a field
// added there does not reach the wire by default.
func inviteDiscardsView(d invite.DiscardCounts) OperatorStatusInviteDiscards {
	return OperatorStatusInviteDiscards{
		Undecodable:  d.Undecodable,
		Unattributed: d.Unattributed,
		Refused:      d.Refused,
		Withdrawn:    d.Withdrawn,
		Unremembered: d.Unremembered,
	}
}
