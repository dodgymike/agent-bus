package client

// ADMIN-11: (*Operator).RemoveAgent against a pinned-TLS stub bus that runs
// the real operator session handshake (operator_test.go's operatorStubBus
// handlers) and answers the removal route from a per-test handler. Every test
// here is named TestOperatorRemoveAgent* (the task's proof pattern), mirroring
// AUTH-7's TestOperatorClearSessions* in operatoragents_test.go.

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

const removeTestAgent = "testbus.worker-1"

type removeAgentStub struct {
	bus *operatorStubBus

	mu      sync.Mutex
	handler func(w http.ResponseWriter, r *http.Request)
	bodies  []string
}

func newRemoveAgentStub(t *testing.T) (*removeAgentStub, *Operator) {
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
	s := &removeAgentStub{bus: b}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/operator/session/begin", b.handleBegin)
	mux.HandleFunc("/v1/operator/session/complete", b.handleComplete)
	mux.HandleFunc(routeOperatorAgentRemove, func(w http.ResponseWriter, r *http.Request) {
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

func (s *removeAgentStub) set(h func(w http.ResponseWriter, r *http.Request)) {
	s.mu.Lock()
	s.handler = h
	s.mu.Unlock()
}

func (s *removeAgentStub) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.bodies...)
}

func removeOK(agentID string, sessionsDropped int, alreadyRemoved, replayed bool) map[string]interface{} {
	return map[string]interface{}{
		"agent_id":         agentID,
		"removed_at":       time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC).Format(time.RFC3339Nano),
		"sessions_dropped": sessionsDropped,
		"already_removed":  alreadyRemoved,
		"replayed":         replayed,
	}
}

// TestOperatorRemoveAgentRequiresFullyQualifiedID: an unqualified, padded or
// empty id (invariant 2) is refused as KindUsage BEFORE any request is sent —
// not even the operator handshake. A missing or malformed reason is refused
// the same way.
func TestOperatorRemoveAgentRequiresFullyQualifiedID(t *testing.T) {
	s, op := newRemoveAgentStub(t)
	for _, c := range []struct{ name, id, reason string }{
		{"empty id", "", "cleanup"},
		{"bare name", "worker-1", "cleanup"},
		{"trailing dot", "testbus.", "cleanup"},
		{"leading dot", ".worker-1", "cleanup"},
		{"leading space", " " + removeTestAgent, "cleanup"},
		{"trailing newline", removeTestAgent + "\n", "cleanup"},
		{"inner space", "testbus.worker 1", "cleanup"},
		{"trailing space", removeTestAgent + " ", "cleanup"},
		{"empty reason", removeTestAgent, ""},
		{"oversized reason", removeTestAgent, strings.Repeat("r", MaxRemoveReasonLen+1)},
		{"control char in reason", removeTestAgent, "bad\x00reason"},
	} {
		_, err := op.RemoveAgent(context.Background(), c.id, c.reason, "")
		if KindOf(err) != KindUsage || ExitCode(err) != ExitUsage {
			t.Errorf("%s: err = %v (kind %q), want KindUsage", c.name, err, KindOf(err))
		}
	}
	if _, _, _, n := s.bus.counts(); n != 0 {
		t.Fatalf("usage errors sent %d requests, want 0 (not even a handshake)", n)
	}
}

