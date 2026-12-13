package plugin

// PLUGIN-26 — the Stop hook.
//
// `agent-busctl inbox --hook-context Stop` reads the Stop event from stdin.
// Any additionalContext a Stop hook prints continues the turn, so the hook must
// not loop and must not deliver message text:
//
//   - stop_hook_active true (the turn is already a Stop continuation): no
//     output.
//   - an empty sender allowlist: no output.
//   - an allowlisted sender waiting: one hookSpecificOutput.additionalContext
//     line with the count and the sender id, no body, no decision:block. The
//     cursor does not move.
//   - each such output spends one wake; a spent wake budget: no output.
//   - each message is announced once per store (PLUGIN-142): a second Stop
//     with the same message waiting prints nothing.
//
// Every run exits 0. The hooks run through the PLUGIN-18 harness against a
// real bus; the bus is reached only through the compiled binaries.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// runStopHook runs the Stop hook hooks.json registers. With active false it
// is the harness's runHook with the stdin-Stop.json fixture as-is. With active
// true the same fixture is sent with stop_hook_active set to true.
func runStopHook(t *testing.T, h *hookHarness, active bool) hookResult {
	t.Helper()
	const event = "Stop"
	if !active {
		return soleHook(t, event, h.runHook(event))
	}
	raw, err := os.ReadFile(filepath.Join(h.Root, "tests/plugin/fixtures", "stdin-Stop.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal([]byte(h.substitute("stdin-Stop.json", string(raw))), &doc); err != nil {
		t.Fatal(err)
	}
	if v, ok := doc["stop_hook_active"].(bool); !ok || v {
		t.Fatalf("stdin-Stop.json must carry stop_hook_active: false, got %v", doc["stop_hook_active"])
	}
	doc["stop_hook_active"] = true
	stdin, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}

	hf, src := h.loadHooks()
	// The asyncRewake hook (PLUGIN-142) runs in the background; the one
	// synchronous Stop hook is the inbox hook.
	var sync []hookCommand
	for _, g := range hf.Hooks[event] {
		for _, hc := range g.Hooks {
			if !hc.Async && !hc.AsyncRewake {
				sync = append(sync, hc)
			}
		}
	}
	if len(sync) != 1 {
		t.Fatalf("%s: want exactly one synchronous Stop command hook, got %d", src, len(sync))
	}
	hc := sync[0]
	if hc.Args == nil {
		t.Fatalf("%s: the Stop hook has no args; the exec form is required", src)
	}
	name := h.substitute("Stop command", hc.Command)
	args := make([]string, len(hc.Args))
	for i, a := range hc.Args {
		args[i] = h.substitute("Stop args", a)
	}
	timeout := time.Duration(hc.Timeout * float64(time.Second))
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	env := []string{"CLAUDE_PROJECT_DIR=" + h.ProjectDir, "CLAUDE_PLUGIN_ROOT=" + h.PluginRoot}
	res := h.execCtx(ctx, env, filepath.Join(h.PluginRoot, "bin"), string(stdin), name, args...)
	if ctx.Err() != nil {
		t.Fatalf("the Stop hook did not finish within %s\nstderr:\n%s", timeout, res.Stderr)
	}
	res.Output = parseHookStdout(t, src+" Stop (stop_hook_active true)", event, res.Stdout)
	return res
}

// wantNoStopOutput asserts exit 0 and empty stdout.
func wantNoStopOutput(t *testing.T, what string, r hookResult) {
	t.Helper()
	if r.Code != 0 {
		t.Fatalf("%s: exit %d, want 0\nstderr:\n%s", what, r.Code, r.Stderr)
	}
	if r.Stdout != "" {
		t.Fatalf("%s: want no stdout (any Stop output continues the turn), got %q\nstderr:\n%s", what, r.Stdout, r.Stderr)
	}
}

