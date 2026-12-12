package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// TestProjectScopeImpliesPersistSession checks which invocations get a
// persisted session. --project-scope selects the plugin's store, and the
// plugin's hooks already persist the session there, so it turns persistence
// on. --identity and the default store keep the opt-in default.
//
// Incident 2026-12-12: a Claude Code session enrolled mid-session, so the
// SessionStart env.sh had exported nothing, and every `--project-scope` call
// the skills prescribe opened a new session until the per-agent cap of 32 was
// reached.
func TestProjectScopeImpliesPersistSession(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	noEnv := func(string) (string, bool) { return "", false }

	cases := []struct {
		name string
		g    func(proj string) *globals
		env  func(string) (string, bool)
		want bool
	}{
		{"project-scope without env", func(p string) *globals {
			return &globals{projectScope: trackedString{val: p, set: true}}
		}, noEnv, true},
		{"identity without env", func(string) *globals {
			return &globals{identity: trackedString{val: filepath.Join(t.TempDir(), "store"), set: true}}
		}, noEnv, false},
		{"default store without env", func(string) *globals { return &globals{} }, noEnv, false},
		{"identity with --persist-session", func(string) *globals {
			return &globals{identity: trackedString{val: filepath.Join(t.TempDir(), "store"), set: true}, persistSession: true}
		}, noEnv, true},
		{"identity with env", func(string) *globals {
			return &globals{identity: trackedString{val: filepath.Join(t.TempDir(), "store"), set: true}}
		}, func(k string) (string, bool) {
			if k == client.EnvPersistSession {
				return "1", true
			}
			return "", false
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &cliEnv{g: tc.g(t.TempDir()), stdin: strings.NewReader(""), stdout: io.Discard, stderr: io.Discard, lookupEnv: tc.env}
			c, err := env.client()
			if err != nil {
				t.Fatalf("client(): %v", err)
			}
			if got := c.Config().PersistSession; got != tc.want {
				t.Fatalf("PersistSession = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestProjectScopeCLICallsShareOneSession runs the compiled agent-busctl N
// times with --project-scope and no AGENT_BUS_PERSIST_SESSION, against a real
// bus, and counts the sessions the bus activated for the agent from its
// "session activated" log lines. Before the fix this was one session per call.
// The bound is 2, not 1, so a refresh crossing during the run cannot fail it.
func TestProjectScopeCLICallsShareOneSession(t *testing.T) {
	const calls = 8
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available on PATH")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	srvBin := filepath.Join(binDir, "agent-bus-test-server")
	ctl := filepath.Join(binDir, "agent-busctl-test")
	for out, pkg := range map[string]string{srvBin: "./cmd/agent-bus", ctl: "./cmd/agent-busctl"} {
		build := exec.Command("go", "build", "-o", out, pkg)
		build.Dir = repoRoot
		if b, err := build.CombinedOutput(); err != nil {
			t.Fatalf("building %s: %v\n%s", pkg, err, b)
		}
	}

	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()
	dataDir := t.TempDir()
	busURL := "https://" + addr

	// Prime: let the bus write its certificate, then stop it so invite mint
	// can take the data-dir lock.
	prime := exec.Command(srvBin, "-listen", addr, "-data-dir", dataDir, "-log-level", "error")
	primeErr := &syncBuffer{}
	prime.Stderr = primeErr
	if err := prime.Start(); err != nil {
		t.Fatal(err)
	}
	pool, _ := waitForBusCertificate(t, dataDir, primeErr)
	waitForHealthz(t, busURL, pool, primeErr)
	_ = prime.Process.Signal(syscall.SIGTERM)
	if err := prime.Wait(); err != nil {
		t.Fatalf("priming server exited badly: %v\n%s", err, primeErr.String())
	}
	invite, err := exec.Command(srvBin, "invite", "mint", "-data-dir", dataDir,
		"-bus-address", busURL, "-ttl", "1h", "-label", "session reuse", "-json").Output()
	if err != nil {
		t.Fatalf("invite mint: %v\n%s", err, invite)
	}
	invitePath := filepath.Join(t.TempDir(), "invite.json")
	if err := os.WriteFile(invitePath, invite, 0o600); err != nil {
		t.Fatal(err)
	}

	// INFO level: "session activated" is logged at info.
	srvErr := &syncBuffer{}
	srv := exec.Command(srvBin, "-listen", addr, "-data-dir", dataDir, "-log-level", "info")
	srv.Stderr = srvErr
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = srv.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = srv.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = srv.Process.Kill()
		}
	})
	pool, _ = waitForBusCertificate(t, dataDir, srvErr)
	waitForHealthz(t, busURL, pool, srvErr)

	// The child environment: a private config dir for the project store, and
	// no inherited AGENT_BUS_* variable (this test may itself run in a plugin
	// session that exports AGENT_BUS_PERSIST_SESSION=1, which would mask the
	// defect).
	home := t.TempDir()
	childEnv := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + filepath.Join(home, ".config")}
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "AGENT_BUS_") || strings.HasPrefix(kv, "HOME=") || strings.HasPrefix(kv, "XDG_CONFIG_HOME=") {
			continue
		}
		childEnv = append(childEnv, kv)
	}
	proj := t.TempDir()
	runCtl := func(args ...string) (int, string, string) {
		cmd := exec.Command(ctl, args...)
		cmd.Env = childEnv
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("running agent-busctl: %v", err)
		}
		return code, stdout.String(), stderr.String()
	}

	code, out, errOut := runCtl("enrol", "--project-scope", proj, "--invite-file", invitePath, "--name", "alpha", "--json")
	if code != 0 {
		t.Fatalf("enrol: exit %d stdout=%s stderr=%s server=%s", code, out, errOut, srvErr.String())
	}
	var enrolled struct {
		AgentID string `json:"agent_id"`
	}
	if err := json.Unmarshal([]byte(out), &enrolled); err != nil || enrolled.AgentID == "" {
		t.Fatalf("enrol output has no agent_id (err %v): %s", err, out)
	}

	activated := func() int {
		n := 0
		for _, line := range strings.Split(srvErr.String(), "\n") {
			if strings.Contains(line, `msg="session activated"`) && strings.Contains(line, " agent_id="+enrolled.AgentID+" ") {
				n++
			}
		}
		return n
	}
	before := activated()
	for i := 0; i < calls; i++ {
		code, out, errOut := runCtl("agents", "--project-scope", proj, "--json")
		if code != 0 {
			t.Fatalf("call %d: agents exit %d stdout=%s stderr=%s", i+1, code, out, errOut)
		}
	}
	// The server logs after it responds; give the last line a moment to land.
	time.Sleep(200 * time.Millisecond)
	opened := activated() - before
	if opened < 1 {
		t.Fatalf("the bus logged no \"session activated\" line for %d authenticated calls; the count is not measuring anything\nserver:\n%s", calls, srvErr.String())
	}
	if opened > 2 {
		t.Fatalf("%d sequential `agents --project-scope` calls opened %d sessions, want at most 2: each process ran its own handshake instead of reusing the persisted session", calls, opened)
	}
}
