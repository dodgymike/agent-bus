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

// PLUGIN-87: the SessionStart status says the plugin runs a wake watcher only
// when --project-scope was given (the plugin's hooks always pass it), so the
// model does not start a second `watch --signal`.
func TestSessionStartWakeWatcherClause(t *testing.T) {
	// PLUGIN-142: the clause states what is configured. The old text said a
	// watcher was running, which was false where plugin monitors do not run
	// (the desktop app).
	const clause = "The agent-bus plugin is configured to wake this session when a wake-allowlisted sender writes: through a plugin monitor where this client runs plugin monitors, and through a background hook started at session start and after each turn. Do not start a wake watcher of your own."
	const falseClaim = "The plugin starts a wake watcher"

	t.Run("plugin path names the watcher", func(t *testing.T) {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t).handler)
		proj := t.TempDir()
		scope, err := client.ProjectScopeDir(proj)
		if err != nil {
			t.Fatal(err)
		}
		// Point the project's store at the enrolled stub store.
		if err := os.MkdirAll(filepath.Dir(scope), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(b.Dir, scope); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := runWithTTY(context.Background(),
			[]string{"--project-scope", proj, "--bus", b.srv.URL, "inbox", "--hook-context", "SessionStart"},
			strings.NewReader(""), &stdout, &stderr, emptyEnv, false, false)
		res := cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
		out := decodeHook(t, res)
		if out == nil || out.HookSpecificOutput == nil {
			t.Fatalf("no context: %+v", res)
		}
		if !strings.Contains(out.HookSpecificOutput.AdditionalContext, clause) {
			t.Fatalf("context lacks the watcher clause:\n%s", out.HookSpecificOutput.AdditionalContext)
		}
		if strings.Contains(out.HookSpecificOutput.AdditionalContext, falseClaim) {
			t.Fatalf("context asserts a running watcher, which is not known:\n%s", out.HookSpecificOutput.AdditionalContext)
		}
	})

	t.Run("no project scope says nothing about a watcher", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t).handler)
		out := decodeHook(t, hookRun(t, b, "SessionStart"))
		if out == nil || out.HookSpecificOutput == nil {
			t.Fatal("no context")
		}
		if ctx := out.HookSpecificOutput.AdditionalContext; strings.Contains(ctx, "wake watcher") {
			t.Fatalf("a hook run without --project-scope claims a watcher:\n%s", ctx)
		}
	})
}
