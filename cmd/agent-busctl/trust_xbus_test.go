package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// SIGN-9-FU-XBUS-PIN: `trust add <other-bus-id>.<agent> --public-key <b64>
// --fingerprint <hex>` and the whoami messaging_public_key field.

const xbusCLIPeer = "bus-o.carol-1" // kbCLIBus's identity is on bus-x

func TestCrossBusPinCLI(t *testing.T) {
	busPub, busPriv := kbCLIKey(t)
	busB64 := base64.StdEncoding.EncodeToString(busPub)
	msgPub, _ := kbCLIKey(t)
	key := base64.StdEncoding.EncodeToString(msgPub)
	fp := client.MessagingKeyFingerprint(msgPub)
	otherPub, _ := kbCLIKey(t)
	otherFP := client.MessagingKeyFingerprint(otherPub)

	ringOf := func(bus *stubBus) *client.DirKeyRing {
		return client.NewDirKeyRing(filepath.Join(bus.Dir, client.TrustedKeysDirName))
	}
	nothingPinned := func(t *testing.T, bus *stubBus) {
		t.Helper()
		if keys, err := ringOf(bus).List(); err != nil || len(keys) != 0 {
			t.Fatalf("trust store holds %v (err %v); nothing may be pinned", keys, err)
		}
	}
	noRequests := func(t *testing.T, bus *stubBus) {
		t.Helper()
		if n := len(bus.calls(keyBundleRoute)); n != 0 {
			t.Fatalf("%d key-bundle requests; --public-key must not contact the bus", n)
		}
	}

	t.Run("match pins first_contact with source user_supplied; retry is already_pinned", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := bus.run(t, "", false, false, "trust", "add", xbusCLIPeer, "--public-key", key, "--fingerprint", fp, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s %s", res.Code, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["outcome"] != "first_contact" || m["source"] != "user_supplied" || m["agent_id"] != xbusCLIPeer ||
			m["fingerprint"] != fp || m["public_key"] != key {
			t.Fatalf("result %v", m)
		}
		if got, err := ringOf(bus).MessagingKey(xbusCLIPeer); err != nil || !got.Equal(msgPub) {
			t.Fatalf("pinned %x err %v", got, err)
		}
		again := bus.run(t, "", false, false, "trust", "add", xbusCLIPeer, "--public-key", key, "--fingerprint", fp)
		if again.Code != 0 || !strings.Contains(again.Stdout, "already pinned") || !strings.Contains(again.Stdout, "source        user_supplied") {
			t.Fatalf("human retry: exit %d %s", again.Code, again.Stdout)
		}
		noRequests(t, bus)
	})

	t.Run("wrong fingerprint is exit 17 and pins nothing", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := bus.run(t, "", false, false, "trust", "add", xbusCLIPeer, "--public-key", key, "--fingerprint", otherFP, "--json")
		if res.Code != client.ExitTrustFingerprintMismatch {
			t.Fatalf("exit %d, want %d; %s %s", res.Code, client.ExitTrustFingerprintMismatch, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["ok"] != false || !strings.Contains(m["error"].(string), fp) || !strings.Contains(m["error"].(string), otherFP) {
			t.Fatalf("failure object %v must name both fingerprints", m)
		}
		nothingPinned(t, bus)
		noRequests(t, bus)
	})

	t.Run("same-bus id with --public-key is exit 2 and pins nothing", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := bus.run(t, "", false, false, "trust", "add", kbCLIPeer, "--public-key", key, "--fingerprint", fp, "--json")
		if res.Code != client.ExitUsage {
			t.Fatalf("exit %d, want 2; %s %s", res.Code, res.Stdout, res.Stderr)
		}
		if !strings.Contains(res.Stdout, "bus-attested") && !strings.Contains(res.Stdout, "--fingerprint <hex>` (no --public-key)") {
			t.Fatalf("the refusal must point at the bus-attested path: %s", res.Stdout)
		}
		nothingPinned(t, bus)
		noRequests(t, bus)
	})

	t.Run("cross-bus id without --public-key is exit 2 naming --public-key, before any request", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := bus.run(t, "", false, false, "trust", "add", xbusCLIPeer, "--fingerprint", fp, "--json")
		if res.Code != client.ExitUsage || !strings.Contains(res.Stdout, "--public-key") {
			t.Fatalf("exit %d; %s %s", res.Code, res.Stdout, res.Stderr)
		}
		nothingPinned(t, bus)
		noRequests(t, bus)
	})

	t.Run("a different key already pinned is exit 16, untouched", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if _, err := ringOf(bus).PinIfAbsent(xbusCLIPeer, otherPub); err != nil {
			t.Fatal(err)
		}
		res := bus.run(t, "", false, false, "trust", "add", xbusCLIPeer, "--public-key", key, "--fingerprint", fp, "--json")
		if res.Code != client.ExitKeyBundlePinMismatch {
			t.Fatalf("exit %d, want 16; %s", res.Code, res.Stdout)
		}
		if got, _ := ringOf(bus).MessagingKey(xbusCLIPeer); !got.Equal(otherPub) {
			t.Fatal("the pinned key was replaced")
		}
	})

	t.Run("after trust remove a different key prints KEY CHANGE", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if _, err := ringOf(bus).PinIfAbsent(xbusCLIPeer, otherPub); err != nil {
			t.Fatal(err)
		}
		if r := bus.run(t, "", false, false, "trust", "remove", xbusCLIPeer); r.Code != 0 {
			t.Fatalf("remove: %d %s", r.Code, r.Stderr)
		}
		res := bus.run(t, "", false, false, "trust", "add", xbusCLIPeer, "--public-key", key, "--fingerprint", fp)
		if res.Code != 0 || !strings.Contains(res.Stdout, "KEY CHANGE") ||
			!strings.Contains(res.Stdout, "previous fingerprint "+otherFP) || !strings.Contains(res.Stdout, "outcome       key_change") {
			t.Fatalf("exit %d stdout %s", res.Code, res.Stdout)
		}
	})

	t.Run("bus-attested result is marked bus_attested", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := bus.run(t, "", false, false, "trust", "add", kbCLIPeer, "--fingerprint", fp, "--json")
		if res.Code != 0 {
			t.Fatalf("exit %d %s %s", res.Code, res.Stdout, res.Stderr)
		}
		if m := trustDecode(t, res.Stdout); m["source"] != "bus_attested" {
			t.Fatalf("source = %v, want bus_attested", m["source"])
		}
	})

	t.Run("malformed --public-key and misplaced flags are exit 2 before any request", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		for _, bad := range []string{"", " " + key, key + "\n", key[:20] + "\n" + key[20:], strings.TrimRight(key, "="),
			base64.StdEncoding.EncodeToString(msgPub[:31]), base64.StdEncoding.EncodeToString(append(append([]byte(nil), msgPub...), 1)), fp} {
			if res := bus.run(t, "", false, false, "trust", "add", xbusCLIPeer, "--public-key", bad, "--fingerprint", fp, "--json"); res.Code != client.ExitUsage {
				t.Errorf("--public-key %q: exit %d, want 2; %s", bad, res.Code, res.Stdout)
			}
		}
		for _, args := range [][]string{
			{"trust", "add", xbusCLIPeer, "--public-key", key},
			{"trust", "show", xbusCLIPeer, "--public-key", key},
			{"trust", "list", "--public-key", key},
			{"trust", "remove", xbusCLIPeer, "--public-key", key},
			{"trust", "--public-key", key, "add", xbusCLIPeer, "--fingerprint", fp},
			{"trust", "add", xbusCLIPeer, "--public-key", key, "--fingerprint", strings.ToUpper(fp)},
		} {
			if res := bus.run(t, "", false, false, args...); res.Code != client.ExitUsage {
				t.Errorf("%v: exit %d, want 2; %s %s", args, res.Code, res.Stdout, res.Stderr)
			}
		}
		nothingPinned(t, bus)
		noRequests(t, bus)
	})
}

