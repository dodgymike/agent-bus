package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// TestTUITabLegendsListFleetKey (TUI-33, follow-up to ADMIN-4): every other
// view's tab legend lists key 6 (the fleet view) the way TUI-31 added
// "5 operator", and from each of those views the key opens the fleet view, so
// the legend never names a key that does nothing.
func TestTUITabLegendsListFleetKey(t *testing.T) {
	t.Run("participant", func(t *testing.T) {
		h := newHarness(t, newFake())
		h.settle()
		if v := h.m.View(); !strings.Contains(v, "6 fleet") {
			t.Fatalf("participant tabs do not list key 6 (fleet):\n%s", v)
		}
		h.key(runeKey("6"))
		if !h.m.fleet.active {
			t.Fatal("6 in the participant view did not open the fleet view")
		}
	})

	t.Run("monitor", func(t *testing.T) {
		f := &monFake{agents: func(context.Context) (client.AgentList, error) {
			return client.AgentList{Agents: []client.AgentSummary{{AgentID: selfID}}}, nil
		}}
		m := model{p: newParticipant(context.Background(), nil), mon: newMonitor(context.Background(), f),
			fleet: newFleetView(context.Background(), "", nil)}
		m.p.mode = modeBrowse
		nm, _ := m.Update(runeKey("4"))
		m = nm.(model)
		if !m.mon.active || !strings.Contains(m.View(), "6 fleet") {
			t.Fatalf("monitor header does not list key 6 (fleet):\n%s", m.View())
		}
		nm, _ = m.Update(runeKey("6"))
		m = nm.(model)
		if !m.fleet.active || m.mon.active {
			t.Fatalf("6 in the monitor did not open the fleet view (fleet %v, monitor %v)", m.fleet.active, m.mon.active)
		}
	})

	t.Run("operator", func(t *testing.T) {
		h := operatorHarness(t, &fakeOpConn{me: client.OperatorWhoAmI{OperatorID: "op:bus-x.alice-1", ExpiresAt: time.Now().Add(time.Hour)}}, nil)
		h.m.p.width, h.m.p.height = 200, 40
		h.key(runeKey("5"))
		h.until("whoami", func(m model) bool { return m.op.who != nil })
		if v := h.m.View(); !strings.Contains(v, "6 fleet") {
			t.Fatalf("operator header does not list key 6 (fleet):\n%s", v)
		}
		h.key(runeKey("6"))
		if !h.m.fleet.active || h.m.op.active {
			t.Fatalf("6 on the operator home screen did not open the fleet view (fleet %v, operator %v)", h.m.fleet.active, h.m.op.active)
		}
	})

	t.Run("operator: 6 is text in a pane's prompt", func(t *testing.T) {
		h := operatorHarness(t, &fakeOpConn{me: client.OperatorWhoAmI{OperatorID: "op:bus-x.alice-1", ExpiresAt: time.Now().Add(time.Hour)}}, nil)
		h.key(runeKey("5"))
		h.until("whoami", func(m model) bool { return m.op.who != nil })
		h.key(runeKey(opRemoveAgentKey))
		h.key(runeKey("6"))
		if h.m.fleet.active || string(h.m.op.agentActions().rm.id) != "6" {
			t.Fatalf("6 in the remove prompt: fleet %v, id %q", h.m.fleet.active, string(h.m.op.agentActions().rm.id))
		}
	})
}

// TestTUIHelpNamesEveryOperatorPaneKey: --help names the key of every pane
// registered on the operator view (key 5), written "(<key>" followed by ")",
// "," or a space, as the existing "mint (m)" and "(c, typed" entries are, so
// a pane added without a help entry turns this red. The delimiter matters: a
// bare "(<key>" prefix is matched by unrelated text, as "(see
// CONTRACTS-CLI.md)" once matched key s (TUI-35).
func TestTUIHelpNamesEveryOperatorPaneKey(t *testing.T) {
	if len(operatorPanes) == 0 {
		t.Fatal("no operator panes are registered; this test would check nothing")
	}
	for _, k := range append([]string{"m"}, paneKeys()...) {
		if !helpNamesKey(usage, k) {
			t.Errorf("--help does not name operator key %q as \"(%s)\", \"(%s,\" or \"(%s \"", k, k, k, k)
		}
	}
	// The check itself: incidental text that begins with the key is not a
	// help entry.
	if helpNamesKey("(see CONTRACTS-CLI.md)", "s") || !helpNamesKey("bus status (s)", "s") || !helpNamesKey("(c, typed", "c") {
		t.Error("helpNamesKey does not tell a help entry from incidental text")
	}
	for _, want := range []string{"6 opens the read-only fleet view", "never reused"} {
		if !strings.Contains(usage, want) {
			t.Errorf("--help lacks %q", want)
		}
	}
}

// helpNamesKey reports whether text names key k as a help entry: "(k" then
// ")", "," or a space.
func helpNamesKey(text, k string) bool {
	for _, d := range []string{")", ",", " "} {
		if strings.Contains(text, "("+k+d) {
			return true
		}
	}
	return false
}

func paneKeys() []string {
	var ks []string
	for _, p := range operatorPanes {
		ks = append(ks, p.key)
	}
	return ks
}
