package plugin

// PLUGIN-75-FU-PROJECT-SCOPE — the wake line reads the store that woke.
//
// The wake line names `agent-busctl inbox --wake-read` with no store flag and
// no path. The plugin's SessionStart hook env.sh appends
// `export AGENT_BUS_IDENTITY='<project store>'` to CLAUDE_ENV_FILE, which
// Claude Code sources before each Bash command. This test runs the real
// env.sh and the real Stop hook from hooks.json, then runs the wake line's
// command through /bin/sh the way the Bash tool does: the env file sourced,
// the plugin's bin/ first on PATH, from a subdirectory of the project (the
// model may have run `cd`). It must read the project store, not the user's
// default store, which holds a different enrolled identity.
//
// It also pins the documented gap: when env.sh exported nothing (an identity
// enrolled after SessionStart, or no CLAUDE_ENV_FILE), the same command reads
// the default store. And it checks that store-guard.sh allows the exact
// command, so the allow rule AGENT_PROTOCOL.md recommends can take effect.

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestWakeLineReadsWakingStorePlugin(t *testing.T) {
	h := newHookHarness(t, 3)
	recv := h.enrolProject("wake-recv")
	sender := h.enrolIdentity("wake-sender")
	defDir := filepath.Join(h.ConfigHome, "agent-bus")
	other := hookAgent{ID: h.enrol("wake-default", nil), Identity: defDir}
	t.Logf("bus %s; recv=%s sender=%s default-store=%s", h.BusID, recv.ID, sender.ID, other.ID)

	rightBody := "project store body " + time.Now().Format(time.RFC3339Nano)
	wrongBody := "WRONG STORE default store body " + time.Now().Format(time.RFC3339Nano)
	h.ctl(recv, "wake-senders", "add", sender.ID)
	h.ctl(other, "wake-senders", "add", sender.ID)
	h.send(sender, recv, rightBody)
	h.send(sender, other, wrongBody)

	// SessionStart: env.sh exactly as hooks.json registers it, with a
	// CLAUDE_ENV_FILE.
	installEnvSh(t, h)
	envFile := filepath.Join(h.Base, "claude-env")
	if err := os.WriteFile(envFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	hf, src := h.loadHooks()
	ran := 0
	for _, g := range hf.Hooks[evSession] {
		for _, hc := range g.Hooks {
			if !strings.Contains(strings.Join(hc.Args, " "), "env.sh") {
				continue
			}
			args := make([]string, len(hc.Args))
			for i, a := range hc.Args {
				args[i] = h.substitute(src+" env.sh args", a)
			}
			env := []string{"CLAUDE_PROJECT_DIR=" + h.ProjectDir, "CLAUDE_PLUGIN_ROOT=" + h.PluginRoot, "CLAUDE_ENV_FILE=" + envFile}
			r := h.exec(env, "", h.substitute(src+" env.sh command", hc.Command), args...)
			if r.Code != 0 || r.Stdout != "" {
				t.Fatalf("env.sh: exit %d stdout %q\nstderr: %s", r.Code, r.Stdout, r.Stderr)
			}
			ran++
		}
	}
	if ran != 1 {
		t.Fatalf("%s: %d env.sh SessionStart hooks, want 1", src, ran)
	}
	exported, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(exported), "export AGENT_BUS_IDENTITY='") {
		t.Fatalf("env.sh exported no AGENT_BUS_IDENTITY:\n%s", exported)
	}

	// The Stop hook wakes from the project store.
	r := runStopHook(t, h, false)
	if r.Code != 0 || r.Output == nil || r.Output.HookSpecificOutput == nil {
		t.Fatalf("Stop hook: exit %d, no wake line\nstdout: %q\nstderr: %s", r.Code, r.Stdout, r.Stderr)
	}
	line := r.Output.HookSpecificOutput.AdditionalContext
	if strings.ContainsAny(line, `/\`) || strings.Contains(line, h.ProjectDir) {
		t.Fatalf("the wake line carries a path: %q", line)
	}
	const pre, post = "Run ", " to read them."
	i, j := strings.Index(line, pre), strings.LastIndex(line, post)
	if i < 0 || j < i+len(pre) || j+len(post) != len(line) {
		t.Fatalf("the wake line does not end with %q<command>%q: %q", pre, post, line)
	}
	cmdText := line[i+len(pre) : j]
	// The text is run as shell text below, as the model would; refuse
	// anything but plain words first.
	if !regexp.MustCompile(`^agent-busctl( [a-z-]+)+$`).MatchString(cmdText) {
		t.Fatalf("the wake line's command is not plain words: %q", cmdText)
	}

	sub := filepath.Join(h.ProjectDir, "sub")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	pluginBin := filepath.Join(h.PluginRoot, "bin")
	bash := func(sourceEnv bool) hookResult {
		t.Helper()
		script := "cd sub || exit 98\n"
		if sourceEnv {
			script = ". \"$1\" || exit 99\n" + script
		}
		script += cmdText + "\n"
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		return h.execCtx(ctx, nil, pluginBin, "", "/bin/sh", "-c", script, "sh", envFile)
	}

	t.Run("with env.sh's export: the project store", func(t *testing.T) {
		res := bash(true)
		if res.Code != 0 {
			t.Fatalf("%s: exit %d\nstdout: %s\nstderr: %s", cmdText, res.Code, res.Stdout, res.Stderr)
		}
		if !strings.Contains(res.Stdout, rightBody) {
			t.Fatalf("%s did not print the waking store's message:\n%s\nstderr: %s", cmdText, res.Stdout, res.Stderr)
		}
		if strings.Contains(res.Stdout+res.Stderr, "WRONG STORE") {
			t.Fatalf("%s read the default store:\n%s", cmdText, res.Stdout)
		}
	})

	t.Run("documented gap: no export, the default store", func(t *testing.T) {
		res := bash(false)
		if res.Code != 0 || !strings.Contains(res.Stdout, wrongBody) || strings.Contains(res.Stdout, rightBody) {
			t.Fatalf("without AGENT_BUS_IDENTITY, %s was expected to read the default store (the gap AGENT_PROTOCOL.md documents); exit %d\nstdout: %s\nstderr: %s",
				cmdText, res.Code, res.Stdout, res.Stderr)
		}
	})

	t.Run("store-guard allows the wake read", func(t *testing.T) {
		script := filepath.Join(h.Root, "plugins/agent-bus/hooks/store-guard.sh")
		envFileText := strings.TrimSpace(string(exported))
		for name, dir := range guardAwks(t) {
			env := []string{"HOME=" + h.Home}
			allow := runStoreGuard(t, script, dir, guardStdin("Bash", map[string]any{"command": cmdText, "description": "read"}, h.Home), env)
			if allow.code != 0 || allow.stdout != "" || allow.stderr != "" {
				t.Fatalf("%s: store-guard on %q: exit %d stdout %q stderr %q; want an allow", name, cmdText, allow.code, allow.stdout, allow.stderr)
			}
			for _, deny := range []string{
				"agent-busctl trust add " + sender.ID + " --fingerprint ab",
				"cat \"$AGENT_BUS_IDENTITY\"/key.pem",
				"cat " + defDir + "/identities.json",
			} {
				d := runStoreGuard(t, script, dir, guardStdin("Bash", map[string]any{"command": deny, "description": "x"}, h.Home), env)
				if d.code != 2 {
					t.Fatalf("%s: store-guard on %q: exit %d, want 2 (deny); env file %q", name, deny, d.code, envFileText)
				}
			}
		}
	})
}
