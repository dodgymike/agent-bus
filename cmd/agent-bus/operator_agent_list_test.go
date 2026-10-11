package main

// TUI-36: `agent-bus operator agent list`, proven against the COMPILED binary
// and a REAL running bus (argv dispatch, flag parsing, client.Operator's
// pinned mutual TLS, GET /v1/operator/agents). Tests here are named
// TestOperatorListAgents* (the task's proof pattern). The removal-text tests
// (TestOperatorRemoveAgentWording*) cover TUI-33-FU-REMOVE-WORDING-FU-CLI and
// -FU-SESSIONCOUNT.

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// TestOperatorListAgentsOnline: two agents enrol; the operator lists both by
// their fully-qualified ids; after one is removed the list no longer has it;
// the text output names each id; nothing in the output is key material.
func TestOperatorListAgentsOnline(t *testing.T) {
	bin := buildAgentBusBinary(t)
	dir, _ := operatorDataDir(t)
	run := func(args ...string) (string, string, int) {
		t.Helper()
		return runBinaryEnv(t, bin, nil, args...)
	}

	identityDir := filepath.Join(t.TempDir(), "operator-identity")
	out, errOut, code := run("operator", "keygen", "-identity-dir", identityDir, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator keygen exit = %d\n%s\n%s", code, out, errOut)
	}
	var kg operatorKeygenResult
	if err := json.Unmarshal([]byte(out), &kg); err != nil {
		t.Fatalf("keygen -json: %v\n%s", err, out)
	}
	out, errOut, code = run("operator", "add", "-data-dir", dir, "-name", "lister",
		"-auth-pub", kg.AuthPublicKey, "-cert-fingerprint", kg.CertFingerprint, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add exit = %d\n%s\n%s", code, out, errOut)
	}
	operatorID := onlyOperatorID(t, out)
	busFP, _ := decodeOperatorJSON(t, out)["bus_cert_fingerprint"].(string)
	if busFP == "" {
		t.Fatalf("operator add printed no bus_cert_fingerprint:\n%s", out)
	}
	e2ePrepareInvites(t, dir, 3)

	seedSuffixFloorsFile(t, dir)
	proc := startServer(t, dir)
	addr := proc.awaitServerStarted(t)
	alpha := enrolNewAgent(t, dir, addr, "alpha")
	beta := enrolNewAgent(t, dir, addr, "beta")

	conn := []string{"-bus-url", busURL(addr, ""), "-bus-fingerprint", busFP, "-operator-id", operatorID, "-identity-dir", identityDir}
	list := func(extra ...string) (string, string, int) {
		t.Helper()
		return run(append(append([]string{"operator", "agent", "list"}, conn...), extra...)...)
	}
	listIDs := func() []string {
		t.Helper()
		out, errOut, code := list("-json")
		if code != exitOperatorOK {
			t.Fatalf("operator agent list -json exit = %d\n%s\n%s\n%s", code, out, errOut, proc.stderr())
		}
		var doc operatorAgentListResult
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatalf("operator agent list -json is not one JSON object: %v\n%s", err, out)
		}
		if !doc.OK || doc.Count != len(doc.Agents) {
			t.Fatalf("list -json ok=%v count=%d agents=%d:\n%s", doc.OK, doc.Count, len(doc.Agents), out)
		}
		var ids []string
		for _, a := range doc.Agents {
			if a.Name == "" || a.EnrolledAt == "" {
				t.Fatalf("an agent lacks a name or enrolled_at:\n%s", out)
			}
			ids = append(ids, a.AgentID)
		}
		if strings.Contains(out, kg.AuthPublicKey) || strings.Contains(out, kg.CertFingerprint) {
			t.Fatalf("the list output carries operator key material:\n%s", out)
		}
		return ids
	}

	want := []string{alpha.id, beta.id}
	if alpha.id > beta.id {
		want = []string{beta.id, alpha.id}
	}
	if got := listIDs(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("listed %q, want %q", got, want)
	}

	out, errOut, code = list()
	if code != exitOperatorOK {
		t.Fatalf("operator agent list exit = %d\n%s\n%s", code, out, errOut)
	}
	for _, id := range want {
		if !strings.Contains(out, id+"  name ") {
			t.Fatalf("text output lacks a line for %s:\n%s", id, out)
		}
	}

	out, errOut, code = run(append(append([]string{"operator", "agent", "remove"}, conn...), "-id", alpha.id, "-reason", "list e2e")...)
	if code != exitOperatorOK {
		t.Fatalf("remove exit = %d\n%s\n%s", code, out, errOut)
	}
	if got := listIDs(); strings.Join(got, ",") != beta.id {
		t.Fatalf("after removing %s, listed %q, want only %s", alpha.id, got, beta.id)
	}
}

