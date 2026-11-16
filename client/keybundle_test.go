package client

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/attest"
	"github.com/dodgymike/agent-bus/internal/ids"
)

const kbAgent = "bus-x.alpha-1"
const kbPeer = "bus-x.peer-2"

func kbKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return pub, priv
}

// kbSign mints a bundle exactly as the bus does: attest.Sign with a bus
// signing key.
func kbSign(t *testing.T, busPriv ed25519.PrivateKey, subject string, msgPub ed25519.PublicKey, lifetime time.Duration) attest.Attestation {
	t.Helper()
	now := time.Now()
	a, err := attest.Sign(busPriv, "bus-x", subject, msgPub, 42, now, now.Add(lifetime))
	if err != nil {
		t.Fatalf("attest.Sign: %v", err)
	}
	return a
}

// kbBus is a stub bus serving /v1/keys/bundle with whatever serve returns, and
// a credential store whose identity holds busSigning (base64) — "" for an
// identity enrolled before CRYPTO-4.
func kbBus(t *testing.T, busSigning string, serve func(w http.ResponseWriter, r *http.Request)) (*stubBus, *Client) {
	t.Helper()
	b := newStubBus(t, kbAgent, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != routeKeyBundle {
			http.NotFound(w, r)
			return
		}
		serve(w, r)
	})
	s, err := OpenStore(b.Dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	cred, err := s.Resolve(kbAgent)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	cred.BusSigningPublicKey = busSigning
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
	return b, b.client(t, nil)
}

func serveBundle(a attest.Attestation) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) { stubWriteJSON(w, http.StatusOK, a) }
}

