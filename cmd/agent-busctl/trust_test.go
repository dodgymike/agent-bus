package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-56: `agent-busctl trust list | show <id> | remove <id>`. All three
// read or write only the LOCAL trust store (client.TrustedKeysDirName under the
// credential store directory), so these tests need no bus.

const trustPeerA = "bus-x.peer-a"
const trustPeerB = "bus-x.peer-b"

// trustRun runs the CLI against the credential store dir with no environment.
func trustRun(t *testing.T, dir string, args ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	full := append([]string{"--identity", dir}, args...)
	code := run(context.Background(), full, &stdout, &stderr, func(string) (string, bool) { return "", false })
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

// trustPin writes a pin through the client package, the only writer today.
func trustPin(t *testing.T, dir, agentID string) (ed25519.PublicKey, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	ring := client.NewDirKeyRing(filepath.Join(dir, client.TrustedKeysDirName))
	if err := ring.Trust(agentID, pub); err != nil {
		t.Fatalf("Trust: %v", err)
	}
	sum := sha256.Sum256(pub)
	return pub, hex.EncodeToString(sum[:])
}

func trustDecode(t *testing.T, s string) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(strings.TrimSpace(s)), &m); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, s)
	}
	if strings.Count(strings.TrimSpace(s), "\n") != 0 {
		t.Fatalf("stdout must be exactly one line of JSON, got:\n%s", s)
	}
	return m
}

