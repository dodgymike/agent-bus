package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/dodgymike/agent-bus/client"
)

// These tests prove the monitor's VIEW MODEL (monitorRows) and its async
// fetch discipline. They do not, and cannot, prove that a terminal draws the
// rows correctly; that is human judgement (TUI-4).

var monNow = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

func baseState() monitorState {
	return monitorState{
		now:         monNow,
		self:        client.Identity{AgentID: selfID, BusID: "bus-a", BusURL: "https://127.0.0.1:8080"},
		hasSelf:     true,
		callTimeout: monitorCallTimeout,
		staleAfter:  monitorStaleAfter,
		hasWatcher:  true,
		watching:    true,
		livHasBus:   true,
	}
}

func texts(rows []monitorRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.text
	}
	return out
}

func joined(rows []monitorRow) string { return strings.Join(texts(rows), "\n") }

// rowWith returns the first row containing sub, failing if none does.
func rowWith(t *testing.T, rows []monitorRow, sub string) monitorRow {
	t.Helper()
	for _, r := range rows {
		if strings.Contains(r.text, sub) {
			return r
		}
	}
	t.Fatalf("no row contains %q; rows:\n%s", sub, joined(rows))
	return monitorRow{}
}

func indexOf(t *testing.T, rows []monitorRow, sub string) int {
	t.Helper()
	for i, r := range rows {
		if strings.Contains(r.text, sub) {
			return i
		}
	}
	t.Fatalf("no row contains %q; rows:\n%s", sub, joined(rows))
	return -1
}

