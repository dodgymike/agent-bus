package plugin

// PLUGIN-142 — the wake waiter hook.
//
// The Claude Code desktop app ran no plugin monitor (2026-12-13), so an idle
// session there was never woken. hooks.json therefore also runs
// `agent-busctl watch --signal --rewake` as an asyncRewake command hook on
// SessionStart and Stop: Claude Code runs it in the background and wakes the
// session when it exits 2, showing its stderr to the model.
//
// These tests run that hook exactly as hooks.json declares it (exec form,
// ${CLAUDE_PROJECT_DIR} and ${CLAUDE_PLUGIN_ROOT} substituted, no shell),
// against a real bus, from a project directory whose path contains a space
// (as in the report), and pin:
//
//   - with no monitor running: an allowlisted message makes it exit 2 with
//     exactly one metadata-only wake line on stderr and nothing on stdout;
//   - the same message then neither continues a turn through the Stop hook
//     nor wakes a second waiter;
//   - with the monitor running as monitors.json declares it, one message
//     wakes the session once in total (monitor line or waiter exit 2, never
//     both).

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// rewakeHook returns the asyncRewake hook hooks.json registers for event.
func (h *hookHarness) rewakeHook(event string) hookCommand {
	h.t.Helper()
	hf, src := h.loadHooks()
	var found []hookCommand
	for _, g := range hf.Hooks[event] {
		for _, hc := range g.Hooks {
			if hc.AsyncRewake {
				found = append(found, hc)
			}
		}
	}
	if len(found) != 1 {
		h.t.Fatalf("%s: want exactly one asyncRewake hook on %s, got %d", src, event, len(found))
	}
	if found[0].Args == nil {
		h.t.Fatalf("%s: the %s wake waiter has no args; the exec form is required", src, event)
	}
	return found[0]
}

// runRewake runs event's wake waiter as declared, for at most wait. A waiter
// still running at wait is killed; killed reports that.
func (h *hookHarness) runRewake(event string, wait time.Duration) (res hookResult, killed bool) {
	h.t.Helper()
	hc := h.rewakeHook(event)
	name := h.substitute(event+" wake waiter", hc.Command)
	args := make([]string, len(hc.Args))
	for i, a := range hc.Args {
		args[i] = h.substitute(event+" wake waiter", a)
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()
	env := []string{"CLAUDE_PROJECT_DIR=" + h.ProjectDir, "CLAUDE_PLUGIN_ROOT=" + h.PluginRoot}
	res = h.execCtx(ctx, env, filepath.Join(h.PluginRoot, "bin"), `{"hook_event_name":"`+event+`"}`, name, args...)
	return res, ctx.Err() != nil
}

// spacedProject points the harness at a project directory whose path holds
// a space, before anything is enrolled.
func spacedProject(t *testing.T, h *hookHarness) {
	t.Helper()
	p := filepath.Join(h.Base, "Pen Playground")
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
	h.ProjectDir = p
}

func TestRewakeHookWakesIdleSession(t *testing.T) {
	h := newHookHarness(t, 2)
	spacedProject(t, h)
	recv := h.enrolProject("rewake-recv")
	sender := h.enrolIdentity("rewake-sender")
	h.ctl(recv, "wake-senders", "add", sender.ID)

	const body = "rewake test body must not be printed"
	h.send(sender, recv, body)

	wantPrefix := "agent-bus: 1 new message(s) from " + sender.ID + ". Run agent-busctl inbox --wake-read"
	res, killed := h.runRewake("SessionStart", 60*time.Second)
	if killed || res.Code != 2 {
		t.Fatalf("SessionStart wake waiter: exit %d (killed %v), want 2\nstdout %q\nstderr %q", res.Code, killed, res.Stdout, res.Stderr)
	}
	if res.Stdout != "" {
		t.Fatalf("stdout %q; the waiter never writes stdout", res.Stdout)
	}
	line := strings.TrimSuffix(res.Stderr, "\n")
	if strings.Contains(line, "\n") || !strings.HasPrefix(line, wantPrefix) || strings.Contains(res.Stderr, body) {
		t.Fatalf("stderr %q; want one wake line starting %q and no body", res.Stderr, wantPrefix)
	}

	// The message was announced: the Stop hook does not continue the turn
	// for it, and the waiter the Stop hook starts does not wake again.
	wantNoStopOutput(t, "Stop after the wake", runStopHook(t, h, false))
	res, killed = h.runRewake("Stop", 3*time.Second)
	if res.Code == 2 || strings.Contains(res.Stderr, "new message") {
		t.Fatalf("Stop wake waiter: exit %d (killed %v) stderr %q; want no second wake", res.Code, killed, res.Stderr)
	}

	// The model's read still works and shows the message.
	var doc struct {
		Count int `json:"count"`
	}
	out := h.ctl(recv, "--json", "inbox", "--wake-read")
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &doc); err != nil || doc.Count != 1 {
		t.Fatalf("inbox --wake-read: count %d err %v\n%s", doc.Count, err, out)
	}
}

