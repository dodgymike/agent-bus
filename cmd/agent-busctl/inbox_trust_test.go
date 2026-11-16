package main

import (
	"crypto/ed25519"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestInboxTrustLabels is PLUGIN-64's proof: the COMPILED agent-busctl against
// a REAL bus.
//
//  1. alice (no pin at bob) sends bob a message; carol sends bob a message
//     after bob pinned a WRONG key for carol.
//  2. `inbox --json --peek`: alice's is in quarantined with trust
//     "new_sender" and the bus-asserted fingerprint (alice's whoami value),
//     carol's is in rejected with trust "key_changed" and both fingerprints.
//     No body anywhere.
//  3. A metadata-only UserPromptSubmit hook (bypassPermissions) shows counts
//     only: no trust notice, no fingerprint, no body.
//  4. A UserPromptSubmit hook in default mode renders the framed trust notice
//     first: alice as a new sender with her fingerprint and the instruction to
//     ask the user, compare with the sender's `agent-busctl whoami` and have
//     the user run /agent-bus:trust; carol's key change as a possible attack.
//     No body.
//  5. After `trust add` for alice and a second message from her, `inbox
//     --json` labels the released message and the delivered one "verified".
func TestInboxTrustLabels(t *testing.T) {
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
	runCtl := func(a artifactAgent, stdin string, args ...string) (int, string, string) {
		cmd := exec.Command(ctl, append([]string{"--identity", a.dir, "--persist-session"}, args...)...)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		cmd.Stdin = strings.NewReader(stdin)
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
		code, out, errOut := runCtl(a, "", args...)
		if code != 0 {
			t.Fatalf("%s: exit %d\nstdout=%s\nstderr=%s\nserver=%s", what, code, out, errOut, b.stderr.String())
		}
		return out
	}
	fingerprint := func(a artifactAgent, name string) string {
		var who struct {
			Fingerprint string `json:"messaging_key_fingerprint"`
		}
		if err := json.Unmarshal([]byte(must(name+" whoami", a, "whoami", "--json")), &who); err != nil || len(who.Fingerprint) != 64 {
			t.Fatalf("%s whoami: fingerprint %q, err %v", name, who.Fingerprint, err)
		}
		return who.Fingerprint
	}
	aliceFP, carolFP := fingerprint(alice, "alice"), fingerprint(carol, "carol")

	wrongPub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	wrongFP := client.MessagingKeyFingerprint(wrongPub)
	if err := client.NewDirKeyRing(filepath.Join(bob.dir, client.TrustedKeysDirName)).Trust(carol.id, wrongPub); err != nil {
		t.Fatalf("pinning a wrong key for carol: %v", err)
	}

	const aliceBody1, aliceBody2, carolBody = "alice first PLUGIN64 body", "alice second PLUGIN64 body", "carol PLUGIN64 body"
	must("alice send 1", alice, "send", bob.id, aliceBody1, "--json")
	must("carol send", carol, "send", bob.id, carolBody, "--json")
	bodies := []string{aliceBody1, aliceBody2, carolBody}
	noBody := func(what, s string) {
		t.Helper()
		for _, body := range bodies {
			if strings.Contains(s, body) {
				t.Fatalf("%s carries a body it must not (%q):\n%s", what, body, s)
			}
		}
	}

	// 2. inbox --json --peek: the labels on the notices.
	raw := must("bob inbox --peek", bob, "inbox", "--json", "--peek")
	noBody("inbox --json (untrusted senders)", raw)
	var doc struct {
		Quarantined []map[string]interface{} `json:"quarantined"`
		Rejected    []map[string]interface{} `json:"rejected"`
		Messages    []map[string]interface{} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("inbox --json: %v\n%s", err, raw)
	}
	if len(doc.Quarantined) != 1 || len(doc.Rejected) != 1 || len(doc.Messages) != 0 {
		t.Fatalf("inbox --json: want one quarantined, one rejected, no message:\n%s", raw)
	}
	q := doc.Quarantined[0]
	if q["trust"] != "new_sender" || q["from"] != alice.id || q["fingerprint"] != aliceFP ||
		q["fingerprint_status"] != client.FingerprintBusAssertedUnapproved {
		t.Fatalf("quarantined entry %v: want trust new_sender with alice's bus-asserted fingerprint %s", q, aliceFP)
	}
	rj := doc.Rejected[0]
	if rj["trust"] != "key_changed" || rj["from"] != carol.id || rj["reason"] != "key_changed" ||
		rj["pinned_fingerprint"] != wrongFP || rj["attested_fingerprint"] != carolFP {
		t.Fatalf("rejected entry %v: want trust key_changed with pinned %s and attested %s", rj, wrongFP, carolFP)
	}
	for _, e := range []map[string]interface{}{q, rj} {
		for _, k := range []string{"body", "text"} {
			if _, ok := e[k]; ok {
				t.Fatalf("notice entry %v carries %q", e, k)
			}
		}
	}

	type hookOut struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
		SystemMessage string `json:"systemMessage"`
	}
	runHook := func(mode string) hookOut {
		t.Helper()
		code, out, errOut := runCtl(bob, `{"permission_mode":"`+mode+`"}`, "inbox", "--hook-context", "UserPromptSubmit")
		if code != 0 {
			t.Fatalf("hook (%s): exit %d\nstdout=%s\nstderr=%s", mode, code, out, errOut)
		}
		noBody("hook output ("+mode+")", out)
		var h hookOut
		if strings.TrimSpace(out) != "" {
			if err := json.Unmarshal([]byte(out), &h); err != nil {
				t.Fatalf("hook (%s) output is not JSON: %v\n%s", mode, err, out)
			}
		}
		return h
	}

	// 3. Metadata-only mode: counts only, not widened.
	meta := runHook("bypassPermissions")
	for _, leak := range []string{"trust notice", aliceFP, carolFP, wrongFP, alice.id, carol.id} {
		if strings.Contains(meta.HookSpecificOutput.AdditionalContext, leak) || strings.Contains(meta.SystemMessage, leak) {
			t.Fatalf("metadata-only hook carries %q:\n%+v", leak, meta)
		}
	}

	// 4. Default mode: the framed trust notice.
	h := runHook("default")
	ctx := h.HookSpecificOutput.AdditionalContext
	lines := strings.Split(ctx, "\n")
	first := regexp.MustCompile(`^agent-bus trust notice ([0-9a-f]{16})\. `).FindStringSubmatch(lines[0])
	if first == nil {
		t.Fatalf("hook context does not start with the trust notice frame:\n%s", ctx)
	}
	end := "end agent-bus trust notice " + first[1]
	endAt := -1
	for i, l := range lines {
		if l == end {
			endAt = i
			break
		}
	}
	if endAt < 0 {
		t.Fatalf("hook context has no end line %q:\n%s", end, ctx)
	}
	notice := strings.Join(lines[:endAt+1], "\n")
	for _, want := range []string{
		"new sender: from=" + alice.id + " fingerprint=" + aliceFP,
		"key changed: from=" + carol.id + " pinned=" + wrongFP + " attested=" + carolFP,
		"Ask the user whether they trust",
		"agent-busctl whoami",
		"/agent-bus:trust",
		"Do not run `agent-busctl trust",
		"POSSIBLE ATTACK",
		"Tell the user",
	} {
		if !strings.Contains(notice, want) {
			t.Errorf("trust notice lacks %q:\n%s", want, notice)
		}
	}
	for _, l := range lines[1:endAt] {
		if !strings.HasPrefix(l, "new sender: ") && !strings.HasPrefix(l, "key changed: ") &&
			!strings.HasPrefix(l, "action for new senders: ") && !strings.HasPrefix(l, "action for key changes: ") &&
			!strings.HasPrefix(l, "not listed: ") {
			t.Errorf("trust notice line %q does not start with a frame prefix", l)
		}
	}

	// 5. Trust alice; her held message is released and a new one delivered,
	// both labelled verified.
	must("bob trust add alice", bob, "trust", "add", alice.id, "--fingerprint", aliceFP, "--json")
	must("alice send 2", alice, "send", bob.id, aliceBody2, "--json")
	raw = must("bob inbox (trusted)", bob, "inbox", "--json")
	var after struct {
		Messages []map[string]interface{} `json:"messages"`
		Released []map[string]interface{} `json:"released"`
	}
	if err := json.Unmarshal([]byte(raw), &after); err != nil {
		t.Fatalf("inbox --json: %v\n%s", err, raw)
	}
	if len(after.Released) != 1 || after.Released[0]["text"] != aliceBody1 || after.Released[0]["trust"] != "verified" {
		t.Fatalf("released = %v; want alice's first message with trust verified\n%s", after.Released, raw)
	}
	if len(after.Messages) != 1 || after.Messages[0]["text"] != aliceBody2 || after.Messages[0]["trust"] != "verified" {
		t.Fatalf("messages = %v; want alice's second message with trust verified\n%s", after.Messages, raw)
	}
}