// TestTUIMonitorModel is TUI-4's proof: the pure view model orders, truncates,
// marks staleness, handles an empty roster and an outstanding call, shows the
// data client/ cannot provide as "unavailable", sanitises bus text and never
// carries a message body.
func TestTUIMonitorModel(t *testing.T) {
	t.Run("ordering", func(t *testing.T) {
		s := baseState()
		s.rosterAt = monNow.Add(-time.Second)
		s.roster = []client.AgentSummary{{AgentID: "bus-b.zed"}, {AgentID: "bus-a.alice"}, {AgentID: selfID}, {AgentID: "bus-a.bob"}}
		s.flow = []flowItem{
			{from: "bus-a.alice", to: []string{selfID}, sentAt: "T1"},
			{outgoing: true, to: []string{"bus-a.alice"}, sentAt: "T2"},
			{from: "bus-b.zed", broadcast: true, sentAt: "T3"},
		}
		rows := monitorRows(s, 100, 0)
		a, b, me, z := indexOf(t, rows, "  bus-a.alice"), indexOf(t, rows, "  bus-a.bob"), indexOf(t, rows, "  "+selfID), indexOf(t, rows, "  bus-b.zed")
		if !(a < b && b < me && me < z) {
			t.Errorf("roster not sorted by fully qualified id: alice=%d bob=%d me=%d zed=%d\n%s", a, b, me, z, joined(rows))
		}
		if !strings.Contains(rows[me].text, "(you)") {
			t.Errorf("own row not marked: %q", rows[me].text)
		}
		t3, t2, t1 := indexOf(t, rows, "T3  bus-b.zed -> (broadcast)"), indexOf(t, rows, "T2  you -> bus-a.alice"), indexOf(t, rows, "T1  bus-a.alice -> "+selfID)
		if !(t3 < t2 && t2 < t1) {
			t.Errorf("flow not newest first: T3=%d T2=%d T1=%d", t3, t2, t1)
		}
		if h := rowWith(t, rows, "inbox flow"); !strings.Contains(h.text, "received 2 · sent 1") {
			t.Errorf("flow counts wrong: %q", h.text)
		}
	})

	t.Run("empty roster", func(t *testing.T) {
		s := baseState()
		rows := monitorRows(s, 100, 0)
		if h := rowWith(t, rows, "roster"); !strings.Contains(h.text, "0 agent(s) · not loaded yet") {
			t.Errorf("never-loaded header: %q", h.text)
		}
		rowWith(t, rows, "(no roster yet)")
		rowWith(t, rows, "(nothing delivered to or sent by you yet)")

		s.rosterAt = monNow
		rows = monitorRows(s, 100, 0)
		rowWith(t, rows, "(the bus listed no agents)")
		if h := rowWith(t, rows, "roster"); !strings.Contains(h.text, "0 agent(s) · updated 0s ago") || h.kind == rowWarn {
			t.Errorf("loaded-empty header: %+v", h)
		}

		s = baseState()
		s.hasSelf = false
		rowWith(t, monitorRows(s, 100, 0), "(no identity loaded)")
	})

	t.Run("staleness thresholds", func(t *testing.T) {
		for _, tc := range []struct {
			age   time.Duration
			want  string
			stale bool
		}{
			{0, "updated 0s ago", false},
			{monitorStaleAfter - time.Second, "updated 44s ago", false},
			{monitorStaleAfter - time.Millisecond, "updated 44s ago", false},
			{monitorStaleAfter, "STALE: last updated 45s ago", true},
			{10 * time.Minute, "STALE: last updated 10m0s ago", true},
		} {
			s := baseState()
			s.rosterAt = monNow.Add(-tc.age)
			s.roster = []client.AgentSummary{{AgentID: selfID}}
			h := rowWith(t, monitorRows(s, 100, 0), "roster ")
			if !strings.Contains(h.text, tc.want) {
				t.Errorf("age %s: header %q, want %q", tc.age, h.text, tc.want)
			}
			if (h.kind == rowWarn) != tc.stale {
				t.Errorf("age %s: warn=%v, want %v", tc.age, h.kind == rowWarn, tc.stale)
			}
		}

		// A failed refresh after a good one keeps the old roster and says so.
		s := baseState()
		s.rosterAt = monNow.Add(-20 * time.Second)
		s.roster = []client.AgentSummary{{AgentID: selfID}}
		s.rosterErr, s.rosterErrAt = "connection refused", monNow
		rows := monitorRows(s, 100, 0)
		if h := rowWith(t, rows, "roster "); !strings.Contains(h.text, "last refresh failed: connection refused") || h.kind != rowWarn {
			t.Errorf("failed refresh: %+v", h)
		}
		rowWith(t, rows, "  "+selfID)

		// A failure with no roster ever loaded.
		s = baseState()
		s.rosterErr = "tls: bad certificate"
		if h := rowWith(t, monitorRows(s, 100, 0), "roster "); !strings.Contains(h.text, "unavailable: tls: bad certificate") || h.kind != rowWarn {
			t.Errorf("never-loaded failure: %+v", h)
		}
	})

	t.Run("outstanding call", func(t *testing.T) {
		s := baseState()
		s.inFlight = monNow.Add(-2 * time.Second)
		if h := rowWith(t, monitorRows(s, 100, 0), "roster "); !strings.Contains(h.text, "refreshing") || h.kind == rowWarn {
			t.Errorf("in-flight within deadline: %+v", h)
		}
		s.inFlight = monNow.Add(-(monitorCallTimeout + 5*time.Second))
		h := rowWith(t, monitorRows(s, 100, 0), "roster ")
		if !strings.Contains(h.text, "request outstanding 15s, past its 10s deadline: the bus is not responding") || h.kind != rowWarn {
			t.Errorf("hung call: %+v", h)
		}
	})

	t.Run("unavailable data names its owner", func(t *testing.T) {
		rows := monitorRows(baseState(), 100, 0)
		// health is no longer unavailable: TUI-20 renders it from
		// client.Health/Info (TestTUIMonitorHealth). counters is no longer
		// unavailable either (see the next subtest): only telemetry still has
		// no accessor anywhere.
		for _, want := range []struct{ label, owner string }{
			{"telemetry", "ADMIN-C3"},
		} {
			r := rowWith(t, rows, want.label+" ")
			if !strings.Contains(r.text, "unavailable") || !strings.Contains(r.text, want.owner) {
				t.Errorf("%s row %q: want unavailable + %s", want.label, r.text, want.owner)
			}
		}
	})

	t.Run("counters data points at the operator view, not 'unavailable'", func(t *testing.T) {
		rows := monitorRows(baseState(), 100, 0)
		r := rowWith(t, rows, "counters ")
		if strings.Contains(r.text, "unavailable") {
			t.Errorf("counters row %q: still claims unavailable, but TUI-22 added an accessor (ADMIN-8)", r.text)
		}
		if !strings.Contains(r.text, "operator view") || !strings.Contains(r.text, "key 5") || !strings.Contains(r.text, "ADMIN-8") {
			t.Errorf("counters row %q: want it to point at the operator view's status pane (key 5, then s) and name ADMIN-8", r.text)
		}
	})

	t.Run("height and width bounds", func(t *testing.T) {
		s := baseState()
		s.rosterAt = monNow
		for i := 0; i < 50; i++ {
			s.roster = append(s.roster, client.AgentSummary{AgentID: fmt.Sprintf("bus-a.agent-%02d", i), Name: strings.Repeat("n", 200)})
			s.flow = append(s.flow, flowItem{from: "bus-a.alice", to: []string{selfID}, sentAt: fmt.Sprintf("T%02d", i)})
		}
		for budget := 0; budget <= 120; budget++ {
			for _, width := range []int{0, 1, 10, 40, 80} {
				rows := monitorRows(s, budget, width)
				if len(rows) > budget {
					t.Fatalf("budget %d width %d: %d rows", budget, width, len(rows))
				}
				for _, r := range rows {
					if width > 0 && lipgloss.Width(r.text) > width {
						t.Fatalf("budget %d width %d: row %q is %d cells", budget, width, r.text, lipgloss.Width(r.text))
					}
				}
			}
		}
		// 30 rows: 9 fixed (bus, 4 unavailable, blank, roster heading,
		// blank, flow heading) leave 21; the roster gets 11, the flow 10.
		rows := monitorRows(s, 30, 0)
		if len(rows) != 30 {
			t.Fatalf("budget 30: %d rows\n%s", len(rows), joined(rows))
		}
		rowWith(t, rows, "… 40 more agent(s) not shown")
		rowWith(t, rows, "… 41 more older message(s) not shown")
		rowWith(t, rows, "  T49  bus-a.alice") // newest kept
		rowWith(t, rows, "inbox flow")
		// Everything fits: no "more" rows.
		if j := joined(monitorRows(s, 200, 0)); strings.Contains(j, "not shown") {
			t.Errorf("budget 200 truncated:\n%s", j)
		}
		// A wide CJK name is cut by cells, not runes.
		w := baseState()
		w.roster = []client.AgentSummary{{AgentID: selfID, Name: strings.Repeat("界", 30)}}
		for _, r := range monitorRows(w, 100, 20) {
			if lipgloss.Width(r.text) > 20 {
				t.Errorf("wide row %q is %d cells", r.text, lipgloss.Width(r.text))
			}
		}
	})

	// TUI-26 L3 + orchestrator PTY finding (12x60): a terminal too short for
	// the roster/flow skeleton (headings, separators, bodies) must still say
	// agents exist, not silently drop the roster with no trace. Budget 6 is
	// exactly the 12-row terminal case: 5 fixed rows (bus + 3 unavailable +
	// liveness) leave 1 spare row, not enough for even the roster heading.
	t.Run("short terminal: roster pushed out gets a continuation, not silence", func(t *testing.T) {
		s := baseState()
		s.rosterAt = monNow
		s.roster = []client.AgentSummary{{AgentID: "bus-a.alice"}, {AgentID: "bus-a.bob"}}
		s.flow = []flowItem{{from: "bus-a.alice", to: []string{selfID}, sentAt: "T1"}}
		const budget = 6 // len(fixed) == 5, so budget > len(fixed): the degraded branch fires.
		rows := monitorRows(s, budget, 0)
		if len(rows) != budget {
			t.Fatalf("budget %d: %d rows\n%s", budget, len(rows), joined(rows))
		}
		if j := joined(rows); !strings.Contains(j, "not shown") {
			t.Errorf("roster pushed out with no continuation indicator:\n%s", j)
		}
		if strings.Contains(joined(rows), "roster ") {
			t.Errorf("roster heading should not fit at budget %d, but one rendered:\n%s", budget, joined(rows))
		}

		// Below the fixed rows' own footprint there is no room to say
		// anything at all; the old silent truncation is the only option.
		s2 := baseState()
		s2.roster = []client.AgentSummary{{AgentID: "bus-a.alice"}}
		if j := joined(monitorRows(s2, 3, 0)); strings.Contains(j, "not shown") {
			t.Errorf("budget below len(fixed) should not claim a continuation it has no room for:\n%s", j)
		}
	})

	// TUI-26 (110-column orchestrator PTY finding, compounded by TUI-21's
	// liveness column): column order is a truncation PRIORITY. Id is never
	// shortened (invariant 2); liveness state/age and the "(you)" marker are
	// next; the display name follows; the enrolled timestamp — least
	// essential — goes last and is the first thing fitWidth cuts.
	t.Run("column priority: id, liveness and (you) outlive the enrolled timestamp at width", func(t *testing.T) {
		three := int64(3)
		s := baseState()
		s.roster = []client.AgentSummary{{
			AgentID:    selfID,
			Name:       strings.Repeat("display-name-", 4),
			EnrolledAt: "2026-10-02T00:00:00.000000000Z",
		}}
		s.liveness = map[string]livenessInfo{
			selfID: {entry: client.LivenessEntry{AgentID: selfID, State: client.LivenessAlive, AgeS: &three}, at: monNow},
		}
		s.livHasBus, s.livLoaded, s.livThreshS = true, true, 90
		for _, width := range []int{60, 80, 110, 160} {
			// "  "+selfID: the roster row, not the bus-identity line (which
			// also names selfID as "you: ...").
			row := rowWith(t, monitorRows(s, 100, width), "  "+selfID)
			if !strings.Contains(row.text, selfID) {
				t.Errorf("width %d: id truncated away: %q", width, row.text)
			}
			if !strings.Contains(row.text, "alive 3s") {
				t.Errorf("width %d: liveness cell lost before less important columns: %q", width, row.text)
			}
			if !strings.Contains(row.text, "(you)") {
				t.Errorf("width %d: (you) marker lost before less important columns: %q", width, row.text)
			}
		}
	})

	t.Run("bus text is terminal-safe", func(t *testing.T) {
		evil := "bus-a.x\x1b[2J\x1b]0;pwned\x07‮evil\r\nforged"
		s := baseState()
		s.self.BusURL = "https://h/\x1b[31m"
		s.rosterAt = monNow
		s.roster = []client.AgentSummary{{AgentID: evil, Name: evil, EnrolledAt: evil}}
		s.rosterErr = evil
		s.flow = []flowItem{{from: evil, to: []string{evil}, sentAt: evil}, {outgoing: true, conversation: evil}}
		for _, r := range monitorRows(s, 100, 0) {
			for _, bad := range []string{"\x1b", "\x07", "‮", "\r", "\n"} {
				if strings.Contains(r.text, bad) {
					t.Errorf("row carries %q: %q", bad, r.text)
				}
			}
		}
	})

	t.Run("no message body reaches the monitor", func(t *testing.T) {
		const secret = "SECRET-BODY-TEXT"
		p := newParticipant(context.Background(), nil)
		p.self, p.hasSelf = client.Identity{AgentID: selfID, BusID: "bus-a"}, true
		p.inbox = []entry{
			{id: "bus-a-1", from: "bus-a.alice", to: []string{selfID}, sentAt: "T1", body: []byte(secret)},
			{outgoing: true, id: "bus-a-2", to: []string{"bus-a.alice"}, sentAt: "T2", body: []byte(secret + "-out")},
		}
		mon := newMonitor(context.Background(), nil)
		mon.now = func() time.Time { return monNow }
		out := mon.render(&p, 2)
		if strings.Contains(out, secret) {
			t.Fatalf("monitor rendered a message body:\n%s", out)
		}
		if !strings.Contains(out, "T1  bus-a.alice -> "+selfID) || !strings.Contains(out, "T2  you -> bus-a.alice") {
			t.Errorf("flow metadata missing:\n%s", out)
		}
	})
}

