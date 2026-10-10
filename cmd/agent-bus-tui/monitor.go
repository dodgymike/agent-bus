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
//   - liveness: client.WatchLiveness (LIVE-6). Each roster row shows that
//     agent's state and age ("alive 3s", "stale 140s", "unknown"), and a
//     "liveness" row shows the feed's status. The watch is started once per
//     program run, the first time the view opens, because the bus allows only
//     one liveness watch per identity; r restarts it only if it has ended.
//   - inbox flow: the participant view's OWN inbox — the messages delivered to
//     THIS principal over its own long-poll (client.Watch) and the ones it sent.
//     The monitor copies METADATA ONLY out of it (flowItem has no body field),
//     so this pane cannot show a body, this principal's or anyone else's.
//   - health: client.Health and client.Info (ADMIN-2), polled on the
//     roster's cadence with their own deadline (TUI-20, monitor_health.go).
//   - status counters: available, but not from THIS view. TUI-22 added an
//     operator-view status pane (key 5, then s) over client.(*Operator).Status
//     (ADMIN-8); that route is operator-only (invariant 3), and the monitor
//     runs as the agent identity, so it cannot call it itself. The counters
//     row points there instead of claiming no accessor exists.
//   - telemetry: NOT AVAILABLE. client/ offers no accessor, and this epic does
//     not invent bus routes for the UI's convenience. It is drawn as an
//     explicit "unavailable" row naming the task that owns the datum; the
//     follow-up TUI task that renders it is blocked on that owner.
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
	"strconv"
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

// Data this view's own table draws a row for but does not fetch itself. The
// text is what the operator sees; the follow-up TUI tasks carry the blocks
// edges. counters points elsewhere (the operator view has an accessor,
// ADMIN-8/TUI-22; this view's identity cannot call it, invariant 3); telemetry
// has no accessor anywhere yet and stays "unavailable".
var monitorUnavailable = []struct{ label, why string }{
	{"counters", "see the operator view's status pane: key 5, then s (ADMIN-8, TUI-22)"},
	{"telemetry", "unavailable: no telemetry lease stream (ADMIN-C3)"},
}

// monitorBus is the one client/ call the monitor makes itself.
type monitorBus interface {
	Agents(ctx context.Context) (client.AgentList, error)
}

// monitorLiveBus is the slice of client/ the monitor uses for the liveness
// feed (LIVE-6). It is a SEPARATE, narrower interface from monitorBus,
// satisfied via a runtime type assertion in newMonitor rather than folded
// into monitorBus, so a bus value that predates liveness (or a roster-only
// test fake) still drives the roster path; the monitor just shows the feed
// as not connected.
type monitorLiveBus interface {
	WatchLiveness(ctx context.Context, opts client.LivenessWatchOptions, handle func(client.LivenessUpdate) error) (client.LivenessWatchStats, error)
}

// livenessInfo is one agent's liveness as last observed by the feed, with
// the monitor's own clock reading at the moment it was recorded, so the view
// can extrapolate the displayed age between pushes: the feed only pushes on
// a state change, not every render tick.
type livenessInfo struct {
	entry client.LivenessEntry
	at    time.Time
}

type (
	monitorTickMsg   struct{}
	monitorAgentsMsg struct {
		list client.AgentList
		err  error
	}
	monitorLivUpdateMsg struct{ up client.LivenessUpdate }
	monitorLivRetryMsg  struct {
		err   error
		delay time.Duration
	}
	monitorLivEndedMsg struct{ err error }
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

	roster           []client.AgentSummary
	rosterAt         time.Time // last successful fetch; zero = never
	rosterErr        string
	rosterErrAt      time.Time
	inFlight         time.Time // start of the outstanding fetch; zero = none
	lastStart        time.Time
	refreshIgnoredAt time.Time // r pressed while a fetch was already outstanding; zero = none

	// Liveness feed. livBus is nil when the bus does not offer
	// WatchLiveness. livEvents carries the watch goroutine's messages to the
	// Update goroutine, which does all mutation.
	livBus      monitorLiveBus
	livEvents   chan tea.Msg
	livStarted  bool // set once per program run
	livWatching bool
	liveness    map[string]livenessInfo
	livThreshS  int64
	livLoaded   bool
	livErr      string
	livErrAt    time.Time
	livEndedErr string

	// Health row (TUI-20, monitor_health.go).
	health monitorHealth
}

