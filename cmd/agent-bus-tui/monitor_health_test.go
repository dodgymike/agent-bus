package main

import (
	"context"
	"errors"
	"math"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// healthFake is a monitorBus (roster) that also offers the monitorHealthBus
// slice of client/ (TUI-20). Each call is scripted per test.
type healthFake struct {
	monFake

	hmu         sync.Mutex
	healthCalls int
	infoCalls   int
	health      func(ctx context.Context) (client.HealthStatus, error)
	info        func(ctx context.Context) (client.BusInfo, error)
	infoStarted chan struct{}
}

func (f *healthFake) Health(ctx context.Context) (client.HealthStatus, error) {
	f.hmu.Lock()
	f.healthCalls++
	f.hmu.Unlock()
	return f.health(ctx)
}

func (f *healthFake) Info(ctx context.Context) (client.BusInfo, error) {
	f.hmu.Lock()
	f.infoCalls++
	f.hmu.Unlock()
	if f.infoStarted != nil {
		f.infoStarted <- struct{}{}
	}
	return f.info(ctx)
}

func (f *healthFake) calls() (int, int) {
	f.hmu.Lock()
	defer f.hmu.Unlock()
	return f.healthCalls, f.infoCalls
}

func okHealth(context.Context) (client.HealthStatus, error) {
	return client.HealthStatus{Status: "ok"}, nil
}

func infoOf(busID, version string, up float64) func(context.Context) (client.BusInfo, error) {
	return func(context.Context) (client.BusInfo, error) {
		return client.BusInfo{BusID: busID, Version: version, UptimeSeconds: up, Discovery: "/v1/discovery"}, nil
	}
}

func rosterOK(context.Context) (client.AgentList, error) {
	return client.AgentList{Agents: []client.AgentSummary{{AgentID: selfID}}}, nil
}

// healthRowOf renders the monitor's model and returns its health row.
func healthRowOf(t *testing.T, mon *monitor) monitorRow {
	t.Helper()
	p := newParticipant(context.Background(), nil)
	p.self, p.hasSelf = client.Identity{AgentID: selfID, BusID: "bus-a"}, true
	return rowWith(t, monitorRows(mon.state(&p), 100, 0), "health ")
}

// runHealth runs one health fetch synchronously and applies its result.
func runHealth(t *testing.T, mon *monitor) {
	t.Helper()
	cmd := mon.healthFetch()
	if cmd == nil {
		t.Fatal("healthFetch issued no call")
	}
	msg, ok := cmd().(monitorHealthMsg)
	if !ok {
		t.Fatal("health fetch did not return a monitorHealthMsg")
	}
	mon.healthDone(msg)
}

// TestTUIMonitorHealth is TUI-20's proof: the monitor's health row shows the
// real bus id, version, uptime and health status from client.Health/Info
// (ADMIN-2), a hung call never stalls the view, an unreachable bus is reported
// as "unreachable since <age>" with the error kind rather than a blank, and
// every bus-supplied string has been through client.TerminalSafe.
func TestTUIMonitorHealth(t *testing.T) {
	t.Run("real bus id, version and health", func(t *testing.T) {
		f := &healthFake{monFake: monFake{agents: rosterOK}, health: okHealth, info: infoOf("bus-a", "v1.2.3", 3725)}
		m := model{p: newParticipant(context.Background(), nil), mon: newMonitor(context.Background(), f)}
		clock := monNow
		m.mon.now = func() time.Time { return clock }

		// Opening the view starts a health check, off the update goroutine.
		nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("4")})
		m = nm.(model)
		if m.mon.health.inFlight.IsZero() {
			t.Fatal("opening the monitor did not start a health check")
		}
		m.mon.health.inFlight = time.Time{} // discard the opener's call; run one here
		cmd := m.mon.healthFetch()
		clock = clock.Add(4 * time.Second)
		nm, _ = m.Update(cmd())
		m = nm.(model)

		r := healthRowOf(t, &m.mon)
		for _, want := range []string{"health     ok", "bus bus-a", "version v1.2.3", "up 1h2m5s", "checked 0s ago"} {
			if !strings.Contains(r.text, want) {
				t.Errorf("health row %q lacks %q", r.text, want)
			}
		}
		if strings.Contains(r.text, "unavailable") || strings.Contains(r.text, "ADMIN-2") {
			t.Errorf("health row still says unavailable: %q", r.text)
		}
		if r.kind == rowWarn {
			t.Errorf("a healthy bus is drawn as a warning: %q", r.text)
		}
		if !strings.Contains(m.View(), "version v1.2.3") {
			t.Errorf("View does not show the version:\n%s", m.View())
		}
	})

	t.Run("hostile strings go through TerminalSafe", func(t *testing.T) {
		hostileVer := "v1\x1b[2J\x1b]0;pwned\x07‮"
		hostileID := "bus-a\x1b[31m"
		hostileStatus := "ok\x1b[5m"
		f := &healthFake{
			monFake: monFake{agents: rosterOK},
			health: func(context.Context) (client.HealthStatus, error) {
				return client.HealthStatus{Status: hostileStatus}, nil
			},
			info: infoOf(hostileID, hostileVer, 1),
		}
		mon := newMonitor(context.Background(), f)
		mon.now = func() time.Time { return monNow }
		runHealth(t, &mon)
		r := healthRowOf(t, &mon)
		for _, bad := range []string{"\x1b", "\x07", "‮"} {
			if strings.Contains(r.text, bad) {
				t.Errorf("health row carries %q unsanitised: %q", bad, r.text)
			}
		}
		for _, want := range []string{client.TerminalSafe(hostileVer, false), client.TerminalSafe(hostileID, false), client.TerminalSafe(hostileStatus, false)} {
			if !strings.Contains(r.text, want) {
				t.Errorf("health row %q lacks the TerminalSafe form %q", r.text, want)
			}
		}
		// "ok" followed by control bytes is not "ok": the row warns.
		if r.kind != rowWarn {
			t.Errorf("a status other than ok is not a warning: %q", r.text)
		}

		// An error detail is bus-influenced too.
		f.health = func(context.Context) (client.HealthStatus, error) {
			return client.HealthStatus{}, &client.Error{Kind: client.KindServer, Op: "health", Message: "bad\x1b[2Jthing " + strings.Repeat("x", 1000)}
		}
		mon.lastStart = time.Time{}
		mon.health.lastStart = time.Time{}
		runHealth(t, &mon)
		r = healthRowOf(t, &mon)
		if strings.Contains(r.text, "\x1b") {
			t.Errorf("error detail unsanitised: %q", r.text)
		}
		if n := len([]rune(r.text)); n > 600 {
			t.Errorf("error detail not bounded: %d runes", n)
		}
	})

	t.Run("a hung Info call does not stall the view", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		f := &healthFake{
			monFake:     monFake{agents: rosterOK},
			health:      okHealth,
			infoStarted: make(chan struct{}, 4),
			info: func(context.Context) (client.BusInfo, error) {
				<-release // ignores ctx entirely
				return client.BusInfo{}, nil
			},
		}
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
		runAsync(cmd)
		select {
		case <-f.infoStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("the health check never called Info")
		}

		clock = clock.Add(2*monitorCallTimeout + 5*time.Second)
		viewDone := make(chan string)
		go func() { viewDone <- m.View() }()
		select {
		case v := <-viewDone:
			if !strings.Contains(v, "health check outstanding 25s") || !strings.Contains(v, "not responding") {
				t.Errorf("view does not report the hung health check:\n%s", v)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("View blocked behind a hung Info call")
		}
		if r := healthRowOf(t, &m.mon); r.kind != rowWarn {
			t.Errorf("hung health check is not a warning: %q", r.text)
		}

		// Ticks and r keep working and do not stack calls.
		for i := 0; i < 5; i++ {
			clock = clock.Add(monitorRefreshEvery)
			nm, _ := m.Update(monitorTickMsg{})
			m = nm.(model)
		}
		nm, _ := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
		m = nm.(model)
		if _, n := f.calls(); n != 1 {
			t.Errorf("Info called %d times while hung, want 1", n)
		}
	})

	t.Run("calls honour their per-call deadline", func(t *testing.T) {
		f := &healthFake{
			monFake: monFake{agents: rosterOK},
			health: func(ctx context.Context) (client.HealthStatus, error) {
				<-ctx.Done()
				return client.HealthStatus{}, ctx.Err()
			},
			info: infoOf("bus-a", "v1", 1),
		}
		mon := newMonitor(context.Background(), f)
		mon.callTimeout = 50 * time.Millisecond
		mon.now = func() time.Time { return monNow }
		cmd := mon.healthFetch()
		got := make(chan tea.Msg)
		go func() { got <- cmd() }()
		var msg tea.Msg
		select {
		case msg = <-got:
		case <-time.After(5 * time.Second):
			t.Fatal("the per-call deadline did not end the health call")
		}
		hm := msg.(monitorHealthMsg)
		if !errors.Is(hm.healthErr, context.DeadlineExceeded) {
			t.Fatalf("got %#v, want a deadline error", hm)
		}
		mon.healthDone(hm)
		if !mon.health.inFlight.IsZero() {
			t.Error("in-flight not cleared")
		}
		r := healthRowOf(t, &mon)
		if !strings.Contains(r.text, "UNREACHABLE since 0s") || !strings.Contains(r.text, "(timeout)") {
			t.Errorf("health row %q: want unreachable + timeout kind", r.text)
		}
		// A dead bus is asked once per check, not twice: Info is skipped.
		if _, n := f.calls(); n != 0 {
			t.Errorf("Info called %d times after Health failed, want 0", n)
		}
	})

	t.Run("unreachable since the first failure, with the error kind", func(t *testing.T) {
		up := true
		f := &healthFake{monFake: monFake{agents: rosterOK}, info: infoOf("bus-a", "v9", 10)}
		f.health = func(context.Context) (client.HealthStatus, error) {
			if up {
				return client.HealthStatus{Status: "ok"}, nil
			}
			return client.HealthStatus{}, &client.Error{Kind: client.KindNetwork, Op: "health", Message: "cannot reach the bus: connection refused"}
		}
		clock := monNow
		mon := newMonitor(context.Background(), f)
		mon.now = func() time.Time { return clock }
		runHealth(t, &mon) // ok at T

		up = false
		clock = clock.Add(15 * time.Second)
		runHealth(t, &mon) // first failure at T+15
		clock = clock.Add(15 * time.Second)
		runHealth(t, &mon) // second failure at T+30
		clock = clock.Add(10 * time.Second)

		r := healthRowOf(t, &mon)
		for _, want := range []string{"UNREACHABLE since 25s", "(network)", "connection refused", "last ok 40s ago", "bus-a", "v9"} {
			if !strings.Contains(r.text, want) {
				t.Errorf("health row %q lacks %q", r.text, want)
			}
		}
		if r.kind != rowWarn {
			t.Errorf("unreachable is not a warning: %q", r.text)
		}

		// Recovery clears the failure.
		up = true
		runHealth(t, &mon)
		r = healthRowOf(t, &mon)
		if strings.Contains(r.text, "UNREACHABLE") || !strings.Contains(r.text, "health     ok") {
			t.Errorf("after recovery: %q", r.text)
		}

		// Never reached at all: still a row, never a blank.
		f2 := &healthFake{monFake: monFake{agents: rosterOK}, info: infoOf("bus-a", "v9", 10),
			health: func(context.Context) (client.HealthStatus, error) {
				return client.HealthStatus{}, errors.New("plain failure")
			}}
		mon2 := newMonitor(context.Background(), f2)
		mon2.now = func() time.Time { return monNow }
		runHealth(t, &mon2)
		r = healthRowOf(t, &mon2)
		if !strings.Contains(r.text, "UNREACHABLE since 0s (error)") || !strings.Contains(r.text, "never reached") {
			t.Errorf("never-reached row %q", r.text)
		}
	})

	t.Run("health ok but Info failed", func(t *testing.T) {
		f := &healthFake{monFake: monFake{agents: rosterOK}, health: okHealth,
			info: func(context.Context) (client.BusInfo, error) {
				return client.BusInfo{}, &client.Error{Kind: client.KindVersionSkew, Op: "info", Message: "route not found"}
			}}
		mon := newMonitor(context.Background(), f)
		mon.now = func() time.Time { return monNow }
		runHealth(t, &mon)
		r := healthRowOf(t, &mon)
		if !strings.Contains(r.text, "health     ok") || !strings.Contains(r.text, "info failed (version_skew)") {
			t.Errorf("health row %q", r.text)
		}
		if r.kind != rowWarn {
			t.Errorf("a failed Info is not a warning: %q", r.text)
		}
	})

	t.Run("uptime is bounded for any float", func(t *testing.T) {
		inf := math.Inf(1)
		for _, c := range []struct {
			in   float64
			want string
		}{{3725.9, "1h2m5s"}, {-5, "0s"}, {math.NaN(), "0s"}, {1e300, "2562047h47m16s"}, {inf, "2562047h47m16s"}} {
			if got := uptime(c.in); got != c.want {
				t.Errorf("uptime(%v) = %q, want %q", c.in, got, c.want)
			}
		}
	})

	t.Run("not loaded, no accessor, and the row count is unchanged", func(t *testing.T) {
		f := &healthFake{monFake: monFake{agents: rosterOK}, health: okHealth, info: infoOf("bus-a", "v1", 1)}
		mon := newMonitor(context.Background(), f)
		mon.now = func() time.Time { return monNow }
		if r := healthRowOf(t, &mon); !strings.Contains(r.text, "not checked yet") {
			t.Errorf("before the first check: %q", r.text)
		}
		// A roster-only bus value has no Health/Info: say so, do not blank.
		ro := newMonitor(context.Background(), &monFake{agents: rosterOK})
		ro.now = func() time.Time { return monNow }
		if r := healthRowOf(t, &ro); !strings.Contains(r.text, "not connected") {
			t.Errorf("no accessor: %q", r.text)
		}
		if ro.healthFetch() != nil {
			t.Error("a bus without Health/Info was asked for its health")
		}
		// The health row replaces the old "unavailable" row: the fixed
		// block is still five rows (bus, health, counters, telemetry,
		// liveness), which the short-terminal tests depend on.
		rows := monitorRows(baseState(), 100, 0)
		if i := indexOf(t, rows, "liveness "); i != 4 {
			t.Errorf("liveness row at %d, want 4:\n%s", i, joined(rows))
		}
		if i := indexOf(t, rows, "health "); i != 1 {
			t.Errorf("health row at %d, want 1:\n%s", i, joined(rows))
		}
	})
}

// TestTUIMonitorHealthEndToEnd drives the monitor against a real agent-bus
// process through the TUI's own *client.Client: opening the view shows the
// bus's real id, its build version ("dev" for an untagged build) and "ok".
func TestTUIMonitorHealthEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a real bus; skipped under -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	_, invites := startE2EBus(t, 1)
	_, id, dir := enrolE2E(t, invites[0], "human")

	m, err := newModel(func(k string) (string, bool) {
		if k == client.EnvIdentityDir {
			return dir, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("newModel: %v", err)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })
	h.exec(h.m.Init())
	h.apply(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("4")})
	h.until("the health check to complete", func(m model) bool { return !m.mon.health.checkedAt.IsZero() })

	r := healthRowOf(t, &h.m.mon)
	for _, want := range []string{"health     ok", "bus " + id.BusID, "version dev"} {
		if !strings.Contains(r.text, want) {
			t.Errorf("health row %q lacks %q", r.text, want)
		}
	}
	if r.kind == rowWarn {
		t.Errorf("a healthy real bus is drawn as a warning: %q", r.text)
	}
	if v := h.m.View(); !strings.Contains(v, "bus "+id.BusID) {
		t.Errorf("View does not show the bus id:\n%s", v)
	}
}
