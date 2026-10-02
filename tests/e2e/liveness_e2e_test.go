package e2e

// LIVE-15 — Phase-1, single-bus acceptance for liveness (LIVE-1 ruling,
// DECISIONS.md 2026-10-02). Everything below is driven through the COMPILED
// agent-busctl (`liveness`, `liveness --watch`, `agents`, `whoami --verify`,
// `watch`, `leave`) against one real bus. There are no HTTP calls here
// (invariant 7).
//
// WHY THE BUS IS NOT STARTED THROUGH scripts/bus-serve.sh. The test needs a
// short -liveness-threshold (10s, the minimum) so that "stale" is reachable in
// test time, and when this test was written bus-serve.sh had no way to pass
// that flag (it has AGENT_BUS_LIVENESS_THRESHOLD since LIVE-18; moving this
// file onto bus-serve.sh is a separate follow-up). So this file
// builds cmd/agent-bus and runs the binary directly, with the same flags
// bus-serve.sh passes plus -liveness-threshold, and waits for it with the
// server's own `agent-bus healthcheck` (a pinned TLS probe; no HTTP code in
// this package). Every other step uses the shared helpers in
// threebus_ack_test.go and artifact_inline_test.go (ctlRun, ctlPaced).
//
// The roster: three agents on one bus.
//
//	watcher  runs every snapshot and the `liveness --watch` stream
//	subject  the agent whose state the test moves: idle, active, parked, left
//	idle     enrolled and never used again; it must read unknown, never stale
//
// THE OBSERVED SEQUENCE AFTER ENROL. Enrolment is an unauthenticated route and
// the CLI does not open a session as part of `enrol`, so an agent that has only
// enrolled is unknown. A bare session handshake (`whoami --verify`) is an
// observation (LIVE-2-FU-SESSIONCOMPLETE), so it moves the agent to alive with
// no other request. Every later agent-busctl invocation also opens a session,
// so any command an agent runs is an observation.
//
// THE STRICT BOUNDARY IS CHECKED AT WHOLE-SECOND RESOLUTION. Every entry the
// CLI prints is checked: age_s < N must be alive, age_s >= N must be stale
// unless a request is known to be in flight. age_s is floored, so this catches
// a boundary that is off by a second or more; it cannot tell `age < N` from
// `age <= N` at the exact instant, which internal/hub's unit tests cover with
// an injected clock.
//
// TIME. N is 10s. The sweep that publishes alive->stale runs every second, so
// a watcher hears about it within about a second of age reaching N. The longest
// waits are the idle-past-N step (about N) and the parked-long-poll step
// (N plus a few seconds). The rest is process start-up.
//
// No -short guard, for the reason stated on TestThreeBusEndToEndAckNack.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// livenessThreshold is the -liveness-threshold this bus runs with, in seconds.
// It is the allowed minimum (hub.MinLivenessThreshold), restated as a literal
// so the harness does not take the value under test from the code under test.
const livenessThreshold = 10

type livenessEntryDoc struct {
	AgentID string `json:"agent_id"`
	State   string `json:"state"`
	AgeS    *int64 `json:"age_s"`
}

type livenessSnapshotDoc struct {
	OK         bool               `json:"ok"`
	Cursor     string             `json:"cursor"`
	ThresholdS int64              `json:"threshold_s"`
	Agents     []livenessEntryDoc `json:"agents"`
}

type livenessUpdateDoc struct {
	Cursor     string             `json:"cursor"`
	Reset      bool               `json:"reset"`
	TimedOut   bool               `json:"timed_out"`
	ThresholdS int64              `json:"threshold_s"`
	Agents     []livenessEntryDoc `json:"agents"`
	Removed    []struct {
		AgentID string `json:"agent_id"`
	} `json:"removed"`
	raw string
}

type agentsListDoc struct {
	OK     bool `json:"ok"`
	Count  int  `json:"count"`
	Agents []struct {
		AgentID string `json:"agent_id"`
	} `json:"agents"`
}

type cliErrorDoc struct {
	OK       bool   `json:"ok"`
	Error    string `json:"error"`
	Kind     string `json:"kind"`
	Status   int    `json:"status"`
	ExitCode int    `json:"exit_code"`
}

// liveBus is one agent-bus process run directly (see the file comment).
type liveBus struct {
	server  string
	dataDir string
	listen  string
	url     string
	logPath string

	cmd  *exec.Cmd
	done chan struct{}
}

