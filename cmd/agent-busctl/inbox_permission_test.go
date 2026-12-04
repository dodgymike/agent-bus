package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// PLUGIN-74: `inbox --hook-context UserPromptSubmit` reads the hook event from
// stdin and delivers bodies only when permission_mode is default, acceptEdits
// or plan. Everything else is metadata only (user decision 2026-11-16,
// "Auto-detect, metadata only").

// TestReadHookInputUserPromptSubmit: UserPromptSubmit is read under the same
// three rules as Stop.
func TestReadHookInputUserPromptSubmit(t *testing.T) {
	const ev = "UserPromptSubmit"
	in := []byte(`{"permission_mode":"default"}`)
	b, err := readHookInput(bytes.NewReader(in), false, ev)
	if err != nil || !bytes.Equal(b, in) {
		t.Fatalf("pipe: %q, %v; want the input", b, err)
	}

	r := &noReadReader{t: t}
	if b, err := readHookInput(r, true, ev); !errors.Is(err, errHookInputTTY) || b != nil || r.reads.Load() != 0 {
		t.Fatalf("terminal: %q, %v, %d read(s); want errHookInputTTY and no read", b, err, r.reads.Load())
	}

	big := &stopCountingReader{r: bytes.NewReader(bytes.Repeat([]byte("a"), 4*hookInputMaxBytes))}
	if b, err := readHookInput(big, false, ev); !errors.Is(err, errHookInputSize) || b != nil || big.n.Load() > hookInputMaxBytes+1 {
		t.Fatalf("oversize: %d bytes, %v, consumed %d; want errHookInputSize within cap+1", len(b), err, big.n.Load())
	}

	pr, pw := io.Pipe()
	defer pw.Close()
	start := time.Now()
	if b, err := readHookInput(pr, false, ev); !errors.Is(err, errHookInputSlow) || b != nil {
		t.Fatalf("open stdin: %q, %v; want errHookInputSlow", b, err)
	}
	if el := time.Since(start); el > hookInputWait+2*time.Second {
		t.Fatalf("took %s; want about %s", el, hookInputWait)
	}
}

func TestPromptMetadataOnlyReason(t *testing.T) {
	cases := []struct {
		in     string
		bodies bool
	}{
		{`{"permission_mode":"default"}`, true},
		{`{"permission_mode":"acceptEdits","prompt":"p"}`, true},
		{`{"permission_mode":"plan"}`, true},
		{`{"permission_mode":"bypassPermissions"}`, false},
		{`{"permission_mode":"dontAsk"}`, false},
		{`{"permission_mode":"auto"}`, false},
		{`{"permission_mode":"manual"}`, false},
		{`{"permission_mode":"Default"}`, false},
		{`{"permission_mode":" default"}`, false},
		{`{"permission_mode":""}`, false},
		{`{"permission_mode":null}`, false},
		{`{"permission_mode":1}`, false},
		{`{"prompt":"p"}`, false},
		{`null`, false},
		{`[]`, false},
		{``, false},
		{`{"permission_mode":`, false},
	}
	for _, tc := range cases {
		reason := promptMetadataOnlyReason([]byte(tc.in))
		if (reason == "") != tc.bodies {
			t.Errorf("promptMetadataOnlyReason(%q) = %q; want bodies %v", tc.in, reason, tc.bodies)
		}
		if strings.Contains(reason, "Default") || strings.Contains(reason, " default") {
			t.Errorf("promptMetadataOnlyReason(%q) = %q echoes an unknown input value", tc.in, reason)
		}
	}
}

// promptRun runs `inbox --hook-context UserPromptSubmit` in-process.
func promptRun(t *testing.T, b *stubBus, stdin io.Reader, stdinIsTTY bool) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runWithTTY(context.Background(), b.args("inbox", "--hook-context", "UserPromptSubmit"), stdin, &stdout, &stderr, emptyEnv, false, stdinIsTTY)
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

