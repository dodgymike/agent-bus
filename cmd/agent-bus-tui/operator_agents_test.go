package main

// TUI-34: the operator view's clear-sessions pane (operator_agents.go). Every
// test here is named TestTUIOperatorClearSessions* (the task's proof pattern).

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

const clearTestAgent = "bus-x.stuck-3"

// fakeSessionClearer stands in for client.(*Operator).ClearAgentSessions.
type fakeSessionClearer struct {
	mu      sync.Mutex
	calls   []fakeClearCall
	answers []fakeClearAnswer
	// gate, when set, blocks every call until it is closed.
	gate chan struct{}
}

type fakeClearCall struct{ id, key string }

type fakeClearAnswer struct {
	res client.OperatorSessionsCleared
	err error
}

func (f *fakeSessionClearer) clear(_ context.Context, id, key string) (client.OperatorSessionsCleared, error) {
	f.mu.Lock()
	f.calls = append(f.calls, fakeClearCall{id, key})
	gate := f.gate
	var a fakeClearAnswer
	if len(f.answers) == 0 {
		a.err = errors.New("fakeSessionClearer: no answer queued")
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

func (f *fakeSessionClearer) queue(a ...fakeClearAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, a...)
}

func (f *fakeSessionClearer) snapshot() []fakeClearCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeClearCall(nil), f.calls...)
}

func cleared(id string, active, pending int, replayed bool) fakeClearAnswer {
	return fakeClearAnswer{res: client.OperatorSessionsCleared{
		AgentID: id, ActiveSessionsCleared: active, PendingChallengesCleared: pending,
		ClearedAt: time.Date(2026, 10, 10, 9, 30, 0, 0, time.UTC), Replayed: replayed, Attempts: 1,
	}}
}

func clearErr(err error) fakeClearAnswer { return fakeClearAnswer{err: err} }

// clearHarness is operatorHarness with the clear-sessions action wired to f
// (nil leaves it unwired).
func clearHarness(t *testing.T, f *fakeSessionClearer) *harness {
	t.Helper()
	h := operatorHarness(t, &fakeOpConn{me: client.OperatorWhoAmI{OperatorID: "op:bus-x.alice-1", ExpiresAt: time.Now().Add(time.Hour)}}, nil)
	if f != nil {
		h.m.op.agentActions().clear = f.clear
	}
	h.m.p.width, h.m.p.height = 200, 40
	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil })
	return h
}

func agentPane(m model) *opAgentState { return m.op.agentActions() }

// typeClearID opens the pane (if needed), replaces the id with id and presses
// Enter.
func typeClearID(h *harness, id string) {
	h.t.Helper()
	if !agentPane(h.m).onScreen() {
		h.key(runeKey(opClearSessionsKey))
	}
	for len(agentPane(h.m).id) > 0 {
		h.press(tea.KeyBackspace)
	}
	h.typ(id)
	h.press(tea.KeyEnter)
}

// confirmClear types id, confirms with y and waits for the answer.
func confirmClear(h *harness, f *fakeSessionClearer, id string) string {
	h.t.Helper()
	before := len(f.snapshot())
	typeClearID(h, id)
	if agentPane(h.m).screen != opAgentConfirm {
		h.t.Fatalf("no confirmation step for %q: %s\n%s", id, agentPane(h.m).idErr, h.m.View())
	}
	h.key(runeKey("y"))
	h.until("the clear of "+id, func(m model) bool { return len(f.snapshot()) > before && !agentPane(m).sending })
	return agentPane(h.m).outcome
}

