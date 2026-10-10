package httpapi

// AUTH-7: POST /v1/operator/agents/sessions/clear over real mutual TLS, on the
// INVMINT-8 operator rig (operatorsession_invmint8_test.go). Every test here is
// named TestOperatorClearSessions* (the task's proof pattern).

import (
	"crypto/ed25519"
	"net/http"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
)

func (r *opRig) clearSessions(c *http.Client, token string, body interface{}) opResp {
	return r.do(c, http.MethodPost, RouteOperatorAgentClearSessions, token, body)
}

func clearBody(agentID, key string) OperatorClearSessionsRequest {
	return OperatorClearSessionsRequest{AgentID: agentID, IdempotencyKey: key}
}

// agentGatePasses reports whether an AGENT token passes the agent gate, using
// GET on the leave route: 405 means the gate admitted it and the handler
// refused the method (nothing is applied), 401 means the gate refused it.
func (r *opRig) agentGatePasses(c *http.Client, token string) bool {
	r.t.Helper()
	got := r.do(c, http.MethodGet, RouteLeave, token, nil)
	switch got.status {
	case http.StatusMethodNotAllowed:
		return true
	case http.StatusUnauthorized:
		return false
	}
	r.t.Fatalf("GET %s = %d, want 405 (gate passed) or 401 (gate refused); body %s", RouteLeave, got.status, got.body)
	return false
}

// agentHandshake gives agent another active session through the service.
func (r *opRig) agentHandshake(agent *opPrincipal) (string, error) {
	r.t.Helper()
	ch, err := r.agents.BeginSession(agent.id)
	if err != nil {
		r.t.Fatalf("BeginSession(%s): %v", agent.id, err)
	}
	if _, err := r.agents.CompleteSession(ch.Token, ed25519.Sign(agent.priv, []byte(auth.SessionSigningContext+ch.Token))); err != nil {
		return "", err
	}
	r.tokens = append(r.tokens, ch.Token)
	return ch.Token, nil
}

// TestOperatorClearSessionsRefusesAgentCredential: no AGENT credential reaches
// the route, whichever certificate carries it, and an agent cannot clear
// another agent's (or its own) sessions through it.
func TestOperatorClearSessionsRefusesAgentCredential(t *testing.T) {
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
		got := r.clearSessions(c.client, c.token, clearBody(victim.id, "k-attack"))
		if got.status != http.StatusUnauthorized {
			t.Fatalf("%s: status = %d, want 401; body %s", c.what, got.status, got.body)
		}
		if strings.EqualFold(got.header.Get("Connection"), "close") {
			t.Fatalf("%s: the refusal disconnected; invariant 10 forbids it here", c.what)
		}
	}
	if !r.agentGatePasses(victim.client, victimTok) {
		t.Fatal("a refused clear dropped the victim's session")
	}

	// Control: the same request with an operator credential is served, so the
	// refusals above are the credential's, not a broken route.
	opTok := r.handshake(op)
	if got := r.clearSessions(op.client, opTok, clearBody(victim.id, "k-op")); got.status != http.StatusOK {
		t.Fatalf("control: operator clear = %d, want 200; body %s", got.status, got.body)
	}
	if r.agentGatePasses(victim.client, victimTok) {
		t.Fatal("control: the operator clear did not drop the victim's session")
	}
}

