package main

// TUI-33: the operator view's remove-agent pane (operator_agents.go). Every
// test here is named TestTUIOperatorRemoveAgent* (the task's proof pattern).

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

const removeTestAgent = "bus-x.gone-5"

// fakeAgentRemover stands in for client.(*Operator).RemoveAgent.
type fakeAgentRemover struct {
	mu      sync.Mutex
	calls   []fakeRemoveCall
	answers []fakeRemoveAnswer
	// gate, when set, blocks every call until it is closed.
	gate chan struct{}
}

type fakeRemoveCall struct{ id, reason, key string }

type fakeRemoveAnswer struct {
	res client.OperatorAgentRemoved
	err error
}

func (f *fakeAgentRemover) remove(_ context.Context, id, reason, key string) (client.OperatorAgentRemoved, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeRemoveCall{id, reason, key})
	gate := f.gate
	var a fakeRemoveAnswer
	if len(f.answers) == 0 {
		a.err = errors.New("fakeAgentRemover: no answer queued")
	} else {
		a, f.answers = f.answers[0], f.answers[1:]
	}
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if a.err == nil {
		a.res.IdempotencyKey = key
	}
	return a.res, a.err
}

func (f *fakeAgentRemover) queue(a ...fakeRemoveAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, a...)
}

func (f *fakeAgentRemover) snapshot() []fakeRemoveCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeRemoveCall(nil), f.calls...)
}

func removed(id string, sessions int, already, replayed bool) fakeRemoveAnswer {
	return fakeRemoveAnswer{res: client.OperatorAgentRemoved{
		AgentID: id, SessionsDropped: sessions, AlreadyRemoved: already, Replayed: replayed,
		RemovedAt: time.Date(2026, 10, 10, 9, 30, 0, 0, time.UTC), Attempts: 1,
	}}
}

func removeErr(err error) fakeRemoveAnswer { return fakeRemoveAnswer{err: err} }

// removeHarness is operatorHarness with the remove action wired to f (nil
// leaves it unwired).
func removeHarness(t *testing.T, f *fakeAgentRemover) *harness {
	t.Helper()
	h := operatorHarness(t, &fakeOpConn{me: client.OperatorWhoAmI{OperatorID: "op:bus-x.alice-1", ExpiresAt: time.Now().Add(time.Hour)}}, nil)
	if f != nil {
		h.m.op.agentActions().remove = f.remove
	}
	h.m.p.width, h.m.p.height = 200, 40
	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil })
	return h
}

func removePane(m model) *opRemoveFlow { return &m.op.agentActions().rm }

// fillRemove opens the pane (if needed), replaces the id and the reason, and
// presses Enter on the prompt.
func fillRemove(h *harness, id, reason string) {
	h.t.Helper()
	if !removePane(h.m).onScreen() {
		h.key(runeKey(opRemoveAgentKey))
	}
	if removePane(h.m).screen == opAgentConfirm {
		h.press(tea.KeyEsc)
	}
	for removePane(h.m).field != 0 {
		h.press(tea.KeyTab)
	}
	for len(removePane(h.m).id) > 0 {
		h.press(tea.KeyBackspace)
	}
	h.typ(id)
	h.press(tea.KeyTab)
	for len(removePane(h.m).reason) > 0 {
		h.press(tea.KeyBackspace)
	}
	h.typ(reason)
	h.press(tea.KeyEnter)
}

// confirmRemove fills the prompt, retypes the id on the confirmation, and
// waits for the answer.
func confirmRemove(h *harness, f *fakeAgentRemover, id, reason string) string {
	h.t.Helper()
	before := len(f.snapshot())
	fillRemove(h, id, reason)
	if st := removePane(h.m); st.screen != opAgentConfirm {
		h.t.Fatalf("no confirmation step for %q: id %q reason %q\n%s", id, st.idErr, st.reasonErr, h.m.View())
	}
	h.typ(id)
	h.press(tea.KeyEnter)
	h.until("the removal of "+id, func(m model) bool { return len(f.snapshot()) > before && !removePane(m).sending })
	return removePane(h.m).outcome
}

