package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestInboxReleaseCompiledCLI is PLUGIN-58's invariant-7 exercise: the
// COMPILED agent-busctl against a REAL bus.
//
//  1. alice sends bob two messages while bob has no pin for her: `inbox
//     --json` reports both as quarantined, with no body.
//  2. bob runs `trust add` with alice's fingerprint.
//  3. A metadata-only UserPromptSubmit hook (bypassPermissions) releases
//     nothing and puts no body in context.
//  4. `inbox --json --limit 1` releases the older one, labelled, and reports
//     one release pending.
//  5. A UserPromptSubmit hook in default mode releases the other into the
//     framed context.
//  6. `inbox` then has nothing: exit 8, and neither body is printed again.
func TestInboxReleaseCompiledCLI(t *testing.T) {
	b := startArtifactBus(t, 2)
	alice := b.enrol(t, 0, "alice")
	bob := b.enrol(t, 1, "bob")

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

	const body1, body2 = "first held message PLUGIN58", "second held message PLUGIN58"
	must("alice send 1", alice, "send", bob.id, body1, "--json")
	must("alice send 2", alice, "send", bob.id, body2, "--json")

	type inboxOut struct {
		Messages []json.RawMessage `json:"messages"`
		Released []struct {
			MessageID              string `json:"message_id"`
			From                   string `json:"from"`
			Text                   string `json:"text"`
			Signature              string `json:"signature"`
			ReleasedFromQuarantine bool   `json:"released_from_quarantine"`
			Verified               bool   `json:"verified"`
		} `json:"released"`
		Quarantined    []client.QuarantineNotice `json:"quarantined"`
		Rejected       []client.RejectedMessage  `json:"rejected"`
		ReleasePending int                       `json:"release_pending"`
	}
	raw := must("bob inbox (untrusted)", bob, "inbox", "--json")
	var in inboxOut
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatalf("inbox --json: %v\n%s", err, raw)
	}
	if len(in.Quarantined) != 2 || len(in.Messages) != 0 || len(in.Released) != 0 {
		t.Fatalf("before trust: %s; want two quarantined, nothing delivered", raw)
	}
	if strings.Contains(raw, body1) || strings.Contains(raw, body2) {
		t.Fatalf("a quarantined body reached inbox output:\n%s", raw)
	}

	var who struct {
		Fingerprint string `json:"messaging_key_fingerprint"`
	}
	if err := json.Unmarshal([]byte(must("alice whoami", alice, "whoami", "--json")), &who); err != nil || len(who.Fingerprint) != 64 {
		t.Fatalf("alice whoami: fingerprint %q, err %v", who.Fingerprint, err)
	}
	must("bob trust add alice", bob, "trust", "add", alice.id, "--fingerprint", who.Fingerprint, "--json")

	heldDir := filepath.Join(bob.dir, client.QuarantineDirName, alice.id)
	heldCount := func() int {
		ents, err := os.ReadDir(heldDir)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatalf("ReadDir %s: %v", heldDir, err)
		}
		return len(ents)
	}

	// Metadata-only hook: releases nothing.
	code, out, errOut := runCtl(bob, `{"permission_mode":"bypassPermissions"}`, "inbox", "--hook-context", "UserPromptSubmit")
	if code != 0 || strings.Contains(out, body1) || strings.Contains(out, body2) {
		t.Fatalf("metadata-only hook: exit %d\nstdout=%s\nstderr=%s; want no body", code, out, errOut)
	}
	if n := heldCount(); n != 2 {
		t.Fatalf("metadata-only hook changed the quarantine: %d files held, want 2", n)
	}

	raw = must("bob inbox --limit 1 (trusted)", bob, "inbox", "--json", "--limit", "1")
	in = inboxOut{}
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatalf("inbox --json: %v\n%s", err, raw)
	}
	if len(in.Released) != 1 || in.Released[0].Text != body1 || in.Released[0].From != alice.id ||
		!in.Released[0].ReleasedFromQuarantine || !in.Released[0].Verified || in.Released[0].Signature == "" {
		t.Fatalf("released = %+v; want alice's first message, labelled\n%s", in.Released, raw)
	}
	if in.ReleasePending != 1 || len(in.Rejected) != 0 {
		t.Fatalf("release_pending %d rejected %+v; want 1 and none\n%s", in.ReleasePending, in.Rejected, raw)
	}

	// Default-mode hook: releases the second one into the framed context.
	code, out, errOut = runCtl(bob, `{"permission_mode":"default"}`, "inbox", "--hook-context", "UserPromptSubmit")
	if code != 0 {
		t.Fatalf("hook: exit %d\nstderr=%s", code, errOut)
	}
	var hook struct {
		HookSpecificOutput struct {
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
		SystemMessage string `json:"systemMessage"`
	}
	if err := json.Unmarshal([]byte(out), &hook); err != nil {
		t.Fatalf("hook output is not JSON: %v\n%s\nstderr=%s", err, out, errOut)
	}
	ctx := hook.HookSpecificOutput.AdditionalContext
	if !strings.Contains(ctx, body2) || strings.Contains(ctx, body1) {
		t.Fatalf("hook context = %q; want the second body only", ctx)
	}
	if !strings.Contains(hook.SystemMessage, "released from quarantine") {
		t.Fatalf("hook systemMessage = %q; want the release counted", hook.SystemMessage)
	}
	if n := heldCount(); n != 0 {
		t.Fatalf("%d files still held after both releases", n)
	}

	code, out, errOut = runCtl(bob, "", "inbox", "--json")
	if code != 8 || strings.Contains(out, body1) || strings.Contains(out, body2) {
		t.Fatalf("re-read: exit %d\nstdout=%s\nstderr=%s; want exit 8 and no body", code, out, errOut)
	}
}
