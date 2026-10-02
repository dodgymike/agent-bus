package main

// The monitor view (TUI-4): a read-only page of what client/ can tell this
// principal about its bus today. Key 4 opens it; 1-3 or Tab return to the
// participant views.
//
// # Sources, pane by pane
//
//   - bus line: the LOCAL identity record (client.Identity: bus id, bus URL).
//     No network call.
//   - roster: client.Agents (GET /v1/agents through client/), polled by this
//     view with its own per-call deadline.
//   - inbox flow: the participant view's OWN inbox — the messages delivered to
//     THIS principal over its own long-poll (client.Watch) and the ones it sent.
//     The monitor copies METADATA ONLY out of it (flowItem has no body field),
//     so this pane cannot show a body, this principal's or anyone else's.
//   - health, status counters, liveness, telemetry: NOT AVAILABLE. client/
//     offers no accessor for any of them, and this epic does not invent bus
//     routes for the UI's convenience. Each is drawn as an explicit
//     "unavailable" row naming the task that owns the datum; the follow-up TUI
//     tasks that render them are blocked on those owners.
//
// # Invariant 6
//
// This view sits on the METADATA side of the line. It reads no log and no
// audit record, and it shows no message body. The roster is metadata; the flow
// pane is routing metadata of this principal's own traffic.
//
// # Model and rendering are separate
//
// monitorRows is a pure function from a monitorState to the rows to draw. It
// owns ordering, truncation, staleness and the height budget, and it is what
// TestTUIMonitorModel proves. render only picks a style per row kind. Whether a
// terminal draws those rows correctly is human judgement and is not encoded as
// a test.
//
// # A hung call must not stall the view
//
// Every roster fetch runs as an asynchronous tea.Cmd under its own
// context.WithTimeout (monitorCallTimeout). At most one fetch is outstanding:
// a call that ignores its deadline and never returns blocks only its own
// goroutine, and the view keeps rendering from the last snapshot and reports
// how long the call has been outstanding.
//
// Every bus-sourced string is passed through client.TerminalSafe (safe) inside
// monitorRows, before it is truncated and before it reaches the renderer.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/dodgymike/agent-bus/client"
)

const (
	// monitorCallTimeout is the deadline of one roster fetch.
	monitorCallTimeout = 10 * time.Second
	// monitorRefreshEvery is how often the open view re-fetches the roster.
	monitorRefreshEvery = 15 * time.Second
	// monitorStaleAfter is the age at which the roster is marked STALE: three
	// refresh intervals without a successful fetch.
	monitorStaleAfter = 3 * monitorRefreshEvery
	// monitorTickEvery redraws the view so ages and staleness stay current.
	monitorTickEvery = time.Second
	// monitorErrMax bounds an error detail; a hostile bus chooses its bytes.
	monitorErrMax = 200
)

// Owners of the data this view cannot show yet. The text is what the operator
// sees; the follow-up TUI tasks carry the blocks edges.
var monitorUnavailable = []struct{ label, why string }{
	{"health", "unavailable: client/ has no Info/Health accessor (ADMIN-2)"},
	{"counters", "unavailable: client/ has no status-counter accessor (ADMIN-8)"},
	{"liveness", "unavailable: no liveness/status subscription in client/ (LIVE-6)"},
	{"telemetry", "unavailable: no telemetry lease stream (ADMIN-C3)"},
}

// monitorBus is the one client/ call the monitor makes itself.
type monitorBus interface {
	Agents(ctx context.Context) (client.AgentList, error)
}

type (
	monitorTickMsg   struct{}
	monitorAgentsMsg struct {
		list client.AgentList
		err  error
	}
)

// monitor is the monitor view's state.
type monitor struct {
	bus monitorBus
	ctx context.Context
	now func() time.Time

	callTimeout  time.Duration
	refreshEvery time.Duration
	staleAfter   time.Duration

	active  bool
	ticking bool

	roster      []client.AgentSummary
	rosterAt    time.Time // last successful fetch; zero = never
	rosterErr   string
	rosterErrAt time.Time
	inFlight    time.Time // start of the outstanding fetch; zero = none
	lastStart   time.Time
}

func newMonitor(ctx context.Context, bus monitorBus) monitor {
	return monitor{
		bus:          bus,
		ctx:          ctx,
		now:          time.Now,
		callTimeout:  monitorCallTimeout,
		refreshEvery: monitorRefreshEvery,
		staleAfter:   monitorStaleAfter,
	}
}

func (mon *monitor) clock() time.Time {
	if mon.now == nil {
		return time.Now()
	}
	return mon.now()
}