func TestTrustCLILocalList(t *testing.T) {
	t.Run("empty store: exit 8, kind empty", func(t *testing.T) {
		dir := t.TempDir()
		res := trustRun(t, dir, "trust", "list", "--json")
		if res.Code != client.ExitEmpty {
			t.Fatalf("exit %d, want %d; stdout=%s stderr=%s", res.Code, client.ExitEmpty, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["kind"] != "empty" || m["ok"] != false {
			t.Fatalf("want ok=false kind=empty, got %v", m)
		}
	})

	t.Run("two pins and one damaged file: sorted, fingerprints, damaged flagged", func(t *testing.T) {
		dir := t.TempDir()
		pubB, fpB := trustPin(t, dir, trustPeerB)
		_, fpA := trustPin(t, dir, trustPeerA)
		bad := filepath.Join(dir, client.TrustedKeysDirName, "bus-x.broken.pub")
		if err := os.WriteFile(bad, []byte("not base64!\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := trustRun(t, dir, "trust", "list", "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; stdout=%s stderr=%s", res.Code, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["ok"] != true {
			t.Fatalf("ok != true: %v", m)
		}
		list, _ := m["trusted"].([]interface{})
		if len(list) != 3 {
			t.Fatalf("want 3 entries, got %v", m["trusted"])
		}
		want := []struct {
			id, fp  string
			damaged bool
		}{
			{"bus-x.broken", "", true},
			{trustPeerA, fpA, false},
			{trustPeerB, fpB, false},
		}
		for i, w := range want {
			e := list[i].(map[string]interface{})
			if e["agent_id"] != w.id || e["fingerprint"] != w.fp || e["damaged"] != w.damaged {
				t.Errorf("entry %d = %v, want id=%s fp=%q damaged=%v", i, e, w.id, w.fp, w.damaged)
			}
		}
		if list[2].(map[string]interface{})["public_key"] != base64.StdEncoding.EncodeToString(pubB) {
			t.Errorf("public_key for %s is wrong: %v", trustPeerB, list[2])
		}

		human := trustRun(t, dir, "trust", "list")
		if human.Code != client.ExitOK || !strings.Contains(human.Stdout, fpA) || !strings.Contains(human.Stdout, "DAMAGED") {
			t.Fatalf("human list: exit %d stdout=%s", human.Code, human.Stdout)
		}
	})

	t.Run("extra argument: exit 2", func(t *testing.T) {
		res := trustRun(t, t.TempDir(), "trust", "list", "extra", "--json")
		if res.Code != client.ExitUsage {
			t.Fatalf("exit %d, want 2: %s", res.Code, res.Stdout)
		}
	})
}

func TestTrustCLILocalShow(t *testing.T) {
	dir := t.TempDir()
	pub, fp := trustPin(t, dir, trustPeerA)

	t.Run("pinned: exit 0, the pinned fingerprint", func(t *testing.T) {
		res := trustRun(t, dir, "trust", "show", trustPeerA, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s %s", res.Code, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["agent_id"] != trustPeerA || m["fingerprint"] != fp || m["fingerprint"] != client.MessagingKeyFingerprint(pub) ||
			m["public_key"] != base64.StdEncoding.EncodeToString(pub) || m["pinned"] != true {
			t.Fatalf("got %v, want fingerprint %s", m, fp)
		}
		human := trustRun(t, dir, "trust", "show", trustPeerA)
		if human.Code != client.ExitOK || !strings.Contains(human.Stdout, fp) {
			t.Fatalf("human show: exit %d stdout=%s", human.Code, human.Stdout)
		}
	})

	t.Run("not pinned: exit 8, kind empty", func(t *testing.T) {
		res := trustRun(t, dir, "trust", "show", trustPeerB, "--json")
		if res.Code != client.ExitEmpty {
			t.Fatalf("exit %d, want 8; %s", res.Code, res.Stdout)
		}
		if m := trustDecode(t, res.Stdout); m["kind"] != "empty" {
			t.Fatalf("want kind empty, got %v", m)
		}
	})

	t.Run("damaged pin file: exit 3, not 8", func(t *testing.T) {
		d := t.TempDir()
		trustPin(t, d, trustPeerA)
		p := filepath.Join(d, client.TrustedKeysDirName, trustPeerA+".pub")
		if err := os.WriteFile(p, []byte("AAAA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := trustRun(t, d, "trust", "show", trustPeerA, "--json")
		if res.Code != client.ExitConfig {
			t.Fatalf("exit %d, want 3; %s", res.Code, res.Stdout)
		}
	})

	for _, bad := range []string{"peer-a", "../../etc/passwd", " bus-x.peer-a", ""} {
		bad := bad
		t.Run("unqualified id "+strings.TrimSpace(bad)+": exit 2", func(t *testing.T) {
			res := trustRun(t, dir, "trust", "show", bad, "--json")
			if res.Code != client.ExitUsage {
				t.Fatalf("exit %d, want 2; %s", res.Code, res.Stdout)
			}
		})
	}

	t.Run("wrong arg count: exit 2", func(t *testing.T) {
		if res := trustRun(t, dir, "trust", "show", "--json"); res.Code != client.ExitUsage {
			t.Fatalf("exit %d, want 2", res.Code)
		}
		if res := trustRun(t, dir, "trust", "show", trustPeerA, trustPeerB, "--json"); res.Code != client.ExitUsage {
			t.Fatalf("exit %d, want 2", res.Code)
		}
	})
}

func TestTrustCLILocalRemove(t *testing.T) {
	dir := t.TempDir()
	_, fpA := trustPin(t, dir, trustPeerA)
	_, fpB := trustPin(t, dir, trustPeerB)
	pinFile := filepath.Join(dir, client.TrustedKeysDirName, trustPeerA+".pub")

	t.Run("pinned: removed, prints the removed fingerprint", func(t *testing.T) {
		res := trustRun(t, dir, "trust", "remove", trustPeerA, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s %s", res.Code, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["agent_id"] != trustPeerA || m["removed"] != true || m["fingerprint"] != fpA {
			t.Fatalf("got %v, want removed fingerprint %s", m, fpA)
		}
		if _, err := os.Stat(pinFile); !os.IsNotExist(err) {
			t.Fatalf("pin file still present: %v", err)
		}
		// The other peer's pin is untouched.
		if res := trustRun(t, dir, "trust", "show", trustPeerB, "--json"); res.Code != client.ExitOK || trustDecode(t, res.Stdout)["fingerprint"] != fpB {
			t.Fatalf("remove touched another pin: %d %s", res.Code, res.Stdout)
		}
		// No leftover scratch in the trust store.
		entries, _ := os.ReadDir(filepath.Join(dir, client.TrustedKeysDirName))
		if len(entries) != 1 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Fatalf("trust store holds %v, want only %s.pub", names, trustPeerB)
		}
	})

	t.Run("again: idempotent, exit 0, removed=false", func(t *testing.T) {
		res := trustRun(t, dir, "trust", "remove", trustPeerA, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s", res.Code, res.Stdout)
		}
		m := trustDecode(t, res.Stdout)
		if m["removed"] != false || m["fingerprint"] != "" {
			t.Fatalf("got %v, want removed=false fingerprint=\"\"", m)
		}
		human := trustRun(t, dir, "trust", "remove", trustPeerA)
		if human.Code != client.ExitOK || !strings.Contains(human.Stdout, "no key was pinned") {
			t.Fatalf("human: exit %d stdout=%s", human.Code, human.Stdout)
		}
	})

	t.Run("show after remove: exit 8", func(t *testing.T) {
		if res := trustRun(t, dir, "trust", "show", trustPeerA, "--json"); res.Code != client.ExitEmpty {
			t.Fatalf("exit %d, want 8", res.Code)
		}
	})

	t.Run("damaged pin file is still removed", func(t *testing.T) {
		d := t.TempDir()
		trustPin(t, d, trustPeerA)
		p := filepath.Join(d, client.TrustedKeysDirName, trustPeerA+".pub")
		if err := os.WriteFile(p, []byte("AAAA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := trustRun(t, d, "trust", "remove", trustPeerA, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s", res.Code, res.Stdout)
		}
		if m := trustDecode(t, res.Stdout); m["removed"] != true || m["fingerprint"] != "" || m["damaged"] != true {
			t.Fatalf("got %v", m)
		}
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("damaged pin still present: %v", err)
		}
	})

	t.Run("unqualified or traversal id: exit 2, nothing removed", func(t *testing.T) {
		outside := filepath.Join(dir, "victim.pub")
		if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, bad := range []string{"peer-b", "../victim", "bus-x.peer-b/../../victim", ""} {
			res := trustRun(t, dir, "trust", "remove", bad, "--json")
			if res.Code != client.ExitUsage {
				t.Fatalf("remove %q: exit %d, want 2; %s", bad, res.Code, res.Stdout)
			}
		}
		if _, err := os.Stat(outside); err != nil {
			t.Fatalf("a file outside the trust store was touched: %v", err)
		}
		if res := trustRun(t, dir, "trust", "show", trustPeerB, "--json"); res.Code != client.ExitOK {
			t.Fatalf("peer-b pin lost: %d", res.Code)
		}
	})
}

func TestTrustCLILocalUsage(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"trust", "--json"},
		{"trust", "bogus", "--json"},
		// `trust add` is PLUGIN-62, not this command. It must not exist here.
		{"trust", "add", trustPeerA, "AAAA", "--json"},
	} {
		res := trustRun(t, dir, args...)
		if res.Code != client.ExitUsage {
			t.Fatalf("%v: exit %d, want 2; %s", args, res.Code, res.Stdout)
		}
	}
	if res := trustRun(t, dir, "trust", "--help"); res.Code != client.ExitOK || !strings.Contains(res.Stdout, "EXIT CODES") {
		t.Fatalf("help: exit %d stdout=%s", res.Code, res.Stdout)
	}
	// Nothing the usage paths ran may have created a trust store.
	if _, err := os.Stat(filepath.Join(dir, client.TrustedKeysDirName)); !os.IsNotExist(err) {
		t.Fatalf("a usage error created the trust store directory: %v", err)
	}
}

// TestTrustCLILocalHumanOutputIsTerminalSafe: an agent id is a FILE NAME in
// the trust store, which anyone with write access can choose. Printing it raw
// would let a crafted name emit terminal escapes.
func TestTrustCLILocalHumanOutputIsTerminalSafe(t *testing.T) {
	dir := t.TempDir()
	trustPin(t, dir, trustPeerA)
	evil := filepath.Join(dir, client.TrustedKeysDirName, "bus-x.\x1b[31mevil.pub")
	if err := os.WriteFile(evil, []byte("junk\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res := trustRun(t, dir, "trust", "list")
	if res.Code != client.ExitOK {
		t.Fatalf("exit %d; %s %s", res.Code, res.Stdout, res.Stderr)
	}
	if strings.ContainsRune(res.Stdout, 0x1b) {
		t.Fatalf("human list printed a raw ESC: %q", res.Stdout)
	}
}

// TestTrustCLILocalRemoveEdgeCases covers two security-review findings: a pin
// for a long id that Trust can create must also be removable (a fixed suffix on
// the staging name once overflowed the 255-byte filename limit), and a
// symlinked pin must report the same fingerprint from `remove` as from `show`.
func TestTrustCLILocalRemoveEdgeCases(t *testing.T) {
	t.Run("long id: a pin Trust can create can be removed", func(t *testing.T) {
		dir := t.TempDir()
		long := "bus-x." + strings.Repeat("a", 246-len("bus-x."))
		_, fp := trustPin(t, dir, long)
		res := trustRun(t, dir, "trust", "remove", long, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s", res.Code, res.Stdout)
		}
		if m := trustDecode(t, res.Stdout); m["removed"] != true || m["fingerprint"] != fp {
			t.Fatalf("got %v, want removed fingerprint %s", m, fp)
		}
	})

	t.Run("symlinked pin: remove reports the fingerprint show printed, deletes only the link", func(t *testing.T) {
		dir := t.TempDir()
		_, fp := trustPin(t, dir, trustPeerA)
		store := filepath.Join(dir, client.TrustedKeysDirName)
		target := filepath.Join(dir, "elsewhere.key")
		if err := os.Rename(filepath.Join(store, trustPeerA+".pub"), target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(store, trustPeerA+".pub")); err != nil {
			t.Fatal(err)
		}
		show := trustRun(t, dir, "trust", "show", trustPeerA, "--json")
		if show.Code != client.ExitOK || trustDecode(t, show.Stdout)["fingerprint"] != fp {
			t.Fatalf("show: exit %d %s", show.Code, show.Stdout)
		}
		res := trustRun(t, dir, "trust", "remove", trustPeerA, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s", res.Code, res.Stdout)
		}
		if m := trustDecode(t, res.Stdout); m["removed"] != true || m["fingerprint"] != fp || m["damaged"] != false {
			t.Fatalf("got %v, want fingerprint %s", m, fp)
		}
		if _, err := os.Stat(target); err != nil {
			t.Fatalf("the symlink target outside the store was touched: %v", err)
		}
		if entries, _ := os.ReadDir(store); len(entries) != 0 {
			t.Fatalf("trust store not empty after remove: %d entries", len(entries))
		}
	})
}
