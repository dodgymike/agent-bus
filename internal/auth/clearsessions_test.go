package auth_test

// AUTH-7: Service.ClearAgentSessions, the operator-triggered clear of ONE
// agent's sessions. Every test here is named TestOperatorClearSessions* (the
// task's proof pattern).

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
)

const (
	clearOpA = "op:" + testBusID + ".alice-aaaaaaaaaaaaaaaa"
	clearOpB = "op:" + testBusID + ".bob-bbbbbbbbbbbbbbbb"
)

// clearHandshake runs begin -> sign -> complete and returns the active token,
// or the CompleteSession error.
func clearHandshake(t *testing.T, svc *auth.Service, agentID string, priv ed25519.PrivateKey) (string, error) {
	t.Helper()
	ch, err := svc.BeginSession(agentID)
	if err != nil {
		t.Fatalf("BeginSession(%s): %v", agentID, err)
	}
	if _, err := svc.CompleteSession(ch.Token, signToken(priv, ch.Token)); err != nil {
		return "", err
	}
	return ch.Token, nil
}

func clearReq(op, agentID, key string) auth.ClearSessionsRequest {
	return auth.ClearSessionsRequest{OperatorID: op, AgentID: agentID, IdempotencyKey: key}
}

// TestOperatorClearSessionsClearedAgentHandshakesImmediately reproduces the
// 2026-08-15 lockout: an agent at its per-agent cap is refused a new session;
// after the clear its old tokens are dead and it handshakes at once. Another
// agent's sessions are not touched.
func TestOperatorClearSessionsClearedAgentHandshakesImmediately(t *testing.T) {
	const capN = 4
	svc, _ := newService(t, auth.Options{MaxActiveSessionsPerAgent: capN})
	stuck, stuckPriv := enrolAgent(t, svc, "elastic-agent", "k-stuck")
	other, otherPriv := enrolAgent(t, svc, "bystander", "k-other")

	var stuckTokens []string
	for i := 0; i < capN; i++ {
		tok, err := clearHandshake(t, svc, stuck, stuckPriv)
		if err != nil {
			t.Fatalf("handshake %d of %d for %s: %v", i+1, capN, stuck, err)
		}
		stuckTokens = append(stuckTokens, tok)
	}
	otherTok, err := clearHandshake(t, svc, other, otherPriv)
	if err != nil {
		t.Fatalf("bystander handshake: %v", err)
	}
	// One pending challenge the clear must also drop.
	pending, err := svc.BeginSession(stuck)
	if err != nil {
		t.Fatalf("BeginSession for the pending challenge: %v", err)
	}

	// Control: the agent is locked out at its cap.
	if _, err := clearHandshake(t, svc, stuck, stuckPriv); !errors.Is(err, auth.ErrCapacity) {
		t.Fatalf("control: a handshake over the per-agent cap = %v, want ErrCapacity (the lockout this task fixes)", err)
	}

	res, err := svc.ClearAgentSessions(clearReq(clearOpA, stuck, "clear-1"))
	if err != nil {
		t.Fatalf("ClearAgentSessions: %v", err)
	}
	// The over-cap attempt above began a challenge too, so two are pending.
	if res.AgentID != stuck || res.ActiveCleared != capN || res.PendingCleared != 2 || res.Replayed || res.ClearedAt.IsZero() {
		t.Fatalf("result = %+v, want agent %s, %d active, 2 pending, not replayed, with a time", res, stuck, capN)
	}

	for i, tok := range stuckTokens {
		if _, err := svc.Authenticate(tok); !errors.Is(err, auth.ErrUnknownSession) {
			t.Fatalf("cleared token %d still authenticates (err %v)", i, err)
		}
	}
	if _, err := svc.CompleteSession(pending.Token, signToken(stuckPriv, pending.Token)); !errors.Is(err, auth.ErrUnknownSession) {
		t.Fatalf("a challenge pending at the clear completed afterwards (err %v); pending challenges must be dropped too", err)
	}
	if p, err := svc.Authenticate(otherTok); err != nil || p.AgentID != other {
		t.Fatalf("the bystander's session was disturbed: %+v %v", p, err)
	}

	// The point of the task: the agent handshakes again at once, with its own
	// key and its own id (it was not de-enrolled).
	fresh, err := clearHandshake(t, svc, stuck, stuckPriv)
	if err != nil {
		t.Fatalf("handshake right after the clear: %v", err)
	}
	if p, err := svc.Authenticate(fresh); err != nil || p.AgentID != stuck {
		t.Fatalf("fresh session = %+v %v, want agent %s", p, err, stuck)
	}
}

