package httpapi

// ADMIN-11: POST /v1/operator/agents/remove over real mutual TLS, on the
// INVMINT-8 operator rig (operatorsession_invmint8_test.go). Every test here is
// named TestOperatorRemoveAgent* (the task's proof pattern).

import (
	"net/http"
	"strings"
	"testing"
)

func (r *opRig) removeAgent(c *http.Client, token string, body interface{}) opResp {
	return r.do(c, http.MethodPost, RouteOperatorAgentRemove, token, body)
}

func removeBody(agentID, reason, key string) OperatorRemoveAgentRequest {
	return OperatorRemoveAgentRequest{AgentID: agentID, Reason: reason, IdempotencyKey: key}
}

// agentEnrolled reports whether agentID can still start a handshake.
func (r *opRig) agentEnrolled(agentID string) bool {
	_, err := r.agents.BeginSession(agentID)
	return err == nil
}

// TestOperatorRemoveAgentRefusesAgentCredential: no AGENT credential reaches
// the route, whichever certificate carries it; an agent cannot remove another
// agent (or itself) through it. The route is an operator ACTION route and is
// not on the allow-list.
func TestOperatorRemoveAgentRefusesAgentCredential(t *testing.T) {
	r := newOpRig(t)
	victim, victimTok := r.addAgent("victim")
	attacker, attackerTok := r.addAgent("attacker")
	op := r.addOperator("opal")

	for _, c := range []struct {
		what   string
		client *http.Client
		token  string
	}{
		{"agent token over its own certificate", attacker.client, attackerTok},
		{"agent token over an operator's certificate", op.client, attackerTok},
		{"victim's own token over its own certificate", victim.client, victimTok},
		{"no token", attacker.client, ""},
	} {
		got := r.removeAgent(c.client, c.token, removeBody(victim.id, "attack", "k-attack"))
		if got.status != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401; body %s", c.what, got.status, got.body)
		}
		if strings.EqualFold(got.header.Get("Connection"), "close") {
			t.Fatalf("%s: the refusal disconnected; invariant 10 forbids it here", c.what)
		}
	}
	if !r.agentEnrolled(victim.id) || !r.agentGatePasses(victim.client, victimTok) {
		t.Fatal("a refused removal removed the victim or dropped its session")
	}

	if IsUnauthenticatedRoute(RouteOperatorAgentRemove) {
		t.Fatal("the removal route is on the unauthenticated allow-list")
	}
	if class, ok := r.srv.operatorRoute(RouteOperatorAgentRemove); !ok || class != operatorRouteAction {
		t.Fatalf("the removal route is mounted as class %v (mounted %v), want an operator ACTION route", class, ok)
	}
	bare := New(Options{Identity: StaticIdentity(opTestBusID), Auth: r.agents})
	for _, p := range bare.OperatorRoutes() {
		if p == RouteOperatorAgentRemove {
			t.Fatal("the removal route is mounted on a server with no operator service")
		}
	}

	// Control: the same request with an operator credential is served, so the
	// refusals above are the credential's, not a broken route.
	opTok := r.handshake(op)
	if got := r.removeAgent(op.client, opTok, removeBody(victim.id, "control", "k-op")); got.status != http.StatusOK {
		t.Fatalf("control: operator removal = %d, want 200; body %s", got.status, got.body)
	}
	if r.agentEnrolled(victim.id) {
		t.Fatal("control: the operator removal did not remove the victim")
	}
}

