package main

// TUI-36: the roster picker inside the clear-sessions (c) and remove (x)
// panes (operator_agents.go). Every test here is named
// TestTUIOperatorAgentPicker* (the task's proof pattern), except the
// removal-wording tests, named TestTUIOperatorRemoveAgentSessionCount*
// (TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT).

import (
	"context"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// fakeRosterLister stands in for client.(*Operator).ListAgents.
type fakeRosterLister struct {
	mu     sync.Mutex
	calls  int
	agents []client.OperatorAgent
	err    error
}

func (f *fakeRosterLister) list(context.Context) ([]client.OperatorAgent, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return append([]client.OperatorAgent(nil), f.agents...), nil
}

func (f *fakeRosterLister) n() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func rosterOf(ids ...string) []client.OperatorAgent {
	var out []client.OperatorAgent
	for _, id := range ids {
		name := strings.SplitN(id, ".", 2)[1]
		out = append(out, client.OperatorAgent{AgentID: id, Name: name[:strings.LastIndex(name, "-")],
			EnrolledAt: time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)})
	}
	return out
}

func ctrlP(h *harness) { h.press(tea.KeyCtrlP) }

// openPicker presses ctrl+p and waits for the roster answer.
func openPicker(h *harness, f *fakeRosterLister) {
	h.t.Helper()
	before := f.n()
	ctrlP(h)
	h.until("the roster", func(m model) bool { return f.n() > before && !agentPane(m).rosterLoading })
}

// TestTUIOperatorAgentPickerClearPicksThenConfirms: c, ctrl+p lists the
// roster; down + Enter fills the id with the picked agent's full id; the
// usual Enter, y confirmation then clears exactly that agent.
func TestTUIOperatorAgentPickerClearPicksThenConfirms(t *testing.T) {
	clr := &fakeSessionClearer{}
	h := clearHarness(t, clr)
	lister := &fakeRosterLister{agents: rosterOf("bus-x.alpha-1", "bus-x.beta-2", "bus-x.gamma-3")}
	agentPane(h.m).list = lister.list

	h.key(runeKey(opClearSessionsKey))
	if v := h.m.View(); !strings.Contains(v, "ctrl+p pick from the roster") {
		t.Fatalf("the id prompt does not offer the picker:\n%s", v)
	}
	openPicker(h, lister)
	st := agentPane(h.m)
	if st.screen != opAgentPick {
		t.Fatalf("ctrl+p did not open the picker (screen %d)", st.screen)
	}
	v := h.m.View()
	for _, id := range []string{"bus-x.alpha-1", "bus-x.beta-2", "bus-x.gamma-3", "3 of 3 agent(s) match"} {
		if !strings.Contains(v, id) {
			t.Fatalf("the picker does not show %q:\n%s", id, v)
		}
	}
	h.press(tea.KeyDown)
	h.press(tea.KeyEnter)
	if got := agentPane(h.m).typedID(); got != "bus-x.beta-2" || agentPane(h.m).screen != opAgentInput {
		t.Fatalf("after picking, id = %q screen = %d; want bus-x.beta-2 on the prompt", got, agentPane(h.m).screen)
	}
	if n := len(clr.snapshot()); n != 0 {
		t.Fatalf("picking sent %d clear(s); nothing may be sent before the confirmation", n)
	}
	clr.queue(cleared("bus-x.beta-2", 1, 0, false))
	h.press(tea.KeyEnter)
	if agentPane(h.m).screen != opAgentConfirm {
		t.Fatalf("no confirmation after Enter on a picked id: %s", agentPane(h.m).idErr)
	}
	h.key(runeKey("y"))
	h.until("the clear", func(m model) bool { return len(clr.snapshot()) == 1 && !agentPane(m).sending })
	if c := clr.snapshot()[0]; c.id != "bus-x.beta-2" {
		t.Fatalf("cleared %q, want the picked bus-x.beta-2", c.id)
	}
}

