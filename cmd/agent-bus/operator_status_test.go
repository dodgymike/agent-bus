package main

// ADMIN-8: `agent-bus operator status`, proven against the COMPILED binary and
// a REAL running bus: argv dispatch in main(), the flag parsing in
// operator_status.go, client.Operator's pinned mutual TLS, the server's
// operator ACTION route and its in-process counters. Every test here is named
// TestOperatorStatus* (the task's proof pattern).

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestOperatorStatusOnline is the end-to-end acceptance test: on a bus with
// two enrolled agents and three prepared invites, `operator status -json`
// reports those counts, the human output names them, and neither form carries
// a path, a token, an agent id or the operator id.
func TestOperatorStatusOnline(t *testing.T) {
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
	out, errOut, code = run("operator", "add", "-data-dir", dir, "-name", "watcher",
		"-auth-pub", kg.AuthPublicKey, "-cert-fingerprint", kg.CertFingerprint, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add exit = %d\n%s\n%s", code, out, errOut)
	}
	operatorID := onlyOperatorID(t, out)
	busFP, _ := decodeOperatorJSON(t, out)["bus_cert_fingerprint"].(string)
	if busFP == "" {
		t.Fatalf("operator add printed no bus_cert_fingerprint:\n%s", out)
	}
	const invites = 3
	e2ePrepareInvites(t, dir, invites)

	seedSuffixFloorsFile(t, dir)
	proc := startServer(t, dir)
	addr := proc.awaitServerStarted(t)
	a := enrolNewAgent(t, dir, addr, "counted-a")
	a.authenticate(t, dir, addr)
	b := enrolNewAgent(t, dir, addr, "counted-b")
	busID := strings.SplitN(a.id, ".", 2)[0]

	conn := []string{"-bus-url", busURL(addr, ""), "-bus-fingerprint", busFP, "-operator-id", operatorID, "-identity-dir", identityDir}
	status := func(extra ...string) (string, string, int) {
		t.Helper()
		return run(append(append([]string{"operator", "status"}, conn...), extra...)...)
	}

	out, errOut, code = status("-json")
	if code != exitOperatorOK {
		t.Fatalf("operator status exit = %d\n%s\n%s\n%s", code, out, errOut, proc.stderr())
	}
	var doc operatorStatusResult
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("operator status -json is not one operatorStatusResult: %v\n%s", err, out)
	}
	st := doc.Status
	if !doc.OK || st.BusID != busID || st.Version == "" || st.UptimeSeconds < 0 {
		t.Fatalf("status = %+v, want ok, bus %s, a version", doc, busID)
	}
	if st.Agents == nil || st.Agents.Enrolled != 2 || st.Agents.Sessions < 1 {
		t.Fatalf("agents = %+v, want enrolled 2 and at least one session", st.Agents)
	}
	if st.OperatorSessions != 1 {
		t.Fatalf("operator_sessions = %d, want 1 (this command's own session)", st.OperatorSessions)
	}
	if st.Invites == nil || st.Invites.Retained != invites {
		t.Fatalf("invites = %+v, want %d retained (two redeemed, one open)", st.Invites, invites)
	}
	if st.Messages == nil || st.Messages.Retained != 0 {
		t.Fatalf("messages = %+v, want a served, empty store", st.Messages)
	}
	for what, v := range map[string]string{
		"data directory":     dir,
		"identity directory": identityDir,
		"agent id":           a.id,
		"other agent id":     b.id,
		"agent token":        a.token,
		"operator id":        operatorID,
	} {
		if v != "" && strings.Contains(out, v) {
			t.Fatalf("operator status -json printed the %s (%q):\n%s", what, v, out)
		}
	}

	// Human output from a second read names the same counts.
	out, errOut, code = status()
	if code != exitOperatorOK {
		t.Fatalf("human status exit = %d\n%s\n%s", code, out, errOut)
	}
	for _, want := range []string{"Bus " + busID, "agents enrolled    2", "operator sessions  1", "invites retained   3"} {
		if !strings.Contains(out, want) {
			t.Fatalf("human status lacks %q:\n%s", want, out)
		}
	}

	// A wrong pin is exit 8 and nothing is sent.
	wrongPin := strings.Repeat("ab", 32)
	out, errOut, code = run("operator", "status", "-bus-url", busURL(addr, ""), "-bus-fingerprint", wrongPin,
		"-operator-id", operatorID, "-identity-dir", identityDir, "-json")
	if code != exitOperatorPinMismatch {
		t.Fatalf("wrong pin exit = %d, want %d\n%s\n%s", code, exitOperatorPinMismatch, out, errOut)
	}
	assertOperatorJSONFailure(t, out, exitOperatorPinMismatch)
}

