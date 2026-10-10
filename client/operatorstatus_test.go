package client

// ADMIN-8: (*Operator).Status against a pinned-TLS stub bus that runs the
// real operator session handshake (operator_test.go's operatorStubBus) and
// answers the status route from a per-test handler. Every test here is named
// TestOperatorStatus* (the task's proof pattern).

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
	"sort"
	"strings"
	"sync"
	"testing"
)

type statusStub struct {
	bus *operatorStubBus

	mu      sync.Mutex
	handler func(w http.ResponseWriter, r *http.Request)
	methods []string
	bodies  []string
}

func newStatusStub(t *testing.T) (*statusStub, *Operator) {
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
	s := &statusStub{bus: b}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/operator/session/begin", b.handleBegin)
	mux.HandleFunc("/v1/operator/session/complete", b.handleComplete)
	mux.HandleFunc(routeOperatorStatus, func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		authed := b.active[tok] && b.certOK(r)
		b.mu.Unlock()
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		s.mu.Lock()
		s.methods = append(s.methods, r.Method+" "+r.URL.RequestURI())
		s.bodies = append(s.bodies, string(raw))
		h := s.handler
		s.mu.Unlock()
		if !authed {
			stubWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "operator credential refused"})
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

func (s *statusStub) serveRaw(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

// statusFullBody is a well-formed body with every section present. Its keys
// are the server's (internal/httpapi TestOperatorStatusFieldSetIsExhaustive).
const statusFullBody = `{"bus_id":"testbus","version":"v1.2.3","uptime_seconds":90.5,` +
	`"messages":{"retained":3,"retained_bytes":120,"oldest_seq":5,"head_seq":7,"dropped":4},` +
	`"agents":{"enrolled":2,"sessions":1},"operator_sessions":1,` +
	`"invites":{"retained":6,"replay_discards":{"undecodable":1,"unattributed":0,"refused":2,"withdrawn":0,"unremembered":0}}}`

// TestOperatorStatusClientDecodesFullBody: a GET with no body, and every
// field decoded.
func TestOperatorStatusClientDecodesFullBody(t *testing.T) {
	s, op := newStatusStub(t)
	s.serveRaw(http.StatusOK, statusFullBody)
	got, err := op.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	want := OperatorStatus{
		BusID: "testbus", Version: "v1.2.3", UptimeSeconds: 90.5, OperatorSessions: 1,
		Messages: &OperatorStatusMessages{Retained: 3, RetainedBytes: 120, OldestSeq: 5, HeadSeq: 7, Dropped: 4},
		Agents:   &OperatorStatusAgents{Enrolled: 2, Sessions: 1},
		Invites:  &OperatorStatusInvites{Retained: 6, ReplayDiscards: OperatorStatusInviteDiscards{Undecodable: 1, Refused: 2}},
	}
	gj, _ := json.Marshal(got)
	wj, _ := json.Marshal(want)
	if string(gj) != string(wj) {
		t.Fatalf("Status = %s, want %s", gj, wj)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.methods) != 1 || s.methods[0] != "GET "+routeOperatorStatus || s.bodies[0] != "" {
		t.Fatalf("requests = %q bodies %q, want one GET %s with no query and no body", s.methods, s.bodies, routeOperatorStatus)
	}
}

// TestOperatorStatusClientNullSections: a null section is nil, not zeros.
func TestOperatorStatusClientNullSections(t *testing.T) {
	s, op := newStatusStub(t)
	s.serveRaw(http.StatusOK, `{"bus_id":"testbus","version":"dev","uptime_seconds":0,"messages":null,"agents":null,"operator_sessions":0,"invites":null}`)
	got, err := op.Status(context.Background())
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if got.Messages != nil || got.Agents != nil || got.Invites != nil {
		t.Fatalf("Status = %+v, want every section nil", got)
	}
}

// TestOperatorStatusClientRefusesMalformedBodies: strict decoding at every
// level. Each case is KindServer and names why.
func TestOperatorStatusClientRefusesMalformedBodies(t *testing.T) {
	s, op := newStatusStub(t)
	mutate := func(f func(m map[string]interface{})) string {
		var m map[string]interface{}
		_ = json.Unmarshal([]byte(statusFullBody), &m)
		f(m)
		b, _ := json.Marshal(m)
		return string(b)
	}
	section := func(m map[string]interface{}, k string) map[string]interface{} {
		return m[k].(map[string]interface{})
	}
	for _, c := range []struct {
		name, body, why string
	}{
		{"extra top-level key", mutate(func(m map[string]interface{}) { m["data_dir"] = "/var/lib/bus" }), "not the expected JSON"},
		{"missing top-level key", mutate(func(m map[string]interface{}) { delete(m, "operator_sessions") }), "not the expected JSON"},
		{"missing section key", mutate(func(m map[string]interface{}) { delete(m, "invites") }), "not the expected JSON"},
		{"extra messages key", mutate(func(m map[string]interface{}) { section(m, "messages")["body"] = "x" }), "malformed messages"},
		{"missing messages key", mutate(func(m map[string]interface{}) { delete(section(m, "messages"), "dropped") }), "malformed messages"},
		{"extra agents key", mutate(func(m map[string]interface{}) { section(m, "agents")["ids"] = []string{"a"} }), "malformed agents"},
		{"missing agents key", mutate(func(m map[string]interface{}) { delete(section(m, "agents"), "sessions") }), "malformed agents"},
		{"missing invites key", mutate(func(m map[string]interface{}) { delete(section(m, "invites"), "retained") }), "malformed invites section"},
		{"missing discard key", mutate(func(m map[string]interface{}) {
			delete(section(section(m, "invites"), "replay_discards"), "withdrawn")
		}), "replay_discards"},
		{"null replay_discards", mutate(func(m map[string]interface{}) { section(m, "invites")["replay_discards"] = nil }), "replay_discards"},
		{"negative count", mutate(func(m map[string]interface{}) { section(m, "agents")["enrolled"] = -1 }), "negative agent count"},
		{"negative operator sessions", mutate(func(m map[string]interface{}) { m["operator_sessions"] = -1 }), "negative operator_sessions"},
		{"negative uptime", mutate(func(m map[string]interface{}) { m["uptime_seconds"] = -1 }), "uptime"},
		{"bus id with a control character", mutate(func(m map[string]interface{}) { m["bus_id"] = "bus\x1b[2J" }), "bus_id"},
		{"empty version", mutate(func(m map[string]interface{}) { m["version"] = "" }), "version"},
		{"trailing data", statusFullBody + `{}`, "not the expected JSON"},
	} {
		s.serveRaw(http.StatusOK, c.body)
		_, err := op.Status(context.Background())
		if KindOf(err) != KindServer {
			t.Errorf("%s: err = %v (kind %q), want KindServer", c.name, err, KindOf(err))
			continue
		}
		if !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: err = %v, want it to mention %q", c.name, err, c.why)
		}
	}
	// Control: the unmodified body decodes, so each failure above is the
	// mutation's.
	s.serveRaw(http.StatusOK, statusFullBody)
	if _, err := op.Status(context.Background()); err != nil {
		t.Fatalf("control: the unmodified body failed: %v", err)
	}
}

// statusAllKeyPaths is every key path in statusFullBody. It is the server's
// wantStatusKeys (internal/httpapi TestOperatorStatusFieldSetIsExhaustive);
// a drift between the two means the client and server disagree on the shape.
var statusAllKeyPaths = []string{
	"agents", "agents.enrolled", "agents.sessions",
	"bus_id",
	"invites", "invites.replay_discards",
	"invites.replay_discards.refused", "invites.replay_discards.unattributed",
	"invites.replay_discards.undecodable", "invites.replay_discards.unremembered",
	"invites.replay_discards.withdrawn", "invites.retained",
	"messages", "messages.dropped", "messages.head_seq", "messages.oldest_seq",
	"messages.retained", "messages.retained_bytes",
	"operator_sessions", "uptime_seconds", "version",
}

// statusBodyWith decodes statusFullBody, applies f to the object that holds
// the last element of path, and re-encodes.
func statusBodyWith(t *testing.T, path string, f func(parent map[string]interface{}, leaf string)) []byte {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(statusFullBody), &m); err != nil {
		t.Fatalf("decoding statusFullBody: %v", err)
	}
	parts := strings.Split(path, ".")
	parent := m
	for _, p := range parts[:len(parts)-1] {
		next, ok := parent[p].(map[string]interface{})
		if !ok {
			t.Fatalf("path %s: %s is not an object in statusFullBody", path, p)
		}
		parent = next
	}
	leaf := parts[len(parts)-1]
	if _, ok := parent[leaf]; !ok {
		t.Fatalf("path %s is not in statusFullBody; the case would pass vacuously", path)
	}
	f(parent, leaf)
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	return b
}

