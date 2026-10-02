package httpapi_test

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// AUTH-2-FU-POLLEXPIRY: a parked GET /v1/wait must not deliver to a principal
// that is no longer authorised. authMiddleware checks a request once, at
// admission; these tests change the principal's state WHILE the poll is parked
// and assert what the poll answers.
//
// SYNCHRONISATION. No test here sleeps to wait for something to happen. A poll
// is held at the exact instant it has parked by hub.SetWaiterParkedHook (the
// waiter is registered and the registration-race read is behind it), the state
// change is made while it is held, and only then is it released. A message sent
// while the poll is held lands in the waiter's buffered wake channel, so the
// released poll takes the wake branch deterministically. The only real timer is
// the session-expiry cap in TestWaitCapsAtSessionExpiryNotJustPollTimeout, and
// that timer IS the behaviour under test.
//
// The hook is process-global, so none of these tests is parallel.

// pexClock is the injectable clock shared by the auth service (which decides
// session expiry) and the server (which computes the expiry cap).
type pexClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *pexClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *pexClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// newPollExpiryServer is newMessagingServer with the clock injected into BOTH
// the auth service and the server, and the roster handed back so a test can
// change a certificate binding while a poll is parked.
func newPollExpiryServer(t *testing.T, clk *pexClock) (*httpapi.Server, *auth.MemoryRoster) {
	t.Helper()
	return newPollExpiryServerClocks(t, clk.Now, clk.Now)
}

// newPollExpiryServerClocks is newPollExpiryServer with separate clocks for the
// auth service (authNow) and the server (serverNow), so a test can make the two
// disagree.
func newPollExpiryServerClocks(t *testing.T, authNow, serverNow func() time.Time) (*httpapi.Server, *auth.MemoryRoster) {
	t.Helper()
	dir := t.TempDir()
	logger := logging.New(io.Discard, logging.LevelDebug)
	walLog, err := wal.Open(wal.LogOptions{Dir: dir, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = walLog.Close() })
	minter, err := ids.NewAgentIDMinter(msgTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatal(err)
	}
	roster := auth.NewMemoryRoster()
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster, Now: authNow})
	if err != nil {
		t.Fatal(err)
	}
	h, err := hub.Open(hub.Options{
		BusID:   msgTestBusID,
		DataDir: filepath.Dir(walLog.Path()),
		Durable: walLog,
		Replay: func(fn func(wal.Committed) error) (wal.Recovered, error) {
			return wal.Replay(walLog.Path(), fn)
		},
		NextIndex: walLog.Recovered().NextIndex,
		Roster:    authRosterView{roster},
		Logger:    logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httpapi.New(httpapi.Options{
		Identity: testIdentity(msgTestBusID),
		Logger:   logger,
		Durable:  walLog,
		Auth:     svc,
		Hub:      h,
		Now:      serverNow,
	})
	return srv, roster
}

// pexAgent is an enrolled agent plus the private key that lets it open a new
// session later, as a real client would after its session ended.
type pexAgent struct {
	testAgent
	priv ed25519.PrivateKey
}

func pexEnrol(t *testing.T, srv *httpapi.Server, name string) pexAgent {
	t.Helper()
	_, priv, pubB64 := newAuthKeypair(t)
	id := enrolOverHTTP(t, srv, name, pubB64, "idem-pex-"+name)
	return pexAgent{testAgent: pexSession(t, srv, id, priv), priv: priv}
}

// pexSession runs session begin/complete for an existing agent.
func pexSession(t *testing.T, srv *httpapi.Server, agentID string, priv ed25519.PrivateKey) testAgent {
	t.Helper()
	begin := postJSON(t, srv, httpapi.RouteSessionBegin, `{"agent_id":"`+agentID+`"}`)
	if begin.Code != http.StatusOK {
		t.Fatalf("session begin for %s = %d; body %s", agentID, begin.Code, begin.Body.String())
	}
	token, _ := decodeBody(t, begin)["token"].(string)
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(auth.SessionSigningContext+token)))
	complete := postJSON(t, srv, httpapi.RouteSessionComplete, `{"token":"`+token+`","signature":"`+sig+`"}`)
	if complete.Code != http.StatusOK {
		t.Fatalf("session complete for %s = %d; body %s", agentID, complete.Code, complete.Body.String())
	}
	return testAgent{id: agentID, token: token}
}

