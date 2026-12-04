package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// The UserPromptSubmit metadata-only line (PLUGIN-74) must never point at
// `inbox --wake-read` for a sender whose messages --wake-read does not print.
// Observed 2026-12-04: with an empty allowlist the hook named --wake-read for
// three senders; --wake-read printed nothing and exited 8.

const promptBypassStdin = `{"hook_event_name":"UserPromptSubmit","permission_mode":"bypassPermissions","prompt":"p"}`

const (
	wantWakeRead = "Run agent-busctl inbox --wake-read to read them."
	wantNotShown = "A wake read does not show these: their senders are not on the wake allowlist or are not verified. Tell the user they are waiting; read them only if the user asks."
)

// promptMetadataLine runs the UserPromptSubmit hook in bypassPermissions mode
// and returns its additionalContext.
func promptMetadataLine(t *testing.T, b *stubBus) string {
	t.Helper()
	res := promptRun(t, b, strings.NewReader(promptBypassStdin), false)
	out := decodeHook(t, res)
	if res.Code != 0 || out == nil || out.HookSpecificOutput == nil {
		t.Fatalf("exit %d stdout %q stderr %q; want one hook object", res.Code, res.Stdout, res.Stderr)
	}
	if !strings.Contains(out.SystemMessage, "bodies not delivered") {
		t.Fatalf("systemMessage %q does not say the bodies were not delivered", out.SystemMessage)
	}
	if strings.Contains(res.Stdout+res.Stderr, " body ") {
		t.Fatalf("a body reached the output:\nstdout %s\nstderr %s", res.Stdout, res.Stderr)
	}
	return out.HookSpecificOutput.AdditionalContext
}

func TestPromptMetadataWakeLineAllowlist(t *testing.T) {
	t.Run("empty allowlist: no --wake-read, not-shown instruction", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "carol", "alice", "bob").handler)
		got := promptMetadataLine(t, b)
		want := "agent-bus: 3 new message(s) from bus-x.alice-1, bus-x.bob-1, bus-x.carol-1. " + wantNotShown
		if got != want {
			t.Fatalf("additionalContext = %q, want %q", got, want)
		}
		if strings.Contains(got, "--wake-read") {
			t.Fatalf("line names --wake-read with an empty allowlist: %q", got)
		}
		// The premise: --wake-read cannot show these.
		if res := wakeReadRun(t, b); res.Code != client.ExitEmpty {
			t.Fatalf("--wake-read exit %d, want %d (empty)", res.Code, client.ExitEmpty)
		}
	})

	t.Run("mixed: each group gets its own instruction", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "mallory", "alice", "zed", "alice").handler)
		allowSender(t, b, "bus-x.alice-1")
		got := promptMetadataLine(t, b)
		want := "agent-bus: 2 new message(s) from bus-x.alice-1. " + wantWakeRead +
			" agent-bus: 2 new message(s) from bus-x.mallory-1, bus-x.zed-1. " + wantNotShown
		if got != want {
			t.Fatalf("additionalContext = %q, want %q", got, want)
		}
		// The --wake-read sentence names only senders --wake-read shows.
		wakePart := got[:strings.Index(got, wantWakeRead)]
		if strings.Contains(wakePart, "mallory") || strings.Contains(wakePart, "zed") {
			t.Fatalf("the --wake-read sentence names a non-allowlisted sender: %q", got)
		}
		res := wakeReadRun(t, b)
		if res.Code != 0 || !strings.Contains(res.Stdout, "alice body") || strings.Contains(res.Stdout, "mallory body") {
			t.Fatalf("--wake-read exit %d stdout %q; want alice's messages only", res.Code, res.Stdout)
		}
	})

	t.Run("all allowlisted: unchanged line", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "bob", "alice").handler)
		allowSender(t, b, "bus-x.alice-1")
		allowSender(t, b, "bus-x.bob-1")
		got := promptMetadataLine(t, b)
		want := "agent-bus: 2 new message(s) from bus-x.alice-1, bus-x.bob-1. " + wantWakeRead
		if got != want {
			t.Fatalf("additionalContext = %q, want %q", got, want)
		}
	})

	t.Run("unreadable allowlist: fail closed, no --wake-read", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "alice").handler)
		allowSender(t, b, "bus-x.alice-1")
		if err := os.WriteFile(filepath.Join(b.Dir, "sender-policy.json"), []byte("{not json"), 0o600); err != nil {
			t.Fatal(err)
		}
		res := promptRun(t, b, strings.NewReader(promptBypassStdin), false)
		out := decodeHook(t, res)
		if out == nil || out.HookSpecificOutput == nil {
			t.Fatalf("exit %d stdout %q stderr %q; want one hook object", res.Code, res.Stdout, res.Stderr)
		}
		want := "agent-bus: 1 new message(s) from bus-x.alice-1. " + wantNotShown
		if got := out.HookSpecificOutput.AdditionalContext; got != want {
			t.Fatalf("additionalContext = %q, want %q", got, want)
		}
		if !strings.Contains(res.Stderr, "allowlist") {
			t.Fatalf("stderr %q; want a note that the allowlist could not be read", res.Stderr)
		}
	})

	t.Run("sender cap applies per group", func(t *testing.T) {
		froms := []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8", "a9", "a10"}
		b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, froms...).handler)
		got := promptMetadataLine(t, b)
		if !strings.Contains(got, "and 2 more. "+wantNotShown) {
			t.Fatalf("additionalContext = %q; want at most %d senders named", got, maxSignalSenders)
		}
	})
}

// TestSignalWakeLineAllowlistOnlyPin: the Stop hook and watch --signal name
// only allowlisted senders, with --wake-read (regression pin).
func TestSignalWakeLineAllowlistOnlyPin(t *testing.T) {
	t.Run("Stop", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "mallory", "alice", "zed").handler)
		allowSender(t, b, "bus-x.alice-1")
		res := stopRun(t, b, strings.NewReader(stopInactive), false)
		out := decodeHook(t, res)
		if out == nil || out.HookSpecificOutput == nil {
			t.Fatalf("exit %d stdout %q stderr %q; want one hook object", res.Code, res.Stdout, res.Stderr)
		}
		want := "agent-bus: 1 new message(s) from bus-x.alice-1. " + wantWakeRead
		if got := out.HookSpecificOutput.AdditionalContext; got != want {
			t.Fatalf("additionalContext = %q, want %q", got, want)
		}
	})

	t.Run("watch --signal", func(t *testing.T) {
		bus := signalBus(t, []client.Message{sigMessage(1, sigStranger), sigMessage(2, sigAllowed), sigMessage(3, "bus-x.zed-1")})
		seedSignalStore(t, bus.Dir, true)
		res := bus.run(t, "", false, false, "watch", "--signal", "--for", "2s", "--poll-timeout", "5s")
		want := "agent-bus: 1 new message(s) from " + sigAllowed + ". " + wantWakeRead
		if lines := stdoutLines(res.Stdout); len(lines) != 1 || lines[0] != want {
			t.Fatalf("exit %d stdout %q, want exactly one line %q", res.Code, res.Stdout, want)
		}
	})
}
