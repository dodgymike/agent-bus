package httpapi

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
)

// Guards for LIVE-2-FU-SESSIONCOMPLETE: a successful POST /v1/session/complete
// counts as a liveness observation, and no refusal on that route or on the
// authenticated path (authMiddleware) records anything. Invariants 3 and 11:
// only a caller that proved possession of the agent's auth key AND passed the
// certificate cross-check may change that agent's liveness.

// lvClock is a settable clock shared by the auth service, the server and the
// hub, so a challenge can be expired without sleeping.
type lvClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *lvClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *lvClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// lvNewBus is xcNewBus with a hub wired in, so the liveness tracker is real.
// The hub has no durable log: liveness never touches it, and every request
// here is either an auth route or is decided by authMiddleware before any
// messaging handler matters.
func lvNewBus(t *testing.T, clock *lvClock) (*xcBus, *hub.Liveness) {
	t.Helper()
	minter, err := ids.NewAgentIDMinter(xcBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	svc, err := auth.NewService(auth.Options{
		Minter: minter,
		Roster: auth.NewMemoryRoster(),
		Now:    clock.Now,
	})
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}
	h, err := hub.Open(hub.Options{
		BusID:  xcBusID,
		Roster: hub.NewStaticRoster(),
		Now:    clock.Now,
	})
	if err != nil {
		t.Fatalf("opening the hub: %v", err)
	}
	srv := New(Options{
		Identity: StaticIdentity(xcBusID),
		Logger:   logging.New(io.Discard, logging.LevelDebug),
		Auth:     svc,
		Hub:      h,
		Now:      clock.Now,
	})
	lv := srv.Hub().Liveness()
	if lv == nil {
		t.Fatal("the server's hub has no liveness tracker; every assertion below would be vacuous")
	}
	return &xcBus{t: t, srv: srv, svc: svc}, lv
}

// lvComplete posts /v1/session/complete with token and the base64 signature
// sigB64, over certs, and returns the status.
func lvComplete(b *xcBus, token, sigB64 string, certs []*x509.Certificate) int {
	b.t.Helper()
	body, err := json.Marshal(SessionCompleteRequestBody{Token: token, Signature: sigB64})
	if err != nil {
		b.t.Fatalf("marshalling the session/complete body: %v", err)
	}
	return b.do(xcReq(http.MethodPost, RouteSessionComplete, string(body), certs)).Code
}

// lvSig returns a session-complete signature over token under priv.
func lvSig(priv ed25519.PrivateKey, token string) []byte {
	return ed25519.Sign(priv, []byte(auth.SessionSigningContext+token))
}

// lvWantNothing asserts the tracker holds no entry and has published nothing.
func lvWantNothing(t *testing.T, lv *hub.Liveness, what string) {
	t.Helper()
	if snap := lv.Snapshot(); len(snap.Entries) != 0 || snap.Version != 0 {
		t.Fatalf("%s: the tracker holds %+v (version %d), want nothing recorded", what, snap.Entries, snap.Version)
	}
}