func (lb *liveBus) start(t *testing.T) {
	t.Helper()
	if lb.cmd != nil {
		t.Fatalf("liveBus.start: a bus process is already running")
	}
	logf, err := os.OpenFile(lb.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("opening bus log %s: %v", lb.logPath, err)
	}
	cmd := exec.Command(lb.server,
		"-listen", lb.listen,
		"-data-dir", lb.dataDir,
		"-log-level", "info",
		"-poll-timeout", "30s",
		"-liveness-threshold", fmt.Sprintf("%ds", livenessThreshold))
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		t.Fatalf("starting %s: %v", lb.server, err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		_ = logf.Close()
		close(done)
	}()
	lb.cmd, lb.done = cmd, done

	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case <-done:
			t.Fatalf("the bus exited during start-up\n%s", lb.logTail())
		default:
		}
		res := run(t, nil, lb.server, "healthcheck", "-data-dir", lb.dataDir, "-addr", lb.listen, "-timeout", "2s")
		if res.code == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the bus did not pass `agent-bus healthcheck` within 30s (last exit %d)\nstdout:\n%s\nstderr:\n%s\n%s",
				res.code, res.stdout, res.stderr, lb.logTail())
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// stop sends SIGTERM and waits for a clean exit. It is a no-op when no process
// is running, so it is safe in t.Cleanup.
func (lb *liveBus) stop(t *testing.T) {
	t.Helper()
	if lb.cmd == nil {
		return
	}
	_ = lb.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-lb.done:
	case <-time.After(20 * time.Second):
		_ = lb.cmd.Process.Kill()
		<-lb.done
		t.Errorf("the bus did not stop within 20s of SIGTERM and was killed\n%s", lb.logTail())
	}
	lb.cmd, lb.done = nil, nil
}

func (lb *liveBus) logTail() string {
	b, err := os.ReadFile(lb.logPath)
	if err != nil {
		return "(no bus log: " + err.Error() + ")"
	}
	s := string(b)
	if len(s) > 4000 {
		s = "…" + s[len(s)-4000:]
	}
	return "bus log tail:\n" + s
}

// livenessWatcher is a background `agent-busctl liveness --watch --json`. Each
// NDJSON line is decoded and appended to records; next is how far the test has
// consumed.
type livenessWatcher struct {
	cmd    *exec.Cmd
	mu     sync.Mutex
	recs   []livenessUpdateDoc
	bad    []string
	stderr strings.Builder
	done   chan struct{}
	next   int
}

func (f *fixture) startLivenessWatch(t *testing.T, who agent) *livenessWatcher {
	t.Helper()
	cmd := exec.Command(f.ctl, "--identity", who.identity, "--as", who.id,
		"--json", "liveness", "--watch", "--poll-timeout", "5s")
	w := &livenessWatcher{cmd: cmd, done: make(chan struct{})}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("liveness --watch stdout pipe: %v", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("liveness --watch stderr pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting liveness --watch: %v", err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			var u livenessUpdateDoc
			w.mu.Lock()
			if err := json.Unmarshal([]byte(line), &u); err != nil {
				w.bad = append(w.bad, line)
			} else {
				u.raw = line
				w.recs = append(w.recs, u)
			}
			w.mu.Unlock()
		}
	}()
	go func() {
		defer wg.Done()
		b, _ := io.ReadAll(stderr)
		w.mu.Lock()
		w.stderr.Write(b)
		w.mu.Unlock()
	}()
	go func() {
		wg.Wait()
		_ = cmd.Wait()
		close(w.done)
	}()
	t.Cleanup(func() { w.stop(t) })
	return w
}

// stop sends SIGTERM (a documented clean stop, exit 0) and waits.
func (w *livenessWatcher) stop(t *testing.T) int {
	t.Helper()
	select {
	case <-w.done:
	default:
		_ = w.cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-w.done:
		case <-time.After(15 * time.Second):
			_ = w.cmd.Process.Kill()
			<-w.done
		}
	}
	return w.cmd.ProcessState.ExitCode()
}

func (w *livenessWatcher) dump() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var b strings.Builder
	for i, r := range w.recs {
		fmt.Fprintf(&b, "  [%d] %s\n", i, r.raw)
	}
	for _, l := range w.bad {
		fmt.Fprintf(&b, "  UNDECODABLE: %s\n", l)
	}
	fmt.Fprintf(&b, "  stderr: %s\n", w.stderr.String())
	return b.String()
}

