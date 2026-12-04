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

// PLUGIN-110: the store-selection refusals other than the identity conflict
// (PLUGIN-107) must not put a path or an environment value in --json errors,
// human errors or hook output. Covered: a --project-scope directory that does
// not exist or is a file, and a whitespace-only identity variable.
//
// These tests set XDG_CONFIG_HOME with t.Setenv, so they are not parallel.

func plugin110Run(t *testing.T, env func(string) (string, bool), args ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runWithTTY(context.Background(), args, strings.NewReader(""), &stdout, &stderr, env, false, false)
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

func plugin110NoEnv(string) (string, bool) { return "", false }

func TestPlugin110ProjectScopeRefusalHasNoPath(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	parent := filepath.Join(t.TempDir(), "plugin110-marker-dir")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(parent, "plugin110-marker-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(parent, "plugin110-marker-absent")
	assertNoPath := func(t *testing.T, where, text string) {
		t.Helper()
		if strings.Contains(text, "plugin110-marker") || strings.Contains(text, parent) || strings.Contains(text, cfg) {
			t.Fatalf("%s names a path: %q", where, text)
		}
	}
	for _, dir := range []string{missing, file} {
		t.Run(filepath.Base(dir), func(t *testing.T) {
			// --json: the failure object on stdout.
			res := plugin110Run(t, plugin110NoEnv, "--project-scope", dir, "whoami", "--json")
			if res.Code != client.ExitUsage {
				t.Fatalf("json: exit %d, want %d; stdout=%q stderr=%q", res.Code, client.ExitUsage, res.Stdout, res.Stderr)
			}
			var p client.ErrorPayload
			if err := json.Unmarshal([]byte(res.Stdout), &p); err != nil {
				t.Fatalf("json: stdout is not an error object: %v (%q)", err, res.Stdout)
			}
			if p.Kind != client.KindUsage || !strings.Contains(p.Error, "--project-scope") {
				t.Fatalf("json: payload = %+v, want kind usage naming --project-scope", p)
			}
			assertNoPath(t, "json stdout", res.Stdout)
			assertNoPath(t, "json stderr", res.Stderr)

			// Human: two lines on stderr.
			res = plugin110Run(t, plugin110NoEnv, "--project-scope", dir, "whoami")
			if res.Code != client.ExitUsage {
				t.Fatalf("human: exit %d, want %d", res.Code, client.ExitUsage)
			}
			assertNoPath(t, "human stderr", res.Stderr)

			// Hook mode prints the error with hookNote on stderr.
			res = plugin110Run(t, plugin110NoEnv, "inbox", "--hook-context", "SessionStart", "--project-scope", dir)
			if res.Code != client.ExitOK {
				t.Fatalf("hook: exit %d, want 0", res.Code)
			}
			if !strings.Contains(res.Stderr, "--project-scope") {
				t.Fatalf("hook: stderr does not report the refusal: %q", res.Stderr)
			}
			assertNoPath(t, "hook stdout", res.Stdout)
			assertNoPath(t, "hook stderr", res.Stderr)
		})
	}
}

// A whitespace-only identity variable is refused by client.New (OpenStore)
// with a fixed message. The value is whitespace, so the check is that the
// refusal stays exit 2, kind usage, and names no path.
func TestPlugin110WhitespaceIdentityVarRefusalHasNoPath(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", cfg)
	env := func(k string) (string, bool) {
		if k == client.EnvIdentityDir {
			return "  \t ", true
		}
		return "", false
	}
	res := plugin110Run(t, env, "whoami", "--json")
	if res.Code != client.ExitUsage {
		t.Fatalf("exit %d, want %d; stdout=%q stderr=%q", res.Code, client.ExitUsage, res.Stdout, res.Stderr)
	}
	var p client.ErrorPayload
	if err := json.Unmarshal([]byte(res.Stdout), &p); err != nil {
		t.Fatalf("stdout is not an error object: %v (%q)", err, res.Stdout)
	}
	if p.Kind != client.KindUsage || !strings.Contains(p.Error, "no credential store directory") {
		t.Fatalf("payload = %+v, want the usage refusal", p)
	}
	if strings.Contains(res.Stdout+res.Stderr, cfg) {
		t.Fatalf("output names the config dir: %q", res.Stdout+res.Stderr)
	}
}