// monFake is a monitorBus whose Agents call is scripted per test.
type monFake struct {
	mu      sync.Mutex
	calls   int
	agents  func(ctx context.Context) (client.AgentList, error)
	started chan struct{}

	watchLiveness func(ctx context.Context, opts client.LivenessWatchOptions, handle func(client.LivenessUpdate) error) (client.LivenessWatchStats, error)
}

func (f *monFake) Agents(ctx context.Context) (client.AgentList, error) {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	if f.started != nil {
		f.started <- struct{}{}
	}
	return f.agents(ctx)
}

// WatchLiveness lets monFake double as the livBus interface (TUI-21): nil
// unless a test scripts it, matching monitor's "livBus is nil unless the
// underlying bus supports WatchLiveness" contract.
func (f *monFake) WatchLiveness(ctx context.Context, opts client.LivenessWatchOptions, handle func(client.LivenessUpdate) error) (client.LivenessWatchStats, error) {
	if f.watchLiveness != nil {
		return f.watchLiveness(ctx, opts, handle)
	}
	return client.LivenessWatchStats{}, nil
}

func (f *monFake) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// runAsync runs cmd the way bubbletea does, off the update goroutine,
// fanning a batch out to its members.
func runAsync(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go func() {
		if b, ok := cmd().(tea.BatchMsg); ok {
			for _, c := range b {
				if c != nil {
					go c()
				}
			}
		}
	}()
}

