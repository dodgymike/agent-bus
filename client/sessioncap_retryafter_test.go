package client

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestSessionCapRetryAfter (AUTH-1-FU-ACTIVECAP-RETRYAFTER): the bus's 429
// with code agent_session_limit on POST /v1/session/complete is this
// identity's own session count. The client must classify it as a refusal
// (never retried automatically, since every retry opens another pending
// session), exit 7 with this code in --json, and name the remedy. The
// generic 429/503 capacity refusals keep their old classification.
func TestSessionCapRetryAfter(t *testing.T) {
	t.Run("agent_session_limit is rejected, exit 7, tried once, remedy names the fix", func(t *testing.T) {
		var count int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			atomic.AddInt32(&count, 1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", "2400")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"error": "this agent holds 32 active sessions, its per-agent limit of 32; its oldest session expires in 2400 seconds (at 2026-12-12T11:00:00Z)",
				"code":  ErrorCodeAgentSessionLimit,
			})
		}))
		defer srv.Close()

		c, err := New(Config{
			BusURL:      srv.URL,
			IdentityDir: t.TempDir(),
			Retry:       RetryPolicy{Attempts: 5, BaseDelay: time.Millisecond, MaxDelay: 5 * time.Millisecond},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = c.do(context.Background(), request{
			method:    http.MethodPost,
			path:      routeSessionComplete,
			body:      map[string]string{"token": "t", "signature": "s"},
			op:        "session complete",
			retryable: true,
		})
		if err == nil {
			t.Fatal("do against a 429 agent_session_limit = nil error, want one")
		}
		if got := atomic.LoadInt32(&count); got != 1 {
			t.Fatalf("bus saw %d requests, want exactly 1: a per-agent session cap refusal must not be retried automatically", got)
		}
		if got := KindOf(err); got != KindRejected {
			t.Fatalf("KindOf = %q, want %q", got, KindRejected)
		}
		if got := ExitCode(err); got != ExitRejected {
			t.Fatalf("ExitCode = %d, want %d", got, ExitRejected)
		}
		if isRetryable(err) || watchShouldRetry(err) {
			t.Fatal("the refusal is retryable by the transport or the watch loop")
		}
		p := NewErrorPayload(err)
		if p.Code != ErrorCodeAgentSessionLimit || p.ExitCode != ExitRejected || p.Kind != KindRejected || p.Status != http.StatusTooManyRequests {
			t.Fatalf("--json payload = %+v, want code %q, exit 7, kind rejected, status 429", p, ErrorCodeAgentSessionLimit)
		}
		for _, want := range []string{"THIS identity's own count", "in about 40 minutes", "Do not retry in a loop", "AGENT_BUS_PERSIST_SESSION=1", "clear-sessions"} {
			if !strings.Contains(p.Remedy, want) {
				t.Errorf("remedy %q does not contain %q", p.Remedy, want)
			}
		}
		if !strings.Contains(p.Error, "32 active sessions") {
			t.Errorf("error %q does not carry the bus's count", p.Error)
		}
	})

	t.Run("remedy without a usable Retry-After still says when", func(t *testing.T) {
		now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
		for _, ra := range []string{"", "soon", "-5", "999999"} {
			got := agentSessionLimitRemedy(ra, now)
			if !strings.Contains(got, "at most one hour") {
				t.Errorf("Retry-After %q: remedy %q does not fall back to the one-hour bound", ra, got)
			}
		}
		if got := agentSessionLimitRemedy("90", now); !strings.Contains(got, "in 90 seconds (at 10:01:30 UTC)") {
			t.Errorf("remedy %q does not state the clock time", got)
		}
	})

	t.Run("generic capacity refusals are unchanged", func(t *testing.T) {
		for _, tc := range []struct {
			status int
			code   string
		}{
			{http.StatusServiceUnavailable, ""},
			{http.StatusTooManyRequests, ""},
			// The code only means this on a 429; a 503 carrying it is still
			// the generic transient class.
			{http.StatusServiceUnavailable, ErrorCodeAgentSessionLimit},
		} {
			body, _ := json.Marshal(map[string]string{"error": "server at capacity, retry later", "code": tc.code})
			resp := &http.Response{StatusCode: tc.status, Header: http.Header{"Retry-After": []string{"5"}}}
			e := statusError("session complete", routeSessionComplete, resp, body)
			if e.Kind != KindServer || !isRetryable(e) {
				t.Errorf("%d code %q: kind %q retryable %v, want server and retryable", tc.status, tc.code, e.Kind, isRetryable(e))
			}
			if ExitCode(e) != ExitServer {
				t.Errorf("%d: exit %d, want %d", tc.status, ExitCode(e), ExitServer)
			}
		}
	})
}
