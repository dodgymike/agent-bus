package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// TestAgentNamesNeutralised is PLUGIN-8's proof: an agent name is free text,
// so human output (whoami, agents table) must not carry ESC, other control
// characters or bidi overrides, and --json stays the raw name.
func TestAgentNamesNeutralised(t *testing.T) {
	const hostile = "evil\x1b[2J\x07‮live\r\u009bx"
	bad := func(s string) bool { return strings.ContainsAny(s, "\x1b\x07\r\u009b‮") }

	t.Run("agents table", func(t *testing.T) {
		var b bytes.Buffer
		writeAgentTable(&b, []client.AgentSummary{
			{AgentID: "bus-x.a-1", BusID: "bus-x", Name: hostile, EnrolledAt: "2026-08-02T00:00:00Z"},
			{AgentID: "bus-x.b-2", BusID: "bus-x", Name: "bob", EnrolledAt: "2026-08-02T00:00:00Z"},
		}, 200)
		out := b.String()
		if bad(out) {
			t.Fatalf("table carries control/bidi characters: %q", out)
		}
		if !strings.Contains(out, "evil") || !strings.Contains(out, "live") {
			t.Fatalf("table lost visible name text: %q", out)
		}
		// Column width comes from the sanitised name, so the BUS column
		// starts at the same offset on both rows.
		var hl, bl string
		for _, l := range strings.Split(out, "\n") {
			if strings.Contains(l, "a-1") {
				hl = l
			}
			if strings.Contains(l, "bob") {
				bl = l
			}
		}
		if hl == "" || bl == "" || strings.Index(hl, "bus-x") < 0 ||
			strings.LastIndex(hl, "bus-x") != strings.LastIndex(bl, "bus-x") {
			t.Fatalf("columns misaligned:\n%s", out)
		}
	})

	t.Run("whoami", func(t *testing.T) {
		dir := t.TempDir()
		s, err := client.OpenStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		cred := client.Credential{
			Identity: client.Identity{
				AgentID: "bus-x.h-1", BusID: "bus-x", Name: hostile, BusURL: "http://127.0.0.1:1",
				PublicKey: "cHVi", EnrolledAt: "2026-08-02T00:00:00Z",
			},
			PrivateKeySeed: "c2VlZA==",
		}
		if err := s.PromotePending("", cred, true); err != nil {
			t.Fatal(err)
		}
		none := func(string) (string, bool) { return "", false }
		var so, se bytes.Buffer
		if code := run(context.Background(), []string{"--identity", dir, "whoami"}, &so, &se, none); code != client.ExitOK {
			t.Fatalf("whoami = %d; %q", code, se.String())
		}
		if bad(so.String()) || !strings.Contains(so.String(), "evil") {
			t.Fatalf("whoami human output unsafe or lost text: %q", so.String())
		}
		so.Reset()
		if code := run(context.Background(), []string{"--identity", dir, "whoami", "--json"}, &so, &se, none); code != client.ExitOK {
			t.Fatalf("whoami --json = %d", code)
		}
		var m map[string]interface{}
		if err := json.Unmarshal(so.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		if m["name"] != hostile {
			t.Fatalf("--json name = %q, want raw", m["name"])
		}
	})

	t.Run("whoami --all pending enrolment", func(t *testing.T) {
		dir := t.TempDir()
		s, err := client.OpenStore(dir)
		if err != nil {
			t.Fatal(err)
		}
		cred := client.Credential{
			Identity: client.Identity{
				AgentID: "bus-x.h-1", BusID: "bus-x", Name: "ok", BusURL: "http://127.0.0.1:1",
				PublicKey: "cHVi", EnrolledAt: "2026-08-02T00:00:00Z",
			},
			PrivateKeySeed: "c2VlZA==",
		}
		if err := s.PromotePending("", cred, true); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(s.Path())
		if err != nil {
			t.Fatal(err)
		}
		var d map[string]interface{}
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		mk := func(inv string) map[string]interface{} {
			p := map[string]interface{}{
				"idempotency_key": "k-" + inv, "name": hostile, "bus_url": "https://127.0.0.1:1",
				"private_key_seed": "c2VlZA==", "created_at": time.Now().UTC().Format(time.RFC3339),
			}
			if inv != "" {
				p["invite_id"] = "inv1"
			}
			return p
		}
		d["pending"] = []interface{}{mk(""), mk("x")}
		raw, _ = json.Marshal(d)
		if err := os.WriteFile(s.Path(), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		none := func(string) (string, bool) { return "", false }
		var so, se bytes.Buffer
		if code := run(context.Background(), []string{"--identity", dir, "whoami", "--all"}, &so, &se, none); code != client.ExitOK {
			t.Fatalf("whoami --all = %d; %q", code, se.String())
		}
		out := so.String()
		if strings.Count(out, "evil") < 4 {
			t.Fatalf("expected the name on 4 lines (list + resume x2 forms): %q", out)
		}
		if bad(out) {
			t.Fatalf("pending-enrolment output unsafe: %q", out)
		}
	})
}
