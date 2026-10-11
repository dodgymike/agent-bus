package client

// TUI-36: (*Operator).ListAgents against a pinned-TLS stub bus that runs the
// real operator session handshake (operator_test.go's operatorStubBus) and
// answers GET /v1/operator/agents from a per-test handler. Every test here is
// named TestOperatorListAgents* (the task's proof pattern).

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type listAgentsStub struct {
	bus *operatorStubBus

	mu      sync.Mutex
	handler func(w http.ResponseWriter, r *http.Request)
	queries []string
}

func newListAgentsStub(t *testing.T) (*listAgentsStub, *Operator) {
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
	s := &listAgentsStub{bus: b}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/operator/session/begin", b.handleBegin)
	mux.HandleFunc("/v1/operator/session/complete", b.handleComplete)
	mux.HandleFunc(routeOperatorAgents, func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		authed := b.active[tok] && b.certOK(r)
		b.mu.Unlock()
		s.mu.Lock()
		s.queries = append(s.queries, r.Method+" "+r.URL.RawQuery)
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
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	b.srv = srv
	return s, newTestOperator(t, b, dir)
}

func (s *listAgentsStub) set(h func(w http.ResponseWriter, r *http.Request)) {
	s.mu.Lock()
	s.handler = h
	s.mu.Unlock()
}

func (s *listAgentsStub) sent() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.queries...)
}

var listAgentsAt = time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)

func agentView(id string) map[string]interface{} {
	name := strings.SplitN(id, ".", 2)[1]
	return map[string]interface{}{"agent_id": id, "name": name[:strings.LastIndex(name, "-")], "enrolled_at": listAgentsAt}
}

// pagedRoster serves ids in pages of size, honouring after.
func pagedRoster(ids []string, size int) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		start := 0
		if a := r.URL.Query().Get("after"); a != "" {
			for start < len(ids) && ids[start] <= a {
				start++
			}
		}
		end := start + size
		if end > len(ids) {
			end = len(ids)
		}
		page := []map[string]interface{}{}
		for _, id := range ids[start:end] {
			page = append(page, agentView(id))
		}
		body := map[string]interface{}{"agents": page, "total": len(ids)}
		if end < len(ids) {
			body["next_cursor"] = ids[end-1]
		}
		stubWriteJSON(w, http.StatusOK, body)
	}
}

// TestOperatorListAgentsClientPagesThroughTheRoster: every page is fetched
// with GET, limit=500 and the previous cursor, and the result is every agent
// in id order.
func TestOperatorListAgentsClientPagesThroughTheRoster(t *testing.T) {
	s, op := newListAgentsStub(t)
	var ids []string
	for i := 1; i <= 7; i++ {
		ids = append(ids, "testbus.w"+strconv.Itoa(i)+"-1")
	}
	s.set(pagedRoster(ids, 3))
	got, err := op.ListAgents(context.Background())
	if err != nil {
		t.Fatalf("ListAgents: %v", err)
	}
	if len(got) != len(ids) {
		t.Fatalf("got %d agents, want %d", len(got), len(ids))
	}
	for i, a := range got {
		if a.AgentID != ids[i] || a.Name == "" || a.EnrolledAt.IsZero() {
			t.Fatalf("agent %d = %+v, want id %s with a name and time", i, a, ids[i])
		}
	}
	q := s.sent()
	if len(q) != 3 || q[0] != "GET limit=500" || q[1] != "GET after=testbus.w3-1&limit=500" || q[2] != "GET after=testbus.w6-1&limit=500" {
		t.Fatalf("requests = %q, want three GETs with limit=500 and the advancing cursor", q)
	}
}

// TestOperatorListAgentsClientEmptyRoster: an empty roster is an empty
// result, not an error.
func TestOperatorListAgentsClientEmptyRoster(t *testing.T) {
	s, op := newListAgentsStub(t)
	s.set(pagedRoster(nil, 3))
	got, err := op.ListAgents(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("ListAgents on an empty roster = %v, %v; want none, nil", got, err)
	}
}

// TestOperatorListAgentsClientRefusesMalformedAnswers: an unqualified or
// out-of-alphabet id, a control character in a name, a bad time, a
// duplicate, a rewinding page and a stuck cursor are KindServer, never data.
func TestOperatorListAgentsClientRefusesMalformedAnswers(t *testing.T) {
	good := agentView("testbus.ok-1")
	with := func(k, v string) map[string]interface{} {
		m := map[string]interface{}{}
		for kk, vv := range good {
			m[kk] = vv
		}
		m[k] = v
		return m
	}
	for _, c := range []struct {
		name string
		body map[string]interface{}
	}{
		{"unqualified id", map[string]interface{}{"agents": []interface{}{with("agent_id", "ok-1")}}},
		{"escape in id", map[string]interface{}{"agents": []interface{}{with("agent_id", "testbus.\x1b[2Jok-1")}}},
		{"bidi override in name", map[string]interface{}{"agents": []interface{}{with("name", "ok‮")}}},
		{"empty name", map[string]interface{}{"agents": []interface{}{with("name", "")}}},
		{"bad time", map[string]interface{}{"agents": []interface{}{with("enrolled_at", "yesterday")}}},
		{"duplicate", map[string]interface{}{"agents": []interface{}{good, good}}},
		{"out of order", map[string]interface{}{"agents": []interface{}{agentView("testbus.b-1"), agentView("testbus.a-1")}}},
		{"stuck cursor", map[string]interface{}{"agents": []interface{}{}, "next_cursor": "testbus.ok-1"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, op := newListAgentsStub(t)
			s.set(func(w http.ResponseWriter, r *http.Request) { stubWriteJSON(w, http.StatusOK, c.body) })
			got, err := op.ListAgents(context.Background())
			if KindOf(err) != KindServer {
				t.Fatalf("err = %v (kind %q), got %v; want KindServer", err, KindOf(err), got)
			}
			if got != nil {
				t.Fatalf("returned %v alongside the error", got)
			}
		})
	}
}

// TestOperatorListAgentsClientOldBusIsVersionSkew: a bus without the route
// answers 404, which is KindVersionSkew with an upgrade remedy.
func TestOperatorListAgentsClientOldBusIsVersionSkew(t *testing.T) {
	s, op := newListAgentsStub(t)
	s.set(func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	_, err := op.ListAgents(context.Background())
	if KindOf(err) != KindVersionSkew {
		t.Fatalf("err = %v (kind %q), want KindVersionSkew", err, KindOf(err))
	}
	if msg := fmt.Sprint(err); !strings.Contains(msg, "agent-list route ("+routeOperatorAgents+")") {
		t.Fatalf("err %q does not name the agent-list route", msg)
	}
}
