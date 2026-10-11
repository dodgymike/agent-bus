package httpapi

// TUI-36: GET /v1/operator/agents over real mutual TLS, on the INVMINT-8
// operator rig (operatorsession_invmint8_test.go), which wires an
// enrolment-only hub over the same roster the agent auth service writes.
// Every test here is named TestOperatorListAgents* (the task's proof pattern).

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/hub"
)

// opRosterView adapts the auth roster to hub.RosterSource for the operator
// rig, as cmd/agent-bus's hubRoster does in production (and messages_test.go's
// authRosterView does for the external test package).
type opRosterView struct{ roster auth.Roster }

func (v opRosterView) Lookup(agentID string) (hub.Agent, bool) {
	e, ok := v.roster.Get(agentID)
	if !ok {
		return hub.Agent{}, false
	}
	return hub.Agent{AgentID: e.AgentID, Name: e.Name, EnrolledAt: e.EnrolledAt}, true
}

func (v opRosterView) List() []hub.Agent {
	entries := v.roster.List()
	out := make([]hub.Agent, 0, len(entries))
	for _, e := range entries {
		out = append(out, hub.Agent{AgentID: e.AgentID, Name: e.Name, EnrolledAt: e.EnrolledAt})
	}
	return out
}

func (r *opRig) listAgents(c *http.Client, token, query string) opResp {
	path := RouteOperatorAgents
	if query != "" {
		path += "?" + query
	}
	return r.do(c, http.MethodGet, path, token, nil)
}

// TestOperatorListAgentsRefusesAgentCredential: no AGENT credential reaches
// the route, whichever certificate carries it, and nothing is disconnected.
func TestOperatorListAgentsRefusesAgentCredential(t *testing.T) {
	r := newOpRig(t)
	agent, agentTok := r.addAgent("lister")
	op := r.addOperator("opal")
	bare := r.clientFor(nil)

	for _, c := range []struct {
		what   string
		client *http.Client
		token  string
	}{
		{"agent token over its own certificate", agent.client, agentTok},
		{"agent token over an operator's certificate", op.client, agentTok},
		{"no token over an agent certificate", agent.client, ""},
		{"no token, no certificate", bare, ""},
	} {
		got := r.listAgents(c.client, c.token, "")
		if got.status != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401; body %s", c.what, got.status, got.body)
		}
		if strings.Contains(got.body, agent.id) {
			t.Fatalf("%s: the refusal body names an enrolled agent: %s", c.what, got.body)
		}
	}

	// An operator token over a certificate that is not that operator's.
	opTok := r.handshake(op)
	if got := r.listAgents(agent.client, opTok, ""); got.status != http.StatusForbidden {
		t.Fatalf("operator token over an agent's certificate: status = %d, want 403; body %s", got.status, got.body)
	}
	r.assertNoTokenLogged()
}

// TestOperatorListAgentsMountedAsOperatorAction: the route is an exact
// operator ACTION path, never on the allow-list, and absent without a hub or
// without an operator service.
func TestOperatorListAgentsMountedAsOperatorAction(t *testing.T) {
	r := newOpRig(t)
	if IsUnauthenticatedRoute(RouteOperatorAgents) {
		t.Fatalf("%s is on unauthenticatedRoutes", RouteOperatorAgents)
	}
	if class, ok := r.srv.operatorRoute(RouteOperatorAgents); !ok || class != operatorRouteAction {
		t.Fatalf("%s: operatorRoute = (%v, %v), want (action, true)", RouteOperatorAgents, class, ok)
	}

	noHub := New(Options{Identity: StaticIdentity(opTestBusID), Auth: r.agents, Operators: r.ops})
	for _, p := range noHub.OperatorRoutes() {
		if p == RouteOperatorAgents {
			t.Fatalf("%s mounted on a server with no hub", RouteOperatorAgents)
		}
	}
	h, err := hub.Open(hub.Options{BusID: opTestBusID, Roster: hub.NewStaticRoster()})
	if err != nil {
		t.Fatalf("hub.Open: %v", err)
	}
	noOps := New(Options{Identity: StaticIdentity(opTestBusID), Auth: r.agents, Hub: h})
	if got := noOps.OperatorRoutes(); len(got) != 0 {
		t.Fatalf("OperatorRoutes() = %q without an operator service, want none", got)
	}
	rec := httptest.NewRecorder()
	noOps.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, RouteOperatorAgents, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET %s on a server without operators = %d, want 401", RouteOperatorAgents, rec.Code)
	}
}

