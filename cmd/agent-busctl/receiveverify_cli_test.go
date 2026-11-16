package main

import (
	"bufio"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestReceiveVerificationCompiledCLI is SIGN-9's invariant-7 exercise: the
// COMPILED agent-busctl against a REAL bus, the way an agent shells out.
//
//  1. alice and carol each send bob a message.
//  2. bob pins alice with `trust add --fingerprint`, taking the fingerprint
//     from alice's own `whoami --json` (the out-of-band channel in this test).
//  3. `inbox --json`: alice's message is delivered; carol's (no pin) is in
//     "quarantined" with no body, and its body is on disk in bob's quarantine.
//  4. `watch --json --replay`: alice's message record plus a "quarantined"
//     notice record for carol, which has no body.
//  5. A WRONG key is pinned for carol (as a stale pin would be) and carol
//     sends again: `inbox --json` reports it under "rejected", and its body is
//     nowhere in the output. Since PLUGIN-60 the reason is key_changed: the
//     bus attests carol's real key, which differs from the pin. Both
//     fingerprints are in the record, the pin is unchanged, and the watch
//     stderr says KEY CHANGED.
//
// PLUGIN-60 also checks steps 3 and 4: carol's quarantine notice carries her
// bus-attested fingerprint (equal to her own `whoami` fingerprint here),
// labelled bus_asserted_unapproved, in `inbox --json` and on the watch stream.
func TestReceiveVerificationCompiledCLI(t *testing.T) {
	b := startArtifactBus(t, 3)
	alice := b.enrol(t, 0, "alice")
	bob := b.enrol(t, 1, "bob")
	carol := b.enrol(t, 2, "carol")

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	ctl := filepath.Join(t.TempDir(), "agent-busctl-test")
	build := exec.Command("go", "build", "-o", ctl, "./cmd/agent-busctl")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building ./cmd/agent-busctl: %v\n%s", err, out)
	}
	runCtl := func(a artifactAgent, args ...string) (int, string, string) {
		cmd := exec.Command(ctl, append([]string{"--identity", a.dir, "--persist-session"}, args...)...)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("running agent-busctl: %v", err)
		}
		return code, stdout.String(), stderr.String()
	}
	must := func(what string, a artifactAgent, args ...string) string {
		code, out, errOut := runCtl(a, args...)
		if code != 0 {
			t.Fatalf("%s: exit %d\nstdout=%s\nstderr=%s\nserver=%s", what, code, out, errOut, b.stderr.String())
		}
		return out
	}

	const aliceBody, carolBody, carolBody2 = "hello from alice SIGN9", "carol, unpinned SIGN9", "carol under a wrong pin SIGN9"
	must("alice send", alice, "send", bob.id, aliceBody, "--json")
	must("carol send", carol, "send", bob.id, carolBody, "--json")

	var who struct {
		Fingerprint string `json:"messaging_key_fingerprint"`
	}
	if err := json.Unmarshal([]byte(must("alice whoami", alice, "whoami", "--json")), &who); err != nil || len(who.Fingerprint) != 64 {
		t.Fatalf("alice whoami: fingerprint %q, err %v", who.Fingerprint, err)
	}
	must("bob trust add alice", bob, "trust", "add", alice.id, "--fingerprint", who.Fingerprint, "--json")

	type inboxOut struct {
		Messages []struct {
			MessageID string `json:"message_id"`
			From      string `json:"from"`
			Text      string `json:"text"`
		} `json:"messages"`
		Rejected    []client.RejectedMessage  `json:"rejected"`
		Quarantined []client.QuarantineNotice `json:"quarantined"`
	}
	raw := must("bob inbox", bob, "inbox", "--json", "--peek")
	var in inboxOut
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatalf("inbox --json: %v\n%s", err, raw)
	}
	if len(in.Messages) != 1 || in.Messages[0].From != alice.id || in.Messages[0].Text != aliceBody {
		t.Fatalf("inbox delivered %+v; want exactly alice's verified message\n%s", in.Messages, raw)
	}
	if len(in.Quarantined) != 1 || in.Quarantined[0].From != carol.id || in.Quarantined[0].Size != len(carolBody) || len(in.Rejected) != 0 {
		t.Fatalf("inbox quarantined %+v, rejected %+v; want carol's message quarantined\n%s", in.Quarantined, in.Rejected, raw)
	}
	if strings.Contains(raw, carolBody) {
		t.Fatalf("carol's quarantined body reached inbox output:\n%s", raw)
	}
	var carolWho struct {
		Fingerprint string `json:"messaging_key_fingerprint"`
	}
	if err := json.Unmarshal([]byte(must("carol whoami", carol, "whoami", "--json")), &carolWho); err != nil || len(carolWho.Fingerprint) != 64 {
		t.Fatalf("carol whoami: fingerprint %q, err %v", carolWho.Fingerprint, err)
	}
	if q := in.Quarantined[0]; q.Fingerprint != carolWho.Fingerprint || q.FingerprintStatus != client.FingerprintBusAssertedUnapproved || q.FingerprintError != "" {
		t.Fatalf("quarantine notice %+v: want carol's bus-attested fingerprint %s labelled %q", q, carolWho.Fingerprint, client.FingerprintBusAssertedUnapproved)
	}
	held, err := os.ReadFile(filepath.Join(bob.dir, client.QuarantineDirName, carol.id, in.Quarantined[0].MessageID+".json"))
	if err != nil {
		t.Fatalf("carol's body is not in bob's quarantine: %v", err)
	}
	var doc struct {
		Body []byte `json:"body"`
	}
	if err := json.Unmarshal(held, &doc); err != nil || string(doc.Body) != carolBody {
		t.Fatalf("quarantine file body = %q (err %v), want carol's body", doc.Body, err)
	}

	// watch --json: one message record, one notice record.
	code, out, errOut := runCtl(bob, "watch", "--json", "--replay", "--no-cursor", "--for", "4s")
	if code != 0 {
		t.Fatalf("watch: exit %d\nstdout=%s\nstderr=%s", code, out, errOut)
	}
	var sawMessage, sawNotice bool
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		var rec map[string]interface{}
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatalf("watch line is not JSON: %q", sc.Text())
		}
		if n, ok := rec["notice"]; ok {
			if n != "quarantined" || rec["from"] != carol.id {
				t.Fatalf("unexpected notice record %v", rec)
			}
			if rec["fingerprint"] != carolWho.Fingerprint || rec["fingerprint_status"] != client.FingerprintBusAssertedUnapproved {
				t.Fatalf("notice record %v: want carol's bus-asserted fingerprint", rec)
			}
			if _, hasBody := rec["body"]; hasBody {
				t.Fatalf("a notice record carries a body: %v", rec)
			}
			sawNotice = true
			continue
		}
		if rec["from"] != alice.id || rec["text"] != aliceBody {
			t.Fatalf("watch delivered %v; want only alice's message", rec)
		}
		sawMessage = true
	}
	if !sawMessage || !sawNotice {
		t.Fatalf("watch: message %v, notice %v; want both\nstdout=%s\nstderr=%s", sawMessage, sawNotice, out, errOut)
	}
	if !strings.Contains(errOut, "QUARANTINED message") {
		t.Fatalf("watch did not report the quarantine on stderr:\n%s", errOut)
	}
	if strings.Contains(out, carolBody) || strings.Contains(errOut, carolBody) {
		t.Fatalf("carol's quarantined body reached watch output")
	}

	// A wrong pin for carol: her next message is REJECTED, not delivered.
	wrongPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.NewDirKeyRing(filepath.Join(bob.dir, client.TrustedKeysDirName)).Trust(carol.id, wrongPub); err != nil {
		t.Fatalf("pinning a wrong key for carol: %v", err)
	}
	must("carol send 2", carol, "send", bob.id, carolBody2, "--json")
	raw = must("bob inbox 2", bob, "inbox", "--json")
	in = inboxOut{}
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatalf("inbox --json: %v\n%s", err, raw)
	}
	var rejectedCarol int
	for _, r := range in.Rejected {
		if r.From == carol.id && r.Reason == client.RejectedKeyChanged &&
			r.PinnedFingerprint == client.MessagingKeyFingerprint(wrongPub) && r.AttestedFingerprint == carolWho.Fingerprint {
			rejectedCarol++
		}
	}
	// Both of carol's messages are now from a PINNED sender and fail against
	// the wrong key (the first was only quarantined while nothing was pinned),
	// and the bus attests carol's real key: key_changed (PLUGIN-60).
	if rejectedCarol != 2 || len(in.Quarantined) != 0 {
		t.Fatalf("inbox rejected %+v, quarantined %+v; want both of carol's messages rejected as %q with both fingerprints\n%s",
			in.Rejected, in.Quarantined, client.RejectedKeyChanged, raw)
	}
	// Never re-pinned.
	if pin, err := client.NewDirKeyRing(filepath.Join(bob.dir, client.TrustedKeysDirName)).MessagingKey(carol.id); err != nil || !pin.Equal(wrongPub) {
		t.Fatalf("carol's pin after key_changed = %x, %v; want the pinned key unchanged", pin, err)
	}
	// stderr says KEY CHANGED with the attested fingerprint. The cursor
	// moved, so replay with watch.
	code, out, errOut = runCtl(bob, "watch", "--replay", "--no-cursor", "--for", "4s")
	if code != 0 {
		t.Fatalf("watch (human): exit %d\nstdout=%s\nstderr=%s", code, out, errOut)
	}
	if !strings.Contains(errOut, "KEY CHANGED for "+carol.id) || !strings.Contains(errOut, carolWho.Fingerprint) {
		t.Fatalf("watch stderr does not report the key change:\n%s", errOut)
	}
	if strings.Contains(out, carolBody2) || strings.Contains(errOut, carolBody2) {
		t.Fatalf("carol's rejected body reached watch output")
	}
	for _, m := range in.Messages {
		if m.From == carol.id {
			t.Fatalf("a message from carol was delivered under a wrong pin: %+v", m)
		}
	}
	if strings.Contains(raw, carolBody2) {
		t.Fatalf("carol's rejected body reached inbox output:\n%s", raw)
	}
}