// TestTUIMonitorModelHungCall: a roster call that never returns, even past
// its deadline, must not stall Update or View and must not stack further
// calls; a call that honours its deadline ends as a visible error.
func TestTUIMonitorModelHungCall(t *testing.T) {
	t.Run("call ignores its deadline", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		f := &monFake{started: make(chan struct{}, 4), agents: func(context.Context) (client.AgentList, error) {
			<-release // ignores ctx entirely
			return client.AgentList{}, nil
		}}
		clock := monNow
		m := model{p: newParticipant(context.Background(), nil), mon: newMonitor(context.Background(), f)}
		m.mon.now = func() time.Time { return clock }

		done := make(chan struct{})
		var cmd tea.Cmd
		go func() {
			nm, c := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("4")})
			m, cmd = nm.(model), c
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("opening the monitor blocked")
		}
		if !m.mon.active || cmd == nil || m.mon.inFlight.IsZero() {
			t.Fatalf("open: active=%v cmd=%v inFlight=%v", m.mon.active, cmd != nil, m.mon.inFlight)
		}
		// Run the fetch the way bubbletea does, off the update goroutine.
		runAsync(cmd)
		<-f.started

		// A second fetch while one is outstanding is not issued.
		if c := m.mon.fetch(); c != nil {
			t.Fatal("fetch issued a second call while one was outstanding")
		}
		clock = clock.Add(monitorCallTimeout + 3*time.Second)
		viewDone := make(chan string)
		go func() { viewDone <- m.View() }()
		select {
		case v := <-viewDone:
			if !strings.Contains(v, "the bus is not responding") || !strings.Contains(v, "request outstanding 13s") {
				t.Errorf("view does not report the hung call:\n%s", v)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("View blocked behind a hung call")
		}
		// Pressing r while the call is still hung is not a silent no-op
		// (TUI-26 L2): fetch() itself stays a no-op while one call is
		// already outstanding, but the attempt now leaves a trace.
		nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
		m = nm.(model)
		if m.mon.refreshIgnoredAt.IsZero() {
			t.Fatal("r while hung: refreshIgnoredAt not recorded")
		}
		if v := m.View(); !strings.Contains(v, "r had no effect") {
			t.Errorf("r while hung: view does not say r had no effect:\n%s", v)
		}
		// Ticks keep running and do not stack calls.
		for i := 0; i < 5; i++ {
			nm, _ := m.Update(monitorTickMsg{})
			m = nm.(model)
		}
		if got := f.n(); got != 1 {
			t.Errorf("Agents called %d times while hung, want 1", got)
		}
	})

	t.Run("call honours its deadline", func(t *testing.T) {
		f := &monFake{agents: func(ctx context.Context) (client.AgentList, error) {
			<-ctx.Done()
			return client.AgentList{}, ctx.Err()
		}}
		mon := newMonitor(context.Background(), f)
		mon.callTimeout = 50 * time.Millisecond
		cmd := mon.fetch()
		got := make(chan tea.Msg)
		go func() { got <- cmd() }()
		var msg tea.Msg
		select {
		case msg = <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("the per-call deadline did not end the call")
		}
		am, ok := msg.(monitorAgentsMsg)
		if !ok || !errors.Is(am.err, context.DeadlineExceeded) {
			t.Fatalf("got %#v, want a deadline error", msg)
		}
		mon.agentsDone(am)
		if !mon.inFlight.IsZero() {
			t.Error("in-flight not cleared")
		}
		p := newParticipant(context.Background(), nil)
		if h := rowWith(t, monitorRows(mon.state(&p), 100, 0), "roster "); !strings.Contains(h.text, "unavailable: context deadline exceeded") {
			t.Errorf("header %q", h.text)
		}
		// The next fetch is allowed once the failed one is done.
		mon.lastStart = time.Time{}
		if mon.fetch() == nil {
			t.Error("no fetch after a failed one")
		}
	})
}

