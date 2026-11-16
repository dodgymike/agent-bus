package httpapi_test

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/attest"
	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
)

const keyBundleTestBusID = "bus-kb-test"

// keyBundleRig is a server serving GET /v1/keys/bundle over a MemoryRoster that
// the auth service shares, exactly as cmd/agent-bus shares the WALRoster.
type keyBundleRig struct {
	srv     *httpapi.Server
	roster  *auth.MemoryRoster
	busPub  ed25519.PublicKey
	logBuf  *bytes.Buffer
	nowTime time.Time
}

func newKeyBundleRig(t *testing.T, kb func(priv ed25519.PrivateKey, roster *auth.MemoryRoster) *httpapi.KeyBundleOptions) *keyBundleRig {
	t.Helper()
	minter, err := ids.NewAgentIDMinter(keyBundleTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	roster := auth.NewMemoryRoster()
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating the bus signing key: %v", err)
	}
	rig := &keyBundleRig{roster: roster, busPub: pub, logBuf: &bytes.Buffer{}, nowTime: time.Now()}
	if kb == nil {
		kb = func(priv ed25519.PrivateKey, roster *auth.MemoryRoster) *httpapi.KeyBundleOptions {
			return &httpapi.KeyBundleOptions{SigningKey: priv, Roster: roster}
		}
	}
	rig.srv = httpapi.New(httpapi.Options{
		Identity:   testIdentity(keyBundleTestBusID),
		Logger:     logging.New(rig.logBuf, logging.LevelDebug),
		Auth:       svc,
		Now:        func() time.Time { return rig.nowTime },
		KeyBundles: kb(priv, roster),
	})
	return rig
}

// enrolWithMessagingKey enrols name with an auth key AND (when withMsg) a
// messaging key, then completes a session. It returns the agent and the
// messaging public key the bus recorded (nil when withMsg is false).
func (r *keyBundleRig) enrol(t *testing.T, name string, withMsg bool) (testAgent, ed25519.PublicKey) {
	t.Helper()
	_, priv, authB64 := newAuthKeypair(t)
	var msgPub ed25519.PublicKey
	msgB64 := ""
	if withMsg {
		msgPub, msgB64 = newMsgKeypair(t)
	}
	rec := postJSON(t, r.srv, httpapi.RouteEnroll, enrolBody(name, authB64, msgB64, "idem-kb-"+name))
	if rec.Code != http.StatusCreated {
		t.Fatalf("enrol %s = %d, want 201; body %s", name, rec.Code, rec.Body.String())
	}
	agentID, _ := decodeBody(t, rec)["agent_id"].(string)
	begin := postJSON(t, r.srv, httpapi.RouteSessionBegin, `{"agent_id":"`+agentID+`"}`)
	token, _ := decodeBody(t, begin)["token"].(string)
	if token == "" {
		t.Fatalf("session begin for %s: %s", name, begin.Body.String())
	}
	sig := b64Bytes(ed25519.Sign(priv, []byte(auth.SessionSigningContext+token)))
	complete := postJSON(t, r.srv, httpapi.RouteSessionComplete, `{"token":"`+token+`","signature":"`+sig+`"}`)
	if complete.Code != http.StatusOK {
		t.Fatalf("session complete for %s = %d; body %s", name, complete.Code, complete.Body.String())
	}
	return testAgent{id: agentID, token: token}, msgPub
}

func b64Bytes(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

func keyBundlePath(agentID string) string {
	return httpapi.RouteKeyBundle + "?agent_id=" + url.QueryEscape(agentID)
}

func wantCode(t *testing.T, body []byte, status, gotStatus int, code string) {
	t.Helper()
	if gotStatus != status {
		t.Fatalf("status = %d, want %d; body %s", gotStatus, status, body)
	}
	var e httpapi.ErrorResponse
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("decoding error body %s: %v", body, err)
	}
	if e.Code != code {
		t.Fatalf("code = %q, want %q; body %s", e.Code, code, body)
	}
}

