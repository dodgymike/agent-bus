package main

// ADMIN-11: `agent-bus operator agent remove`, proven against the COMPILED
// binary and a REAL running bus: argv dispatch in main(), the flag parsing in
// operator_agent.go, client.Operator's pinned mutual TLS, the server's
// operator ACTION route (internal/httpapi/operatoragents.go) and
// auth.Service.RemoveAgent. Every test here is named TestOperatorRemoveAgent*
// (the task's proof pattern), mirroring AUTH-7's TestOperatorClearSessions* in
// operator_agent_test.go.

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

func removeAgentDoc(t *testing.T, out string) operatorRemoveAgentResult {
	t.Helper()
	var doc operatorRemoveAgentResult
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("operator agent remove -json is not one JSON object: %v\n%s", err, out)
	}
	if !doc.OK {
		t.Fatalf("operator agent remove -json ok=false:\n%s", out)
	}
	return doc
}

// TestOperatorRemoveAgentOnline is ADMIN-11's end-to-end acceptance test: an
// agent is enrolled and authenticated -> the operator removes it with the CLI
// -> its old token is refused, it cannot handshake again, and it is gone from
// a bystander's view -> the bystander itself is unaffected -> the bus log
// carries exactly one attributed WARN line -> the removal is idempotent under
// its key, rejects a key reused for a different reason, and reports
// already_removed under a fresh key -> a ghost id is refused -> re-enrolling
// the same name mints a strictly higher suffix (invariant 1) -> a RESTART on
// the same data dir leaves the agent removed and the removal durable.
func TestOperatorRemoveAgentOnline(t *testing.T) {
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
	out, errOut, code = run("operator", "add", "-data-dir", dir, "-name", "remover",
		"-auth-pub", kg.AuthPublicKey, "-cert-fingerprint", kg.CertFingerprint, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add exit = %d\n%s\n%s", code, out, errOut)
	}
	operatorID := onlyOperatorID(t, out)
	busFP, _ := decodeOperatorJSON(t, out)["bus_cert_fingerprint"].(string)
	if busFP == "" {
		t.Fatalf("operator add printed no bus_cert_fingerprint:\n%s", out)
	}
	// stuck + bystander + one re-enrolment of the removed name, with slack.
	e2ePrepareInvites(t, dir, 5)

	// --- start the bus; two agents each hold a session ---
	seedSuffixFloorsFile(t, dir)
	proc := startServer(t, dir)
	addr := proc.awaitServerStarted(t)
	target := enrolNewAgent(t, dir, addr, "elastic-agent")
	target.authenticate(t, dir, addr)
	bystander := enrolNewAgent(t, dir, addr, "bystander")
	bystander.authenticate(t, dir, addr)
	getAuthed(t, dir, addr, "/v1/agents", target.token, http.StatusOK) // control: the token works
	oldToken := target.token

	connFor := func(addr string) []string {
		return []string{"-bus-url", busURL(addr, ""), "-bus-fingerprint", busFP, "-operator-id", operatorID, "-identity-dir", identityDir}
	}
	remove := func(addr string, extra ...string) (string, string, int) {
		t.Helper()
		return run(append(append([]string{"operator", "agent", "remove"}, connFor(addr)...), extra...)...)
	}

	// --- the operator removes the agent ---
	const removeKey1 = "e2e-remove-1"
	const reason1 = "decommissioned for e2e test"
	out, errOut, code = remove(addr, "-id", target.id, "-reason", reason1, "-idempotency-key", removeKey1, "-json")
	if code != exitOperatorOK {
		t.Fatalf("remove exit = %d\n%s\n%s\n%s", code, out, errOut, proc.stderr())
	}
	doc := removeAgentDoc(t, out)
	if doc.AgentID != target.id || doc.SessionsDropped != 1 || doc.AlreadyRemoved || doc.Replayed ||
		doc.IdempotencyKey != removeKey1 || doc.RemovedAt == "" {
		t.Fatalf("remove = %+v, want 1 session dropped for %s under %s", doc, target.id, removeKey1)
	}
	originalRemovedAt := doc.RemovedAt
	if strings.Contains(out, oldToken) {
		t.Fatalf("remove printed the agent's token:\n%s", out)
	}

	// --- attribution: exactly one WARN line naming the operator, the agent,
	// the reason and the count; no token on disk or in the log ---
	attributed := 0
	for _, l := range proc.snapshot() {
		kv := parseLogfmt(l)
		if kv["msg"] == "operator REMOVED an agent from the roster; its id is never reissued" &&
			kv["operator_id"] == operatorID && kv["agent_id"] == target.id &&
			kv["reason"] == reason1 && kv["sessions_dropped"] == "1" {
			attributed++
		}
		if strings.Contains(l, oldToken) {
			t.Fatalf("the bus logged a session token:\n%s", l)
		}
	}
	if attributed != 1 {
		t.Fatalf("the bus logged %d removal WARN lines naming %s, %s, the reason and the count, want 1\n%s",
			attributed, operatorID, target.id, proc.stderr())
	}

	// --- the agent's old token is refused, and it cannot handshake again ---
	getAuthed(t, dir, addr, "/v1/agents", oldToken, http.StatusUnauthorized)
	mustPostJSON(t, dir, addr, "/v1/session/begin", "", map[string]string{"agent_id": target.id}, http.StatusNotFound)

	// --- gone from a bystander's view; the bystander itself is unaffected ---
	if _, ok := listAgents(t, dir, addr, bystander)[target.id]; ok {
		t.Fatalf("%s is still listed after removal", target.id)
	}
	getAuthed(t, dir, addr, "/v1/agents", bystander.token, http.StatusOK)

	// --- replay under the SAME key: replayed, nothing more done ---
	out, errOut, code = remove(addr, "-id", target.id, "-reason", reason1, "-idempotency-key", removeKey1, "-json")
	if code != exitOperatorOK {
		t.Fatalf("replay exit = %d\n%s\n%s", code, out, errOut)
	}
	if doc = removeAgentDoc(t, out); !doc.Replayed || doc.SessionsDropped != 1 || doc.RemovedAt != originalRemovedAt {
		t.Fatalf("replay = %+v, want replayed with the original count and removed_at %s", doc, originalRemovedAt)
	}

	// --- the SAME key with a DIFFERENT reason: refused, exit 19 ---
	out, errOut, code = remove(addr, "-id", target.id, "-reason", "a totally different reason", "-idempotency-key", removeKey1, "-json")
	if code != exitOperatorAgentKeyReused {
		t.Fatalf("key reuse exit = %d, want %d\n%s\n%s", code, exitOperatorAgentKeyReused, out, errOut)
	}
	var fail operatorAgentFailJSON
	if err := json.Unmarshal([]byte(out), &fail); err != nil || fail.ErrorCode != client.ErrorCodeIdempotencyKeyReused || fail.IdempotencyKey != removeKey1 {
		t.Fatalf("key reuse -json = %+v (%v), want error_code %s and the key\n%s", fail, err, client.ErrorCodeIdempotencyKeyReused, out)
	}

	// --- a DIFFERENT key on the already-removed agent: already_removed, the
	// ORIGINAL removed_at, nothing dropped again ---
	const removeKey2 = "e2e-remove-2"
	out, errOut, code = remove(addr, "-id", target.id, "-reason", "second look", "-idempotency-key", removeKey2, "-json")
	if code != exitOperatorOK {
		t.Fatalf("already-removed exit = %d\n%s\n%s", code, out, errOut)
	}
	if doc = removeAgentDoc(t, out); !doc.AlreadyRemoved || doc.Replayed || doc.SessionsDropped != 0 || doc.RemovedAt != originalRemovedAt {
		t.Fatalf("already-removed = %+v, want already_removed with removed_at %s and 0 sessions dropped", doc, originalRemovedAt)
	}

	// --- a ghost id: refused, exit 18 ---
	ghost := strings.SplitN(target.id, ".", 2)[0] + ".ghost-77"
	out, errOut, code = remove(addr, "-id", ghost, "-reason", "cleanup", "-json")
	if code != exitOperatorAgentUnknown {
		t.Fatalf("ghost id exit = %d, want %d\n%s\n%s", code, exitOperatorAgentUnknown, out, errOut)
	}
	fail = operatorAgentFailJSON{}
	if err := json.Unmarshal([]byte(out), &fail); err != nil || fail.ErrorCode != client.ErrorCodeAgentUnknown || fail.ExitCode != exitOperatorAgentUnknown {
		t.Fatalf("ghost id -json = %+v (%v)\n%s", fail, err, out)
	}

	// --- re-enrolling the SAME NAME mints a DIFFERENT id with a STRICTLY
	// HIGHER suffix: the id is never reissued (invariant 1) ---
	reborn := enrolNewAgent(t, dir, addr, "elastic-agent")
	if reborn.id == target.id {
		t.Fatalf("re-enrolling %q minted the SAME id %q", "elastic-agent", reborn.id)
	}
	if suffixOf(t, reborn.id) <= suffixOf(t, target.id) {
		t.Fatalf("re-enrolling %q minted %q (suffix %d), want STRICTLY GREATER than %s's suffix %d",
			"elastic-agent", reborn.id, suffixOf(t, reborn.id), target.id, suffixOf(t, target.id))
	}

	// --- RESTART on the same data dir: the removal is durable ---
	proc.signal(t, syscall.SIGTERM)
	if code := proc.awaitExit(t, shutdownTimeout); code != 0 {
		t.Fatalf("clean shutdown exited %d, want 0\n%s", code, proc.stderr())
	}
	proc2 := startServer(t, dir)
	addr2 := proc2.awaitServerStarted(t)
	bystander.authenticate(t, dir, addr2) // sessions do not survive a restart

	if _, ok := listAgents(t, dir, addr2, bystander)[target.id]; ok {
		t.Fatalf("%s is still listed after a restart; removal must be durable", target.id)
	}

	const removeKey3 = "e2e-remove-3"
	out, errOut, code = remove(addr2, "-id", target.id, "-reason", "post-restart check", "-idempotency-key", removeKey3, "-json")
	if code != exitOperatorOK {
		t.Fatalf("post-restart remove exit = %d\n%s\n%s", code, out, errOut)
	}
	if doc = removeAgentDoc(t, out); !doc.AlreadyRemoved || doc.SessionsDropped != 0 || doc.RemovedAt != originalRemovedAt {
		t.Fatalf("post-restart remove = %+v, want already_removed with the SAME removed_at %s", doc, originalRemovedAt)
	}
}

