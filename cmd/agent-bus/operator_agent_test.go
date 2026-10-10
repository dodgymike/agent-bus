package main

// AUTH-7: `agent-bus operator agent clear-sessions`, proven against the
// COMPILED binary and a REAL running bus: argv dispatch in main(), the flag
// parsing in operator_agent.go, client.Operator's pinned mutual TLS, the
// server's operator ACTION route and the agent auth service. Every test here is
// named TestOperatorClearSessions* (the task's proof pattern).

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

func clearSessionsDoc(t *testing.T, out string) operatorClearSessionsResult {
	t.Helper()
	var doc operatorClearSessionsResult
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("operator agent clear-sessions -json is not one JSON object: %v\n%s", err, out)
	}
	if !doc.OK {
		t.Fatalf("operator agent clear-sessions -json ok=false:\n%s", out)
	}
	return doc
}

// TestOperatorClearSessionsOnline is AUTH-7's end-to-end acceptance test: an
// agent holds a session -> the operator clears it with the CLI -> the agent's
// next call is 401 -> the agent handshakes again and is served. The action is
// attributed in the bus log, idempotent, and refuses an unknown or unqualified
// agent with its documented exit code.
func TestOperatorClearSessionsOnline(t *testing.T) {
	bin := buildAgentBusBinary(t)
	dir, _ := operatorDataDir(t)

	run := func(args ...string) (string, string, int) {
		t.Helper()
		return runBinaryEnv(t, bin, nil, args...)
	}

	// --- operator identity and registration, bus stopped ---
	identityDir := filepath.Join(t.TempDir(), "operator-identity")
	out, errOut, code := run("operator", "keygen", "-identity-dir", identityDir, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator keygen exit = %d\n%s\n%s", code, out, errOut)
	}
	var kg operatorKeygenResult
	if err := json.Unmarshal([]byte(out), &kg); err != nil {
		t.Fatalf("keygen -json: %v\n%s", err, out)
	}
	out, errOut, code = run("operator", "add", "-data-dir", dir, "-name", "unsticker",
		"-auth-pub", kg.AuthPublicKey, "-cert-fingerprint", kg.CertFingerprint, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add exit = %d\n%s\n%s", code, out, errOut)
	}
	operatorID := onlyOperatorID(t, out)
	busFP, _ := decodeOperatorJSON(t, out)["bus_cert_fingerprint"].(string)
	if busFP == "" {
		t.Fatalf("operator add printed no bus_cert_fingerprint:\n%s", out)
	}
	e2ePrepareInvites(t, dir, 2)

	// --- start the bus; two agents each hold a session ---
	seedSuffixFloorsFile(t, dir)
	proc := startServer(t, dir)
	addr := proc.awaitServerStarted(t)
	stuck := enrolNewAgent(t, dir, addr, "elastic-agent")
	stuck.authenticate(t, dir, addr)
	bystander := enrolNewAgent(t, dir, addr, "bystander")
	bystander.authenticate(t, dir, addr)
	getAuthed(t, dir, addr, "/v1/agents", stuck.token, http.StatusOK) // control: the token works
	oldToken := stuck.token

	conn := []string{"-bus-url", busURL(addr, ""), "-bus-fingerprint", busFP, "-operator-id", operatorID, "-identity-dir", identityDir}
	clear := func(extra ...string) (string, string, int) {
		t.Helper()
		return run(append(append([]string{"operator", "agent", "clear-sessions"}, conn...), extra...)...)
	}

	// --- the operator clears the stuck agent's sessions ---
	out, errOut, code = clear("-id", stuck.id, "-idempotency-key", "e2e-clear-1", "-json")
	if code != exitOperatorOK {
		t.Fatalf("clear-sessions exit = %d\n%s\n%s\n%s", code, out, errOut, proc.stderr())
	}
	doc := clearSessionsDoc(t, out)
	if doc.AgentID != stuck.id || doc.ActiveSessionsCleared != 1 || doc.Replayed || doc.IdempotencyKey != "e2e-clear-1" || doc.ClearedAt == "" {
		t.Fatalf("clear-sessions = %+v, want 1 active session of %s cleared under e2e-clear-1", doc, stuck.id)
	}
	if strings.Contains(out, oldToken) {
		t.Fatalf("clear-sessions printed the agent's token:\n%s", out)
	}

	// --- attribution in the bus log: operator, agent, count; no token ---
	attributed := 0
	for _, l := range proc.snapshot() {
		kv := parseLogfmt(l)
		if kv["msg"] == "operator CLEARED an agent's sessions" && kv["operator_id"] == operatorID &&
			kv["agent_id"] == stuck.id && kv["active_sessions_cleared"] == "1" {
			attributed++
		}
		if strings.Contains(l, oldToken) {
			t.Fatalf("the bus logged a session token:\n%s", l)
		}
	}
	if attributed != 1 {
		t.Fatalf("the bus logged %d clear lines naming %s, %s and the count, want 1\n%s", attributed, operatorID, stuck.id, proc.stderr())
	}

	// --- the agent's next call is 401; it re-handshakes and is served ---
	getAuthed(t, dir, addr, "/v1/agents", oldToken, http.StatusUnauthorized)
	getAuthed(t, dir, addr, "/v1/agents", bystander.token, http.StatusOK) // nobody else affected
	stuck.authenticate(t, dir, addr)
	if stuck.token == oldToken {
		t.Fatal("re-handshake returned the cleared token")
	}
	if _, ok := listAgents(t, dir, addr, stuck)[stuck.id]; !ok {
		t.Fatalf("after the clear %s is no longer enrolled; clear-sessions must not de-enrol", stuck.id)
	}

	// --- the same key again: replayed, the new session survives ---
	out, errOut, code = clear("-id", stuck.id, "-idempotency-key", "e2e-clear-1", "-json")
	if code != exitOperatorOK {
		t.Fatalf("replay exit = %d\n%s\n%s", code, out, errOut)
	}
	if doc = clearSessionsDoc(t, out); !doc.Replayed || doc.ActiveSessionsCleared != 1 {
		t.Fatalf("replay = %+v, want replayed with the original count", doc)
	}
	getAuthed(t, dir, addr, "/v1/agents", stuck.token, http.StatusOK)

	// --- refusals, each with its exit code ---
	out, errOut, code = clear("-id", bystander.id, "-idempotency-key", "e2e-clear-1", "-json")
	if code != exitOperatorAgentKeyReused {
		t.Fatalf("key reuse exit = %d, want %d\n%s\n%s", code, exitOperatorAgentKeyReused, out, errOut)
	}
	var fail operatorAgentFailJSON
	if err := json.Unmarshal([]byte(out), &fail); err != nil || fail.ErrorCode != client.ErrorCodeIdempotencyKeyReused || fail.IdempotencyKey != "e2e-clear-1" {
		t.Fatalf("key reuse -json = %+v (%v), want error_code %s and the key\n%s", fail, err, client.ErrorCodeIdempotencyKeyReused, out)
	}
	getAuthed(t, dir, addr, "/v1/agents", bystander.token, http.StatusOK)

	ghost := strings.SplitN(stuck.id, ".", 2)[0] + ".ghost-77"
	out, errOut, code = clear("-id", ghost, "-json")
	if code != exitOperatorAgentUnknown {
		t.Fatalf("unknown agent exit = %d, want %d\n%s\n%s", code, exitOperatorAgentUnknown, out, errOut)
	}
	fail = operatorAgentFailJSON{}
	if err := json.Unmarshal([]byte(out), &fail); err != nil || fail.ErrorCode != client.ErrorCodeAgentUnknown || fail.ExitCode != exitOperatorAgentUnknown {
		t.Fatalf("unknown agent -json = %+v (%v)\n%s", fail, err, out)
	}

	for _, bad := range []string{"elastic-agent-1", " " + stuck.id, stuck.id + " "} {
		out, errOut, code = clear("-id", bad, "-json")
		if code != exitOperatorUsage {
			t.Fatalf("-id %q exit = %d, want %d\n%s\n%s", bad, code, exitOperatorUsage, out, errOut)
		}
		assertOperatorJSONFailure(t, out, exitOperatorUsage)
	}

	// --- an agent with no sessions: success, zero ---
	getAuthed(t, dir, addr, "/v1/agents", stuck.token, http.StatusOK)
	if out, errOut, code = clear("-id", stuck.id, "-json"); code != exitOperatorOK {
		t.Fatalf("second clear exit = %d\n%s\n%s", code, out, errOut)
	}
	out, errOut, code = clear("-id", stuck.id, "-json")
	if code != exitOperatorOK {
		t.Fatalf("clear of an agent with no sessions exit = %d\n%s\n%s", code, out, errOut)
	}
	if doc = clearSessionsDoc(t, out); doc.ActiveSessionsCleared != 0 || doc.PendingChallengesCleared != 0 || doc.Replayed {
		t.Fatalf("clear of an agent with no sessions = %+v, want zero counts", doc)
	}

	// --- human output names the agent and the counts ---
	stuck.authenticate(t, dir, addr)
	out, errOut, code = clear("-id", stuck.id)
	if code != exitOperatorOK || !strings.Contains(out, "Cleared 1 active session(s)") || !strings.Contains(out, stuck.id) || !strings.Contains(out, "idempotency key: opclear-") {
		t.Fatalf("human clear exit = %d\n%s\n%s", code, out, errOut)
	}
}