// TestCrossBusPinWhoamiPrintsPublicKey: whoami prints the messaging PUBLIC key
// (messaging_public_key, "msg pub" line), and that value plus the fingerprint
// are exactly what `trust add --public-key --fingerprint` accepts.
func TestCrossBusPinWhoamiPrintsPublicKey(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }
	runW := func(project string, extra ...string) (int, string) {
		var so, se bytes.Buffer
		args := append([]string{"--project-scope", project, "whoami"}, extra...)
		code := run(context.Background(), args, &so, &se, noEnv)
		return code, so.String()
	}
	seed := bytes.Repeat([]byte{9}, ed25519.SeedSize)
	pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	project, _ := whoamiFPStore(t, base64.StdEncoding.EncodeToString(seed))

	code, out := runW(project, "--json")
	if code != 0 {
		t.Fatalf("exit %d %s", code, out)
	}
	m := trustDecode(t, out)
	key, _ := m["messaging_public_key"].(string)
	fp, _ := m["messaging_key_fingerprint"].(string)
	if key != base64.StdEncoding.EncodeToString(pub) || fp != client.MessagingKeyFingerprint(pub) {
		t.Fatalf("messaging_public_key %q fingerprint %q", key, fp)
	}
	if m["public_key"] == key {
		t.Fatal("messaging_public_key must not be the auth public_key")
	}
	if raw, err := client.ParseMessagingPublicKey(key); err != nil || client.MessagingKeyFingerprint(raw) != fp {
		t.Fatalf("whoami's key does not parse as trust add's --public-key: %v", err)
	}
	code, out = runW(project)
	if code != 0 || !strings.Contains(out, "  msg pub  "+key+"\n") {
		t.Fatalf("human output lacks the msg pub line: %q", out)
	}

	empty, _ := whoamiFPStore(t, "")
	code, out = runW(empty, "--json")
	if v, ok := trustDecode(t, out)["messaging_public_key"].(string); code != 0 || !ok || v != "" {
		t.Fatalf("no key: messaging_public_key = %v, want present and empty", v)
	}
}