// pexRequest builds an authenticated request, presenting certs as the client
// chain when non-nil.
func pexRequest(ctx context.Context, a testAgent, method, path string, certs []*x509.Certificate) *http.Request {
	req := httptest.NewRequest(method, path, nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+a.token)
	if certs != nil {
		req.TLS = &tls.ConnectionState{PeerCertificates: certs}
	}
	return req
}

// heldPoll is a /v1/wait running in its own goroutine, stopped by the parked
// hook at the instant it parks until release is called.
type heldPoll struct {
	parked  chan struct{}
	release func()
	done    chan *httptest.ResponseRecorder
	began   time.Time
}

// startHeldPoll installs the parked hook and starts the poll. If hold is false
// the hook only reports the park and does not stop the poll.
func startHeldPoll(t *testing.T, srv *httpapi.Server, req *http.Request, hold bool) *heldPoll {
	t.Helper()
	hp := &heldPoll{parked: make(chan struct{}, 1), done: make(chan *httptest.ResponseRecorder, 1)}
	gate := make(chan struct{})
	var once sync.Once
	hp.release = func() { once.Do(func() { close(gate) }) }
	if !hold {
		hp.release()
	}
	restore := hub.SetWaiterParkedHook(func() {
		select {
		case hp.parked <- struct{}{}:
		default:
		}
		<-gate
	})
	t.Cleanup(func() {
		hp.release()
		restore()
	})
	hp.began = time.Now()
	go func() {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		hp.done <- rec
	}()
	select {
	case <-hp.parked:
	case rec := <-hp.done:
		t.Fatalf("the poll answered %d before parking; body %s", rec.Code, rec.Body.String())
	case <-time.After(10 * time.Second):
		t.Fatal("the poll never parked")
	}
	return hp
}

func (hp *heldPoll) result(t *testing.T, within time.Duration) *httptest.ResponseRecorder {
	t.Helper()
	select {
	case rec := <-hp.done:
		return rec
	case <-time.After(within):
		t.Fatalf("the parked poll did not answer within %v", within)
		return nil
	}
}

// middleware401 is what authMiddleware answers for a well-formed token that
// does not authenticate: the reference every in-flight 401 must equal.
func middleware401(t *testing.T, srv *httpapi.Server) *httptest.ResponseRecorder {
	t.Helper()
	rec := authed(t, srv, testAgent{token: authForgedToken}, http.MethodGet, httpapi.RouteWait+"?timeout=1", "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("reference request = %d, want the middleware's 401", rec.Code)
	}
	return rec
}

func wantSameRefusal(t *testing.T, got, want *httptest.ResponseRecorder, what string) {
	t.Helper()
	if got.Code != want.Code ||
		got.Header().Get("WWW-Authenticate") != want.Header().Get("WWW-Authenticate") ||
		got.Header().Get("Content-Type") != want.Header().Get("Content-Type") ||
		got.Body.String() != want.Body.String() {
		t.Fatalf("%s: got %d %q %q; want the middleware's own refusal %d %q %q",
			what, got.Code, got.Header().Get("WWW-Authenticate"), got.Body.String(),
			want.Code, want.Header().Get("WWW-Authenticate"), want.Body.String())
	}
	if got.Header().Get("Connection") != "" {
		t.Fatalf("%s: the refusal set Connection: %q; invariant 10 forbids a disconnect here", what, got.Header().Get("Connection"))
	}
}

