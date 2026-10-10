package main

// ADMIN-7: `agent-bus operator audit`, proven against the COMPILED agent-bus
// and agent-busctl binaries and a REAL running bus: real messages sent by the
// agent client produce real audit records, which the operator reads through
// the operator route. Every test here is named TestOperatorAudit* (the task's
// proof pattern).

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/buscert"
)

const auditCLIBodyMarker = "ADMIN7-BODY-MARKER-never-in-the-audit-output"

// TestOperatorAuditOnline is the end-to-end acceptance test.
func TestOperatorAuditOnline(t *testing.T) {
	bin := buildAgentBusBinary(t)
	ctl := buildAgentBusctlBinary(t)
	dir, busID := operatorDataDir(t)
	material, err := buscert.LoadOrCreate(dir, buscert.Options{BusID: busID})
	if err != nil {
		t.Fatalf("loading the fixture's bus certificate: %v", err)
	}
	busFP := material.Fingerprint().String()

	run := func(args ...string) (string, string, int) {
		t.Helper()
		return runBinary(t, bin, args...)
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
	out, errOut, code = run("operator", "add", "-data-dir", dir, "-name", "auditor",
		"-auth-pub", kg.AuthPublicKey, "-cert-fingerprint", kg.CertFingerprint, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add exit = %d\n%s\n%s", code, out, errOut)
	}
	operatorID := onlyOperatorID(t, out)

	seedSuffixFloorsFile(t, dir)
	proc := startServer(t, dir)
	addr := proc.awaitServerStarted(t)
	url := busURL(addr, "")
	conn := []string{"-bus-url", url, "-bus-fingerprint", busFP, "-operator-id", operatorID, "-identity-dir", identityDir}
	audit := func(extra ...string) (string, string, int) {
		t.Helper()
		return run(append(append([]string{"operator", "audit"}, conn...), extra...)...)
	}

	// Two agents, enrolled with operator-minted invites through the agent's
	// own client.
	ctlRun := func(args ...string) (string, string, error) {
		t.Helper()
		var o, e strings.Builder
		cmd := exec.Command(ctl, args...)
		cmd.Stdout, cmd.Stderr = &o, &e
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
		err := cmd.Run()
		return o.String(), e.String(), err
	}
	enrol := func(name string) (string, string) {
		t.Helper()
		blob := filepath.Join(t.TempDir(), name+".json")
		if out, errOut, code := run(append(append([]string{"operator", "invite", "mint"}, conn...), "-out", blob, "-json")...); code != exitOperatorOK {
			t.Fatalf("invite mint for %s exit = %d\n%s\n%s", name, code, out, errOut)
		}
		agentDir := t.TempDir()
		o, e, err := ctlRun("--identity", agentDir, "enrol", "--invite-file", blob, "--name", name, "--json")
		if err != nil {
			t.Fatalf("agent-busctl enrol %s: %v\n%s\n%s\n%s", name, err, o, e, proc.stderr())
		}
		var doc map[string]interface{}
		if err := json.Unmarshal([]byte(o), &doc); err != nil {
			t.Fatalf("enrol --json: %v\n%s", err, o)
		}
		id, _ := doc["agent_id"].(string)
		if id == "" {
			t.Fatalf("enrol printed no agent_id: %s", o)
		}
		return id, agentDir
	}
	senderID, senderDir := enrol("sender")
	recipID, recipDir := enrol("recipient")

	const sends = 3
	var msgIDs []string
	for i := 0; i < sends; i++ {
		o, e, err := ctlRun("--identity", senderDir, "--as", senderID, "--json", "send",
			"--idempotency-key", "admin7-e2e-"+string(rune('a'+i)), recipID, auditCLIBodyMarker)
		if err != nil {
			t.Fatalf("agent-busctl send %d: %v\n%s\n%s\n%s", i, err, o, e, proc.stderr())
		}
		var doc struct {
			OK        bool   `json:"ok"`
			MessageID string `json:"message_id"`
		}
		if err := json.Unmarshal([]byte(o), &doc); err != nil || !doc.OK || doc.MessageID == "" {
			t.Fatalf("send %d -json = %s (%v)", i, o, err)
		}
		msgIDs = append(msgIDs, doc.MessageID)
	}

	// --- one-shot -json: every message, metadata only ---
	out, errOut, code = audit("-json")
	if code != exitOperatorOK {
		t.Fatalf("operator audit exit = %d\n%s\n%s\n%s", code, out, errOut, proc.stderr())
	}
	var res operatorAuditResult
	dec := json.NewDecoder(strings.NewReader(out))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&res); err != nil {
		t.Fatalf("operator audit -json is not one operatorAuditResult: %v\n%s", err, out)
	}
	p := res.Page
	if !res.OK || p.Stop != client.AuditStopEnd || len(p.Entries) != sends || p.Gaps != 0 || p.Tail != nil {
		t.Fatalf("page = %+v, want %d entries, stop end, no gaps, no tail", p, sends)
	}
	for i, e := range p.Entries {
		if e.MessageID != msgIDs[i] || e.Sender != senderID || len(e.Recipients) != 1 || e.Recipients[0] != recipID ||
			e.Broadcast || len(e.BusPath) == 0 || e.BusPath[0] != busID || e.PrepareIndex == 0 || e.Size <= 0 {
			t.Fatalf("entry %d = %+v, want message %s from %s to %s on %s", i, e, msgIDs[i], senderID, recipID, busID)
		}
	}
	if i := 1; p.Entries[i].Seq <= p.Entries[i-1].Seq {
		t.Fatalf("sequences not increasing: %d then %d", p.Entries[i-1].Seq, p.Entries[i].Seq)
	}
	if strings.Contains(out, auditCLIBodyMarker) || strings.Contains(proc.stderr(), auditCLIBodyMarker) {
		t.Fatal("a message body reached the audit output or the bus log")
	}
	if strings.Contains(out, dir) || strings.Contains(out, identityDir) {
		t.Fatalf("operator audit -json printed a local path:\n%s", out)
	}

	// --- paging: -limit 2, then -after the cursor ---
	out, errOut, code = audit("-limit", "2", "-json")
	if code != exitOperatorOK {
		t.Fatalf("-limit 2 exit = %d\n%s\n%s", code, out, errOut)
	}
	var first operatorAuditResult
	if err := json.Unmarshal([]byte(out), &first); err != nil || len(first.Page.Entries) != 2 || first.Page.Stop != client.AuditStopBound {
		t.Fatalf("-limit 2 = %s (%v), want 2 entries and stop bound", out, err)
	}
	out, errOut, code = audit("-after", first.Page.NextCursor, "-json")
	var rest operatorAuditResult
	if code != exitOperatorOK || json.Unmarshal([]byte(out), &rest) != nil || len(rest.Page.Entries) != 1 || rest.Page.Entries[0].MessageID != msgIDs[2] {
		t.Fatalf("-after = %d %s %s, want the third message only", code, out, errOut)
	}

	// --- human output ---
	out, errOut, code = audit()
	if code != exitOperatorOK || !strings.Contains(out, "3 entries, stop end") || !strings.Contains(out, senderID+" -> "+recipID) || !strings.Contains(out, "next cursor: ") {
		t.Fatalf("human audit = %d\n%s\n%s", code, out, errOut)
	}

	// --- a cursor from a different trail file: exit 20, nothing read ---
	out, errOut, code = audit("-after", "a1.0.0.1.1", "-json")
	if code != exitOperatorAuditReplaced {
		t.Fatalf("foreign cursor exit = %d, want %d\n%s\n%s", code, exitOperatorAuditReplaced, out, errOut)
	}
	assertOperatorJSONFailure(t, out, exitOperatorAuditReplaced)

	// --- -follow: the existing entries, then a new one as it is sent ---
	fcmd := exec.Command(bin, append(append([]string{"operator", "audit"}, conn...), "-follow", "-interval", "500ms", "-follow-for", "20s", "-json")...)
	fcmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	stdout, err := fcmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var ferr bytes.Buffer
	fcmd.Stderr = &ferr
	if err := fcmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines := make(chan operatorAuditResult, 16)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 2<<20)
		for sc.Scan() {
			var r operatorAuditResult
			if json.Unmarshal(sc.Bytes(), &r) == nil {
				lines <- r
			}
		}
		close(lines)
	}()
	seen := map[string]bool{}
	sentLate := false
	deadline := time.After(15 * time.Second)
	for len(seen) < sends+1 {
		select {
		case r, ok := <-lines:
			if !ok {
				t.Fatalf("follow ended early; saw %d entries\n%s", len(seen), ferr.String())
			}
			for _, e := range r.Page.Entries {
				if seen[e.MessageID] {
					t.Fatalf("follow printed %s twice", e.MessageID)
				}
				seen[e.MessageID] = true
			}
			if len(seen) == sends && !sentLate {
				sentLate = true
				if o, e, err := ctlRun("--identity", senderDir, "--as", senderID, "--json", "send",
					"--idempotency-key", "admin7-e2e-late", recipID, auditCLIBodyMarker); err != nil {
					t.Fatalf("late send: %v\n%s\n%s", err, o, e)
				}
			}
		case <-deadline:
			_ = fcmd.Process.Kill()
			t.Fatalf("follow did not deliver %d entries in time; saw %d\n%s", sends+1, len(seen), ferr.String())
		}
	}
	// SIGINT ends follow with exit 0.
	_ = fcmd.Process.Signal(os.Interrupt)
	for range lines {
	}
	if err := fcmd.Wait(); err != nil {
		t.Fatalf("follow after SIGINT: %v (want exit 0)\n%s", err, ferr.String())
	}

	// --- an agent identity is not an operator credential: exit 10 ---
	out, errOut, code = run("operator", "audit", "-bus-url", url, "-bus-fingerprint", busFP,
		"-operator-id", operatorID, "-identity-dir", recipDir, "-json")
	if code != exitOperatorIdentityUnusable {
		t.Fatalf("agent identity dir exit = %d, want %d\n%s\n%s", code, exitOperatorIdentityUnusable, out, errOut)
	}
	if strings.Contains(out, recipID) && strings.Contains(out, "entries") {
		t.Fatalf("an agent identity read audit entries:\n%s", out)
	}
}