// TestOperatorListAgentsReturnsRosterMetadataOnly: an operator sees every
// enrolled agent with its fully-qualified id, name and enrolment time, and
// nothing else. A departed agent is not listed.
func TestOperatorListAgentsReturnsRosterMetadataOnly(t *testing.T) {
	r := newOpRig(t)
	a, _ := r.addAgent("alpha")
	b, _ := r.addAgent("beta")
	gone, _ := r.addAgent("gamma")
	if _, err := r.agents.Leave(gone.id); err != nil {
		t.Fatalf("Leave(%s): %v", gone.id, err)
	}
	op := r.addOperator("opal")
	opTok := r.handshake(op)

	got := r.listAgents(op.client, opTok, "")
	if got.status != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200; body %s", RouteOperatorAgents, got.status, got.body)
	}
	if cc := got.header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var body OperatorAgentListResponse
	opDecode(t, got.body, &body)
	want := []string{a.id, b.id}
	sort.Strings(want)
	var ids []string
	for _, v := range body.Agents {
		ids = append(ids, v.AgentID)
		if !strings.HasPrefix(v.AgentID, opTestBusID+".") {
			t.Fatalf("agent_id %q is not qualified by the bus id %q (invariant 2)", v.AgentID, opTestBusID)
		}
		if v.Name == "" || v.EnrolledAt == "" {
			t.Fatalf("view %+v lacks a name or enrolled_at", v)
		}
	}
	if strings.Join(ids, ",") != strings.Join(want, ",") {
		t.Fatalf("listed %q, want exactly %q (sorted, departed agent absent)", ids, want)
	}
	if body.Total != 2 || body.NextCursor != "" {
		t.Fatalf("total=%d next_cursor=%q, want 2 and none", body.Total, body.NextCursor)
	}

	// No key or certificate material of any agent appears in the body.
	for _, p := range []*opPrincipal{a, b} {
		pub := []byte(p.priv.Public().(ed25519.PublicKey))
		fp := p.cert.Fingerprint()
		for _, s := range []string{
			base64.StdEncoding.EncodeToString(pub), base64.RawURLEncoding.EncodeToString(pub), hex.EncodeToString(pub),
			hex.EncodeToString(fp[:]), base64.StdEncoding.EncodeToString(fp[:]),
		} {
			if strings.Contains(got.body, s) {
				t.Fatalf("the list body carries key or certificate material of %s", p.id)
			}
		}
	}
	var raw struct {
		Agents []map[string]interface{} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(got.body), &raw); err != nil {
		t.Fatalf("decoding the body generically: %v", err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got.body), &top); err != nil {
		t.Fatalf("decoding the body's top level: %v", err)
	}
	for k := range top {
		if k != "agents" && k != "total" && k != "next_cursor" {
			t.Fatalf("the list body carries an unexpected top-level key %q", k)
		}
	}
	for _, v := range raw.Agents {
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if strings.Join(keys, ",") != "agent_id,enrolled_at,name" {
			t.Fatalf("an agent view carries keys %q, want exactly agent_id,enrolled_at,name", keys)
		}
	}
	r.assertNoTokenLogged()
}

// TestOperatorListAgentsViewFieldSetIsPinned: OperatorAgentView has exactly
// these JSON fields. Adding one is a disclosure to every operator and goes
// through the security gate.
func TestOperatorListAgentsViewFieldSetIsPinned(t *testing.T) {
	want := []string{"agent_id", "enrolled_at", "name"}
	var got []string
	ty := reflect.TypeOf(OperatorAgentView{})
	for i := 0; i < ty.NumField(); i++ {
		got = append(got, strings.Split(ty.Field(i).Tag.Get("json"), ",")[0])
	}
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("OperatorAgentView JSON fields = %q, want exactly %q", got, want)
	}
}