// TestTUIOperatorRemoveAgentRequiresTypedID: the removal is sent only for a
// fully qualified id and a valid reason, and only after the operator typed
// the SAME id again on a confirmation that says the removal is permanent and
// the id is never reused. y, n, Enter on an empty or different retype each
// send nothing.
func TestTUIOperatorRemoveAgentRequiresTypedID(t *testing.T) {
	t.Run("registered on a free key with a legend", func(t *testing.T) {
		p, ok := paneForKey(opRemoveAgentKey)
		if !ok {
			t.Fatalf("no pane registered for %q", opRemoveAgentKey)
		}
		for _, k := range append(append([]string(nil), opReservedKeys...), "m", "i", "c", "6") {
			if opRemoveAgentKey == k {
				t.Fatalf("the remove pane claims %q, which the operator view or another pane binds", k)
			}
		}
		if !strings.HasPrefix(p.legend, opRemoveAgentKey+" ") || !strings.Contains(p.legend, "remove") {
			t.Fatalf("legend %q does not name the key and the action", p.legend)
		}
		h := removeHarness(t, &fakeAgentRemover{})
		if v := h.m.View(); !strings.Contains(v, p.legend) {
			t.Fatalf("home legend does not list %q:\n%s", p.legend, v)
		}
	})

	t.Run("an id that is not fully qualified is refused before any request", func(t *testing.T) {
		f := &fakeAgentRemover{}
		h := removeHarness(t, f)
		for _, bad := range []string{
			"", "gone-5", "bus-x.", ".gone-5", "bus-x.gone", "bus-x.gone-0", "bus-x.gone-05",
			" bus-x.gone-5", "bus-x.gone-5 ", "bus-x.relay.gone-5", "bus/x.gone-5",
		} {
			fillRemove(h, bad, "decommissioned")
			st := removePane(h.m)
			if st.screen != opAgentInput || st.idErr == "" {
				t.Fatalf("id %q was accepted (screen %v, err %q)", bad, st.screen, st.idErr)
			}
			if !strings.Contains(h.m.View(), st.idErr) {
				t.Fatalf("the refusal of %q is not on screen:\n%s", bad, h.m.View())
			}
		}
		if n := len(f.snapshot()); n != 0 {
			t.Fatalf("%d requests sent for ids that are not fully qualified, want 0", n)
		}
	})

	t.Run("a reason is required and checked before any request", func(t *testing.T) {
		f := &fakeAgentRemover{}
		h := removeHarness(t, f)
		for _, bad := range []string{
			"",
			"   ",
			strings.Repeat("r", client.MaxRemoveReasonLen-1) + "é", // 129 bytes, 128 runes
			"bad \u0085 reason", // C1 control
		} {
			fillRemove(h, removeTestAgent, bad)
			st := removePane(h.m)
			if st.screen != opAgentInput || st.reasonErr == "" || st.field != 1 {
				t.Fatalf("reason %q was accepted (screen %v, err %q, field %d)", bad, st.screen, st.reasonErr, st.field)
			}
			if !strings.Contains(h.m.View(), st.reasonErr) {
				t.Fatalf("the refusal of reason %q is not on screen:\n%s", bad, h.m.View())
			}
		}
		if n := len(f.snapshot()); n != 0 {
			t.Fatalf("%d requests sent with no valid reason, want 0", n)
		}
	})

	t.Run("the confirmation says permanent and never reused, and needs the id typed again", func(t *testing.T) {
		f := &fakeAgentRemover{}
		h := removeHarness(t, f)
		fillRemove(h, removeTestAgent, "decommissioned")
		if removePane(h.m).screen != opAgentConfirm {
			t.Fatalf("a valid id and reason did not reach the confirmation: %q %q", removePane(h.m).idErr, removePane(h.m).reasonErr)
		}
		v := h.m.View()
		for _, want := range []string{"REMOVE " + removeTestAgent, "cannot be undone", "never reused", "type the agent id again", "decommissioned"} {
			if !strings.Contains(v, want) {
				t.Fatalf("the confirmation lacks %q:\n%s", want, v)
			}
		}
		// y is text here, not a confirmation; Enter with "y" does not match.
		h.key(runeKey("y"))
		h.press(tea.KeyEnter)
		if st := removePane(h.m); st.screen != opAgentConfirm || st.confirmErr == "" || st.sending {
			t.Fatalf("y + Enter: screen=%v confirmErr=%q sending=%v", st.screen, st.confirmErr, st.sending)
		}
		// A different id (another real agent) does not match.
		h.press(tea.KeyBackspace)
		h.typ("bus-x.gone-6")
		h.press(tea.KeyEnter)
		if st := removePane(h.m); st.screen != opAgentConfirm || st.confirmErr == "" {
			t.Fatalf("a different retyped id was accepted: screen=%v confirmErr=%q", st.screen, st.confirmErr)
		}
		// Esc goes back to the prompt and clears the retype.
		h.press(tea.KeyEsc)
		if st := removePane(h.m); st.screen != opAgentInput || len(st.retype) != 0 {
			t.Fatalf("Esc on the confirmation: screen=%v retype=%q", st.screen, string(st.retype))
		}
		time.Sleep(50 * time.Millisecond)
		if n := len(f.snapshot()); n != 0 {
			t.Fatalf("%d requests sent without the id typed again, want 0", n)
		}
	})

	t.Run("editing the id after the confirmation is reached requires a fresh retype for the new id", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removed("bus-x.gone-6", 1, false, false))
		h := removeHarness(t, f)
		fillRemove(h, removeTestAgent, "decommissioned")
		if removePane(h.m).screen != opAgentConfirm {
			t.Fatalf("did not reach confirmation: %q %q", removePane(h.m).idErr, removePane(h.m).reasonErr)
		}
		h.press(tea.KeyEsc) // back to the prompt; the id field still holds removeTestAgent
		for removePane(h.m).field != 0 {
			h.press(tea.KeyTab)
		}
		const edited = "bus-x.gone-6"
		for len(removePane(h.m).id) > 0 {
			h.press(tea.KeyBackspace)
		}
		h.typ(edited)
		h.press(tea.KeyEnter)
		if st := removePane(h.m); st.screen != opAgentConfirm {
			t.Fatalf("the edited id did not reach a fresh confirmation: idErr=%q reasonErr=%q", st.idErr, st.reasonErr)
		}
		// The id that matched BEFORE the edit must not match the edited one.
		h.typ(removeTestAgent)
		h.press(tea.KeyEnter)
		if st := removePane(h.m); st.screen != opAgentConfirm || st.confirmErr == "" {
			t.Fatalf("the stale retype %q was accepted for the edited id %q: screen=%v confirmErr=%q",
				removeTestAgent, edited, st.screen, st.confirmErr)
		}
		for len(removePane(h.m).retype) > 0 {
			h.press(tea.KeyBackspace)
		}
		h.typ(edited)
		h.press(tea.KeyEnter)
		h.until("the removal of "+edited, func(m model) bool { return len(f.snapshot()) == 1 && !removePane(m).sending })
		if calls := f.snapshot(); len(calls) != 1 || calls[0].id != edited {
			t.Fatalf("calls = %+v, want one call for %q", calls, edited)
		}
	})

	t.Run("a reason with leading or trailing spaces is accepted and sent byte-for-byte", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removed(removeTestAgent, 0, false, false))
		h := removeHarness(t, f)
		const spaced = "  decommissioned, rotate key  "
		confirmRemove(h, f, removeTestAgent, spaced)
		calls := f.snapshot()
		if len(calls) != 1 || calls[0].reason != spaced {
			t.Fatalf("calls = %+v, want the reason %q sent unmodified", calls, spaced)
		}
	})

	t.Run("x before Enter is text in the prompt; q too; Esc leaves", func(t *testing.T) {
		h := removeHarness(t, &fakeAgentRemover{})
		h.key(runeKey(opRemoveAgentKey))
		h.key(runeKey("x"))
		h.key(runeKey("q"))
		if got := string(removePane(h.m).id); got != "xq" {
			t.Fatalf("x and q in the prompt gave id %q, want \"xq\"", got)
		}
		h.press(tea.KeyEsc)
		if removePane(h.m).onScreen() || !h.m.op.active {
			t.Fatal("Esc did not return to the operator home screen")
		}
	})

	t.Run("unwired: the pane says so and sends nothing", func(t *testing.T) {
		h := removeHarness(t, nil)
		fillRemove(h, removeTestAgent, "decommissioned")
		h.typ(removeTestAgent)
		h.press(tea.KeyEnter)
		if st := removePane(h.m); st.sending || !strings.Contains(st.outcome, "not available") {
			t.Fatalf("unwired removal: sending=%v outcome=%q", st.sending, st.outcome)
		}
	})

	t.Run("the id and the reason typed are what is sent, with a key", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removed(removeTestAgent, 2, false, false))
		h := removeHarness(t, f)
		out := confirmRemove(h, f, removeTestAgent, "key compromised: rotate")
		calls := f.snapshot()
		if len(calls) != 1 || calls[0].id != removeTestAgent || calls[0].reason != "key compromised: rotate" || calls[0].key == "" {
			t.Fatalf("calls = %+v", calls)
		}
		for _, want := range []string{"REMOVED", removeTestAgent, "2 session(s) dropped", "never reused", "new invite"} {
			if !strings.Contains(out, want) {
				t.Fatalf("outcome %q lacks %q", out, want)
			}
		}
		if !strings.Contains(h.m.View(), "REMOVED") {
			t.Fatalf("the outcome is not on screen:\n%s", h.m.View())
		}
	})

	t.Run("one request in flight at a time; inputs frozen meanwhile", func(t *testing.T) {
		f := &fakeAgentRemover{gate: make(chan struct{})}
		f.queue(removed(removeTestAgent, 0, false, false))
		h := removeHarness(t, f)
		fillRemove(h, removeTestAgent, "decommissioned")
		h.typ(removeTestAgent)
		h.press(tea.KeyEnter)
		h.until("the request", func(m model) bool { return len(f.snapshot()) == 1 })
		if !removePane(h.m).sending {
			t.Fatal("not marked in flight")
		}
		h.typ("zz")
		h.press(tea.KeyTab)
		h.typ("zz")
		h.press(tea.KeyEnter)
		if st := removePane(h.m); string(st.id) != removeTestAgent || string(st.reason) != "decommissioned" || st.screen != opAgentInput {
			t.Fatalf("inputs changed while the request was in flight: id %q reason %q screen %v", string(st.id), string(st.reason), st.screen)
		}
		close(f.gate)
		h.until("the answer", func(m model) bool { return !removePane(m).sending })
		if n := len(f.snapshot()); n != 1 {
			t.Fatalf("%d requests sent, want 1", n)
		}
	})

	t.Run("Esc while sending closes the pane without a second request; the answer still lands", func(t *testing.T) {
		f := &fakeAgentRemover{gate: make(chan struct{})}
		f.queue(removed(removeTestAgent, 3, false, false))
		h := removeHarness(t, f)
		fillRemove(h, removeTestAgent, "decommissioned")
		h.typ(removeTestAgent)
		h.press(tea.KeyEnter)
		h.until("the request", func(m model) bool { return len(f.snapshot()) == 1 })
		if !removePane(h.m).sending {
			t.Fatal("not marked in flight before Esc")
		}
		h.press(tea.KeyEsc)
		if removePane(h.m).onScreen() {
			t.Fatal("Esc did not close the pane while the removal was in flight")
		}
		if !h.m.op.active || h.m.op.mode != opBrowse {
			t.Fatalf("Esc while sending left the operator view in mode %v (active %v), want the home screen", h.m.op.mode, h.m.op.active)
		}
		if p, _ := paneForKey(opRemoveAgentKey); !strings.Contains(h.m.View(), p.legend) {
			t.Fatalf("the home screen is not shown after Esc while sending:\n%s", h.m.View())
		}
		close(f.gate)
		h.until("the answer", func(m model) bool { return !m.op.agentActions().rm.sending })
		if n := len(f.snapshot()); n != 1 {
			t.Fatalf("%d requests sent, want 1 (closing the pane must not resend or duplicate)", n)
		}
		st := removePane(h.m)
		if !strings.Contains(st.outcome, "REMOVED") || st.key != "" {
			t.Fatalf("the background answer was not applied after Esc: outcome=%q key=%q", st.outcome, st.key)
		}
		// Reopening shows the outcome the background answer produced, and a
		// later removal takes a new key rather than the spent one.
		h.key(runeKey(opRemoveAgentKey))
		if !strings.Contains(h.m.View(), "REMOVED") {
			t.Fatalf("reopening the pane does not show the background outcome:\n%s", h.m.View())
		}
	})
}

