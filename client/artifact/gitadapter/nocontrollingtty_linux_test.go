package gitadapter

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ttyProbeEnv marks the copy of this test binary that runs inside a
// pseudo-terminal session started by script(1).
const ttyProbeEnv = "AGENTBUS_GITADAPTER_TTYPROBE"

// procStat holds the fields of /proc/<pid>/stat this test reads: the
// process id, its process group, its session and its controlling terminal
// (tty_nr, 0 when there is none; proc(5)).
type procStat struct{ pid, pgrp, session, ttyNr int }

func parseProcStat(b []byte) (procStat, error) {
	s := string(b)
	// The comm field is in parentheses and may contain spaces; the fields
	// after the last ')' start at field 3 (state).
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return procStat{}, fmt.Errorf("no comm field in %q", s)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(s[:strings.IndexByte(s, '(')]))
	if err != nil {
		return procStat{}, err
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 5 {
		return procStat{}, fmt.Errorf("short stat %q", s)
	}
	var v [3]int
	for k := range v {
		if v[k], err = strconv.Atoi(f[k+2]); err != nil {
			return procStat{}, err
		}
	}
	return procStat{pid: pid, pgrp: v[0], session: v[1], ttyNr: v[2]}, nil
}

// TestGitAdapterNoControllingTerminal proves that a child started with the
// adapter's setProcessGroup has no controlling terminal, so it cannot open
// the terminal device and prompt (open returns ENXIO when tty_nr is 0), even
// when the process that runs it has one (TUI-25). Setpgid alone moves the
// child to a background process group but keeps the controlling terminal:
// the open succeeds and only a read stops with SIGTTIN.
//
// The calling process needs a controlling terminal for this to mean
// anything. The test re-runs itself under script(1), which starts its
// command in a new session on a fresh pseudo-terminal. The pty is not
// created here: the no-prompt guard (cmd/agent-busctl/noprompt_guard_test.go)
// scans client/ test files too and bans the ioctls and raw syscalls that
// creating one needs. Without script(1), or when the probe finds no
// controlling terminal even for an unmodified child, the test skips and its
// proof is VACUOUS. A script(1) that cannot run `script -qec <cmd> /dev/null`
// (BusyBox/Alpine, whose script has no -e) is detected by a no-op run first
// and also skips (TUI-25-FU-BUSYBOXSKIP).
func TestGitAdapterNoControllingTerminal(t *testing.T) {
	if os.Getenv(ttyProbeEnv) == "1" {
		runTTYProbe()
		return
	}
	scriptBin, err := exec.LookPath("script")
	if err != nil {
		t.Skip("script(1) is not on PATH; cannot give the probe a controlling terminal (proof is VACUOUS)")
	}
	if _, err := exec.LookPath("cat"); err != nil {
		t.Skip("cat is not on PATH (proof is VACUOUS)")
	}
	if detail, ok := scriptRunsProbe(scriptBin); !ok {
		t.Skipf("script(1) at %s cannot run the probe (BusyBox/Alpine script has no -e): %s (proof is VACUOUS)", scriptBin, detail)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(scriptBin, "-qec",
		`exec "$`+ttyProbeEnv+`_BIN" -test.run '^TestGitAdapterNoControllingTerminal$'`,
		"/dev/null")
	cmd.Env = append(os.Environ(), ttyProbeEnv+"=1", ttyProbeEnv+"_BIN="+self)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Skipf("script(1) did not start: %v (proof is VACUOUS)", err)
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err = <-done:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("probe under script(1) did not finish in 60s; output:\n%s", out.String())
	}
	if err != nil {
		t.Fatalf("probe under script(1): %v; output:\n%s", err, out.String())
	}
	res := map[string]string{}
	for _, line := range strings.Split(out.String(), "\n") {
		line = strings.TrimSpace(line)
		if k, v, ok := strings.Cut(line, "TTYPROBE "); ok && k == "" {
			name, val, _ := strings.Cut(v, "=")
			res[name] = val
		}
	}
	if res["error"] != "" {
		t.Fatalf("probe failed: %s; output:\n%s", res["error"], out.String())
	}
	if res["self"] == "" || res["self"] == "0" {
		t.Skipf("script(1) gave the probe no controlling terminal (self tty_nr=%q); proof is VACUOUS. Output:\n%s", res["self"], out.String())
	}
	// Control: an unmodified child inherits the terminal. If it does not,
	// the probe cannot tell the two cases apart.
	if res["plain"] == "0" || res["plain"] == "" {
		t.Skipf("an unmodified child had no controlling terminal (tty_nr=%q); proof is VACUOUS. Output:\n%s", res["plain"], out.String())
	}
	// Setpgid alone: the gap TUI-25 closes. Asserted so the test shows why
	// Setpgid is not enough, not only that Setsid works.
	if res["setpgid"] != res["plain"] {
		t.Errorf("Setpgid-only child tty_nr=%q, want the inherited %q", res["setpgid"], res["plain"])
	}
	if res["adapter"] != "0" {
		t.Errorf("child started with setProcessGroup has controlling terminal tty_nr=%q, want 0 (no terminal). Output:\n%s", res["adapter"], out.String())
	}
	// killProcessGroup sends SIGKILL to -pid, so the child must lead its
	// own process group.
	if res["adapter_group_leader"] != "true" {
		t.Errorf("child started with setProcessGroup is not its own process group leader (%q); killProcessGroup would miss it", res["adapter_group_leader"])
	}
	if res["adapter_session_leader"] != "true" {
		t.Errorf("child started with setProcessGroup is not a session leader (%q); it was not started with Setsid", res["adapter_session_leader"])
	}
}