func newMonitor(ctx context.Context, bus monitorBus) monitor {
	mon := monitor{
		bus:          bus,
		ctx:          ctx,
		now:          time.Now,
		callTimeout:  monitorCallTimeout,
		refreshEvery: monitorRefreshEvery,
		staleAfter:   monitorStaleAfter,
		livEvents:    make(chan tea.Msg),
		health:       newMonitorHealth(bus),
	}
	if lb, ok := bus.(monitorLiveBus); ok {
		mon.livBus = lb
	}
	return mon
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
	if c := mon.healthFetchIfDue(); c != nil {
		cmds = append(cmds, c)
	}
	// The bus allows one liveness watch per identity, so the feed starts at
	// most once per program run, not every time the view reopens.
	if !mon.livStarted && mon.livBus != nil {
		mon.livStarted = true
		mon.livWatching = true
		cmds = append(cmds, mon.startLivenessWatch(), mon.listenLiveness())
	}
	return tea.Batch(cmds...)
}

// startLivenessWatch runs client.WatchLiveness in its own goroutine. The
// handler never touches monitor state: it hands each message across
// livEvents and the Update goroutine applies it (participant.startWatch's
// pattern).
func (mon *monitor) startLivenessWatch() tea.Cmd {
	livBus, ctx, events := mon.livBus, mon.ctx, mon.livEvents
	if livBus == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	send := func(m tea.Msg) bool {
		select {
		case events <- m:
			return true
		case <-ctx.Done():
			return false
		}
	}
	return func() tea.Msg {
		go func() {
			_, err := livBus.WatchLiveness(ctx, client.LivenessWatchOptions{
				OnRetry: func(err error, d time.Duration) { send(monitorLivRetryMsg{err: err, delay: d}) },
			}, func(up client.LivenessUpdate) error {
				if !send(monitorLivUpdateMsg{up: up}) {
					return ctx.Err()
				}
				return nil
			})
			send(monitorLivEndedMsg{err: err})
		}()
		return nil
	}
}

// listenLiveness waits for the next liveness feed message.
func (mon *monitor) listenLiveness() tea.Cmd {
	ctx, events := mon.ctx, mon.livEvents
	if ctx == nil {
		ctx = context.Background()
	}
	return func() tea.Msg {
		select {
		case m := <-events:
			return m
		case <-ctx.Done():
			return nil
		}
	}
}

// livenessMaxExtra bounds how many off-roster liveness entries mon.liveness
// may hold beyond the known roster size before a NEW id is refused. This is
// the hard bound TUI-27 needs independently of pruneLiveness: pruneLiveness
// only runs after a SUCCESSFUL roster fetch, so a hostile or flaky bus that
// keeps the monitor view inactive (fetches stop, invariant: the feed keeps
// running regardless), or keeps a roster call failing or hung past its own
// deadline (TUI-26 L2), could otherwise grow the map without bound between
// successful refreshes — security's finding on the narrower per-refresh-only
// fix. An id already tracked, or one the current roster lists, is never
// refused by this bound; only a brand-new, off-roster id is, once the bound
// is reached.
const livenessMaxExtra = 1024