// TestTUIOperatorRemoveAgentSurfacesRefusal: every answer is rendered next
// to the agent it is about, a refusal with the bus's reason (terminal-safe),
// and the idempotency key is held only across an inconclusive answer.
func TestTUIOperatorRemoveAgentSurfacesRefusal(t *testing.T) {
	t.Run("already removed: shown, not an error", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removed(removeTestAgent, 0, true, false))
		h := removeHarness(t, f)
		out := confirmRemove(h, f, removeTestAgent, "decommissioned")
		if !strings.Contains(out, removeTestAgent) || !strings.Contains(out, "already left the roster") || !strings.Contains(out, "wrote nothing") {
			t.Fatalf("already-removed outcome %q", out)
		}
	})

	t.Run("unknown agent: refusal and reason shown, nothing changed", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removeErr(&client.Error{Kind: client.KindRejected, Status: 404, Code: client.ErrorCodeAgentUnknown,
			Message: "the bus has never had an agent with that id; nothing was changed"}))
		h := removeHarness(t, f)
		out := confirmRemove(h, f, "bus-x.ghost-77", "decommissioned")
		if !strings.Contains(out, "bus-x.ghost-77") || !strings.Contains(out, "never had an agent") || !strings.Contains(out, "Nothing was changed") {
			t.Fatalf("unknown-agent outcome %q", out)
		}
	})

	t.Run("key reused: refusal shown and the next attempt takes a new key", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removeErr(&client.Error{Kind: client.KindRejected, Status: 409, Code: client.ErrorCodeIdempotencyKeyReused,
			Message: "the idempotency key k was already used", Err: client.ErrRemoveAgentKeyReused}),
			removed(removeTestAgent, 1, false, false))
		h := removeHarness(t, f)
		out := confirmRemove(h, f, removeTestAgent, "decommissioned")
		if !strings.Contains(out, "idempotency key") || !strings.Contains(out, "different agent id or reason") || !strings.Contains(out, "nothing was removed") {
			t.Fatalf("key-reused outcome %q", out)
		}
		confirmRemove(h, f, removeTestAgent, "decommissioned")
		if calls := f.snapshot(); calls[0].key == calls[1].key {
			t.Fatalf("the attempt after a key-reuse refusal sent the same key: %+v", calls)
		}
	})

	t.Run("no conclusive answer: the retry reuses the key and a replay is reported", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removeErr(&client.Error{Kind: client.KindNetwork, Op: "operator agent remove", Message: "connection reset"}),
			removed(removeTestAgent, 1, false, true))
		h := removeHarness(t, f)
		out := confirmRemove(h, f, removeTestAgent, "decommissioned")
		if !strings.Contains(out, "no conclusive answer") || !strings.Contains(out, "may or may not") || !strings.Contains(out, "retrying is safe") {
			t.Fatalf("network outcome %q", out)
		}
		out = confirmRemove(h, f, removeTestAgent, "decommissioned")
		calls := f.snapshot()
		if len(calls) != 2 || calls[0].key != calls[1].key {
			t.Fatalf("the retry did not reuse the key: %+v", calls)
		}
		if !strings.Contains(out, "ALREADY removed") || !strings.Contains(out, "1 session(s) dropped") {
			t.Fatalf("replay outcome %q", out)
		}
	})

	t.Run("no conclusive answer, and the original attempt found the agent already gone: no session(s) dropped claimed", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removeErr(&client.Error{Kind: client.KindNetwork, Op: "operator agent remove", Message: "connection reset"}),
			removed(removeTestAgent, 0, true, true))
		h := removeHarness(t, f)
		confirmRemove(h, f, removeTestAgent, "decommissioned")
		out := confirmRemove(h, f, removeTestAgent, "decommissioned")
		if !strings.Contains(out, removeTestAgent) {
			t.Fatalf("replay-of-already-removed outcome %q: missing the agent id", out)
		}
		if !strings.Contains(out, "replay") || !strings.Contains(out, "answer was lost") {
			t.Fatalf("replay-of-already-removed outcome %q: does not say this is a replay of a lost answer", out)
		}
		if !strings.Contains(out, "already left the roster") {
			t.Fatalf("replay-of-already-removed outcome %q: does not say the original attempt found it already gone", out)
		}
		if strings.Contains(out, "session(s) dropped") {
			t.Fatalf("replay-of-already-removed outcome %q: wrongly claims session(s) dropped", out)
		}
	})

	t.Run("busy (503 after the client's retries) keeps the key", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removeErr(&client.Error{Kind: client.KindServer, Status: 503, Message: "the bus is busy"}),
			removed(removeTestAgent, 1, false, false))
		h := removeHarness(t, f)
		if out := confirmRemove(h, f, removeTestAgent, "decommissioned"); !strings.Contains(out, "retrying is safe") {
			t.Fatalf("busy outcome %q", out)
		}
		confirmRemove(h, f, removeTestAgent, "decommissioned")
		if calls := f.snapshot(); calls[0].key != calls[1].key {
			t.Fatalf("the retry after busy took a new key: %+v", calls)
		}
	})

	t.Run("an edited id or reason takes a new key; a spent key is never reused", func(t *testing.T) {
		f := &fakeAgentRemover{}
		netErr := removeErr(&client.Error{Kind: client.KindNetwork, Message: "timeout"})
		f.queue(netErr, netErr, removed("bus-x.other-4", 1, false, false), removed("bus-x.other-4", 0, true, false))
		h := removeHarness(t, f)
		confirmRemove(h, f, removeTestAgent, "decommissioned")   // inconclusive: key held
		confirmRemove(h, f, removeTestAgent, "decommissioned 2") // reason edited
		confirmRemove(h, f, "bus-x.other-4", "decommissioned 2") // id edited
		confirmRemove(h, f, "bus-x.other-4", "decommissioned 2") // after a conclusive answer
		calls := f.snapshot()
		if len(calls) != 4 {
			t.Fatalf("calls = %+v", calls)
		}
		if calls[0].key == calls[1].key {
			t.Fatalf("editing the reason kept the key of the unanswered request: %+v", calls)
		}
		if calls[1].key == calls[2].key {
			t.Fatalf("editing the id kept the key of the unanswered request: %+v", calls)
		}
		if calls[2].key == calls[3].key {
			t.Fatalf("a second removal after a conclusive answer reused the spent key: %+v", calls)
		}
	})

	t.Run("other refusals show the bus's reason and remedy, terminal-safe", func(t *testing.T) {
		f := &fakeAgentRemover{}
		f.queue(removeErr(&client.Error{Kind: client.KindAuth, Status: 403, Message: "operator \x1b]0;pwned\x07refused",
			Remedy: "register \x1b[31mthe operator"}))
		h := removeHarness(t, f)
		out := confirmRemove(h, f, removeTestAgent, "decommissioned")
		if !strings.Contains(out, "refused") || !strings.Contains(out, "register") || !strings.Contains(out, "Nothing was removed") {
			t.Fatalf("refusal outcome %q lacks the reason, the remedy or the consequence", out)
		}
		if v := h.m.View(); strings.ContainsAny(v, "\x1b\x07") {
			t.Fatalf("a bus string reached the screen with control characters:\n%q", v)
		}
		// A refusal is conclusive: the next removal takes a new key.
		f.queue(removed(removeTestAgent, 0, false, false))
		confirmRemove(h, f, removeTestAgent, "decommissioned")
		if calls := f.snapshot(); calls[0].key == calls[1].key {
			t.Fatalf("the attempt after a refusal reused its key: %+v", calls)
		}
	})
}