func TestKeyBundleClientVerifies(t *testing.T) {
	busPub, busPriv := kbKey(t)
	busB64 := base64.StdEncoding.EncodeToString(busPub)
	msgPub, _ := kbKey(t)

	t.Run("a bundle signed by the invite's bus key verifies; fingerprint is hex sha256 of the raw key", func(t *testing.T) {
		b, c := kbBus(t, busB64, serveBundle(kbSign(t, busPriv, kbPeer, msgPub, time.Hour)))
		got, err := c.FetchKeyBundle(context.Background(), kbPeer)
		if err != nil {
			t.Fatalf("FetchKeyBundle: %v", err)
		}
		sum := sha256.Sum256(msgPub)
		if got.Fingerprint != hex.EncodeToString(sum[:]) {
			t.Errorf("fingerprint = %s, want %s", got.Fingerprint, hex.EncodeToString(sum[:]))
		}
		if got.MessagingPublicKey != base64.StdEncoding.EncodeToString(msgPub) || got.AgentID != kbPeer || got.KeyEpoch != 42 || got.Pinned {
			t.Errorf("bundle = %+v", got)
		}
		calls := b.calls(routeKeyBundle)
		if len(calls) != 1 || calls[0].Query.Get("agent_id") != kbPeer {
			t.Fatalf("requests to %s = %+v, want one with agent_id=%s", routeKeyBundle, calls, kbPeer)
		}
		// It never pins (CRYPTO-4 correction 2026-11-15).
		if _, err := c.keyRing().MessagingKey(kbPeer); !errors.Is(err, ErrNoTrustedKey) {
			t.Fatalf("after FetchKeyBundle the trust store holds a key for %s (err %v); it must never pin", kbPeer, err)
		}
	})

	t.Run("an identity with no bus signing key is refused before any request", func(t *testing.T) {
		b, c := kbBus(t, "", serveBundle(kbSign(t, busPriv, kbPeer, msgPub, time.Hour)))
		_, err := c.FetchKeyBundle(context.Background(), kbPeer)
		if !errors.Is(err, ErrNoBusSigningKey) || KindOf(err) != KindConfig || KeyBundleExitCode(err) != ExitConfig {
			t.Fatalf("err = %v (kind %q, exit %d), want ErrNoBusSigningKey, KindConfig, exit 3", err, KindOf(err), KeyBundleExitCode(err))
		}
		if n := len(b.calls(routeKeyBundle)); n != 0 {
			t.Fatalf("%d requests reached %s; the refusal must come before any request, so the bus is never asked", n, routeKeyBundle)
		}
	})

	t.Run("a bundle signed by any other key is refused, exit 15", func(t *testing.T) {
		_, rogue := kbKey(t)
		_, c := kbBus(t, busB64, serveBundle(kbSign(t, rogue, kbPeer, msgPub, time.Hour)))
		_, err := c.FetchKeyBundle(context.Background(), kbPeer)
		if !errors.Is(err, ErrKeyBundleInvalid) || KeyBundleExitCode(err) != ExitKeyBundleInvalid {
			t.Fatalf("err = %v (exit %d), want ErrKeyBundleInvalid, exit %d", err, KeyBundleExitCode(err), ExitKeyBundleInvalid)
		}
		if !strings.Contains(err.Error(), errAttestVerify.Error()) {
			t.Errorf("err = %v, want it to name the signature failure", err)
		}
	})

	t.Run("a genuine bundle for a DIFFERENT agent is refused, exit 15", func(t *testing.T) {
		_, c := kbBus(t, busB64, serveBundle(kbSign(t, busPriv, "bus-x.mallory-3", msgPub, time.Hour)))
		_, err := c.FetchKeyBundle(context.Background(), kbPeer)
		if !errors.Is(err, ErrKeyBundleInvalid) || KeyBundleExitCode(err) != ExitKeyBundleInvalid {
			t.Fatalf("err = %v, want ErrKeyBundleInvalid", err)
		}
		if !strings.Contains(err.Error(), errAttestAgentIDMismatch.Error()) {
			t.Errorf("err = %v, want it to name the agent-id mismatch", err)
		}

		// SAME LENGTH as the requested id, so a length-only comparison cannot
		// pass this case (security gate M1).
		const sameLen = "bus-x.peer-3"
		if len(sameLen) != len(kbPeer) {
			t.Fatalf("fixture: %q and %q must be the same length", sameLen, kbPeer)
		}
		_, c2 := kbBus(t, busB64, serveBundle(kbSign(t, busPriv, sameLen, msgPub, time.Hour)))
		_, err = c2.FetchKeyBundle(context.Background(), kbPeer)
		if !errors.Is(err, ErrKeyBundleInvalid) || !strings.Contains(err.Error(), errAttestAgentIDMismatch.Error()) {
			t.Fatalf("equal-length wrong subject: err = %v, want an agent-id mismatch", err)
		}
	})

	t.Run("a tampered key under a genuine signature is refused", func(t *testing.T) {
		a := kbSign(t, busPriv, kbPeer, msgPub, time.Hour)
		other, _ := kbKey(t)
		a.MessagingPublicKey = other
		_, c := kbBus(t, busB64, serveBundle(a))
		if _, err := c.FetchKeyBundle(context.Background(), kbPeer); !errors.Is(err, ErrKeyBundleInvalid) {
			t.Fatalf("err = %v, want ErrKeyBundleInvalid", err)
		}
	})

	t.Run("a bundle whose lifetime exceeds the attest ceiling is refused", func(t *testing.T) {
		_, c := kbBus(t, busB64, serveBundle(kbSign(t, busPriv, kbPeer, msgPub, attest.MaxAttestationLifetime+time.Hour)))
		if _, err := c.FetchKeyBundle(context.Background(), kbPeer); !errors.Is(err, ErrKeyBundleInvalid) {
			t.Fatalf("err = %v, want ErrKeyBundleInvalid", err)
		}
	})

	t.Run("a matching pin reports pinned; a different pin is a hard failure, exit 16", func(t *testing.T) {
		_, c := kbBus(t, busB64, serveBundle(kbSign(t, busPriv, kbPeer, msgPub, time.Hour)))
		ring := c.keyRing().(*DirKeyRing)
		if err := ring.Trust(kbPeer, msgPub); err != nil {
			t.Fatalf("Trust: %v", err)
		}
		got, err := c.FetchKeyBundle(context.Background(), kbPeer)
		if err != nil || !got.Pinned {
			t.Fatalf("with the same key pinned: bundle %+v, err %v; want Pinned", got, err)
		}

		other, _ := kbKey(t)
		if err := ring.Trust(kbPeer, other); err != nil {
			t.Fatalf("Trust: %v", err)
		}
		_, err = c.FetchKeyBundle(context.Background(), kbPeer)
		if !errors.Is(err, ErrKeyBundlePinMismatch) || KeyBundleExitCode(err) != ExitKeyBundlePinMismatch {
			t.Fatalf("err = %v (exit %d), want ErrKeyBundlePinMismatch, exit %d", err, KeyBundleExitCode(err), ExitKeyBundlePinMismatch)
		}
		// The pin is untouched: no silent re-pin.
		if still, _ := ring.MessagingKey(kbPeer); !ed25519.PublicKey(still).Equal(other) {
			t.Fatalf("the pinned key changed after a mismatch; it must never be re-pinned automatically")
		}
	})

	t.Run("a coded 404 is a refusal (exit 7), an uncoded 404 is version skew (exit 9)", func(t *testing.T) {
		_, c := kbBus(t, busB64, func(w http.ResponseWriter, _ *http.Request) {
			stubWriteJSON(w, http.StatusNotFound, map[string]string{"error": "no agent with that id is enrolled on this bus", "code": "key_bundle_unknown_agent"})
		})
		_, err := c.FetchKeyBundle(context.Background(), kbPeer)
		if KindOf(err) != KindRejected || KeyBundleExitCode(err) != ExitRejected {
			t.Fatalf("coded 404: err = %v (kind %q), want KindRejected", err, KindOf(err))
		}
		if strings.Contains(err.Error(), "has no route") || !strings.Contains(err.Error(), "key_bundle_unknown_agent") {
			t.Fatalf("coded 404 message = %q; it must name the refusal code, not claim the route is missing", err.Error())
		}

		_, c409 := kbBus(t, busB64, func(w http.ResponseWriter, _ *http.Request) {
			stubWriteJSON(w, http.StatusConflict, map[string]string{"error": "that agent registered no messaging key", "code": "key_bundle_no_messaging_key"})
		})
		_, err = c409.FetchKeyBundle(context.Background(), kbPeer)
		var e409 *Error
		if !errors.As(err, &e409) || e409.Kind != KindRejected || KeyBundleExitCode(err) != ExitRejected {
			t.Fatalf("409: err = %v, want KindRejected exit 7", err)
		}
		if strings.Contains(strings.ToLower(e409.Remedy+e409.Message), "idempotency") || !strings.Contains(e409.Message, "no messaging key") {
			t.Fatalf("409 message %q / remedy %q: must describe the missing messaging key, not an idempotency conflict", e409.Message, e409.Remedy)
		}

		_, c2 := kbBus(t, busB64, func(w http.ResponseWriter, _ *http.Request) {
			stubWriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		})
		_, err = c2.FetchKeyBundle(context.Background(), kbPeer)
		if KindOf(err) != KindVersionSkew {
			t.Fatalf("uncoded 404: err = %v (kind %q), want KindVersionSkew", err, KindOf(err))
		}
	})

	t.Run("another bus's agent or an unqualified id is refused locally", func(t *testing.T) {
		b, c := kbBus(t, busB64, serveBundle(kbSign(t, busPriv, kbPeer, msgPub, time.Hour)))
		for _, id := range []string{"bus-y.peer-2", "peer-2", ""} {
			if _, err := c.FetchKeyBundle(context.Background(), id); KindOf(err) != KindUsage {
				t.Errorf("FetchKeyBundle(%q) = %v, want KindUsage", id, err)
			}
		}
		if n := len(b.calls(routeKeyBundle)); n != 0 {
			t.Fatalf("%d requests sent for ids refused locally", n)
		}
	})
}