// await consumes records from w.next until one satisfies pred, and returns it
// together with every record consumed before it. It fails the test at the
// deadline, or if the watch process exits, or if a line was not JSON.
func (w *livenessWatcher) await(t *testing.T, what string, timeout time.Duration, pred func(livenessUpdateDoc) bool) (livenessUpdateDoc, []livenessUpdateDoc) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var skipped []livenessUpdateDoc
	for {
		w.mu.Lock()
		if len(w.bad) != 0 {
			w.mu.Unlock()
			t.Fatalf("liveness --watch printed a line that is not JSON\n%s", w.dump())
		}
		for w.next < len(w.recs) {
			r := w.recs[w.next]
			w.next++
			if pred(r) {
				w.mu.Unlock()
				return r, skipped
			}
			skipped = append(skipped, r)
		}
		w.mu.Unlock()
		select {
		case <-w.done:
			t.Fatalf("WATCH: %s: liveness --watch exited (code %d) before it was seen\n%s",
				what, w.cmd.ProcessState.ExitCode(), w.dump())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("WATCH: %s: not seen within %s\n%s", what, timeout, w.dump())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func entryFor(entries []livenessEntryDoc, id string) (livenessEntryDoc, bool) {
	for _, e := range entries {
		if e.AgentID == id {
			return e, true
		}
	}
	return livenessEntryDoc{}, false
}

func removedHas(u livenessUpdateDoc, id string) bool {
	for _, r := range u.Removed {
		if r.AgentID == id {
			return true
		}
	}
	return false
}

func fmtEntry(e livenessEntryDoc) string {
	if e.AgeS == nil {
		return e.AgentID + "=" + e.State + "(no age_s)"
	}
	return fmt.Sprintf("%s=%s(age_s=%d)", e.AgentID, e.State, *e.AgeS)
}

// checkEntryShape enforces the per-entry contract the CLI documents: a
// fully-qualified id (invariant 2), one of three states, age_s present exactly
// for alive and stale, and the strict boundary: age_s < N is alive unless
// something is in flight, age_s >= N is never alive unless something is in
// flight. The in-flight exception is passed in by the caller, which knows
// whether the agent has a request parked.
func checkEntryShape(t *testing.T, what, busID string, e livenessEntryDoc, inFlightPossible bool) {
	t.Helper()
	assertQualified(t, what, e.AgentID, busID)
	switch e.State {
	case "unknown":
		if e.AgeS != nil {
			t.Fatalf("%s: unknown entry carries age_s: %s", what, fmtEntry(e))
		}
	case "alive":
		if e.AgeS == nil || *e.AgeS < 0 {
			t.Fatalf("%s: alive entry without a valid age_s: %s", what, fmtEntry(e))
		}
		if *e.AgeS >= livenessThreshold && !inFlightPossible {
			t.Fatalf("STRICT BOUNDARY: %s: reported alive at age_s=%d >= N=%d with nothing in flight: %s",
				what, *e.AgeS, livenessThreshold, fmtEntry(e))
		}
	case "stale":
		if e.AgeS == nil {
			t.Fatalf("%s: stale entry without age_s: %s", what, fmtEntry(e))
		}
		if *e.AgeS < livenessThreshold {
			t.Fatalf("STRICT BOUNDARY: %s: reported stale at age_s=%d < N=%d: %s",
				what, *e.AgeS, livenessThreshold, fmtEntry(e))
		}
	default:
		t.Fatalf("%s: unexpected state %q (want alive, stale or unknown): %s", what, e.State, fmtEntry(e))
	}
}

// liveness runs `liveness --json` as who, asserts the document's shape and the
// LIVE-7 privacy rule (exact key sets; the id set equals the `agents --json`
// id set for the same caller), and returns it.
//
// Both commands run with --persist-session. The bus caps one agent at 32
// concurrent sessions held for an hour (auth.DefaultMaxActiveSessionsPerAgent),
// and this test polls dozens of times; without a persisted session the
// watcher's own cap refuses it with 503 partway through. That is the remedy
// `agent-busctl session --help` gives an agent that shells out per command.
// After the restart in step (6) the persisted token is invalid and the CLI
// re-handshakes, which is also the path an agent takes.
func (f *fixture) liveness(t *testing.T, who agent, busID string, inFlight map[string]bool) livenessSnapshotDoc {
	t.Helper()
	res := f.ctlPaced(t, who, "--persist-session", "--json", "liveness")
	if res.code != 0 {
		t.Fatalf("liveness --json as %s exited %d\nstdout:\n%s\nstderr:\n%s", who.id, res.code, res.stdout, res.stderr)
	}
	var doc livenessSnapshotDoc
	decode(t, "liveness --json", res.stdout, &doc)
	if !doc.OK || doc.Cursor == "" || doc.ThresholdS != livenessThreshold {
		t.Fatalf("liveness --json returned an unusable document (want ok, a cursor, threshold_s=%d): %s",
			livenessThreshold, res.stdout)
	}

	// PRIVACY, FIELD SET (LIVE-7): the top level is exactly these four keys and
	// every entry carries agent_id, state and (alive/stale only) age_s — no
	// reason, no name, no enrolment time.
	var raw struct {
		Top    map[string]json.RawMessage
		Agents []map[string]json.RawMessage `json:"agents"`
	}
	decode(t, "liveness --json (raw)", res.stdout, &raw.Top)
	decode(t, "liveness --json (raw agents)", res.stdout, &raw)
	if got := sortedKeys(raw.Top); strings.Join(got, ",") != "agents,cursor,ok,threshold_s" {
		t.Fatalf("PRIVACY: liveness --json top-level keys are %v, want exactly [agents cursor ok threshold_s]: %s", got, res.stdout)
	}
	for _, m := range raw.Agents {
		for k := range m {
			if k != "agent_id" && k != "state" && k != "age_s" {
				t.Fatalf("PRIVACY: liveness entry carries field %q (only agent_id, state, age_s are allowed): %s", k, res.stdout)
			}
		}
	}
	for _, e := range doc.Agents {
		checkEntryShape(t, "liveness --json as "+who.id, busID, e, inFlight[e.AgentID])
	}

	// PRIVACY, ID SET (LIVE-7): exactly the ids `agents --json` shows this
	// caller, no more and no fewer.
	ares := f.ctlPaced(t, who, "--persist-session", "--json", "agents")
	if ares.code != 0 {
		t.Fatalf("agents --json as %s exited %d\nstdout:\n%s\nstderr:\n%s", who.id, ares.code, ares.stdout, ares.stderr)
	}
	var adoc agentsListDoc
	decode(t, "agents --json", ares.stdout, &adoc)
	var lids, aids []string
	for _, e := range doc.Agents {
		lids = append(lids, e.AgentID)
	}
	for _, a := range adoc.Agents {
		aids = append(aids, a.AgentID)
	}
	sort.Strings(lids)
	sort.Strings(aids)
	if strings.Join(lids, ",") != strings.Join(aids, ",") {
		t.Fatalf("PRIVACY: liveness ids %v != agents ids %v for caller %s", lids, aids, who.id)
	}
	return doc
}

func sortedKeys(m map[string]json.RawMessage) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func mustEntry(t *testing.T, what string, doc livenessSnapshotDoc, id string) livenessEntryDoc {
	t.Helper()
	e, ok := entryFor(doc.Agents, id)
	if !ok {
		t.Fatalf("%s: %s is not in the liveness snapshot: %+v", what, id, doc.Agents)
	}
	return e
}

func wantState(t *testing.T, what string, e livenessEntryDoc, state string) {
	t.Helper()
	if e.State != state {
		t.Fatalf("%s: %s is %q, want %q (%s)", what, e.AgentID, e.State, state, fmtEntry(e))
	}
}

// copyDir copies a flat identity directory, keeping file modes. Used to keep a
// credential that `leave` is about to delete, so the test can present it to
// the bus afterwards.
func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	mustMkdir(t, dst)
	err := filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm())
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copying identity %s to %s: %v", src, dst, err)
	}
}

