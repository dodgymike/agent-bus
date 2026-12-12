package httpapi_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
)

// capClock is a manual clock for the auth service.
type capClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *capClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *capClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func newCapServer(t *testing.T, opts auth.Options) (*httpapi.Server, *capClock) {
	t.Helper()
	minter, err := ids.NewAgentIDMinter(authTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	clock := &capClock{now: time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)}
	opts.Minter = minter
	opts.Now = clock.Now
	svc, err := auth.NewService(opts)
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}
	var logBuf bytes.Buffer
	srv := httpapi.New(httpapi.Options{
		Identity: testIdentity(authTestBusID),
		Logger:   logging.New(&logBuf, logging.LevelDebug),
		Auth:     svc,
	})
	return srv, clock
}

// capBegin begins a session over HTTP and returns the token.
func capBegin(t *testing.T, srv *httpapi.Server, agentID string) string {
	t.Helper()
	rec := postJSON(t, srv, httpapi.RouteSessionBegin, `{"agent_id":"`+agentID+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("begin status = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	tok, _ := decodeBody(t, rec)["token"].(string)
	if tok == "" {
		t.Fatalf("begin returned no token: %s", rec.Body.String())
	}
	return tok
}

func capCompleteBody(priv ed25519.PrivateKey, token string) string {
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(auth.SessionSigningContext+token)))
	return `{"token":"` + token + `","signature":"` + sig + `"}`
}

// TestSessionCapRetryAfter (AUTH-1-FU-ACTIVECAP-RETRYAFTER): an agent at its
// per-agent ACTIVE-session cap gets 429 with code agent_session_limit, a
// Retry-After equal to the time until its OWN oldest session expires, and a
// body naming its count and limit — not the generic 503 "server at capacity"
// with Retry-After: 5. The global-capacity 503 is unchanged, and
// BeginSession (unauthenticated) never reveals the per-agent cap.
func TestSessionCapRetryAfter(t *testing.T) {
	t.Run("per-agent cap: 429, code, Retry-After until the oldest session expires", func(t *testing.T) {
		srv, clock := newCapServer(t, auth.Options{MaxActiveSessionsPerAgent: 2})
		_, priv, pubB64 := newAuthKeypair(t)
		agentID := enrolOverHTTP(t, srv, "capped", pubB64, "idem-capped")

		// Two sessions, 10 minutes apart; the first expires at +60m.
		for i := 0; i < 2; i++ {
			tok := capBegin(t, srv, agentID)
			if rec := postJSON(t, srv, httpapi.RouteSessionComplete, capCompleteBody(priv, tok)); rec.Code != http.StatusOK {
				t.Fatalf("complete %d = %d, want 200; body %s", i+1, rec.Code, rec.Body.String())
			}
			clock.Advance(10 * time.Minute)
		}
		// Now at +20m: the oldest session expires in 40m = 2400s.

		// BeginSession is unauthenticated and has no per-agent cap; it must
		// still answer 200 and say nothing about the cap.
		tok := capBegin(t, srv, agentID)

		rec := postJSON(t, srv, httpapi.RouteSessionComplete, capCompleteBody(priv, tok))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("complete over the cap = %d, want 429; body %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got != "2400" {
			t.Fatalf("Retry-After = %q, want %q (seconds until the agent's oldest session expires)", got, "2400")
		}
		if strings.EqualFold(rec.Header().Get("Connection"), "close") {
			t.Fatal("the refusal disconnected; invariant 10 forbids it here")
		}
		body := decodeBody(t, rec)
		wantKeys(t, body, "error", "code")
		if body["code"] != httpapi.CodeAgentSessionLimit || httpapi.CodeAgentSessionLimit != "agent_session_limit" {
			t.Fatalf("code = %v, want %q", body["code"], "agent_session_limit")
		}
		msg, _ := body["error"].(string)
		for _, want := range []string{"holds 2 active sessions", "limit of 2", "expires in 2400 seconds", "(at 2026-12-12T11:00:00Z)"} {
			if !strings.Contains(msg, want) {
				t.Errorf("error %q does not contain %q", msg, want)
			}
		}
		if strings.Contains(msg, "server at capacity") {
			t.Errorf("error %q still blames the server", msg)
		}
		if strings.Contains(msg, agentID) {
			t.Errorf("error %q echoes the agent id", msg)
		}

		// The advertised Retry-After is accurate: once it has elapsed, the
		// oldest session has expired and a fresh handshake succeeds.
		clock.Advance(40 * time.Minute)
		tok = capBegin(t, srv, agentID)
		if rec := postJSON(t, srv, httpapi.RouteSessionComplete, capCompleteBody(priv, tok)); rec.Code != http.StatusOK {
			t.Fatalf("complete after the oldest session expired = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("global capacity: 503, Retry-After 5, generic body, no code", func(t *testing.T) {
		srv, _ := newCapServer(t, auth.Options{MaxSessions: 1})
		_, _, pubB64 := newAuthKeypair(t)
		agentID := enrolOverHTTP(t, srv, "global", pubB64, "idem-global")
		capBegin(t, srv, agentID)
		rec := postJSON(t, srv, httpapi.RouteSessionBegin, `{"agent_id":"`+agentID+`"}`)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("begin over the global cap = %d, want 503; body %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got != "5" {
			t.Fatalf("Retry-After = %q, want 5", got)
		}
		body := decodeBody(t, rec)
		wantKeys(t, body, "error")
		if body["error"] != "server at capacity, retry later" {
			t.Fatalf("error = %v, want the unchanged generic text", body["error"])
		}
	})
}
