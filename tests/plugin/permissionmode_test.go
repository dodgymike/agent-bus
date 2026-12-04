package plugin

// PLUGIN-74 — the UserPromptSubmit hook in sessions without permission prompts.
//
// User decision 2026-11-16, "Auto-detect, metadata only": when Claude Code's
// hook input reports permission_mode "bypassPermissions" or "dontAsk", the
// UserPromptSubmit hook delivers the count and the sender ids only, never a
// message body, and the cursor does not move. A missing, unknown or
// unparseable permission_mode is treated the same way (fail safe). The
// default fixture (permission_mode "default") still gets the full framed
// delivery.
//
// The hooks run through the PLUGIN-18 harness against a real bus; the bus is
// reached only through the compiled binaries. The stdin variants are the
// fixtures stdin-UserPromptSubmit-<mode>.json.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// promptWithFixture runs the sole UserPromptSubmit hook with the named
// fixture (variables substituted) on stdin, or with raw as given when fixture
// is "".
func promptWithFixture(t *testing.T, h *hookHarness, fixture, raw string) hookResult {
	t.Helper()
	stdin := raw
	if fixture != "" {
		b, err := os.ReadFile(filepath.Join(h.Root, "tests/plugin/fixtures", fixture))
		if err != nil {
			t.Fatalf("fixture %s: %v", fixture, err)
		}
		stdin = h.substitute(fixture, string(b))
		if !json.Valid([]byte(stdin)) {
			t.Fatalf("%s is not valid JSON after substitution:\n%s", fixture, stdin)
		}
	}
	argv, timeout := promptArgv(t, h)
	run, err := e2eRunHook(h, argv, timeout, stdin, nil)
	if err != nil {
		t.Fatalf("UserPromptSubmit (%s): %v\nstderr:\n%s", fixture, err, run.Stderr)
	}
	if run.Code != 0 {
		t.Fatalf("UserPromptSubmit (%s): exit %d, want 0\nstderr:\n%s", fixture, run.Code, run.Stderr)
	}
	return hookResult{Code: run.Code, Stdout: run.Stdout, Stderr: run.Stderr,
		Output: parseHookStdout(t, "UserPromptSubmit "+fixture, evPrompt, run.Stdout)}
}

// wantMetadataOnly asserts a delivery of the count and sender ids only: the
// shared wake line, no frame, no body anywhere in stdout or stderr.
func wantMetadataOnly(t *testing.T, what string, r hookResult, n int, senders string, bodies ...string) {
	t.Helper()
	if r.Output == nil || r.Output.HookSpecificOutput == nil {
		t.Fatalf("%s: no additionalContext; want the count and sender ids\nstdout: %q\nstderr:\n%s", what, r.Stdout, r.Stderr)
	}
	ctx := r.Output.HookSpecificOutput.AdditionalContext
	// No sender here is wake-allowlisted, so --wake-read cannot show them and
	// the line must not name it (PLUGIN-82).
	want := fmt.Sprintf("agent-bus: %d new message(s) from %s. A wake read does not show these: their senders are not on the wake allowlist or are not verified. Tell the user they are waiting; read them only if the user asks.", n, senders)
	if ctx != want {
		t.Fatalf("%s: additionalContext = %q, want %q", what, ctx, want)
	}
	if strings.Contains(r.Stdout, frameOpen) {
		t.Fatalf("%s: a framed delivery was written:\n%s", what, r.Stdout)
	}
	if !strings.Contains(r.Output.SystemMessage, "not delivered") {
		t.Fatalf("%s: systemMessage %q does not tell the user the bodies were not delivered", what, r.Output.SystemMessage)
	}
	for _, b := range bodies {
		if strings.Contains(r.Stdout, b) || strings.Contains(r.Stderr, b) {
			t.Fatalf("%s: a message body reached the hook output:\nstdout: %s\nstderr: %s", what, r.Stdout, r.Stderr)
		}
	}
}

func TestPluginE2EBypassPermissionsMetadataOnly(t *testing.T) {
	h := newHookHarness(t, 3)
	recv := h.enrolProject("pm-recv")
	s1 := h.enrolIdentity("pm-sender-a")
	s2 := h.enrolIdentity("pm-sender-b")

	stamp := time.Now().UnixNano()
	b1 := fmt.Sprintf("bypass body one %d", stamp)
	b2 := fmt.Sprintf("bypass body two %d", stamp)
	id1 := h.send(s1, recv, b1)
	id2 := h.send(s2, recv, b2)
	ids := []string{s1.ID, s2.ID}
	if ids[1] < ids[0] {
		ids[0], ids[1] = ids[1], ids[0]
	}
	senders := ids[0] + ", " + ids[1]

	unparseable := `{"session_id":"x","hook_event_name":"UserPromptSubmit","permission_mode":`
	cases := []struct{ what, fixture, raw string }{
		{"bypassPermissions", "stdin-UserPromptSubmit-bypassPermissions.json", ""},
		{"dontAsk", "stdin-UserPromptSubmit-dontAsk.json", ""},
		{"unparseable stdin", "", unparseable},
		{"empty stdin", "", ""},
		{"no permission_mode", "", `{"session_id":"x","hook_event_name":"UserPromptSubmit","prompt":"p"}`},
		{"unknown permission_mode", "", `{"session_id":"x","hook_event_name":"UserPromptSubmit","permission_mode":"Default","prompt":"p"}`},
	}
	for _, c := range cases {
		r := promptWithFixture(t, h, c.fixture, c.raw)
		wantMetadataOnly(t, c.what, r, 2, senders, b1, b2)
		// The cursor did not move: both messages are still waiting.
		if got := unreadPeek(t, h, recv); !sameIDs(got, []string{id1, id2}) {
			t.Fatalf("%s: after a metadata-only prompt the unread ids are %v, want [%s %s]", c.what, got, id1, id2)
		}
	}

	// The default fixture gets the full framed delivery of both bodies.
	r, d := prompt(t, h)
	if !sameIDs(d.IDs, []string{id1, id2}) {
		t.Fatalf("default: delivered %v, want [%s %s]\nstdout: %s\nstderr: %s", d.IDs, id1, id2, r.Stdout, r.Stderr)
	}
	for _, b := range []string{b1, b2} {
		enc, _ := json.Marshal(b)
		if !strings.Contains(d.Context, "body: "+string(enc)) {
			t.Fatalf("default: context lacks body %s:\n%s", enc, d.Context)
		}
	}
	if got := unreadPeek(t, h, recv); len(got) != 0 {
		t.Fatalf("default: after delivery the unread ids are %v, want none", got)
	}

	// Nothing waiting: a bypass prompt writes nothing.
	r = promptWithFixture(t, h, "stdin-UserPromptSubmit-bypassPermissions.json", "")
	if r.Stdout != "" {
		t.Fatalf("bypassPermissions with nothing waiting: want no stdout, got %q", r.Stdout)
	}
}