func TestRewakeHookAndMonitorWakeOnce(t *testing.T) {
	h := newHookHarness(t, 2)
	spacedProject(t, h)
	recv := h.enrolProject("rewake-mon-recv")
	sender := h.enrolIdentity("rewake-mon-sender")
	h.ctl(recv, "wake-senders", "add", sender.ID)

	raw, err := os.ReadFile(filepath.Join(h.Root, pluginMonitorsRel))
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil || len(entries) != 1 {
		t.Fatalf("%s: want one monitor entry (err %v)", pluginMonitorsRel, err)
	}
	cmd := exec.Command("/bin/sh", "-c", h.substitute(pluginMonitorsRel, entries[0].Command))
	cmd.Env = h.childEnv(nil, "")
	cmd.Dir = h.ProjectDir
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	errPath := filepath.Join(h.Base, "monitor.stderr")
	errFile, err := os.Create(errPath)
	if err != nil {
		t.Fatal(err)
	}
	defer errFile.Close()
	cmd.Stderr = errFile
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
	}()
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	monErr := func() string { b, _ := os.ReadFile(errPath); return string(b) }

	time.Sleep(time.Second) // let the monitor take its wait slot
	h.send(sender, recv, "first")
	select {
	case l := <-lines:
		if !strings.Contains(l, sender.ID) {
			t.Fatalf("monitor printed %q", l)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("no wake line from the monitor\nstderr:\n%s", monErr())
	}

	// 1. A message the monitor announced does not wake the waiter.
	res, killed := h.runRewake("Stop", 3*time.Second)
	if res.Code == 2 || strings.Contains(res.Stderr, "new message") {
		t.Fatalf("waiter after the monitor's wake: exit %d (killed %v) stderr %q; want no second wake", res.Code, killed, res.Stderr)
	}

	// 2. Both running when a message arrives: one wake in total. The waiter
	// reads at start and every 20s, so it runs past one read after the send.
	// It must not stop the monitor either: it never long-polls.
	type outcome struct {
		res    hookResult
		killed bool
	}
	done := make(chan outcome, 1)
	go func() {
		r, k := h.runRewake("Stop", 25*time.Second)
		done <- outcome{r, k}
	}()
	time.Sleep(time.Second)
	h.send(sender, recv, "second")
	o := <-done
	wakes := 0
	if o.res.Code == 2 {
		wakes++
	} else if o.res.Code != -1 && o.res.Code != 0 {
		t.Fatalf("waiter: exit %d stderr %q", o.res.Code, o.res.Stderr)
	}
	drain := time.After(2 * time.Second)
collect:
	for {
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("the monitor stopped while the waiter ran\nstderr:\n%s", monErr())
			}
			if strings.Contains(l, "new message") {
				wakes++
			}
		case <-drain:
			break collect
		}
	}
	if wakes != 1 {
		t.Fatalf("%d wakes for one message, want 1 (waiter exit %d, stderr %q)\nmonitor stderr:\n%s", wakes, o.res.Code, o.res.Stderr, monErr())
	}
	if strings.Contains(monErr(), "another long poll") {
		t.Fatalf("the monitor's long poll was refused while the waiter ran:\n%s", monErr())
	}
}