// TestOperatorRemoveAgentDropsSessions: the removed agent's token is refused at
// the agent gate at once, it cannot handshake, a bystander is untouched, and
// the removal is attributed in the log (operator, agent, reason, count) with
// no token.
func TestOperatorRemoveAgentDropsSessions(t *testing.T) {
	r := newOpRig(t)
	victim, victimTok := r.addAgent("worker")
	if _, err := r.agentHandshake(victim); err != nil {
		t.Fatal(err)
	}
	bystander, bystanderTok := r.addAgent("bystander")
	op := r.addOperator("opal")
	opTok := r.handshake(op)

	got := r.removeAgent(op.client, opTok, removeBody(victim.id, "key leaked", "k-rm"))
	if got.status != http.StatusOK {
		t.Fatalf("remove = %d; body %s", got.status, got.body)
	}
	if cc := got.header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var resp OperatorRemoveAgentResponse
	opDecode(t, got.body, &resp)
	if resp.AgentID != victim.id || resp.SessionsDropped != 2 || resp.AlreadyRemoved || resp.Replayed || resp.RemovedAt == "" {
		t.Fatalf("response = %+v, want %s removed with 2 sessions dropped", resp, victim.id)
	}
	if r.agentGatePasses(victim.client, victimTok) {
		t.Fatal("the removed agent's token still passes the agent gate")
	}
	if r.agentEnrolled(victim.id) {
		t.Fatal("the removed agent can still begin a handshake")
	}
	if !r.agentGatePasses(bystander.client, bystanderTok) {
		t.Fatal("removing one agent dropped another agent's session")
	}

	var line string
	for _, l := range strings.Split(r.logBuf.String(), "\n") {
		if strings.Contains(l, "operator REMOVED an agent from the roster") {
			if line != "" {
				t.Fatalf("two removal lines for one removal:\n%s\n%s", line, l)
			}
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no removal log line:\n%s", r.logBuf.String())
	}
	for _, want := range []string{
		"level=warn",
		"operator_id=" + op.id,
		"agent_id=" + victim.id,
		`reason="key leaked"`,
		"sessions_dropped=2",
		"already_removed=false",
		"replayed=false",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("removal log line lacks %q:\n%s", want, line)
		}
	}
	r.assertNoTokenLogged()
}

// TestOperatorRemoveAgentRetryIsIdempotent: same key + same body replays the
// original; same key + different agent or reason is 409 with a stable code; a
// new key on a removed agent is 200 already_removed; none of it disconnects.
func TestOperatorRemoveAgentRetryIsIdempotent(t *testing.T) {
	r := newOpRig(t)
	a, _ := r.addAgent("worker")
	b, bTok := r.addAgent("helper")
	op := r.addOperator("opal")
	opTok := r.handshake(op)

	first := r.removeAgent(op.client, opTok, removeBody(a.id, "retire", "k1"))
	if first.status != http.StatusOK {
		t.Fatalf("first = %d; body %s", first.status, first.body)
	}
	var r1 OperatorRemoveAgentResponse
	opDecode(t, first.body, &r1)

	again := r.removeAgent(op.client, opTok, removeBody(a.id, "retire", "k1"))
	if again.status != http.StatusOK {
		t.Fatalf("retry = %d; body %s", again.status, again.body)
	}
	var r2 OperatorRemoveAgentResponse
	opDecode(t, again.body, &r2)
	if !r2.Replayed || r2.RemovedAt != r1.RemovedAt || r2.SessionsDropped != r1.SessionsDropped || r2.AlreadyRemoved {
		t.Fatalf("retry = %+v, want the original %+v with replayed=true", r2, r1)
	}
	if n := strings.Count(r.logBuf.String(), "operator REMOVED an agent from the roster"); n != 1 {
		t.Fatalf("a replay logged a second removal (%d lines)", n)
	}

	for _, c := range []struct {
		what string
		body OperatorRemoveAgentRequest
	}{
		{"another agent", removeBody(b.id, "retire", "k1")},
		{"another reason", removeBody(a.id, "a different reason", "k1")},
	} {
		got := r.removeAgent(op.client, opTok, c.body)
		wantCode(t, got, http.StatusConflict, CodeIdempotencyKeyReused, "key reused for "+c.what)
		if strings.EqualFold(got.header.Get("Connection"), "close") {
			t.Fatalf("key reuse (%s) disconnected; invariant 10 says reject and log, do not disconnect", c.what)
		}
	}
	if !r.agentGatePasses(b.client, bTok) || !r.agentEnrolled(b.id) {
		t.Fatal("a refused key reuse removed the other agent")
	}

	gone := r.removeAgent(op.client, opTok, removeBody(a.id, "retire", "k2"))
	if gone.status != http.StatusOK {
		t.Fatalf("new key on a removed agent = %d; body %s", gone.status, gone.body)
	}
	var rg OperatorRemoveAgentResponse
	opDecode(t, gone.body, &rg)
	if !rg.AlreadyRemoved || rg.Replayed || rg.RemovedAt != r1.RemovedAt {
		t.Fatalf("new key on a removed agent = %+v, want already_removed at %s", rg, r1.RemovedAt)
	}
}

