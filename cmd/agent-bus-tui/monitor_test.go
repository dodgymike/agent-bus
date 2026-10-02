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
		for _, want := range []struct{ label, owner string }{
			{"health", "ADMIN-2"}, {"counters", "ADMIN-8"}, {"telemetry", "ADMIN-C3"},
		} {
			r := rowWith(t, rows, want.label+" ")
			if !strings.Contains(r.text, "unavailable") || !strings.Contains(r.text, want.owner) {
				t.Errorf("%s row %q: want unavailable + %s", want.label, r.text, want.owner)
			}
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