// TestTUIOperatorAgentPickerRemoveFiltersAndMovesToReason: in the remove
// pane, the picker filters by what is typed, picking moves the focus to the
// reason, and the removal still requires the id typed again.
func TestTUIOperatorAgentPickerRemoveFiltersAndMovesToReason(t *testing.T) {
	rm := &fakeAgentRemover{}
	h := removeHarness(t, rm)
	lister := &fakeRosterLister{agents: rosterOf("bus-x.alpha-1", "bus-x.beta-2", "bus-x.betamax-9")}
	agentPane(h.m).list = lister.list

	h.key(runeKey(opRemoveAgentKey))
	openPicker(h, lister)
	h.typ("BETAM") // case-insensitive
	if v := h.m.View(); !strings.Contains(v, "1 of 3 agent(s) match") || strings.Contains(v, "bus-x.alpha-1") {
		t.Fatalf("the filter did not narrow the list to betamax:\n%s", v)
	}
	h.press(tea.KeyEnter)
	f := removePane(h.m)
	if f.typedID() != "bus-x.betamax-9" || f.field != 1 || f.screen != opAgentInput {
		t.Fatalf("after picking: id %q field %d screen %d; want bus-x.betamax-9, focus on the reason, the prompt", f.typedID(), f.field, f.screen)
	}
	h.typ("retired")
	h.press(tea.KeyEnter)
	if removePane(h.m).screen != opAgentConfirm {
		t.Fatalf("no confirmation: %q %q", removePane(h.m).idErr, removePane(h.m).reasonErr)
	}
	// The confirmation still needs the id typed again: a bare Enter sends
	// nothing.
	h.press(tea.KeyEnter)
	if n := len(rm.snapshot()); n != 0 || removePane(h.m).confirmErr == "" {
		t.Fatalf("Enter without retyping the id sent %d removal(s), confirmErr %q", n, removePane(h.m).confirmErr)
	}
	rm.queue(removed("bus-x.betamax-9", 0, false, false))
	h.typ("bus-x.betamax-9")
	h.press(tea.KeyEnter)
	h.until("the removal", func(m model) bool { return len(rm.snapshot()) == 1 && !removePane(m).sending })
	if c := rm.snapshot()[0]; c.id != "bus-x.betamax-9" || c.reason != "retired" {
		t.Fatalf("removed %+v, want the picked id with the typed reason", c)
	}
}

// TestTUIOperatorAgentPickerEscapesBusText: an id or name carrying terminal
// control bytes is drawn through client.TerminalSafe, never raw.
func TestTUIOperatorAgentPickerEscapesBusText(t *testing.T) {
	h := clearHarness(t, &fakeSessionClearer{})
	lister := &fakeRosterLister{agents: []client.OperatorAgent{{
		AgentID: "bus-x.evil-1\x1b[2J", Name: "evil\x1b]0;owned\x07\u202e", EnrolledAt: time.Now(),
	}}}
	agentPane(h.m).list = lister.list
	h.key(runeKey(opClearSessionsKey))
	openPicker(h, lister)
	v := h.m.View()
	for _, raw := range []string{"\x1b[2J", "\x1b]0;", "\x07", "\u202e"} {
		if strings.Contains(v, raw) {
			t.Fatalf("the picker drew raw bus bytes %q:\n%q", raw, v)
		}
	}
	if !strings.Contains(v, "bus-x.evil-1") {
		t.Fatalf("the picker dropped the entry instead of escaping it:\n%q", v)
	}
	// Picking it fills the field, and the id check refuses it before any
	// round trip.
	h.press(tea.KeyEnter)
	h.press(tea.KeyEnter)
	if st := agentPane(h.m); st.screen == opAgentConfirm || st.idErr == "" {
		t.Fatalf("a picked id with control bytes reached the confirmation (idErr %q)", st.idErr)
	}
}

// TestTUIOperatorAgentPickerFailureKeepsTyping: a failed roster read is
// shown with its reason, Esc returns to the prompt, and a typed id still
// works. A view with no roster source says so on ctrl+p.
func TestTUIOperatorAgentPickerFailureKeepsTyping(t *testing.T) {
	clr := &fakeSessionClearer{}
	h := clearHarness(t, clr)
	lister := &fakeRosterLister{err: &client.Error{Kind: client.KindVersionSkew, Op: "operator agent list",
		Message: "the bus does not serve the operator agent-list route (/v1/operator/agents)", Remedy: "upgrade the bus"}}
	agentPane(h.m).list = lister.list
	h.key(runeKey(opClearSessionsKey))
	openPicker(h, lister)
	if v := h.m.View(); !strings.Contains(v, "could not read the roster") || !strings.Contains(v, "agent-list route") {
		t.Fatalf("the failure is not shown with its reason:\n%s", v)
	}
	h.press(tea.KeyEsc)
	if agentPane(h.m).screen != opAgentInput {
		t.Fatalf("Esc did not return to the prompt (screen %d)", agentPane(h.m).screen)
	}
	clr.queue(cleared(clearTestAgent, 0, 0, false))
	if out := confirmClear(h, clr, clearTestAgent); !strings.Contains(out, clearTestAgent) {
		t.Fatalf("typing the id after a failed roster read: %q", out)
	}

	// No roster source: ctrl+p explains, and the prompt stays.
	h2 := clearHarness(t, &fakeSessionClearer{})
	h2.key(runeKey(opClearSessionsKey))
	if v := h2.m.View(); strings.Contains(v, "ctrl+p") {
		t.Fatalf("the prompt offers ctrl+p with no roster source:\n%s", v)
	}
	ctrlP(h2)
	if st := agentPane(h2.m); st.screen != opAgentInput || !strings.Contains(st.idErr, "type the agent's id") {
		t.Fatalf("ctrl+p without a roster source: screen %d idErr %q", st.screen, st.idErr)
	}
}

