package httpapi_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
)

// TestAuthMiddlewareRecordsLiveness pins the LIVE-2 observation hook in
// authMiddleware: an authenticated request records the agent as alive and is
// in flight for as long as its handler runs (a parked /v1/wait included); a
// refused request records nothing.
func TestAuthMiddlewareRecordsLiveness(t *testing.T) {
	srv, _ := newMessagingServer(t)
	lv := srv.Hub().Liveness()
	if lv == nil {
		t.Fatal("the hub has no liveness tracker")
	}

	alpha := enrolAndAuthenticate(t, srv, "alpha")
	beta := enrolAndAuthenticate(t, srv, "beta")

	// Enrolment and the session handshake are on the unauthenticated
	// allow-list, so neither went through the hook.
	if s := lv.State(alpha.id).State; s != hub.LivenessUnknown {
		t.Fatalf("after the handshake only, alpha is %q, want unknown", s)
	}

	t.Run("a refused request records nothing", func(t *testing.T) {
		bad := testAgent{id: alpha.id, token: authForgedToken}
		if rec := authed(t, srv, bad, http.MethodGet, httpapi.RouteAgents, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("forged token: status %d, want 401", rec.Code)
		}
		if rec := authProbe(t, srv, httpapi.RouteAgents); rec.Code != http.StatusUnauthorized {
			t.Fatalf("no credential: status %d, want 401", rec.Code)
		}
		if snap := lv.Snapshot(); len(snap.Entries) != 0 || snap.Version != 0 {
			t.Fatalf("after refused requests the tracker holds %+v (version %d), want nothing", snap.Entries, snap.Version)
		}
	})

	t.Run("an authenticated request records the agent", func(t *testing.T) {
		if rec := authed(t, srv, alpha, http.MethodGet, httpapi.RouteAgents, ""); rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", httpapi.RouteAgents, rec.Code)
		}
		e := lv.State(alpha.id)
		if e.State != hub.LivenessAlive || e.InFlight != 0 {
			t.Fatalf("after one completed request alpha is %+v, want alive with nothing in flight", e)
		}
		if s := lv.State(beta.id).State; s != hub.LivenessUnknown {
			t.Fatalf("beta made no authenticated request but is %q, want unknown", s)
		}
	})

	t.Run("a parked wait is in flight until it returns", func(t *testing.T) {
		done := make(chan int, 1)
		go func() {
			rec := authed(t, srv, beta, http.MethodGet, httpapi.RouteWait+"?timeout=1", "")
			done <- rec.Code
		}()

		deadline := time.Now().Add(5 * time.Second)
		for lv.State(beta.id).InFlight != 1 {
			if time.Now().After(deadline) {
				t.Fatalf("beta's parked wait never showed as in flight: %+v", lv.State(beta.id))
			}
			time.Sleep(time.Millisecond)
		}
		if s := lv.State(beta.id).State; s != hub.LivenessAlive {
			t.Fatalf("beta with a parked wait is %q, want alive", s)
		}

		select {
		case code := <-done:
			if code != http.StatusOK {
				t.Fatalf("wait returned %d, want 200", code)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the 1s wait did not return")
		}
		if e := lv.State(beta.id); e.InFlight != 0 || e.State != hub.LivenessAlive {
			t.Fatalf("after the wait returned beta is %+v, want alive with nothing in flight", e)
		}
	})
}