// TestOperatorClearSessionsClearedAgentHandshakesImmediately: the agent at its
// cap is refused a new session, the operator clears it, its old token is
// refused 401 at the agent gate, and a new handshake succeeds at once.
func TestOperatorClearSessionsClearedAgentHandshakesImmediately(t *testing.T) {
	r := newOpRig(t)
	stuck, stuckTok := r.addAgent("elastic-agent")
	bystander, bystanderTok := r.addAgent("bystander")
	op := r.addOperator("opal")
	opTok := r.handshake(op)

	// Fill the default per-agent cap (addAgent already holds one).
	for i := 1; i < auth.DefaultMaxActiveSessionsPerAgent; i++ {
		if _, err := r.agentHandshake(stuck); err != nil {
			t.Fatalf("handshake %d: %v", i+1, err)
		}
	}
	if _, err := r.agentHandshake(stuck); err == nil {
		t.Fatal("control: a handshake over the per-agent cap succeeded; the lockout this task fixes did not reproduce")
	}
	if !r.agentGatePasses(stuck.client, stuckTok) {
		t.Fatal("control: the stuck agent's first token does not pass the gate before the clear")
	}

	got := r.clearSessions(op.client, opTok, clearBody(stuck.id, "k-unstick"))
	if got.status != http.StatusOK {
		t.Fatalf("clear = %d, want 200; body %s", got.status, got.body)
	}
	if cc := got.header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var resp OperatorClearSessionsResponse
	opDecode(t, got.body, &resp)
	if resp.AgentID != stuck.id || resp.ActiveSessionsCleared != auth.DefaultMaxActiveSessionsPerAgent || resp.Replayed || resp.ClearedAt == "" {
		t.Fatalf("response = %+v, want %s with %d active cleared, not replayed", resp, stuck.id, auth.DefaultMaxActiveSessionsPerAgent)
	}

	if r.agentGatePasses(stuck.client, stuckTok) {
		t.Fatal("the cleared agent's old token still passes the agent gate")
	}
	if !r.agentGatePasses(bystander.client, bystanderTok) {
		t.Fatal("clearing one agent dropped another agent's session")
	}
	fresh, err := r.agentHandshake(stuck)
	if err != nil {
		t.Fatalf("handshake right after the clear: %v", err)
	}
	if !r.agentGatePasses(stuck.client, fresh) {
		t.Fatal("the cleared agent's NEW token does not pass the gate")
	}
	r.assertNoTokenLogged()
}

// TestOperatorClearSessionsLogsWhoAndHowMany: the action is attributed in the
// bus log with the operator, the target and the counts, and no token.
func TestOperatorClearSessionsLogsWhoAndHowMany(t *testing.T) {
	r := newOpRig(t)
	agent, _ := r.addAgent("worker")
	if _, err := r.agentHandshake(agent); err != nil {
		t.Fatal(err)
	}
	op := r.addOperator("opal")
	opTok := r.handshake(op)

	if got := r.clearSessions(op.client, opTok, clearBody(agent.id, "k-log")); got.status != http.StatusOK {
		t.Fatalf("clear = %d; body %s", got.status, got.body)
	}
	var line string
	for _, l := range strings.Split(r.logBuf.String(), "\n") {
		if strings.Contains(l, "operator CLEARED an agent's sessions") {
			if line != "" {
				t.Fatalf("two clear lines for one clear:\n%s\n%s", line, l)
			}
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no clear log line:\n%s", r.logBuf.String())
	}
	for _, want := range []string{
		"level=warn",
		"operator_id=" + op.id,
		"agent_id=" + agent.id,
		"active_sessions_cleared=2",
		"pending_challenges_cleared=0",
		"replayed=false",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("clear log line lacks %q:\n%s", want, line)
		}
	}
	// A replay is logged as one, not as a second clear.
	if got := r.clearSessions(op.client, opTok, clearBody(agent.id, "k-log")); got.status != http.StatusOK {
		t.Fatalf("replay = %d; body %s", got.status, got.body)
	}
	if n := strings.Count(r.logBuf.String(), "operator CLEARED an agent's sessions"); n != 1 {
		t.Fatalf("a replay logged a second clear (%d lines)", n)
	}
	if !strings.Contains(r.logBuf.String(), "operator session clear: idempotent retry") {
		t.Fatal("the replay was not logged")
	}
	r.assertNoTokenLogged()
}