// TestTUIOperatorAgentPickerReloadsOnEachOpen: the roster is read each time
// the picker opens (and on ctrl+r), so a removal is not offered again.
func TestTUIOperatorAgentPickerReloadsOnEachOpen(t *testing.T) {
	h := clearHarness(t, &fakeSessionClearer{})
	lister := &fakeRosterLister{agents: rosterOf("bus-x.alpha-1", "bus-x.beta-2")}
	agentPane(h.m).list = lister.list
	h.key(runeKey(opClearSessionsKey))
	openPicker(h, lister)
	h.press(tea.KeyEsc)
	lister.mu.Lock()
	lister.agents = rosterOf("bus-x.beta-2")
	lister.mu.Unlock()
	openPicker(h, lister)
	if v := h.m.View(); strings.Contains(v, "bus-x.alpha-1") || !strings.Contains(v, "1 of 1 agent(s) match") {
		t.Fatalf("reopening did not reload the roster:\n%s", v)
	}
	before := lister.n()
	h.press(tea.KeyCtrlR)
	h.until("the reload", func(m model) bool { return lister.n() > before && !agentPane(m).rosterLoading })
}

// TestTUIOperatorAgentPickerWindowKeepsCursorVisible: on a short terminal
// the list scrolls with the cursor.
func TestTUIOperatorAgentPickerWindowKeepsCursorVisible(t *testing.T) {
	h := clearHarness(t, &fakeSessionClearer{})
	var ids []string
	for i := 1; i <= 40; i++ {
		ids = append(ids, "bus-x.w"+strings.Repeat("0", 3-len(pickerItoa(i)))+pickerItoa(i)+"-1")
	}
	lister := &fakeRosterLister{agents: rosterOf(ids...)}
	agentPane(h.m).list = lister.list
	h.m.p.height = 16
	h.key(runeKey(opClearSessionsKey))
	openPicker(h, lister)
	for i := 0; i < 30; i++ {
		h.press(tea.KeyDown)
	}
	v := h.m.View()
	if !strings.Contains(v, "> "+ids[30]) {
		t.Fatalf("the cursor row %s is not on screen:\n%s", ids[30], v)
	}
	h.press(tea.KeyEnter)
	if got := agentPane(h.m).typedID(); got != ids[30] {
		t.Fatalf("picked %q, want %q", got, ids[30])
	}
}

func pickerItoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for ; i > 0; i /= 10 {
		b = append([]byte{byte('0' + i%10)}, b...)
	}
	return string(b)
}

// TestTUIOperatorRemoveAgentSessionCountOnAlreadyRemoved: both
// already-removed outcomes report a nonzero session count and stay silent on
// zero (TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT).
func TestTUIOperatorRemoveAgentSessionCountOnAlreadyRemoved(t *testing.T) {
	for _, c := range []struct {
		name     string
		answer   fakeRemoveAnswer
		want     string
		mustNot  string
		replayed bool
	}{
		{"already removed, sessions swept", removed(removeTestAgent, 2, true, false), "The bus dropped 2 session(s) the agent still held.", "", false},
		{"already removed, none swept", removed(removeTestAgent, 0, true, false), "had already left the roster", "session(s)", false},
		{"replayed already removed, sessions swept", removed(removeTestAgent, 1, true, true), "That attempt dropped 1 session(s) the agent still held.", "ALREADY removed", true},
		{"replayed already removed, none swept", removed(removeTestAgent, 0, true, true), "the bus wrote nothing", "session(s)", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			rm := &fakeAgentRemover{}
			h := removeHarness(t, rm)
			rm.queue(c.answer)
			out := confirmRemove(h, rm, removeTestAgent, "cleanup")
			if !strings.Contains(out, c.want) {
				t.Fatalf("outcome lacks %q: %q", c.want, out)
			}
			if c.mustNot != "" && strings.Contains(out, c.mustNot) {
				t.Fatalf("outcome contains %q: %q", c.mustNot, out)
			}
		})
	}
}