// TestOperatorRemoveAgentRetryIsIdempotent covers ADMIN-11's retry and refusal
// shapes:
//   - a network failure is retried under the SAME idempotency key;
//   - a 503 with Retry-After is retried under the SAME key;
//   - a 409 idempotency_key_reused maps to ErrRemoveAgentKeyReused, KindRejected;
//   - a 404 agent_unknown maps to KindRejected (not a missing route);
//   - a bare 404 maps to KindVersionSkew (the route itself is missing);
//   - a 200 naming a different agent is refused, not accepted as a success.
func TestOperatorRemoveAgentRetryIsIdempotent(t *testing.T) {
	t.Run("network failure resent under the same key", func(t *testing.T) {
		s, op := newRemoveAgentStub(t)
		var calls int
		var mu sync.Mutex
		s.set(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				// Aborting the handler drops the connection: the client sees a
				// transport failure, not an HTTP response, and retries through
				// the real loop in RemoveAgent (client/operatoragents.go).
				panic(http.ErrAbortHandler)
			}
			stubWriteJSON(w, http.StatusOK, removeOK(removeTestAgent, 1, false, false))
		})
		got, err := op.RemoveAgent(context.Background(), removeTestAgent, "stuck agent", "e2e-retry-key")
		if err != nil {
			t.Fatalf("RemoveAgent after one transport failure: %v", err)
		}
		if got.Attempts != 2 || got.IdempotencyKey != "e2e-retry-key" || got.SessionsDropped != 1 {
			t.Fatalf("result = %+v, want 2 attempts under e2e-retry-key", got)
		}
		bodies := s.sent()
		if len(bodies) != 2 {
			t.Fatalf("sent %d bodies, want 2 (the failed attempt and the retry)", len(bodies))
		}
		for _, b := range bodies {
			var m map[string]interface{}
			if err := json.Unmarshal([]byte(b), &m); err != nil {
				t.Fatalf("request body %q: %v", b, err)
			}
			if m["idempotency_key"] != "e2e-retry-key" || m["agent_id"] != removeTestAgent {
				t.Fatalf("request body = %s, want the SAME idempotency key on every attempt", b)
			}
		}
	})

	t.Run("503 with Retry-After resent under the same key", func(t *testing.T) {
		s, op := newRemoveAgentStub(t)
		var calls int
		var mu sync.Mutex
		s.set(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				w.Header().Set("Retry-After", "1")
				stubWriteJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "too many recent removals; retry later"})
				return
			}
			stubWriteJSON(w, http.StatusOK, removeOK(removeTestAgent, 0, false, false))
		})
		got, err := op.RemoveAgent(context.Background(), removeTestAgent, "capacity retry", "e2e-capacity-key")
		if err != nil {
			t.Fatalf("RemoveAgent after a 503 Retry-After: %v", err)
		}
		if got.Attempts != 2 || got.IdempotencyKey != "e2e-capacity-key" {
			t.Fatalf("result = %+v, want 2 attempts under e2e-capacity-key", got)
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
			if m["idempotency_key"] != "e2e-capacity-key" {
				t.Fatalf("request body = %s, want the SAME idempotency key on every attempt", b)
			}
		}
	})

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
		{"400", http.StatusBadRequest, map[string]string{"error": "reason must be"}, KindRejected, "", false},
		{"500", http.StatusInternalServerError, map[string]string{"error": "internal error"}, KindServer, "", false},
	} {
		c := c
		t.Run(c.name, func(t *testing.T) {
			s, op := newRemoveAgentStub(t)
			s.set(func(w http.ResponseWriter, r *http.Request) { stubWriteJSON(w, c.status, c.body) })
			_, err := op.RemoveAgent(context.Background(), removeTestAgent, "reason", "k-fixed")
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("err %T (%v) is not *Error", err, err)
			}
			if e.Kind != c.kind || e.Status != c.status || e.Code != c.code || IdempotencyKeyOf(err) != "k-fixed" {
				t.Fatalf("kind %q status %d code %q key %q; want kind %q status %d code %q key k-fixed (%v)",
					e.Kind, e.Status, e.Code, IdempotencyKeyOf(err), c.kind, c.status, c.code, err)
			}
			if errors.Is(err, ErrRemoveAgentKeyReused) != c.reuse {
				t.Fatalf("errors.Is(ErrRemoveAgentKeyReused) = %v, want %v", !c.reuse, c.reuse)
			}
			if c.code != "" && strings.Contains(e.Remedy, "upgrade") {
				t.Fatalf("a merits refusal is worded as a missing route: %q", e.Remedy)
			}
			s.bus.checkNoFailures(t)
		})
	}

	t.Run("a 200 naming a different agent is refused", func(t *testing.T) {
		s, op := newRemoveAgentStub(t)
		s.set(func(w http.ResponseWriter, r *http.Request) {
			stubWriteJSON(w, http.StatusOK, removeOK("testbus.other-2", 1, false, false))
		})
		_, err := op.RemoveAgent(context.Background(), removeTestAgent, "reason", "k")
		if KindOf(err) != KindServer {
			t.Fatalf("err = %v (kind %q), want KindServer: a 200 for a different agent must not be accepted as success", err, KindOf(err))
		}
	})
}