// TestTUIMonitorModelKeys: the monitor tab opens only from browse mode, leaves
// on 1-3/Tab, and swallows keys meant for a participant view that is not on
// screen.
func TestTUIMonitorModelKeys(t *testing.T) {
	f := &monFake{agents: func(context.Context) (client.AgentList, error) {
		return client.AgentList{Agents: []client.AgentSummary{{AgentID: selfID}}}, nil
	}}
	m := model{p: newParticipant(context.Background(), nil), mon: newMonitor(context.Background(), f)}
	key := func(s string) {
		var k tea.KeyMsg
		switch s {
		case "tab":
			k = tea.KeyMsg{Type: tea.KeyTab}
		default:
			k = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
		}
		nm, _ := m.Update(k)
		m = nm.(model)
	}

	m.p.mode = modeComposeBody
	key("4")
	if m.mon.active {
		t.Fatal("4 opened the monitor from a composer; it is text there")
	}
	m.p.mode = modeBrowse
	key("4")
	if !m.mon.active || !strings.Contains(m.View(), "[4 monitor]") {
		t.Fatalf("4 did not open the monitor:\n%s", m.View())
	}
	key("d") // participant's "DM by id" must not fire unseen
	if m.p.mode != modeBrowse {
		t.Error("a participant key acted while the monitor was shown")
	}
	key("2")
	if m.mon.active || m.p.view != viewAgents {
		t.Errorf("2 from the monitor: active=%v view=%v", m.mon.active, m.p.view)
	}
	key("4")
	key("tab")
	if m.mon.active || m.p.view != viewInbox {
		t.Errorf("tab from the monitor: active=%v view=%v", m.mon.active, m.p.view)
	}
	// A tick after leaving stops the tick chain.
	nm, cmd := m.Update(monitorTickMsg{})
	m = nm.(model)
	if cmd != nil || m.mon.ticking {
		t.Error("tick chain kept running after the monitor was left")
	}
}

// TestTUIMonitorHeaderListsOperatorKey is TUI-31: the monitor view's header
// legend must list key 5 (the operator view, ADMIN-10/INVMINT-11) alongside
// the other keys, the same way it already lists "[4 monitor]" itself.
func TestTUIMonitorHeaderListsOperatorKey(t *testing.T) {
	f := &monFake{agents: func(context.Context) (client.AgentList, error) {
		return client.AgentList{Agents: []client.AgentSummary{{AgentID: selfID}}}, nil
	}}
	m := model{p: newParticipant(context.Background(), nil), mon: newMonitor(context.Background(), f)}
	m.p.mode = modeBrowse
	nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("4")})
	m = nm.(model)
	if !m.mon.active || !strings.Contains(m.View(), "5 operator") {
		t.Fatalf("monitor header does not list key 5 (operator):\n%s", m.View())
	}
}

// TestTUIMonitorModelQuitKeys proves q and Esc quit the WHOLE program while
// the monitor (key 4) is the active view, not just while a participant view
// is shown (TestTUIQuitKeys in main_test.go already covers that case).
// updateMonitor deliberately returns (nil, false) for these two keys so the
// global q/Esc handling in model.Update (main.go) applies uniformly; this is
// the reviewer L1 test gap closed by TUI-26.
func TestTUIMonitorModelQuitKeys(t *testing.T) {
	for _, k := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune("q")},
		{Type: tea.KeyEsc},
	} {
		f := &monFake{agents: func(context.Context) (client.AgentList, error) {
			return client.AgentList{}, nil
		}}
		m := model{p: newParticipant(context.Background(), nil), mon: newMonitor(context.Background(), f)}
		m.p.mode = modeBrowse
		nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("4")})
		m = nm.(model)
		if !m.mon.active {
			t.Fatalf("key %q: monitor did not open", k.String())
		}
		_, cmd := m.Update(k)
		if cmd == nil {
			t.Fatalf("key %q while monitor active: no command returned, want tea.Quit", k.String())
		}
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Errorf("key %q while monitor active: command did not produce tea.QuitMsg", k.String())
		}
	}
}