func TestTUIOperatorClearSessions(t *testing.T) {
	t.Run("registered on a free key with a legend", func(t *testing.T) {
		p, ok := paneForKey(opClearSessionsKey)
		if !ok {
			t.Fatalf("no pane registered for %q", opClearSessionsKey)
		}
		for _, k := range append(append([]string(nil), opReservedKeys...), "m", "i") {
			if opClearSessionsKey == k {
				t.Fatalf("the clear-sessions pane claims %q, which the operator view or another pane binds", k)
			}
		}
		if !strings.HasPrefix(p.legend, opClearSessionsKey+" ") || !strings.Contains(p.legend, "sessions") {
			t.Fatalf("legend %q does not name the key and the action", p.legend)
		}
		h := clearHarness(t, &fakeSessionClearer{})
		if v := h.m.View(); !strings.Contains(v, p.legend) {
			t.Fatalf("home legend does not list %q:\n%s", p.legend, v)
		}
	})

	t.Run("unwired: the pane says so and sends nothing", func(t *testing.T) {
		h := clearHarness(t, nil)
		typeClearID(h, clearTestAgent)
		if agentPane(h.m).screen != opAgentConfirm {
			t.Fatalf("no confirmation step: %s", agentPane(h.m).idErr)
		}
		h.key(runeKey("y"))
		if st := agentPane(h.m); st.sending || !strings.Contains(st.outcome, "not available") {
			t.Fatalf("unwired clear: sending=%v outcome=%q", st.sending, st.outcome)
		}
	})

	t.Run("an id that is not fully qualified is refused before any request", func(t *testing.T) {
		f := &fakeSessionClearer{}
		h := clearHarness(t, f)
		for _, bad := range []string{
			"",
			"stuck-3",           // unqualified (invariant 2)
			"bus-x.",            // no agent half
			".stuck-3",          // no bus half
			"bus-x.stuck",       // no server-minted suffix
			"bus-x.stuck-",      // empty suffix
			"bus-x.stuck-0",     // suffix 0 is never minted
			"bus-x.stuck-03",    // non-canonical spelling
			"bus-x.stuck-3x",    // non-decimal suffix
			"bus x.stuck-3",     // whitespace
			" bus-x.stuck-3",    // leading whitespace
			"bus-x.stuck-3 ",    // trailing whitespace
			"bus-x.relay.bob-1", // a second separator
			"bus/x.stuck-3",     // outside the id alphabet
			"bus-x." + strings.Repeat("a", 200) + "-1",
		} {
			typeClearID(h, bad)
			st := agentPane(h.m)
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
		if st := agentPane(h.m); !strings.Contains(st.idErr, "fully qualified") && !strings.Contains(st.idErr, "fully-qualified") {
			t.Fatalf("the refusal does not say the id must be fully qualified: %q", st.idErr)
		}
	})

	t.Run("fully qualified ids with hyphenated or underscored names are accepted", func(t *testing.T) {
		// agentIDProblem must not reject real id shapes: a name may itself
		// contain '-' (agent-busctl names agents "<kind>-<n>", e.g.
		// "feature-runner-12") and '_' is in the id alphabet too. Only the
		// negative list was tested before this; a validator that is too
		// strict here would block a legitimate clear.
		f := &fakeSessionClearer{}
		h := clearHarness(t, f)
		for _, good := range []string{
			"bus-x.feature-runner-12",
			"bus_1.my_agent_x-5",
			"bus-x.a-1",
		} {
			typeClearID(h, good)
			st := agentPane(h.m)
			if st.screen != opAgentConfirm {
				t.Fatalf("id %q with a hyphenated/underscored name was refused: %q", good, st.idErr)
			}
			h.key(runeKey("n")) // back to input without sending; next id reuses the open pane
		}
		if n := len(f.snapshot()); n != 0 {
			t.Fatalf("%d requests sent, want 0", n)
		}
	})

	t.Run("confirmation is required; n sends nothing", func(t *testing.T) {
		f := &fakeSessionClearer{}
		h := clearHarness(t, f)
		typeClearID(h, clearTestAgent)
		if agentPane(h.m).screen != opAgentConfirm {
			t.Fatalf("a valid id did not reach the confirmation: %q", agentPane(h.m).idErr)
		}
		v := h.m.View()
		if !strings.Contains(v, "CLEAR every session of "+clearTestAgent) || !strings.Contains(v, "y clear") {
			t.Fatalf("the confirmation does not name the agent and the y key:\n%s", v)
		}
		h.key(runeKey("n"))
		if agentPane(h.m).screen != opAgentInput {
			t.Fatalf("n did not return to the id prompt (screen %v)", agentPane(h.m).screen)
		}
		h.press(tea.KeyEnter)
		h.press(tea.KeyEsc)
		h.key(runeKey("x")) // any key but y
		time.Sleep(50 * time.Millisecond)
		if n := len(f.snapshot()); n != 0 {
			t.Fatalf("%d requests sent without a y, want 0", n)
		}
	})

	t.Run("cleared: counts shown next to the agent", func(t *testing.T) {
		f := &fakeSessionClearer{}
		f.queue(cleared(clearTestAgent, 2, 1, false))
		h := clearHarness(t, f)
		out := confirmClear(h, f, clearTestAgent)
		calls := f.snapshot()
		if len(calls) != 1 || calls[0].id != clearTestAgent || calls[0].key == "" {
			t.Fatalf("calls = %+v, want one for %s with a key", calls, clearTestAgent)
		}
		for _, want := range []string{"CLEARED", clearTestAgent, "2 active session(s)", "1 pending challenge(s)", "stays enrolled"} {
			if !strings.Contains(out, want) {
				t.Fatalf("outcome %q lacks %q", out, want)
			}
		}
		if !strings.Contains(h.m.View(), "2 active session(s)") {
			t.Fatalf("the outcome is not on screen:\n%s", h.m.View())
		}
	})

	t.Run("zero counts is a success", func(t *testing.T) {
		f := &fakeSessionClearer{}
		f.queue(cleared(clearTestAgent, 0, 0, false))
		h := clearHarness(t, f)
		if out := confirmClear(h, f, clearTestAgent); !strings.Contains(out, "held no sessions") {
			t.Fatalf("outcome %q does not say the agent held none", out)
		}
	})

	t.Run("no conclusive answer: the retry reuses the key and a replay is reported", func(t *testing.T) {
		f := &fakeSessionClearer{}
		f.queue(clearErr(&client.Error{Kind: client.KindNetwork, Op: "operator agent clear-sessions", Message: "connection reset"}),
			cleared(clearTestAgent, 1, 0, true))
		h := clearHarness(t, f)
		out := confirmClear(h, f, clearTestAgent)
		if !strings.Contains(out, "no conclusive answer") || !strings.Contains(out, "retrying is safe") {
			t.Fatalf("network outcome %q does not say retry is safe", out)
		}
		out = confirmClear(h, f, clearTestAgent)
		calls := f.snapshot()
		if len(calls) != 2 || calls[0].key != calls[1].key {
			t.Fatalf("the retry did not reuse the key: %+v", calls)
		}
		if !strings.Contains(out, "ALREADY cleared") || !strings.Contains(out, "1 active session(s)") {
			t.Fatalf("replay outcome %q", out)
		}
	})

	t.Run("busy (503 after the client's retries) keeps the key", func(t *testing.T) {
		f := &fakeSessionClearer{}
		f.queue(clearErr(&client.Error{Kind: client.KindServer, Status: 503, Message: "the bus is busy"}),
			cleared(clearTestAgent, 1, 0, false))
		h := clearHarness(t, f)
		if out := confirmClear(h, f, clearTestAgent); !strings.Contains(out, "retrying is safe") {
			t.Fatalf("busy outcome %q does not say retry is safe", out)
		}
		confirmClear(h, f, clearTestAgent)
		if calls := f.snapshot(); calls[0].key != calls[1].key {
			t.Fatalf("the retry after busy took a new key: %+v", calls)
		}
	})

	t.Run("an edited id takes a new key; a spent key is never reused", func(t *testing.T) {
		f := &fakeSessionClearer{}
		f.queue(clearErr(&client.Error{Kind: client.KindNetwork, Message: "timeout"}),
			cleared("bus-x.other-4", 1, 0, false),
			cleared("bus-x.other-4", 0, 0, false))
		h := clearHarness(t, f)
		confirmClear(h, f, clearTestAgent)
		confirmClear(h, f, "bus-x.other-4")
		confirmClear(h, f, "bus-x.other-4")
		calls := f.snapshot()
		if len(calls) != 3 {
			t.Fatalf("calls = %+v", calls)
		}
		if calls[0].key == calls[1].key {
			t.Fatalf("editing the id kept the key of the unanswered request: %+v", calls)
		}
		if calls[1].key == calls[2].key {
			t.Fatalf("a second clear after a conclusive answer reused the spent key: %+v", calls)
		}
	})

	t.Run("unknown agent: refusal and reason shown, nothing changed", func(t *testing.T) {
		f := &fakeSessionClearer{}
		f.queue(clearErr(&client.Error{Kind: client.KindRejected, Status: 404, Code: client.ErrorCodeAgentUnknown,
			Message: "the bus has no enrolled agent with that id; nothing was changed"}))
		h := clearHarness(t, f)
		out := confirmClear(h, f, "bus-x.ghost-77")
		if !strings.Contains(out, "bus-x.ghost-77") || !strings.Contains(out, "no enrolled agent") || !strings.Contains(out, "Nothing was changed") {
			t.Fatalf("unknown-agent outcome %q", out)
		}
	})

	t.Run("key reused: refusal shown and the next attempt takes a new key", func(t *testing.T) {
		f := &fakeSessionClearer{}
		f.queue(clearErr(&client.Error{Kind: client.KindRejected, Status: 409, Code: client.ErrorCodeIdempotencyKeyReused,
			Message: "the idempotency key k was already used for a session clear of a different agent", Err: client.ErrClearSessionsKeyReused}),
			cleared(clearTestAgent, 1, 0, false))
		h := clearHarness(t, f)
		out := confirmClear(h, f, clearTestAgent)
		if !strings.Contains(out, "idempotency key") || !strings.Contains(out, "different agent") || !strings.Contains(out, "nothing was cleared") {
			t.Fatalf("key-reused outcome %q", out)
		}
		confirmClear(h, f, clearTestAgent)
		if calls := f.snapshot(); calls[0].key == calls[1].key {
			t.Fatalf("the attempt after a key-reuse refusal sent the same key: %+v", calls)
		}
	})

	t.Run("other refusals show the bus's reason and remedy, terminal-safe", func(t *testing.T) {
		f := &fakeSessionClearer{}
		f.queue(clearErr(&client.Error{Kind: client.KindAuth, Status: 403, Message: "operator \x1b]0;pwned\x07refused",
			Remedy: "register \x1b[31mthe operator"}))
		h := clearHarness(t, f)
		out := confirmClear(h, f, clearTestAgent)
		if !strings.Contains(out, "refused") || !strings.Contains(out, "register") {
			t.Fatalf("refusal outcome %q lacks the reason and remedy", out)
		}
		if v := h.m.View(); strings.ContainsAny(v, "\x1b\x07") {
			t.Fatalf("a bus string reached the screen with control characters:\n%q", v)
		}
	})

	t.Run("one request in flight at a time; input frozen meanwhile", func(t *testing.T) {
		f := &fakeSessionClearer{gate: make(chan struct{})}
		f.queue(cleared(clearTestAgent, 1, 0, false))
		h := clearHarness(t, f)
		typeClearID(h, clearTestAgent)
		h.key(runeKey("y"))
		h.until("the request", func(m model) bool { return len(f.snapshot()) == 1 })
		if !agentPane(h.m).sending {
			t.Fatal("not marked in flight")
		}
		h.typ("zz")
		h.press(tea.KeyEnter)
		h.key(runeKey("y"))
		if got := string(agentPane(h.m).id); got != clearTestAgent {
			t.Fatalf("the id changed to %q while its request was in flight", got)
		}
		close(f.gate)
		h.until("the answer", func(m model) bool { return !agentPane(m).sending })
		if n := len(f.snapshot()); n != 1 {
			t.Fatalf("%d requests sent, want 1", n)
		}
	})

	t.Run("q is text in the prompt; Esc leaves the pane", func(t *testing.T) {
		h := clearHarness(t, &fakeSessionClearer{})
		h.key(runeKey(opClearSessionsKey))
		h.key(runeKey("q"))
		if got := string(agentPane(h.m).id); got != "q" {
			t.Fatalf("q in the prompt gave id %q, want \"q\"", got)
		}
		h.press(tea.KeyEsc)
		if agentPane(h.m).onScreen() || !h.m.op.active {
			t.Fatal("Esc did not return to the operator home screen")
		}
	})

	t.Run("y before Enter is text in the prompt, not a confirmation", func(t *testing.T) {
		// The confirmation must be an explicit y/n step reached only after a
		// valid id and Enter (invariant: confirmation is never one
		// keypress). A single "y" typed into an empty id field must be
		// swallowed as id text, not misread as the clear's confirmation.
		f := &fakeSessionClearer{}
		h := clearHarness(t, f)
		h.key(runeKey(opClearSessionsKey))
		for len(agentPane(h.m).id) > 0 {
			h.press(tea.KeyBackspace)
		}
		h.key(runeKey("y"))
		if got := string(agentPane(h.m).id); got != "y" {
			t.Fatalf("a single y in an empty prompt gave id %q, want \"y\"", got)
		}
		if st := agentPane(h.m); st.screen != opAgentInput || st.sending {
			t.Fatalf("a single y moved past the input screen: screen=%v sending=%v", st.screen, st.sending)
		}
		time.Sleep(50 * time.Millisecond)
		if n := len(f.snapshot()); n != 0 {
			t.Fatalf("%d requests sent from a single y keypress, want 0", n)
		}
	})
}
