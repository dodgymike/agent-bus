package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// TestTUIMonitorShortTerminal is TUI-17-FU-MONITORBUDGET's proof: the monitor
// view never draws more lines than the terminal has room for below the
// model's own header, including on a terminal shorter than the monitor's
// header plus footer (the same overflow TUI-17 closed in participant.go).
// Below that point it collapses to one line that still names the view and
// the way out.
func TestTUIMonitorShortTerminal(t *testing.T) {
	const reserved = 2
	for _, height := range []int{1, 2, 3, 4, 5, 6, 7, 8, 10, 12, 20} {
		p := newParticipant(context.Background(), nil)
		p.self, p.hasSelf = client.Identity{AgentID: selfID, BusID: "bus-a"}, true
		p.height = height
		p.inbox = []entry{
			{id: "bus-a-1", from: "bus-a.alice", to: []string{selfID}, sentAt: "T1"},
			{outgoing: true, id: "bus-a-2", to: []string{"bus-a.alice"}, sentAt: "T2"},
		}
		mon := newMonitor(context.Background(), nil)
		mon.now = func() time.Time { return monNow }
		mon.rosterAt = monNow
		mon.roster = []client.AgentSummary{{AgentID: "bus-a.alice"}, {AgentID: selfID}}
		v := mon.render(&p, reserved)
		n := len(strings.Split(v, "\n"))
		want := height - reserved
		if want < 1 {
			want = 1
		}
		if n > want {
			t.Errorf("height=%d: rendered %d lines, want <= %d:\n%q", height, n, want, v)
		}
		if n == 1 && (!strings.Contains(v, "monitor") || !strings.Contains(v, "q quit")) {
			t.Errorf("height=%d: single-line fallback does not name the view and the way out: %q", height, v)
		}
	}
}