// applyLiveness folds one feed update into the monitor: a reset replaces the
// whole map, a delta upserts changed agents and drops removed ones.
func (mon *monitor) applyLiveness(up client.LivenessUpdate) {
	at := mon.clock()
	if mon.liveness == nil || up.Reset {
		mon.liveness = make(map[string]livenessInfo, len(up.Agents))
	}
	known := make(map[string]bool, len(mon.roster))
	for _, a := range mon.roster {
		known[a.AgentID] = true
	}
	limit := len(mon.roster) + livenessMaxExtra
	for _, e := range up.Agents {
		if _, tracked := mon.liveness[e.AgentID]; !tracked && !known[e.AgentID] && len(mon.liveness) >= limit {
			continue
		}
		mon.liveness[e.AgentID] = livenessInfo{entry: e, at: at}
	}
	for _, r := range up.Removed {
		delete(mon.liveness, r.AgentID)
	}
	mon.livThreshS = up.ThresholdS
	mon.livLoaded = true
	mon.livErr, mon.livErrAt = "", time.Time{}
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
	cmds := []tea.Cmd{monitorTick()}
	if mon.due() {
		cmds = append(cmds, mon.fetch())
	}
	if c := mon.healthFetchIfDue(); c != nil {
		cmds = append(cmds, c)
	}
	return tea.Batch(cmds...)
}

// fetch starts one roster call under its own deadline, unless one is already
// outstanding. It never blocks the caller.
func (mon *monitor) fetch() tea.Cmd {
	if mon.bus == nil || !mon.inFlight.IsZero() {
		return nil
	}
	now := mon.clock()
	mon.inFlight, mon.lastStart = now, now
	mon.refreshIgnoredAt = time.Time{}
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
	// mon.lastStart still holds the start time of the call that just
	// completed (fetch() set it when this call began, and nothing can
	// overwrite it before inFlight clears, which just happened above).
	mon.pruneLiveness(mon.lastStart)
}

// pruneLiveness drops liveness entries for agents no longer on the roster
// (TUI-27), but ONLY entries observed strictly before startedAt — the start
// of the roster call whose response mon.roster now holds. Without the
// "observed before" guard, an agent that enrols WHILE a roster call is
// in flight races ahead of it: its liveness delta can arrive before the
// (now out-of-date) roster response does, and pruning against that stale
// response would discard a liveness state the response simply predates
// (reviewer finding). Without pruning at all, a flaky or hostile bus that
// keeps emitting liveness deltas for an id that has left grows
// mon.liveness without bound for the life of the process; monitorRows
// already hides an off-roster entry from the view (it only renders a cell
// per roster agent), but that is a display-time filter, not a memory
// bound — applyLiveness's livenessMaxExtra cap is the actual bound when
// this prune cannot run (view inactive, or the roster call itself failing
// or hung indefinitely).
func (mon *monitor) pruneLiveness(startedAt time.Time) {
	if len(mon.liveness) == 0 {
		return
	}
	known := make(map[string]bool, len(mon.roster))
	for _, a := range mon.roster {
		known[a.AgentID] = true
	}
	for id, info := range mon.liveness {
		if !known[id] && info.at.Before(startedAt) {
			delete(mon.liveness, id)
		}
	}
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
	case monitorHealthMsg:
		m.mon.healthDone(msg)
		return nil, true
	case monitorLivUpdateMsg:
		m.mon.applyLiveness(msg.up)
		return m.mon.listenLiveness(), true
	case monitorLivRetryMsg:
		m.mon.livErr, m.mon.livErrAt = msg.err.Error(), m.mon.clock()
		return m.mon.listenLiveness(), true
	case monitorLivEndedMsg:
		m.mon.livWatching = false
		if msg.err != nil {
			m.mon.livEndedErr = msg.err.Error()
		}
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
			var cmds []tea.Cmd
			if !m.mon.inFlight.IsZero() {
				// A call is already outstanding (possibly hung past its own
				// deadline): fetch() would no-op here, so record that r was
				// pressed rather than swallow it silently (TUI-26 L2).
				m.mon.refreshIgnoredAt = m.mon.clock()
			} else if c := m.mon.fetch(); c != nil {
				cmds = append(cmds, c)
			}
			if c := m.mon.healthFetch(); c != nil {
				cmds = append(cmds, c)
			}
			if m.mon.livBus != nil && m.mon.livStarted && !m.mon.livWatching {
				m.mon.livWatching = true
				m.mon.livEndedErr = ""
				cmds = append(cmds, m.mon.startLivenessWatch(), m.mon.listenLiveness())
			}
			return tea.Batch(cmds...), true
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

	roster           []client.AgentSummary
	rosterAt         time.Time
	rosterErr        string
	rosterErrAt      time.Time
	inFlight         time.Time
	callTimeout      time.Duration
	staleAfter       time.Duration
	refreshIgnoredAt time.Time

	flow       []flowItem // oldest first
	watching   bool
	hasWatcher bool

	liveness    map[string]livenessInfo
	livThreshS  int64
	livLoaded   bool
	livHasBus   bool
	livWatching bool
	livErr      string
	livErrAt    time.Time
	livEndedErr string

	health monitorHealth
}

