package client

// AUTH-7: (*Operator).ClearAgentSessions against a pinned-TLS stub bus that
// runs the real operator session handshake (operator_test.go's
// operatorStubBus handlers) and answers the clear route from a per-test
// handler. Every test here is named TestOperatorClearSessions* (the task's
// proof pattern).

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const clearTestAgent = "testbus.worker-1"

type clearSessionsStub struct {
	bus *operatorStubBus

	mu      sync.Mutex
	handler func(w http.ResponseWriter, r *http.Request)
	bodies  []string
}

func newClearSessionsStub(t *testing.T) (*clearSessionsStub, *Operator) {
	t.Helper()
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := &operatorStubBus{
		pub:          priv.Public().(ed25519.PublicKey),
		operatorID:   testOperatorID,
		pending:      map[string]bool{},
		active:       map[string]bool{},
		lifetime:     3600,
		refreshAfter: 2700,
	}
	b.certFP = sha256.Sum256(certDER)
	s := &clearSessionsStub{bus: b}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/operator/session/begin", b.handleBegin)
	mux.HandleFunc("/v1/operator/session/complete", b.handleComplete)
	mux.HandleFunc(routeOperatorAgentClearSessions, func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		authed := b.active[tok] && b.certOK(r)
		b.mu.Unlock()
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		s.mu.Lock()
		s.bodies = append(s.bodies, string(raw))
		h := s.handler
		s.mu.Unlock()
		if !authed {
			stubWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "operator credential refused"})
			return
		}
		if h == nil {
			stubWriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "no handler"})
			return
		}
		h(w, r)
	})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.requests++
		b.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	b.srv = srv
	return s, newTestOperator(t, b, dir)
}

func (s *clearSessionsStub) set(h func(w http.ResponseWriter, r *http.Request)) {
	s.mu.Lock()
	s.handler = h
	s.mu.Unlock()
}

func (s *clearSessionsStub) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

func clearOK(agentID string, active int, replayed bool) map[string]interface{} {
	return map[string]interface{}{
		"agent_id":                   agentID,
		"active_sessions_cleared":    active,
		"pending_challenges_cleared": 0,
		"cleared_at":                 time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
		"replayed":                   replayed,
	}
}

// TestOperatorClearSessionsClientUsageNeverHitsNetwork: an unqualified or
// padded id (invariant 2) and a malformed key are KindUsage and nothing is
// sent, not even a handshake.
func TestOperatorClearSessionsClientUsageNeverHitsNetwork(t *testing.T) {
	s, op := newClearSessionsStub(t)
	for _, c := range []struct{ name, id, key string }{
		{"empty id", "", ""},
		{"bare name", "worker-1", ""},
		{"trailing dot", "testbus.", ""},
		{"leading dot", ".worker-1", ""},
		{"leading space", " " + clearTestAgent, ""},
		{"trailing newline", clearTestAgent + "\n", ""},
		{"inner space", "testbus.worker 1", ""},
		{"bad key", clearTestAgent, "a b"},
		{"oversized key", clearTestAgent, strings.Repeat("k", 129)},
	} {
		_, err := op.ClearAgentSessions(context.Background(), c.id, c.key)
		if KindOf(err) != KindUsage || ExitCode(err) != ExitUsage {
			t.Errorf("%s: err = %v (kind %q), want KindUsage", c.name, err, KindOf(err))
		}
	}
	if _, _, _, n := s.bus.counts(); n != 0 {
		t.Fatalf("usage errors sent %d requests, want 0", n)
	}
}