// fakeFollower replays a script of pages and errors.
type fakeFollower struct {
	pages []client.AuditFollowPage
	errs  []error
	calls int
	done  func()
}

func (f *fakeFollower) Next(ctx context.Context) (client.AuditFollowPage, error) {
	i := f.calls
	f.calls++
	if i >= len(f.pages) {
		if f.done != nil {
			f.done()
		}
		<-ctx.Done()
		return client.AuditFollowPage{}, ctx.Err()
	}
	return f.pages[i], f.errs[i]
}

type fakeOpInfo struct{}

func (fakeOpInfo) BusURL() string     { return "https://127.0.0.1:1" }
func (fakeOpInfo) Warnings() []string { return nil }

// TestOperatorAuditFollowPrintsChangesOnce: -follow prints a page with
// entries, a restart, gaps, or a changed stop state, and nothing for a repeat
// of the same state; a full page is followed without waiting.
func TestOperatorAuditFollowPrintsChangesOnce(t *testing.T) {
	e := func(seq uint64) client.AuditEntry {
		return client.AuditEntry{MessageID: "b.m" + string(rune('0'+seq)), Seq: seq, Sender: "b.s", Recipients: []string{"b.r"}, BusPath: []string{"b"}, ContentSHA256: strings.Repeat("ab", 32), Index: seq, PrepareIndex: seq}
	}
	torn := &client.AuditTail{Offset: 40, Reason: "truncated payload"}
	tornAlarm := &client.AuditTail{Offset: 40, Reason: "truncated payload", Alarm: true, PersistedSeconds: 9}
	pages := []client.AuditFollowPage{
		{AuditPage: client.AuditPage{Entries: []client.AuditEntry{e(1)}, Stop: client.AuditStopBound, NextCursor: "c1"}},
		{AuditPage: client.AuditPage{Entries: []client.AuditEntry{e(2)}, Stop: client.AuditStopEnd, NextCursor: "c2"}},
		{AuditPage: client.AuditPage{Stop: client.AuditStopEnd, NextCursor: "c2"}},
		{AuditPage: client.AuditPage{Stop: client.AuditStopTornTail, NextCursor: "c2", Tail: torn}},
		{AuditPage: client.AuditPage{Stop: client.AuditStopTornTail, NextCursor: "c2", Tail: torn}},
		{AuditPage: client.AuditPage{Stop: client.AuditStopTornTail, NextCursor: "c2", Tail: tornAlarm}},
		{AuditPage: client.AuditPage{Entries: []client.AuditEntry{e(3)}, Stop: client.AuditStopEnd, NextCursor: "n3"}, Restarted: true, Duplicates: 2},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakeFollower{pages: pages, errs: make([]error, len(pages)), done: cancel}
	var stdout, stderr bytes.Buffer
	if code := followOperatorAudit(ctx, f, fakeOpInfo{}, time.Millisecond, true, &stdout, &stderr); code != exitOperatorOK {
		t.Fatalf("exit = %d\n%s", code, stderr.String())
	}
	var got []operatorAuditResult
	sc := bufio.NewScanner(&stdout)
	for sc.Scan() {
		var r operatorAuditResult
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		got = append(got, r)
	}
	// Printed: page 0 (first), 1 (entries), 3 (torn), 5 (alarm), 6 (restart).
	// Not printed: 2 (same end state as 1), 4 (same torn state as 3).
	if len(got) != 5 {
		t.Fatalf("printed %d lines, want 5:\n%s", len(got), stdout.String())
	}
	if got[2].Page.Tail == nil || got[2].Page.Tail.Alarm || got[3].Page.Tail == nil || !got[3].Page.Tail.Alarm {
		t.Fatalf("torn-tail lines = %+v / %+v, want the plain then the alarm", got[2].Page.Tail, got[3].Page.Tail)
	}
	if !got[4].Restarted || got[4].Duplicates != 2 || len(got[4].Page.Entries) != 1 {
		t.Fatalf("restart line = %+v", got[4])
	}

	// An error that is not the context ending is a failure with its exit code.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	refused := &client.Error{Kind: client.KindAuth, Op: "operator audit", Message: "refused", Status: 401}
	f2 := &fakeFollower{pages: []client.AuditFollowPage{{}}, errs: []error{refused}}
	stdout.Reset()
	if code := followOperatorAudit(ctx2, f2, fakeOpInfo{}, time.Millisecond, true, &stdout, &stderr); code != exitOperatorRejected {
		t.Fatalf("refused credential exit = %d, want %d", code, exitOperatorRejected)
	}
}

// TestOperatorAuditHumanOutput: ids from the trail are made terminal-safe; a
// torn-tail alarm, damage with a skip cursor, gaps and a restart each print
// their line.
func TestOperatorAuditHumanOutput(t *testing.T) {
	res := operatorAuditResult{OK: true, BusURL: "https://127.0.0.1:1", Page: client.AuditPage{
		Entries: []client.AuditEntry{{
			MessageID: "b.m1", Seq: 7, Sender: "b.evil\x1b[31m", Recipients: []string{"b.r1", "b.r2"}, BusPath: []string{"b", "c"},
			SentAt: time.Date(2026, 10, 10, 1, 2, 3, 0, time.UTC), Size: 12, ContentSHA256: strings.Repeat("ab", 32), Index: 1, PrepareIndex: 5,
		}},
		Stop: client.AuditStopDamaged, NextCursor: "a1.10.1.2.3", Gaps: 2,
		Tail: &client.AuditTail{Offset: 99, Reason: "checksum mismatch", FrameIntact: true, SkipCursor: "a1.200.1.2.3"},
	}}
	var b bytes.Buffer
	writeOperatorAuditHuman(&b, res, true)
	s := b.String()
	if strings.Contains(s, "\x1b") {
		t.Fatalf("an escape byte from the trail reached the terminal:\n%q", s)
	}
	for _, want := range []string{
		"1 entries, stop damaged",
		"2026-10-10T01:02:03Z seq 7",
		"-> b.r1,b.r2 size 12",
		"path b>c prepare 5",
		"2 gap(s)",
		"damaged at offset 99",
		"-after a1.200.1.2.3",
		"next cursor: a1.10.1.2.3",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("human output lacks %q:\n%s", want, s)
		}
	}
	res.Page = client.AuditPage{Stop: client.AuditStopTornTail, NextCursor: "c", Tail: &client.AuditTail{Offset: 4, Reason: "truncated", Alarm: true, PersistedSeconds: 12}}
	res.Restarted, res.Duplicates = true, 3
	b.Reset()
	writeOperatorAuditHuman(&b, res, false)
	for _, want := range []string{"ALARM:", "offset 4 for 12s", "replaced or truncated", "3 entries already printed"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("follow output lacks %q:\n%s", want, b.String())
		}
	}
	res.Page.Entries = []client.AuditEntry{{MessageID: "b.m", Broadcast: true, BusPath: []string{"b"}}}
	b.Reset()
	writeOperatorAuditHuman(&b, res, false)
	if !strings.Contains(b.String(), "-> (broadcast)") {
		t.Errorf("broadcast not shown:\n%s", b.String())
	}
}

