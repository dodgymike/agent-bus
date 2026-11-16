package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

func whoamiFPStore(t *testing.T, seed string) (project string, s *client.Store) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	project = t.TempDir()
	dir, err := client.ProjectScopeDir(project)
	if err != nil {
		t.Fatal(err)
	}
	s, err = client.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	cred := client.Credential{
		Identity: client.Identity{
			AgentID: "bus-x.p-1", BusID: "bus-x", Name: "p", BusURL: "http://127.0.0.1:1",
			PublicKey: "cHVi", EnrolledAt: "2026-08-02T00:00:00Z",
		},
		PrivateKeySeed:   "c2VlZA==",
		MessagingKeySeed: seed,
	}
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatal(err)
	}
	return project, s
}

func snapshotDir(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	_ = filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			b, _ := os.ReadFile(p)
			out[p] = string(b)
		}
		return nil
	})
	return out
}

// TestWhoamiMessagingKeyFingerprint checks PLUGIN-54: whoami prints the
// fingerprint of the messaging key already in the credential, and says so
// explicitly (without minting) when there is none.
func TestWhoamiMessagingKeyFingerprint(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }
	runW := func(project string, extra ...string) (int, string, string) {
		var so, se bytes.Buffer
		args := append([]string{"--project-scope", project, "whoami"}, extra...)
		code := run(context.Background(), args, &so, &se, noEnv)
		return code, so.String(), se.String()
	}

	t.Run("key present", func(t *testing.T) {
		seed := bytes.Repeat([]byte{7}, ed25519.SeedSize)
		pub := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
		want := client.MessagingKeyFingerprint(pub)
		project, _ := whoamiFPStore(t, base64.StdEncoding.EncodeToString(seed))

		code, out, errOut := runW(project, "--json")
		if code != client.ExitOK {
			t.Fatalf("exit %d: %q %q", code, out, errOut)
		}
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatal(err)
		}
		if got, _ := m["messaging_key_fingerprint"].(string); got != want {
			t.Fatalf("messaging_key_fingerprint = %q, want %q", got, want)
		}
		code, out, _ = runW(project)
		if code != client.ExitOK || !strings.Contains(out, "msg key  "+want) {
			t.Fatalf("human output lacks fingerprint line: %q", out)
		}
	})

	t.Run("no key: stated, and nothing minted", func(t *testing.T) {
		project, s := whoamiFPStore(t, "")
		before := snapshotDir(t, s.Dir())

		code, out, _ := runW(project, "--json")
		if code != client.ExitOK {
			t.Fatalf("exit %d: %q", code, out)
		}
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatal(err)
		}
		if got, ok := m["messaging_key_fingerprint"].(string); !ok || got != "" {
			t.Fatalf("messaging_key_fingerprint = %v, want present and empty", m["messaging_key_fingerprint"])
		}
		code, out, _ = runW(project)
		if code != client.ExitOK || !strings.Contains(out, "msg key  none") {
			t.Fatalf("human output does not say there is no key: %q", out)
		}

		after := snapshotDir(t, s.Dir())
		if len(before) != len(after) {
			t.Fatalf("store files changed: before %d after %d", len(before), len(after))
		}
		for p, b := range before {
			if after[p] != b {
				t.Fatalf("whoami modified %s", p)
			}
		}
		cred, err := s.Resolve("")
		if err != nil || cred.MessagingKeySeed != "" {
			t.Fatalf("a messaging key was minted: err=%v", err)
		}
	})

	t.Run("damaged key: reported, whoami still succeeds", func(t *testing.T) {
		project, _ := whoamiFPStore(t, "!!not-base64!!")
		code, out, errOut := runW(project, "--json")
		if code != client.ExitOK {
			t.Fatalf("exit %d: %q %q", code, out, errOut)
		}
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(out), &m); err != nil {
			t.Fatal(err)
		}
		if e, _ := m["messaging_key_error"].(string); e == "" || strings.Contains(e, "not-base64") {
			t.Fatalf("messaging_key_error = %q", e)
		}
		if m["store_dir"] == "" || m["agent_id"] != "bus-x.p-1" {
			t.Fatalf("identity/store missing: %q", out)
		}
	})
}
