package plugin

// PLUGIN-15 — the agent-bus plugin's hooks.
//
// plugins/agent-bus/hooks/hooks.json runs code on every session start and on
// every prompt, and hooks/env.sh writes the file that every Bash command in
// the session sources. This test pins both:
//
//  1. hooks.json has only SessionStart, UserPromptSubmit, (PLUGIN-26) Stop,
//     (PLUGIN-27) PreToolUse and (PLUGIN-140) PreSkillShellCommand, which
//     runs only skill-guard.sh with onFailure "block"; every hook is the
//     exec form (command + args, no shell) with a 5-second timeout, except
//     (PLUGIN-142) the wake waiter `watch --signal --rewake`, which is the
//     only asyncRewake hook, runs exactly once on SessionStart and once on
//     Stop with a fixed argument vector and a 3600-second timeout above its
//     --for; no hook is async; there is no SubagentStop hook, the Stop event
//     runs only the inbox hook and the wake waiter, and the file never
//     mentions "decision" (a Stop hook must never block; its output is
//     pinned by TestStopHookNoLoop).
//  2. The inbox hooks run the bundled agent-busctl with exactly the expected
//     argument vector, and every --flag in it is in the help of a binary built
//     from this tree.
//  3. env.sh exits 0 and prints nothing in every case, writes nothing when
//     CLAUDE_ENV_FILE is unset or not a regular file or no identity is
//     enrolled or its parent is a symlink or writable by another user
//     (PLUGIN-92) or a directory above the parent is writable by another user
//     or the existing file belongs to another user (PLUGIN-99), and with an
//     identity appends exactly two lines that, when
//     sourced, export AGENT_BUS_IDENTITY=<store_dir> and
//     AGENT_BUS_PERSIST_SESSION=1.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

const (
	hooksRel  = "plugins/agent-bus/hooks/hooks.json"
	envShRel  = "plugins/agent-bus/hooks/env.sh"
	ctlInPlug = "${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl"
	envShPlug = "${CLAUDE_PLUGIN_ROOT}/hooks/env.sh"
	// skillGuardPlug is the PreSkillShellCommand hook (PLUGIN-140).
	skillGuardPlug    = "${CLAUDE_PLUGIN_ROOT}/hooks/skill-guard.sh"
	skillGuardMatcher = "Bash|PowerShell"

	// rewakeFor and rewakeTimeout are the wake waiter's --for and hook
	// timeout (PLUGIN-142).
	rewakeFor     = "59m"
	rewakeTimeout = 3600
)