// TestCrossBusPinCompiledCLI builds agent-busctl and runs the cross-bus pin as
// an agent would: the sender's `whoami --json` gives both values, the
// recipient's `trust add --public-key --fingerprint` pins them, and
// `trust show` reads the pin back. No bus is needed: the path never contacts
// one.
func TestCrossBusPinCompiledCLI(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "agent-busctl")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	// The sender, on bus-o. Its store is seeded the way whoamiFPStore does;
	// its id is on another bus than the recipient's.
	seed := bytes.Repeat([]byte{5}, ed25519.SeedSize)
	sender := seedStore(t, "bus-o.carol-1", "bus-o", base64.StdEncoding.EncodeToString(seed))
	recipient := seedStore(t, "bus-x.agent-1", "bus-x", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{6}, ed25519.SeedSize)))

	ctl := func(dir string, args ...string) (int, string, string) {
		cmd := exec.Command(bin, append([]string{"--identity", dir}, args...)...)
		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
		var so, se bytes.Buffer
		cmd.Stdout, cmd.Stderr = &so, &se
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return code, so.String(), se.String()
	}

	code, out, errOut := ctl(sender, "--json", "whoami")
	if code != 0 {
		t.Fatalf("whoami exit %d %s %s", code, out, errOut)
	}
	w := trustDecode(t, out)
	key, fp := w["messaging_public_key"].(string), w["messaging_key_fingerprint"].(string)

	code, out, errOut = ctl(recipient, "trust", "add", "bus-o.carol-1", "--public-key", key, "--fingerprint", fp, "--json")
	if code != 0 {
		t.Fatalf("trust add exit %d %s %s", code, out, errOut)
	}
	if m := trustDecode(t, out); m["outcome"] != "first_contact" || m["source"] != "user_supplied" || m["fingerprint"] != fp {
		t.Fatalf("trust add result %v", m)
	}
	code, out, _ = ctl(recipient, "trust", "show", "bus-o.carol-1", "--json")
	if m := trustDecode(t, out); code != 0 || m["pinned"] != true || m["fingerprint"] != fp {
		t.Fatalf("trust show exit %d %v", code, m)
	}
	// Wrong fingerprint and same-bus refusals through the binary.
	if code, out, _ = ctl(recipient, "trust", "add", "bus-o.dave-1", "--public-key", key, "--fingerprint", strings.Repeat("0", 64), "--json"); code != client.ExitTrustFingerprintMismatch {
		t.Fatalf("mismatch exit %d %s", code, out)
	}
	if code, out, _ = ctl(recipient, "trust", "add", "bus-x.peer-2", "--public-key", key, "--fingerprint", fp, "--json"); code != client.ExitUsage {
		t.Fatalf("same-bus exit %d %s", code, out)
	}
}