// TestTUIOperatorAgentPickerEndToEnd is TUI-36's end-to-end proof against a
// RUNNING bus built from this tree: two agents enrolled with TUI-minted
// invites appear in the picker of the clear pane (read through the real
// client.(*Operator).ListAgents over pinned mutual TLS); one is picked and
// removed through the x pane; reopening the picker no longer offers it.
func TestTUIOperatorAgentPickerEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a real bus; skipped under -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	bus, op := startE2EOperatorBus(t)
	env := map[string]string{
		client.EnvIdentityDir:  t.TempDir(),
		envOperatorIdentityDir: op.identityDir,
		envOperatorURL:         "https://" + bus.addr,
		envOperatorFingerprint: op.busFingerprint,
		envOperatorID:          op.operatorID,
	}
	m, err := newModel(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatalf("newModel: %v", err)
	}
	if m.op.agentActions().list == nil {
		t.Fatalf("the configured operator view has no roster source (problem %q)", m.op.problem)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })
	h.m.p.width, h.m.p.height = 200, 40
	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil || m.op.whoErr != "" })
	if h.m.op.whoErr != "" {
		t.Fatalf("whoami: %s", h.m.op.whoErr)
	}

	ctx := context.Background()
	enrol := func(label, name string) string {
		t.Helper()
		invitePath := t.TempDir() + "/invite.json"
		e2eMintFromTUI(h, label, invitePath)
		c, err := client.New(client.Config{IdentityDir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		inv, err := client.LoadInviteFile(invitePath)
		if err != nil {
			t.Fatal(err)
		}
		res, err := c.Enrol(ctx, client.EnrolOptions{Name: name, Invite: inv, Save: true, MakeCurrent: true})
		if err != nil {
			t.Fatalf("enrol %s: %v", name, err)
		}
		return res.Identity.AgentID
	}
	keep := enrol("picker e2e keep", "keeper")
	drop := enrol("picker e2e drop", "dropper")

	waitRoster := func() {
		t.Helper()
		h.until("the roster", func(m model) bool {
			st := agentPane(m)
			return !st.rosterLoading && (st.rosterLoaded || st.rosterErr != "")
		})
		if e := agentPane(h.m).rosterErr; e != "" {
			t.Fatalf("roster read failed: %s", e)
		}
	}

	// The clear pane's picker lists both, by fully-qualified id.
	h.key(runeKey(opClearSessionsKey))
	ctrlP(h)
	waitRoster()
	v := h.m.View()
	if !strings.Contains(v, keep) || !strings.Contains(v, drop) {
		t.Fatalf("the picker does not list %s and %s:\n%s", keep, drop, v)
	}
	h.press(tea.KeyEsc) // picker -> prompt
	h.press(tea.KeyEsc) // prompt -> home

	// Remove "dropper" by picking it in the x pane.
	h.key(runeKey(opRemoveAgentKey))
	ctrlP(h)
	waitRoster()
	h.typ("dropper")
	h.press(tea.KeyEnter)
	if got := removePane(h.m).typedID(); got != drop {
		t.Fatalf("picked %q, want %s", got, drop)
	}
	h.typ("picker e2e")
	h.press(tea.KeyEnter)
	if removePane(h.m).screen != opAgentConfirm {
		t.Fatalf("no confirmation: %q %q", removePane(h.m).idErr, removePane(h.m).reasonErr)
	}
	h.typ(drop)
	h.press(tea.KeyEnter)
	h.until("the removal", func(m model) bool { return !removePane(m).sending && removePane(m).screen == opAgentInput })
	if out := removePane(h.m).outcome; !strings.Contains(out, "REMOVED") {
		t.Fatalf("remove outcome: %q", out)
	}

	// Reopening the picker reads the roster again: the removed agent is gone.
	ctrlP(h)
	h.until("the reload", func(m model) bool { return !agentPane(m).rosterLoading })
	v = h.m.View()
	if strings.Contains(v, drop) && !strings.Contains(v, "REMOVED") {
		t.Fatalf("the picker still offers the removed %s:\n%s", drop, v)
	}
	for _, a := range agentPane(h.m).roster {
		if a.AgentID == drop {
			t.Fatalf("the reloaded roster still has the removed %s", drop)
		}
	}
	if len(agentPane(h.m).roster) != 1 || agentPane(h.m).roster[0].AgentID != keep {
		t.Fatalf("reloaded roster = %+v, want only %s", agentPane(h.m).roster, keep)
	}
}
