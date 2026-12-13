package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-26: `agent-busctl inbox --hook-context Stop`.
//
// The never-prompt guard (PLUGIN-72) only confines env.stdin to
// readHookInput in inbox.go. The three rules below are readHookInput's own,
// and these tests are what enforce them.

// noReadReader fails the test if anything reads it.
type noReadReader struct {
	t     *testing.T
	reads atomic.Int32
}

func (r *noReadReader) Read([]byte) (int, error) {
	r.reads.Add(1)
	r.t.Errorf("stdin was read")
	return 0, io.EOF
}

func TestReadHookInputRefusesTerminal(t *testing.T) {
	r := &noReadReader{t: t}
	b, err := readHookInput(r, true, "Stop")
	if !errors.Is(err, errHookInputTTY) || b != nil {
		t.Fatalf("readHookInput(tty) = %q, %v; want errHookInputTTY", b, err)
	}
	if r.reads.Load() != 0 {
		t.Fatalf("a terminal stdin was read %d time(s)", r.reads.Load())
	}
}

// TestReadHookInputNeverReadsOtherEvents: only Stop and UserPromptSubmit
// (PLUGIN-74) read stdin.
func TestReadHookInputNeverReadsOtherEvents(t *testing.T) {
	for _, ev := range []string{"SessionStart", "", "stop", "SubagentStop", "Stop ", "userpromptsubmit", "UserPromptSubmit "} {
		for _, tty := range []bool{false, true} {
			r := &noReadReader{t: t}
			b, err := readHookInput(r, tty, ev)
			if !errors.Is(err, errHookInputEvent) || b != nil {
				t.Fatalf("readHookInput(event %q, tty %v) = %q, %v; want errHookInputEvent", ev, tty, b, err)
			}
			if r.reads.Load() != 0 {
				t.Fatalf("event %q: stdin was read", ev)
			}
		}
	}
}

func TestReadHookInputSizeCap(t *testing.T) {
	ok := bytes.Repeat([]byte("a"), hookInputMaxBytes)
	b, err := readHookInput(bytes.NewReader(ok), false, "Stop")
	if err != nil || len(b) != hookInputMaxBytes {
		t.Fatalf("exactly %d bytes: len %d, err %v; want accepted", hookInputMaxBytes, len(b), err)
	}

	// Oversize: refused, and no more than cap+1 bytes are consumed.
	big := &stopCountingReader{r: bytes.NewReader(bytes.Repeat([]byte("a"), 4*hookInputMaxBytes))}
	b, err = readHookInput(big, false, "Stop")
	if !errors.Is(err, errHookInputSize) || b != nil {
		t.Fatalf("oversize: %d bytes, err %v; want errHookInputSize", len(b), err)
	}
	if n := big.n.Load(); n > hookInputMaxBytes+1 {
		t.Fatalf("oversize: read %d bytes; the cap is %d (+1 to detect overflow)", n, hookInputMaxBytes)
	}
}

type stopCountingReader struct {
	r io.Reader
	n atomic.Int64
}

