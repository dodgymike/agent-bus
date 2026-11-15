package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestWhoamiProjectScopeStoreDir checks PLUGIN-40: whoami reports the
// credential store directory it resolved, with --project-scope, both for an
// enrolled store and (exit 3, still carrying store_dir) before any enrolment.
func TestWhoamiProjectScopeStoreDir(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	want, err := client.ProjectScopeDir(project)
	if err != nil {
		t.Fatalf("ProjectScopeDir: %v", err)
	}
	noEnv := func(string) (string, bool) { return "", false }

	t.Run("no identity: exit 3 and store_dir in --json", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"--project-scope", project, "whoami", "--json"}, &stdout, &stderr, noEnv)
		if code != client.ExitConfig {
			t.Fatalf("exit = %d, want 3; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
			t.Fatalf("stdout is not one JSON object: %v (%q)", err, stdout.String())
		}
		if got, _ := parsed["store_dir"].(string); got != want {
			t.Fatalf("store_dir = %q, want %q", got, want)
		}
		if ok, _ := parsed["ok"].(bool); ok {
			t.Fatalf("ok = true for a failure")
		}
		if ec, _ := parsed["exit_code"].(float64); int(ec) != 3 {
			t.Fatalf("exit_code = %v, want 3", parsed["exit_code"])
		}
		if k, _ := parsed["kind"].(string); k == "" {
			t.Fatalf("kind missing: %q", stdout.String())
		}
	})

	t.Run("no identity: human output names the store", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"--project-scope", project, "whoami"}, &stdout, &stderr, noEnv)
		if code != client.ExitConfig {
			t.Fatalf("exit = %d, want 3", code)
		}
		if !strings.Contains(stderr.String(), want) {
			t.Fatalf("stderr %q does not name the store %q", stderr.String(), want)
		}
	})

	t.Run("enrolled: store_dir in --json and human", func(t *testing.T) {
		s, err := client.OpenStore(want)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		cred := client.Credential{
			Identity: client.Identity{
				AgentID: "bus-x.p-1", BusID: "bus-x", Name: "p", BusURL: "http://127.0.0.1:1",
				PublicKey: "cHVi", EnrolledAt: "2026-08-02T00:00:00Z",
			},
			PrivateKeySeed: "c2VlZA==",
		}
		if err := s.PromotePending("", cred, true); err != nil {
			t.Fatalf("PromotePending: %v", err)
		}
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"--project-scope", project, "whoami", "--json"}, &stdout, &stderr, noEnv)
		if code != client.ExitOK {
			t.Fatalf("exit = %d; stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
		var parsed map[string]interface{}
		if err := json.Unmarshal(stdout.Bytes(), &parsed); err != nil {
			t.Fatalf("not JSON: %v", err)
		}
		if got, _ := parsed["store_dir"].(string); got != want {
			t.Fatalf("store_dir = %q, want %q", got, want)
		}
		stdout.Reset()
		stderr.Reset()
		if code := run(context.Background(), []string{"--project-scope", project, "whoami"}, &stdout, &stderr, noEnv); code != 0 {
			t.Fatalf("human exit = %d", code)
		}
		if !strings.Contains(stdout.String(), "store    "+want) {
			t.Fatalf("human output lacks store line: %q", stdout.String())
		}
	})
}
