package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// fleetFakeBus is a fleetBus whose calls either answer at once or block.
// hang blocks until release is closed, IGNORING the context: that is the
// worst case (a call that does not honour its deadline), which is what the
// per-bus bound must survive.
type fleetFakeBus struct {
	agents   int
	hang     bool
	release  chan struct{}
	errText  string
	calls    atomic.Int64
	inFlight atomic.Int64
	maxIn    atomic.Int64
}

func (f *fleetFakeBus) enter() func() {
	f.calls.Add(1)
	n := f.inFlight.Add(1)
	for {
		m := f.maxIn.Load()
		if n <= m || f.maxIn.CompareAndSwap(m, n) {
			break
		}
	}
	return func() { f.inFlight.Add(-1) }
}

func (f *fleetFakeBus) Agents(ctx context.Context) (client.AgentList, error) {
	defer f.enter()()
	if f.hang {
		<-f.release
		return client.AgentList{}, errors.New("released")
	}
	if f.errText != "" {
		return client.AgentList{}, errors.New(f.errText)
	}
	l := client.AgentList{Count: f.agents}
	for i := 0; i < f.agents; i++ {
		l.Agents = append(l.Agents, client.AgentSummary{AgentID: fmt.Sprintf("bus.a%d", i)})
	}
	return l, nil
}

func (f *fleetFakeBus) Liveness(ctx context.Context) (client.LivenessSnapshot, error) {
	if f.hang {
		<-f.release
		return client.LivenessSnapshot{}, errors.New("released")
	}
	age := int64(1)
	return client.LivenessSnapshot{ThresholdS: 60, Agents: []client.LivenessEntry{
		{AgentID: "bus.a0", State: client.LivenessAlive, AgeS: &age},
		{AgentID: "bus.a1", State: client.LivenessStale, AgeS: &age},
		{AgentID: "bus.a2", State: client.LivenessUnknown},
	}}, nil
}

func fleetHarness(t *testing.T, members []fleetMember, callTimeout, refresh time.Duration) *harness {
	t.Helper()
	h := newHarness(t, newFake())
	h.m.fleet = newFleetView(h.m.mon.ctx, "/cfg/fleet.json", members)
	h.m.fleet.callTimeout = callTimeout
	h.m.fleet.refreshEvery = refresh
	h.m.fleet.staleAfter = 100 * refresh
	h.m.fleet.tickEvery = 20 * time.Millisecond
	return h
}

// TestTUIFleetHungBusDoesNotStallOthers: one bus whose calls never return —
// not even at their deadline — must not stop another bus from being polled
// and redrawn, and must not accumulate goroutines: at most one call per bus
// is ever outstanding.
func TestTUIFleetHungBusDoesNotStallOthers(t *testing.T) {
	hung := &fleetFakeBus{hang: true, release: make(chan struct{})}
	defer close(hung.release)
	good := &fleetFakeBus{agents: 3}
	h := fleetHarness(t, []fleetMember{
		{name: "hung", bus: hung, busID: "bus-h", agentID: "bus-h.me"},
		{name: "good", bus: good, busID: "bus-g", agentID: "bus-g.me"},
	}, 150*time.Millisecond, 30*time.Millisecond)

	h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'6'}})
	if !h.m.fleet.active {
		t.Fatal("6 did not open the fleet view")
	}
	// The good bus completes several polls while the hung bus's single call
	// is still outstanding.
	h.until("the good bus to complete 5 polls", func(m model) bool { return m.fleet.members[1].polls >= 5 })
	if h.m.fleet.members[0].inFlight.IsZero() {
		t.Fatal("the hung bus's call is not recorded as outstanding")
	}
	// Past the hung call's deadline the view says so.
	h.until("the hung bus to show as not responding", func(m model) bool {
		return strings.Contains(m.View(), "NOT RESPONDING")
	})
	v := h.m.View()
	if !strings.Contains(v, "good") || !strings.Contains(v, "agents 3") {
		t.Fatalf("the good bus is not shown with its roster count:\n%s", v)
	}
	if !strings.Contains(v, "1 alive") || !strings.Contains(v, "1 stale") || !strings.Contains(v, "1 unknown") {
		t.Fatalf("the good bus's liveness summary is missing:\n%s", v)
	}
	// r while the hung call is outstanding must not start a second one.
	h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'r'}})
	before := h.m.fleet.members[1].polls
	h.until("the good bus to keep polling", func(m model) bool { return m.fleet.members[1].polls >= before+3 })
	if got := hung.calls.Load(); got != 1 {
		t.Fatalf("the hung bus received %d calls; want exactly 1 outstanding (bounded goroutines)", got)
	}
	if got := hung.maxIn.Load(); got != 1 {
		t.Fatalf("the hung bus had %d concurrent calls; want 1", got)
	}
	if got := good.maxIn.Load(); got != 1 {
		t.Fatalf("the good bus had %d concurrent calls; want at most 1", got)
	}
}