// statusDecodeCause returns the KindServer *Error's cause text, failing the
// test if err is not a KindServer *Error.
func statusDecodeCause(t *testing.T, what string, err error) string {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindServer {
		t.Fatalf("%s: err = %v (kind %q), want a KindServer *Error", what, err, KindOf(err))
	}
	if e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

// TestOperatorStatusClientRefusesEveryMissingKey: deleting ANY key at ANY level
// is refused, and refused for the right reason (decodeStrict's presence check),
// not by a later check that happens to trip on the zero value. Without the
// presence check a missing count would decode as 0 and be reported as fact.
func TestOperatorStatusClientRefusesEveryMissingKey(t *testing.T) {
	var doc map[string]interface{}
	if err := json.Unmarshal([]byte(statusFullBody), &doc); err != nil {
		t.Fatalf("decoding statusFullBody: %v", err)
	}
	var got []string
	var walk func(prefix string, v interface{})
	walk = func(prefix string, v interface{}) {
		m, ok := v.(map[string]interface{})
		if !ok {
			return
		}
		for k, child := range m {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			got = append(got, p)
			walk(p, child)
		}
	}
	walk("", doc)
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(statusAllKeyPaths, ",") {
		t.Fatalf("statusFullBody key paths = %q, want %q", got, statusAllKeyPaths)
	}

	if _, err := decodeOperatorStatus([]byte(statusFullBody)); err != nil {
		t.Fatalf("control: statusFullBody failed: %v", err)
	}
	for _, path := range statusAllKeyPaths {
		body := statusBodyWith(t, path, func(parent map[string]interface{}, leaf string) { delete(parent, leaf) })
		_, err := decodeOperatorStatus(body)
		leaf := path[strings.LastIndex(path, ".")+1:]
		cause := statusDecodeCause(t, "missing "+path, err)
		if want := `missing required field "` + leaf + `"`; !strings.Contains(cause, want) {
			t.Errorf("missing %s: cause = %q, want it to contain %q", path, cause, want)
		}
	}
}

// TestOperatorStatusClientRefusesEveryNegativeCount: every count is checked
// for sign, in every section. uptime_seconds and operator_sessions are covered
// in TestOperatorStatusClientRefusesMalformedBodies.
func TestOperatorStatusClientRefusesEveryNegativeCount(t *testing.T) {
	for _, c := range []struct{ path, why string }{
		{"messages.retained", "negative message count"},
		{"messages.retained_bytes", "negative message count"},
		{"agents.enrolled", "negative agent count"},
		{"agents.sessions", "negative agent count"},
		{"invites.retained", "negative invite count"},
		{"invites.replay_discards.undecodable", "negative invite count"},
		{"invites.replay_discards.unattributed", "negative invite count"},
		{"invites.replay_discards.refused", "negative invite count"},
		{"invites.replay_discards.withdrawn", "negative invite count"},
		{"invites.replay_discards.unremembered", "negative invite count"},
	} {
		body := statusBodyWith(t, c.path, func(parent map[string]interface{}, leaf string) { parent[leaf] = -1 })
		_, err := decodeOperatorStatus(body)
		statusDecodeCause(t, "negative "+c.path, err)
		if !strings.Contains(err.Error(), c.why) {
			t.Errorf("negative %s: err = %v, want it to mention %q", c.path, err, c.why)
		}
	}
	// The sequence fields are unsigned: a negative value is a decode error,
	// not a wrap-around to a huge sequence.
	for _, path := range []string{"messages.oldest_seq", "messages.head_seq", "messages.dropped"} {
		body := statusBodyWith(t, path, func(parent map[string]interface{}, leaf string) { parent[leaf] = -1 })
		_, err := decodeOperatorStatus(body)
		statusDecodeCause(t, "negative "+path, err)
	}
}

// TestOperatorStatusClient404IsVersionSkew: a bus without the route.
func TestOperatorStatusClient404IsVersionSkew(t *testing.T) {
	s, op := newStatusStub(t)
	s.serveRaw(http.StatusNotFound, `{"error":"not found"}`)
	_, err := op.Status(context.Background())
	if KindOf(err) != KindVersionSkew || !strings.Contains(err.Error(), "operator status route") {
		t.Fatalf("err = %v (kind %q), want KindVersionSkew naming the status route", err, KindOf(err))
	}
}

// TestOperatorStatusClientRefusedCredentialIsAuth: a bus that refuses every
// token: one re-handshake, then KindAuth.
func TestOperatorStatusClientRefusedCredentialIsAuth(t *testing.T) {
	s, op := newStatusStub(t)
	s.serveRaw(http.StatusUnauthorized, `{"error":"operator credential refused"}`)
	_, err := op.Status(context.Background())
	if KindOf(err) != KindAuth {
		t.Fatalf("err = %v (kind %q), want KindAuth", err, KindOf(err))
	}
	s.mu.Lock()
	n := len(s.methods)
	s.mu.Unlock()
	if n != 2 {
		t.Fatalf("status requests = %d, want 2 (one retry after a fresh handshake)", n)
	}
}

// TestOperatorStatusClientRefusesEveryNullScalar: a JSON null for any scalar,
// at any level, is refused. encoding/json would otherwise leave the field at 0,
// which reads as "the count is zero" when the bus sent no count. A null
// SECTION (messages, agents, invites) is legitimate and decodes to nil; a null
// replay_discards is refused by its own decode.
func TestOperatorStatusClientRefusesEveryNullScalar(t *testing.T) {
	sections := map[string]bool{"messages": true, "agents": true, "invites": true, "invites.replay_discards": true}
	n := 0
	for _, path := range statusAllKeyPaths {
		if sections[path] {
			continue
		}
		n++
		body := statusBodyWith(t, path, func(parent map[string]interface{}, leaf string) { parent[leaf] = nil })
		_, err := decodeOperatorStatus(body)
		cause := statusDecodeCause(t, "null "+path, err)
		leaf := path[strings.LastIndex(path, ".")+1:]
		if want := `field "` + leaf + `" is null`; !strings.Contains(cause, want) {
			t.Errorf("null %s: cause = %q, want it to contain %q", path, cause, want)
		}
	}
	if n != 17 {
		t.Fatalf("checked %d scalar paths, want 17; statusAllKeyPaths changed", n)
	}
}
