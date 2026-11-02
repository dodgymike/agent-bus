package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-11: the global --project-scope <dir> flag.
//
// These tests set XDG_CONFIG_HOME with t.Setenv, so they are NOT parallel:
// the scope's base is client.DefaultIdentityDir, which reads the process
// environment on purpose (it must resolve exactly as the default store does).

func projectScopeRun(t *testing.T, lookupEnv func(string) (string, bool), args ...string) cliResult {
	t.Helper()
	if lookupEnv == nil {
		lookupEnv = emptyEnv
	}
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, &stdout, &stderr, lookupEnv)
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

func projectScopeEnrol(t *testing.T, scopeFlagFirst bool, proj string) cliResult {
	t.Helper()
	bus := newCLIInviteBus(t)
	path := writeInviteFile(t, cliInviteBlob(t, bus.URL()), 0o600)
	args := []string{"enrol", "--invite-file", path, "--name", "planner", "--json"}
	if scopeFlagFirst {
		args = append([]string{"--project-scope", proj}, args...)
	} else {
		args = append(args, "--project-scope", proj)
	}
	return projectScopeRun(t, nil, args...)
}

func TestProjectScopeEnrolThenWhoamiAgree(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	proj := t.TempDir()

	res := projectScopeEnrol(t, true, proj)
	if res.Code != client.ExitOK {
		t.Fatalf("enrol --project-scope exited %d; stdout=%q stderr=%q", res.Code, res.Stdout, res.Stderr)
	}

	// The global flag is accepted AFTER the command name too.
	who := projectScopeRun(t, nil, "whoami", "--json", "--project-scope", proj)
	if who.Code != client.ExitOK {
		t.Fatalf("whoami --project-scope exited %d; stdout=%q stderr=%q", who.Code, who.Stdout, who.Stderr)
	}
	var parsed map[string]interface{}
	if err := json.Unmarshal([]byte(who.Stdout), &parsed); err != nil {
		t.Fatalf("whoami stdout not JSON: %v (%q)", err, who.Stdout)
	}
	if got, _ := parsed["agent_id"].(string); got != "bus-testbus.planner-1" {
		t.Fatalf("whoami agent_id = %q, want the id enrol stored, bus-testbus.planner-1", got)
	}

	// The store is where the contract says, created 0700, and holds the
	// credential: whoami via --identity on that exact path agrees.
	want, err := client.ProjectScopeDir(proj)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(want, filepath.Join(cfg, "agent-bus", "projects")+string(filepath.Separator)) {
		t.Fatalf("scope store %s is not under $XDG_CONFIG_HOME/agent-bus/projects", want)
	}
	info, err := os.Stat(want)
	if err != nil {
		t.Fatalf("scope store was not created: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("scope store mode %#o, want 0700", perm)
	}
	direct := projectScopeRun(t, nil, "--identity", want, "whoami", "--json")
	if direct.Code != client.ExitOK || !strings.Contains(direct.Stdout, "bus-testbus.planner-1") {
		t.Fatalf("whoami --identity <scope store> = %d %q, want the same identity", direct.Code, direct.Stdout)
	}

	// The default store was NOT written.
	if _, err := os.Stat(filepath.Join(cfg, "agent-bus", "identities.json")); err == nil {
		t.Fatalf("enrol --project-scope also wrote the default store")
	}
}

func TestProjectScopeTwoDirectoriesTwoStores(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	a, b := t.TempDir(), t.TempDir()
	if res := projectScopeEnrol(t, true, a); res.Code != client.ExitOK {
		t.Fatalf("enrol in a exited %d: %s", res.Code, res.Stderr)
	}
	// b has nothing enrolled: whoami there finds no identity.
	res := projectScopeRun(t, nil, "--project-scope", b, "whoami", "--json")
	if res.Code != client.ExitConfig {
		t.Fatalf("whoami in an unenrolled scope exited %d, want %d; stdout=%q", res.Code, client.ExitConfig, res.Stdout)
	}
	da, _ := client.ProjectScopeDir(a)
	db, _ := client.ProjectScopeDir(b)
	if da == db {
		t.Fatalf("two directories share the store %s", da)
	}
}

func TestProjectScopeSymlinkSelectsSameStore(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if res := projectScopeEnrol(t, false, real); res.Code != client.ExitOK {
		t.Fatalf("enrol exited %d: %s", res.Code, res.Stderr)
	}
	res := projectScopeRun(t, nil, "--project-scope", link, "whoami", "--json")
	if res.Code != client.ExitOK || !strings.Contains(res.Stdout, "bus-testbus.planner-1") {
		t.Fatalf("whoami through the symlink = %d %q %q, want the identity enrolled at the target", res.Code, res.Stdout, res.Stderr)
	}
}

func TestProjectScopeConflictsAreRefused(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	proj := t.TempDir()
	scope, err := client.ProjectScopeDir(proj)
	if err != nil {
		t.Fatal(err)
	}
	envIdentity := func(v string) func(string) (string, bool) {
		return func(k string) (string, bool) {
			if k == client.EnvIdentityDir {
				return v, true
			}
			return "", false
		}
	}

	refused := []struct {
		name string
		env  func(string) (string, bool)
		args []string
	}{
		{"--identity before", nil, []string{"--identity", t.TempDir(), "--project-scope", proj, "whoami"}},
		{"--identity after", nil, []string{"whoami", "--project-scope", proj, "--identity", t.TempDir()}},
		{"--identity naming the scope store itself", nil, []string{"--identity", scope, "--project-scope", proj, "whoami"}},
		{"AGENT_BUS_IDENTITY names a different store", envIdentity(t.TempDir()), []string{"--project-scope", proj, "whoami"}},
		{"missing directory", nil, []string{"--project-scope", filepath.Join(proj, "absent"), "whoami"}},
		// An EMPTY value is a given flag, not an absent one. Read as absent it
		// would fall back to the global store with no error (security finding,
		// 2026-11-02) — `--project-scope "$UNSET_VAR"` is the shape that hits it.
		{"empty --project-scope before", nil, []string{"--project-scope", "", "whoami"}},
		{"empty --project-scope after", nil, []string{"whoami", "--project-scope="}},
		{"empty --identity with --project-scope", nil, []string{"--identity=", "--project-scope", proj, "whoami"}},
	}
	for _, c := range refused {
		t.Run(c.name, func(t *testing.T) {
			res := projectScopeRun(t, c.env, append(c.args, "--json")...)
			if res.Code != client.ExitUsage {
				t.Fatalf("exit %d, want %d (usage); stdout=%q stderr=%q", res.Code, client.ExitUsage, res.Stdout, res.Stderr)
			}
			if !strings.Contains(res.Stdout, "project-scope") {
				t.Fatalf("the refusal does not name --project-scope: %q", res.Stdout)
			}
		})
	}

	// Agreement is not a conflict: AGENT_BUS_IDENTITY naming the scope's own
	// store reaches the store (exit 3, nothing enrolled), not a usage error.
	res := projectScopeRun(t, envIdentity(scope), "--project-scope", proj, "whoami", "--json")
	if res.Code != client.ExitConfig {
		t.Fatalf("AGENT_BUS_IDENTITY == scope store: exit %d, want %d; stdout=%q", res.Code, client.ExitConfig, res.Stdout)
	}
	// And an empty AGENT_BUS_IDENTITY is treated as unset.
	res = projectScopeRun(t, envIdentity(""), "--project-scope", proj, "whoami", "--json")
	if res.Code != client.ExitConfig {
		t.Fatalf("empty AGENT_BUS_IDENTITY: exit %d, want %d; stdout=%q", res.Code, client.ExitConfig, res.Stdout)
	}
}