// TestOperatorClearSessionsRetryIsIdempotent covers invariant 10's two cases
// that must not be collapsed, plus the per-operator key scope.
func TestOperatorClearSessionsRetryIsIdempotent(t *testing.T) {
	svc, clock := newService(t, auth.Options{})
	a, aPriv := enrolAgent(t, svc, "worker", "k-a")
	b, bPriv := enrolAgent(t, svc, "helper", "k-b")
	for i := 0; i < 3; i++ {
		if _, err := clearHandshake(t, svc, a, aPriv); err != nil {
			t.Fatal(err)
		}
	}
	bTok, err := clearHandshake(t, svc, b, bPriv)
	if err != nil {
		t.Fatal(err)
	}

	first, err := svc.ClearAgentSessions(clearReq(clearOpA, a, "k1"))
	if err != nil || first.ActiveCleared != 3 || first.Replayed {
		t.Fatalf("first clear = %+v, %v; want 3 active, not replayed", first, err)
	}

	// The agent re-handshakes; a RETRY of the first clear must not drop it.
	aTok, err := clearHandshake(t, svc, a, aPriv)
	if err != nil {
		t.Fatal(err)
	}
	clock.Advance(1)
	again, err := svc.ClearAgentSessions(clearReq(clearOpA, a, "k1"))
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !again.Replayed || again.ActiveCleared != 3 || again.PendingCleared != 0 || !again.ClearedAt.Equal(first.ClearedAt) {
		t.Fatalf("retry = %+v, want the ORIGINAL result (3 active at %s) with Replayed", again, first.ClearedAt)
	}
	if _, err := svc.Authenticate(aTok); err != nil {
		t.Fatalf("a retry re-applied the clear and dropped the session established after it: %v", err)
	}

	// Same key, DIFFERENT agent: refused, nothing cleared.
	if _, err := svc.ClearAgentSessions(clearReq(clearOpA, b, "k1")); !errors.Is(err, auth.ErrIdempotencyKeyReused) {
		t.Fatalf("key reused for another agent = %v, want ErrIdempotencyKeyReused", err)
	}
	if _, err := svc.Authenticate(bTok); err != nil {
		t.Fatalf("a refused key-reuse cleared the other agent's session: %v", err)
	}

	// Keys are scoped per operator: another operator's "k1" is its own key.
	other, err := svc.ClearAgentSessions(clearReq(clearOpB, b, "k1"))
	if err != nil || other.Replayed || other.ActiveCleared != 1 {
		t.Fatalf("operator B's k1 = %+v, %v; want a fresh clear of 1 session", other, err)
	}

	// An agent with nothing to clear is a success reporting zero.
	zero, err := svc.ClearAgentSessions(clearReq(clearOpA, b, "k2"))
	if err != nil || zero.ActiveCleared != 0 || zero.PendingCleared != 0 || zero.Replayed {
		t.Fatalf("clear with no sessions = %+v, %v; want success with zero counts", zero, err)
	}
}

