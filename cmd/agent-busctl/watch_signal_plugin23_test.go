package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-23: `agent-busctl watch --signal`, the plugin monitor's wake source.
//
// Every stdout line a plugin monitor prints starts a turn in an idle session
// (DECISIONS.md, PLUGIN-9 spike). So these tests pin, through the real CLI
// against a stub bus, that stdout carries only the wake line (count and
// allowlisted sender ids), that the stored cursor is read and never written,
// that nothing is acked, and that the allowlist and the wake budget gate it.

const (
	sigAllowed  = "bus-x.other-1"
	sigStranger = "bus-x.stranger-1"
	sigSecret   = "SECRET-BODY-must-not-print"
	sigConvID   = "bus-x.7d1c3b4a-9f2e-4c1a-8b3d-5e6f7a8b9c0d"
	sigStart    = "cursor-0"
	// sigBudgetKey is signalSessionKey, spelled out so this file compiles
	// against a tree without --signal and the proof fails on behaviour.
	sigBudgetKey = "watch-signal"
)

// signalBus returns a stub bus that serves the given batches in order, one per
// cursor, starting at sigStart, and then parks every later poll until the
// request is cancelled. Batch i is served for cursor "cursor-<i>" and returns
// cursor "cursor-<i+1>".
func signalBus(t *testing.T, batches ...[]client.Message) *stubBus {
	t.Helper()
	return newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != stubRouteWait {
			http.NotFound(w, r)
			return
		}
		cur := r.URL.Query().Get("cursor")
		for i, msgs := range batches {
			if cur == "cursor-"+itoa(i) {
				stubWriteJSON(w, http.StatusOK, client.Batch{Messages: msgs, Cursor: "cursor-" + itoa(i+1)})
				return
			}
		}
		<-r.Context().Done()
	})
}

// itoa is decimal: a batch index can exceed 9 once the wake budget is 60
// (2026-12-12), and the old rune('0'+i) form produced punctuation cursors.
func itoa(i int) string { return strconv.Itoa(i) }

func sigMessage(seq uint64, from string) client.Message {
	m := stubMessage(seq, from, "bus-x.agent-1", sigSecret)
	m.ConversationID = sigConvID
	return m
}

func openSigStore(t *testing.T, dir string) *client.Store {
	t.Helper()
	s, err := client.OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return s
}

// seedSignalStore stores sigStart as the cursor and, when allow is set, puts
// sigAllowed on the wake allowlist.
func seedSignalStore(t *testing.T, dir string, allow bool) *client.Store {
	t.Helper()
	s := openSigStore(t, dir)
	if err := s.SetCursor("bus-x.agent-1", "bus-x", sigStart); err != nil {
		t.Fatalf("SetCursor: %v", err)
	}
	if allow {
		pinStubSender(t, dir, sigAllowed) // PLUGIN-70: entries are bound to a pin
		if _, _, err := s.AddAllowedSender(sigAllowed); err != nil {
			t.Fatalf("AddAllowedSender: %v", err)
		}
	}
	return s
}

func stdoutLines(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
}

func assertNoAck(t *testing.T, b *stubBus) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.requests {
		if strings.Contains(r.Path, "ack") {
			t.Fatalf("watch --signal sent %s %s; it must never ack", r.Method, r.Path)
		}
		if r.Path == stubRouteWait {
			if c := r.Query.Get("cursor"); !strings.HasPrefix(c, "cursor-") {
				t.Fatalf("a poll used cursor %q; --signal must start at the stored cursor", c)
			}
		}
	}
}

func firstWaitCursor(t *testing.T, b *stubBus) string {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, r := range b.requests {
		if r.Path == stubRouteWait {
			return r.Query.Get("cursor")
		}
	}
	t.Fatalf("no poll reached the bus")
	return ""
}

