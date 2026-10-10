package main

// TUI-22: the operator view's status pane (operator_status.go). Every test
// here is named TestTUIOperatorStatusPane* (the task's proof pattern).

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// fakeStatus stands in for client.(*Operator).Status. It answers from a
// queue and repeats the last answer once the queue is empty.
type fakeStatus struct {
	mu      sync.Mutex
	calls   int
	answers []fakeStatusAnswer
	last    fakeStatusAnswer
	// block, when set, makes every call wait for ctx to end.
	block bool
	// deadlines records whether each call's ctx carried a deadline.
	deadlines []bool
}

type fakeStatusAnswer struct {
	res client.OperatorStatus
	err error
}

func (f *fakeStatus) status(ctx context.Context) (client.OperatorStatus, error) {
	f.mu.Lock()
	f.calls++
	_, ok := ctx.Deadline()
	f.deadlines = append(f.deadlines, ok)
	a := f.last
	if len(f.answers) > 0 {
		a, f.answers = f.answers[0], f.answers[1:]
		f.last = a
	}
	block := f.block
	f.mu.Unlock()
	if block {
		<-ctx.Done()
		return client.OperatorStatus{}, ctx.Err()
	}
	return a.res, a.err
}

func (f *fakeStatus) queue(a ...fakeStatusAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers = append(f.answers, a...)
}

func (f *fakeStatus) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fullStatus is a status with every section wired and distinct, recognisable
// numbers.
func fullStatus() client.OperatorStatus {
	return client.OperatorStatus{
		BusID:            "bus-x",
		Version:          "v1.2.3",
		UptimeSeconds:    3725,
		OperatorSessions: 2,
		Messages:         &client.OperatorStatusMessages{Retained: 41, RetainedBytes: 9001, OldestSeq: 17, HeadSeq: 57, Dropped: 16},
		Agents:           &client.OperatorStatusAgents{Enrolled: 7, Sessions: 5},
		Invites:          &client.OperatorStatusInvites{Retained: 11},
	}
}

func statusOK(s client.OperatorStatus) fakeStatusAnswer { return fakeStatusAnswer{res: s} }

// statusHarness is operatorHarness with the status action wired to f (nil
// leaves it unwired), the pane's interval set to interval, and the
// connection checked.
func statusHarness(t *testing.T, f *fakeStatus, interval time.Duration) *harness {
	t.Helper()
	h := operatorHarness(t, &fakeOpConn{me: client.OperatorWhoAmI{OperatorID: "op:bus-x.alice-1", ExpiresAt: time.Now().Add(time.Hour)}}, nil)
	st := h.m.op.statusPane()
	if f != nil {
		st.fetch = f.status
	}
	st.interval = interval
	h.m.p.width, h.m.p.height = 200, 60
	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil })
	return h
}

func statusPaneOf(m model) *opStatusState { return m.op.statusPane() }

// openStatus presses the pane key and waits for the first answer.
func openStatus(h *harness) {
	h.t.Helper()
	h.key(runeKey(opStatusKey))
	h.until("the first status answer", func(m model) bool {
		st := statusPaneOf(m)
		return !st.loading && (st.status != nil || st.err != "")
	})
}

// lineWith returns the first line of the pane's content that contains sub.
func lineWith(t *testing.T, m model, sub string) statusLine {
	t.Helper()
	for _, l := range statusPaneOf(m).statusLines(&m.op) {
		if strings.Contains(l.text, sub) {
			return l
		}
	}
	t.Fatalf("no line contains %q; view:\n%s", sub, m.View())
	return statusLine{}
}

var digit = regexp.MustCompile(`[0-9]`)