// wantDelivered re-polls with the ORIGINAL cursor and requires exactly the one
// message: proof that the refused poll neither consumed it nor advanced the
// cursor.
func wantDelivered(t *testing.T, srv *httpapi.Server, a testAgent, cursor string, certs []*x509.Certificate, body string) {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, pexRequest(context.Background(), a, http.MethodGet, httpapi.RouteWait+"?timeout=1&cursor="+cursor, certs))
	_, msgs := batchOf(t, rec)
	if len(msgs) != 1 {
		t.Fatalf("the re-authenticated poll at the original cursor got %d messages, want 1; body %s", len(msgs), rec.Body.String())
	}
	if got := msgs[0].(map[string]interface{})["body"]; got != body {
		t.Fatalf("the re-authenticated poll got body %v, want %q", got, body)
	}
}

// TestWaitCapsAtSessionExpiryNotJustPollTimeout: a poll admitted 100ms before
// its session expires, asking for the 300s maximum, must not stay parked past
// the expiry. Phase 1 proves the cap alone (the clock is not moved, so the
// session still authenticates when the capped timer fires: 200, timed_out).
// Phase 2 moves the clock to the expiry while the poll is parked: the capped
// timer fires and the poll answers the middleware's 401.
//
// RED before the fix: both phases sit for the requested 300s and the test fails
// on its 20s bound.
func TestWaitCapsAtSessionExpiryNotJustPollTimeout(t *testing.T) {
	base := time.Now()
	clk := &pexClock{t: base}
	srv, _ := newPollExpiryServer(t, clk)
	alpha := pexEnrol(t, srv, "alpha")
	start := hubStartCursor(t, srv, alpha.testAgent)
	expiry := base.Add(auth.SessionLifetime)
	ref := middleware401(t, srv)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	t.Run("the park ends at expiry even when the session still authenticates", func(t *testing.T) {
		clk.Set(expiry.Add(-100 * time.Millisecond))
		hp := startHeldPoll(t, srv, pexRequest(ctx, alpha.testAgent, http.MethodGet, httpapi.RouteWait+"?timeout=300&cursor="+start, nil), false)
		rec := hp.result(t, 20*time.Second)
		body, msgs := batchOf(t, rec)
		if len(msgs) != 0 || body["timed_out"] != true || body["cursor"] != start {
			t.Fatalf("capped poll = %s; want an empty timed-out batch at the same cursor", rec.Body.String())
		}
	})

	t.Run("a session that expires while parked gets the middleware's 401", func(t *testing.T) {
		clk.Set(expiry.Add(-100 * time.Millisecond))
		hp := startHeldPoll(t, srv, pexRequest(ctx, alpha.testAgent, http.MethodGet, httpapi.RouteWait+"?timeout=300&cursor="+start, nil), true)
		clk.Set(expiry)
		hp.release()
		wantSameRefusal(t, hp.result(t, 20*time.Second), ref, "poll parked across its session's expiry")
		if n := srv.Hub().WaiterCount(); n != 0 {
			t.Fatalf("%d waiters still parked after the refusal", n)
		}
	})
}

// TestWaitReAuthenticatesBeforeDelivering: a message arrives for a parked poll
// whose session ended while it was parked. The poll answers the middleware's
// 401 byte for byte and delivers nothing; after the agent opens a new session,
// a poll at the ORIGINAL cursor receives the message.
//
// RED before the fix: the parked poll answers 200 with the message.
func TestWaitReAuthenticatesBeforeDelivering(t *testing.T) {
	base := time.Now()
	clk := &pexClock{t: base}
	srv, _ := newPollExpiryServer(t, clk)
	alpha := pexEnrol(t, srv, "alpha")
	beta := pexEnrol(t, srv, "beta")
	start := hubStartCursor(t, srv, alpha.testAgent)
	ref := middleware401(t, srv)

	hp := startHeldPoll(t, srv, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteWait+"?timeout=60&cursor="+start, nil), true)
	sendOK(t, srv, beta.testAgent, alpha.id, b64("for alpha only"), "pex-reauth-1")
	clk.Set(base.Add(auth.SessionLifetime)) // alpha's session (and beta's) end now
	hp.release()

	rec := hp.result(t, 20*time.Second)
	wantSameRefusal(t, rec, ref, "parked poll whose session ended")

	fresh := pexSession(t, srv, alpha.id, alpha.priv)
	wantDelivered(t, srv, fresh, start, nil, b64("for alpha only"))
}