// TestWatchSignalNoBodyNoCursor is the PLUGIN-23 proof.
func TestWatchSignalNoBodyNoCursor(t *testing.T) {
	bus := signalBus(t, []client.Message{sigMessage(1, sigAllowed), sigMessage(2, sigStranger)})
	s := seedSignalStore(t, bus.Dir, true)

	res := bus.run(t, "", false, false, "watch", "--signal", "--for", "2s", "--poll-timeout", "5s")
	if res.Code != client.ExitOK {
		t.Fatalf("exit = %d, want 0; stdout=%q stderr=%q", res.Code, res.Stdout, res.Stderr)
	}

	want := "agent-bus: 1 new message(s) from " + sigAllowed + ". Run agent-busctl inbox --wake-read to read them."
	lines := stdoutLines(res.Stdout)
	if len(lines) != 1 || lines[0] != want {
		t.Fatalf("stdout = %q, want exactly one line %q", res.Stdout, want)
	}
	for _, leak := range []string{sigSecret, sigConvID, sigStranger, "bus-x-1", "bus-x-2"} {
		if strings.Contains(res.Stdout, leak) || strings.Contains(res.Stderr, leak) {
			t.Fatalf("output contains %q; the wake line is metadata only\nstdout=%q\nstderr=%q", leak, res.Stdout, res.Stderr)
		}
	}

	if got := firstWaitCursor(t, bus); got != sigStart {
		t.Fatalf("first poll used cursor %q, want the stored cursor %q", got, sigStart)
	}
	got, err := s.Cursor("bus-x.agent-1", "bus-x")
	if err != nil {
		t.Fatalf("Cursor: %v", err)
	}
	if got != sigStart {
		t.Fatalf("stored cursor = %q after watch --signal, want it unchanged at %q", got, sigStart)
	}
	assertNoAck(t, bus)
}

// TestWatchSignalEmptyAllowlistNeverWakes: no policy file is the default, and
// the default wakes nobody. The budget is not spent either.
func TestWatchSignalEmptyAllowlistNeverWakes(t *testing.T) {
	bus := signalBus(t, []client.Message{sigMessage(1, sigAllowed), sigMessage(2, sigStranger)})
	s := seedSignalStore(t, bus.Dir, false)

	res := bus.run(t, "", false, false, "watch", "--signal", "--for", "2s", "--poll-timeout", "5s")
	if res.Code != client.ExitOK {
		t.Fatalf("exit = %d, want 0; stderr=%q", res.Code, res.Stderr)
	}
	if res.Stdout != "" {
		t.Fatalf("stdout = %q with an empty allowlist; want nothing", res.Stdout)
	}
	r, err := s.ConsumeWake(sigBudgetKey, client.WakeLimits{}, time.Now())
	if err != nil || !r.Allowed || r.Used != 1 {
		t.Fatalf("budget after the run: %+v, %v; want the first wake still unspent", r, err)
	}
}