// TestOperatorRemoveAgentRequiresFullyQualifiedID: malformed and unqualified
// ids (invariant 2), an unknown agent, a bad reason, a bad key, unknown fields
// and the wrong method are refused without echoing the input or removing
// anything.
func TestOperatorRemoveAgentRequiresFullyQualifiedID(t *testing.T) {
	r := newOpRig(t)
	agent, agentTok := r.addAgent("worker")
	op := r.addOperator("opal")
	opTok := r.handshake(op)
	name := strings.TrimPrefix(agent.id, opTestBusID+".")

	for _, c := range []struct {
		what   string
		body   interface{}
		status int
		code   string
	}{
		{"bare name", removeBody(name, "r", "k"), http.StatusBadRequest, ""},
		{"padded id", removeBody(" "+agent.id+" ", "r", "k"), http.StatusBadRequest, ""},
		{"no suffix", removeBody(opTestBusID+".worker", "r", "k"), http.StatusBadRequest, ""},
		{"empty id", removeBody("", "r", "k"), http.StatusBadRequest, ""},
		{"missing reason", removeBody(agent.id, "", "k"), http.StatusBadRequest, ""},
		{"control char in reason", removeBody(agent.id, "a\x1b[2Jb", "k"), http.StatusBadRequest, ""},
		{"reason too long", removeBody(agent.id, strings.Repeat("r", 129), "k"), http.StatusBadRequest, ""},
		{"missing key", removeBody(agent.id, "r", ""), http.StatusBadRequest, ""},
		{"bad key", removeBody(agent.id, "r", "a b"), http.StatusBadRequest, ""},
		{"unknown field", `{"agent_id":"` + agent.id + `","reason":"r","idempotency_key":"k","operator_id":"x"}`, http.StatusBadRequest, ""},
		{"unknown agent", removeBody(opTestBusID+".ghost-9", "r", "k"), http.StatusNotFound, CodeAgentUnknown},
		{"another bus's agent", removeBody("bus-elsewhere."+name, "r", "k"), http.StatusNotFound, CodeAgentUnknown},
	} {
		got := r.removeAgent(op.client, opTok, c.body)
		if c.code != "" {
			wantCode(t, got, c.status, c.code, c.what)
		} else if got.status != c.status {
			t.Fatalf("%s: status = %d, want %d; body %s", c.what, got.status, c.status, got.body)
		}
		if strings.Contains(got.body, "ghost") || strings.Contains(got.body, "elsewhere") || strings.Contains(got.body, "\x1b") {
			t.Fatalf("%s: the refusal echoes the request: %s", c.what, got.body)
		}
	}
	if got := r.do(op.client, http.MethodGet, RouteOperatorAgentRemove, opTok, nil); got.status != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", got.status)
	}
	if !r.agentGatePasses(agent.client, agentTok) || !r.agentEnrolled(agent.id) {
		t.Fatal("a refused request removed the agent")
	}
	if strings.Contains(r.logBuf.String(), "\x1b") {
		t.Fatal("a refused reason with a control character reached the log")
	}
}