// TestTUIMonitorLiveness is TUI-21's proof: real per-agent liveness state and
// age render in the roster and the feed status row, driven by
// client.WatchLiveness via monitor.applyLiveness, replacing the static
// "unavailable (LIVE-6)" row.
func TestTUIMonitorLiveness(t *testing.T) {
	t.Run("state and age render in the roster and the feed row", func(t *testing.T) {
		three, oneForty := int64(3), int64(140)
		s := baseState()
		s.roster = []client.AgentSummary{{AgentID: "bus-a.alice"}, {AgentID: "bus-a.bob"}, {AgentID: "bus-a.carol"}}
		s.liveness = map[string]livenessInfo{
			"bus-a.alice": {entry: client.LivenessEntry{AgentID: "bus-a.alice", State: client.LivenessAlive, AgeS: &three}, at: monNow},
			"bus-a.bob":   {entry: client.LivenessEntry{AgentID: "bus-a.bob", State: client.LivenessStale, AgeS: &oneForty}, at: monNow},
			"bus-a.carol": {entry: client.LivenessEntry{AgentID: "bus-a.carol", State: client.LivenessUnknown}, at: monNow},
		}
		s.livThreshS, s.livLoaded, s.livHasBus = 90, true, true
		rows := monitorRows(s, 100, 0)
		if r := rowWith(t, rows, "bus-a.alice"); !strings.Contains(r.text, "alive 3s") {
			t.Errorf("alice row: %q", r.text)
		}
		if r := rowWith(t, rows, "bus-a.bob"); !strings.Contains(r.text, "stale 140s") {
			t.Errorf("bob row: %q", r.text)
		}
		if r := rowWith(t, rows, "bus-a.carol"); !strings.Contains(r.text, "unknown") {
			t.Errorf("carol row: %q", r.text)
		}
		lv := rowWith(t, rows, "liveness ")
		if !strings.Contains(lv.text, "watching") || !strings.Contains(lv.text, "threshold 90s") {
			t.Errorf("liveness row: %q", lv.text)
		}
	})

	t.Run("age extrapolates between pushes", func(t *testing.T) {
		three := int64(3)
		s := baseState()
		s.roster = []client.AgentSummary{{AgentID: "bus-a.alice"}}
		s.liveness = map[string]livenessInfo{
			"bus-a.alice": {entry: client.LivenessEntry{AgentID: "bus-a.alice", State: client.LivenessAlive, AgeS: &three}, at: monNow.Add(-10 * time.Second)},
		}
		s.livThreshS, s.livLoaded, s.livHasBus = 90, true, true
		rows := monitorRows(s, 100, 0)
		if r := rowWith(t, rows, "bus-a.alice"); !strings.Contains(r.text, "alive 13s") {
			t.Errorf("extrapolated age: %q, want 13s (3s entry + 10s elapsed)", r.text)
		}
	})

	t.Run("reset replaces, delta upserts", func(t *testing.T) {
		mon := newMonitor(context.Background(), nil)
		mon.now = func() time.Time { return monNow }
		a1, a2 := int64(1), int64(2)
		mon.applyLiveness(client.LivenessUpdate{
			Reset:      true,
			ThresholdS: 90,
			Agents: []client.LivenessEntry{
				{AgentID: "bus-a.alice", State: client.LivenessAlive, AgeS: &a1},
				{AgentID: "bus-a.bob", State: client.LivenessAlive, AgeS: &a2},
			},
		})
		if _, ok := mon.liveness["bus-a.alice"]; !ok {
			t.Fatal("alice missing after reset")
		}
		bobBefore, ok := mon.liveness["bus-a.bob"]
		if !ok {
			t.Fatal("bob missing after reset")
		}

		a3 := int64(30)
		mon.applyLiveness(client.LivenessUpdate{
			ThresholdS: 90,
			Agents: []client.LivenessEntry{
				{AgentID: "bus-a.alice", State: client.LivenessStale, AgeS: &a3},
			},
		})
		bobAfter, ok := mon.liveness["bus-a.bob"]
		if !ok || bobAfter.entry.State != bobBefore.entry.State || *bobAfter.entry.AgeS != *bobBefore.entry.AgeS {
			t.Errorf("bob changed on an unrelated delta: before=%+v after=%+v", bobBefore, bobAfter)
		}
		alice, ok := mon.liveness["bus-a.alice"]
		if !ok || alice.entry.State != client.LivenessStale || alice.entry.AgeS == nil || *alice.entry.AgeS != 30 {
			t.Errorf("alice not upserted: %+v", alice)
		}
	})

	t.Run("removed drops the entry", func(t *testing.T) {
		mon := newMonitor(context.Background(), nil)
		mon.now = func() time.Time { return monNow }
		a1 := int64(1)
		mon.applyLiveness(client.LivenessUpdate{
			Reset:      true,
			ThresholdS: 90,
			Agents:     []client.LivenessEntry{{AgentID: "bus-a.alice", State: client.LivenessAlive, AgeS: &a1}},
		})
		mon.applyLiveness(client.LivenessUpdate{
			ThresholdS: 90,
			Removed:    []client.LivenessRemoved{{AgentID: "bus-a.alice"}},
		})
		if _, ok := mon.liveness["bus-a.alice"]; ok {
			t.Fatal("alice still present after removal")
		}
		p := newParticipant(context.Background(), nil)
		s := mon.state(&p)
		if got := livenessCell(s, "bus-a.alice"); got != "unknown" {
			t.Errorf("removed agent cell: %q, want %q", got, "unknown")
		}
	})

	t.Run("liveness present but agent absent from roster", func(t *testing.T) {
		a1 := int64(1)
		s := baseState()
		s.roster = []client.AgentSummary{{AgentID: "bus-a.alice"}}
		s.liveness = map[string]livenessInfo{
			"bus-a.alice": {entry: client.LivenessEntry{AgentID: "bus-a.alice", State: client.LivenessAlive, AgeS: &a1}, at: monNow},
			"bus-a.ghost": {entry: client.LivenessEntry{AgentID: "bus-a.ghost", State: client.LivenessAlive, AgeS: &a1}, at: monNow},
		}
		s.livThreshS, s.livLoaded, s.livHasBus = 90, true, true
		if j := joined(monitorRows(s, 100, 0)); strings.Contains(j, "bus-a.ghost") {
			t.Errorf("an off-roster liveness entry leaked into the view:\n%s", j)
		}
	})

	t.Run("feed status variants", func(t *testing.T) {
		s := baseState()
		s.livHasBus = false
		if r := rowWith(t, monitorRows(s, 100, 0), "liveness "); !strings.Contains(r.text, "not connected") {
			t.Errorf("not connected: %q", r.text)
		}

		s = baseState()
		s.livHasBus, s.livLoaded, s.livThreshS = true, true, 90
		if r := rowWith(t, monitorRows(s, 100, 0), "liveness "); r.kind == rowWarn || !strings.Contains(r.text, "watching") {
			t.Errorf("watching normally: %+v", r)
		}

		s = baseState()
		s.livHasBus, s.livLoaded, s.livThreshS = true, true, 90
		s.livErr = "connection refused"
		r := rowWith(t, monitorRows(s, 100, 0), "liveness ")
		if r.kind != rowWarn || !strings.Contains(r.text, "last retry:") || !strings.Contains(r.text, "connection refused") {
			t.Errorf("retrying: %+v", r)
		}

		s = baseState()
		s.livHasBus = true
		s.livEndedErr = "context canceled"
		r = rowWith(t, monitorRows(s, 100, 0), "liveness ")
		if r.kind != rowWarn || !strings.Contains(r.text, "feed stopped") || !strings.Contains(r.text, "context canceled") {
			t.Errorf("stopped: %+v", r)
		}
	})

	t.Run("terminal-safe", func(t *testing.T) {
		evil := "bus-a.x\x1b[2J\x1b]0;pwned\x07‮evil\r\nforged"
		a1 := int64(1)
		s := baseState()
		s.roster = []client.AgentSummary{{AgentID: "bus-a.alice"}}
		s.liveness = map[string]livenessInfo{
			"bus-a.alice": {entry: client.LivenessEntry{AgentID: "bus-a.alice", State: evil, AgeS: &a1}, at: monNow},
		}
		s.livHasBus, s.livLoaded, s.livThreshS = true, true, 90
		s.livErr = evil
		for _, r := range monitorRows(s, 100, 0) {
			for _, bad := range []string{"\x1b", "\x07", "‮", "\r", "\n"} {
				if strings.Contains(r.text, bad) {
					t.Errorf("row carries %q: %q", bad, r.text)
				}
			}
		}
	})
}