func TestInboxHookPromptMetadataOnly(t *testing.T) {
	// Empty allowlist: --wake-read cannot show alice (PLUGIN-82).
	const want = "agent-bus: 2 new message(s) from bus-x.alice-1. " + wantNotShown
	cases := []struct {
		name  string
		stdin func(t *testing.T) io.Reader
		tty   bool
	}{
		{"bypassPermissions", func(*testing.T) io.Reader {
			return strings.NewReader(`{"hook_event_name":"UserPromptSubmit","permission_mode":"bypassPermissions","prompt":"p"}`)
		}, false},
		{"dontAsk", func(*testing.T) io.Reader { return strings.NewReader(`{"permission_mode":"dontAsk"}`) }, false},
		{"auto", func(*testing.T) io.Reader { return strings.NewReader(`{"permission_mode":"auto"}`) }, false},
		{"unknown", func(*testing.T) io.Reader { return strings.NewReader(`{"permission_mode":"yolo"}`) }, false},
		{"missing", func(*testing.T) io.Reader { return strings.NewReader(`{"prompt":"p"}`) }, false},
		{"unparseable", func(*testing.T) io.Reader { return strings.NewReader(`{"permission_mode":`) }, false},
		{"empty", func(*testing.T) io.Reader { return strings.NewReader("") }, false},
		{"terminal", func(t *testing.T) io.Reader { return &noReadReader{t: t} }, true},
		{"oversize", func(*testing.T) io.Reader {
			return strings.NewReader(`{"permission_mode":"default","prompt":"` + strings.Repeat("a", hookInputMaxBytes) + `"}`)
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newStubBus(t, "bus-x.agent-1", newHookStub(t, "secret one", "secret two").handler)
			res := promptRun(t, b, tc.stdin(t), tc.tty)
			out := decodeHook(t, res)
			if res.Code != 0 || out == nil || out.HookSpecificOutput == nil {
				t.Fatalf("exit %d stdout %q stderr %q; want one hook object", res.Code, res.Stdout, res.Stderr)
			}
			if got := out.HookSpecificOutput.AdditionalContext; got != want {
				t.Fatalf("additionalContext = %q, want %q", got, want)
			}
			if !strings.Contains(out.SystemMessage, "bodies not delivered") {
				t.Fatalf("systemMessage %q does not say the bodies were not delivered", out.SystemMessage)
			}
			if strings.Contains(res.Stdout+res.Stderr, "secret") {
				t.Fatalf("a body reached the output:\nstdout %s\nstderr %s", res.Stdout, res.Stderr)
			}

			// The cursor did not move: a default-mode prompt delivers both.
			full := decodeHook(t, hookRun(t, b, "UserPromptSubmit"))
			if full == nil || full.HookSpecificOutput == nil ||
				!strings.Contains(full.HookSpecificOutput.AdditionalContext, `body: "secret one"`) ||
				!strings.Contains(full.HookSpecificOutput.AdditionalContext, `body: "secret two"`) {
				t.Fatalf("after metadata only, a default prompt must deliver both bodies; got %+v", full)
			}
		})
	}
}

// TestInboxHookPromptBodyModes: default, acceptEdits and plan deliver the
// framed bodies.
func TestInboxHookPromptBodyModes(t *testing.T) {
	for _, mode := range []string{"default", "acceptEdits", "plan"} {
		t.Run(mode, func(t *testing.T) {
			b := newStubBus(t, "bus-x.agent-1", newHookStub(t, "visible").handler)
			res := promptRun(t, b, strings.NewReader(`{"permission_mode":"`+mode+`"}`), false)
			out := decodeHook(t, res)
			if out == nil || out.HookSpecificOutput == nil || !strings.Contains(out.HookSpecificOutput.AdditionalContext, `body: "visible"`) {
				t.Fatalf("mode %s: want the framed body; stdout %q stderr %q", mode, res.Stdout, res.Stderr)
			}
		})
	}
}

// TestInboxHookPromptMetadataOnlyEmptyInbox: nothing waiting, no output.
func TestInboxHookPromptMetadataOnlyEmptyInbox(t *testing.T) {
	b := newStubBus(t, "bus-x.agent-1", newHookStub(t).handler)
	res := promptRun(t, b, strings.NewReader(`{"permission_mode":"bypassPermissions"}`), false)
	if res.Code != 0 || res.Stdout != "" {
		t.Fatalf("exit %d stdout %q; want exit 0 and no output", res.Code, res.Stdout)
	}
}
