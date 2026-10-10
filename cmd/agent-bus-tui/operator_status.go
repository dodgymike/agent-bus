package main

// The operator view's status pane (TUI-22): s opens the bus's in-process
// counters from client.(*Operator).Status (GET /v1/operator/status, ADMIN-8).
// The route is an OPERATOR route, so the counters come from the operator
// connection, never from the monitor's agent client.
//
// # Refresh
//
// The pane loads once when it opens, again on r, and every
// opStatusRefreshInterval while it is visible: on screen in the operator view
// while that view is the active one. Each call runs in a tea.Cmd under its
// own timeout (opStatusCallTimeout), so a slow or silent bus never blocks
// rendering; the pane shows "loading…" meanwhile. One call at a time: a tick
// or r that arrives while a call is outstanding sends nothing.
//
// The periodic refresh is a tea.Tick chain. Each open starts a new chain and
// bumps a generation number; a tick from an older chain, or one that fires
// after the pane closed, ends its chain. While the pane is not visible
// (another tab is active, or another operator screen is drawn over it) the
// chain keeps ticking without calling the bus, so returning resumes the
// refresh within one interval.
//
// # What is shown
//
// A section the bus build does not wire arrives as JSON null and is decoded
// to a nil pointer; the pane draws it as "not reported by this bus", never as
// zeros. A nonzero invite replay-discard count is drawn as a highlighted
// warning: it means startup replay dropped invite records. Every string the
// bus supplies goes through client.TerminalSafe; the numbers are formatted
// here. A failed call is drawn as an error with the client's reason and
// remedy; values from an earlier successful load stay on screen, labelled
// with the time they were read.

