package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-85: a project's Claude Code settings set AGENT_BUS_IDENTITY to a
// store other than the one --project-scope selects. The refusal (exit 2 for
// ordinary commands) stays; what changes is that the plugin's entry points
// make it visible and actionable without printing a store path:
//
//   - `inbox --hook-context SessionStart` emits one hook JSON object whose
//     systemMessage names the variable, the settings file as the usual cause,
//     and the fixes (remove it, or the user-run `agent-busctl adopt`);
//   - the other hook events stay silent on stdout (no notice on every prompt);
//   - `watch --signal` (the wake monitor) prints exactly one stderr line and
//     exits 2, with nothing on stdout (every stdout line wakes the session);
//   - the plain CLI refusal keeps exit 2 and its remedy names the same fixes.
//
// These tests set XDG_CONFIG_HOME with t.Setenv, so they are not parallel.

type plugin85Fixture struct {
	proj, scope, other, cfg string
	env                     func(string) (string, bool)
}

func newPlugin85Fixture(t *testing.T) plugin85Fixture {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	proj := t.TempDir()
	scope, err := client.ProjectScopeDir(proj)
	if err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	return plugin85Fixture{
		proj: proj, scope: scope, other: other, cfg: cfg,
		env: func(k string) (string, bool) {
			if k == client.EnvIdentityDir {
				return other, true
			}
			return "", false
		},
	}
}

func (f plugin85Fixture) run(t *testing.T, stdin string, args ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runWithTTY(context.Background(), args, strings.NewReader(stdin), &stdout, &stderr, f.env, false, false)
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

// assertNoPath fails when text contains any directory of the fixture.
func (f plugin85Fixture) assertNoPath(t *testing.T, where, text string) {
	t.Helper()
	for name, p := range map[string]string{"project dir": f.proj, "project store": f.scope, "other store": f.other, "config dir": f.cfg} {
		if strings.Contains(text, p) {
			t.Fatalf("%s contains the %s %q: %q", where, name, p, text)
		}
	}
}

// assertRemedy fails unless text names the variable, the project settings as
// the cause, and both fixes.
func assertPlugin85Remedy(t *testing.T, where, text string) {
	t.Helper()
	for _, want := range []string{
		"AGENT_BUS_IDENTITY",
		"settings.local.json",
		"agent-busctl adopt",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("%s does not mention %q: %q", where, want, text)
		}
	}
}

func TestPlugin85SessionStartHookNamesSettingConflict(t *testing.T) {
	f := newPlugin85Fixture(t)
	res := f.run(t, "", "inbox", "--hook-context", "SessionStart", "--project-scope", f.proj)
	if res.Code != client.ExitOK {
		t.Fatalf("hook exited %d, want 0; stdout=%q stderr=%q", res.Code, res.Stdout, res.Stderr)
	}
	lines := strings.Split(strings.TrimSuffix(res.Stdout, "\n"), "\n")
	if res.Stdout == "" || len(lines) != 1 {
		t.Fatalf("SessionStart stdout = %q, want exactly one hook JSON object", res.Stdout)
	}
	var out struct {
		SystemMessage      string `json:"systemMessage"`
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &out); err != nil {
		t.Fatalf("stdout is not a hook JSON object: %v (%q)", err, res.Stdout)
	}
	assertPlugin85Remedy(t, "systemMessage", out.SystemMessage)
	if !strings.Contains(out.SystemMessage, "different") {
		t.Fatalf("systemMessage does not say the stores differ: %q", out.SystemMessage)
	}
	if out.HookSpecificOutput.HookEventName != "SessionStart" || out.HookSpecificOutput.AdditionalContext == "" {
		t.Fatalf("no SessionStart additionalContext: %+v", out.HookSpecificOutput)
	}
	f.assertNoPath(t, "SessionStart stdout", res.Stdout)
	f.assertNoPath(t, "SessionStart stderr", res.Stderr)
	// The hook did not create the project store.
	plugin85AssertNoDir(t, f.scope)
}