// wantStopContext asserts one metadata-only additionalContext naming sender
// and n messages, with no body text and no decision.
func wantStopContext(t *testing.T, what string, r hookResult, sender string, n int, bodies ...string) {
	t.Helper()
	if r.Code != 0 {
		t.Fatalf("%s: exit %d, want 0\nstderr:\n%s", what, r.Code, r.Stderr)
	}
	if r.Output == nil || r.Output.HookSpecificOutput == nil {
		t.Fatalf("%s: no additionalContext\nstdout: %q\nstderr:\n%s", what, r.Stdout, r.Stderr)
	}
	o := r.Output
	if o.Decision != "" || o.Reason != "" || o.Continue != nil || o.StopReason != "" {
		t.Fatalf("%s: the Stop hook must never set decision, reason, continue or stopReason: %+v", what, o)
	}
	if strings.Contains(r.Stdout, `"decision"`) {
		t.Fatalf("%s: stdout carries a decision key: %s", what, r.Stdout)
	}
	ctx := o.HookSpecificOutput.AdditionalContext
	want := fmt.Sprintf("agent-bus: %d new message(s) from %s. Run agent-busctl inbox --wake-read to read them.", n, sender)
	if ctx != want {
		t.Fatalf("%s: additionalContext = %q, want %q", what, ctx, want)
	}
	for _, b := range bodies {
		if strings.Contains(r.Stdout, b) || strings.Contains(r.Stderr, b) {
			t.Fatalf("%s: a message body reached the hook output:\nstdout: %s\nstderr: %s", what, r.Stdout, r.Stderr)
		}
	}
}

func TestStopHookNoLoop(t *testing.T) {
	h := newHookHarness(t, 2)
	recv := h.enrolProject("stop-recv")
	sender := h.enrolIdentity("stop-sender")
	t.Logf("bus %s; recv=%s sender=%s", h.BusID, recv.ID, sender.ID)

	body := fmt.Sprintf("stop hook body %d must not be delivered", time.Now().UnixNano())
	h.send(sender, recv, body)

	// 1. Empty allowlist: a waiting message does not continue the turn.
	wantNoStopOutput(t, "empty allowlist", runStopHook(t, h, false))

	h.ctl(recv, "wake-senders", "add", sender.ID)

	// 2. stop_hook_active true: no output, and no wake is spent (step 3
	// counts every wake in the budget).
	for i := 0; i < 2; i++ {
		wantNoStopOutput(t, "stop_hook_active true", runStopHook(t, h, true))
	}

	// 3. Allowlisted sender waiting: metadata-only context. Since PLUGIN-142
	// each message is announced once per store, so a second Stop for the
	// same unread message prints nothing.
	wantStopContext(t, fmt.Sprintf("wake 1 of %d", client.DefaultWakeBudgetPerHour),
		runStopHook(t, h, false), sender.ID, 1, body)
	wantNoStopOutput(t, "same message, second Stop", runStopHook(t, h, false))

	// Spend the rest of the budget directly in the store (sending one
	// message per wake trips the bus's session rate limit).
	var who struct {
		StoreDir string `json:"store_dir"`
	}
	if raw := h.ctl(recv, "--json", "whoami"); json.Unmarshal([]byte(strings.TrimSpace(raw)), &who) != nil || who.StoreDir == "" {
		t.Fatalf("whoami --json gave no store_dir: %s", raw)
	}
	store, err := client.OpenStore(who.StoreDir)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < client.DefaultWakeBudgetPerHour; i++ {
		if r, err := store.ConsumeWake("watch-signal", client.WakeLimits{}, time.Now()); err != nil || !r.Allowed {
			t.Fatalf("spending wake %d: %+v %v", i+1, r, err)
		}
	}

	// 4. Budget spent: no output, even for a message not yet announced.
	h.send(sender, recv, body)
	sent := 2
	wantNoStopOutput(t, "wake budget spent", runStopHook(t, h, false))

	// 5. The cursor never moved: inbox still returns the message.
	var doc struct {
		Count    int `json:"count"`
		Messages []struct {
			From string `json:"from"`
			Body string `json:"body"`
		} `json:"messages"`
	}
	out := h.ctl(recv, "--json", "inbox", "--peek", "--limit", "100")
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil {
		t.Fatalf("inbox --peek --json: %v\n%s", err, out)
	}
	if doc.Count != sent || doc.Messages[0].From != sender.ID {
		t.Fatalf("after the Stop hooks, inbox --peek returned %d message(s); want all %d, still unread", doc.Count, sent)
	}
}