// TestKeyBundleInviteCarriesSigningKey covers the invite half: an invite with
// the key validates and enrolment stores it; an OLD invite without it still
// enrols and stores none; a malformed key refuses the invite; the key is never
// sent to the bus.
func TestKeyBundleInviteCarriesSigningKey(t *testing.T) {
	busPub, _ := kbKey(t)
	busB64 := base64.StdEncoding.EncodeToString(busPub)

	t.Run("enrolment stores the invite's key and does not send it", func(t *testing.T) {
		rec, bus, pin := newInviteTLSBus(t)
		inv := testInvite(bus.URL(), pin.String())
		inv.BusSigningPublicKey = busB64
		c := inviteClient(t, t.TempDir(), nil)
		res, err := c.Enrol(context.Background(), EnrolOptions{Name: "planner", Invite: inv, Save: true, MakeCurrent: true})
		if err != nil {
			t.Fatalf("Enrol: %v", err)
		}
		if res.Identity.BusSigningPublicKey != busB64 {
			t.Fatalf("stored bus signing key = %q, want the invite's %q", res.Identity.BusSigningPublicKey, busB64)
		}
		id, err := c.Identity()
		if err != nil || id.BusSigningPublicKey != busB64 {
			t.Fatalf("reloaded identity key = %q (err %v), want %q", id.BusSigningPublicKey, err, busB64)
		}
		if _, sent := rec.lastBody(t)["bus_signing_public_key"]; sent {
			t.Fatalf("the enrolment body carries bus_signing_public_key; it is client-side trust material and is never sent")
		}
	})

	t.Run("an OLD invite without the key still enrols, and stores none", func(t *testing.T) {
		_, bus, pin := newInviteTLSBus(t)
		inv := testInvite(bus.URL(), pin.String())
		raw := inviteBlob(t, inv)
		if strings.Contains(string(raw), "bus_signing_public_key") {
			t.Fatalf("the old-invite fixture carries the field: %s", raw)
		}
		parsed, err := ParseInvite(strings.NewReader(string(raw)))
		if err != nil {
			t.Fatalf("ParseInvite(old invite): %v", err)
		}
		c := inviteClient(t, t.TempDir(), nil)
		res, err := c.Enrol(context.Background(), EnrolOptions{Name: "planner", Invite: parsed, Save: true, MakeCurrent: true})
		if err != nil {
			t.Fatalf("Enrol(old invite): %v", err)
		}
		if res.Identity.BusSigningPublicKey != "" {
			t.Fatalf("an old invite produced a stored bus signing key %q from somewhere", res.Identity.BusSigningPublicKey)
		}
	})

	t.Run("a malformed key refuses the invite without echoing it", func(t *testing.T) {
		for _, bad := range []string{"not-base64!!", base64.StdEncoding.EncodeToString(make([]byte, 31)), base64.StdEncoding.EncodeToString(make([]byte, 33))} {
			inv := testInvite("https://127.0.0.1:1", strings.Repeat("ab", 32))
			inv.BusSigningPublicKey = bad
			err := inv.Validate()
			if err == nil || KindOf(err) != KindConfig {
				t.Fatalf("Validate with bus_signing_public_key %q = %v, want a KindConfig refusal", bad, err)
			}
			if strings.Contains(err.Error(), bad) {
				t.Errorf("the refusal echoes the invite-supplied value: %v", err)
			}
		}
	})
}

