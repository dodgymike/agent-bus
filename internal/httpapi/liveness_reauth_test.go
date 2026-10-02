package httpapi_test

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// LIVE-22: a parked GET /v1/liveness/wait re-authorises with the same helper
// GET /v1/wait uses (reauthorizeInFlight) before EVERY answer, including the
// answer after a wake. That re-runs the token check, the same-agent check and
// invariant 11's certificate cross-check (enforceCertBinding).
//
// SYNCHRONISATION. As in wait_pollexpiry_test.go, nothing here sleeps to wait
// for something to happen. httpapi.SetLivenessParkedHook holds the poll at the
// instant it is about to park (watcher registered, first read found nothing),
// the state change and a liveness change are made while it is held, and only
// then is it released. The change lands in the watcher's buffered channel, so
// the released poll takes the wake path deterministically.
//
// The hook is process-global, so none of these tests is parallel.

// heldLivenessPoll is a /v1/liveness/wait running in its own goroutine, stopped
// by the parked hook until release is called.
type heldLivenessPoll struct {
	release func()
	done    chan *httptest.ResponseRecorder
}

func startHeldLivenessPoll(t *testing.T, srv *httpapi.Server, req *http.Request) *heldLivenessPoll {
	t.Helper()
	parked := make(chan struct{}, 1)
	gate := make(chan struct{})
	var once sync.Once
	hp := &heldLivenessPoll{done: make(chan *httptest.ResponseRecorder, 1)}
	hp.release = func() { once.Do(func() { close(gate) }) }
	restore := httpapi.SetLivenessParkedHook(func() {
		select {
		case parked <- struct{}{}:
		default:
		}
		<-gate
	})
	t.Cleanup(func() {
		hp.release()
		restore()
	})
	go func() {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		hp.done <- rec
	}()
	select {
	case <-parked:
	case rec := <-hp.done:
		t.Fatalf("the liveness poll answered %d before parking; body %s", rec.Code, rec.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the liveness poll never parked")
	}
	return hp
}

func (hp *heldLivenessPoll) result(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-hp.done:
		return rec
	case <-time.After(20 * time.Second):
		t.Fatal("the parked liveness poll did not answer within 20s")
		return nil
	}
}

// livenessChange publishes a liveness change every caller on this bus sees: a
// new agent enrols and makes an authenticated request, so it becomes alive.
func livenessChange(t *testing.T, srv *httpapi.Server, name string) string {
	t.Helper()
	d := pexEnrol(t, srv, name)
	if rec := authed(t, srv, d.testAgent, http.MethodGet, httpapi.RouteAgents, ""); rec.Code != http.StatusOK {
		t.Fatalf("%s /v1/agents = %d; body %s", name, rec.Code, rec.Body.String())
	}
	return d.id
}

func wantLivenessAnswerWith(t *testing.T, rec *httptest.ResponseRecorder, agentID, what string) {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("%s = %d, want 200; body %s", what, rec.Code, rec.Body.String())
	}
	var body httpapi.LivenessWaitResponseBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if findEntry(body.Agents, agentID) == nil {
		t.Fatalf("%s agents = %+v, want an entry for %s", what, body.Agents, agentID)
	}
}

// TestLivenessWaitReChecksCertBindingBeforeAnswering: alpha (no binding of its
// own) parks a liveness poll over certificate C, which belongs to nobody. While
// it is parked, C is bound to beta and a new agent (delta) becomes alive. When
// the change wakes alpha's poll, its token is still valid but is now presented
// over ANOTHER AGENT'S certificate: the poll answers the same 403 the
// middleware gives a fresh request over C, byte for byte, with no liveness data
// and no disconnect. Alpha over its OWN bound certificate, at the original
// cursor, is then answered with delta's change.
//
// RED before LIVE-22: the parked poll re-checked only the token, so it answered
// 200 with delta's entry.
func TestLivenessWaitReChecksCertBindingBeforeAnswering(t *testing.T) {
	clk := &pexClock{t: time.Now()}
	srv, roster := newPollExpiryServer(t, clk)
	alpha := pexEnrol(t, srv, "alpha")
	beta := pexEnrol(t, srv, "beta")
	snap := livenessSnapshot(t, srv, alpha.testAgent)

	newCert := func(bus string) *x509.Certificate {
		m, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{BusID: bus})
		if err != nil {
			t.Fatal(err)
		}
		return m.Certificate()
	}
	certC := newCert("bus-live22-c")
	overC := []*x509.Certificate{certC}

	hp := startHeldLivenessPoll(t, srv, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=60&cursor="+snap.Cursor, overC))
	if _, _, err := roster.BindClientCertificate(beta.id, [32]byte(buscert.FingerprintOf(certC)), "live22-bind-beta", clk.Now()); err != nil {
		t.Fatalf("binding C to beta: %v", err)
	}
	delta := livenessChange(t, srv, "delta")

	// The reference: what the middleware answers alpha over C now.
	ref := httptest.NewRecorder()
	srv.ServeHTTP(ref, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=1&cursor="+snap.Cursor, overC))
	if ref.Code != http.StatusForbidden {
		t.Fatalf("reference: alpha over beta's certificate = %d, want the cross-check's 403; body %s", ref.Code, ref.Body.String())
	}

	hp.release()
	wantSameRefusal(t, hp.result(t), ref, "parked liveness poll whose certificate now belongs to another agent")
	if n := srv.Hub().Liveness().WatcherCount(); n != 0 {
		t.Fatalf("%d liveness watchers still registered after the refusal", n)
	}

	// Alpha's session was never touched. Over its own bound certificate it is
	// admitted, re-authorised, and answered with the change it was refused.
	certA := newCert("bus-live22-a")
	if _, _, err := roster.BindClientCertificate(alpha.id, [32]byte(buscert.FingerprintOf(certA)), "live22-bind-alpha", clk.Now()); err != nil {
		t.Fatalf("binding A to alpha: %v", err)
	}
	own := httptest.NewRecorder()
	srv.ServeHTTP(own, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=1&cursor="+snap.Cursor, []*x509.Certificate{certA}))
	wantLivenessAnswerWith(t, own, delta, "alpha over its own certificate at the original cursor")
}

// TestLivenessWaitReAuthenticatesAfterWake: alpha's liveness poll is parked
// when its session expires; a liveness change then wakes it. The poll answers
// the middleware's 401 byte for byte and returns no liveness data. After alpha
// opens a new session, a poll at the original cursor is answered with the
// change. Green before LIVE-22 too (the token re-check existed); it pins that
// the replacement helper still covers the token path after a wake.
func TestLivenessWaitReAuthenticatesAfterWake(t *testing.T) {
	base := time.Now()
	clk := &pexClock{t: base}
	srv, _ := newPollExpiryServer(t, clk)
	alpha := pexEnrol(t, srv, "alpha")
	snap := livenessSnapshot(t, srv, alpha.testAgent)
	ref := middleware401(t, srv)

	hp := startHeldLivenessPoll(t, srv, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=60&cursor="+snap.Cursor, nil))
	clk.Set(base.Add(auth.SessionLifetime)) // alpha's session ends now
	delta := livenessChange(t, srv, "delta")
	hp.release()
	wantSameRefusal(t, hp.result(t), ref, "parked liveness poll whose session ended")

	fresh := pexSession(t, srv, alpha.id, alpha.priv)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, pexRequest(context.Background(), fresh, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=1&cursor="+snap.Cursor, nil))
	wantLivenessAnswerWith(t, rec, delta, "alpha's new session at the original cursor")
}