// TestTUIFleetBusErrorIsShownNotOmitted: an unreachable bus is rendered as an
// error, a setup failure as an error, and bus-supplied text is terminal-safe.
func TestTUIFleetBusErrorIsShownNotOmitted(t *testing.T) {
	bad := &fleetFakeBus{errText: "dial refused \x1b[2J\x1b]0;pwned\x07"}
	h := fleetHarness(t, []fleetMember{
		{name: "bad", bus: bad},
		{name: "broken", setupErr: "identity directory /x does not exist"},
	}, time.Second, time.Hour)
	h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'6'}})
	h.until("the bad bus's error", func(m model) bool { return m.fleet.members[0].errMsg != "" })
	v := h.m.View()
	if !strings.Contains(v, "UNREACHABLE") {
		t.Fatalf("an unreachable bus is not shown as unreachable:\n%s", v)
	}
	if !strings.Contains(v, "NOT POLLED") || !strings.Contains(v, "does not exist") {
		t.Fatalf("a setup error is not shown:\n%s", v)
	}
	if strings.Contains(v, "\x1b]0;") || strings.Contains(v, "\x1b[2J") || strings.Contains(v, "\x07") {
		t.Fatalf("bus-supplied control sequences reached the view: %q", v)
	}
}

// TestTUIFleetUnconfigured: with no config file the view explains how to
// configure it, and the single-bus monitor is unchanged.
func TestTUIFleetUnconfigured(t *testing.T) {
	h := newHarness(t, newFake())
	h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'6'}})
	v := h.m.View()
	if !strings.Contains(v, "-fleet-config") || !strings.Contains(v, envFleetConfig) {
		t.Fatalf("the unconfigured fleet view does not say how to configure it:\n%s", v)
	}
	h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'4'}})
	if h.m.fleet.active || !h.m.mon.active {
		t.Fatal("4 from the fleet view did not open the monitor")
	}
	h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'1'}})
	if h.m.fleet.active || h.m.mon.active {
		t.Fatal("1 did not return to the participant view")
	}
}

// TestTUIFleetKeyIsTextInComposer: "6" typed into the DM composer is text and
// does not open the fleet view.
func TestTUIFleetKeyIsTextInComposer(t *testing.T) {
	h := newHarness(t, newFake())
	h.settle()
	h.typ("d")
	if h.m.p.mode == modeBrowse {
		t.Fatal("d did not open the composer")
	}
	h.typ("6")
	if h.m.fleet.active {
		t.Fatal("6 typed in the composer opened the fleet view")
	}
	if got := string(h.m.p.toInput); !strings.Contains(got, "6") {
		t.Fatalf("6 did not reach the composer input: %q", got)
	}
}

// --- config file ------------------------------------------------------------