// TestSessionCompleteRecordsLiveness: a successful session-complete makes the
// agent alive; every refusal on that route records nothing.
//
// The refusal subtests run first against one tracker, and each asserts the
// tracker is still EMPTY, so a refusal that recorded anything fails the subtest
// that caused it. The success subtest runs last and is the positive control:
// without it, a hook wired nowhere would pass every refusal case.
func TestSessionCompleteRecordsLiveness(t *testing.T) {
	certA, certB := ccCert(t, "agent-alpha"), ccCert(t, "agent-beta")
	clock := &lvClock{now: ccValidNow(certA)}
	bus, lv := lvNewBus(t, clock)
	alpha, alphaPriv := bus.enrol("alpha", "k-1", certA)
	beta, _ := bus.enrol("beta", "k-2", certB)

	begin := func(t *testing.T, agentID string) string {
		t.Helper()
		ch, err := bus.svc.BeginSession(agentID)
		if err != nil {
			t.Fatalf("BeginSession(%s): %v", agentID, err)
		}
		return ch.Token
	}

	t.Run("bad signature records nothing", func(t *testing.T) {
		_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("ed25519.GenerateKey: %v", err)
		}
		tok := begin(t, alpha)
		if code := lvComplete(bus, tok, encodeBase64(lvSig(otherPriv, tok)), xcCerts(certA)); code == http.StatusOK {
			t.Fatalf("a signature under the wrong key completed the session (status %d)", code)
		}
		lvWantNothing(t, lv, "bad signature")
	})

	t.Run("malformed signature records nothing", func(t *testing.T) {
		tok := begin(t, alpha)
		if code := lvComplete(bus, tok, "!!not-base64!!", xcCerts(certA)); code == http.StatusOK {
			t.Fatalf("a malformed signature completed the session (status %d)", code)
		}
		lvWantNothing(t, lv, "malformed signature")
	})

	t.Run("unknown challenge records nothing", func(t *testing.T) {
		// A token the server never issued names no agent at all.
		tok := "never-issued-token-0123456789abcdef"
		if code := lvComplete(bus, tok, encodeBase64(lvSig(alphaPriv, tok)), xcCerts(certA)); code == http.StatusOK {
			t.Fatalf("an unknown token completed a session (status %d)", code)
		}
		lvWantNothing(t, lv, "unknown challenge")
	})

	t.Run("replayed burned challenge records nothing", func(t *testing.T) {
		// A pending challenge is single-attempt: one failed verification
		// deletes it (internal/auth CompleteSession). Re-presenting it, even
		// with a valid signature, is refused.
		//
		// Re-completing an ALREADY-ACTIVE session with a valid signature is
		// NOT a failure mode: it is an invariant-10 retry that re-verifies the
		// signature and returns the original session, so it is a success and
		// is allowed to count as an observation.
		_, otherPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatalf("ed25519.GenerateKey: %v", err)
		}
		tok := begin(t, alpha)
		if _, err := bus.svc.CompleteSession(tok, lvSig(otherPriv, tok)); err == nil {
			t.Fatal("a wrong-key signature completed the session at the service")
		}
		if code := lvComplete(bus, tok, encodeBase64(lvSig(alphaPriv, tok)), xcCerts(certA)); code == http.StatusOK {
			t.Fatalf("a burned challenge completed on replay (status %d)", code)
		}
		lvWantNothing(t, lv, "replayed burned challenge")
	})

	t.Run("expired challenge records nothing", func(t *testing.T) {
		tok := begin(t, alpha)
		clock.Advance(auth.ChallengeTTL + time.Second)
		if code := lvComplete(bus, tok, encodeBase64(lvSig(alphaPriv, tok)), xcCerts(certA)); code == http.StatusOK {
			t.Fatalf("an expired challenge completed the session (status %d)", code)
		}
		lvWantNothing(t, lv, "expired challenge")
	})

	t.Run("another agent's certificate records nothing", func(t *testing.T) {
		// A valid signature by alpha over beta's certificate. The invariant-11
		// cross-check refuses AFTER CompleteSession has activated the session,
		// so this is the case that pins the hook after the cross-check rather
		// than after the signature check.
		tok := begin(t, alpha)
		if code := lvComplete(bus, tok, encodeBase64(lvSig(alphaPriv, tok)), xcCerts(certB)); code != http.StatusForbidden {
			t.Fatalf("alpha's session over beta's certificate: status %d, want 403", code)
		}
		lvWantNothing(t, lv, "cert mismatch")
	})

	t.Run("no certificate for a bound agent records nothing", func(t *testing.T) {
		tok := begin(t, alpha)
		if code := lvComplete(bus, tok, encodeBase64(lvSig(alphaPriv, tok)), nil); code != http.StatusForbidden {
			t.Fatalf("alpha's session over no certificate: status %d, want 403", code)
		}
		lvWantNothing(t, lv, "no certificate")
	})

	t.Run("success records the agent alive", func(t *testing.T) {
		tok := begin(t, alpha)
		if code := lvComplete(bus, tok, encodeBase64(lvSig(alphaPriv, tok)), xcCerts(certA)); code != http.StatusOK {
			t.Fatalf("a valid session-complete over alpha's certificate: status %d, want 200", code)
		}
		e := lv.State(alpha)
		if e.State != hub.LivenessAlive || e.InFlight != 0 {
			t.Fatalf("after a successful session-complete alpha is %+v, want alive with nothing in flight", e)
		}
		if s := lv.State(beta).State; s != hub.LivenessUnknown {
			t.Fatalf("beta completed no session but is %q, want unknown", s)
		}
	})
}

// TestAuthMiddlewareCrossCertRecordsNoLiveness covers the LIVE-2 security
// gate's LOW finding: a VALID session token presented over a client certificate
// bound to a DIFFERENT agent is refused by the invariant-11 cross-check in
// authMiddleware and records nothing. The last subtest is the positive control
// in the same harness.
func TestAuthMiddlewareCrossCertRecordsNoLiveness(t *testing.T) {
	certA, certB := ccCert(t, "agent-alpha"), ccCert(t, "agent-beta")
	clock := &lvClock{now: ccValidNow(certA)}
	bus, lv := lvNewBus(t, clock)
	alpha, alphaPriv := bus.enrol("alpha", "k-1", certA)
	bus.enrol("beta", "k-2", certB)
	token := bus.activeToken(alpha, alphaPriv) // through the service: no hook
	lvWantNothing(t, lv, "after the service-level handshake")

	probe := func(certs []*x509.Certificate) int {
		req := xcReq(http.MethodGet, xcProbePath, "", certs)
		req.Header.Set("Authorization", "Bearer "+token)
		return bus.do(req).Code
	}

	t.Run("valid token over another agent's certificate records nothing", func(t *testing.T) {
		if code := probe(xcCerts(certB)); code != http.StatusForbidden {
			t.Fatalf("alpha's token over beta's certificate: status %d, want 403", code)
		}
		lvWantNothing(t, lv, "cross-cert token")
	})

	t.Run("valid token over no certificate records nothing", func(t *testing.T) {
		if code := probe(nil); code != http.StatusForbidden {
			t.Fatalf("alpha's token over no certificate: status %d, want 403", code)
		}
		lvWantNothing(t, lv, "no-cert token")
	})

	t.Run("valid token over the agent's own certificate records it", func(t *testing.T) {
		if code := probe(xcCerts(certA)); code == http.StatusForbidden || code == http.StatusUnauthorized {
			t.Fatalf("alpha's token over alpha's certificate was refused: status %d", code)
		}
		if s := lv.State(alpha).State; s != hub.LivenessAlive {
			t.Fatalf("after an admitted request alpha is %q, want alive", s)
		}
	})
}