type hookEntry struct {
	Type    string   `json:"type"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Timeout *int     `json:"timeout"`
	raw     map[string]json.RawMessage
}

type hookGroup struct {
	Matcher *string     `json:"matcher"`
	Hooks   []hookEntry `json:"hooks"`
}

func TestPluginHooksShape(t *testing.T) {
	root := repoRoot(t)

	raw, err := os.ReadFile(filepath.Join(root, hooksRel))
	if err != nil {
		t.Fatalf("read %s: %v", hooksRel, err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatalf("%s: %v", hooksRel, err)
	}
	for k := range top {
		if k != "description" && k != "hooks" {
			t.Errorf("%s has top-level key %q; only description and hooks are allowed", hooksRel, k)
		}
	}
	var events map[string][]hookGroup
	if err := json.Unmarshal(top["hooks"], &events); err != nil {
		t.Fatalf("%s: hooks: %v", hooksRel, err)
	}
	// Keep each hook's raw keys so unknown fields (asyncRewake, async, shell)
	// are caught even though hookEntry does not model them.
	var rawEvents map[string][]struct {
		Hooks []map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(top["hooks"], &rawEvents); err != nil {
		t.Fatal(err)
	}
	for ev, groups := range rawEvents {
		for gi, g := range groups {
			for hi := range g.Hooks {
				events[ev][gi].Hooks[hi].raw = g.Hooks[hi]
			}
		}
	}

	// wantEvents are the events with an inbox hook. PLUGIN-26 adds Stop
	// (metadata only, stophook_test.go). PLUGIN-27 adds PreToolUse, which
	// runs only the store guard (storeguard_test.go).
	wantEvents := []string{"SessionStart", "UserPromptSubmit", "Stop"}
	allEvents := append(append([]string(nil), wantEvents...), "PreToolUse", "PreSkillShellCommand")
	var gotEvents []string
	for ev := range events {
		gotEvents = append(gotEvents, ev)
	}
	if len(gotEvents) != len(allEvents) || events["SessionStart"] == nil || events["UserPromptSubmit"] == nil || events["Stop"] == nil || events["PreToolUse"] == nil || events["PreSkillShellCommand"] == nil {
		t.Errorf("hook events = %v, want exactly %v", gotEvents, allEvents)
	}

	if strings.Contains(string(raw), "decision") {
		t.Errorf("%s mentions \"decision\"; no hook may block (PLUGIN-26)", hooksRel)
	}

	// onFailure is allowed on the skill guard only, where it must be "block"
	// (checked below): a guard that fails open is no guard for injected
	// commands built from user arguments.
	allowedHookKeys := map[string]bool{"type": true, "command": true, "args": true, "timeout": true, "onFailure": true, "asyncRewake": true}
	rewakeSeen := map[string]int{}
	var inboxSeen = map[string]int{}
	envShSeen := 0
	storeGuardSeen := 0
	skillGuardSeen := 0
	for ev, groups := range events {
		if ev == "SubagentStop" {
			t.Errorf("%s has a %s hook; only the main session's Stop is delivered to (PLUGIN-26)", hooksRel, ev)
		}
		if ev == "Stop" {
			n := 0
			for _, g := range groups {
				for _, h := range g.Hooks {
					n++
					if h.Command != ctlInPlug {
						t.Errorf("%s: Stop runs %q; only the bundled agent-busctl (inbox hook and wake waiter)", hooksRel, h.Command)
					}
				}
			}
			if n != 2 {
				t.Errorf("%s: Stop has %d hooks, want 2 (the inbox hook and the wake waiter)", hooksRel, n)
			}
		}
		for _, g := range groups {
			if ev == "PreToolUse" {
				if g.Matcher == nil || *g.Matcher != storeGuardMatcher {
					t.Errorf("PreToolUse: matcher %v, want %q", g.Matcher, storeGuardMatcher)
				}
			} else if ev == "PreSkillShellCommand" {
				if g.Matcher == nil || *g.Matcher != skillGuardMatcher {
					t.Errorf("PreSkillShellCommand: matcher %v, want %q", g.Matcher, skillGuardMatcher)
				}
			} else if g.Matcher != nil {
				t.Errorf("%s: matcher %q; SessionStart must fire for every source and UserPromptSubmit ignores matchers", ev, *g.Matcher)
			}
			if len(g.Hooks) == 0 {
				t.Errorf("%s: a hook group with no hooks", ev)
			}
			for _, h := range g.Hooks {
				for k := range h.raw {
					if !allowedHookKeys[k] {
						t.Errorf("%s: hook %q has key %q; allowed: type, command, args, timeout", ev, h.Command, k)
					}
				}
				isRewake := h.Command == ctlInPlug && len(h.Args) > 0 && h.Args[0] == "watch"
				if ar, ok := h.raw["asyncRewake"]; ok && (!isRewake || string(ar) != "true") {
					t.Errorf("%s: hook %q %q has asyncRewake %s; only the wake waiter sets it, to true", ev, h.Command, h.Args, ar)
				}
				if isRewake {
					if h.Type != "command" {
						t.Errorf("%s: wake waiter type %q, want command", ev, h.Type)
					}
					if _, ok := h.raw["onFailure"]; ok {
						t.Errorf("%s: the wake waiter has onFailure; only the skill guard sets it", ev)
					}
					if string(h.raw["asyncRewake"]) != "true" {
						t.Errorf("%s: the wake waiter has no \"asyncRewake\": true; without it Claude Code waits for it and its exit 2 wakes nothing", ev)
					}
					want := []string{"watch", "--signal", "--rewake", "--for", rewakeFor, "--project-scope", "${CLAUDE_PROJECT_DIR}"}
					if !reflect.DeepEqual(h.Args, want) {
						t.Errorf("%s: wake waiter args = %q, want %q", ev, h.Args, want)
					}
					if h.Timeout == nil || *h.Timeout != rewakeTimeout {
						t.Errorf("%s: wake waiter timeout %v, want %d", ev, h.Timeout, rewakeTimeout)
					}
					if d, err := time.ParseDuration(rewakeFor); err != nil || d >= rewakeTimeout*time.Second {
						t.Errorf("%s: wake waiter --for %s must be below its %d s timeout so it ends on its own", ev, rewakeFor, rewakeTimeout)
					}
					if ev != "SessionStart" && ev != "Stop" {
						t.Errorf("the wake waiter runs on %s, want SessionStart and Stop only", ev)
					}
					rewakeSeen[ev]++
					continue
				}
				if h.Type != "command" {
					t.Errorf("%s: hook type %q, want command", ev, h.Type)
				}
				if h.Timeout == nil {
					t.Errorf("%s: hook %q has no timeout", ev, h.Command)
				} else if *h.Timeout != 5 {
					t.Errorf("%s: hook %q timeout %d, want 5 (seconds; the CLI's own budget is 3s)", ev, h.Command, *h.Timeout)
				}
				if h.Args == nil {
					t.Errorf("%s: hook %q has no args; the exec form (no shell) is required", ev, h.Command)
				}
				if _, ok := h.raw["onFailure"]; ok && !(h.Command == "/bin/sh" && len(h.Args) > 0 && h.Args[0] == skillGuardPlug) {
					t.Errorf("%s: hook %q %q has onFailure; only the skill guard sets it", ev, h.Command, h.Args)
				}
				switch h.Command {
				case ctlInPlug:
					want := []string{"inbox", "--hook-context", ev, "--project-scope", "${CLAUDE_PROJECT_DIR}"}
					if !reflect.DeepEqual(h.Args, want) {
						t.Errorf("%s: agent-busctl args = %q, want %q", ev, h.Args, want)
					}
					inboxSeen[ev]++
				case "/bin/sh":
					onFailure := h.raw["onFailure"]
					if len(h.Args) > 0 && h.Args[0] == skillGuardPlug {
						want := []string{skillGuardPlug, "${CLAUDE_PLUGIN_ROOT}", "${CLAUDE_PROJECT_DIR}"}
						if !reflect.DeepEqual(h.Args, want) {
							t.Errorf("%s: skill-guard args = %q, want %q", ev, h.Args, want)
						}
						if ev != "PreSkillShellCommand" {
							t.Errorf("skill-guard.sh runs on %s, want PreSkillShellCommand only", ev)
						}
						if string(onFailure) != `"block"` {
							t.Errorf("%s: skill-guard onFailure = %s, want \"block\" (fail closed)", ev, onFailure)
						}
						skillGuardSeen++
						continue
					}
					if len(h.Args) > 0 && h.Args[0] == storeGuardPlug {
						if !reflect.DeepEqual(h.Args, []string{storeGuardPlug}) {
							t.Errorf("%s: store-guard args = %q, want %q", ev, h.Args, []string{storeGuardPlug})
						}
						if ev != "PreToolUse" {
							t.Errorf("store-guard.sh runs on %s, want PreToolUse only", ev)
						}
						storeGuardSeen++
						continue
					}
					want := []string{envShPlug, "${CLAUDE_PROJECT_DIR}"}
					if !reflect.DeepEqual(h.Args, want) {
						t.Errorf("%s: /bin/sh args = %q, want %q", ev, h.Args, want)
					}
					if ev != "SessionStart" {
						t.Errorf("env.sh runs on %s; CLAUDE_ENV_FILE is given to SessionStart only", ev)
					}
					envShSeen++
				default:
					t.Errorf("%s: unexpected hook command %q", ev, h.Command)
				}
			}
		}
	}
	for _, ev := range wantEvents {
		if inboxSeen[ev] != 1 {
			t.Errorf("%s: %d agent-busctl inbox hooks, want 1", ev, inboxSeen[ev])
		}
	}
	if rewakeSeen["SessionStart"] != 1 || rewakeSeen["Stop"] != 1 || len(rewakeSeen) != 2 {
		t.Errorf("wake waiter hooks per event = %v, want exactly one on SessionStart and one on Stop", rewakeSeen)
	}
	if envShSeen != 1 {
		t.Errorf("%d env.sh hooks, want 1 (SessionStart)", envShSeen)
	}
	if storeGuardSeen != 1 {
		t.Errorf("%d store-guard.sh hooks, want 1 (PreToolUse)", storeGuardSeen)
	}
	if skillGuardSeen != 1 || len(events["PreSkillShellCommand"]) != 1 || len(events["PreSkillShellCommand"][0].Hooks) != 1 {
		t.Errorf("%d skill-guard.sh hooks, want exactly 1, the only PreSkillShellCommand hook", skillGuardSeen)
	}

	bin := buildCtl(t, root)

	t.Run("flags exist", func(t *testing.T) {
		rootHelp := helpText(t, bin, "--help")
		inboxHelp := helpText(t, bin, "inbox", "--help")
		if !strings.Contains(inboxHelp, "HOOK MODE") {
			t.Fatalf("`agent-busctl inbox --help` has no HOOK MODE section; parsed nothing:\n%s", inboxHelp)
		}
		// The wake waiter (PLUGIN-142) is a watch subcommand.
		watchHelp := helpText(t, bin, "watch", "--help")
		if !strings.Contains(watchHelp, "REWAKE") {
			t.Errorf("`agent-busctl watch --help` has no REWAKE section")
		}
		help := inboxHelp + watchHelp + rootHelp
		n := 0
		for _, ev := range wantEvents {
			for _, g := range events[ev] {
				for _, h := range g.Hooks {
					if h.Command != ctlInPlug {
						continue
					}
					for _, a := range h.Args {
						fl := flagTok.FindString(a)
						if fl == "" {
							continue
						}
						n++
						if !regexp.MustCompile(regexp.QuoteMeta(fl) + `([^a-z0-9-]|$)`).MatchString(help) {
							t.Errorf("%s: flag %s is not in `agent-busctl inbox --help`, `watch --help` or the global flags", ev, fl)
						}
					}
				}
			}
		}
		if n == 0 {
			t.Fatal("no flags found in the inbox hooks; the check is vacuous")
		}
		// The event names passed to --hook-context must be ones the CLI accepts.
		for _, ev := range wantEvents {
			if !strings.Contains(inboxHelp, ev) {
				t.Errorf("`agent-busctl inbox --help` does not name %s as a --hook-context value", ev)
			}
		}
	})

	t.Run("env.sh", func(t *testing.T) { testEnvSh(t, root, bin) })
}

// pluginCopy lays out a plugin root in a temp dir the way an install does:
// the bin/agent-busctl shim, the binary under libexec/ for this platform, and
// hooks/env.sh.
func pluginCopy(t *testing.T, root, bin string) string {
	t.Helper()
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64", "linux/arm64", "darwin/amd64", "darwin/arm64":
	default:
		t.Skipf("the plugin shim does not support %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	p := t.TempDir()
	cp := func(src, dst string, mode os.FileMode) {
		b, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, b, mode); err != nil {
			t.Fatal(err)
		}
	}
	cp(filepath.Join(root, "plugins/agent-bus/bin/agent-busctl"), filepath.Join(p, "bin/agent-busctl"), 0o755)
	cp(filepath.Join(root, envShRel), filepath.Join(p, "hooks/env.sh"), 0o644)
	cp(bin, filepath.Join(p, "libexec", "agent-busctl-"+runtime.GOOS+"-"+runtime.GOARCH), 0o755)
	return p
}

type envShRun struct {
	code   int
	stdout string
}

// runEnvSh runs env.sh the way hooks.json does: /bin/sh <plugin>/hooks/env.sh
// <project dir>, with a minimal environment and stdin that fails the test if
// the script reads it.
func runEnvSh(t *testing.T, plug, proj string, env []string) envShRun {
	t.Helper()
	return runEnvShIn(t, "", plug, proj, env)
}

// runEnvShIn is runEnvSh with the working directory set to dir ("" keeps the
// test's own). A later PATH in env replaces the default one.
func runEnvShIn(t *testing.T, dir, plug, proj string, env []string) envShRun {
	t.Helper()
	cmd := exec.Command("/bin/sh", filepath.Join(plug, "hooks/env.sh"), proj)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=/usr/bin:/bin"}, env...)
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	// stdin is a pipe with data and an open write end: a script that reads
	// stdin would block and hit the deadline below.
	if _, err := pw.Write([]byte("{\"hook_event_name\":\"SessionStart\"}\n")); err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = pr
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pr.Close()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var werr error
	select {
	case werr = <-done:
	case <-time.After(10 * time.Second):
		// Close stdin first so a child still reading it (and holding the
		// stdout pipe) exits, then kill the shell.
		pw.Close()
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("env.sh did not finish in 10s (does it read stdin?)")
	}
	pw.Close()
	code := 0
	if ee, ok := werr.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if werr != nil {
		t.Fatal(werr)
	}
	if errb.Len() > 0 {
		t.Logf("env.sh stderr: %s", errb.String())
	}
	return envShRun{code: code, stdout: out.String()}
}

func testEnvSh(t *testing.T, root, bin string) {
	plug := pluginCopy(t, root, bin)
	base := t.TempDir()
	// A quote and a space in the config path, so the value written to the env
	// file has to be quoted correctly to round-trip through sh.
	cfg := filepath.Join(base, "it's a cfg $HOME")
	proj := filepath.Join(base, "proj")
	for _, d := range []string{cfg, proj} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	home := filepath.Join(base, "home")
	common := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + cfg}

	mustClean := func(t *testing.T, r envShRun) {
		t.Helper()
		if r.code != 0 {
			t.Errorf("env.sh exit %d, want 0", r.code)
		}
		if r.stdout != "" {
			t.Errorf("env.sh wrote to stdout (SessionStart stdout becomes model context): %q", r.stdout)
		}
	}
	newEnvFile := func(t *testing.T) string {
		f := filepath.Join(t.TempDir(), "env")
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return f
	}
	readFile := func(t *testing.T, f string) string {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	t.Run("CLAUDE_ENV_FILE unset", func(t *testing.T) {
		mustClean(t, runEnvSh(t, plug, proj, common))
	})

	t.Run("CLAUDE_ENV_FILE is a directory", func(t *testing.T) {
		d := t.TempDir()
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+d)))
		ents, _ := os.ReadDir(d)
		if len(ents) != 0 {
			t.Errorf("env.sh created %d entries in the directory", len(ents))
		}
	})

	// Claude Code passes the env file's PATH without creating it: the hook has
	// to create it (0600) once an identity is confirmed — see "missing env file
	// is created" below. Without an identity it must still create nothing.
	t.Run("CLAUDE_ENV_FILE does not exist, no identity", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "absent")
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		if _, err := os.Stat(f); err == nil {
			t.Errorf("env.sh created %s with no identity enrolled", f)
		}
	})

	t.Run("no project dir", func(t *testing.T) {
		f := newEnvFile(t)
		mustClean(t, runEnvSh(t, plug, "", append(common, "CLAUDE_ENV_FILE="+f)))
		if got := readFile(t, f); got != "" {
			t.Errorf("env file = %q, want empty", got)
		}
	})

	t.Run("no identity", func(t *testing.T) {
		f := newEnvFile(t)
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		if got := readFile(t, f); got != "" {
			t.Errorf("env file = %q, want empty with no identity enrolled", got)
		}
	})

	// Find the project's store directory from the CLI itself, then enrol a
	// stored identity there.
	storeDir := projectStoreDir(t, bin, proj, common)
	seedIdentity(t, storeDir)

	t.Run("with identity", func(t *testing.T) {
		f := newEnvFile(t)
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		got := readFile(t, f)
		lines := strings.Split(strings.TrimSuffix(got, "\n"), "\n")
		if !strings.HasSuffix(got, "\n") || len(lines) != 2 {
			t.Fatalf("env file has %d lines (want exactly 2, newline-terminated):\n%s", len(lines), got)
		}
		if !strings.HasPrefix(lines[0], "export AGENT_BUS_IDENTITY=") || lines[1] != "export AGENT_BUS_PERSIST_SESSION=1" {
			t.Errorf("env file lines = %q", lines)
		}
		assertSourced(t, f, storeDir)

		// SessionStart fires again on resume/clear/compact: no duplicate lines.
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		if again := readFile(t, f); again != got {
			t.Errorf("second run changed the env file:\n%s", again)
		}
	})

	t.Run("missing env file is created", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "sessionstart-hook-0.sh")
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		st, err := os.Lstat(f)
		if err != nil {
			t.Fatalf("env.sh did not create the missing env file: %v", err)
		}
		if !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
			t.Errorf("env file mode = %v, want a regular 0600 file", st.Mode())
		}
		assertSourced(t, f, storeDir)
	})

	t.Run("missing env file, parent missing", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), "nodir", "env")
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		if _, err := os.Stat(filepath.Dir(f)); err == nil {
			t.Errorf("env.sh created the parent directory %s", filepath.Dir(f))
		}
	})

	// The symlink, parent and permission cases run with an identity enrolled,
	// so the hook reaches the write: before seedIdentity it exits at whoami and
	// these cases would pass with the checks removed (PLUGIN-92).
	t.Run("CLAUDE_ENV_FILE is a symlink to a regular file", func(t *testing.T) {
		d := t.TempDir()
		target, link := filepath.Join(d, "target"), filepath.Join(d, "link")
		if err := os.WriteFile(target, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+link)))
		if got := readFile(t, target); got != "" {
			t.Errorf("env.sh wrote through the symlink to %s:\n%s", target, got)
		}
	})

	t.Run("CLAUDE_ENV_FILE is a dangling symlink", func(t *testing.T) {
		d := t.TempDir()
		target, link := filepath.Join(d, "target"), filepath.Join(d, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+link)))
		if _, err := os.Lstat(target); err == nil {
			t.Errorf("env.sh created %s through the dangling symlink", target)
		}
	})

	t.Run("parent is a symlink to a directory", func(t *testing.T) {
		realDir := t.TempDir()
		linkDir := filepath.Join(t.TempDir(), "linkdir")
		if err := os.Symlink(realDir, linkDir); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+filepath.Join(linkDir, "env"))))
		if ents, _ := os.ReadDir(realDir); len(ents) != 0 {
			t.Errorf("env.sh created %d entries through the symlinked parent", len(ents))
		}
	})

	// A parent owned by this user that another user can write: that user
	// could swap the file for a symlink between the checks and the write.
	chmodDir := func(t *testing.T, mode os.FileMode) string {
		d := t.TempDir()
		if err := os.Chmod(d, mode); err != nil {
			t.Fatal(err)
		}
		return d
	}
	t.Run("missing env file, parent other-writable", func(t *testing.T) {
		d := chmodDir(t, 0o777)
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+filepath.Join(d, "env"))))
		if ents, _ := os.ReadDir(d); len(ents) != 0 {
			t.Errorf("env.sh created %d entries in a 0777 parent", len(ents))
		}
	})

	t.Run("existing env file, parent other-writable", func(t *testing.T) {
		f := filepath.Join(chmodDir(t, 0o777), "env")
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		if got := readFile(t, f); got != "" {
			t.Errorf("env.sh wrote to an env file in a 0777 parent:\n%s", got)
		}
	})

	// Group write is accepted only for the user's private group: with umask
	// 002, Claude Code's session-env directories are 0775.
	// Without a supplementary group, root can still give the parent any gid
	// (PLUGIN-99 L7: CI containers run as root with no supplementary group).
	// A non-root user with no supplementary group is covered by the id-stub
	// case below.
	t.Run("missing env file, parent group-writable by another group", func(t *testing.T) {
		other := -1
		groups, _ := os.Getgroups()
		for _, g := range groups {
			if g != os.Getgid() {
				other = g
				break
			}
		}
		if other < 0 && os.Geteuid() == 0 {
			other = unusedID(os.Getgid())
		}
		if other < 0 {
			t.Skip("this user has no supplementary group and is not root; see the id-stub case")
		}
		d := chmodDir(t, 0o770)
		if err := os.Chown(d, -1, other); err != nil {
			t.Skipf("chown to group %d: %v", other, err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+filepath.Join(d, "env"))))
		if ents, _ := os.ReadDir(d); len(ents) != 0 {
			t.Errorf("env.sh created %d entries in a parent writable by group %d", len(ents), other)
		}
	})

	t.Run("missing env file, parent group-writable by own group", func(t *testing.T) {
		d := chmodDir(t, 0o770)
		if err := os.Chown(d, -1, os.Getgid()); err != nil {
			t.Fatal(err)
		}
		u, err := user.Current()
		if err != nil {
			t.Fatal(err)
		}
		g, err := user.LookupGroupId(strconv.Itoa(os.Getgid()))
		if err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(d, "env")
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		_, serr := os.Lstat(f)
		if u.Username == g.Name {
			if serr != nil {
				t.Fatalf("env.sh refused a parent writable only by the private group %s: %v", g.Name, serr)
			}
			assertSourced(t, f, storeDir)
		} else if serr == nil {
			t.Errorf("env.sh created %s in a parent writable by shared group %s", f, g.Name)
		}
	})

	// PLUGIN-99 L7: the private-group branch is exercised for any user by an
	// id stub that reports a primary gid other than the parent's group, with
	// matching user and group names. The parent is 0770 with this user's real
	// gid, so only the -group comparison can refuse it. A control run with a
	// 0700 parent must succeed first, which shows the stub and the ancestors
	// of the temp dir are accepted.
	t.Run("missing env file, parent group-writable, id reports another primary group", func(t *testing.T) {
		stub := t.TempDir()
		fake := unusedID(os.Getgid())
		script := "#!/bin/sh\ncase $1 in\n-un|-gn) echo same ;;\n-g) echo " + strconv.Itoa(fake) + " ;;\n*) exec /usr/bin/id \"$@\" ;;\nesac\n"
		if err := os.WriteFile(filepath.Join(stub, "id"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		env := append(append([]string{}, common...), "PATH="+stub+":/usr/bin:/bin")
		// The ancestors of the temp dir must pass the ancestor check with the
		// fake private gid, so prefer /tmp (sticky) over a TMPDIR that may be
		// group-writable.
		mk := func(mode os.FileMode) string {
			d, err := os.MkdirTemp("/tmp", "envsh-idstub-")
			if err != nil {
				d = t.TempDir()
			} else {
				t.Cleanup(func() { os.RemoveAll(d) })
			}
			if err := os.Chmod(d, mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chown(d, -1, os.Getgid()); err != nil {
				t.Fatal(err)
			}
			return d
		}
		ctl := filepath.Join(mk(0o700), "env")
		mustClean(t, runEnvSh(t, plug, proj, append(env, "CLAUDE_ENV_FILE="+ctl)))
		if _, err := os.Lstat(ctl); err != nil {
			t.Skipf("control run with a 0700 parent wrote nothing (an ancestor of %s is not accepted): %v", filepath.Dir(ctl), err)
		}
		d := mk(0o770)
		mustClean(t, runEnvSh(t, plug, proj, append(env, "CLAUDE_ENV_FILE="+filepath.Join(d, "env"))))
		if ents, _ := os.ReadDir(d); len(ents) != 0 {
			t.Errorf("env.sh created %d entries in a parent group-writable by gid %d, not the reported primary gid %d", len(ents), os.Getgid(), fake)
		}
	})

	// A uid with no user or group name (a container run with a numeric
	// --user) loses only the private-group allowance: a 0700 parent is still
	// accepted (PLUGIN-99 security finding M1).
	t.Run("missing env file, id has no user or group name", func(t *testing.T) {
		stub := t.TempDir()
		script := "#!/bin/sh\ncase $1 in\n-un|-gn) echo 'id: cannot find name' >&2; exit 1 ;;\n*) exec /usr/bin/id \"$@\" ;;\nesac\n"
		if err := os.WriteFile(filepath.Join(stub, "id"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		d, err := os.MkdirTemp("/tmp", "envsh-noname-")
		if err != nil {
			t.Skipf("no /tmp: %v", err)
		}
		t.Cleanup(func() { os.RemoveAll(d) })
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(d, "env")
		mustClean(t, runEnvSh(t, plug, proj, append(append([]string{}, common...), "PATH="+stub+":/usr/bin:/bin", "CLAUDE_ENV_FILE="+f)))
		if _, err := os.Lstat(f); err != nil {
			t.Fatalf("env.sh refused a 0700 parent when id has no names: %v", err)
		}
		assertSourced(t, f, storeDir)
	})

	// The walk keeps a trailing newline in a directory name: a 0777
	// "N\n" must not be checked as its 0755 sibling "N" (PLUGIN-99 security
	// finding L2).
	t.Run("missing env file, ancestor name ends in a newline", func(t *testing.T) {
		base := t.TempDir()
		if err := os.Mkdir(filepath.Join(base, "N"), 0o755); err != nil {
			t.Fatal(err)
		}
		bad := filepath.Join(base, "N\n")
		if err := os.Mkdir(bad, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(bad, 0o777); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(bad, "p")
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+filepath.Join(p, "env"))))
		if ents, _ := os.ReadDir(p); len(ents) != 0 {
			t.Errorf("env.sh created %d entries under a 0777 ancestor whose name ends in a newline", len(ents))
		}
	})

	// PLUGIN-99 L5: every directory above the parent is checked. Another user
	// who can write an ancestor could rename the parent away and put their
	// own in its place between the checks and the write.
	nested := func(t *testing.T, top string) string {
		p := filepath.Join(top, "p")
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	t.Run("missing env file, ancestor other-writable", func(t *testing.T) {
		p := nested(t, chmodDir(t, 0o777))
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+filepath.Join(p, "env"))))
		if ents, _ := os.ReadDir(p); len(ents) != 0 {
			t.Errorf("env.sh created %d entries under a 0777 ancestor", len(ents))
		}
	})

	t.Run("existing env file, ancestor other-writable", func(t *testing.T) {
		f := filepath.Join(nested(t, chmodDir(t, 0o777)), "env")
		if err := os.WriteFile(f, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		if got := readFile(t, f); got != "" {
			t.Errorf("env.sh wrote to an env file under a 0777 ancestor:\n%s", got)
		}
	})

	// A sticky other-writable ancestor (like /tmp) is accepted: others
	// cannot rename entries they do not own there.
	t.Run("missing env file, ancestor other-writable and sticky", func(t *testing.T) {
		f := filepath.Join(nested(t, chmodDir(t, 0o777|os.ModeSticky)), "env")
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		if _, err := os.Lstat(f); err != nil {
			t.Fatalf("env.sh refused a parent under a sticky ancestor: %v", err)
		}
		assertSourced(t, f, storeDir)
	})

	// A symlinked ancestor (for example /home/<user> -> /mnt/...) is
	// accepted when its target is safe, and refused when the target's
	// directory is writable by others.
	t.Run("missing env file, ancestor symlink to a safe directory", func(t *testing.T) {
		target := t.TempDir()
		nested(t, target)
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(link, "p", "env")
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		if _, err := os.Lstat(f); err != nil {
			t.Fatalf("env.sh refused a parent under a symlinked safe ancestor: %v", err)
		}
		assertSourced(t, f, storeDir)
	})

	t.Run("missing env file, ancestor symlink into an other-writable directory", func(t *testing.T) {
		unsafe := chmodDir(t, 0o777)
		top := filepath.Join(unsafe, "top")
		if err := os.Mkdir(top, 0o700); err != nil {
			t.Fatal(err)
		}
		p := nested(t, top)
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(top, link); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+filepath.Join(link, "p", "env"))))
		if ents, _ := os.ReadDir(p); len(ents) != 0 {
			t.Errorf("env.sh created %d entries through a symlink into a 0777 directory", len(ents))
		}
	})

	// The physical path here is all safe; only the symlink w, which sits in
	// a 0777 directory and could be repointed, is unsafe. The walk follows
	// the link's target text, not just the resolved path.
	t.Run("missing env file, symlink chain through an other-writable directory", func(t *testing.T) {
		safe := t.TempDir()
		nested(t, safe)
		unsafe := chmodDir(t, 0o777)
		w := filepath.Join(unsafe, "w")
		if err := os.Symlink(safe, w); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(w, link); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+filepath.Join(link, "p", "env"))))
		if ents, _ := os.ReadDir(filepath.Join(safe, "p")); len(ents) != 0 {
			t.Errorf("env.sh created %d entries through a symlink in a 0777 directory", len(ents))
		}
	})

	// PLUGIN-99 L8: a relative parent named like a find operator or option
	// is passed to find as ./<name>.
	for _, name := range []string{"!", "(", ")", "-x"} {
		name := name
		t.Run("relative env file under "+name, func(t *testing.T) {
			base := t.TempDir()
			if err := os.Mkdir(filepath.Join(base, name), 0o700); err != nil {
				t.Fatal(err)
			}
			mustClean(t, runEnvShIn(t, base, plug, proj, append(common, "CLAUDE_ENV_FILE="+name+"/env")))
			f := filepath.Join(base, name, "env")
			if _, err := os.Lstat(f); err != nil {
				t.Fatalf("env.sh refused the relative parent %q: %v", name, err)
			}
			assertSourced(t, f, storeDir)
		})
	}

	// PLUGIN-99 L6: an existing env file owned by another user is refused.
	// Only root can create one in a directory this user owns.
	t.Run("existing env file owned by another user", func(t *testing.T) {
		if os.Geteuid() != 0 {
			t.Skip("only root can give a file another owner")
		}
		f := newEnvFile(t)
		if err := os.Chown(f, unusedID(os.Getuid()), -1); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		if got := readFile(t, f); got != "" {
			t.Errorf("env.sh wrote to an env file owned by another user:\n%s", got)
		}
	})

	t.Run("appends after existing content", func(t *testing.T) {
		f := newEnvFile(t)
		if err := os.WriteFile(f, []byte("export OTHER=1"), 0o600); err != nil {
			t.Fatal(err)
		}
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f)))
		got := readFile(t, f)
		if !strings.HasPrefix(got, "export OTHER=1\nexport AGENT_BUS_IDENTITY=") {
			t.Errorf("existing content not preserved on its own line:\n%s", got)
		}
		assertSourced(t, f, storeDir)
	})

	t.Run("conflicting AGENT_BUS_IDENTITY", func(t *testing.T) {
		f := newEnvFile(t)
		mustClean(t, runEnvSh(t, plug, proj, append(common, "CLAUDE_ENV_FILE="+f, "AGENT_BUS_IDENTITY="+t.TempDir())))
		if got := readFile(t, f); got != "" {
			t.Errorf("env file = %q, want empty when AGENT_BUS_IDENTITY names another store", got)
		}
	})
}

// unusedID returns a numeric id other than mine, for chown and the id stub.
func unusedID(mine int) int {
	if mine == 54321 {
		return 54322
	}
	return 54321
}

// assertSourced sources the env file in a clean sh and checks the two values.
func assertSourced(t *testing.T, f, storeDir string) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", `. "$1" && printf '%s\n%s' "$AGENT_BUS_IDENTITY" "$AGENT_BUS_PERSIST_SESSION"`, "sh", f)
	cmd.Env = []string{"PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sourcing the env file: %v\n%s", err, out)
	}
	want := storeDir + "\n1"
	if string(out) != want {
		t.Errorf("sourced values = %q, want %q", out, want)
	}
}

// projectStoreDir asks the built CLI for the project's store directory. With
// nothing enrolled, whoami --json exits 3 and still reports store_dir.
func projectStoreDir(t *testing.T, bin, proj string, env []string) string {
	t.Helper()
	cmd := exec.Command(bin, "whoami", "--project-scope", proj, "--json")
	cmd.Env = env
	out, _ := cmd.Output()
	var v struct {
		StoreDir string `json:"store_dir"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &v); err != nil || v.StoreDir == "" {
		t.Fatalf("whoami --json gave no store_dir: %v\n%s", err, out)
	}
	return v.StoreDir
}

// seedIdentity stores one current identity in dir through the exported
// client.Store API, as cmd/agent-busctl's tests do. No bus is contacted.
func seedIdentity(t *testing.T, dir string) {
	t.Helper()
	s, err := client.OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	cred := client.Credential{
		Identity: client.Identity{
			AgentID:    "bus-x.agent-1",
			BusID:      "bus-x",
			Name:       "agent",
			BusURL:     "https://127.0.0.1:1",
			PublicKey:  "cHVi",
			EnrolledAt: "2026-08-02T00:00:00Z",
		},
		PrivateKeySeed: "c2VlZA==",
	}
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
}