// TestOperatorListAgentsCLIUsage: a stray argument is a usage error (exit 2)
// before any connection; -h prints the usage naming list.
func TestOperatorListAgentsCLIUsage(t *testing.T) {
	var stdout, stderr strings.Builder
	if code := runOperatorAgent([]string{"list", "stray"}, &stdout, &stderr); code != exitOperatorUsage {
		t.Fatalf("list stray exit = %d, want %d\n%s\n%s", code, exitOperatorUsage, stdout.String(), stderr.String())
	}
	stdout.Reset()
	if code := runOperatorAgent([]string{"list", "-h"}, &stdout, &stderr); code != exitOperatorOK {
		t.Fatalf("list -h exit = %d, want 0", code)
	}
	if !strings.Contains(stdout.String(), "agent-bus operator agent list <connection flags> [-json]") {
		t.Fatalf("list -h does not show the list usage line:\n%s", stdout.String())
	}
}

// TestOperatorRemoveAgentWordingDistinguishesReplays: each removal outcome
// reads as what happened. A replay of an attempt that found the agent already
// gone does not claim a removal or "dropped then"; a nonzero session count on
// an already-removed answer is reported, and a zero count is not mentioned.
func TestOperatorRemoveAgentWordingDistinguishesReplays(t *testing.T) {
	at := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	base := client.OperatorAgentRemoved{AgentID: "bus-x.gone-1", RemovedAt: at, IdempotencyKey: "k-1"}
	with := func(f func(*client.OperatorAgentRemoved)) client.OperatorAgentRemoved {
		r := base
		f(&r)
		return r
	}
	for _, c := range []struct {
		name      string
		res       client.OperatorAgentRemoved
		want, not []string
	}{
		{"removed", with(func(r *client.OperatorAgentRemoved) { r.SessionsDropped = 2 }),
			[]string{"Removed bus-x.gone-1 from the roster", "dropped 2 session(s)"}, []string{"replays", "already"}},
		{"replay of a removal", with(func(r *client.OperatorAgentRemoved) { r.Replayed, r.SessionsDropped = true, 2 }),
			[]string{"was already removed at", "(2 session(s) dropped then)"}, []string{"left the roster"}},
		{"replay of an already-removed answer", with(func(r *client.OperatorAgentRemoved) { r.Replayed, r.AlreadyRemoved = true, true }),
			[]string{"replays an earlier attempt", "had already left the roster", "that attempt wrote nothing"},
			[]string{"dropped then", "was already removed", "session(s)"}},
		{"replay of an already-removed answer that swept sessions", with(func(r *client.OperatorAgentRemoved) {
			r.Replayed, r.AlreadyRemoved, r.SessionsDropped = true, true, 3
		}), []string{"replays an earlier attempt", "That attempt dropped 3 session(s)"}, []string{"dropped then"}},
		{"already removed", with(func(r *client.OperatorAgentRemoved) { r.AlreadyRemoved = true }),
			[]string{"had already left the roster", "nothing was written.", "idempotency key: k-1"}, []string{"session(s)", "replays"}},
		{"already removed with a session sweep", with(func(r *client.OperatorAgentRemoved) { r.AlreadyRemoved, r.SessionsDropped = true, 1 }),
			[]string{"had already left the roster", "The bus dropped 1 session(s) the agent still held."}, []string{"replays"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := removeAgentText(c.res)
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("text lacks %q:\n%s", w, got)
				}
			}
			for _, n := range c.not {
				if strings.Contains(got, n) {
					t.Errorf("text contains %q:\n%s", n, got)
				}
			}
		})
	}
}
