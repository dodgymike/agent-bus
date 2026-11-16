package main

import (
	"context"
	"os/exec"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// TestTUIMultiHumanIdentities (TUI-6) proves the "and other people" half of
// the TUI request: more than one human on the bus, each a distinct enrolled
// principal, exactly like any other agent.
//
// DECISIONS.md 2026-10-01 ("Scope of 'other people'") already settled the
// design question: a human IS an agent id. There is no new principal type,
// no role tier, and no new record kind — multiple humans are ordinary
// multi-agent enrolment, each redeeming its own invite (invariant 3) and
// getting its own server-minted `<bus-id>.<agent-id>` (invariants 1 and 2).
// This test proves that holds under the TUI specifically: two humans and one
// agent enrol on a real bus, run as two independent TUI models, and a
// human<->human DM and an agent->human DM each land on the correct
// identity. No id is collapsed, shortened or re-derived anywhere the MODEL
// touches it — not in an inbox entry, a draft's recipient, or the string
// `View()` returns. A near-maximal-length id proves this at the model
// layer and exercises the height-bounded renderer (participant.go's
// render, which always draws the identity header and footer in full and
// clamps only the scrollable list, so a long id cannot push the header off
// a short terminal) — `truncate()` in participant.go is used for the
// status line only, never for an id. This test does NOT exercise terminal
// WIDTH: `View()` returns the model's raw string, before bubbletea's own
// renderer line-wraps or truncates it to the terminal's column count at
// paint time, so a width claim would not be about anything this test can
// see.
//
// This is NOT an enumeration oracle (LIVE-7, still blocked/todo): the test
// reuses the existing Agents() roster call every enrolled principal already
// has, and adds no new surface that lets one principal learn about another
// beyond what TUI-5 already shipped.
func TestTUIMultiHumanIdentities(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a real bus; skipped under -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	_, invites := startE2EBus(t, 3)

	// human1's requested name is the longest AgentNamePattern
	// (internal/ids/agentid.go) admits: one leading letter plus 63 more, the
	// most MaxAgentIDLen's name component allows. The bus id adds more on
	// top, so the id itself — not a shortened stand-in — is what the model
	// and the height-bounded renderer have to carry.
	longName := "h" + strings.Repeat("x", 63)
	human1, human1ID, human1Dir := enrolE2E(t, invites[0], longName)
	human2, human2ID, human2Dir := enrolE2E(t, invites[1], "human-two")
	agent, agentID, agentDir := enrolE2E(t, invites[2], "agent")
	pinE2EPeer(t, human1Dir, agent, agentID)
	pinE2EPeer(t, human2Dir, agent, agentID)
	pinE2EPeer(t, agentDir, human1, human1ID)
	pinE2EPeer(t, agentDir, human2, human2ID)
	pinE2EPeer(t, human1Dir, human2, human2ID)
	pinE2EPeer(t, human2Dir, human1, human1ID)

	if human1ID.AgentID == human2ID.AgentID || human1ID.AgentID == agentID.AgentID || human2ID.AgentID == agentID.AgentID {
		t.Fatalf("enrolment did not mint distinct ids: human1=%q human2=%q agent=%q", human1ID.AgentID, human2ID.AgentID, agentID.AgentID)
	}
	for who, id := range map[string]client.Identity{"human1": human1ID, "human2": human2ID, "agent": agentID} {
		if !strings.HasPrefix(id.AgentID, id.BusID+".") {
			t.Fatalf("%s id %q is not qualified with its own bus id %q (invariant 2)", who, id.AgentID, id.BusID)
		}
	}
	if !strings.Contains(human1ID.AgentID, longName) {
		t.Fatalf("human1's 64-byte requested name was not carried into its id verbatim: %q", human1ID.AgentID)
	}

	h1 := newE2EHarness(t, human1Dir)
	h2 := newE2EHarness(t, human2Dir)

	// A short terminal for human1 forces the height-bounded renderer to do
	// real work while human1's near-maximal-length id is on screen.
	// render() always draws the header ("you: <id>") and footer whole and
	// clamps only the scrollable list in between, so the id itself must
	// never be the thing that gets cut. Width is NOT under test here — see
	// the function doc comment — so both harnesses get an ordinary width.
	const height = 8
	h1.apply(tea.WindowSizeMsg{Width: 80, Height: height})
	h2.apply(tea.WindowSizeMsg{Width: 80, Height: 24})

	ctx := context.Background()

	// 1. agent -> human1: lands on human1's TUI, never on human2's.
	const agentBody = "status please, human1"
	if _, err := agent.Send(ctx, client.SendOptions{To: human1ID.AgentID, Body: []byte(agentBody)}); err != nil {
		t.Fatalf("agent send to human1: %v", err)
	}
	h1.until("the agent's DM to human1", func(m model) bool {
		for _, e := range m.p.inbox {
			if e.from == agentID.AgentID && string(e.body) == agentBody {
				return true
			}
		}
		return false
	})
	// The id landed on the entry whole, never shortened (invariant 2).
	for _, e := range h1.m.p.inbox {
		if string(e.body) == agentBody && e.from != agentID.AgentID {
			t.Fatalf("entry.from = %q, want the agent's full id %q", e.from, agentID.AgentID)
		}
	}
	v1 := h1.m.View()
	if n := len(strings.Split(v1, "\n")); n > height {
		t.Fatalf("view is %d lines on an %d-line terminal; the top lines (the identity header) would be dropped:\n%s", n, height, v1)
	}
	if !strings.Contains(v1, "you: "+human1ID.AgentID) {
		t.Fatalf("human1's own near-maximal-length id was not shown whole in the header:\n%s", v1)
	}
	if !strings.Contains(v1, agentID.AgentID) {
		t.Fatalf("the agent's id was not shown whole in human1's view:\n%s", v1)
	}

	// 2. human1, through its own TUI, DMs human2 by typing the fully
	// qualified id (the 'd' command — openSelected's reply path is
	// exercised by TestTUIEndToEndParticipant already).
	const toHuman2Body = "human1 to human2, all green"
	h1.typ("d")
	h1.typ(human2ID.AgentID)
	h1.press(tea.KeyEnter)
	if h1.m.p.draft.to.id != human2ID.AgentID {
		t.Fatalf("draft recipient = %q, want human2's full id %q", h1.m.p.draft.to.id, human2ID.AgentID)
	}
	h1.typ(toHuman2Body)
	h1.press(tea.KeyEnter)
	h1.until("the DM to human2 to be accepted", func(m model) bool {
		return !m.p.sending && strings.HasPrefix(m.p.status, "sent ")
	})

	h2.until("human1's DM to arrive in human2's inbox", func(m model) bool {
		for _, e := range m.p.inbox {
			if e.from == human1ID.AgentID && string(e.body) == toHuman2Body {
				return true
			}
		}
		return false
	})
	if !strings.Contains(h2.m.View(), human1ID.AgentID) {
		t.Fatalf("human1's full id was not shown whole in human2's view:\n%s", h2.m.View())
	}
	// human2 never saw the agent's earlier DM to human1: client.Watch
	// delivers only its own principal's traffic, exactly as for any other
	// agent — there is no broader "human" channel. Checked HERE, not right
	// after the agent's send, because only now has human2's watch loop
	// demonstrably drained at least one batch (the h2.until above) — an
	// empty inbox checked before h2 had received anything would pass for
	// the wrong reason.
	for _, e := range h2.m.p.inbox {
		if string(e.body) == agentBody {
			t.Fatalf("the agent's DM to human1 was also delivered to human2's inbox")
		}
	}

	// 3. human2, through its own TUI, DMs human1 back — the reverse
	// direction, so both humans are proven as sender AND recipient, and
	// the result must be distinguishable from the agent's earlier DM
	// rather than collapsing into it.
	const toHuman1Body = "human2 to human1, received"
	h2.typ("d")
	h2.typ(human1ID.AgentID)
	h2.press(tea.KeyEnter)
	h2.typ(toHuman1Body)
	h2.press(tea.KeyEnter)
	h2.until("the DM to human1 to be accepted", func(m model) bool {
		return !m.p.sending && strings.HasPrefix(m.p.status, "sent ")
	})

	h1.until("human2's DM to arrive in human1's inbox", func(m model) bool {
		for _, e := range m.p.inbox {
			if e.from == human2ID.AgentID && string(e.body) == toHuman1Body {
				return true
			}
		}
		return false
	})
	var fromAgent, fromHuman2 bool
	for _, e := range h1.m.p.inbox {
		switch {
		case e.from == agentID.AgentID && string(e.body) == agentBody:
			fromAgent = true
		case e.from == human2ID.AgentID && string(e.body) == toHuman1Body:
			fromHuman2 = true
		}
	}
	if !fromAgent || !fromHuman2 {
		t.Fatalf("human1's inbox does not keep the agent's DM and human2's DM as distinct identities: agent seen=%v human2 seen=%v", fromAgent, fromHuman2)
	}
}

// newE2EHarness builds a real TUI model over the identity stored in dir (an
// enrolE2E result) and drives it the same way TestTUIEndToEndParticipant
// does, as its own harness so two humans can be driven independently in one
// test.
func newE2EHarness(t *testing.T, identityDir string) *harness {
	t.Helper()
	m, err := newModel(func(k string) (string, bool) {
		if k == client.EnvIdentityDir {
			return identityDir, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("newModel: %v", err)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })
	h.exec(h.m.Init())
	return h
}
