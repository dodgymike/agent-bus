package httpapi

import (
	"net/http"
	"sort"
	"strconv"

	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
)

// The operator's view of the roster (TUI-36). ACTION class on the operator
// plane: a bearer operator token AND the client certificate it is bound to
// (operatormount.go). An agent credential never reaches this handler; agents
// have their own roster route, GET /v1/agents, behind their own session.
//
// # WHAT IT DISCLOSES
//
// Metadata only: each enrolled agent's fully-qualified id (invariant 2), the
// name it enrolled under, and when the bus accepted the enrolment. That is
// exactly what GET /v1/agents gives an agent. The source is hub.Agents(),
// whose element type (hub.Agent) has no field for a public key, a
// certificate fingerprint or a session, so no such value can reach this
// body; OperatorAgentView copies named fields only, so a field later added to
// hub.Agent does not reach the wire by default.
//
// Liveness is deliberately not included: it has its own authorization model
// (LIVE-7, liveness_authz.go) and the operator's picker needs only the id.
//
// # WHY IT IS PAGED
//
// The roster holds up to auth.DefaultMaxRosterEntries agents by default and
// more when configured. A page is bounded so no body exceeds the client's
// 1 MiB read limit: an id is at most ids.MaxAgentIDLen bytes of
// [A-Za-z0-9_.-] (no JSON escaping), a name is a part of it, and the
// timestamp is about 35 bytes, so a view is well under 400 bytes and a full
// page of OperatorAgentListMaxLimit is under 200 KiB.
//
// The serving process reads its own in-memory roster, which holds only
// enrolments whose durable write completed; nothing here reads the log.
const (
	// RouteOperatorAgents lists the agents enrolled on the running bus (GET).
	RouteOperatorAgents = "/v1/operator/agents"
)

// List paging for RouteOperatorAgents.
const (
	OperatorAgentListDefaultLimit = 200
	OperatorAgentListMaxLimit     = 500
)

// OperatorAgentView is one enrolled agent as the operator surface shows it.
//
// IT HAS NO FIELD FOR A KEY, A CERTIFICATE OR A SESSION, and must not gain
// one. TestOperatorListAgentsViewFieldSetIsPinned pins the field set.
type OperatorAgentView struct {
	AgentID    string `json:"agent_id"`
	Name       string `json:"name"`
	EnrolledAt string `json:"enrolled_at"`
}

// OperatorAgentListResponse is GET /v1/operator/agents' body.
type OperatorAgentListResponse struct {
	Agents []OperatorAgentView `json:"agents"`

	// Total is how many agents the roster held when this page was built.
	Total int `json:"total"`

	// NextCursor is set when more agents follow; pass it back as ?after=.
	// It is opaque to clients.
	NextCursor string `json:"next_cursor,omitempty"`
}

// agentListBadQuery is the 400 body. It does not quote the request.
const agentListBadQuery = "the only query parameters are limit (1-500) and after (a next_cursor from a previous page), each at most once"

// mountOperatorAgentList registers the roster route when the server has an
// operator service and a hub (the hub's roster view is the source). It is
// called from mountOperatorAgents.
func (s *Server) mountOperatorAgentList(mux *http.ServeMux) {
	if s.operators == nil || s.hub == nil {
		return
	}
	s.mountOperatorRoute(mux, RouteOperatorAgents, operatorRouteAction, s.handleOperatorAgentList)
}

// handleOperatorAgentList serves GET /v1/operator/agents.
func (s *Server) handleOperatorAgentList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireGET(w, r) {
		return
	}
	if _, ok := OperatorPrincipalFromContext(r.Context()); !ok {
		// Unreachable: the operator arm attaches a principal or refuses.
		s.log.Error("operator agent list reached its handler without an operator principal",
			"request_id", RequestIDFromContext(r.Context()))
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	limit := OperatorAgentListDefaultLimit
	after := ""
	afterSet := false
	badQuery := false
	q := r.URL.Query()
	for k, vs := range q {
		if len(vs) != 1 {
			badQuery = true
			break
		}
		switch k {
		case "limit":
			n, err := strconv.Atoi(vs[0])
			if err != nil || n < 1 || n > OperatorAgentListMaxLimit {
				badQuery = true
			}
			limit = n
		case "after":
			// The cursor is the last agent id of the previous page. It must
			// be a well-formed fully-qualified id; anything else is a cursor
			// this server could not have produced.
			if _, _, _, err := ids.ParseAgentID(vs[0]); err != nil {
				badQuery = true
			}
			after, afterSet = vs[0], true
		default:
			badQuery = true
		}
	}
	if badQuery || len(q) > 2 {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: agentListBadQuery})
		return
	}

	// Sorted by AgentID (hub.Agents' contract); re-sorted here so the cursor
	// does not depend on that contract holding.
	all := s.hub.Agents()
	sort.Slice(all, func(i, j int) bool { return all[i].AgentID < all[j].AgentID })
	start := 0
	if afterSet {
		// The first agent strictly after the cursor. The cursor's own agent
		// may have been removed since; position is by key, not by presence.
		start = sort.Search(len(all), func(i int) bool { return all[i].AgentID > after })
	}
	end := start + limit
	if end > len(all) {
		end = len(all)
	}
	resp := OperatorAgentListResponse{Agents: make([]OperatorAgentView, 0, end-start), Total: len(all)}
	for _, a := range all[start:end] {
		resp.Agents = append(resp.Agents, operatorAgentView(a))
	}
	if end < len(all) && end > start {
		resp.NextCursor = all[end-1].AgentID
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// operatorAgentView copies the named metadata fields of one roster entry.
func operatorAgentView(a hub.Agent) OperatorAgentView {
	return OperatorAgentView{
		AgentID:    a.AgentID,
		Name:       a.Name,
		EnrolledAt: formatInstant(a.EnrolledAt),
	}
}