// TestOperatorStatusHumanOutput: the human form for a bus that serves every
// section and for one that serves none. A null section prints "not served"
// or "not reported", never a row of zeros, and -json keeps it null.
func TestOperatorStatusHumanOutput(t *testing.T) {
	full := operatorStatusResult{OK: true, BusURL: "https://127.0.0.1:1", Status: client.OperatorStatus{
		BusID: "bus-x", Version: "v1", UptimeSeconds: 3725.4, OperatorSessions: 2,
		Messages: &client.OperatorStatusMessages{Retained: 3, RetainedBytes: 120, OldestSeq: 5, HeadSeq: 7, Dropped: 4},
		Agents:   &client.OperatorStatusAgents{Enrolled: 6, Sessions: 1},
		Invites: &client.OperatorStatusInvites{Retained: 9, ReplayDiscards: client.OperatorStatusInviteDiscards{
			Undecodable: 1, Unattributed: 2, Refused: 3, Withdrawn: 4, Unremembered: 5}},
	}, Warnings: []string{"pin rotates soon"}}
	var b bytes.Buffer
	writeOperatorStatusHuman(&b, full)
	for _, want := range []string{
		"Bus bus-x at https://127.0.0.1:1",
		"version            v1",
		"uptime             1h2m5s",
		"messages retained  3 (120 bytes), sequences 5..7, dropped by retention 4",
		"agents enrolled    6",
		"agent sessions     1",
		"operator sessions  2",
		"invites retained   9",
		"undecodable 1 (no invite id 2), refused 3, withdrawn 4, unremembered 5",
		"WARNING: pin rotates soon",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("full human output lacks %q:\n%s", want, b.String())
		}
	}
	if strings.Contains(b.String(), "not served") || strings.Contains(b.String(), "not reported") {
		t.Errorf("full human output says a section is absent:\n%s", b.String())
	}

	bare := operatorStatusResult{OK: true, BusURL: "https://127.0.0.1:1", Status: client.OperatorStatus{BusID: "bus-x", Version: "dev"}}
	b.Reset()
	writeOperatorStatusHuman(&b, bare)
	for _, want := range []string{
		"messages           not served by this bus build",
		"agents             not reported by this bus build",
		"invites            not served by this bus build",
		"operator sessions  0",
	} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("bare human output lacks %q:\n%s", want, b.String())
		}
	}
	for _, unwanted := range []string{"messages retained", "agents enrolled", "invites retained", "WARNING"} {
		if strings.Contains(b.String(), unwanted) {
			t.Errorf("bare human output prints %q for an absent section:\n%s", unwanted, b.String())
		}
	}

	js, err := json.Marshal(bare)
	if err != nil {
		t.Fatalf("encoding: %v", err)
	}
	for _, want := range []string{`"messages":null`, `"agents":null`, `"invites":null`} {
		if !strings.Contains(string(js), want) {
			t.Errorf("-json for a bare bus lacks %s: %s", want, js)
		}
	}
}

// TestOperatorStatusCLIUsage covers the dispatcher in process: usage errors
// are exit 2 and nothing is contacted.
func TestOperatorStatusCLIUsage(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want int
		text string
	}{
		{"stray arg", []string{"status", "extra"}, exitOperatorUsage, "unexpected argument"},
		{"bad flag", []string{"status", "-nosuch"}, exitOperatorUsage, "USAGE"},
		{"missing bus url", []string{"status", "-bus-fingerprint", strings.Repeat("a", 64), "-operator-id", "op:x.y-1", "-identity-dir", "/nonexistent"}, exitOperatorUsage, "-bus-url is required"},
		{"-h", []string{"status", "-h"}, exitOperatorOK, "agent-bus operator status"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(envOperatorURL, "")
			t.Setenv(envOperatorFingerprint, "")
			t.Setenv(envOperatorID, "")
			t.Setenv(envOperatorIdentityDir, "")
			var stdout, stderr bytes.Buffer
			if got := runOperatorCommand(tc.args, &stdout, &stderr); got != tc.want {
				t.Fatalf("exit = %d, want %d\nstdout %s\nstderr %s", got, tc.want, stdout.String(), stderr.String())
			}
			if !strings.Contains(stdout.String()+stderr.String(), tc.text) {
				t.Fatalf("output lacks %q\nstdout %s\nstderr %s", tc.text, stdout.String(), stderr.String())
			}
		})
	}
}