// scriptRunsProbe reports whether scriptBin accepts the -qec invocation the
// probe uses, by running a no-op command the same way (TUI-25-FU-BUSYBOXSKIP).
// BusyBox's script(1) has no -e and exits non-zero with a usage message; a
// script(1) that cannot allocate a pty fails the same way. Either one makes
// the environment unusable for this test, which is a skip, not a failure of
// the code under test: the no-op command does not involve the adapter.
func scriptRunsProbe(scriptBin string) (detail string, ok bool) {
	cmd := exec.Command(scriptBin, "-qec", "exit 0", "/dev/null")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return err.Error(), false
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Sprintf("%v: %s", err, strings.TrimSpace(out.String())), false
		}
		return "", true
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		return "a no-op command under script(1) did not finish in 30s", false
	}
}

// runTTYProbe runs inside the pty session. It starts `cat /proc/self/stat`
// three ways and prints each child's tty_nr as "TTYPROBE name=value".
func runTTYProbe() {
	emit := func(k, v string) { fmt.Printf("TTYPROBE %s=%s\n", k, v) }
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		emit("error", err.Error())
		return
	}
	st, err := parseProcStat(b)
	if err != nil {
		emit("error", err.Error())
		return
	}
	emit("self", strconv.Itoa(st.ttyNr))
	run := func(setup func(*exec.Cmd)) (procStat, error) {
		cmd := exec.Command("cat", "/proc/self/stat")
		setup(cmd)
		o, err := cmd.Output()
		if err != nil {
			return procStat{}, err
		}
		return parseProcStat(o)
	}
	for _, c := range []struct {
		name  string
		setup func(*exec.Cmd)
	}{
		{"plain", func(*exec.Cmd) {}},
		{"setpgid", func(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }},
		{"adapter", setProcessGroup},
	} {
		st, err := run(c.setup)
		if err != nil {
			emit("error", c.name+": "+err.Error())
			return
		}
		emit(c.name, strconv.Itoa(st.ttyNr))
		if c.name == "adapter" {
			emit("adapter_group_leader", strconv.FormatBool(st.pgrp == st.pid))
			emit("adapter_session_leader", strconv.FormatBool(st.session == st.pid))
		}
	}
}