// TestOperatorRemoveAgentCLIUsage covers the `remove` verb's flag parsing in
// process: a missing id, a missing -reason, the id given twice, a stray
// argument, -h naming the verb, and the positional-id form failing only on
// the missing connection flags (never on the id or the reason).
func TestOperatorRemoveAgentCLIUsage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		want     int
		wantOut  bool
		wantText string
	}{
		{"missing id", []string{"remove", "-reason", "x"}, exitOperatorUsage, false, "agent id is required"},
		{"missing -reason", []string{"remove", "-id", "bus.x-1"}, exitOperatorUsage, false, "-reason is required"},
		{"id given twice", []string{"remove", "bus.x-1", "-id", "bus.y-2", "-reason", "x"}, exitOperatorUsage, false, "given twice"},
		{"stray arg after positional id", []string{"remove", "bus.x-1", "bus.y-2", "-reason", "x"}, exitOperatorUsage, false, "unexpected argument"},
		{"-h", []string{"-h"}, exitOperatorOK, true, "remove"},
		{"remove -h", []string{"remove", "-h"}, exitOperatorOK, true, "remove"},
		{"positional id, no connection flags", []string{"remove", "bus.x-1", "-reason", "x"}, exitOperatorUsage, false, "-bus-url is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, env := range []string{envOperatorURL, envOperatorFingerprint, envOperatorID, envOperatorIdentityDir} {
				t.Setenv(env, "")
			}
			var stdout, stderr strings.Builder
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
}