const fleetTestPin = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func writeFleetConfig(t *testing.T, dir, body string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(dir, "fleet.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func fleetEntryJSON(name, dir string) string {
	return fmt.Sprintf(`{"name":%q,"identity_dir":%q,"bus_fingerprint":%q}`, name, dir, fleetTestPin)
}

// TestTUIFleetConfig covers the config file: N buses load; loose modes,
// symlinks, shared identity directories and malformed entries are refused.
func TestTUIFleetConfig(t *testing.T) {
	base := t.TempDir()
	dirA, dirB, dirC := filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "c")
	for _, d := range []string{dirA, dirB, dirC} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	own := filepath.Join(base, "own")
	if err := os.Mkdir(own, 0o700); err != nil {
		t.Fatal(err)
	}
	opDir := filepath.Join(base, "operator")
	if err := os.Mkdir(opDir, 0o700); err != nil {
		t.Fatal(err)
	}
	opAlias := filepath.Join(base, "alias-of-operator")
	if err := os.Symlink(opDir, opAlias); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias-of-a")
	if err := os.Symlink(dirA, alias); err != nil {
		t.Fatal(err)
	}
	three := `{"version":1,"buses":[` + fleetEntryJSON("a", dirA) + `,` + fleetEntryJSON("b", dirB) + `,` + fleetEntryJSON("c", dirC) + `]}`

	t.Run("LoadsNBuses", func(t *testing.T) {
		p := writeFleetConfig(t, t.TempDir(), three, 0o600)
		cfg, err := loadFleetConfig(p, own)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		if len(cfg.buses) != 3 || cfg.buses[0].Name != "a" || cfg.buses[2].IdentityDir != dirC {
			t.Fatalf("loaded %+v", cfg.buses)
		}
	})
	t.Run("Mode0400Accepted", func(t *testing.T) {
		p := writeFleetConfig(t, t.TempDir(), three, 0o400)
		if _, err := loadFleetConfig(p, own); err != nil {
			t.Fatalf("load: %v", err)
		}
	})

	refuse := []struct {
		name, body string
		mode       os.FileMode
		want       string
	}{
		{"GroupReadable", three, 0o640, "mode"},
		{"WorldReadable", three, 0o644, "mode"},
		{"GroupWritable", three, 0o620, "mode"},
		{"SharedIdentityDir", `{"version":1,"buses":[` + fleetEntryJSON("a", dirA) + `,` + fleetEntryJSON("b", dirA) + `]}`, 0o600, "identity directory"},
		{"SharedIdentityDirDifferentSpelling", `{"version":1,"buses":[` + fleetEntryJSON("a", dirA) + `,` + fleetEntryJSON("b", dirA+"/./") + `]}`, 0o600, "identity directory"},
		{"SharedIdentityDirViaSymlink", `{"version":1,"buses":[` + fleetEntryJSON("a", dirA) + `,` + fleetEntryJSON("b", alias) + `]}`, 0o600, "identity directory"},
		{"OwnIdentityDir", `{"version":1,"buses":[` + fleetEntryJSON("a", own) + `]}`, 0o600, "agent identity"},
		{"OperatorIdentityDir", `{"version":1,"buses":[` + fleetEntryJSON("a", opDir) + `]}`, 0o600, "operator identity"},
		{"OperatorIdentityDirViaSymlink", `{"version":1,"buses":[` + fleetEntryJSON("a", opAlias) + `]}`, 0o600, "operator identity"},
		{"ControlBytesInPathAreEscaped", `{"version":1,"buses":[{"name":"a","identity_dir":"rel\u001b]0;x\u0007","bus_fingerprint":"` + fleetTestPin + `"}]}`, 0o600, "absolute"},
		{"RelativeIdentityDir", `{"version":1,"buses":[` + fleetEntryJSON("a", "rel/dir") + `]}`, 0o600, "absolute"},
		{"MissingFingerprint", `{"version":1,"buses":[{"name":"a","identity_dir":"` + dirA + `"}]}`, 0o600, "bus_fingerprint"},
		{"BadFingerprint", `{"version":1,"buses":[{"name":"a","identity_dir":"` + dirA + `","bus_fingerprint":"xyz"}]}`, 0o600, "bus_fingerprint"},
		{"DuplicateName", `{"version":1,"buses":[` + fleetEntryJSON("a", dirA) + `,` + fleetEntryJSON("a", dirB) + `]}`, 0o600, "name"},
		{"BadName", `{"version":1,"buses":[` + fleetEntryJSON("a b/c", dirA) + `]}`, 0o600, "name"},
		{"UnknownField", `{"version":1,"buses":[{"name":"a","identity_dir":"` + dirA + `","bus_fingerprint":"` + fleetTestPin + `","bus_url":"https://x"}]}`, 0o600, "unknown field"},
		{"WrongVersion", `{"version":2,"buses":[` + fleetEntryJSON("a", dirA) + `]}`, 0o600, "version"},
		{"NoBuses", `{"version":1,"buses":[]}`, 0o600, "no buses"},
		{"TrailingData", three + `{}`, 0o600, "trailing"},
	}
	for _, tc := range refuse {
		t.Run("Refuses"+tc.name, func(t *testing.T) {
			p := writeFleetConfig(t, t.TempDir(), tc.body, tc.mode)
			_, err := loadFleetConfig(p, own, opDir)
			if err == nil {
				t.Fatalf("loaded a config that should be refused")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
			if strings.ContainsAny(err.Error(), "\x1b\x07") {
				t.Fatalf("error carries raw control bytes: %q", err)
			}
		})
	}

	t.Run("RefusesTooManyBuses", func(t *testing.T) {
		var entries []string
		for i := 0; i <= fleetMaxBuses; i++ {
			entries = append(entries, fleetEntryJSON(fmt.Sprintf("b%d", i), filepath.Join(base, fmt.Sprintf("d%d", i))))
		}
		p := writeFleetConfig(t, t.TempDir(), `{"version":1,"buses":[`+strings.Join(entries, ",")+`]}`, 0o600)
		if _, err := loadFleetConfig(p, own); err == nil || !strings.Contains(err.Error(), "at most") {
			t.Fatalf("err = %v, want a bus-count refusal", err)
		}
	})
	t.Run("RefusesOversizeFile", func(t *testing.T) {
		p := writeFleetConfig(t, t.TempDir(), three+strings.Repeat(" ", fleetMaxConfigBytes), 0o600)
		if _, err := loadFleetConfig(p, own); err == nil || !strings.Contains(err.Error(), "larger than") {
			t.Fatalf("err = %v, want a size refusal", err)
		}
	})
	t.Run("RefusesSymlinkedFile", func(t *testing.T) {
		d := t.TempDir()
		real := writeFleetConfig(t, d, three, 0o600)
		link := filepath.Join(d, "link.json")
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		if _, err := loadFleetConfig(link, own); err == nil || !strings.Contains(err.Error(), "regular file") {
			t.Fatalf("err = %v, want a symlink refusal", err)
		}
	})
	t.Run("MissingFile", func(t *testing.T) {
		if _, err := loadFleetConfig(filepath.Join(base, "nope.json"), own); err == nil {
			t.Fatal("a missing config file loaded")
		}
	})
}

// TestTUIFleetConfigMembers: each entry gets its own client over its own
// identity directory; an entry whose directory is missing, or holds
// identities for more than one bus, becomes an error row and is not polled,
// while the others are still built.
func TestTUIFleetConfigMembers(t *testing.T) {
	base := t.TempDir()
	missing := filepath.Join(base, "missing")
	empty := filepath.Join(base, "empty")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	members := openFleetMembers(fleetConfig{buses: []fleetConfigEntry{
		{Name: "missing", IdentityDir: missing, BusFingerprint: fleetTestPin},
		{Name: "empty", IdentityDir: empty, BusFingerprint: fleetTestPin},
	}})
	if len(members) != 2 {
		t.Fatalf("got %d members", len(members))
	}
	if members[0].bus != nil || !strings.Contains(members[0].setupErr, "does not exist") {
		t.Fatalf("missing dir: bus=%v setupErr=%q", members[0].bus, members[0].setupErr)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("opening the fleet created %s: %v", missing, err)
	}
	if members[1].bus != nil || members[1].setupErr == "" {
		t.Fatalf("an identity directory with no identity was not refused: %+v", members[1])
	}
}

// TestTUIRunRefusesBadFleetConfig: a bad config is a usage error at start-up,
// not a silently empty fleet.
func TestTUIRunRefusesBadFleetConfig(t *testing.T) {
	base := t.TempDir()
	p := writeFleetConfig(t, base, `{"version":1,"buses":[]}`, 0o644)
	env := map[string]string{client.EnvIdentityDir: filepath.Join(base, "id")}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	var out, errb strings.Builder
	started := false
	code := run([]string{"-fleet-config", p}, &out, &errb, lookup, func(tea.Model) error { started = true; return nil })
	if code != exitUsage || started {
		t.Fatalf("exit %d started=%v stderr=%q; want exit %d and no UI", code, started, errb.String(), exitUsage)
	}
	if !strings.Contains(errb.String(), "fleet") {
		t.Fatalf("stderr does not name the fleet config: %q", errb.String())
	}
	// The variable works the same way.
	env[envFleetConfig] = p
	errb.Reset()
	if code := run(nil, &out, &errb, lookup, func(tea.Model) error { started = true; return nil }); code != exitUsage || started {
		t.Fatalf("env: exit %d started=%v", code, started)
	}
	// Through run(), an entry naming the TUI's agent identity directory or
	// its operator identity directory is refused: both are passed down.
	opDir := filepath.Join(base, "op")
	env[envOperatorIdentityDir] = opDir
	for _, dir := range []string{env[client.EnvIdentityDir], opDir} {
		d := t.TempDir()
		cp := writeFleetConfig(t, d, `{"version":1,"buses":[`+fleetEntryJSON("a", dir)+`]}`, 0o600)
		errb.Reset()
		started = false
		code := run([]string{"-fleet-config", cp}, &out, &errb, lookup, func(tea.Model) error { started = true; return nil })
		if code != exitUsage || started || !strings.Contains(errb.String(), "this TUI's own") {
			t.Fatalf("run with a fleet entry naming %s: exit %d started=%v stderr=%q", dir, code, started, errb.String())
		}
	}
	delete(env, envOperatorIdentityDir)

	// And without either, the TUI starts as before.
	delete(env, envFleetConfig)
	var mu sync.Mutex
	var got model
	if code := run(nil, &out, &errb, lookup, func(m tea.Model) error { mu.Lock(); got = m.(model); mu.Unlock(); return nil }); code != exitOK {
		t.Fatalf("no fleet config: exit %d stderr=%q", code, errb.String())
	}
	if got.fleet.configured {
		t.Fatal("a fleet is configured with no config file")
	}
}