// TestKeyBundle is CRYPTO-4's server proof: GET /v1/keys/bundle returns an
// internal/attest.Attestation for a local agent, signed by the BUS SIGNING key,
// that attest.Verify accepts under that key and refuses under any other; it
// authenticates by default-deny; and each refusal is distinct.
func TestKeyBundle(t *testing.T) {
	t.Run("serves a bus-signed attestation that attest.Verify accepts", func(t *testing.T) {
		rig := newKeyBundleRig(t, nil)
		alice, alicePub := rig.enrol(t, "alice", true)
		bob, _ := rig.enrol(t, "bob", true)

		// Bob fetches ALICE's bundle: the route is not self-scoped.
		rec := authed(t, rig.srv, bob, http.MethodGet, keyBundlePath(alice.id), "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		var a attest.Attestation
		if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil {
			t.Fatalf("decoding %s: %v", rec.Body.String(), err)
		}
		got, err := attest.Verify([]ed25519.PublicKey{rig.busPub}, a, attest.Subject{FQAgentID: alice.id, OriginBus: keyBundleTestBusID}, rig.nowTime)
		if err != nil {
			t.Fatalf("attest.Verify refused the served bundle: %v", err)
		}
		if !bytes.Equal(got, alicePub) {
			t.Fatalf("attested key = %x, want alice's registered messaging key %x", got, alicePub)
		}

		entry, _ := rig.roster.Get(alice.id)
		if want := uint64(entry.Epoch.UnixMilli()); a.KeyEpoch != want {
			t.Errorf("key_epoch = %d, want the enrolment epoch in Unix ms %d", a.KeyEpoch, want)
		}
		if a.IssuedAtUnixMilli != rig.nowTime.UnixMilli() {
			t.Errorf("issued_at_unix_ms = %d, want the server clock %d", a.IssuedAtUnixMilli, rig.nowTime.UnixMilli())
		}
		if d := time.Duration(a.NotAfterUnixMilli-a.IssuedAtUnixMilli) * time.Millisecond; d != httpapi.KeyBundleLifetime {
			t.Errorf("not_after - issued_at = %s, want KeyBundleLifetime %s", d, httpapi.KeyBundleLifetime)
		}

		// Under any OTHER key the same bundle must not verify: the signature is
		// the bus signing key's and nothing else's.
		other, _, _ := ed25519.GenerateKey(rand.Reader)
		if _, err := attest.Verify([]ed25519.PublicKey{other}, a, attest.Subject{FQAgentID: alice.id, OriginBus: keyBundleTestBusID}, rig.nowTime); !errors.Is(err, attest.ErrVerify) {
			t.Fatalf("Verify under a different key = %v, want attest.ErrVerify", err)
		}
	})

	t.Run("an unauthenticated caller gets 401 and the route is not allow-listed", func(t *testing.T) {
		rig := newKeyBundleRig(t, nil)
		alice, _ := rig.enrol(t, "alice", true)
		rec := doRequest(t, rig.srv, http.MethodGet, keyBundlePath(alice.id), "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated status = %d, want 401; body %s", rec.Code, rec.Body.String())
		}
		for _, p := range httpapi.UnauthenticatedRoutes() {
			if p == httpapi.RouteKeyBundle {
				t.Fatalf("%s is on the unauthenticated allow-list (invariant 3)", p)
			}
		}
		found := false
		for _, p := range rig.srv.Routes() {
			if p == httpapi.RouteKeyBundle {
				found = true
			}
		}
		if !found {
			t.Fatalf("%s is not registered through s.route; Routes() = %v", httpapi.RouteKeyBundle, rig.srv.Routes())
		}
	})

	t.Run("an agent with no messaging key is refused 409 key_bundle_no_messaging_key", func(t *testing.T) {
		rig := newKeyBundleRig(t, nil)
		alice, _ := rig.enrol(t, "alice", true)
		legacy, _ := rig.enrol(t, "legacy", false)
		rec := authed(t, rig.srv, alice, http.MethodGet, keyBundlePath(legacy.id), "")
		wantCode(t, rec.Body.Bytes(), http.StatusConflict, rec.Code, httpapi.CodeKeyBundleNoMessagingKey)
	})

	t.Run("an unknown local agent is 404 key_bundle_unknown_agent", func(t *testing.T) {
		rig := newKeyBundleRig(t, nil)
		alice, _ := rig.enrol(t, "alice", true)
		rec := authed(t, rig.srv, alice, http.MethodGet, keyBundlePath(keyBundleTestBusID+".nobody-9"), "")
		wantCode(t, rec.Body.Bytes(), http.StatusNotFound, rec.Code, httpapi.CodeKeyBundleUnknownAgent)
	})

	t.Run("another bus's agent is 404 key_bundle_not_local", func(t *testing.T) {
		rig := newKeyBundleRig(t, nil)
		alice, _ := rig.enrol(t, "alice", true)
		rec := authed(t, rig.srv, alice, http.MethodGet, keyBundlePath("bus-elsewhere.alice-1"), "")
		wantCode(t, rec.Body.Bytes(), http.StatusNotFound, rec.Code, httpapi.CodeKeyBundleNotLocal)
	})

	t.Run("a missing or unqualified agent_id is 400", func(t *testing.T) {
		rig := newKeyBundleRig(t, nil)
		alice, _ := rig.enrol(t, "alice", true)
		for _, p := range []string{httpapi.RouteKeyBundle, keyBundlePath("alice-1"), keyBundlePath(" " + alice.id)} {
			rec := authed(t, rig.srv, alice, http.MethodGet, p, "")
			if rec.Code != http.StatusBadRequest {
				t.Errorf("GET %s = %d, want 400; body %s", p, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("POST is 405", func(t *testing.T) {
		rig := newKeyBundleRig(t, nil)
		alice, _ := rig.enrol(t, "alice", true)
		rec := authed(t, rig.srv, alice, http.MethodPost, keyBundlePath(alice.id), "")
		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST = %d, want 405", rec.Code)
		}
	})

	t.Run("not mounted without KeyBundles, or with a malformed signing key", func(t *testing.T) {
		for name, kb := range map[string]func(ed25519.PrivateKey, *auth.MemoryRoster) *httpapi.KeyBundleOptions{
			"nil options": func(ed25519.PrivateKey, *auth.MemoryRoster) *httpapi.KeyBundleOptions { return nil },
			"short key": func(p ed25519.PrivateKey, r *auth.MemoryRoster) *httpapi.KeyBundleOptions {
				return &httpapi.KeyBundleOptions{SigningKey: p[:32], Roster: r}
			},
			"no roster": func(p ed25519.PrivateKey, _ *auth.MemoryRoster) *httpapi.KeyBundleOptions {
				return &httpapi.KeyBundleOptions{SigningKey: p}
			},
		} {
			rig := newKeyBundleRig(t, kb)
			for _, p := range rig.srv.Routes() {
				if p == httpapi.RouteKeyBundle {
					t.Errorf("%s: route mounted, want it absent", name)
				}
			}
		}
	})
}