// TestOperatorClearSessionsRefusesBadInput: an id that is not a fully-qualified
// server-minted id (invariant 2), an unenrolled id and a bad key are refused,
// and none of them clears anything.
func TestOperatorClearSessionsRefusesBadInput(t *testing.T) {
	svc, _ := newService(t, auth.Options{})
	a, aPriv := enrolAgent(t, svc, "worker", "k-a")
	tok, err := clearHandshake(t, svc, a, aPriv)
	if err != nil {
		t.Fatal(err)
	}
	name := strings.TrimPrefix(a, testBusID+".")
	for _, c := range []struct {
		name, id, key string
		want          error
	}{
		{"bare name", name, "k", auth.ErrUnknownAgent},
		{"leading space", " " + a, "k", auth.ErrUnknownAgent},
		{"trailing space", a + " ", "k", auth.ErrUnknownAgent},
		{"trailing newline", a + "\n", "k", auth.ErrUnknownAgent},
		{"no suffix", testBusID + ".worker", "k", auth.ErrUnknownAgent},
		{"empty", "", "k", auth.ErrUnknownAgent},
		{"other bus", "bus-elsewhere." + name, "k", auth.ErrUnknownAgent},
		{"well-formed but not enrolled", testBusID + ".ghost-1", "k", auth.ErrUnknownAgent},
		{"empty key", a, "", auth.ErrInvalidIdempotencyKey},
		{"bad key byte", a, "k k", auth.ErrInvalidIdempotencyKey},
		{"oversized key", a, strings.Repeat("k", auth.MaxIdempotencyKeyLen+1), auth.ErrInvalidIdempotencyKey},
	} {
		if _, err := svc.ClearAgentSessions(clearReq(clearOpA, c.id, c.key)); !errors.Is(err, c.want) {
			t.Errorf("%s: err = %v, want %v", c.name, err, c.want)
		}
	}
	if _, err := svc.ClearAgentSessions(clearReq("", a, "k")); err == nil {
		t.Error("a clear with no operator id was accepted; the key would be unscoped")
	}
	if _, err := svc.Authenticate(tok); err != nil {
		t.Fatalf("a refused clear dropped the agent's session: %v", err)
	}
}

// TestOperatorClearSessionsKeyTableFailsClosed: the remembered-key table
// refuses at MaxClearKeyEntries rather than evicting a live key, and accepts
// again once keys pass their retention.
func TestOperatorClearSessionsKeyTableFailsClosed(t *testing.T) {
	svc, clock := newService(t, auth.Options{})
	a, aPriv := enrolAgent(t, svc, "worker", "k-a")
	for i := 0; i < auth.MaxClearKeyEntries; i++ {
		if _, err := svc.ClearAgentSessions(clearReq(clearOpA, a, fmt.Sprintf("fill-%d", i))); err != nil {
			t.Fatalf("filling key %d: %v", i, err)
		}
	}
	tok, err := clearHandshake(t, svc, a, aPriv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ClearAgentSessions(clearReq(clearOpA, a, "one-too-many")); !errors.Is(err, auth.ErrCapacity) {
		t.Fatalf("clear over the key table cap = %v, want ErrCapacity", err)
	}
	if _, err := svc.Authenticate(tok); err != nil {
		t.Fatalf("a clear refused at capacity still dropped the session: %v", err)
	}
	// A remembered key is still a replay at the cap (no new entry needed).
	if r, err := svc.ClearAgentSessions(clearReq(clearOpA, a, "fill-0")); err != nil || !r.Replayed {
		t.Fatalf("replay at the cap = %+v, %v; want Replayed", r, err)
	}

	clock.Advance(auth.SessionLifetime)
	res, err := svc.ClearAgentSessions(clearReq(clearOpA, a, "one-too-many"))
	if err != nil || res.Replayed {
		t.Fatalf("clear after the retention window = %+v, %v; want a fresh clear", res, err)
	}
	// The session established before the advance expired with the clock, so
	// it is dropped but not counted.
	if res.ActiveCleared != 0 {
		t.Fatalf("an expired session was counted as cleared: %+v", res)
	}
}
