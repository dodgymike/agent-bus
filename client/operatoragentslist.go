package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// The operator's roster read (TUI-36): the client half of GET
// /v1/operator/agents. It writes nothing on the bus.

const routeOperatorAgents = "/v1/operator/agents"

// operatorListAgentsOp names this operation in *Error.Op.
const operatorListAgentsOp = "operator agent list"

// agentListPageLimit is the page size ListAgents asks for: the bus's maximum
// (internal/httpapi OperatorAgentListMaxLimit).
const agentListPageLimit = 500

// maxAgentListPages bounds ListAgents' paging loop against a bus that never
// stops returning a cursor: 64 pages of 500 is 32000 agents, eight times the
// default roster bound.
const maxAgentListPages = 64

// OperatorAgent is one enrolled agent as the operator surface reports it:
// metadata only. The bus sends no key, certificate or session.
//
// AgentID and Name are validated to the agent-id alphabet; they are still
// text the bus chose, so pass them through TerminalSafe before printing.
type OperatorAgent struct {
	// AgentID is the fully-qualified id, "<bus-id>.<name>-<n>" (invariant 2).
	AgentID string `json:"agent_id"`
	// Name is the name the agent enrolled under.
	Name string `json:"name"`
	// EnrolledAt is when the bus accepted the enrolment.
	EnrolledAt time.Time `json:"enrolled_at"`
}

type operatorAgentWire struct {
	AgentID    string `json:"agent_id"`
	Name       string `json:"name"`
	EnrolledAt string `json:"enrolled_at"`
}

type operatorAgentListWire struct {
	Agents     []operatorAgentWire `json:"agents"`
	Total      int                 `json:"total"`
	NextCursor string              `json:"next_cursor"`
}

// ListAgents returns every agent enrolled on the RUNNING bus, sorted by
// AgentID, paging through GET /v1/operator/agents. It writes nothing.
//
// Every returned AgentID is fully qualified and unique; a page that breaks
// that, or the id order, is reported as KindServer. A bus that predates the
// route answers 404, reported as KindVersionSkew.
func (o *Operator) ListAgents(ctx context.Context) ([]OperatorAgent, error) {
	const op = operatorListAgentsOp
	ctx, cancel := o.withTimeout(ctx)
	defer cancel()
	var out []OperatorAgent
	cursor := ""
	for page := 0; ; page++ {
		if page >= maxAgentListPages {
			return nil, newError(KindServer, op,
				"the bus kept returning more pages than a roster can hold",
				"check the bus URL points at an agent-bus server")
		}
		q := url.Values{"limit": {strconv.Itoa(agentListPageLimit)}}
		if cursor != "" {
			q.Set("after", cursor)
		}
		var body operatorAgentListWire
		if err := o.authed(ctx, op, http.MethodGet, routeOperatorAgents+"?"+q.Encode(), nil, &body); err != nil {
			var e *Error
			if errors.As(err, &e) && e.Status == http.StatusNotFound {
				e.Kind = KindVersionSkew
				e.Message = "the bus does not serve the operator agent-list route (" + routeOperatorAgents + ")"
				e.Remedy = "the bus predates TUI-36; upgrade the bus, or type the agent's fully-qualified id"
			}
			return nil, err
		}
		if len(body.Agents) > agentListPageLimit {
			return nil, newError(KindServer, op,
				"the bus returned a page larger than the limit asked for",
				"check the bus URL points at an agent-bus server")
		}
		for _, w := range body.Agents {
			a, err := w.decode(op)
			if err != nil {
				return nil, err
			}
			// Strictly ascending across pages: this rules out a duplicate
			// and a page that rewinds.
			if n := len(out); n > 0 && a.AgentID <= out[n-1].AgentID {
				return nil, newError(KindServer, op,
					"the bus returned agents out of id order or more than once",
					"check the bus URL points at an agent-bus server")
			}
			out = append(out, a)
		}
		if body.NextCursor == "" {
			return out, nil
		}
		if body.NextCursor == cursor || len(body.Agents) == 0 {
			return nil, newError(KindServer, op,
				"the bus returned a page cursor that does not advance",
				"check the bus URL points at an agent-bus server")
		}
		cursor = body.NextCursor
	}
}

// decode validates one wire view: a fully-qualified id and a name in the
// agent-id alphabet, and a parseable enrolment time.
func (w operatorAgentWire) decode(op string) (OperatorAgent, error) {
	if err := validateServerAgentID(op, "agent id", w.AgentID); err != nil {
		return OperatorAgent{}, err
	}
	if err := validateServerField(op, "name", w.Name); err != nil {
		return OperatorAgent{}, err
	}
	if err := validateServerTimestamp(op, "enrolled_at", w.EnrolledAt); err != nil {
		return OperatorAgent{}, err
	}
	at, err := time.Parse(time.RFC3339Nano, w.EnrolledAt)
	if err != nil {
		return OperatorAgent{}, newError(KindServer, op,
			"the bus returned an agent with an unparseable enrolled_at",
			"check the bus URL points at an agent-bus server")
	}
	return OperatorAgent{AgentID: w.AgentID, Name: w.Name, EnrolledAt: at}, nil
}
