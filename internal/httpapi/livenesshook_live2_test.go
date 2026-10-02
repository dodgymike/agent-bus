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
	// allow-list, so neither went through the authMiddleware hook. A
	// SUCCESSFUL session-complete is recorded by its own handler instead
	// (LIVE-2-FU-SESSIONCOMPLETE), so both agents are already alive here.
	// That the middleware hook records an agent from an EMPTY tracker is
	// pinned by TestAuthMiddlewareCrossCertRecordsNoLiveness's positive
	// control (livenesshook_sessioncomplete_test.go).
	for _, a := range []testAgent{alpha, beta} {
		if s := lv.State(a.id).State; s != hub.LivenessAlive {
			t.Fatalf("after a successful handshake %s is %q, want alive", a.id, s)
		}
	}
	before := lv.Snapshot()

	t.Run("a refused request records nothing", func(t *testing.T) {
		bad := testAgent{id: alpha.id, token: authForgedToken}
		if rec := authed(t, srv, bad, http.MethodGet, httpapi.RouteAgents, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("forged token: status %d, want 401", rec.Code)
		}
		if rec := authProbe(t, srv, httpapi.RouteAgents); rec.Code != http.StatusUnauthorized {
			t.Fatalf("no credential: status %d, want 401", rec.Code)
		}
		// A refused request carries no principal, so it can neither add an
		// entry nor publish a state change.
		if snap := lv.Snapshot(); len(snap.Entries) != len(before.Entries) || snap.Version != before.Version {
			t.Fatalf("after refused requests the tracker holds %+v (version %d), want it unchanged from %+v (version %d)", snap.Entries, snap.Version, before.Entries, before.Version)
		}
	})

	t.Run("an authenticated request records the agent", func(t *testing.T) {
		// alpha is already alive from its handshake, so "alive after the
		// request" holds with or without the middleware hook (LIVE-17). What
		// only the hook changes is alpha's last-observed time: the request must
		// move it to at or after the request's start.
		//
		// First let alpha's handshake observation age by a clear margin, so the
		// handshake time and the request time cannot be confused.
		const gap = 50 * time.Millisecond
		deadline := time.Now().Add(5 * time.Second)
		for lv.State(alpha.id).Age < gap {
			if time.Now().After(deadline) {
				t.Fatalf("alpha's observation age never reached %v: %+v", gap, lv.State(alpha.id))
			}
			time.Sleep(5 * time.Millisecond)
		}

		reqStart := time.Now()
		if rec := authed(t, srv, alpha, http.MethodGet, httpapi.RouteAgents, ""); rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d, want 200", httpapi.RouteAgents, rec.Code)
		}
		e := lv.State(alpha.id)
		sinceStart := time.Since(reqStart)
		if e.State != hub.LivenessAlive || e.InFlight != 0 {
			t.Fatalf("after one completed request alpha is %+v, want alive with nothing in flight", e)
		}
		// If the request was observed, alpha's last observation is at or after
		// reqStart, so its age at the read is at most the time since reqStart.
		// Without the hook the last observation is still the handshake, at
		// least gap before reqStart, so the age exceeds that bound unless the
		// single State call above took longer than gap.
		if e.Age > sinceStart {
			t.Fatalf("after an authenticated request alpha's age is %v, more than the %v since the request started: the request was not recorded, so alpha's last observation is still its handshake", e.Age, sinceStart)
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