// TestKeyBundleMirrorMatchesAttest holds the verifier mirror in client/keybundle.go to
// internal/attest: the client cannot import internal/ (client/doc.go, TUI-24),
// so its copy of the reserved v2 layout and of Verify's checks is pinned here.
func TestKeyBundleMirrorMatchesAttest(t *testing.T) {
	busPub, busPriv := kbKey(t)
	msgPub, _ := kbKey(t)
	otherKey, _ := kbKey(t)
	now := time.Now()

	if attestContext != attest.Context {
		t.Fatalf("attestContext = %q, attest.Context = %q", attestContext, attest.Context)
	}
	if attestClockSkewAllowance != attest.ClockSkewAllowance || attestMaxLifetime != attest.MaxAttestationLifetime {
		t.Fatalf("mirrored skew/lifetime %s/%s, attest %s/%s", attestClockSkewAllowance, attestMaxLifetime, attest.ClockSkewAllowance, attest.MaxAttestationLifetime)
	}

	base := attest.Attestation{AgentID: kbPeer, MessagingPublicKey: msgPub, KeyEpoch: 7, IssuedAtUnixMilli: now.UnixMilli(), NotAfterUnixMilli: now.Add(time.Hour).UnixMilli()}
	mirror := func(a attest.Attestation) attestation {
		return attestation{AgentID: a.AgentID, MessagingPublicKey: a.MessagingPublicKey, KeyEpoch: a.KeyEpoch, IssuedAtUnixMilli: a.IssuedAtUnixMilli, NotAfterUnixMilli: a.NotAfterUnixMilli, Signature: a.Signature}
	}
	perturb := []func(a *attest.Attestation){
		func(a *attest.Attestation) {},
		func(a *attest.Attestation) { a.AgentID = "bus-x.peer-22" },
		func(a *attest.Attestation) { a.AgentID = "bus-xy.peer-2" },
		func(a *attest.Attestation) { a.MessagingPublicKey = otherKey },
		func(a *attest.Attestation) { a.KeyEpoch = 8 },
		func(a *attest.Attestation) { a.KeyEpoch = 0 },
		func(a *attest.Attestation) { a.IssuedAtUnixMilli++ },
		func(a *attest.Attestation) { a.NotAfterUnixMilli++ },
	}
	for i, p := range perturb {
		a := base
		p(&a)
		want, werr := attest.Canonicalize(a)
		got, gerr := canonicalAttestation(mirror(a))
		if werr != nil || gerr != nil {
			t.Fatalf("case %d: canonicalize errors attest=%v mirror=%v", i, werr, gerr)
		}
		if string(want) != string(got) {
			t.Fatalf("case %d: mirror bytes differ from attest.Canonicalize\n got %x\nwant %x", i, got, want)
		}
	}

	// Every refusal attest.Verify makes, the mirror makes; and both accept the
	// genuine one.
	sign := func(subject string, iss, na time.Time, key ed25519.PrivateKey) attest.Attestation {
		a, err := attest.Sign(key, "bus-x", subject, msgPub, 7, iss, na)
		if err != nil {
			t.Fatalf("attest.Sign: %v", err)
		}
		return a
	}
	_, rogue := kbKey(t)
	tampered := sign(kbPeer, now, now.Add(time.Hour), busPriv)
	tampered.KeyEpoch++
	shortSig := sign(kbPeer, now, now.Add(time.Hour), busPriv)
	shortSig.Signature = shortSig.Signature[:63]
	noSig := sign(kbPeer, now, now.Add(time.Hour), busPriv)
	noSig.Signature = nil
	reordered := sign(kbPeer, now, now.Add(time.Hour), busPriv)
	reordered.IssuedAtUnixMilli, reordered.NotAfterUnixMilli = reordered.NotAfterUnixMilli, reordered.IssuedAtUnixMilli
	genuine := sign(kbPeer, now, now.Add(time.Hour), busPriv)
	if maxAttestAgentIDBytes != ids.MaxAgentIDLen {
		t.Fatalf("maxAttestAgentIDBytes = %d, ids.MaxAgentIDLen = %d", maxAttestAgentIDBytes, ids.MaxAgentIDLen)
	}
	oversized := "bus-x." + strings.Repeat("a", ids.MaxAgentIDLen)
	// One row per check in attest.Verify, each expected to get the same
	// decision from both implementations.
	for _, tc := range []struct {
		name string
		a    attest.Attestation
		want string
		bus  string
		now  time.Time
		ok   bool
	}{
		{"genuine", genuine, kbPeer, "bus-x", now, true},
		{"rogue key", sign(kbPeer, now, now.Add(time.Hour), rogue), kbPeer, "bus-x", now, false},
		{"tampered epoch", tampered, kbPeer, "bus-x", now, false},
		{"short signature", shortSig, kbPeer, "bus-x", now, false},
		{"no signature", noSig, kbPeer, "bus-x", now, false},
		{"other agent, different length", sign("bus-x.mallory-3", now, now.Add(time.Hour), busPriv), kbPeer, "bus-x", now, false},
		{"other agent, SAME length", sign("bus-x.peer-3", now, now.Add(time.Hour), busPriv), kbPeer, "bus-x", now, false},
		{"other origin bus", genuine, kbPeer, "bus-y", now, false},
		{"zero clock", genuine, kbPeer, "bus-x", time.Time{}, false},
		{"not_after before issued_at", reordered, kbPeer, "bus-x", now, false},
		{"oversized subject", genuine, oversized, "bus-x", now, false},
		{"expired", sign(kbPeer, now.Add(-3*time.Hour), now.Add(-time.Hour), busPriv), kbPeer, "bus-x", now, false},
		{"expired within skew", sign(kbPeer, now.Add(-2*time.Hour), now.Add(-time.Minute), busPriv), kbPeer, "bus-x", now, true},
		{"lifetime exceeded", sign(kbPeer, now, now.Add(attest.MaxAttestationLifetime+time.Minute), busPriv), kbPeer, "bus-x", now, false},
	} {
		_, aerr := attest.Verify([]ed25519.PublicKey{busPub}, tc.a, attest.Subject{FQAgentID: tc.want, OriginBus: tc.bus}, tc.now)
		_, merr := verifyAttestation(busPub, mirror(tc.a), tc.want, tc.bus, tc.now)
		if (aerr == nil) != tc.ok || (merr == nil) != tc.ok {
			t.Errorf("%s: attest.Verify err=%v, mirror err=%v; want ok=%v from both", tc.name, aerr, merr, tc.ok)
		}
	}
}