// open shows the view, starts its redraw tick and fetches the roster if one is
// due.
func (mon *monitor) open() tea.Cmd {
	mon.active = true
	var cmds []tea.Cmd
	if !mon.ticking {
		mon.ticking = true
		cmds = append(cmds, monitorTick())
	}
	if mon.due() {
		cmds = append(cmds, mon.fetch())
	}
	return tea.Batch(cmds...)
}

func monitorTick() tea.Cmd {
	return tea.Tick(monitorTickEvery, func(time.Time) tea.Msg { return monitorTickMsg{} })
}

func (mon *monitor) due() bool {
	return mon.inFlight.IsZero() && (mon.lastStart.IsZero() || mon.clock().Sub(mon.lastStart) >= mon.refreshEvery)
}

// tick redraws and refreshes while the view is open; it stops when the view is
// left, and open restarts it.
func (mon *monitor) tick() tea.Cmd {
	if !mon.active {
		mon.ticking = false
		return nil
	}
	if mon.due() {
		return tea.Batch(mon.fetch(), monitorTick())
	}
	return monitorTick()
}

// fetch starts one roster call under its own deadline, unless one is already
// outstanding. It never blocks the caller.
func (mon *monitor) fetch() tea.Cmd {
	if mon.bus == nil || !mon.inFlight.IsZero() {
		return nil
	}
	now := mon.clock()
	mon.inFlight, mon.lastStart = now, now
	bus, parent, timeout := mon.bus, mon.ctx, mon.callTimeout
	if parent == nil {
		parent = context.Background()
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		l, err := bus.Agents(ctx)
		return monitorAgentsMsg{list: l, err: err}
	}
}

func (mon *monitor) agentsDone(msg monitorAgentsMsg) {
	mon.inFlight = time.Time{}
	if msg.err != nil {
		mon.rosterErr, mon.rosterErrAt = msg.err.Error(), mon.clock()
		return
	}
	mon.roster, mon.rosterAt = msg.list.Agents, mon.clock()
	mon.rosterErr, mon.rosterErrAt = "", time.Time{}
}

// updateMonitor routes the monitor's messages and keys. handled is false for
// anything the participant view or the global bindings should see.
func (m *model) updateMonitor(msg tea.Msg) (tea.Cmd, bool) {
	switch msg := msg.(type) {
	case monitorTickMsg:
		return m.mon.tick(), true
	case monitorAgentsMsg:
		m.mon.agentsDone(msg)
		return nil, true
	case tea.KeyMsg:
		if !m.mon.active {
			// Only from browse mode: in a composer "4" is text.
			if msg.String() == "4" && m.p.mode == modeBrowse {
				return m.mon.open(), true
			}
			return nil, false
		}
		switch msg.String() {
		case "r":
			return m.mon.fetch(), true
		case "1", "2", "3":
			m.mon.active = false
			return nil, false // the participant view selects the tab
		case "tab":
			m.mon.active = false
			m.p.view = viewInbox
			return nil, true
		case "shift+tab":
			m.mon.active = false
			m.p.view = viewConversations
			return nil, true
		case "q", "esc":
			return nil, false // global quit
		}
		// Every other key is swallowed: the participant view is not on
		// screen, so it must not act on keys the human cannot see the
		// effect of.
		return nil, true
	}
	return nil, false
}

// renderBody draws whichever view is active below the model's own header.
func (m model) renderBody(reserved int) string {
	if m.mon.active {
		return m.mon.render(&m.p, reserved)
	}
	return m.p.render(reserved)
}

// --- the view model -------------------------------------------------------

// flowItem is the routing metadata of one inbox entry. It has NO body field,
// on purpose: the flow pane cannot draw what it was never given.
type flowItem struct {
	outgoing     bool
	broadcast    bool
	from         string
	to           []string
	conversation string
	sentAt       string
}

// flowFromInbox copies metadata only, oldest first as the inbox holds them.
func flowFromInbox(inbox []entry) []flowItem {
	out := make([]flowItem, len(inbox))
	for i, e := range inbox {
		out[i] = flowItem{
			outgoing:     e.outgoing,
			broadcast:    e.broadcast,
			from:         e.from,
			to:           append([]string(nil), e.to...),
			conversation: e.conv,
			sentAt:       e.sentAt,
		}
	}
	return out
}

// monitorState is everything monitorRows reads. It is a plain value so the
// model can be tested without a bus, a clock or a terminal.
type monitorState struct {
	now time.Time

	self    client.Identity
	hasSelf bool

	roster      []client.AgentSummary
	rosterAt    time.Time
	rosterErr   string
	rosterErrAt time.Time
	inFlight    time.Time
	callTimeout time.Duration
	staleAfter  time.Duration

	flow       []flowItem // oldest first
	watching   bool
	hasWatcher bool
}