// TestWatchSignalPolicyLoadErrorNeverWakes: an allowlist that cannot be read
// is no wake, with the reason on stderr.
func TestWatchSignalPolicyLoadErrorNeverWakes(t *testing.T) {
	bus := signalBus(t, []client.Message{sigMessage(1, sigAllowed)})
	seedSignalStore(t, bus.Dir, true)
	if err := os.WriteFile(filepath.Join(bus.Dir, "sender-policy.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	res := bus.run(t, "", false, false, "watch", "--signal", "--for", "2s", "--poll-timeout", "5s")
	if res.Stdout != "" {
		t.Fatalf("stdout = %q with a damaged allowlist; want nothing", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "not waking") {
		t.Fatalf("stderr = %q; want the reason for not waking", res.Stderr)
	}
}

// TestWatchSignalBudgetExhaustedOneLine: with the budget already spent, two
// batches from an allowed sender print exactly ONE line, and it says the
// budget is spent rather than naming a sender.
func TestWatchSignalBudgetExhaustedOneLine(t *testing.T) {
	bus := signalBus(t,
		[]client.Message{sigMessage(1, sigAllowed)},
		[]client.Message{sigMessage(2, sigAllowed)},
		[]client.Message{sigMessage(3, sigAllowed)},
	)
	s := seedSignalStore(t, bus.Dir, true)
	now := time.Now()
	for i := 0; i < client.DefaultWakeBudgetPerHour; i++ {
		if r, err := s.ConsumeWake(sigBudgetKey, client.WakeLimits{}, now); err != nil || !r.Allowed {
			t.Fatalf("seeding the budget, wake %d: %+v, %v", i, r, err)
		}
	}

	res := bus.run(t, "", false, false, "watch", "--signal", "--for", "2s", "--poll-timeout", "5s")
	if res.Code != client.ExitOK {
		t.Fatalf("exit = %d, want 0; stderr=%q", res.Code, res.Stderr)
	}
	lines := stdoutLines(res.Stdout)
	if len(lines) != 1 {
		t.Fatalf("stdout has %d lines, want exactly 1: %q", len(lines), res.Stdout)
	}
	if !strings.HasPrefix(lines[0], "agent-bus: wake budget spent (") {
		t.Fatalf("line = %q, want the budget-spent line", lines[0])
	}
	if strings.Contains(lines[0], sigSecret) || strings.Contains(lines[0], sigConvID) {
		t.Fatalf("budget line carries message content: %q", lines[0])
	}
	if got := firstWaitCursor(t, bus); got != sigStart {
		t.Fatalf("first poll used cursor %q, want %q", got, sigStart)
	}
}

// TestWatchSignalBudgetWakesThenStops: a fresh budget wakes once per batch up
// to the limit, then prints the spent line once.
func TestWatchSignalBudgetWakesThenStops(t *testing.T) {
	n := client.DefaultWakeBudgetPerHour + 2
	batches := make([][]client.Message, n)
	for i := range batches {
		batches[i] = []client.Message{sigMessage(uint64(i+1), sigAllowed)}
	}
	bus := signalBus(t, batches...)
	seedSignalStore(t, bus.Dir, true)

	res := bus.run(t, "", false, false, "watch", "--signal", "--for", "3s", "--poll-timeout", "5s")
	lines := stdoutLines(res.Stdout)
	if len(lines) != client.DefaultWakeBudgetPerHour+1 {
		t.Fatalf("got %d lines, want %d wakes plus one spent line: %q", len(lines), client.DefaultWakeBudgetPerHour, res.Stdout)
	}
	for i, l := range lines[:client.DefaultWakeBudgetPerHour] {
		if !strings.HasPrefix(l, "agent-bus: 1 new message(s) from "+sigAllowed+".") {
			t.Fatalf("line %d = %q, want a wake line", i, l)
		}
	}
	if !strings.HasPrefix(lines[len(lines)-1], "agent-bus: wake budget spent (") {
		t.Fatalf("last line = %q, want the budget-spent line", lines[len(lines)-1])
	}
}

// TestWatchSignalRefusesFlags: --signal refuses the flags that would print
// records or start somewhere other than the stored cursor.
func TestWatchSignalRefusesFlags(t *testing.T) {
	bus := signalBus(t)
	for _, extra := range [][]string{{"--replay"}, {"--cursor", "c"}, {"--count", "1"}} {
		args := append([]string{"watch", "--signal"}, extra...)
		res := bus.run(t, "", false, false, args...)
		if res.Code != client.ExitUsage {
			t.Fatalf("%v: exit = %d, want %d; stderr=%q", extra, res.Code, client.ExitUsage, res.Stderr)
		}
		if res.Stdout != "" {
			t.Fatalf("%v: stdout = %q, want nothing", extra, res.Stdout)
		}
	}
	// The --json refusal must not write its failure object to stdout either:
	// a monitor would deliver it as a turn. Both flag positions.
	for _, args := range [][]string{{"--json", "watch", "--signal"}, {"watch", "--signal", "--json"}} {
		res := bus.run(t, "", false, false, args...)
		if res.Code != client.ExitUsage {
			t.Fatalf("%v: exit = %d, want %d", args, res.Code, client.ExitUsage)
		}
		if res.Stdout != "" {
			t.Fatalf("%v: stdout = %q, want nothing; the refusal goes to stderr", args, res.Stdout)
		}
		if !strings.Contains(res.Stderr, "--signal cannot be combined with --json") {
			t.Fatalf("%v: stderr = %q, want the refusal", args, res.Stderr)
		}
	}
}

// TestWatchSignalProjectScope: the monitor passes --project-scope, and the
// allowlist, budget and cursor come from that project's store.
func TestWatchSignalProjectScope(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	project := t.TempDir()
	scoped, err := client.ProjectScopeDir(project)
	if err != nil {
		t.Fatalf("ProjectScopeDir: %v", err)
	}

	bus := signalBus(t, []client.Message{sigMessage(1, sigAllowed)})
	if err := os.MkdirAll(scoped, 0o700); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(bus.Dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.Type().IsRegular() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(bus.Dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(scoped, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := seedSignalStore(t, scoped, true)
	// The CLI reads through the project store, so the sender is pinned there
	// too (SIGN-9: an unpinned sender's message is quarantined, not woken on).
	bus.mu.Lock()
	bus.PinDirs = append(bus.PinDirs, scoped)
	bus.mu.Unlock()

	noEnv := func(string) (string, bool) { return "", false }
	var stdout, stderr bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	code := runWithTTY(ctx, []string{"--project-scope", project, "--bus", bus.srv.URL, "watch", "--signal", "--for", "2s", "--poll-timeout", "5s"},
		strings.NewReader(""), &stdout, &stderr, noEnv, false, false)
	if code != client.ExitOK {
		t.Fatalf("exit = %d, want 0; stderr=%q", code, stderr.String())
	}
	want := "agent-bus: 1 new message(s) from " + sigAllowed + ". Run agent-busctl inbox --wake-read to read them.\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
	if got, _ := s.Cursor("bus-x.agent-1", "bus-x"); got != sigStart {
		t.Fatalf("stored cursor = %q, want %q", got, sigStart)
	}
}

// TestWatchSignalMonitorManifest pins the plugin monitor that runs
// `watch --signal`. Monitor entries are strict (name, command, description,
// when). The command is shell text with `${...}` substituted before the shell
// parses it, so it names no project path (PLUGIN-71): `--project-scope .`
// resolves the monitor's working directory, which is the session cwd. At
// session start that equals CLAUDE_PROJECT_DIR, so `when` must stay absent or
// "always"; "on-skill-invoke:..." would start the monitor after a `cd`.
// ${CLAUDE_PLUGIN_ROOT} is the only variable the command may use.
func TestWatchSignalMonitorManifest(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "plugins", "agent-bus", "monitors", "monitors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]interface{}
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("monitors.json is not a JSON array of objects: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("monitors.json has %d entries, want 1", len(entries))
	}
	allowed := map[string]bool{"name": true, "command": true, "description": true, "when": true}
	for k := range entries[0] {
		if !allowed[k] {
			t.Fatalf("monitor entry has key %q; the schema allows name, command, description, when", k)
		}
	}
	const wantCmd = `"${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" watch --signal --project-scope .`
	got, _ := entries[0]["command"].(string)
	if got != wantCmd {
		t.Fatalf("command = %q, want %q", got, wantCmd)
	}
	// No variable other than ${CLAUDE_PLUGIN_ROOT} may reach the shell text:
	// a substituted project path holding $(...) or a backtick runs as a
	// command (PLUGIN-71).
	if rest := strings.ReplaceAll(got, "${CLAUDE_PLUGIN_ROOT}", ""); strings.ContainsAny(rest, "$`") {
		t.Fatalf("command %q substitutes something other than ${CLAUDE_PLUGIN_ROOT}", got)
	}
	if w, ok := entries[0]["when"]; ok && w != "always" {
		t.Fatalf("when = %v; the cwd-derived scope needs the monitor to start at session start (absent or \"always\")", w)
	}
	if n, _ := entries[0]["name"].(string); n == "" {
		t.Fatalf("monitor entry has no name")
	}
	if d, _ := entries[0]["description"].(string); d == "" {
		t.Fatalf("monitor entry has no description")
	}
}