// TestTUIMonitorLivenessPrunedAgainstRoster is TUI-27's proof: a liveness
// entry for an id the roster no longer carries is dropped from mon.liveness
// itself (not just hidden at render time) the next time the roster
// successfully refreshes, so a flaky or hostile bus that keeps emitting
// deltas for a departed id cannot grow the map without bound.
func TestTUIMonitorLivenessPrunedAgainstRoster(t *testing.T) {
	a1 := int64(1)
	f := &monFake{agents: func(context.Context) (client.AgentList, error) {
		return client.AgentList{Agents: []client.AgentSummary{{AgentID: "bus-a.alice"}}}, nil
	}}
	mon := newMonitor(context.Background(), f)
	clock := monNow
	mon.now = func() time.Time { return clock }
	mon.applyLiveness(client.LivenessUpdate{
		Reset: true,
		Agents: []client.LivenessEntry{
			{AgentID: "bus-a.alice", State: client.LivenessAlive, AgeS: &a1},
			{AgentID: "bus-a.ghost", State: client.LivenessAlive, AgeS: &a1},
		},
	})
	if len(mon.liveness) != 2 {
		t.Fatalf("setup: liveness has %d entries, want 2", len(mon.liveness))
	}

	// The roster call below must start AFTER both entries above were
	// observed, or pruneLiveness's "observed before this call started"
	// guard (added for the race below) would refuse to prune either.
	clock = clock.Add(time.Second)
	msg := mon.fetch()().(monitorAgentsMsg)
	mon.agentsDone(msg)

	if _, ok := mon.liveness["bus-a.ghost"]; ok {
		t.Error("bus-a.ghost still present after a roster refresh that no longer lists it")
	}
	if _, ok := mon.liveness["bus-a.alice"]; !ok {
		t.Error("bus-a.alice pruned even though the roster still lists it")
	}
	if len(mon.liveness) != 1 {
		t.Errorf("liveness has %d entries after pruning, want 1", len(mon.liveness))
	}
}

