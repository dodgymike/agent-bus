package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/attest"
)

// keyBundleRoute is spelled as a literal on purpose: this test notices the
// client calling a different route.
const keyBundleRoute = "/v1/keys/bundle"

const kbCLIAgent = "bus-x.agent-1"
const kbCLIPeer = "bus-x.peer-2"

// kbCLIBus stands up a stub bus serving a bundle for kbCLIPeer signed by
// signer, and stores busSigning (base64, "" for none) in the seeded identity.
func kbCLIBus(t *testing.T, busSigning string, signer ed25519.PrivateKey, msgPub ed25519.PublicKey) *stubBus {
	t.Helper()
	bus := newStubBus(t, kbCLIAgent, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != keyBundleRoute || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		now := time.Now()
		a, err := attest.Sign(signer, "bus-x", r.URL.Query().Get("agent_id"), msgPub, 9, now, now.Add(time.Hour))
		if err != nil {
			t.Errorf("attest.Sign: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		stubWriteJSON(w, http.StatusOK, a)
	})
	s, err := client.OpenStore(bus.Dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	cred, err := s.Resolve(kbCLIAgent)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	cred.BusSigningPublicKey = busSigning
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
	return bus
}

func kbCLIKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return pub, priv
}

// TestKeyBundleCLI drives `agent-busctl key-bundle` the way an agent does and
// checks every documented exit code it can produce here.
func TestKeyBundleCLI(t *testing.T) {
	busPub, busPriv := kbCLIKey(t)
	busB64 := base64.StdEncoding.EncodeToString(busPub)
	msgPub, _ := kbCLIKey(t)
	sum := sha256.Sum256(msgPub)
	wantFP := hex.EncodeToString(sum[:])

	t.Run("verified bundle: exit 0, one JSON object with the fingerprint, and nothing pinned", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := bus.run(t, "", false, false, "key-bundle", kbCLIPeer, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit = %d, want 0; stdout %s stderr %s", res.Code, res.Stdout, res.Stderr)
		}
		lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
		if len(lines) != 1 {
			t.Fatalf("stdout has %d lines, want one object: %s", len(lines), res.Stdout)
		}
		var got map[string]interface{}
		if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
			t.Fatalf("decoding %s: %v", lines[0], err)
		}
		if got["ok"] != true || got["agent_id"] != kbCLIPeer || got["fingerprint"] != wantFP || got["pinned"] != false {
			t.Fatalf("result = %v, want ok, agent %s, fingerprint %s, pinned false", got, kbCLIPeer, wantFP)
		}
		calls := bus.calls(keyBundleRoute)
		if len(calls) != 1 || calls[0].Query.Get("agent_id") != kbCLIPeer {
			t.Fatalf("calls = %+v", calls)
		}
		ring := client.NewDirKeyRing(filepath.Join(bus.Dir, client.TrustedKeysDirName))
		if keys, _ := ring.List(); len(keys) != 0 {
			t.Fatalf("key-bundle pinned %v; it is read-only", keys)
		}

		human := bus.run(t, "", false, false, "key-bundle", kbCLIPeer)
		if human.Code != 0 || !strings.Contains(human.Stdout, wantFP) {
			t.Fatalf("human output exit %d, stdout %s; want the fingerprint", human.Code, human.Stdout)
		}
	})

	t.Run("an identity without a bus signing key exits 3 and sends nothing", func(t *testing.T) {
		bus := kbCLIBus(t, "", busPriv, msgPub)
		res := bus.run(t, "", false, false, "key-bundle", kbCLIPeer, "--json")
		if res.Code != client.ExitConfig {
			t.Fatalf("exit = %d, want 3; stdout %s", res.Code, res.Stdout)
		}
		if n := len(bus.calls(keyBundleRoute)); n != 0 {
			t.Fatalf("%d requests sent; the refusal must precede any request", n)
		}
	})

	t.Run("a bundle signed by another key exits 15 with a failure object", func(t *testing.T) {
		_, rogue := kbCLIKey(t)
		bus := kbCLIBus(t, busB64, rogue, msgPub)
		res := bus.run(t, "", false, false, "key-bundle", kbCLIPeer, "--json")
		if res.Code != client.ExitKeyBundleInvalid {
			t.Fatalf("exit = %d, want %d; stdout %s stderr %s", res.Code, client.ExitKeyBundleInvalid, res.Stdout, res.Stderr)
		}
		var got map[string]interface{}
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &got); err != nil {
			t.Fatalf("decoding %s: %v", res.Stdout, err)
		}
		if got["ok"] != false || got["exit_code"] != float64(client.ExitKeyBundleInvalid) {
			t.Fatalf("failure object = %v", got)
		}
	})

	t.Run("a different pinned key exits 16 and the pin is untouched", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		pinned, _ := kbCLIKey(t)
		ring := client.NewDirKeyRing(filepath.Join(bus.Dir, client.TrustedKeysDirName))
		if err := ring.Trust(kbCLIPeer, pinned); err != nil {
			t.Fatalf("Trust: %v", err)
		}
		res := bus.run(t, "", false, false, "key-bundle", kbCLIPeer)
		if res.Code != client.ExitKeyBundlePinMismatch {
			t.Fatalf("exit = %d, want %d; stderr %s", res.Code, client.ExitKeyBundlePinMismatch, res.Stderr)
		}
		if still, err := ring.MessagingKey(kbCLIPeer); err != nil || !still.Equal(pinned) {
			t.Fatalf("the pin changed (%v); it must never be re-pinned", err)
		}
	})

	t.Run("usage errors exit 2", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		for _, args := range [][]string{{"key-bundle"}, {"key-bundle", "a", "b"}, {"key-bundle", "bus-y.peer-2"}, {"key-bundle", "peer-2"}} {
			if res := bus.run(t, "", false, false, args...); res.Code != client.ExitUsage {
				t.Errorf("%v: exit = %d, want 2; stderr %s", args, res.Code, res.Stderr)
			}
		}
	})
}