func TestPlugin85OtherHookEventsStaySilent(t *testing.T) {
	f := newPlugin85Fixture(t)
	cases := []struct{ event, stdin string }{
		{"UserPromptSubmit", `{"hook_event_name":"UserPromptSubmit","permission_mode":"default","prompt":"hi"}`},
		{"Stop", `{"hook_event_name":"Stop","stop_hook_active":false}`},
	}
	for _, c := range cases {
		t.Run(c.event, func(t *testing.T) {
			res := f.run(t, c.stdin, "inbox", "--hook-context", c.event, "--project-scope", f.proj)
			if res.Code != client.ExitOK {
				t.Fatalf("exit %d, want 0; stderr=%q", res.Code, res.Stderr)
			}
			if res.Stdout != "" {
				t.Fatalf("%s wrote to stdout (it would repeat every prompt or continue the turn): %q", c.event, res.Stdout)
			}
			if !strings.Contains(res.Stderr, "names a different store") {
				t.Fatalf("stderr does not report the conflict: %q", res.Stderr)
			}
			f.assertNoPath(t, c.event+" stderr", res.Stderr)
		})
	}
}

func TestPlugin85WatchSignalOneLineNoPath(t *testing.T) {
	f := newPlugin85Fixture(t)
	// The monitor's own argument order (monitors.json: watch --signal
	// --project-scope <dir>) and the global-flag-first order.
	for name, args := range map[string][]string{
		"monitor order":     {"watch", "--signal", "--project-scope", f.proj},
		"global flag first": {"--project-scope", f.proj, "watch", "--signal"},
	} {
		t.Run(name, func(t *testing.T) { f.checkWatchSignal(t, args) })
	}
}

func (f plugin85Fixture) checkWatchSignal(t *testing.T, args []string) {
	t.Helper()
	res := f.run(t, "", args...)
	if res.Code != client.ExitUsage {
		t.Fatalf("watch --signal exited %d, want %d (the refusal stays); stderr=%q", res.Code, client.ExitUsage, res.Stderr)
	}
	if res.Stdout != "" {
		t.Fatalf("watch --signal wrote to stdout (each line wakes the session): %q", res.Stdout)
	}
	lines := strings.Split(strings.TrimSuffix(res.Stderr, "\n"), "\n")
	if res.Stderr == "" || len(lines) != 1 {
		t.Fatalf("stderr = %q, want exactly one line", res.Stderr)
	}
	if !strings.Contains(lines[0], "names a different store") {
		t.Fatalf("stderr line does not report the conflict: %q", lines[0])
	}
	assertPlugin85Remedy(t, "watch --signal stderr", lines[0])
	f.assertNoPath(t, "watch --signal stderr", res.Stderr)
	plugin85AssertNoDir(t, f.scope)
}

// plugin85AssertNoDir fails when dir exists. It is local so this file does not
// depend on another task's test helpers.
func plugin85AssertNoDir(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Lstat(dir); err == nil {
		t.Fatalf("%s was created", dir)
	}
}

func TestPlugin85PlainRefusalKeepsExit2AndNamesFix(t *testing.T) {
	f := newPlugin85Fixture(t)
	res := f.run(t, "", "--project-scope", f.proj, "whoami", "--json")
	if res.Code != client.ExitUsage {
		t.Fatalf("whoami exited %d, want %d; stdout=%q", res.Code, client.ExitUsage, res.Stdout)
	}
	var payload struct {
		Error  string `json:"error"`
		Remedy string `json:"remedy"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &payload); err != nil {
		t.Fatalf("stdout is not a JSON error: %v (%q)", err, res.Stdout)
	}
	if !strings.Contains(payload.Error, "names a different store") {
		t.Fatalf("error = %q", payload.Error)
	}
	assertPlugin85Remedy(t, "remedy", payload.Remedy)

	// The same store is still accepted: exit 3 (nothing enrolled), not 2.
	same := func(k string) (string, bool) {
		if k == client.EnvIdentityDir {
			return f.scope, true
		}
		return "", false
	}
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"--project-scope", f.proj, "whoami", "--json"}, &stdout, &stderr, same); code != client.ExitConfig {
		t.Fatalf("same store: exit %d, want %d; stdout=%q", code, client.ExitConfig, stdout.String())
	}
}