// TestWaitReChecksCertBindingBeforeDelivering: alpha (no binding of its own)
// parks a poll over certificate C, which belongs to nobody. While it is parked,
// C is bound to beta. When a message wakes alpha's poll, its token is still
// valid but it is now presented over ANOTHER AGENT'S certificate: invariant 11's
// cross-check refuses it with the same 403 the middleware gives a fresh request
// over C, and nothing is delivered. Alpha's poll over no certificate at the
// original cursor then receives the message.
//
// RED before the fix: the parked poll answers 200 with the message.
func TestWaitReChecksCertBindingBeforeDelivering(t *testing.T) {
	clk := &pexClock{t: time.Now()}
	srv, roster := newPollExpiryServer(t, clk)
	alpha := pexEnrol(t, srv, "alpha")
	beta := pexEnrol(t, srv, "beta")
	start := hubStartCursor(t, srv, alpha.testAgent)

	m, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{BusID: "bus-pex-cert"})
	if err != nil {
		t.Fatal(err)
	}
	certC := m.Certificate()
	overC := []*x509.Certificate{certC}

	hp := startHeldPoll(t, srv, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteWait+"?timeout=60&cursor="+start, overC), true)
	sendOK(t, srv, beta.testAgent, alpha.id, b64("cert-bound"), "pex-cert-1")
	if _, _, err := roster.BindClientCertificate(beta.id, [32]byte(buscert.FingerprintOf(certC)), "pex-bind-beta", clk.Now()); err != nil {
		t.Fatalf("binding C to beta: %v", err)
	}

	// The reference: what the middleware answers alpha over C now.
	ref := httptest.NewRecorder()
	srv.ServeHTTP(ref, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteWait+"?timeout=1&cursor="+start, overC))
	if ref.Code != http.StatusForbidden {
		t.Fatalf("reference: alpha over beta's certificate = %d, want the cross-check's 403; body %s", ref.Code, ref.Body.String())
	}

	hp.release()
	wantSameRefusal(t, hp.result(t, 20*time.Second), ref, "parked poll whose certificate now belongs to another agent")

	// Alpha's session was never touched; over no certificate it is admitted
	// (it holds no binding of its own) and receives the message.
	wantDelivered(t, srv, alpha.testAgent, start, nil, b64("cert-bound"))
}

// TestWaitRefusesAfterLeaveDropsParkedSession: alpha's poll is parked, a
// message for alpha arrives, then alpha leaves (POST /v1/leave drops its
// sessions). The released poll answers the middleware's 401 and delivers
// nothing. No disconnect.
//
// RED before the fix: the parked poll answers 200 with the message.
func TestWaitRefusesAfterLeaveDropsParkedSession(t *testing.T) {
	clk := &pexClock{t: time.Now()}
	srv, _ := newPollExpiryServer(t, clk)
	alpha := pexEnrol(t, srv, "alpha")
	beta := pexEnrol(t, srv, "beta")
	start := hubStartCursor(t, srv, alpha.testAgent)
	ref := middleware401(t, srv)

	hp := startHeldPoll(t, srv, pexRequest(context.Background(), alpha.testAgent, http.MethodGet, httpapi.RouteWait+"?timeout=60&cursor="+start, nil), true)
	sendOK(t, srv, beta.testAgent, alpha.id, b64("sent before leave"), "pex-leave-1")
	if rec := authed(t, srv, alpha.testAgent, http.MethodPost, httpapi.RouteLeave, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("alpha leave = %d; body %s", rec.Code, rec.Body.String())
	}
	hp.release()

	rec := hp.result(t, 20*time.Second)
	wantSameRefusal(t, rec, ref, "parked poll after its agent left")
	if n := srv.Hub().WaiterCount(); n != 0 {
		t.Fatalf("%d waiters still parked after the refusal", n)
	}
}
