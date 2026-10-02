package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
)

// LIVE-27: the `case remaining <= 0` arm in handleWait and handleLivenessWait.
//
// That arm runs when a request passed authMiddleware (the auth service's clock
// was still before the session expiry) but the server's clock is at or past the
// expiry when the handler computes the park cap. It must answer through
// reauthorizeInFlight (the middleware's own 401, no disconnect) before parking.
//
// The two clocks are made to disagree with admissionClock: the server clock,
// once armed, moves the auth clock to the session expiry and reports the expiry
// itself. For a GET /v1/wait or /v1/liveness/wait with no TLS client
// certificate, nothing in the middleware path calls the server clock
// (rateLimitMiddleware only reads it on the credential routes, and only when a
// limiter is configured; WithClientCertificate only with a certificate), so
// the first armed call is the handler's cap computation. Authentication has
// already passed by then.
//
// The hooks used here are process-global, so neither test is parallel.

// admissionClock is the server clock described above.
type admissionClock struct {
	auth   *pexClock
	expiry time.Time
	armed  atomic.Bool
	calls  atomic.Int64
}

func (c *admissionClock) Now() time.Time {
	if !c.armed.Load() {
		return c.auth.Now()
	}
	c.calls.Add(1)
	c.auth.Set(c.expiry)
	return c.expiry
}

// TestWaitAlreadyExpiredAtAdmission: a /v1/wait whose session is already over
// by the server's clock when the handler runs answers the middleware's 401 at
// once, without parking a waiter.
//
// Without the arm, the negative remaining time becomes the poll timeout,
// hub.Wait reads that as "use the default", and the poll parks.
func TestWaitAlreadyExpiredAtAdmission(t *testing.T) {
	base := time.Now()
	authClk := &pexClock{t: base}
	clk := &admissionClock{auth: authClk, expiry: base.Add(auth.SessionLifetime)}
	srv, _ := newPollExpiryServerClocks(t, authClk.Now, clk.Now)
	alpha := pexEnrol(t, srv, "alpha")
	start := hubStartCursor(t, srv, alpha.testAgent)
	ref := middleware401(t, srv) // taken before arming

	parked := make(chan struct{}, 1)
	restore := hub.SetWaiterParkedHook(func() {
		select {
		case parked <- struct{}{}:
		default:
		}
	})
	t.Cleanup(restore)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // releases a poll that parked by mistake

	clk.armed.Store(true)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, pexRequest(ctx, alpha.testAgent, http.MethodGet, httpapi.RouteWait+"?timeout=300&cursor="+start, nil))
		done <- rec
	}()

	var rec *httptest.ResponseRecorder
	select {
	case rec = <-done:
	case <-parked:
		t.Fatal("the poll parked; a session already expired by the server's clock must be refused before parking")
	case <-time.After(10 * time.Second):
		t.Fatal("the poll did not answer within 10s")
	}
	clk.armed.Store(false)

	select {
	case <-parked:
		t.Fatal("a waiter parked although the poll was refused")
	default:
	}
	wantSameRefusal(t, rec, ref, "poll whose session was already over by the server's clock")
	if n := clk.calls.Load(); n < 1 {
		t.Fatalf("the armed server clock was called %d times; the handler never reached the expiry cap", n)
	}
	if n := srv.Hub().WaiterCount(); n != 0 {
		t.Fatalf("%d waiters still parked after the refusal", n)
	}
}

// TestLivenessWaitAlreadyExpiredAtAdmission: the same for /v1/liveness/wait.
//
// The liveness handler re-checks auth before every answer, so without the arm
// a second request would still be refused with 401 (the negative timer fires at
// once). To make the arm observable, alpha's one liveness slot is first taken
// by a held poll admitted while the clocks agree. With the arm, the second
// request is refused with 401 before lv.Watch; without it, lv.Watch reports
// ErrLivenessPollActive and the answer is 409.
func TestLivenessWaitAlreadyExpiredAtAdmission(t *testing.T) {
	base := time.Now()
	authClk := &pexClock{t: base}
	clk := &admissionClock{auth: authClk, expiry: base.Add(auth.SessionLifetime)}
	srv, _ := newPollExpiryServerClocks(t, authClk.Now, clk.Now)
	alpha := pexEnrol(t, srv, "alpha")
	snap := livenessSnapshot(t, srv, alpha.testAgent)
	ref := middleware401(t, srv) // taken before arming

	// Admitted unarmed: its own cap computation reads the server clock.
	hp := startHeldLivenessPoll(t, srv, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=60&cursor="+snap.Cursor, nil))

	clk.armed.Store(true)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=300&cursor="+snap.Cursor, nil))
		done <- rec
	}()
	var rec *httptest.ResponseRecorder
	select {
	case rec = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the second liveness poll did not answer within 10s")
	}
	clk.armed.Store(false)

	wantSameRefusal(t, rec, ref, "liveness poll whose session was already over by the server's clock")
	if n := clk.calls.Load(); n < 1 {
		t.Fatalf("the armed server clock was called %d times; the handler never reached the expiry cap", n)
	}

	// Wake the held poll. The auth clock is now at alpha's expiry, so it is
	// refused too.
	livenessChange(t, srv, "delta")
	hp.release()
	wantSameRefusal(t, hp.result(t), ref, "held liveness poll after its session expired")
	if n := srv.Hub().Liveness().WatcherCount(); n != 0 {
		t.Fatalf("%d liveness watchers still registered after both refusals", n)
	}
}
