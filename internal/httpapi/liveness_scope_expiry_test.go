package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// TestLivenessWaitRemovedScopedToCaller (LIVE-6-FU-REMOVED-SCOPE): a caller
// gets removed events only for departures it could have seen. Agent x leaves
// and is tombstoned BEFORE alpha enrols. Alpha then asks with the cursor
// "<boot>.0", which no server ever handed it: every cursor alpha receives is
// read after its own first observation. That cursor is answered with a reset
// (full snapshot, removed empty), so x is never named to alpha.
//
// Beta, enrolled BEFORE x left, still gets x's removed event at its own
// cursor, and alpha still gets removed events for departures after its first
// observation. The boundary is exact: a cursor AT alpha's first observation is
// served as a delta; one below it is a reset.
//
// RED before the fix: alpha's "<boot>.0" poll answers reset=false with
// removed=[x].
func TestLivenessWaitRemovedScopedToCaller(t *testing.T) {
	srv, _ := newMessagingServer(t)
	lv := srv.Hub().Liveness()
	boot := lv.BootID()

	beta := enrolAndAuthenticate(t, srv, "beta")
	betaSnap := livenessSnapshot(t, srv, beta)

	x := enrolAndAuthenticate(t, srv, "xray")
	if rec := authed(t, srv, x, http.MethodPost, httpapi.RouteLeave, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("xray leave = %d; body %s", rec.Code, rec.Body.String())
	}
	srv.Hub().SweepLiveness()

	alpha := enrolAndAuthenticate(t, srv, "alpha")
	first, ok := lv.FirstObserved(alpha.id)
	if !ok {
		t.Fatal("alpha has no first observation after an authenticated session")
	}
	if xs := lv.State(x.id); xs.Changed >= first {
		t.Fatalf("fixture: xray tombstoned at %d, not before alpha's first observation %d", xs.Changed, first)
	}

	t.Run("a cursor below the caller's first observation is a reset", func(t *testing.T) {
		for _, v := range []uint64{0, first - 1} {
			body, _ := livenessWait(t, srv, alpha, boot+"."+strconv.FormatUint(v, 10), 30)
			if !body.Reset || body.TimedOut {
				t.Fatalf("cursor %d (alpha first observed at %d): reset=%v timed_out=%v, want reset", v, first, body.Reset, body.TimedOut)
			}
			if len(body.Removed) != 0 {
				t.Fatalf("cursor %d: removed = %+v, want none; xray left before alpha enrolled", v, body.Removed)
			}
			if findEntry(body.Agents, x.id) != nil {
				t.Fatalf("cursor %d: agents include xray, which is off the roster", v)
			}
			if findEntry(body.Agents, alpha.id) == nil || findEntry(body.Agents, beta.id) == nil {
				t.Fatalf("cursor %d: reset agents %v, want the full snapshot", v, livenessIDs(body.Agents))
			}
		}
	})

	t.Run("a watcher that predates the departure still hears it", func(t *testing.T) {
		body, _ := livenessWait(t, srv, beta, betaSnap.Cursor, 30)
		if body.Reset {
			t.Fatalf("beta's own cursor was answered with a reset: %+v", body)
		}
		if len(body.Removed) != 1 || body.Removed[0].AgentID != x.id {
			t.Fatalf("beta removed = %+v, want exactly xray", body.Removed)
		}
	})

	t.Run("a cursor at the caller's first observation is a delta, and later departures are reported", func(t *testing.T) {
		y := enrolAndAuthenticate(t, srv, "yankee")
		if rec := authed(t, srv, y, http.MethodPost, httpapi.RouteLeave, `{}`); rec.Code != http.StatusOK {
			t.Fatalf("yankee leave = %d; body %s", rec.Code, rec.Body.String())
		}
		srv.Hub().SweepLiveness()

		body, _ := livenessWait(t, srv, alpha, boot+"."+strconv.FormatUint(first, 10), 30)
		if body.Reset {
			t.Fatalf("cursor at alpha's first observation (%d) was answered with a reset", first)
		}
		if len(body.Removed) != 1 || body.Removed[0].AgentID != y.id {
			t.Fatalf("removed = %+v, want exactly yankee (left after alpha was first observed), never xray", body.Removed)
		}
	})
}

// TestLivenessWaitCapsAtSessionExpiry (LIVE-23): GET /v1/liveness/wait caps
// its park at the caller's session expiry, as GET /v1/wait does
// (AUTH-2-FU-POLLEXPIRY). The clock is injected into the auth service and the
// server; the only real timer is the 100ms left before expiry, and that timer
// is the behaviour under test. Nothing sleeps.
//
// RED before the fix: both polls park for the full 300s timeout and the test
// fails at its 20s bound.
func TestLivenessWaitCapsAtSessionExpiry(t *testing.T) {
	base := time.Now()
	clk := &pexClock{t: base}
	srv, _ := newPollExpiryServer(t, clk)
	alpha := pexEnrol(t, srv, "alpha")
	snap := livenessSnapshot(t, srv, alpha.testAgent)
	expiry := base.Add(auth.SessionLifetime)
	ref := middleware401(t, srv)
	path := httpapi.RouteLivenessWait + "?timeout=300&cursor=" + snap.Cursor

	t.Run("the park ends at expiry even when the session still authenticates", func(t *testing.T) {
		clk.Set(expiry.Add(-100 * time.Millisecond))
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, path, nil))
			done <- rec
		}()
		var rec *httptest.ResponseRecorder
		select {
		case rec = <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("the liveness poll parked past its session's expiry (300s timeout, 100ms of session left)")
		}
		wantLivenessTimedOut(t, rec, snap.Cursor)
	})

	t.Run("a session that expires while parked gets the middleware's 401", func(t *testing.T) {
		clk.Set(expiry.Add(-100 * time.Millisecond))
		hp := startHeldLivenessPoll(t, srv, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, path, nil))
		clk.Set(expiry)
		hp.release()
		wantSameRefusal(t, hp.result(t), ref, "liveness poll parked across its session's expiry")
		if n := srv.Hub().Liveness().WatcherCount(); n != 0 {
			t.Fatalf("%d liveness watchers still registered after the refusal", n)
		}
	})
}

func wantLivenessTimedOut(t *testing.T, rec *httptest.ResponseRecorder, cursor string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("capped liveness poll = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	body := decodeObject(t, rec.Body.Bytes())
	if body["timed_out"] != true || body["reset"] != false || body["cursor"] != cursor {
		t.Fatalf("capped liveness poll = %s; want timed_out at the unchanged cursor %s", rec.Body.String(), cursor)
	}
}