// TestOperatorClearSessionsClientSuccess: the body is exactly {agent_id,
// idempotency_key}, a generated key is returned, a given key is sent as is,
// and replayed is decoded.
func TestOperatorClearSessionsClientSuccess(t *testing.T) {
	s, op := newClearSessionsStub(t)
	replayed := false
	s.set(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			stubWriteJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method"})
			return
		}
		stubWriteJSON(w, http.StatusOK, clearOK(clearTestAgent, 32, replayed))
	})
	got, err := op.ClearAgentSessions(context.Background(), clearTestAgent, "")
	if err != nil {
		t.Fatalf("ClearAgentSessions: %v", err)
	}
	if got.AgentID != clearTestAgent || got.ActiveSessionsCleared != 32 || got.Replayed || got.ClearedAt.IsZero() ||
		!strings.HasPrefix(got.IdempotencyKey, "opclear-") || got.Attempts != 1 {
		t.Fatalf("result = %+v", got)
	}
	replayed = true
	again, err := op.ClearAgentSessions(context.Background(), clearTestAgent, got.IdempotencyKey)
	if err != nil || !again.Replayed || again.IdempotencyKey != got.IdempotencyKey {
		t.Fatalf("retry = %+v, %v; want replayed under the same key", again, err)
	}
	bodies := s.sent()
	if len(bodies) != 2 {
		t.Fatalf("sent %d bodies, want 2", len(bodies))
	}
	for _, b := range bodies {
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(b), &m); err != nil {
			t.Fatalf("request body %q: %v", b, err)
		}
		if len(m) != 2 || m["agent_id"] != clearTestAgent || m["idempotency_key"] != got.IdempotencyKey {
			t.Fatalf("request body = %s, want exactly agent_id and the one idempotency_key", b)
		}
	}
	s.bus.checkNoFailures(t)
}

// TestOperatorClearSessionsClientRefusals: coded refusals are KindRejected with
// the key on the error; a 404 without the code is a missing route.
func TestOperatorClearSessionsClientRefusals(t *testing.T) {
	s, op := newClearSessionsStub(t)
	for _, c := range []struct {
		name   string
		status int
		body   map[string]string
		kind   Kind
		code   string
		reuse  bool
	}{
		{"404 agent_unknown", http.StatusNotFound, map[string]string{"error": "no agent", "code": ErrorCodeAgentUnknown}, KindRejected, ErrorCodeAgentUnknown, false},
		{"409 idempotency_key_reused", http.StatusConflict, map[string]string{"error": "reused", "code": ErrorCodeIdempotencyKeyReused}, KindRejected, ErrorCodeIdempotencyKeyReused, true},
		{"404 with no code (route missing)", http.StatusNotFound, map[string]string{"error": "not found"}, KindVersionSkew, "", false},
		{"400", http.StatusBadRequest, map[string]string{"error": "agent_id must be"}, KindRejected, "", false},
		{"500", http.StatusInternalServerError, map[string]string{"error": "internal error"}, KindServer, "", false},
	} {
		c := c
		s.set(func(w http.ResponseWriter, r *http.Request) { stubWriteJSON(w, c.status, c.body) })
		_, err := op.ClearAgentSessions(context.Background(), clearTestAgent, "k-fixed")
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("%s: err %T (%v) is not *Error", c.name, err, err)
		}
		if e.Kind != c.kind || e.Status != c.status || e.Code != c.code || IdempotencyKeyOf(err) != "k-fixed" {
			t.Errorf("%s: kind %q status %d code %q key %q; want kind %q status %d code %q key k-fixed (%v)",
				c.name, e.Kind, e.Status, e.Code, IdempotencyKeyOf(err), c.kind, c.status, c.code, err)
		}
		if errors.Is(err, ErrClearSessionsKeyReused) != c.reuse {
			t.Errorf("%s: errors.Is(ErrClearSessionsKeyReused) = %v, want %v", c.name, !c.reuse, c.reuse)
		}
		if c.code != "" && strings.Contains(e.Remedy, "upgrade") {
			t.Errorf("%s: a merits refusal is worded as a missing route: %q", c.name, e.Remedy)
		}
	}
	s.bus.checkNoFailures(t)
}

// TestOperatorClearSessionsClientRefusesWrongAnswer: a 200 for another agent,
// a negative count or an unparseable time is KindServer, not success.
func TestOperatorClearSessionsClientRefusesWrongAnswer(t *testing.T) {
	s, op := newClearSessionsStub(t)
	for _, c := range []struct {
		name string
		body map[string]interface{}
	}{
		{"other agent", clearOK("testbus.other-2", 1, false)},
		{"negative count", clearOK(clearTestAgent, -1, false)},
		{"bad time", func() map[string]interface{} {
			m := clearOK(clearTestAgent, 1, false)
			m["cleared_at"] = "yesterday"
			return m
		}()},
	} {
		c := c
		s.set(func(w http.ResponseWriter, r *http.Request) { stubWriteJSON(w, http.StatusOK, c.body) })
		if _, err := op.ClearAgentSessions(context.Background(), clearTestAgent, "k"); KindOf(err) != KindServer {
			t.Errorf("%s: err = %v (kind %q), want KindServer", c.name, err, KindOf(err))
		}
	}
}
