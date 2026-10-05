package httpapi

// INVMINT-12: /v1/operator/session/begin and /v1/operator/session/complete are
// throttled per source, in a bucket separate from the agent credential routes,
// with 429 + Retry-After and no disconnect (invariant 10).
//
// Real mutual TLS, the same as operatorsession_invmint8_test.go, whose rig
// helpers (opRig.begin/complete/handshake, opWantRefused, ...) this file reuses.

import (
	"crypto/ed25519"
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
)

// opManualClock is a settable clock for the server's Now, so token-bucket
// refill is driven by the test rather than by wall time.
type opManualClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *opManualClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *opManualClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// newOpRigRateLimited is newOpRig with an AuthRateLimit and a manual clock on
// the SERVER. The operator service keeps the real clock: only the limiter's
// refill is under test here.
func newOpRigRateLimited(t *testing.T, rl AuthRateLimit, clock *opManualClock) *opRig {
	t.Helper()
	minter, err := ids.NewAgentIDMinter(opTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	agents, err := auth.NewService(auth.Options{Minter: minter, Roster: auth.NewMemoryRoster()})
	if err != nil {
		t.Fatalf("building the agent auth service: %v", err)
	}
	logBuf := &opLockedBuffer{}
	lg := logging.New(logBuf, logging.LevelDebug)
	reg := auth.NewOperatorRegistry(lg)
	if err := reg.Attach(&opApplyLog{applier: reg}); err != nil {
		t.Fatalf("attaching the operator registry: %v", err)
	}
	ops, err := auth.NewOperatorService(reg, auth.OperatorOptions{})
	if err != nil {
		t.Fatalf("building the operator service: %v", err)
	}
	srv := New(Options{
		Identity:      StaticIdentity(opTestBusID),
		Logger:        lg,
		Auth:          agents,
		Operators:     ops,
		AuthRateLimit: rl,
		Now:           clock.now,
	})
	hs := httptest.NewUnstartedServer(srv)
	hs.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	hs.StartTLS()
	t.Cleanup(hs.Close)
	return &opRig{t: t, srv: srv, hs: hs, agents: agents, reg: reg, ops: ops, logBuf: logBuf}
}

// opWant429 asserts a per-source throttle: 429, a positive integer
// Retry-After, the limiter's body, and no Connection: close.
func opWant429(t *testing.T, got opResp, what string) {
	t.Helper()
	if got.status != http.StatusTooManyRequests {
		t.Fatalf("%s: status = %d, want 429; body %s", what, got.status, got.body)
	}
	ra, err := strconv.Atoi(got.header.Get("Retry-After"))
	if err != nil || ra < 1 {
		t.Fatalf("%s: Retry-After = %q, want a positive whole number of seconds", what, got.header.Get("Retry-After"))
	}
	if got.body != `{"error":"rate limit exceeded"}`+"\n" {
		t.Fatalf("%s: body = %q, want the limiter's refusal", what, got.body)
	}
	if strings.EqualFold(got.header.Get("Connection"), "close") {
		t.Fatalf("%s: the 429 set Connection: close; invariant 10 forbids disconnecting a client that only sent too fast", what)
	}
}

// TestOperatorHandshakeRateLimited is INVMINT-12's proof.
func TestOperatorHandshakeRateLimited(t *testing.T) {
	rl := AuthRateLimit{PerSecond: 1, Burst: 2}

	t.Run("begin is throttled per source, answered 429 + Retry-After, mints nothing, and does not disconnect", func(t *testing.T) {
		clock := &opManualClock{t: time.Now()}
		r := newOpRigRateLimited(t, rl, clock)
		alice := r.addOperator("alice")

		for i := 0; i < rl.Burst; i++ {
			if got := r.begin(alice.client, alice.id); got.status != http.StatusOK {
				t.Fatalf("begin %d within the burst = %d, want 200; body %s", i+1, got.status, got.body)
			}
		}
		before := r.ops.SessionCount()
		opWant429(t, r.begin(alice.client, alice.id), "begin past the burst")
		if after := r.ops.SessionCount(); after != before {
			t.Fatalf("a throttled begin changed the operator session table from %d to %d entries; the limiter must run before the handler", before, after)
		}

		// The same client (same pooled TLS connection) is served again once a
		// token refills: the 429 did not cost it its connection.
		clock.advance(time.Second)
		if got := r.begin(alice.client, alice.id); got.status != http.StatusOK {
			t.Fatalf("begin after refill = %d, want 200; body %s", got.status, got.body)
		}
	})

	t.Run("complete is throttled before the handler runs", func(t *testing.T) {
		clock := &opManualClock{t: time.Now()}
		r := newOpRigRateLimited(t, rl, clock)
		bob := r.addOperator("bob")

		// Spend the bucket on completes with an unknown token: 401 each, then 429.
		bogus := make([]byte, ed25519.SignatureSize)
		for i := 0; i < rl.Burst; i++ {
			opWantRefused(t, r.complete(bob.client, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", bogus), http.StatusUnauthorized, "complete with an unknown token within the burst")
		}
		opWant429(t, r.complete(bob.client, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", bogus), "complete past the burst")
	})

	t.Run("the operator bucket is separate from the agent credential bucket", func(t *testing.T) {
		clock := &opManualClock{t: time.Now()}
		r := newOpRigRateLimited(t, rl, clock)
		carol := r.addOperator("carol")

		// Exhaust the AGENT plane's bucket for this source (127.0.0.1).
		var agent429 bool
		for i := 0; i < rl.Burst+3; i++ {
			if got := r.do(carol.client, http.MethodPost, RouteSessionBegin, "", `{}`); got.status == http.StatusTooManyRequests {
				agent429 = true
				break
			}
		}
		if !agent429 {
			t.Fatal("the agent session/begin route was never throttled, so this sub-test would prove nothing about bucket separation")
		}
		// The operator handshake from the same source is still admitted.
		if got := r.begin(carol.client, carol.id); got.status != http.StatusOK {
			t.Fatalf("operator begin after the agent bucket was exhausted = %d, want 200; an agent flood from a shared source must not lock the operator out; body %s", got.status, got.body)
		}

		// And the other direction: exhaust the operator bucket, the agent route
		// is still served (its own bucket refills first).
		clock.advance(10 * time.Second)
		for i := 0; i < rl.Burst+3; i++ {
			r.begin(carol.client, carol.id)
		}
		opWant429(t, r.begin(carol.client, carol.id), "operator begin with the operator bucket exhausted")
		if got := r.do(carol.client, http.MethodPost, RouteSessionBegin, "", `{}`); got.status == http.StatusTooManyRequests {
			t.Fatal("the agent session/begin route was throttled by operator traffic; the buckets are not separate")
		}
	})

	t.Run("whoami is not on the per-source limiter", func(t *testing.T) {
		clock := &opManualClock{t: time.Now()}
		r := newOpRigRateLimited(t, AuthRateLimit{PerSecond: 1, Burst: 3}, clock)
		dave := r.addOperator("dave")
		tok := r.handshake(dave) // spends 2 of the 3 operator tokens
		for i := 0; i < 10; i++ {
			if got := r.whoami(dave.client, tok); got.status != http.StatusOK {
				t.Fatalf("whoami %d = %d, want 200; the ACTION route must not be rate-limited; body %s", i+1, got.status, got.body)
			}
		}
	})

	t.Run("control: with the limiter disabled the same flood is never throttled", func(t *testing.T) {
		clock := &opManualClock{t: time.Now()}
		r := newOpRigRateLimited(t, AuthRateLimit{}, clock)
		erin := r.addOperator("erin")
		bogus := make([]byte, ed25519.SignatureSize)
		for i := 0; i < 6; i++ {
			if got := r.begin(erin.client, erin.id); got.status != http.StatusOK {
				t.Fatalf("begin %d with no limiter = %d, want 200; body %s", i+1, got.status, got.body)
			}
			if got := r.complete(erin.client, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", bogus); got.status == http.StatusTooManyRequests {
				t.Fatalf("complete %d with no limiter was throttled", i+1)
			}
		}
	})
}