func (mon *monitor) state(p *participant) monitorState {
	return monitorState{
		now:              mon.clock(),
		self:             p.self,
		hasSelf:          p.hasSelf,
		roster:           mon.roster,
		rosterAt:         mon.rosterAt,
		rosterErr:        mon.rosterErr,
		rosterErrAt:      mon.rosterErrAt,
		inFlight:         mon.inFlight,
		callTimeout:      mon.callTimeout,
		staleAfter:       mon.staleAfter,
		refreshIgnoredAt: mon.refreshIgnoredAt,
		flow:             flowFromInbox(p.inbox),
		watching:         p.watching,
		hasWatcher:       p.bus != nil,
		liveness:         mon.liveness,
		livThreshS:       mon.livThreshS,
		livLoaded:        mon.livLoaded,
		livHasBus:        mon.livBus != nil,
		livWatching:      mon.livWatching,
		livErr:           mon.livErr,
		livErrAt:         mon.livErrAt,
		livEndedErr:      mon.livEndedErr,
		health:           mon.health,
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
		if !s.refreshIgnoredAt.IsZero() {
			parts = append(parts, "r had no effect "+age(s.now.Sub(s.refreshIgnoredAt))+" ago: a request is already outstanding")
		}
	}
	return strings.Join(parts, " · "), warn
}

// livenessFeedStatus is the "liveness" row's text and whether it is a warning.
func livenessFeedStatus(s monitorState) (string, bool) {
	if !s.livHasBus {
		return "not connected", false
	}
	if s.livEndedErr != "" {
		return "feed stopped: " + truncate(safe(s.livEndedErr), monitorErrMax) + " (r restarts it)", true
	}
	var parts []string
	if s.livLoaded {
		parts = append(parts, fmt.Sprintf("watching · threshold %ds", s.livThreshS))
	} else {
		parts = append(parts, "watching · waiting for first snapshot")
	}
	warn := false
	if s.livErr != "" {
		parts = append(parts, "last retry: "+truncate(safe(s.livErr), monitorErrMax))
		warn = true
	}
	return strings.Join(parts, " · "), warn
}

