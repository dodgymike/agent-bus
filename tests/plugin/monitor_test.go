package plugin

// PLUGIN-71 — the plugin monitor command must not let the project path reach
// shell parsing.
//
// A Claude Code monitor `command` is always shell text, and `${...}` variables
// are substituted into it before the shell parses it. Double quotes do not
// stop `$(...)` or backticks, so a project directory whose path contains them
// would run commands as the user when the monitor starts. The monitor
// therefore names no project path: it passes `--project-scope .` and the CLI
// resolves the monitor's working directory, which Claude Code sets to the
// session cwd (PLUGIN-9 spike).
//
// TestMonitorProjectPathNotShellParsed runs monitors.json the way Claude Code
// runs a monitor: every ${CLAUDE_PROJECT_DIR} and ${CLAUDE_PLUGIN_ROOT}
// substituted into the text, the result run by `sh -c`, the working directory
// set to the project, and no CLAUDE_* variable in the environment. The project
// directory's name holds a `$(touch ...)` and a backtick `touch`. The test
// fails if either marker file appears, and it requires the wake line for an
// allowlisted sender, which shows the monitor read the same per-project store
// that `--project-scope <ProjectDir>` (the hooks' store) selects.

import (
	"bufio"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const pluginMonitorsRel = "plugins/agent-bus/monitors/monitors.json"

func TestMonitorProjectPathNotShellParsed(t *testing.T) {
	h := newHookHarness(t, 2)

	const dollarMarker, tickMarker = "pwned-dollar", "pwned-backtick"
	hostile := filepath.Join(h.Base, "proj $(touch "+dollarMarker+") `touch "+tickMarker+"`")
	if err := os.MkdirAll(hostile, 0o700); err != nil {
		t.Fatalf("mkdir hostile project dir: %v", err)
	}
	h.ProjectDir = hostile

	recv := h.enrolProject("monitor-recv")
	sender := h.enrolIdentity("monitor-sender")
	h.ctl(recv, "wake-senders", "add", sender.ID)

	raw, err := os.ReadFile(filepath.Join(h.Root, pluginMonitorsRel))
	if err != nil {
		t.Fatal(err)
	}
	var entries []struct {
		Name    string `json:"name"`
		Command string `json:"command"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil || len(entries) != 1 {
		t.Fatalf("%s: want one monitor entry (err %v, %d entries)", pluginMonitorsRel, err, len(entries))
	}
	command := h.substitute(pluginMonitorsRel, entries[0].Command)
	t.Logf("monitor command after substitution: %s", command)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.Command("/bin/sh", "-c", command)
	// Monitors receive no CLAUDE_* variable (PLUGIN-9); childEnv removes them.
	cmd.Env = h.childEnv(nil, "")
	cmd.Dir = h.ProjectDir
	// Own process group: sh may fork the shim, so the whole group is killed.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	// stderr goes to a file, not a Go writer: no copy goroutine, so Wait
	// cannot block on a descendant that still holds the stream open.
	errPath := filepath.Join(h.Base, "monitor.stderr")
	errFile, err := os.Create(errPath)
	if err != nil {
		t.Fatal(err)
	}
	defer errFile.Close()
	cmd.Stderr = errFile
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the monitor command: %v", err)
	}
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	waited := false
	finish := func() string {
		if !waited {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			waited = true
		}
		b, _ := os.ReadFile(errPath)
		return string(b)
	}
	defer finish()

	// Give the watch time to take its wait slot, then send.
	time.Sleep(time.Second)
	const body = "monitor test body must not be printed"
	h.send(sender, recv, body)

	// Only the part of the wake line that shows which store was read is
	// pinned: the count and the allowlisted sender id. The instruction after
	// it is signalWakeLine's (cmd/agent-busctl/inbox.go) and is pinned by that
	// package's tests, so a wording change there does not break this test.
	wantPrefix := "agent-bus: 1 new message(s) from " + sender.ID + ". Run agent-busctl inbox"
	var got string
	var gotOK bool
	select {
	case got, gotOK = <-lines:
	case <-ctx.Done():
	}
	errText := finish()

	// The markers are checked first: they are the reason this test exists.
	var found []string
	_ = filepath.WalkDir(h.Base, func(p string, d fs.DirEntry, err error) error {
		if err == nil && (d.Name() == dollarMarker || d.Name() == tickMarker) {
			found = append(found, p)
		}
		return nil
	})
	if len(found) > 0 {
		t.Fatalf("the project path was parsed by the shell; marker file(s) created: %v\nstderr:\n%s", found, errText)
	}
	if !gotOK {
		t.Fatalf("no wake line from the monitor\nstderr:\n%s", errText)
	}
	if !strings.HasPrefix(got, wantPrefix) || strings.Contains(got, body) {
		t.Fatalf("monitor printed %q, want a wake line starting %q and no body\nstderr:\n%s", got, wantPrefix, errText)
	}
}