func TestLivenessEndToEndSingleBus(t *testing.T) {
	repo := repoRoot(t)
	base := t.TempDir()
	port := freePorts(t, 1)[0]

	binDir := filepath.Join(base, "bin")
	mustMkdir(t, binDir)
	f := &fixture{repo: repo, ctl: filepath.Join(binDir, "agent-busctl")}
	lb := &liveBus{
		server:  filepath.Join(binDir, "agent-bus"),
		dataDir: filepath.Join(base, "data"),
		listen:  fmt.Sprintf("127.0.0.1:%d", port),
		url:     fmt.Sprintf("https://127.0.0.1:%d", port),
		logPath: filepath.Join(base, "bus.log"),
	}
	mustMkdir(t, lb.dataDir)

	for _, b := range []struct{ out, pkg string }{{f.ctl, "./cmd/agent-busctl"}, {lb.server, "./cmd/agent-bus"}} {
		cmd := exec.Command("go", "build", "-o", b.out, b.pkg)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("BLOCKED: could not build %s: %v\n%s", b.pkg, err, out)
		}
	}
	t.Cleanup(func() { lb.stop(t) })

	// First start mints the bus identity; invite minting is offline on the
	// stopped data dir, as in setup().
	lb.start(t)
	lb.stop(t)
	var busID string
	mint := func(label string) string {
		raw := mustRun(t, "invite mint "+label, nil, lb.server,
			"invite", "mint", "-data-dir", lb.dataDir, "-bus-address", lb.url, "-label", label, "-json")
		var doc inviteDoc
		decode(t, "invite mint "+label, raw, &doc)
		if !doc.OK || doc.BusID == "" || doc.Fingerprint == "" {
			t.Fatalf("invite mint %s returned an unusable document: %s", label, raw)
		}
		busID = doc.BusID
		return strings.TrimSpace(raw)
	}
	invites := map[string]string{}
	for _, name := range []string{"live-watcher", "live-subject", "live-idle"} {
		invites[name] = mint(name)
	}
	lb.start(t)

	enrol := func(name string) agent {
		dir := filepath.Join(base, "identity-"+name)
		mustMkdir(t, dir)
		inv := filepath.Join(base, "invite-"+name+".json")
		if err := os.WriteFile(inv, []byte(invites[name]+"\n"), 0o600); err != nil {
			t.Fatalf("writing invite: %v", err)
		}
		raw := mustRun(t, "enrol "+name, nil, f.ctl, "--identity", dir, "--json", "enrol", "--invite-file", inv, "--name", name)
		var doc enrolDoc
		decode(t, "enrol "+name, raw, &doc)
		if !doc.OK || doc.AgentID == "" {
			t.Fatalf("enrol %s returned an unusable document: %s", name, raw)
		}
		assertQualified(t, "enrol "+name, doc.AgentID, busID)
		return agent{identity: dir, id: doc.AgentID}
	}
	watcher := enrol("live-watcher")
	subject := enrol("live-subject")
	idle := enrol("live-idle")
	t.Logf("bus %s on %s; watcher=%s subject=%s idle=%s", busID, lb.listen, watcher.id, subject.id, idle.id)

	// (1) After enrol and nothing else, an agent is unknown: enrolment is not an
	// authenticated request. The caller of a snapshot is alive, because its own
	// request is in flight. A bare session handshake is an observation.
	{
		doc := f.liveness(t, watcher, busID, map[string]bool{watcher.id: true})
		wantState(t, "(1) caller", mustEntry(t, "(1)", doc, watcher.id), "alive")
		wantState(t, "(1) subject after enrol only", mustEntry(t, "(1)", doc, subject.id), "unknown")
		wantState(t, "(1) idle after enrol only", mustEntry(t, "(1)", doc, idle.id), "unknown")
		if len(doc.Agents) != 3 {
			t.Fatalf("(1) want 3 agents in the snapshot, got %+v", doc.Agents)
		}

		f.mustCtlPaced(t, "(1) subject whoami --verify", subject, "--json", "whoami", "--verify")
		doc = f.liveness(t, watcher, busID, map[string]bool{watcher.id: true})
		e := mustEntry(t, "(1)", doc, subject.id)
		wantState(t, "(1) subject after a session handshake only", e, "alive")
		wantState(t, "(1) idle", mustEntry(t, "(1)", doc, idle.id), "unknown")
	}

	// (2) The subject's own snapshot sees itself alive.
	{
		doc := f.liveness(t, subject, busID, map[string]bool{subject.id: true})
		wantState(t, "(2) subject sees itself", mustEntry(t, "(2)", doc, subject.id), "alive")
		wantState(t, "(2) subject sees the watcher", mustEntry(t, "(2)", doc, watcher.id), "alive")
		wantState(t, "(2) subject sees idle", mustEntry(t, "(2)", doc, idle.id), "unknown")
	}

	// The watch stream, held open for the rest of the test. Its first record
	// is the full roster with reset:true.
	w := f.startLivenessWatch(t, watcher)
	first, _ := w.await(t, "(5) the first record, a full reset", 30*time.Second, func(u livenessUpdateDoc) bool { return true })
	if !first.Reset || len(first.Removed) != 0 || first.ThresholdS != livenessThreshold {
		t.Fatalf("(5) the first watch record must be a full reset with no removals and threshold_s=%d: %s", livenessThreshold, first.raw)
	}
	for _, id := range []string{watcher.id, subject.id, idle.id} {
		if _, ok := entryFor(first.Agents, id); !ok {
			t.Fatalf("(5) the first watch record is missing %s: %s", id, first.raw)
		}
	}
	if e, _ := entryFor(first.Agents, idle.id); e.State != "unknown" {
		t.Fatalf("(5) idle is %s in the first watch record, want unknown: %s", e.State, first.raw)
	}
	cursorBeforeRestart := first.Cursor

	// (3) The subject stays idle past N: the watcher sees it go stale with
	// age_s >= N. Every snapshot along the way is checked against the strict
	// boundary by f.liveness (age_s < N alive, age_s >= N stale).
	{
		idleSince := time.Now()
		for {
			doc := f.liveness(t, watcher, busID, map[string]bool{watcher.id: true})
			e := mustEntry(t, "(3)", doc, subject.id)
			if e.State == "stale" {
				if *e.AgeS < livenessThreshold {
					t.Fatalf("(3) stale at age_s=%d < N", *e.AgeS)
				}
				t.Logf("(3) subject stale after idling: %s", fmtEntry(e))
				break
			}
			wantState(t, "(3) subject before N", e, "alive")
			if time.Since(idleSince) > time.Duration(livenessThreshold+15)*time.Second {
				t.Fatalf("(3) subject still %s %s after idling well past N", e.State, fmtEntry(e))
			}
			time.Sleep(500 * time.Millisecond)
		}
		wantState(t, "(3) idle", mustEntry(t, "(3)", f.liveness(t, watcher, busID, map[string]bool{watcher.id: true}), idle.id), "unknown")

		// (5) The watch stream reports the alive->stale transition.
		u, _ := w.await(t, "(5) subject stale", 10*time.Second, func(u livenessUpdateDoc) bool {
			e, ok := entryFor(u.Agents, subject.id)
			return ok && e.State == "stale"
		})
		if u.Reset {
			t.Fatalf("(5) the stale transition arrived as a reset, want an incremental update: %s", u.raw)
		}
		e, _ := entryFor(u.Agents, subject.id)
		checkEntryShape(t, "(5) watch stale record", busID, e, false)

		// One request from the subject: alive again, in the snapshot and on the
		// stream, as an incremental record (the stale->alive transition).
		f.mustCtlPaced(t, "(3) subject agents", subject, "--json", "agents")
		doc := f.liveness(t, watcher, busID, map[string]bool{watcher.id: true})
		wantState(t, "(3) subject after one request", mustEntry(t, "(3)", doc, subject.id), "alive")
		u, skipped := w.await(t, "(5) subject stale->alive", 10*time.Second, func(u livenessUpdateDoc) bool {
			e, ok := entryFor(u.Agents, subject.id)
			return ok && e.State == "alive"
		})
		if u.Reset {
			t.Fatalf("(5) the stale->alive transition arrived as a reset: %s", u.raw)
		}
		for _, s := range skipped {
			if s.Reset || removedHas(s, subject.id) {
				t.Fatalf("(5) unexpected record between stale and alive: %s", s.raw)
			}
		}
	}

	// (4) The subject parks a message long poll (`watch`) for longer than N. It
	// is alive throughout, and at least once with age_s >= N, which only the
	// in-flight rule can explain.
	{
		park := 6 + livenessThreshold
		pw := exec.Command(f.ctl, "--identity", subject.identity, "--as", subject.id,
			"--json", "watch", "--no-cursor", "--poll-timeout", "60s", "--for", fmt.Sprintf("%ds", park))
		var pout, perr strings.Builder
		pw.Stdout, pw.Stderr = &pout, &perr
		if err := pw.Start(); err != nil {
			t.Fatalf("(4) starting watch: %v", err)
		}
		// pdone is CLOSED (not sent on) when the process has been reaped, so the
		// cleanup and the assertion below can both wait on it.
		pdone := make(chan struct{})
		var pwErr error
		go func() { pwErr = pw.Wait(); close(pdone) }()
		t.Cleanup(func() {
			select {
			case <-pdone:
			default:
				_ = pw.Process.Kill()
				<-pdone
			}
		})
		started := time.Now()
		sawOld := false
		inFlight := map[string]bool{watcher.id: true, subject.id: true}
		for time.Since(started) < time.Duration(park-2)*time.Second {
			doc := f.liveness(t, watcher, busID, inFlight)
			e := mustEntry(t, "(4)", doc, subject.id)
			wantState(t, fmt.Sprintf("(4) subject %.1fs into a parked watch", time.Since(started).Seconds()), e, "alive")
			if *e.AgeS >= livenessThreshold {
				sawOld = true
			}
			time.Sleep(time.Second)
		}
		if !sawOld {
			t.Fatalf("(4) never saw the parked subject alive at age_s >= N; the test did not exercise the in-flight rule")
		}
		// Nobody sends to the subject, so `watch --for` ends with the documented
		// "nothing arrived" result: exit 8, kind "empty". Any other exit, or an
		// exit before --for elapsed, means the poll was not parked throughout.
		select {
		case <-pdone:
		case <-time.After(30 * time.Second):
			t.Fatalf("(4) watch --for %ds did not stop", park)
		}
		ranFor := time.Since(started)
		var pdoc cliErrorDoc
		decode(t, "(4) watch --for result", pout.String(), &pdoc)
		if pw.ProcessState.ExitCode() != 8 || pdoc.Kind != "empty" || pdoc.ExitCode != 8 {
			t.Fatalf("(4) watch --for %ds: want exit 8 kind empty (nothing arrived), got exit %d (%v)\nstdout:\n%s\nstderr:\n%s",
				park, pw.ProcessState.ExitCode(), pwErr, pout.String(), perr.String())
		}
		if ranFor < time.Duration(park-1)*time.Second {
			t.Fatalf("(4) watch --for %ds returned after only %s: the poll was not parked for the whole window", park, ranFor)
		}
		// The stream must not have reported the subject stale while it was parked.
		w.mu.Lock()
		for _, r := range w.recs[w.next:] {
			if e, ok := entryFor(r.Agents, subject.id); ok && e.State == "stale" {
				w.mu.Unlock()
				t.Fatalf("(4) the watch stream reported the parked subject stale: %s", r.raw)
			}
		}
		w.next = len(w.recs)
		w.mu.Unlock()
	}

	// (6) Restart. Nothing is stored: every agent is unknown until it makes a
	// request. The watcher's watch process survives the restart (it retries),
	// presents its pre-restart cursor, and gets reset:true.
	{
		lb.stop(t)
		lb.start(t)

		u, _ := w.await(t, "(6) reset after restart", 60*time.Second, func(u livenessUpdateDoc) bool { return u.Reset })
		if u.Cursor == cursorBeforeRestart || len(u.Removed) != 0 {
			t.Fatalf("(6) the post-restart reset reused the old cursor or carried removals: %s", u.raw)
		}
		for _, id := range []string{subject.id, idle.id} {
			e, ok := entryFor(u.Agents, id)
			if !ok {
				t.Fatalf("(6) the post-restart reset is missing %s: %s", id, u.raw)
			}
			if e.State != "unknown" {
				t.Fatalf("(6) %s is %s right after the restart, want unknown: %s", id, e.State, u.raw)
			}
		}

		doc := f.liveness(t, watcher, busID, map[string]bool{watcher.id: true})
		wantState(t, "(6) caller after restart", mustEntry(t, "(6)", doc, watcher.id), "alive")
		wantState(t, "(6) subject after restart", mustEntry(t, "(6)", doc, subject.id), "unknown")
		wantState(t, "(6) idle after restart", mustEntry(t, "(6)", doc, idle.id), "unknown")

		f.mustCtlPaced(t, "(6) subject agents", subject, "--persist-session", "--json", "agents")
		doc = f.liveness(t, watcher, busID, map[string]bool{watcher.id: true})
		wantState(t, "(6) subject after one request", mustEntry(t, "(6)", doc, subject.id), "alive")
		wantState(t, "(6) idle still", mustEntry(t, "(6)", doc, idle.id), "unknown")
		w.await(t, "(6) subject alive after restart", 10*time.Second, func(u livenessUpdateDoc) bool {
			e, ok := entryFor(u.Agents, subject.id)
			return ok && e.State == "alive"
		})
	}

	// (5) and (7) The subject leaves. The stream reports it removed, never
	// stale; it drops off both lists; a liveness watch the subject itself had
	// parked ends with exit 4; and a credential kept from before the leave is
	// refused with exit 4 (credential rejected, "including after you left").
	//
	// THE OBSERVED REFUSAL SEQUENCE. The kept copy holds a session token that
	// was valid until the leave (persisted by the subject's request in step 6).
	// The bus dropped that session at the leave, so the liveness route answers
	// 401; the client then makes its one re-handshake, and session begin
	// answers 404 because the agent is no longer on the roster. The CLI
	// reports the LAST failure, so the document carries status 404 and the
	// exit code is 4 either way. The exit code and kind are the contract; the
	// status is asserted only to be one of the two refusals.
	{
		kept := filepath.Join(base, "identity-live-subject-kept")
		copyDir(t, subject.identity, kept)

		sw := f.startLivenessWatch(t, subject)
		sw.await(t, "(7) the subject's own watch is parked", 30*time.Second, func(u livenessUpdateDoc) bool { return u.Reset })

		f.mustCtlPaced(t, "(5) subject leave", subject, "--json", "leave")
		u, skipped := w.await(t, "(5) subject removed", 15*time.Second, func(u livenessUpdateDoc) bool { return removedHas(u, subject.id) })
		if u.Reset {
			t.Fatalf("(5) the removal arrived as a reset: %s", u.raw)
		}
		if _, ok := entryFor(u.Agents, subject.id); ok {
			t.Fatalf("(5) the removal record also lists the subject as an agent: %s", u.raw)
		}
		for _, s := range append(skipped, u) {
			if e, ok := entryFor(s.Agents, subject.id); ok && e.State == "stale" {
				t.Fatalf("(5) the subject was reported stale on its way out: %s", s.raw)
			}
		}

		doc := f.liveness(t, watcher, busID, map[string]bool{watcher.id: true})
		if _, ok := entryFor(doc.Agents, subject.id); ok {
			t.Fatalf("(8) the left subject is still in the watcher's snapshot: %+v", doc.Agents)
		}
		if len(doc.Agents) != 2 {
			t.Fatalf("(8) after the leave want 2 agents, got %+v", doc.Agents)
		}

		// The subject's parked watch is re-checked before it answers, so it
		// ends with the credential refusal instead of fresh data.
		select {
		case <-sw.done:
		case <-time.After(20 * time.Second):
			t.Fatalf("(7) the left subject's liveness --watch was still running 20s after the leave\n%s", sw.dump())
		}
		if code := sw.cmd.ProcessState.ExitCode(); code != 4 {
			t.Fatalf("(7) the left subject's liveness --watch exited %d, want 4\n%s", code, sw.dump())
		}
		sw.mu.Lock()
		recs := append([]livenessUpdateDoc(nil), sw.recs...)
		sw.mu.Unlock()
		if len(recs) != 2 {
			t.Fatalf("(7) the left subject's watch printed %d lines, want exactly the first reset and the refusal\n%s", len(recs), sw.dump())
		}
		assertRefused(t, "(7) the left subject's liveness --watch", recs[1].raw, watcher, idle)

		res := f.ctlPaced(t, agent{identity: kept, id: subject.id}, "--persist-session", "--json", "liveness")
		if res.code != 4 {
			t.Fatalf("(7) liveness with a left agent's kept credential exited %d, want 4 (credential rejected)\nstdout:\n%s\nstderr:\n%s",
				res.code, res.stdout, res.stderr)
		}
		assertRefused(t, "(7) liveness with a kept credential", res.stdout, watcher, idle)
	}

	if code := w.stop(t); code != 0 {
		t.Fatalf("liveness --watch did not stop cleanly on SIGTERM: exit %d\n%s", code, w.dump())
	}
	t.Logf("watch stream:\n%s", w.dump())
}