// TestOperatorClearSessionsCLIUsage covers the dispatcher in process.
func TestOperatorClearSessionsCLIUsage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		want     int
		wantOut  bool
		wantText string
	}{
		{"no args", nil, exitOperatorUsage, false, "USAGE"},
		{"unknown verb", []string{"remove-everything"}, exitOperatorUsage, false, "unknown subcommand"},
		{"-h", []string{"-h"}, exitOperatorOK, true, "clear-sessions"},
		{"clear-sessions -h", []string{"clear-sessions", "-h"}, exitOperatorOK, true, "EXIT CODES"},
		{"missing -id", []string{"clear-sessions"}, exitOperatorUsage, false, "-id is required"},
		{"stray arg", []string{"clear-sessions", "bus.x-1"}, exitOperatorUsage, false, "unexpected argument"},
		{"bad flag", []string{"clear-sessions", "-nosuch"}, exitOperatorUsage, false, "USAGE"},
		{"no connection flags", []string{"clear-sessions", "-id", "bus.x-1"}, exitOperatorUsage, false, "-bus-url is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, env := range []string{envOperatorURL, envOperatorFingerprint, envOperatorID, envOperatorIdentityDir} {
				t.Setenv(env, "")
			}
			var stdout, stderr bytes.Buffer
			if got := runOperatorAgent(tc.args, &stdout, &stderr); got != tc.want {
				t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", got, tc.want, stdout.String(), stderr.String())
			}
			where := stderr.String()
			if tc.wantOut {
				where = stdout.String()
			}
			if !strings.Contains(where, tc.wantText) {
				t.Fatalf("output does not contain %q\nstdout: %s\nstderr: %s", tc.wantText, stdout.String(), stderr.String())
			}
		})
	}
	var stdout, stderr bytes.Buffer
	if got := runOperatorCommand([]string{"agent"}, &stdout, &stderr); got != exitOperatorUsage ||
		!strings.Contains(stderr.String(), "agent-bus operator agent") {
		t.Fatalf("operator agent (no verb) exit = %d\nstderr: %s", got, stderr.String())
	}
	// The appended exit codes do not collide with the existing table.
	seen := map[int]string{}
	for name, c := range map[string]int{
		"OK": exitOperatorOK, "Failed": exitOperatorFailed, "Usage": exitOperatorUsage, "BusRunning": exitOperatorBusRunning,
		"NoIdentity": exitOperatorNoIdentity, "Unknown": exitOperatorUnknown, "Unverifiable": exitOperatorUnverifiable,
		"BusUnreachable": exitOperatorBusUnreachable, "PinMismatch": exitOperatorPinMismatch, "Rejected": exitOperatorRejected,
		"IdentityUnusable": exitOperatorIdentityUnusable, "SecretUnavailable": exitOperatorSecretUnavailable,
		"KeyReused": exitOperatorKeyReused, "MintInFlight": exitOperatorMintInFlight, "MintRefused": exitOperatorMintRefused,
		"InviteUnknown": exitOperatorInviteUnknown, "InviteRedeemed": exitOperatorInviteRedeemed, "InviteBusy": exitOperatorInviteBusy,
		"AgentUnknown": exitOperatorAgentUnknown, "AgentKeyReused": exitOperatorAgentKeyReused,
	} {
		if prev, dup := seen[c]; dup {
			t.Fatalf("exit code %d is both %s and %s", c, prev, name)
		}
		seen[c] = name
	}
	if exitOperatorAgentUnknown != 18 || exitOperatorAgentKeyReused != 19 {
		t.Fatalf("clear-sessions exits = %d, %d; the documented contract is 18, 19", exitOperatorAgentUnknown, exitOperatorAgentKeyReused)
	}
}