func (c *stopCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

func TestReadHookInputStdinNeverClosed(t *testing.T) {
	pr, pw := io.Pipe()
	defer pw.Close()
	start := time.Now()
	b, err := readHookInput(pr, false, "Stop")
	if !errors.Is(err, errHookInputSlow) || b != nil {
		t.Fatalf("open stdin: %q, %v; want errHookInputSlow", b, err)
	}
	if el := time.Since(start); el > hookInputWait+2*time.Second {
		t.Fatalf("took %s; want about %s", el, hookInputWait)
	}
}

func TestParseStopHookActive(t *testing.T) {
	cases := []struct {
		in      string
		active  bool
		wantErr bool
	}{
		{`{"stop_hook_active":false}`, false, false},
		{`{"stop_hook_active":true,"hook_event_name":"Stop"}`, true, false},
		{`{"hook_event_name":"Stop"}`, false, true},
		{`{"stop_hook_active":"false"}`, false, true},
		{`{"stop_hook_active":null}`, false, true},
		{``, false, true},
		{`not json`, false, true},
		{`[]`, false, true},
	}
	for _, tc := range cases {
		got, err := parseStopHookActive([]byte(tc.in))
		if (err != nil) != tc.wantErr || got != tc.active {
			t.Errorf("parseStopHookActive(%q) = %v, %v; want %v, err %v", tc.in, got, err, tc.active, tc.wantErr)
		}
	}
}

// stopRun runs `inbox --hook-context Stop` in-process with the given stdin.
func stopRun(t *testing.T, b *stubBus, stdin io.Reader, stdinIsTTY bool) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runWithTTY(context.Background(), b.args("inbox", "--hook-context", "Stop"), stdin, &stdout, &stderr, emptyEnv, false, stdinIsTTY)
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

func allowSender(t *testing.T, b *stubBus, id string) {
	t.Helper()
	// PLUGIN-70: an entry is bound to the sender's pinned key, so pin the
	// stub key first, as `trust add` would.
	pinStubSender(t, b.Dir, id)
	s, err := client.OpenStore(b.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddAllowedSender(id); err != nil {
		t.Fatal(err)
	}
}

const stopInactive = `{"hook_event_name":"Stop","stop_hook_active":false}`

func TestInboxStopHook(t *testing.T) {
	const body = "secret body text that must not reach the hook output"

	t.Run("allowlisted sender: metadata only, no decision, cursor unchanged", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t, body, "second").handler)
		allowSender(t, b, "bus-x.alice-1")
		for i := 0; i < 2; i++ {
			res := stopRun(t, b, strings.NewReader(stopInactive), false)
			if i == 1 {
				// PLUGIN-142: the messages were announced by run 0, so a
				// second Stop does not announce them again.
				if res.Code != 0 || res.Stdout != "" || strings.Contains(res.Stderr, body) {
					t.Fatalf("run 1: exit %d stdout %q stderr %q; want no second announcement", res.Code, res.Stdout, res.Stderr)
				}
				continue
			}
			out := decodeHook(t, res)
			if res.Code != 0 || out == nil || out.HookSpecificOutput == nil {
				t.Fatalf("run %d: exit %d out %+v\nstderr: %s", i, res.Code, out, res.Stderr)
			}
			if out.HookSpecificOutput.HookEventName != "Stop" || out.SystemMessage != "" {
				t.Fatalf("run %d: %+v", i, out)
			}
			want := "agent-bus: 2 new message(s) from bus-x.alice-1. Run agent-busctl inbox --wake-read to read them."
			if got := out.HookSpecificOutput.AdditionalContext; got != want {
				t.Fatalf("run %d: context %q, want %q", i, got, want)
			}
			if strings.Contains(res.Stdout, "decision") || strings.Contains(res.Stdout, body) || strings.Contains(res.Stderr, body) {
				t.Fatalf("run %d: a decision or a body reached the output:\n%s\n%s", i, res.Stdout, res.Stderr)
			}
		}
	})

	cases := []struct {
		name     string
		allow    bool
		stdin    func(t *testing.T) io.Reader
		tty      bool
		stderr   string // "" means stderr must be empty
		wantRead bool   // whether /v1/messages may be called
	}{
		{"stop_hook_active true", true, func(*testing.T) io.Reader { return strings.NewReader(`{"stop_hook_active":true}`) }, false, "", false},
		{"stop_hook_active missing", true, func(*testing.T) io.Reader { return strings.NewReader(`{"hook_event_name":"Stop"}`) }, false, "stop_hook_active", false},
		{"stdin is a terminal", true, func(t *testing.T) io.Reader { return &noReadReader{t: t} }, true, "terminal", false},
		{"oversize stdin", true, func(*testing.T) io.Reader {
			return strings.NewReader(`{"stop_hook_active":false,"x":"` + strings.Repeat("a", hookInputMaxBytes) + `"}`)
		}, false, "bytes", false},
		{"empty allowlist", false, func(*testing.T) io.Reader { return strings.NewReader(stopInactive) }, false, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newStubBus(t, "bus-x.agent-1", newHookStub(t, body).handler)
			if tc.allow {
				allowSender(t, b, "bus-x.alice-1")
			}
			res := stopRun(t, b, tc.stdin(t), tc.tty)
			if res.Code != 0 || res.Stdout != "" {
				t.Fatalf("exit %d stdout %q; want 0 and no output\nstderr: %s", res.Code, res.Stdout, res.Stderr)
			}
			if tc.stderr == "" && res.Stderr != "" {
				t.Fatalf("stderr %q, want empty", res.Stderr)
			}
			if tc.stderr != "" && !strings.Contains(res.Stderr, tc.stderr) {
				t.Fatalf("stderr lacks %q:\n%s", tc.stderr, res.Stderr)
			}
			if n := len(b.calls(stubRouteMessages)); n != 0 && !tc.wantRead {
				t.Fatalf("%d /v1/messages call(s); want none", n)
			}
		})
	}

	t.Run("allowlist names another sender", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t, body).handler)
		allowSender(t, b, "bus-x.bob-1")
		res := stopRun(t, b, strings.NewReader(stopInactive), false)
		if res.Code != 0 || res.Stdout != "" {
			t.Fatalf("exit %d stdout %q; want no output", res.Code, res.Stdout)
		}
	})

	t.Run("spent wake budget", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t, body).handler)
		allowSender(t, b, "bus-x.alice-1")
		// Spend the budget directly: since PLUGIN-142 a Stop announces each
		// message once, so repeated Stops no longer spend it.
		s, err := client.OpenStore(b.Dir)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < client.DefaultWakeBudgetPerHour; i++ {
			if r, err := s.ConsumeWake(signalSessionKey, client.WakeLimits{}, time.Now()); err != nil || !r.Allowed {
				t.Fatalf("wake %d: %+v %v", i+1, r, err)
			}
		}
		res := stopRun(t, b, strings.NewReader(stopInactive), false)
		if res.Code != 0 || res.Stdout != "" || !strings.Contains(res.Stderr, "not waking") {
			t.Fatalf("budget spent: exit %d stdout %q stderr %q; want no output and a stderr note", res.Code, res.Stdout, res.Stderr)
		}
	})

	t.Run("bus down", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t, body).handler)
		allowSender(t, b, "bus-x.alice-1")
		b.srv.Close()
		res := stopRun(t, b, strings.NewReader(stopInactive), false)
		if res.Code != 0 || res.Stdout != "" || res.Stderr == "" {
			t.Fatalf("exit %d stdout %q stderr %q; want no output and a stderr note", res.Code, res.Stdout, res.Stderr)
		}
	})
}

// TestInboxHookNonStopNeverReadsStdin: SessionStart leaves stdin unread,
// whatever it holds. UserPromptSubmit reads it since PLUGIN-74
// (inbox_permission_test.go).
func TestInboxHookNonStopNeverReadsStdin(t *testing.T) {
	for _, ev := range []string{"SessionStart"} {
		t.Run(ev, func(t *testing.T) {
			b := newStubBus(t, "bus-x.agent-1", newHookStub(t, "one").handler)
			r := &noReadReader{t: t}
			var stdout, stderr bytes.Buffer
			code := runWithTTY(context.Background(), b.args("inbox", "--hook-context", ev), r, &stdout, &stderr, emptyEnv, false, false)
			if code != 0 || stdout.Len() == 0 {
				t.Fatalf("exit %d stdout %q stderr %q; want the event's normal output", code, stdout.String(), stderr.String())
			}
			if r.reads.Load() != 0 {
				t.Fatalf("%s read stdin", ev)
			}
		})
	}
}