func TestTUIOperatorStatusPane(t *testing.T) {
	t.Run("registered on a free key, offered in the home legend", func(t *testing.T) {
		p, ok := paneForKey(opStatusKey)
		if !ok {
			t.Fatalf("no pane is registered on %q", opStatusKey)
		}
		for _, k := range append(append([]string(nil), opReservedKeys...), "m", "i", "c", "x", "6") {
			if p.key == k {
				t.Fatalf("the status pane claims %q, which the home screen or another pane binds", k)
			}
		}
		h := statusHarness(t, &fakeStatus{}, time.Hour)
		if v := h.m.View(); !strings.Contains(v, "s bus status") {
			t.Fatalf("the home legend does not offer the status pane:\n%s", v)
		}
	})

	t.Run("opens, loads once and shows every counter", func(t *testing.T) {
		f := &fakeStatus{}
		f.queue(statusOK(fullStatus()))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		if got := f.count(); got != 1 {
			t.Fatalf("opening made %d status calls, want 1", got)
		}
		v := h.m.View()
		for _, want := range []string{
			"bus status of https://127.0.0.1:1", "bus-x", "v1.2.3", "1h2m5s",
			"operator sessions  2",
			"41 retained (9001 bytes) · oldest seq 17 · head seq 57 · 16 dropped",
			"7 enrolled · 5 sessions",
			"11 retained",
			"no records discarded at startup",
			"r refresh",
		} {
			if !strings.Contains(v, want) {
				t.Errorf("view lacks %q:\n%s", want, v)
			}
		}
		if strings.Contains(v, "not reported") || strings.Contains(v, "WARNING") {
			t.Errorf("a fully wired status drew a not-reported or warning line:\n%s", v)
		}
		for _, l := range statusPaneOf(h.m).statusLines(&h.m.op) {
			if l.warn {
				t.Errorf("unexpected highlighted line %q", l.text)
			}
		}
	})

	t.Run("a null section is not reported, never zero", func(t *testing.T) {
		s := fullStatus()
		s.Messages, s.Agents, s.Invites = nil, nil, nil
		f := &fakeStatus{}
		f.queue(statusOK(s))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		for _, sec := range []string{"messages", "agents", "invites"} {
			l := lineWith(t, h.m, sec+" ")
			if !strings.Contains(l.text, "not reported by this bus") {
				t.Errorf("null %s section drawn as %q, want not reported", sec, l.text)
			}
			if digit.MatchString(l.text) {
				t.Errorf("null %s section drawn with a number: %q", sec, l.text)
			}
		}
		if v := h.m.View(); strings.Contains(v, "invite replay") || strings.Contains(v, "retained") {
			t.Errorf("a null section drew counts:\n%s", v)
		}
	})

	t.Run("a section of zeros is drawn as zeros, not as not reported", func(t *testing.T) {
		s := fullStatus()
		s.Messages = &client.OperatorStatusMessages{}
		s.Agents = &client.OperatorStatusAgents{}
		s.Invites = &client.OperatorStatusInvites{}
		f := &fakeStatus{}
		f.queue(statusOK(s))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		if v := h.m.View(); strings.Contains(v, "not reported") || !strings.Contains(v, "0 enrolled") || !strings.Contains(v, "0 retained (0 bytes)") {
			t.Fatalf("zeros were not drawn as zeros:\n%s", v)
		}
	})

	t.Run("replay discards above zero are a highlighted warning", func(t *testing.T) {
		s := fullStatus()
		s.Invites.ReplayDiscards = client.OperatorStatusInviteDiscards{Undecodable: 1, Refused: 2, Unremembered: 3}
		f := &fakeStatus{}
		f.queue(statusOK(s))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		l := lineWith(t, h.m, "replay discarded")
		if !l.warn {
			t.Fatalf("the discard line is not highlighted: %q", l.text)
		}
		for _, want := range []string{"WARNING", "6 invite record(s)", "undecodable 1", "unattributed 0", "refused 2", "withdrawn 0", "unremembered 3"} {
			if !strings.Contains(l.text, want) {
				t.Errorf("discard line %q lacks %q", l.text, want)
			}
		}
		if !strings.Contains(h.m.View(), "WARNING: startup replay discarded 6") {
			t.Fatalf("the warning is not on screen:\n%s", h.m.View())
		}
		// Each discard kind alone triggers the warning.
		for i, d := range []client.OperatorStatusInviteDiscards{{Undecodable: 1}, {Unattributed: 1}, {Refused: 1}, {Withdrawn: 1}, {Unremembered: 1}} {
			s := fullStatus()
			s.Invites.ReplayDiscards = d
			f.queue(statusOK(s))
			h.key(runeKey("r"))
			h.until("refresh", func(m model) bool { return !statusPaneOf(m).loading && f.count() == i+2 })
			if l := lineWith(t, h.m, "replay discarded 1"); !l.warn {
				t.Fatalf("discard %+v not highlighted", d)
			}
		}
	})

	t.Run("r refreshes; a second r while loading sends nothing", func(t *testing.T) {
		f := &fakeStatus{}
		f.queue(statusOK(fullStatus()))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		s := fullStatus()
		s.OperatorSessions = 9
		f.queue(statusOK(s))
		h.key(runeKey("r"))
		if !statusPaneOf(h.m).loading {
			t.Fatal("r did not start a load")
		}
		if cmd, _ := statusPaneOf(h.m).key(&h.m.op, runeKey("r")); cmd != nil {
			t.Fatal("r while a load is outstanding started a second call")
		}
		h.until("refresh", func(m model) bool { return !statusPaneOf(m).loading })
		if got := f.count(); got != 2 {
			t.Fatalf("%d calls, want 2", got)
		}
		if !strings.Contains(h.m.View(), "operator sessions  9") {
			t.Fatalf("the refresh did not reach the screen:\n%s", h.m.View())
		}
	})

	t.Run("a refresh over existing data says refreshing, not loading", func(t *testing.T) {
		f := &fakeStatus{}
		f.queue(statusOK(fullStatus()))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		statusPaneOf(h.m).timeout = 50 * time.Millisecond
		f.mu.Lock()
		f.block = true
		f.mu.Unlock()
		h.key(runeKey("r"))
		if !statusPaneOf(h.m).loading {
			t.Fatal("r did not start a load")
		}
		var sawRefreshing, sawFirstLoad bool
		for _, l := range statusPaneOf(h.m).statusLines(&h.m.op) {
			switch l.text {
			case "refreshing…":
				sawRefreshing = true
			case "loading…":
				sawFirstLoad = true
			}
		}
		if !sawRefreshing {
			t.Errorf("a refresh over existing data did not show a refreshing… content line:\n%s", h.m.View())
		}
		if sawFirstLoad {
			t.Errorf("a refresh over existing data showed the first-load content line (loading…) instead of refreshing:\n%s", h.m.View())
		}
		if v := h.m.View(); !strings.Contains(v, "loading… · Esc back · q quit") {
			t.Errorf("the key legend did not switch to the loading form while the refresh is outstanding:\n%s", v)
		}
		h.until("the stalled refresh to time out", func(m model) bool { return !statusPaneOf(m).loading })
	})

	t.Run("a tick while another operator screen is drawn skips the call and keeps the chain", func(t *testing.T) {
		f := &fakeStatus{}
		f.queue(statusOK(fullStatus()))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		st := statusPaneOf(h.m)
		n := f.count()

		h.m.op.mode = opForm
		cmd := st.tick(&h.m.op, opStatusTickMsg{gen: st.gen})
		if cmd == nil {
			t.Fatal("a tick while another operator screen is drawn ended the chain; returning would never refresh again")
		}
		if st.loading || f.count() != n {
			t.Fatal("a tick while the pane was not visible started a status call")
		}

		h.m.op.mode = opBrowse
		if cmd := st.tick(&h.m.op, opStatusTickMsg{gen: st.gen}); cmd == nil || !st.loading {
			t.Fatal("a tick back on the pane did not continue the chain with a status call")
		} else {
			h.exec(cmd)
		}
		h.until("the tick's load", func(m model) bool { return !statusPaneOf(m).loading })
	})

	t.Run("on a short narrow terminal the discard warning survives and long rows wrap", func(t *testing.T) {
		s := fullStatus()
		s.Messages.RetainedBytes, s.Messages.Dropped = 123456789012, 987654321
		s.Invites.ReplayDiscards = client.OperatorStatusInviteDiscards{Refused: 4}
		f := &fakeStatus{}
		f.queue(statusOK(s))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		h.m.p.width, h.m.p.height = 80, 14
		v := h.m.View()
		if !strings.Contains(v, "WARNING: startup replay discarded 4") {
			t.Fatalf("the discard warning was cut on a short terminal:\n%s", v)
		}
		h.m.p.height = 60
		if v := h.m.View(); !strings.Contains(v, "987654321 dropped") {
			t.Fatalf("the messages row was cut instead of wrapped at 80 columns:\n%s", v)
		}
	})

	t.Run("a failed call shows its reason, not an empty pane", func(t *testing.T) {
		f := &fakeStatus{}
		f.queue(fakeStatusAnswer{err: &client.Error{Kind: client.KindVersionSkew, Op: "operator status",
			Message: "the bus does not serve the operator status route (/v1/operator/status)", Remedy: "the bus predates ADMIN-8; upgrade the bus"}})
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		v := h.m.View()
		for _, want := range []string{"status unavailable", "does not serve the operator status route", "remedy: the bus predates ADMIN-8"} {
			if !strings.Contains(v, want) {
				t.Errorf("view lacks %q:\n%s", want, v)
			}
		}
		if l := lineWith(t, h.m, "status unavailable"); !l.warn {
			t.Error("the failure is not highlighted")
		}
	})

	t.Run("a failure after a success keeps the last values, labelled", func(t *testing.T) {
		f := &fakeStatus{}
		f.queue(statusOK(fullStatus()), fakeStatusAnswer{err: &client.Error{Kind: client.KindNetwork, Op: "operator status", Message: "connection refused"}})
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		h.key(runeKey("r"))
		h.until("the failed refresh", func(m model) bool { return statusPaneOf(m).err != "" })
		v := h.m.View()
		for _, want := range []string{"connection refused", "LAST GOOD VALUES", "7 enrolled"} {
			if !strings.Contains(v, want) {
				t.Errorf("view lacks %q:\n%s", want, v)
			}
		}
		// A later success clears the error.
		f.queue(statusOK(fullStatus()))
		h.key(runeKey("r"))
		h.until("the next refresh", func(m model) bool { return statusPaneOf(m).err == "" && !statusPaneOf(m).loading })
		if v := h.m.View(); strings.Contains(v, "LAST GOOD") || strings.Contains(v, "unavailable") {
			t.Fatalf("a success left the error on screen:\n%s", v)
		}
	})

	t.Run("every call has a timeout; a silent bus never blocks rendering", func(t *testing.T) {
		f := &fakeStatus{block: true}
		h := statusHarness(t, f, time.Hour)
		statusPaneOf(h.m).timeout = 100 * time.Millisecond
		h.key(runeKey(opStatusKey))
		// The call is outstanding: rendering returns at once and says so.
		done := make(chan string, 1)
		go func(m model) { done <- m.View() }(h.m)
		select {
		case v := <-done:
			if !strings.Contains(v, "loading") {
				t.Fatalf("an outstanding call is not shown as loading:\n%s", v)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("View blocked while a status call was outstanding")
		}
		h.until("the timeout", func(m model) bool { return statusPaneOf(m).err != "" })
		if v := h.m.View(); !strings.Contains(v, "deadline exceeded") {
			t.Fatalf("the timeout is not shown with its reason:\n%s", v)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		for i, ok := range f.deadlines {
			if !ok {
				t.Fatalf("call %d had no deadline", i)
			}
		}
	})

	t.Run("refreshes periodically only while visible", func(t *testing.T) {
		f := &fakeStatus{}
		f.queue(statusOK(fullStatus()))
		h := statusHarness(t, f, 25*time.Millisecond)
		openStatus(h)
		h.until("three periodic refreshes", func(m model) bool { return f.count() >= 4 })

		// Leave the pane: the chain ends; no further calls.
		h.key(tea.KeyMsg{Type: tea.KeyEsc})
		h.until("the outstanding call", func(m model) bool { return !statusPaneOf(m).loading })
		n := f.count()
		pump(h, 200*time.Millisecond)
		if got := f.count(); got != n {
			t.Fatalf("%d calls after the pane closed, want 0", got-n)
		}

		// Reopen: one load, then the chain resumes.
		h.key(runeKey(opStatusKey))
		h.until("refreshes after reopening", func(m model) bool { return f.count() >= n+3 })

		// Hide the operator view while the pane is open: no calls.
		h.m.op.active = false
		h.until("the outstanding call", func(m model) bool { return !statusPaneOf(m).loading })
		n = f.count()
		pump(h, 200*time.Millisecond)
		if got := f.count(); got != n {
			t.Fatalf("%d calls while the operator view was hidden, want 0", got-n)
		}
		// Back on screen: the refresh resumes within an interval or two.
		h.m.op.active = true
		h.until("refresh after returning", func(m model) bool { return f.count() > n })
	})

	t.Run("a tick from an earlier opening or after Esc ends its chain", func(t *testing.T) {
		f := &fakeStatus{}
		f.queue(statusOK(fullStatus()))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		first := statusPaneOf(h.m).gen
		h.key(tea.KeyMsg{Type: tea.KeyEsc})
		openStatus(h)
		st := statusPaneOf(h.m)
		if st.gen == first {
			t.Fatal("reopening did not start a new refresh chain")
		}
		if cmd := st.tick(&h.m.op, opStatusTickMsg{gen: first}); cmd != nil {
			t.Fatal("a tick from the earlier opening continued its chain: two chains would run")
		}
		cmd := st.tick(&h.m.op, opStatusTickMsg{gen: st.gen})
		if cmd == nil {
			t.Fatal("a tick from the current opening did not continue the chain")
		}
		h.exec(cmd)
		h.until("the tick's load", func(m model) bool { return !statusPaneOf(m).loading })
		h.key(tea.KeyMsg{Type: tea.KeyEsc})
		n := f.count()
		if cmd := st.tick(&h.m.op, opStatusTickMsg{gen: st.gen}); cmd != nil {
			t.Fatal("a tick after Esc continued the chain")
		}
		if f.count() != n {
			t.Fatal("a tick after Esc called the bus")
		}
	})

	t.Run("bus strings are terminal-safe", func(t *testing.T) {
		s := fullStatus()
		s.BusID, s.Version = "bus\x1b[2Jx", "v1\x07\x1b]0;pwned\x07"
		f := &fakeStatus{}
		f.queue(statusOK(s), fakeStatusAnswer{err: errors.New("bad \x1b[31mred\x1b[0m")})
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		for _, raw := range []string{"\x1b[2J", "\x1b]0;", "\x07"} {
			if strings.Contains(h.m.View(), raw) {
				t.Fatalf("the view carries the raw control sequence %q", raw)
			}
		}
		h.key(runeKey("r"))
		h.until("the failed refresh", func(m model) bool { return statusPaneOf(m).err != "" })
		if strings.Contains(statusPaneOf(h.m).err, "\x1b[31m") {
			t.Fatal("the error text carries a raw control sequence")
		}
	})

	t.Run("Esc returns home, q quits, other keys are swallowed", func(t *testing.T) {
		f := &fakeStatus{}
		f.queue(statusOK(fullStatus()))
		h := statusHarness(t, f, time.Hour)
		openStatus(h)
		for _, k := range []string{"m", "1", "i", "x"} {
			if _, handled := statusPaneOf(h.m).key(&h.m.op, runeKey(k)); !handled {
				t.Errorf("key %q leaked out of the pane", k)
			}
		}
		if _, handled := statusPaneOf(h.m).key(&h.m.op, runeKey("q")); handled {
			t.Error("q was swallowed; it must reach the global quit")
		}
		h.key(tea.KeyMsg{Type: tea.KeyEsc})
		if statusPaneOf(h.m).shown {
			t.Fatal("Esc did not close the pane")
		}
		if v := h.m.View(); !strings.Contains(v, "s bus status") {
			t.Fatalf("Esc did not return to the home screen:\n%s", v)
		}
	})

	t.Run("without an operator identity the key does nothing and the setup commands stay", func(t *testing.T) {
		h := newHarness(t, newFake())
		h.m.op = operatorView{unconfigured: true}
		h.m.p.width, h.m.p.height = 200, 60
		h.key(runeKey("5"))
		h.key(runeKey(opStatusKey))
		if st := h.m.op.findStatusPane(); st != nil && st.shown {
			t.Fatal("the status pane opened without an operator connection")
		}
		if v := h.m.View(); !strings.Contains(v, "No operator identity is configured") || strings.Contains(v, "bus status of") {
			t.Fatalf("unconfigured view:\n%s", v)
		}
	})
}

// pump applies incoming messages for d, so tick chains run.
func pump(h *harness, d time.Duration) {
	h.t.Helper()
	end := time.After(d)
	for {
		select {
		case msg := <-h.msgs:
			h.apply(msg)
		case <-end:
			return
		}
	}
}
