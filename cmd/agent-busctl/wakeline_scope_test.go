package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-75-FU-PROJECT-SCOPE: the wake line names `agent-busctl inbox
// --wake-read` with no store flag and no path. In a plugin session the
// SessionStart hook env.sh exports AGENT_BUS_IDENTITY=<project store> to every
// Bash command, so the command the woken model runs reads the store that
// produced the wake, from whatever directory the session is in.
//
// These tests set XDG_CONFIG_HOME with t.Setenv, so they are NOT parallel
// (client.DefaultIdentityDir and ProjectScopeDir read the process environment).

// copyStoreFiles copies the regular files of a stub bus's store into dir, so
// dir holds the same credential.
func copyStoreFiles(t *testing.T, from, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(from, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func allowSenderIn(t *testing.T, dir, id string) {
	t.Helper()
	pinStubSender(t, dir, id) // PLUGIN-70: entries are bound to a pin
	s, err := client.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.AddAllowedSender(id); err != nil {
		t.Fatal(err)
	}
}

// TestWakeLineSelectsWakingStore is PLUGIN-75-FU-PROJECT-SCOPE's proof.
//
// Two enrolled stores: the project store (the plugin's, selected by
// --project-scope) holds agent-1 with one message from alice; the user's
// default store holds a DIFFERENT identity, other-1, with one message from
// alice whose body names the wrong store. Both allowlist alice. The Stop hook
// wakes from the project store. The command in its wake line is then run
// exactly as written, with the environment env.sh gives Bash commands
// (AGENT_BUS_IDENTITY=<project store>, AGENT_BUS_PERSIST_SESSION=1), in this
// test process's working directory, which is not the project directory: the
// model may have run `cd` since the session started.
//
// It must print the project store's message and not the default store's. A
// wake line that adds `--project-scope .` fails here: `.` then resolves to a
// different directory and the CLI refuses it (exit 2) because
// AGENT_BUS_IDENTITY names another store.
func TestWakeLineSelectsWakingStore(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	scoped, err := client.ProjectScopeDir(project)
	if err != nil {
		t.Fatalf("ProjectScopeDir: %v", err)
	}
	def, err := client.DefaultIdentityDir()
	if err != nil {
		t.Fatalf("DefaultIdentityDir: %v", err)
	}
	if client.SameStoreDir(scoped, def) {
		t.Fatalf("the project store and the default store are the same directory %s", def)
	}
	const alice = "bus-x.alice-1"
	const rightBody = "project store body from alice"
	const wrongBody = "WRONG STORE: default store body from alice"

	// The project store: agent-1, the identity that wakes.
	hp := newHookStub(t)
	hp.msgs = append(hp.msgs, stubMessage(1, alice, "bus-x.agent-1", rightBody))
	bp := newStubBus(t, "bus-x.agent-1", hp.handler)
	copyStoreFiles(t, bp.Dir, scoped)
	bp.mu.Lock()
	bp.PinDirs = append(bp.PinDirs, scoped)
	bp.mu.Unlock()
	allowSenderIn(t, scoped, alice)

	// The default store: another identity on another bus.
	hd := newHookStub(t)
	hd.msgs = append(hd.msgs, stubMessage(1, alice, "bus-x.other-1", wrongBody))
	bd := newStubBus(t, "bus-x.other-1", hd.handler)
	copyStoreFiles(t, bd.Dir, def)
	bd.mu.Lock()
	bd.PinDirs = append(bd.PinDirs, def)
	bd.mu.Unlock()
	allowSenderIn(t, def, alice)

	// The Stop hook as hooks.json runs it: --project-scope <project dir>, no
	// AGENT_BUS_* in its environment.
	var stdout, stderr bytes.Buffer
	code := runWithTTY(context.Background(),
		[]string{"inbox", "--hook-context", "Stop", "--project-scope", project},
		strings.NewReader(stopInactive), &stdout, &stderr, emptyEnv, false, false)
	out := decodeHook(t, cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()})
	if code != 0 || out == nil || out.HookSpecificOutput == nil {
		t.Fatalf("Stop hook: exit %d, no wake line\nstdout: %q\nstderr: %s", code, stdout.String(), stderr.String())
	}
	line := out.HookSpecificOutput.AdditionalContext

	// No path of any kind in model-visible text (PLUGIN-71).
	if strings.ContainsAny(line, `/\`) || strings.Contains(line, project) || strings.Contains(line, scoped) {
		t.Fatalf("the wake line carries a path: %q", line)
	}

	const pre, post = "Run ", " to read them."
	i, j := strings.Index(line, pre), strings.LastIndex(line, post)
	if i < 0 || j < i+len(pre) || j+len(post) != len(line) {
		t.Fatalf("the wake line does not end with %q<command>%q: %q", pre, post, line)
	}
	argv := strings.Fields(line[i+len(pre) : j])
	if len(argv) < 2 || argv[0] != "agent-busctl" {
		t.Fatalf("the wake line's command does not start with agent-busctl: %q", line)
	}
	argv = argv[1:]

	if wd, err := os.Getwd(); err != nil || client.SameStoreDir(wd, project) {
		t.Fatalf("the test must run the command outside the project directory (cwd %q, %v)", wd, err)
	}

	envShExports := map[string]string{
		client.EnvIdentityDir:       scoped,
		"AGENT_BUS_PERSIST_SESSION": "1",
	}
	lookup := func(k string) (string, bool) { v, ok := envShExports[k]; return v, ok }
	stdout.Reset()
	stderr.Reset()
	code = runWithTTY(context.Background(), argv, &noReadReader{t: t}, &stdout, &stderr, lookup, false, false)
	if code != 0 {
		t.Fatalf("%v with env.sh's AGENT_BUS_IDENTITY: exit %d, want 0\nstdout: %s\nstderr: %s", argv, code, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), `body: "`+rightBody+`"`) {
		t.Fatalf("%v did not print the waking store's message:\n%s\nstderr: %s", argv, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String()+stderr.String(), "WRONG STORE") {
		t.Fatalf("%v read the default store:\n%s\nstderr: %s", argv, stdout.String(), stderr.String())
	}
}