import (
	"context"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// opStatusKey opens the status pane from the operator view's home screen.
const opStatusKey = "s"

const (
	// opStatusRefreshInterval is the periodic refresh while the pane is
	// visible.
	opStatusRefreshInterval = 10 * time.Second
	// opStatusCallTimeout bounds one status call, handshake included. It is
	// shorter than the interval so a call that times out has ended before
	// the next tick.
	opStatusCallTimeout = 8 * time.Second
)

// opStatusFunc reads the bus's counters as the operator.
type opStatusFunc func(ctx context.Context) (client.OperatorStatus, error)

func init() {
	registerOperatorPane(operatorPane{
		key:    opStatusKey,
		legend: opStatusKey + " bus status",
		// available is nil: offered whenever the view has an operator
		// connection, which is exactly when attach has wired it.
		attach: func(ov *operatorView, op *client.Operator) {
			ov.statusPane().fetch = op.Status
		},
		open: func(ov *operatorView) tea.Cmd {
			ov.notice = ""
			return ov.statusPane().open(ov)
		},
		onScreen: func(ov *operatorView) bool {
			st := ov.findStatusPane()
			return ov.mode == opBrowse && st != nil && st.shown
		},
		handleKey: func(ov *operatorView, k tea.KeyMsg) (tea.Cmd, bool) {
			return ov.statusPane().key(ov, k)
		},
		handleMsg: func(ov *operatorView, msg tea.Msg) (tea.Cmd, bool) {
			switch msg := msg.(type) {
			case opStatusMsg:
				ov.statusPane().done(msg)
				return nil, true
			case opStatusTickMsg:
				return ov.statusPane().tick(ov, msg), true
			}
			return nil, false
		},
		rows: func(ov *operatorView, width, budget int) ([]string, string) {
			return ov.statusPane().rows(ov, width)
		},
	})
}

// opStatusState is the status pane's state, kept in the operator view's pane
// slot (paneState). It holds counters and error text only, no secret.
type opStatusState struct {
	fetch opStatusFunc

	// interval and timeout default to opStatusRefreshInterval and
	// opStatusCallTimeout; tests shorten them.
	interval, timeout time.Duration
	// now is the clock for the "read at" label; nil means time.Now.
	now func() time.Time

	shown   bool
	gen     int // the current tick chain; bumped on every open
	loading bool

	// The last successful read and when it arrived.
	status *client.OperatorStatus
	readAt time.Time

	// The last call's failure, cleared by a success.
	err, remedy string
	errAt       time.Time
}

type (
	opStatusMsg struct {
		res client.OperatorStatus
		err error
	}
	opStatusTickMsg struct{ gen int }
)

// opStatusPaneSlot names this file's state in operatorView.panes.
const opStatusPaneSlot = "status"

// statusPane returns the status pane's state, creating it on first use.
func (ov *operatorView) statusPane() *opStatusState {
	return ov.paneState(opStatusPaneSlot, func() any { return &opStatusState{} }).(*opStatusState)
}

// findStatusPane returns the state if it exists, without creating it.
func (ov *operatorView) findStatusPane() *opStatusState {
	for _, s := range ov.panes {
		if s.key == opStatusPaneSlot {
			st, _ := s.state.(*opStatusState)
			return st
		}
	}
	return nil
}

func (st *opStatusState) clock() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

func (st *opStatusState) refreshEvery() time.Duration {
	if st.interval > 0 {
		return st.interval
	}
	return opStatusRefreshInterval
}

// open shows the pane, loads it, and starts a new refresh chain.
func (st *opStatusState) open(ov *operatorView) tea.Cmd {
	st.shown = true
	st.gen++
	return tea.Batch(st.load(ov), st.scheduleTick())
}

func (st *opStatusState) scheduleTick() tea.Cmd {
	gen := st.gen
	return tea.Tick(st.refreshEvery(), func(time.Time) tea.Msg { return opStatusTickMsg{gen: gen} })
}

// tick is one step of the refresh chain: it ends a stale or closed chain,
// skips the call while the pane is not visible (the operator view is hidden,
// or another of its screens is drawn over the pane), and schedules the next
// step.
func (st *opStatusState) tick(ov *operatorView, msg opStatusTickMsg) tea.Cmd {
	if msg.gen != st.gen || !st.shown {
		return nil
	}
	if !ov.active || ov.mode != opBrowse {
		return st.scheduleTick()
	}
	return tea.Batch(st.load(ov), st.scheduleTick())
}

// load starts one status call unless one is outstanding.
func (st *opStatusState) load(ov *operatorView) tea.Cmd {
	if st.loading {
		return nil
	}
	if st.fetch == nil {
		st.err, st.remedy, st.errAt = "reading the bus status is not available on this view", "", st.clock()
		return nil
	}
	st.loading = true
	fetch, parent, timeout := st.fetch, ov.ctx, st.timeout
	if timeout <= 0 {
		timeout = opStatusCallTimeout
	}
	return func() tea.Msg {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		res, err := fetch(ctx)
		return opStatusMsg{res: res, err: err}
	}
}

func (st *opStatusState) done(msg opStatusMsg) {
	st.loading = false
	if msg.err != nil {
		st.err, st.remedy = opErrorText(msg.err)
		st.errAt = st.clock()
		return
	}
	res := msg.res
	st.status, st.readAt = &res, st.clock()
	st.err, st.remedy, st.errAt = "", "", time.Time{}
}

func (st *opStatusState) key(ov *operatorView, k tea.KeyMsg) (tea.Cmd, bool) {
	switch k.String() {
	case "r":
		return st.load(ov), true
	case "esc":
		st.shown = false // the chain ends at its next tick
		return nil, true
	case "q":
		return nil, false
	}
	return nil, true
}

// statusLine is one drawn line; warn lines are highlighted.
type statusLine struct {
	text string
	warn bool
}

// statusLines is the pane's content. Every bus string in it has been through
// client.TerminalSafe.
func (st *opStatusState) statusLines(ov *operatorView) []statusLine {
	bus := client.TerminalSafe(ov.conn.BusURL(), false)
	out := []statusLine{{text: "bus status of " + bus}}
	add := func(s string) { out = append(out, statusLine{text: s}) }
	warn := func(s string) { out = append(out, statusLine{text: s, warn: true}) }

	switch {
	case st.loading && st.status == nil && st.err == "":
		add("loading…")
	case st.loading:
		add("refreshing…")
	}
	if st.err != "" {
		warn("status unavailable (" + st.errAt.UTC().Format("15:04:05Z") + "): " + st.err)
		if st.remedy != "" {
			add("  remedy: " + st.remedy)
		}
	}
	s := st.status
	if s == nil {
		return out
	}
	read := "read at " + st.readAt.UTC().Format("15:04:05Z") + " (" + age(st.clock().Sub(st.readAt)) + " ago)"
	if st.err != "" {
		read = "LAST GOOD VALUES, " + read
	}
	add(read)
	// The discard warning comes first: the view cuts lines from the bottom
	// on a short terminal.
	if inv := s.Invites; inv != nil {
		d := inv.ReplayDiscards
		if total := d.Undecodable + d.Unattributed + d.Refused + d.Withdrawn + d.Unremembered; total > 0 {
			warn(fmt.Sprintf("WARNING: startup replay discarded %d invite record(s): undecodable %d · unattributed %d · refused %d · withdrawn %d · unremembered %d. The bus log names each discard.",
				total, d.Undecodable, d.Unattributed, d.Refused, d.Withdrawn, d.Unremembered))
		}
	}
	add("")
	const notReported = "not reported by this bus"
	row := func(label, val string) { add(fmt.Sprintf("%-18s %s", label, val)) }
	row("bus id", client.TerminalSafe(s.BusID, false))
	row("version", client.TerminalSafe(s.Version, false))
	row("uptime", uptime(s.UptimeSeconds))
	row("operator sessions", fmt.Sprintf("%d", s.OperatorSessions))
	if m := s.Messages; m != nil {
		row("messages", fmt.Sprintf("%d retained (%d bytes) · oldest seq %d · head seq %d · %d dropped",
			m.Retained, m.RetainedBytes, m.OldestSeq, m.HeadSeq, m.Dropped))
	} else {
		row("messages", notReported)
	}
	if a := s.Agents; a != nil {
		row("agents", fmt.Sprintf("%d enrolled · %d sessions (pending and active)", a.Enrolled, a.Sessions))
	} else {
		row("agents", notReported)
	}
	if inv := s.Invites; inv != nil {
		row("invites", fmt.Sprintf("%d retained (any state, until their retention window passes)", inv.Retained))
		d := inv.ReplayDiscards
		if d.Undecodable+d.Unattributed+d.Refused+d.Withdrawn+d.Unremembered == 0 {
			row("invite replay", "no records discarded at startup")
		}
	} else {
		row("invites", notReported)
	}
	return out
}

// rows draws the pane. Every line is wrapped to the width, so a long count
// is not cut off; warning lines are highlighted after wrapping, so the view's
// own width cut never splits a style sequence.
func (st *opStatusState) rows(ov *operatorView, width int) ([]string, string) {
	var lines []string
	for _, l := range st.statusLines(ov) {
		for _, w := range wrapWidth(l.text, width) {
			if l.warn {
				w = warnStyle.Render(fitWidth(w, width))
			}
			lines = append(lines, w)
		}
	}
	keys := "r refresh · Esc back · q quit"
	if st.loading {
		keys = "loading… · Esc back · q quit"
	}
	return lines, keys + " · refreshes every " + st.refreshEvery().String() + " while shown"
}