// TestTUIMonitorLivenessPruneRaceAgainstEnrolment is the reviewer's TUI-27
// regression: an agent that enrols WHILE a roster call is already in flight
// must not be pruned just because the roster response that call carries —
// taken BEFORE the agent enrolled — says nothing about it. The agent's
// liveness delta can race ahead of that stale response.
func TestTUIMonitorLivenessPruneRaceAgainstEnrolment(t *testing.T) {
	f := &monFake{agents: func(context.Context) (client.AgentList, error) {
		return client.AgentList{Agents: []client.AgentSummary{{AgentID: "bus-a.alice"}}}, nil
	}}
	mon := newMonitor(context.Background(), f)
	clock := monNow
	mon.now = func() time.Time { return clock }

	a1 := int64(1)
	// A ghost entry observed BEFORE the roster call starts: this one SHOULD
	// be pruned below, proving the guard still prunes when it is supposed
	// to (not just that nothing is ever pruned, which would also make bob
	// "survive" for the wrong reason).
	mon.applyLiveness(client.LivenessUpdate{
		Reset:  true,
		Agents: []client.LivenessEntry{{AgentID: "bus-a.ghost", State: client.LivenessAlive, AgeS: &a1}},
	})

	clock = clock.Add(time.Second)
	cmd := mon.fetch() // starts the call: sets mon.lastStart = clock, mon.inFlight = clock
	if cmd == nil || mon.lastStart.IsZero() {
		t.Fatalf("setup: fetch() did not start a call (cmd=%v lastStart=%v)", cmd != nil, mon.lastStart)
	}

	clock = clock.Add(time.Second)
	// bob enrols and the feed reports him alive WHILE the call above is
	// still outstanding (cmd has not been invoked yet).
	mon.applyLiveness(client.LivenessUpdate{
		Agents: []client.LivenessEntry{{AgentID: "bus-a.bob", State: client.LivenessAlive, AgeS: &a1}},
	})

	clock = clock.Add(time.Second)
	// The call finally returns with a roster taken before bob enrolled
	// (it only lists alice, from the monFake above).
	mon.agentsDone(cmd().(monitorAgentsMsg))

	if _, ok := mon.liveness["bus-a.bob"]; !ok {
		t.Error("bob pruned even though his liveness delta arrived after this roster call started")
	}
	if _, ok := mon.liveness["bus-a.ghost"]; ok {
		t.Error("ghost (observed before the call started) was not pruned — the guard is not pruning anything")
	}
}

// TestTUIMonitorLivenessHardBound is TUI-27's bound for the cases
// pruneLiveness cannot reach: the monitor view inactive (roster fetches
// stop, but the feed keeps applying deltas) or a roster call that keeps
// failing or never returns (TUI-26 L2) — security's finding that the
// per-refresh-only prune does not close the growth gap. applyLiveness
// itself refuses a brand-new, off-roster id once the bound is reached.
func TestTUIMonitorLivenessHardBound(t *testing.T) {
	mon := newMonitor(context.Background(), nil)
	mon.now = func() time.Time { return monNow }
	one := int64(1)
	for i := 0; i < livenessMaxExtra+50; i++ {
		mon.applyLiveness(client.LivenessUpdate{
			Agents: []client.LivenessEntry{{AgentID: fmt.Sprintf("bus-a.ghost-%d", i), State: client.LivenessAlive, AgeS: &one}},
		})
	}
	if len(mon.liveness) != livenessMaxExtra {
		t.Fatalf("liveness grew to %d entries, want capped at %d", len(mon.liveness), livenessMaxExtra)
	}

	// An existing tracked id still updates after the bound is reached.
	two := int64(2)
	mon.applyLiveness(client.LivenessUpdate{
		Agents: []client.LivenessEntry{{AgentID: "bus-a.ghost-0", State: client.LivenessStale, AgeS: &two}},
	})
	if got := mon.liveness["bus-a.ghost-0"].entry.State; got != client.LivenessStale {
		t.Errorf("an already-tracked id did not update once the bound was reached: state=%q", got)
	}

	// A roster member is never refused, even over the bound.
	mon.roster = []client.AgentSummary{{AgentID: "bus-a.alice"}}
	mon.applyLiveness(client.LivenessUpdate{
		Agents: []client.LivenessEntry{{AgentID: "bus-a.alice", State: client.LivenessAlive, AgeS: &one}},
	})
	if _, ok := mon.liveness["bus-a.alice"]; !ok {
		t.Error("a roster member was refused by the hard bound")
	}
}

// TestTUIMonitorLivenessAsync proves the liveness feed is started at most
// once across repeated open() calls and never blocks the caller.
func TestTUIMonitorLivenessAsync(t *testing.T) {
	t.Run("the feed starts at most once across repeated opens", func(t *testing.T) {
		var mu sync.Mutex
		calls := 0
		f := &monFake{
			agents: func(context.Context) (client.AgentList, error) { return client.AgentList{}, nil },
			watchLiveness: func(ctx context.Context, opts client.LivenessWatchOptions, handle func(client.LivenessUpdate) error) (client.LivenessWatchStats, error) {
				mu.Lock()
				calls++
				mu.Unlock()
				return client.LivenessWatchStats{}, nil
			},
		}
		mon := newMonitor(context.Background(), f)

		runAsync(mon.open())
		time.Sleep(50 * time.Millisecond)
		runAsync(mon.open())
		time.Sleep(50 * time.Millisecond)

		mu.Lock()
		got := calls
		mu.Unlock()
		if got != 1 {
			t.Errorf("WatchLiveness started %d times across two open() calls, want 1", got)
		}
	})
}