// livenessCell is one roster row's liveness text. The age is extrapolated
// from the age_s the feed last reported for this agent plus the time elapsed
// on the monitor's own clock since that observation, because the feed only
// pushes on a state change, not every render.
func livenessCell(s monitorState, agentID string) string {
	info, ok := s.liveness[agentID]
	if !ok || info.entry.State == client.LivenessUnknown || info.entry.AgeS == nil {
		return "unknown"
	}
	elapsed := s.now.Sub(info.at)
	if elapsed < 0 {
		elapsed = 0
	}
	total := *info.entry.AgeS + int64(elapsed/time.Second)
	return safe(info.entry.State) + " " + strconv.FormatInt(total, 10) + "s"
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
	fixed = append(fixed, monitorRow{rowPlain, busLine}, healthRow(s))
	for _, u := range monitorUnavailable {
		fixed = append(fixed, monitorRow{rowDim, fmt.Sprintf("%-10s %s", u.label, u.why)})
	}
	livStatus, livWarn := livenessFeedStatus(s)
	livRow := monitorRow{rowDim, fmt.Sprintf("%-10s %s", "liveness", livStatus)}
	if livWarn {
		livRow.kind = rowWarn
	}
	fixed = append(fixed, livRow)

	// Roster.
	agents := append([]client.AgentSummary(nil), s.roster...)
	sort.SliceStable(agents, func(i, j int) bool { return agents[i].AgentID < agents[j].AgentID })
	st, warn := rosterStatus(s)
	rosterHead := monitorRow{rowHeading, fmt.Sprintf("roster     %d agent(s) · %s", len(agents), st)}
	if warn {
		rosterHead.kind = rowWarn
	}
	// Column order is a truncation PRIORITY, not just a layout choice:
	// fitWidth cuts the right-hand tail of the line, so whatever is placed
	// last is the first casualty at a narrow width. Id is never shortened
	// (invariant 2) and goes first; liveness state/age and the "(you)"
	// self-marker are the next most important (TUI-26: both were getting cut
	// at 110 columns because the enrolled timestamp used to sit ahead of
	// them); the display name follows; the enrolled timestamp is least
	// essential and goes last, so it is truncated away first.
	var rosterBody []monitorRow
	for _, a := range agents {
		line := "  " + safe(a.AgentID)
		line += "  " + livenessCell(s, a.AgentID)
		if s.hasSelf && a.AgentID == s.self.AgentID {
			line += "  (you)"
		}
		if a.Name != "" {
			line += "  " + safe(a.Name)
		}
		if a.EnrolledAt != "" {
			line += "  enrolled " + safe(a.EnrolledAt)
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
	nFixed := len(fixed)
	rows := append(fixed, monitorRow{rowPlain, ""}, rosterHead)
	rest := budget - len(rows) - 2 // blank + flow heading
	nr, nf := split(rest, len(rosterBody), len(flowBody))
	rows = append(rows, clip(rosterBody, nr, "agent(s)")...)
	rows = append(rows, monitorRow{rowPlain, ""}, flowHead)
	rows = append(rows, clip(flowBody, nf, "older message(s)")...)
	if len(rows) > budget {
		// The roster/flow skeleton (headings, separators, bodies) does not
		// fit this budget at all. Silently slicing to budget would drop the
		// roster heading with no trace it ever existed (TUI-26 L3: observed
		// at 12 rows, where the fixed rows filled the terminal and the
		// roster was pushed out with no indication agents exist off
		// screen). If the fixed rows themselves fit, sacrifice the LAST row
		// we would have kept for a continuation note; below that point
		// there is no room to say anything.
		if budget > nFixed {
			rows = append(rows[:budget-1], monitorRow{rowDim,
				fmt.Sprintf("  … %d agent(s) and %d message(s) not shown: terminal too short", len(agents), len(s.flow))})
		} else {
			rows = rows[:budget]
		}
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
		fitWidth("  1 inbox    2 agents    3 conversations   [4 monitor]  5 operator  6 fleet  (read-only)", p.width),
		"",
	}
	footer := []string{"", dimStyle.Render(fitWidth("1-3/Tab back · r refresh roster · q quit", p.width))}
	height := p.height
	if height <= 0 {
		height = defaultHeight
	}
	maxTotal := height - reserved
	if maxTotal < 1 {
		maxTotal = 1
	}
	budget := maxTotal - len(header) - len(footer)
	if budget < 1 {
		// TUI-17-FU-MONITORBUDGET: header+footer alone meet or exceed the
		// terminal's height. Forcing budget to a floor of 1 drew
		// header+row+footer anyway and overflowed the real terminal (the
		// same defect TUI-17 removed from participant.render). Collapse to
		// one line, which always fits because maxTotal >= 1.
		return fitWidth("[4 monitor] terminal too short · 1-3/Tab back · q quit", p.width)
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