func (mon *monitor) state(p *participant) monitorState {
	return monitorState{
		now:         mon.clock(),
		self:        p.self,
		hasSelf:     p.hasSelf,
		roster:      mon.roster,
		rosterAt:    mon.rosterAt,
		rosterErr:   mon.rosterErr,
		rosterErrAt: mon.rosterErrAt,
		inFlight:    mon.inFlight,
		callTimeout: mon.callTimeout,
		staleAfter:  mon.staleAfter,
		flow:        flowFromInbox(p.inbox),
		watching:    p.watching,
		hasWatcher:  p.bus != nil,
	}
}

type monitorRowKind int

const (
	rowPlain monitorRowKind = iota
	rowHeading
	rowDim
	rowWarn
)

type monitorRow struct {
	kind monitorRowKind
	text string
}

// age formats a duration for a human: whole seconds, never negative.
func age(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	return d.Truncate(time.Second).String()
}

// fitWidth cuts s to at most width terminal cells, marking the cut with "…".
// width <= 0 means unbounded.
func fitWidth(s string, width int) string {
	if width <= 0 || lipgloss.Width(s) <= width {
		return s
	}
	r := []rune(s)
	if len(r) > width {
		r = r[:width]
	}
	for len(r) > 0 && lipgloss.Width(string(r))+1 > width {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// rosterStatus is the roster header's freshness text and whether it is a
// warning.
func rosterStatus(s monitorState) (string, bool) {
	var parts []string
	warn := false
	switch {
	case s.rosterAt.IsZero() && s.rosterErr != "":
		parts = append(parts, "unavailable: "+truncate(safe(s.rosterErr), monitorErrMax))
		warn = true
	case s.rosterAt.IsZero():
		parts = append(parts, "not loaded yet")
	default:
		a := s.now.Sub(s.rosterAt)
		if s.staleAfter > 0 && a >= s.staleAfter {
			parts = append(parts, "STALE: last updated "+age(a)+" ago")
			warn = true
		} else {
			parts = append(parts, "updated "+age(a)+" ago")
		}
		if s.rosterErr != "" {
			parts = append(parts, "last refresh failed: "+truncate(safe(s.rosterErr), monitorErrMax))
			warn = true
		}
	}
	if !s.inFlight.IsZero() {
		out := s.now.Sub(s.inFlight)
		if s.callTimeout > 0 && out > s.callTimeout {
			parts = append(parts, "request outstanding "+age(out)+", past its "+age(s.callTimeout)+" deadline: the bus is not responding")
			warn = true
		} else {
			parts = append(parts, "refreshing")
		}
	}
	return strings.Join(parts, " · "), warn
}

// split shares rest rows between two lists that want r and f rows. A list that
// fits takes what it needs and the other gets the remainder; otherwise each
// gets half.
func split(rest, r, f int) (int, int) {
	if rest <= 0 {
		return 0, 0
	}
	if r+f <= rest {
		return r, f
	}
	half := rest / 2
	switch {
	case r <= half:
		return r, rest - r
	case f <= rest-half:
		return rest - f, f
	default:
		return rest - half, half
	}
}

// monitorRows is the view model: bus state in, at most budget rows out, each at
// most width cells wide (width <= 0: unbounded). Every bus-sourced string in
// the output has been through client.TerminalSafe.
//
// Ordering: the roster is sorted by fully qualified agent id (invariant 2 ids,
// never shortened); the flow pane is newest first by arrival, because arrival
// order is what this principal observed and Seq is an identity, not an order.
func monitorRows(s monitorState, budget, width int) []monitorRow {
	if budget <= 0 {
		return nil
	}
	var fixed []monitorRow
	busLine := "bus        (no identity loaded)"
	if s.hasSelf {
		busLine = "bus        " + safe(s.self.BusID) + "   you: " + safe(s.self.AgentID)
		if s.self.BusURL != "" {
			busLine += "   url: " + safe(s.self.BusURL)
		}
		busLine += "   (from the local identity record)"
	}
	fixed = append(fixed, monitorRow{rowPlain, busLine})
	for _, u := range monitorUnavailable {
		fixed = append(fixed, monitorRow{rowDim, fmt.Sprintf("%-10s %s", u.label, u.why)})
	}

	// Roster.
	agents := append([]client.AgentSummary(nil), s.roster...)
	sort.SliceStable(agents, func(i, j int) bool { return agents[i].AgentID < agents[j].AgentID })
	st, warn := rosterStatus(s)
	rosterHead := monitorRow{rowHeading, fmt.Sprintf("roster     %d agent(s) · %s", len(agents), st)}
	if warn {
		rosterHead.kind = rowWarn
	}
	var rosterBody []monitorRow
	for _, a := range agents {
		line := "  " + safe(a.AgentID)
		if a.Name != "" {
			line += "  " + safe(a.Name)
		}
		if a.EnrolledAt != "" {
			line += "  enrolled " + safe(a.EnrolledAt)
		}
		if s.hasSelf && a.AgentID == s.self.AgentID {
			line += "  (you)"
		}
		rosterBody = append(rosterBody, monitorRow{rowPlain, line})
	}
	if len(rosterBody) == 0 {
		msg := "  (no roster yet)"
		if !s.rosterAt.IsZero() {
			msg = "  (the bus listed no agents)"
		}
		rosterBody = []monitorRow{{rowDim, msg}}
	}

	// Inbox flow, newest first.
	sent := 0
	for _, f := range s.flow {
		if f.outgoing {
			sent++
		}
	}
	watch := "watch running"
	if !s.hasWatcher {
		watch = "not connected"
	} else if !s.watching {
		watch = "watch STOPPED"
	}
	flowHead := monitorRow{rowHeading, fmt.Sprintf("inbox flow your own inbox, metadata only · received %d · sent %d (this session, last %d kept) · %s",
		len(s.flow)-sent, sent, maxInbox, watch)}
	if s.hasWatcher && !s.watching {
		flowHead.kind = rowWarn
	}
	var flowBody []monitorRow
	for i := len(s.flow) - 1; i >= 0; i-- {
		f := s.flow[i]
		var line string
		switch {
		case f.outgoing && f.conversation != "":
			line = "you -> conversation " + safe(f.conversation)
		case f.outgoing:
			line = "you -> " + safeIDs(f.to)
		case f.broadcast:
			line = safe(f.from) + " -> (broadcast)"
		default:
			line = safe(f.from) + " -> " + safeIDs(f.to)
		}
		flowBody = append(flowBody, monitorRow{rowPlain, "  " + safe(f.sentAt) + "  " + line})
	}
	if len(flowBody) == 0 {
		flowBody = []monitorRow{{rowDim, "  (nothing delivered to or sent by you yet)"}}
	}

	// Height: the fixed rows, two headings and two separators always come
	// first; the two lists share what is left.
	rows := append(fixed, monitorRow{rowPlain, ""}, rosterHead)
	rest := budget - len(rows) - 2 // blank + flow heading
	nr, nf := split(rest, len(rosterBody), len(flowBody))
	rows = append(rows, clip(rosterBody, nr, "agent(s)")...)
	rows = append(rows, monitorRow{rowPlain, ""}, flowHead)
	rows = append(rows, clip(flowBody, nf, "older message(s)")...)
	if len(rows) > budget {
		rows = rows[:budget]
	}
	for i := range rows {
		rows[i].text = fitWidth(rows[i].text, width)
	}
	return rows
}

// clip keeps at most n rows; when it drops any, the last kept row says how
// many were not shown.
func clip(rows []monitorRow, n int, what string) []monitorRow {
	if n <= 0 {
		return nil
	}
	if len(rows) <= n {
		return rows
	}
	out := append([]monitorRow(nil), rows[:n-1]...)
	return append(out, monitorRow{rowDim, fmt.Sprintf("  … %d more %s not shown", len(rows)-(n-1), what)})
}

// render draws the monitor in at most height-reserved lines.
func (mon *monitor) render(p *participant, reserved int) string {
	header := []string{
		fitWidth("  1 inbox    2 agents    3 conversations   [4 monitor]  (read-only)", p.width),
		"",
	}
	footer := []string{"", dimStyle.Render(fitWidth("1-3/Tab back · r refresh roster · q quit", p.width))}
	height := p.height
	if height <= 0 {
		height = defaultHeight
	}
	budget := height - reserved - len(header) - len(footer)
	if budget < 1 {
		budget = 1
	}
	out := append([]string(nil), header...)
	for _, r := range monitorRows(mon.state(p), budget, p.width) {
		switch r.kind {
		case rowHeading:
			out = append(out, titleStyle.Render(r.text))
		case rowDim:
			out = append(out, dimStyle.Render(r.text))
		case rowWarn:
			out = append(out, warnStyle.Render(r.text))
		default:
			out = append(out, r.text)
		}
	}
	out = append(out, footer...)
	return strings.Join(out, "\n")
}

var warnStyle = lipgloss.NewStyle().Bold(true).Reverse(true)