// TestOperatorClearSessionsRetryIsIdempotent: same key + same agent replays the
// original result; same key + another agent is 409 with a stable code; zero
// sessions is a success; none of it disconnects.
func TestOperatorClearSessionsRetryIsIdempotent(t *testing.T) {
	r := newOpRig(t)
	a, _ := r.addAgent("worker")
	b, bTok := r.addAgent("helper")
	op := r.addOperator("opal")
	opTok := r.handshake(op)

	first := r.clearSessions(op.client, opTok, clearBody(a.id, "k1"))
	if first.status != http.StatusOK {
		t.Fatalf("first = %d; body %s", first.status, first.body)
	}
	var r1 OperatorClearSessionsResponse
	opDecode(t, first.body, &r1)

	aNew, err := r.agentHandshake(a)
	if err != nil {
		t.Fatal(err)
	}
	again := r.clearSessions(op.client, opTok, clearBody(a.id, "k1"))
	if again.status != http.StatusOK {
		t.Fatalf("retry = %d; body %s", again.status, again.body)
	}
	var r2 OperatorClearSessionsResponse
	opDecode(t, again.body, &r2)
	if !r2.Replayed || r2.ActiveSessionsCleared != r1.ActiveSessionsCleared || r2.ClearedAt != r1.ClearedAt {
		t.Fatalf("retry = %+v, want the original %+v with replayed=true", r2, r1)
	}
	if !r.agentGatePasses(a.client, aNew) {
		t.Fatal("a retry re-applied the clear and dropped the session made after the first")
	}

	reuse := r.clearSessions(op.client, opTok, clearBody(b.id, "k1"))
	wantCode(t, reuse, http.StatusConflict, CodeIdempotencyKeyReused, "key reused for another agent")
	if strings.EqualFold(reuse.header.Get("Connection"), "close") {
		t.Fatal("key reuse disconnected; invariant 10 says reject and log, do not disconnect")
	}
	if !r.agentGatePasses(b.client, bTok) {
		t.Fatal("a refused key reuse cleared the other agent")
	}

	zero := r.clearSessions(op.client, opTok, clearBody(a.id+"", "k-zero"))
	if zero.status != http.StatusOK {
		t.Fatalf("clear = %d; body %s", zero.status, zero.body)
	}
	zero = r.clearSessions(op.client, opTok, clearBody(a.id, "k-zero-2"))
	var rz OperatorClearSessionsResponse
	opDecode(t, zero.body, &rz)
	if zero.status != http.StatusOK || rz.ActiveSessionsCleared != 0 || rz.PendingChallengesCleared != 0 || rz.Replayed {
		t.Fatalf("clear of an agent with no sessions = %d %+v, want 200 with zero counts", zero.status, rz)
	}
}

// TestOperatorClearSessionsRouteRefusals: malformed and unqualified ids (invariant
// 2), an unknown agent, a bad key, unknown fields and the wrong method are
// refused without echoing the input; the route is an operator ACTION route and
// never on the allow-list.
func TestOperatorClearSessionsRouteRefusals(t *testing.T) {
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
		{"bare name", clearBody(name, "k"), http.StatusBadRequest, ""},
		{"padded id", clearBody(" "+agent.id+" ", "k"), http.StatusBadRequest, ""},
		{"no suffix", clearBody(opTestBusID+".worker", "k"), http.StatusBadRequest, ""},
		{"empty id", clearBody("", "k"), http.StatusBadRequest, ""},
		{"missing key", clearBody(agent.id, ""), http.StatusBadRequest, ""},
		{"bad key", clearBody(agent.id, "a b"), http.StatusBadRequest, ""},
		{"unknown field", `{"agent_id":"` + agent.id + `","idempotency_key":"k","token":"x"}`, http.StatusBadRequest, ""},
		{"unknown agent", clearBody(opTestBusID+".ghost-9", "k"), http.StatusNotFound, CodeAgentUnknown},
		{"another bus's agent", clearBody("bus-elsewhere."+name, "k"), http.StatusNotFound, CodeAgentUnknown},
	} {
		got := r.clearSessions(op.client, opTok, c.body)
		if c.code != "" {
			wantCode(t, got, c.status, c.code, c.what)
		} else if got.status != c.status {
			t.Fatalf("%s: status = %d, want %d; body %s", c.what, got.status, c.status, got.body)
		}
		if strings.Contains(got.body, "ghost") || strings.Contains(got.body, "elsewhere") {
			t.Fatalf("%s: the refusal echoes the request: %s", c.what, got.body)
		}
	}
	if got := r.do(op.client, http.MethodGet, RouteOperatorAgentClearSessions, opTok, nil); got.status != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405", got.status)
	}
	if !r.agentGatePasses(agent.client, agentTok) {
		t.Fatal("a refused request cleared the agent")
	}

	if IsUnauthenticatedRoute(RouteOperatorAgentClearSessions) {
		t.Fatal("the clear route is on the unauthenticated allow-list")
	}
	if class, ok := r.srv.operatorRoute(RouteOperatorAgentClearSessions); !ok || class != operatorRouteAction {
		t.Fatalf("the clear route is mounted as class %v (mounted %v), want an operator ACTION route", class, ok)
	}
	// Without an operator service nothing is mounted: the path falls to the
	// agent arm and an agent token is refused there.
	bare := New(Options{Identity: StaticIdentity(opTestBusID), Auth: r.agents})
	for _, p := range bare.OperatorRoutes() {
		if p == RouteOperatorAgentClearSessions {
			t.Fatal("the clear route is mounted on a server with no operator service")
		}
	}
}