// TestOperatorListAgentsPagesPastARemovedCursor: the agent named by the
// cursor leaves between pages; the next page starts at the first id after the
// cursor, so nothing is skipped or repeated.
func TestOperatorListAgentsPagesPastARemovedCursor(t *testing.T) {
	r := newOpRig(t)
	var want []string
	for _, n := range []string{"ra", "rb", "rc", "rd"} {
		p, _ := r.addAgent(n)
		want = append(want, p.id)
	}
	sort.Strings(want)
	op := r.addOperator("opal")
	opTok := r.handshake(op)

	first := r.listAgents(op.client, opTok, "limit=2")
	var p1 OperatorAgentListResponse
	opDecode(t, first.body, &p1)
	if len(p1.Agents) != 2 || p1.NextCursor != want[1] {
		t.Fatalf("first page = %+v, want 2 agents and cursor %s", p1, want[1])
	}
	if _, err := r.agents.Leave(want[1]); err != nil {
		t.Fatalf("Leave(%s): %v", want[1], err)
	}
	second := r.listAgents(op.client, opTok, "limit=2&after="+p1.NextCursor)
	if second.status != http.StatusOK {
		t.Fatalf("page after a removed cursor = %d; body %s", second.status, second.body)
	}
	var p2 OperatorAgentListResponse
	opDecode(t, second.body, &p2)
	var got []string
	for _, v := range p2.Agents {
		got = append(got, v.AgentID)
	}
	if strings.Join(got, ",") != want[2]+","+want[3] || p2.NextCursor != "" || p2.Total != 3 {
		t.Fatalf("second page = %q next=%q total=%d; want [%s %s], no cursor, total 3", got, p2.NextCursor, p2.Total, want[2], want[3])
	}
}

// TestOperatorListAgentsPages: limit and after walk the roster in id order,
// every agent exactly once; a bad query is refused 400.
func TestOperatorListAgentsPages(t *testing.T) {
	r := newOpRig(t)
	var want []string
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		p, _ := r.addAgent("pg" + n)
		want = append(want, p.id)
	}
	sort.Strings(want)
	op := r.addOperator("opal")
	opTok := r.handshake(op)

	var seen []string
	cursor := ""
	for page := 0; page < 10; page++ {
		q := "limit=2"
		if cursor != "" {
			q += "&after=" + cursor
		}
		got := r.listAgents(op.client, opTok, q)
		if got.status != http.StatusOK {
			t.Fatalf("page %d: status = %d; body %s", page, got.status, got.body)
		}
		var body OperatorAgentListResponse
		opDecode(t, got.body, &body)
		if len(body.Agents) > 2 {
			t.Fatalf("page %d has %d agents, limit was 2", page, len(body.Agents))
		}
		if body.Total != len(want) {
			t.Fatalf("page %d: total = %d, want %d", page, body.Total, len(want))
		}
		for _, v := range body.Agents {
			seen = append(seen, v.AgentID)
		}
		if body.NextCursor == "" {
			break
		}
		cursor = body.NextCursor
	}
	if strings.Join(seen, ",") != strings.Join(want, ",") {
		t.Fatalf("paged %q, want %q", seen, want)
	}

	for _, q := range []string{
		"limit=0", "limit=501", "limit=x", "limit=1&limit=2",
		"after=not-qualified", "after=" + opTestBusID + ".x-01",
		"other=1", "limit=1&after=" + want[0] + "&other=1",
	} {
		got := r.listAgents(op.client, opTok, q)
		if got.status != http.StatusBadRequest {
			t.Fatalf("?%s: status = %d, want 400; body %s", q, got.status, got.body)
		}
		if strings.Contains(got.body, "not-qualified") || strings.Contains(got.body, "other") {
			t.Fatalf("?%s: the refusal quotes the request: %s", q, got.body)
		}
	}
	if got := r.do(op.client, http.MethodPost, RouteOperatorAgents, opTok, "{}"); got.status != http.StatusMethodNotAllowed {
		t.Fatalf("POST %s = %d, want 405", RouteOperatorAgents, got.status)
	}
}
