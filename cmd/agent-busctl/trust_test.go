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
	"errors"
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
		// No leftover scratch in the trust store: only peer-b's pin and the
		// tombstone directory (PLUGIN-56-FU-REMOVE-DOWNGRADE).
		entries, _ := os.ReadDir(filepath.Join(dir, client.TrustedKeysDirName))
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		if strings.Join(names, ",") != client.TrustTombstoneDirName+","+trustPeerB+".pub" {
			t.Fatalf("trust store holds %v, want only %s and %s.pub", names, client.TrustTombstoneDirName, trustPeerB)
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

	// CHANGED by PLUGIN-56-FU-REMOVE-DOWNGRADE: a removed id is reported
	// (exit 0, pinned=false) rather than exit 8. TestTrustRemoveTombstone
	// covers the detail.
	t.Run("show after remove: not pinned, removed before", func(t *testing.T) {
		res := trustRun(t, dir, "trust", "show", trustPeerA, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d, want 0", res.Code)
		}
		if m := trustDecode(t, res.Stdout); m["pinned"] != false || m["removed_before"] != true {
			t.Fatalf("got %v", m)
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
		// `trust add` (PLUGIN-62) takes one id and a --fingerprint flag; a
		// positional key is a usage error, so no key can be pinned this way.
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

// TestTrustRemoveTombstone (PLUGIN-56-FU-REMOVE-DOWNGRADE): `trust remove`
// records the removed fingerprint in a tombstone, so a later pin of a
// different key can be shown as a KEY CHANGE rather than a first contact.
func TestTrustRemoveTombstone(t *testing.T) {
	ringOf := func(dir string) *client.DirKeyRing {
		return client.NewDirKeyRing(filepath.Join(dir, client.TrustedKeysDirName))
	}

	t.Run("remove records the fingerprint; show and list report REMOVED", func(t *testing.T) {
		dir := t.TempDir()
		_, fpA := trustPin(t, dir, trustPeerA)
		if res := trustRun(t, dir, "trust", "remove", trustPeerA, "--json"); res.Code != client.ExitOK {
			t.Fatalf("remove: exit %d %s", res.Code, res.Stdout)
		}
		fp, removed, err := ringOf(dir).Tombstone(trustPeerA)
		if err != nil || !removed || fp != fpA {
			t.Fatalf("Tombstone = %q %v %v, want %s true nil", fp, removed, err, fpA)
		}
		tomb := filepath.Join(dir, client.TrustedKeysDirName, client.TrustTombstoneDirName, trustPeerA+".fpr")
		info, err := os.Stat(tomb)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("tombstone file %s: %v %v, want mode 0600", tomb, info, err)
		}
		if dinfo, err := os.Stat(filepath.Dir(tomb)); err != nil || dinfo.Mode().Perm() != 0o700 {
			t.Fatalf("tombstone dir: %v %v, want mode 0700", dinfo, err)
		}
		if raw, _ := os.ReadFile(tomb); string(raw) != fpA+"\n" {
			t.Fatalf("tombstone body %q, want %q", raw, fpA+"\n")
		}

		show := trustRun(t, dir, "trust", "show", trustPeerA, "--json")
		if show.Code != client.ExitOK {
			t.Fatalf("show: exit %d %s", show.Code, show.Stdout)
		}
		m := trustDecode(t, show.Stdout)
		if m["pinned"] != false || m["removed_before"] != true || m["previous_fingerprint"] != fpA || m["fingerprint"] != "" {
			t.Fatalf("show = %v, want pinned=false removed_before=true previous_fingerprint=%s", m, fpA)
		}
		human := trustRun(t, dir, "trust", "show", trustPeerA)
		if human.Code != client.ExitOK || !strings.Contains(human.Stdout, "REMOVED") || !strings.Contains(human.Stdout, "previous fingerprint "+fpA) {
			t.Fatalf("human show: exit %d %s", human.Code, human.Stdout)
		}

		// A store holding only a tombstone is not empty: exit 0.
		list := trustRun(t, dir, "trust", "list", "--json")
		if list.Code != client.ExitOK {
			t.Fatalf("list: exit %d %s", list.Code, list.Stdout)
		}
		entries, _ := trustDecode(t, list.Stdout)["trusted"].([]interface{})
		if len(entries) != 1 {
			t.Fatalf("list = %v, want one entry", entries)
		}
		e := entries[0].(map[string]interface{})
		if e["agent_id"] != trustPeerA || e["pinned"] != false || e["removed_before"] != true || e["previous_fingerprint"] != fpA {
			t.Fatalf("list entry = %v", e)
		}
		hl := trustRun(t, dir, "trust", "list")
		if !strings.Contains(hl.Stdout, "REMOVED, previous fingerprint "+fpA) {
			t.Fatalf("human list: %s", hl.Stdout)
		}
	})

	t.Run("re-pin a different key: pinned, previous fingerprint kept; next remove updates it", func(t *testing.T) {
		dir := t.TempDir()
		_, fpA := trustPin(t, dir, trustPeerA)
		trustRun(t, dir, "trust", "remove", trustPeerA)
		_, fpB := trustPin(t, dir, trustPeerA)
		m := trustDecode(t, trustRun(t, dir, "trust", "show", trustPeerA, "--json").Stdout)
		if m["pinned"] != true || m["fingerprint"] != fpB || m["removed_before"] != true || m["previous_fingerprint"] != fpA {
			t.Fatalf("show after re-pin = %v, want fingerprint %s previous %s", m, fpB, fpA)
		}
		trustRun(t, dir, "trust", "remove", trustPeerA)
		if fp, _, _ := ringOf(dir).Tombstone(trustPeerA); fp != fpB {
			t.Fatalf("tombstone after second remove = %q, want %s", fp, fpB)
		}
	})

	t.Run("remove of an absent pin never deletes the tombstone", func(t *testing.T) {
		dir := t.TempDir()
		_, fpA := trustPin(t, dir, trustPeerA)
		trustRun(t, dir, "trust", "remove", trustPeerA)
		for i := 0; i < 2; i++ {
			if res := trustRun(t, dir, "trust", "remove", trustPeerA, "--json"); res.Code != client.ExitOK || trustDecode(t, res.Stdout)["removed"] != false {
				t.Fatalf("idempotent remove: %d %s", res.Code, res.Stdout)
			}
		}
		if fp, removed, _ := ringOf(dir).Tombstone(trustPeerA); !removed || fp != fpA {
			t.Fatalf("tombstone lost: %q %v", fp, removed)
		}
	})

	t.Run("damaged pin: unknown without a prior tombstone, prior fingerprint kept with one", func(t *testing.T) {
		dir := t.TempDir()
		pin := filepath.Join(dir, client.TrustedKeysDirName, trustPeerA+".pub")
		trustPin(t, dir, trustPeerA)
		if err := os.WriteFile(pin, []byte("AAAA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		trustRun(t, dir, "trust", "remove", trustPeerA)
		if fp, removed, _ := ringOf(dir).Tombstone(trustPeerA); !removed || fp != "" {
			t.Fatalf("damaged-only tombstone = %q %v, want removed with unknown fingerprint", fp, removed)
		}
		if h := trustRun(t, dir, "trust", "show", trustPeerA); h.Code != client.ExitOK || !strings.Contains(h.Stdout, "unknown") {
			t.Fatalf("human show of unknown tombstone: %d %s", h.Code, h.Stdout)
		}

		_, fpA := trustPin(t, dir, trustPeerA)
		trustRun(t, dir, "trust", "remove", trustPeerA)
		trustPin(t, dir, trustPeerA)
		if err := os.WriteFile(pin, []byte("AAAA\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		trustRun(t, dir, "trust", "remove", trustPeerA)
		if fp, _, _ := ringOf(dir).Tombstone(trustPeerA); fp != fpA {
			t.Fatalf("a damaged pin overwrote a known fingerprint: got %q, want %s", fp, fpA)
		}
	})

	t.Run("tombstone cannot be written: exit 3, pin NOT removed", func(t *testing.T) {
		dir := t.TempDir()
		_, fpA := trustPin(t, dir, trustPeerA)
		// Fault injection: a regular file where the tombstone directory goes.
		if err := os.WriteFile(filepath.Join(dir, client.TrustedKeysDirName, client.TrustTombstoneDirName), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := trustRun(t, dir, "trust", "remove", trustPeerA, "--json")
		if res.Code != client.ExitConfig {
			t.Fatalf("exit %d, want 3; %s", res.Code, res.Stdout)
		}
		if !strings.Contains(res.Stdout, "NOT removed") {
			t.Fatalf("error does not say the pin was kept: %s", res.Stdout)
		}
		if m := trustDecode(t, trustRun(t, dir, "trust", "show", trustPeerA, "--json").Stdout); m["pinned"] != true || m["fingerprint"] != fpA {
			t.Fatalf("pin lost after a failed tombstone write: %v", m)
		}
	})

	t.Run("a tombstone is never read as a pin", func(t *testing.T) {
		dir := t.TempDir()
		trustPin(t, dir, trustPeerA)
		trustRun(t, dir, "trust", "remove", trustPeerA)
		if _, err := ringOf(dir).MessagingKey(trustPeerA); !errors.Is(err, client.ErrNoTrustedKey) {
			t.Fatalf("MessagingKey after remove = %v, want ErrNoTrustedKey", err)
		}
		keys, err := ringOf(dir).List()
		if err != nil || len(keys) != 0 {
			t.Fatalf("List = %v %v, want no pins", keys, err)
		}
	})

	t.Run("longest pinnable id can be tombstoned", func(t *testing.T) {
		dir := t.TempDir()
		long := "bus-x." + strings.Repeat("a", 247-len("bus-x."))
		_, fp := trustPin(t, dir, long)
		if res := trustRun(t, dir, "trust", "remove", long, "--json"); res.Code != client.ExitOK {
			t.Fatalf("exit %d %s", res.Code, res.Stdout)
		}
		if got, removed, _ := ringOf(dir).Tombstone(long); !removed || got != fp {
			t.Fatalf("tombstone = %q %v, want %s", got, removed, fp)
		}
	})

	t.Run("malformed tombstone reads as removed, fingerprint unknown", func(t *testing.T) {
		dir := t.TempDir()
		tdir := filepath.Join(dir, client.TrustedKeysDirName, client.TrustTombstoneDirName)
		if err := os.MkdirAll(tdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tdir, trustPeerA+".fpr"), []byte("garbage\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if fp, removed, err := ringOf(dir).Tombstone(trustPeerA); err != nil || !removed || fp != "" {
			t.Fatalf("Tombstone = %q %v %v, want removed, unknown", fp, removed, err)
		}
		if _, _, err := ringOf(dir).Tombstone("../x"); err == nil {
			t.Fatalf("Tombstone accepted a traversal id")
		}
	})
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
		if entries, _ := os.ReadDir(store); len(entries) != 1 || entries[0].Name() != client.TrustTombstoneDirName {
			t.Fatalf("trust store holds %d entries after remove, want only the tombstone directory", len(entries))
		}
	})
}

// TestTrustAddRequiresMatchingFingerprint is PLUGIN-62's proof: `trust add`
// pins a bus-attested key ONLY when its fingerprint equals the one the user
// passed, pins through DirKeyRing.PinIfAbsent, and presents each PinOutcome.
func TestTrustAddRequiresMatchingFingerprint(t *testing.T) {
	busPub, busPriv := kbCLIKey(t)
	busB64 := base64.StdEncoding.EncodeToString(busPub)
	msgPub, _ := kbCLIKey(t)
	fp := client.MessagingKeyFingerprint(msgPub)
	otherPub, _ := kbCLIKey(t)
	otherFP := client.MessagingKeyFingerprint(otherPub)

	ringOf := func(bus *stubBus) *client.DirKeyRing {
		return client.NewDirKeyRing(filepath.Join(bus.Dir, client.TrustedKeysDirName))
	}
	assertNothingPinned := func(t *testing.T, bus *stubBus) {
		t.Helper()
		if keys, err := ringOf(bus).List(); err != nil || len(keys) != 0 {
			t.Fatalf("trust store holds %v (err %v); nothing may be pinned", keys, err)
		}
		entries, _ := os.ReadDir(filepath.Join(bus.Dir, client.TrustedKeysDirName))
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".tmp-") || strings.HasSuffix(e.Name(), ".pub") {
				t.Fatalf("trust store holds %s after a refusal", e.Name())
			}
		}
	}
	assertPinned := func(t *testing.T, bus *stubBus, want ed25519.PublicKey) {
		t.Helper()
		got, err := ringOf(bus).MessagingKey(kbCLIPeer)
		if err != nil || !got.Equal(want) {
			t.Fatalf("pinned key = %x (err %v), want %x", got, err, want)
		}
	}
	add := func(t *testing.T, bus *stubBus, fingerprint string, extra ...string) cliResult {
		t.Helper()
		args := append([]string{"trust", "add", kbCLIPeer, "--fingerprint", fingerprint}, extra...)
		return bus.run(t, "", false, false, args...)
	}

	t.Run("wrong fingerprint: refused with the reserved code, nothing pinned", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := add(t, bus, otherFP, "--json")
		if res.Code != client.ExitTrustFingerprintMismatch {
			t.Fatalf("exit %d, want %d; stdout %s stderr %s", res.Code, client.ExitTrustFingerprintMismatch, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["ok"] != false || m["exit_code"] != float64(client.ExitTrustFingerprintMismatch) ||
			!strings.Contains(m["error"].(string), fp) || !strings.Contains(m["error"].(string), otherFP) {
			t.Fatalf("failure object %v must name both fingerprints", m)
		}
		assertNothingPinned(t, bus)
	})

	t.Run("malformed fingerprints are usage errors and send nothing", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		for _, bad := range []string{fp[:16], strings.ToUpper(fp), " " + fp, fp + " ", "sha256:" + fp, fp[:63] + "g", ""} {
			if res := add(t, bus, bad, "--json"); res.Code != client.ExitUsage {
				t.Errorf("--fingerprint %q: exit %d, want 2; %s", bad, res.Code, res.Stdout)
			}
		}
		for _, args := range [][]string{
			{"trust", "add", kbCLIPeer},
			{"trust", "add", "--fingerprint", fp},
			{"trust", "add", kbCLIPeer, "extra", "--fingerprint", fp},
			{"trust", "add", "peer-2", "--fingerprint", fp},
			{"trust", "show", kbCLIPeer, "--fingerprint", fp},
			// A flag between `trust` and `add`/`remove` is refused, so the
			// store-guard hook's literal `trust add` / `trust remove` match
			// covers every accepted form (PLUGIN-62 security review).
			{"trust", "--fingerprint", fp, "add", kbCLIPeer},
			{"trust", "--json", "add", kbCLIPeer, "--fingerprint", fp},
			{"trust", "--", "add", kbCLIPeer, "--fingerprint", fp},
			{"trust", "--json", "remove", kbCLIPeer},
		} {
			if res := bus.run(t, "", false, false, args...); res.Code != client.ExitUsage {
				t.Errorf("%v: exit %d, want 2; %s %s", args, res.Code, res.Stdout, res.Stderr)
			}
		}
		if n := len(bus.calls(keyBundleRoute)); n != 0 {
			t.Fatalf("%d bundle requests; a usage error must precede any request", n)
		}
		assertNothingPinned(t, bus)
	})

	t.Run("match pins as first contact; the same key again is already_pinned", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := add(t, bus, fp, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s %s", res.Code, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["outcome"] != "first_contact" || m["agent_id"] != kbCLIPeer || m["fingerprint"] != fp ||
			m["public_key"] != base64.StdEncoding.EncodeToString(msgPub) || m["removed_before"] != false || m["previous_fingerprint"] != "" {
			t.Fatalf("result %v", m)
		}
		assertPinned(t, bus, msgPub)

		again := add(t, bus, fp, "--json")
		if again.Code != client.ExitOK {
			t.Fatalf("retry exit %d; %s", again.Code, again.Stdout)
		}
		if m := trustDecode(t, again.Stdout); m["outcome"] != "already_pinned" || m["fingerprint"] != fp {
			t.Fatalf("retry result %v, want already_pinned", m)
		}
		assertPinned(t, bus, msgPub)

		human := add(t, bus, fp)
		if human.Code != 0 || !strings.Contains(human.Stdout, "already pinned") {
			t.Fatalf("human retry: exit %d stdout %s", human.Code, human.Stdout)
		}
	})

	t.Run("a different pinned key is refused, the pin is untouched, and the remedy is trust remove", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if err := ringOf(bus).Trust(kbCLIPeer, otherPub); err != nil {
			t.Fatalf("Trust: %v", err)
		}
		for _, f := range []string{fp, otherFP} {
			res := add(t, bus, f, "--json")
			if res.Code != client.ExitKeyBundlePinMismatch {
				t.Fatalf("--fingerprint %s: exit %d, want %d; %s", f, res.Code, client.ExitKeyBundlePinMismatch, res.Stdout)
			}
			m := trustDecode(t, res.Stdout)
			if !strings.Contains(m["remedy"].(string), "trust remove") {
				t.Fatalf("remedy %q must name `trust remove`", m["remedy"])
			}
		}
		assertPinned(t, bus, otherPub)
	})

	t.Run("after trust remove a different key is a key_change with the previous fingerprint, also on retry", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if err := ringOf(bus).Trust(kbCLIPeer, otherPub); err != nil {
			t.Fatalf("Trust: %v", err)
		}
		if res := bus.run(t, "", false, false, "trust", "remove", kbCLIPeer); res.Code != 0 {
			t.Fatalf("remove exit %d: %s", res.Code, res.Stderr)
		}
		res := add(t, bus, fp, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s %s", res.Code, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["outcome"] != "key_change" || m["previous_fingerprint"] != otherFP || m["fingerprint"] != fp || m["removed_before"] != true {
			t.Fatalf("result %v, want key_change from %s", m, otherFP)
		}
		assertPinned(t, bus, msgPub)

		retry := add(t, bus, fp, "--json")
		if m := trustDecode(t, retry.Stdout); retry.Code != 0 || m["outcome"] != "already_pinned" || m["previous_fingerprint"] != otherFP || m["removed_before"] != true {
			t.Fatalf("retry exit %d result %v; a retried key change must still report the previous fingerprint", retry.Code, m)
		}
		human := add(t, bus, fp)
		if !strings.Contains(human.Stdout, "KEY CHANGE") || !strings.Contains(human.Stdout, otherFP) || !strings.Contains(human.Stdout, fp) {
			t.Fatalf("human output must show KEY CHANGE with both fingerprints:\n%s", human.Stdout)
		}
	})

	t.Run("key_change human output on the first pin", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if err := ringOf(bus).Trust(kbCLIPeer, otherPub); err != nil {
			t.Fatalf("Trust: %v", err)
		}
		_ = bus.run(t, "", false, false, "trust", "remove", kbCLIPeer)
		human := add(t, bus, fp)
		if human.Code != 0 || !strings.Contains(human.Stdout, "KEY CHANGE") || !strings.Contains(human.Stdout, "previous fingerprint "+otherFP) ||
			!strings.Contains(human.Stdout, "new fingerprint      "+fp) {
			t.Fatalf("exit %d, human output:\n%s", human.Code, human.Stdout)
		}
	})

	t.Run("the removed key pinned again is reinstated", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if err := ringOf(bus).Trust(kbCLIPeer, msgPub); err != nil {
			t.Fatalf("Trust: %v", err)
		}
		_ = bus.run(t, "", false, false, "trust", "remove", kbCLIPeer)
		res := add(t, bus, fp, "--json")
		if m := trustDecode(t, res.Stdout); res.Code != 0 || m["outcome"] != "reinstated" || m["previous_fingerprint"] != fp {
			t.Fatalf("exit %d result %v, want reinstated", res.Code, m)
		}
	})

	t.Run("a bundle with a bad signature is refused with exit 15, nothing pinned", func(t *testing.T) {
		_, rogue := kbCLIKey(t)
		bus := kbCLIBus(t, busB64, rogue, msgPub)
		res := add(t, bus, fp, "--json")
		if res.Code != client.ExitKeyBundleInvalid {
			t.Fatalf("exit %d, want %d; %s", res.Code, client.ExitKeyBundleInvalid, res.Stdout)
		}
		assertNothingPinned(t, bus)
	})

	t.Run("an identity with no bus signing key is refused with exit 3 and sends nothing", func(t *testing.T) {
		bus := kbCLIBus(t, "", busPriv, msgPub)
		res := add(t, bus, fp, "--json")
		if res.Code != client.ExitConfig {
			t.Fatalf("exit %d, want 3; %s", res.Code, res.Stdout)
		}
		if n := len(bus.calls(keyBundleRoute)); n != 0 {
			t.Fatalf("%d requests sent", n)
		}
		assertNothingPinned(t, bus)
	})

	t.Run("trust show of an unpinned id reports the bus-served fingerprint and pins nothing", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := bus.run(t, "", false, false, "trust", "show", kbCLIPeer, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d; %s %s", res.Code, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		if m["pinned"] != false || m["bus_fingerprint"] != fp || m["bus_fingerprint_error"] != "" {
			t.Fatalf("result %v, want bus_fingerprint %s", m, fp)
		}
		assertNothingPinned(t, bus)

		_, rogue := kbCLIKey(t)
		bad := kbCLIBus(t, busB64, rogue, msgPub)
		res = bad.run(t, "", false, false, "trust", "show", kbCLIPeer, "--json")
		if res.Code != client.ExitEmpty {
			t.Fatalf("unverifiable bundle: exit %d, want 8; %s", res.Code, res.Stdout)
		}
		if strings.Contains(res.Stdout, fp) {
			t.Fatalf("an unverified fingerprint was shown: %s", res.Stdout)
		}
	})
}