// assertRefused checks a --json failure document for a left agent: exit 4,
// kind auth, a 401 or 404 refusal, and no roster data in it.
func assertRefused(t *testing.T, what, doc string, others ...agent) {
	t.Helper()
	var e cliErrorDoc
	decode(t, what, doc, &e)
	if e.OK || e.ExitCode != 4 || e.Kind != "auth" || (e.Status != 401 && e.Status != 404) {
		t.Fatalf("%s: want ok=false exit_code=4 kind=auth status 401 or 404, got %+v (%s)", what, e, doc)
	}
	if strings.Contains(doc, `"agent_id"`) || strings.Contains(doc, `"agents"`) {
		t.Fatalf("%s: the refusal carries liveness data: %s", what, doc)
	}
	for _, o := range others {
		if strings.Contains(doc, o.id) {
			t.Fatalf("%s: the refusal names another agent %s: %s", what, o.id, doc)
		}
	}
	t.Logf("%s refused: %s", what, strings.TrimSpace(doc))
}

// mustCtlPaced is ctlPaced plus "exit 0 or the test dies".
func (f *fixture) mustCtlPaced(t *testing.T, what string, who agent, args ...string) string {
	t.Helper()
	res := f.ctlPaced(t, who, args...)
	if res.code != 0 {
		t.Fatalf("%s failed (exit %d)\nstdout:\n%s\nstderr:\n%s", what, res.code, res.stdout, res.stderr)
	}
	return res.stdout
}