// TestOperatorAuditCLIUsage: usage errors are exit 2 and nothing is contacted.
func TestOperatorAuditCLIUsage(t *testing.T) {
	conn := []string{"-bus-url", "https://127.0.0.1:1", "-bus-fingerprint", strings.Repeat("a", 64), "-operator-id", "op:x.y-1", "-identity-dir", "/nonexistent"}
	for _, tc := range []struct {
		name string
		args []string
		want int
		text string
	}{
		{"stray arg", append([]string{"audit", "extra"}, conn...), exitOperatorUsage, "unexpected argument"},
		{"stray arg after flags", append(append([]string{"audit"}, conn...), "extra"), exitOperatorUsage, "unexpected argument"},
		{"bad flag", []string{"audit", "-nosuch"}, exitOperatorUsage, "USAGE"},
		{"limit too big", append(append([]string{"audit"}, conn...), "-limit", "1001"), exitOperatorUsage, "-limit must be 1-1000"},
		{"negative limit", append(append([]string{"audit"}, conn...), "-limit", "-1"), exitOperatorUsage, "-limit must be"},
		{"interval without follow", append(append([]string{"audit"}, conn...), "-interval", "1s"), exitOperatorUsage, "need -follow"},
		{"follow-for without follow", append(append([]string{"audit"}, conn...), "-follow-for", "1s"), exitOperatorUsage, "need -follow"},
		{"interval too short", append(append([]string{"audit"}, conn...), "-follow", "-interval", "10ms"), exitOperatorUsage, "-interval must be"},
		{"missing bus url", []string{"audit", "-bus-fingerprint", strings.Repeat("a", 64), "-operator-id", "op:x.y-1", "-identity-dir", "/nonexistent"}, exitOperatorUsage, "-bus-url is required"},
		{"-h", []string{"audit", "-h"}, exitOperatorOK, "agent-bus operator audit"},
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

// TestOperatorAuditClassifiesReplaced: the replaced-trail code maps to exit
// 20; other refusals keep the shared table.
func TestOperatorAuditClassifiesReplaced(t *testing.T) {
	rep := &client.Error{Kind: client.KindRejected, Op: "operator audit", Status: 409, Code: client.ErrorCodeAuditStreamReplaced, Message: "replaced"}
	if e := classifyOperatorAuditError(rep, nil); e.code != exitOperatorAuditReplaced || !strings.Contains(e.remedy, "without -after") {
		t.Fatalf("replaced = %+v, want exit %d with a restart remedy", e, exitOperatorAuditReplaced)
	}
	if e := classifyOperatorAuditError(&client.Error{Kind: client.KindAuth, Status: 401}, nil); e.code != exitOperatorRejected {
		t.Fatalf("401 = %d, want %d", e.code, exitOperatorRejected)
	}
	if e := classifyOperatorAuditError(errors.New("plain"), nil); e.code != exitOperatorFailed {
		t.Fatalf("plain error = %d, want %d", e.code, exitOperatorFailed)
	}
}

// TestOperatorAuditFollowRetriesTransient: -follow rides out up to
// operatorAuditFollowRetries consecutive transient failures (503, unreachable)
// and exits on the next; a success resets the count.
func TestOperatorAuditFollowRetriesTransient(t *testing.T) {
	busy := &client.Error{Kind: client.KindServer, Op: "operator audit", Status: 503, Message: "busy"}
	down := &client.Error{Kind: client.KindNetwork, Op: "operator audit", Message: "connection refused"}
	ok := client.AuditFollowPage{AuditPage: client.AuditPage{Stop: client.AuditStopEnd, NextCursor: "c"}}
	var pages []client.AuditFollowPage
	var errs []error
	add := func(p client.AuditFollowPage, err error) { pages = append(pages, p); errs = append(errs, err) }
	add(ok, nil)
	for i := 0; i < operatorAuditFollowRetries; i++ {
		add(client.AuditFollowPage{}, busy)
	}
	add(ok, nil) // resets the count
	for i := 0; i < operatorAuditFollowRetries; i++ {
		add(client.AuditFollowPage{}, down)
	}
	add(client.AuditFollowPage{}, down) // one too many
	f := &fakeFollower{pages: pages, errs: errs}
	var stdout, stderr bytes.Buffer
	code := followOperatorAudit(context.Background(), f, fakeOpInfo{}, time.Millisecond, true, &stdout, &stderr)
	if code != exitOperatorBusUnreachable {
		t.Fatalf("exit = %d, want %d after %d consecutive failures\n%s", code, exitOperatorBusUnreachable, operatorAuditFollowRetries+1, stderr.String())
	}
	if f.calls != len(pages) {
		t.Fatalf("Next called %d times, want %d", f.calls, len(pages))
	}
	if c := strings.Count(stderr.String(), "retrying"); c != 2*operatorAuditFollowRetries {
		t.Fatalf("%d retry warnings, want %d", c, 2*operatorAuditFollowRetries)
	}
}

// TestOperatorAuditFollowNeverRetriesCertificateFailures: a pin mismatch (or
// any certificate failure) is KindNetwork, but -follow exits on it at once
// with exit 8 and no retry.
func TestOperatorAuditFollowNeverRetriesCertificateFailures(t *testing.T) {
	for name, cause := range map[string]error{
		"fingerprint mismatch": client.ErrBusFingerprintMismatch,
		"no certificate":       client.ErrBusPresentedNoCertificate,
		"expired":              client.ErrBusCertificateExpired,
		"unusable":             client.ErrBusCertificateUnusable,
	} {
		t.Run(name, func(t *testing.T) {
			pinErr := &client.Error{Kind: client.KindNetwork, Op: "operator audit", Message: "pin", Err: cause}
			if client.KindOf(pinErr) != client.KindNetwork {
				t.Fatal("fixture: the pin error is not KindNetwork, so this test would prove nothing")
			}
			if auditFollowTransient(pinErr) {
				t.Fatal("a certificate failure is classified as transient")
			}
			f := &fakeFollower{pages: []client.AuditFollowPage{{}}, errs: []error{pinErr}}
			var stdout, stderr bytes.Buffer
			code := followOperatorAudit(context.Background(), f, fakeOpInfo{}, time.Millisecond, true, &stdout, &stderr)
			if code != exitOperatorPinMismatch || f.calls != 1 || strings.Contains(stderr.String(), "retrying") {
				t.Fatalf("exit %d after %d calls (stderr %q), want %d after 1 call and no retry", code, f.calls, stderr.String(), exitOperatorPinMismatch)
			}
		})
	}
	x509Err := &client.Error{Kind: client.KindNetwork, Op: "operator audit", Err: x509.UnknownAuthorityError{}}
	if auditFollowTransient(x509Err) {
		t.Fatal("an x509 verification failure is classified as transient")
	}
}

// TestOperatorAuditFollowBoundWithoutProgressWaits: a "bound" page whose
// cursor did not move is not re-polled at once (no tight loop against a
// misbehaving bus).
func TestOperatorAuditFollowBoundWithoutProgressWaits(t *testing.T) {
	stuck := client.AuditFollowPage{AuditPage: client.AuditPage{Stop: client.AuditStopBound, NextCursor: "same"}}
	pages := []client.AuditFollowPage{stuck, stuck, stuck, stuck}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fakeFollower{pages: pages, errs: make([]error, len(pages)), done: cancel}
	var stdout, stderr bytes.Buffer
	const interval = 50 * time.Millisecond
	start := time.Now()
	if code := followOperatorAudit(ctx, f, fakeOpInfo{}, interval, true, &stdout, &stderr); code != exitOperatorOK {
		t.Fatalf("exit = %d", code)
	}
	// Page 1 moved the cursor (from nothing) and is followed at once; pages
	// 2-4 did not move it, so each is followed by a wait.
	if el := time.Since(start); el < 3*interval {
		t.Fatalf("four stuck bound pages took %s, want at least %s (a wait after each non-moving page)", el, 3*interval)
	}
}