// TestFetchKeyBundleMixedCaseOwnBusID: an id whose bus half is this
// identity's bus in another letter case ("BUS-X.peer-2" for bus-x) is refused
// before any request with a usage error that names the id in the bus's own
// case. It is not described as an agent on another bus, and nothing is pinned
// under either spelling. Bus ids are matched exactly; a pin file is never
// named by the caller's casing (task 5e00c719, invariant 2).
func TestFetchKeyBundleMixedCaseOwnBusID(t *testing.T) {
	const mixed = "BUS-X.peer-2"
	busPub, busPriv := kbKey(t)
	msgPub, _ := kbKey(t)
	fp := MessagingKeyFingerprint(msgPub)
	calls := []struct {
		name string
		call func(c *Client) error
	}{
		{"FetchKeyBundle", func(c *Client) error {
			_, err := c.FetchKeyBundle(context.Background(), mixed)
			return err
		}},
		{"TrustPeerByFingerprint", func(c *Client) error {
			_, err := c.TrustPeerByFingerprint(context.Background(), mixed, fp)
			return err
		}},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			// The stub would serve a valid bundle for the canonical id if
			// asked, so only the refusal can keep this from pinning.
			b, c := kbBus(t, base64.StdEncoding.EncodeToString(busPub),
				serveBundle(kbSign(t, busPriv, kbPeer, msgPub, time.Hour)))
			err := tc.call(c)
			var ce *Error
			if ExitCode(err) != ExitUsage || !errors.As(err, &ce) {
				t.Fatalf("err %v (exit %d), want a usage error", err, ExitCode(err))
			}
			text := ce.Message + " | " + ce.Remedy
			if !strings.Contains(text, "did you mean "+kbPeer+"?") {
				t.Fatalf("refusal %q does not name the id in the bus's case (%s)", text, kbPeer)
			}
			if strings.Contains(text, "belongs to bus") || strings.Contains(text, "--public-key") {
				t.Fatalf("own-bus id in another case got a cross-bus refusal: %q", text)
			}
			if n := len(b.calls(routeKeyBundle)); n != 0 {
				t.Fatalf("%d key-bundle requests; the id must be refused before any request", n)
			}
			ring, ok := c.Config().KeyRing.(*DirKeyRing)
			if !ok {
				t.Fatalf("KeyRing is %T, want *DirKeyRing", c.Config().KeyRing)
			}
			if keys, lerr := ring.List(); lerr != nil || len(keys) != 0 {
				t.Fatalf("trust store holds %v (err %v); nothing may be pinned", keys, lerr)
			}
		})
	}
}
