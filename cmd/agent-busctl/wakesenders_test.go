package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-44: `agent-busctl wake-senders list|add|remove`, the CLI half of the
// PLUGIN-25 wake sender allowlist.

func wakeRun(t *testing.T, args ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, &stdout, &stderr, emptyEnv)
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

func wakeJSON(t *testing.T, res cliResult) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(res.Stdout), &m); err != nil {
		t.Fatalf("stdout is not one JSON object: %v (%q)", err, res.Stdout)
	}
	return m
}

func wakeSenders(m map[string]interface{}) []string {
	var out []string
	for _, v := range m["senders"].([]interface{}) {
		out = append(out, v.(string))
	}
	return out
}

func TestSenderPolicyCLIListAddRemove(t *testing.T) {
	dir := t.TempDir()
	cmd := func(rest ...string) cliResult {
		return wakeRun(t, append([]string{"--identity", dir}, rest...)...)
	}

	pinStubSender(t, dir, "bus1.zed")
	pinStubSender(t, dir, "bus1.alice")

	// Default: empty list, exit 0, senders is [] not null.
	res := cmd("wake-senders", "list", "--json")
	if res.Code != client.ExitOK {
		t.Fatalf("list exit = %d; %q %q", res.Code, res.Stdout, res.Stderr)
	}
	m := wakeJSON(t, res)
	if s, ok := m["senders"].([]interface{}); !ok || len(s) != 0 {
		t.Fatalf("senders = %#v, want []", m["senders"])
	}

	res = cmd("wake-senders", "add", "bus1.zed", "--json")
	if res.Code != 0 {
		t.Fatalf("add exit = %d; %q %q", res.Code, res.Stdout, res.Stderr)
	}
	m = wakeJSON(t, res)
	if m["changed"] != true || m["action"] != "add" {
		t.Fatalf("add result = %v", m)
	}
	cmd("wake-senders", "add", "bus1.alice")

	// Re-adding is a clean no-op.
	res = cmd("wake-senders", "add", "bus1.alice", "--json")
	if res.Code != 0 || wakeJSON(t, res)["changed"] != false {
		t.Fatalf("re-add: code=%d %q", res.Code, res.Stdout)
	}

	res = cmd("wake-senders", "list", "--json")
	got := wakeSenders(wakeJSON(t, res))
	if strings.Join(got, ",") != "bus1.alice,bus1.zed" {
		t.Fatalf("list = %v", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "sender-policy.json")); err != nil {
		t.Fatalf("policy file not written: %v", err)
	}

	res = cmd("wake-senders", "remove", "bus1.zed", "--json")
	if res.Code != 0 || wakeJSON(t, res)["changed"] != true {
		t.Fatalf("remove: code=%d %q", res.Code, res.Stdout)
	}
	// Removing an absent sender is a clean no-op.
	res = cmd("wake-senders", "remove", "bus1.zed", "--json")
	if res.Code != 0 || wakeJSON(t, res)["changed"] != false {
		t.Fatalf("re-remove: code=%d %q", res.Code, res.Stdout)
	}

	res = cmd("wake-senders", "list")
	if !strings.Contains(res.Stdout, "bus1.alice") || strings.Contains(res.Stdout, "bus1.zed") {
		t.Fatalf("human list = %q", res.Stdout)
	}
}

func TestSenderPolicyCLIRefusesUnqualified(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"alice", " bus1.alice", "bus1.alice\n", "bus1.", ".alice", ""} {
		for _, action := range []string{"add", "remove"} {
			res := wakeRun(t, "--identity", dir, "wake-senders", action, id, "--json")
			if res.Code != client.ExitUsage {
				t.Errorf("%s %q: exit = %d, want 2; %q", action, id, res.Code, res.Stdout)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "sender-policy.json")); err == nil {
		t.Fatalf("a refused id created a policy file")
	}
	// Argument count and unknown action.
	for _, args := range [][]string{
		{"wake-senders"}, {"wake-senders", "add"}, {"wake-senders", "list", "x"},
		{"wake-senders", "add", "a.b", "c.d"}, {"wake-senders", "frob"},
	} {
		res := wakeRun(t, append([]string{"--identity", dir}, args...)...)
		if res.Code != client.ExitUsage {
			t.Errorf("%v: exit = %d, want 2", args, res.Code)
		}
	}
}

func TestSenderPolicyCLIDamagedFileIsConfigError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sender-policy.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, action := range [][]string{{"list"}, {"add", "bus1.alice"}} {
		res := wakeRun(t, append([]string{"--identity", dir, "wake-senders"}, action...)...)
		if res.Code != client.ExitConfig {
			t.Errorf("%v: exit = %d, want 3; %q %q", action, res.Code, res.Stdout, res.Stderr)
		}
	}
	b, _ := os.ReadFile(filepath.Join(dir, "sender-policy.json"))
	if string(b) != "{not json" {
		t.Fatalf("damaged file was overwritten: %q", b)
	}
}