// TestOperatorRemoveAgentRequiresFullyQualifiedID proves the client-side
// usage refusal (invariant 2) is reachable through the CLI: a bare name or a
// padded id is refused as a usage error (exit 2) WITHOUT any network call,
// even though a usable connection is configured.
func TestOperatorRemoveAgentRequiresFullyQualifiedID(t *testing.T) {
	identityDir := t.TempDir()
	var stdout, stderr strings.Builder
	if got := runOperatorCommand([]string{"keygen", "-identity-dir", identityDir, "-json"}, &stdout, &stderr); got != exitOperatorOK {
		t.Fatalf("operator keygen exit = %d\nstdout: %s\nstderr: %s", got, stdout.String(), stderr.String())
	}
	_, certFP := operatorCredential(t, 0x42)
	conn := []string{
		"-bus-url", "https://127.0.0.1:1", // never dialled: the id fails client-side first
		"-bus-fingerprint", certFP,
		"-operator-id", "op:testbus.alice-1",
		"-identity-dir", identityDir,
	}
	for _, bad := range []string{"worker-1", " testbus.worker-1", "testbus.worker-1 ", "testbus."} {
		stdout.Reset()
		stderr.Reset()
		args := append([]string{"remove", "-id", bad, "-reason", "cleanup"}, conn...)
		got := runOperatorAgent(args, &stdout, &stderr)
		if got != exitOperatorUsage {
			t.Fatalf("-id %q exit = %d, want %d\nstdout: %s\nstderr: %s", bad, got, exitOperatorUsage, stdout.String(), stderr.String())
		}
	}
}