// seedStore writes one credential with the given messaging seed into a fresh
// identity dir and returns the dir.
func seedStore(t *testing.T, agentID, busID, msgSeed string) string {
	t.Helper()
	dir := t.TempDir()
	s, err := client.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cred := client.Credential{
		Identity: client.Identity{
			AgentID: agentID, BusID: busID, Name: "n", BusURL: "https://127.0.0.1:1",
			PublicKey: "cHVi", EnrolledAt: "2026-08-02T00:00:00Z",
		},
		PrivateKeySeed:   "c2VlZA==",
		MessagingKeySeed: msgSeed,
	}
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestTrustShowUnpinnedCrossBusNamesPublicKeyRoute: `trust show` of an
// unpinned id on another bus says the bus does not attest other buses' agents
// and names the --public-key route, not a bare "unavailable".
func TestTrustShowUnpinnedCrossBusNamesPublicKeyRoute(t *testing.T) {
	busPub, busPriv := kbCLIKey(t)
	msgPub, _ := kbCLIKey(t)
	bus := kbCLIBus(t, base64.StdEncoding.EncodeToString(busPub), busPriv, msgPub)
	res := bus.run(t, "", false, false, "trust", "show", xbusCLIPeer, "--json")
	if res.Code != client.ExitEmpty {
		t.Fatalf("exit %d, want 8; %s %s", res.Code, res.Stdout, res.Stderr)
	}
	m := trustDecode(t, res.Stdout)
	msg, _ := m["error"].(string)
	rem, _ := m["remedy"].(string)
	if !strings.Contains(msg, "does not attest the agents of other buses") || !strings.Contains(rem, "--public-key") {
		t.Fatalf("message %q remedy %q (all %v)", msg, rem, m)
	}
	if n := len(bus.calls(keyBundleRoute)); n != 0 {
		t.Fatalf("%d key-bundle requests for a cross-bus id", n)
	}
}

// TestTrustShowRemovedCrossBusNamesPublicKeyRoute: `trust show` of a REMOVED
// (tombstoned) id on another bus exits 0 and reports, in
// bus_fingerprint_error and in the human "bus serves" line, that a bus does
// not attest other buses' agents, naming the --public-key route. It makes no
// key-bundle request (task 5e00c719).
func TestTrustShowRemovedCrossBusNamesPublicKeyRoute(t *testing.T) {
	busPub, busPriv := kbCLIKey(t)
	msgPub, _ := kbCLIKey(t)
	key := base64.StdEncoding.EncodeToString(msgPub)
	fp := client.MessagingKeyFingerprint(msgPub)
	bus := kbCLIBus(t, base64.StdEncoding.EncodeToString(busPub), busPriv, msgPub)
	if r := bus.run(t, "", false, false, "trust", "add", xbusCLIPeer, "--public-key", key, "--fingerprint", fp); r.Code != 0 {
		t.Fatalf("add: exit %d %s %s", r.Code, r.Stdout, r.Stderr)
	}
	if r := bus.run(t, "", false, false, "trust", "remove", xbusCLIPeer); r.Code != 0 {
		t.Fatalf("remove: exit %d %s %s", r.Code, r.Stdout, r.Stderr)
	}

	res := bus.run(t, "", false, false, "trust", "show", xbusCLIPeer, "--json")
	if res.Code != client.ExitOK {
		t.Fatalf("exit %d, want 0; %s %s", res.Code, res.Stdout, res.Stderr)
	}
	m := trustDecode(t, res.Stdout)
	reason, _ := m["bus_fingerprint_error"].(string)
	if m["removed_before"] != true || m["previous_fingerprint"] != fp || m["bus_fingerprint"] != "" ||
		!strings.Contains(reason, "does not attest the agents of other buses") ||
		!strings.Contains(reason, "trust add "+xbusCLIPeer+" --public-key <base64> --fingerprint <hex>") {
		t.Fatalf("result %v", m)
	}

	human := bus.run(t, "", false, false, "trust", "show", xbusCLIPeer)
	if human.Code != 0 || !strings.Contains(human.Stdout, "REMOVED") ||
		!strings.Contains(human.Stdout, "bus serves    unknown: this agent is on bus bus-o") ||
		!strings.Contains(human.Stdout, "--public-key <base64>") {
		t.Fatalf("human: exit %d %s", human.Code, human.Stdout)
	}
	if n := len(bus.calls(keyBundleRoute)); n != 0 {
		t.Fatalf("%d key-bundle requests for a cross-bus id", n)
	}
}