func TestSenderPolicyCLIProjectScope(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	proj := t.TempDir()
	want, err := client.ProjectScopeDir(proj)
	if err != nil {
		t.Fatal(err)
	}
	pinStubSender(t, want, "bus1.alice")
	res := wakeRun(t, "--project-scope", proj, "wake-senders", "add", "bus1.alice", "--json")
	if res.Code != 0 {
		t.Fatalf("add: %d %q %q", res.Code, res.Stdout, res.Stderr)
	}
	if got, _ := wakeJSON(t, res)["store_dir"].(string); got != want {
		t.Fatalf("store_dir = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(want, "sender-policy.json")); err != nil {
		t.Fatalf("not written in the project store: %v", err)
	}
	// A different store does not see it.
	res = wakeRun(t, "--identity", t.TempDir(), "wake-senders", "list", "--json")
	if s := wakeSenders(wakeJSON(t, res)); len(s) != 0 {
		t.Fatalf("other store sees %v", s)
	}
}

func TestSenderPolicyCLIOutputIsTerminalSafe(t *testing.T) {
	dir := t.TempDir()
	// A damaged file holding an escape sequence must not reach the terminal
	// raw, in the error or anywhere else.
	bad := "{\"allowed\":[\"bus1.\\u001b[31mred\"]}"
	if err := os.WriteFile(filepath.Join(dir, "sender-policy.json"), []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	res := wakeRun(t, "--identity", dir, "wake-senders", "list")
	if strings.ContainsRune(res.Stdout+res.Stderr, 0x1b) {
		t.Fatalf("raw ESC reached the terminal: %q %q", res.Stdout, res.Stderr)
	}
	if res.Code == client.ExitOK {
		t.Fatalf("damaged list exited 0")
	}
}

// PLUGIN-70: add is refused without a pinned key (exit 3, remedy names
// `trust add` and /agent-bus:trust); an entry records the pinned key's
// fingerprint; a changed pin shows in list and is rebound by a re-add; an
// older entry with no fingerprint is listed as needs-re-add.
func TestSenderPolicyCLIKeyedToPin(t *testing.T) {
	dir := t.TempDir()
	const id = "bus-x.alice-1"
	cmd := func(rest ...string) cliResult {
		return wakeRun(t, append([]string{"--identity", dir}, rest...)...)
	}

	res := cmd("wake-senders", "add", id, "--json")
	if res.Code != client.ExitConfig {
		t.Fatalf("add without a pin: exit %d, want 3; %q %q", res.Code, res.Stdout, res.Stderr)
	}
	if !strings.Contains(res.Stdout+res.Stderr, "trust add") || !strings.Contains(res.Stdout+res.Stderr, "/agent-bus:trust") {
		t.Fatalf("refusal does not name the remedy: %q %q", res.Stdout, res.Stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "sender-policy.json")); !os.IsNotExist(err) {
		t.Fatalf("a refused add wrote the policy file: %v", err)
	}

	pinStubSender(t, dir, id)
	pub, _ := stubSenderKey(id)
	fp := client.MessagingKeyFingerprint(pub)
	m := wakeJSON(t, cmd("wake-senders", "add", id, "--json"))
	if m["outcome"] != "added" || m["fingerprint"] != fp || m["changed"] != true {
		t.Fatalf("add = %v", m)
	}
	entries := m["entries"].([]interface{})
	e := entries[0].(map[string]interface{})
	if len(entries) != 1 || e["id"] != id || e["fingerprint"] != fp || e["state"] != "keyed" {
		t.Fatalf("entries = %v", entries)
	}

	// Replace the pin with another key: list reports the mismatch, and
	// senders still names the keyed entry, which does not wake.
	ring := client.NewDirKeyRing(filepath.Join(dir, client.TrustedKeysDirName))
	if _, _, err := ring.Remove(id); err != nil {
		t.Fatal(err)
	}
	other, _ := stubSenderKey("some-other.key-1")
	if _, err := ring.PinIfAbsent(id, other); err != nil {
		t.Fatal(err)
	}
	m = wakeJSON(t, cmd("wake-senders", "list", "--json"))
	e = m["entries"].([]interface{})[0].(map[string]interface{})
	if e["state"] != "pin-mismatch" || e["pinned_fingerprint"] != client.MessagingKeyFingerprint(other) {
		t.Fatalf("list after pin change = %v", e)
	}
	if h := cmd("wake-senders", "list"); !strings.Contains(h.Stdout, "PIN CHANGED") {
		t.Fatalf("human list does not show the change: %q", h.Stdout)
	}
	m = wakeJSON(t, cmd("wake-senders", "add", id, "--json"))
	if m["outcome"] != "rebound" || m["previous_fingerprint"] != fp || m["fingerprint"] != client.MessagingKeyFingerprint(other) {
		t.Fatalf("re-add after pin change = %v", m)
	}

	// An older file: listed, not counted as a sender, needs a re-add.
	if err := os.WriteFile(filepath.Join(dir, "sender-policy.json"), []byte(`{"allowed":["bus-x.bob-2"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m = wakeJSON(t, cmd("wake-senders", "list", "--json"))
	if m["count"] != float64(0) || m["needs_re_add"] != float64(1) {
		t.Fatalf("older file list = %v", m)
	}
	if h := cmd("wake-senders", "list"); !strings.Contains(h.Stdout, "NO KEY") {
		t.Fatalf("human list does not flag the older entry: %q", h.Stdout)
	}
}

// PLUGIN-70 through watch --signal: a message that Read verified under the
// key pinned NOW does not wake when that key is not the one the entry was
// added for, nor when the entry is an older one with no key. Each is
// reported on stderr; stdout stays empty.
func TestWatchSignalWakeKeyedToEntryPin(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"pin changed since add": func(t *testing.T, dir string) {
			ring := client.NewDirKeyRing(filepath.Join(dir, client.TrustedKeysDirName))
			other, _ := stubSenderKey("some-other.key-1")
			if _, err := ring.PinIfAbsent(sigAllowed, other); err != nil {
				t.Fatal(err)
			}
			if _, _, err := openSigStore(t, dir).AddAllowedSender(sigAllowed); err != nil {
				t.Fatal(err)
			}
			if _, _, err := ring.Remove(sigAllowed); err != nil {
				t.Fatal(err)
			}
			pinStubSender(t, dir, sigAllowed)
		},
		"older entry with no key": func(t *testing.T, dir string) {
			pinStubSender(t, dir, sigAllowed)
			if err := os.WriteFile(filepath.Join(dir, "sender-policy.json"), []byte(`{"allowed":["`+sigAllowed+`"]}`), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			bus := signalBus(t, []client.Message{sigMessage(1, sigAllowed)})
			seedSignalStore(t, bus.Dir, false)
			setup(t, bus.Dir)
			res := bus.run(t, "", false, false, "watch", "--signal", "--for", "2s", "--poll-timeout", "5s")
			if res.Code != client.ExitOK {
				t.Fatalf("exit = %d; stdout=%q stderr=%q", res.Code, res.Stdout, res.Stderr)
			}
			if res.Stdout != "" {
				t.Fatalf("woke: stdout=%q", res.Stdout)
			}
			if !strings.Contains(res.Stderr, "not waking for "+sigAllowed) {
				t.Fatalf("no stderr note for the refused wake: %q", res.Stderr)
			}
		})
	}
}

// PLUGIN-70-FU-WAKE-SENDERS-FLAG-ORDER: like `trust`, `wake-senders` refuses
// any flag between `wake-senders` and its action (exit 2, before any read or
// write), so the store guard's text match on the action cannot be bypassed.
func TestWakeSendersRefusesFlagsBeforeAction(t *testing.T) {
	dir := t.TempDir()
	pinStubSender(t, dir, "bus1.alice")
	refused := [][]string{
		{"--json", "list"},
		{"--json", "add", "bus1.alice"},
		{"--json", "remove", "bus1.alice"},
		{"--identity", dir, "add", "bus1.alice"},
		{"--identity=" + dir, "add", "bus1.alice"},
		{"--project-scope", "/some dir", "add", "bus1.alice"},
		{"-json", "--identity", dir, "remove", "bus1.alice"},
		{"--", "add", "bus1.alice"},
	}
	for _, rest := range refused {
		res := wakeRun(t, append([]string{"--identity", dir, "wake-senders"}, rest...)...)
		if res.Code != client.ExitUsage {
			t.Errorf("%v: exit = %d, want 2; %q %q", rest, res.Code, res.Stdout, res.Stderr)
		}
		if !strings.Contains(res.Stderr, "must come directly after `wake-senders`") && !strings.Contains(res.Stdout, "must come directly after `wake-senders`") {
			t.Errorf("%v: not refused for flag order: %q %q", rest, res.Stdout, res.Stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "sender-policy.json")); err == nil {
		t.Fatalf("a refused command wrote a policy file")
	}
	// Flags after the action or the id still work; global flags before the
	// subcommand name still work; --help is unaffected.
	for _, args := range [][]string{
		{"--identity", dir, "wake-senders", "list", "--json"},
		{"--identity", dir, "wake-senders", "add", "bus1.alice", "--json"},
		{"--identity", dir, "wake-senders", "add", "--json", "bus1.alice"},
		{"--json", "--identity", dir, "wake-senders", "list"},
		{"--identity", dir, "wake-senders", "--help"},
	} {
		if res := wakeRun(t, args...); res.Code != client.ExitOK {
			t.Errorf("%v: exit = %d, want 0; %q %q", args, res.Code, res.Stdout, res.Stderr)
		}
	}
}
