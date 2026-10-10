package main

// The operator view's audit pane (TUI-35): a opens the bus's message audit
// trail from client.(*Operator).Audit (GET /v1/operator/audit, ADMIN-7). The
// route is an OPERATOR route, so the trail is read over the operator
// connection; agents never get it.
//
// # What is shown (invariant 6)
//
// An audit record is metadata only: message id, sequence, sender,
// recipients (or broadcast), traversed bus path, time, size and the hash of
// the signed canonical message bytes (content_sha256, which is not a hash of
// the body alone).
// The trail holds no message body and the client decodes no body field, so
// the pane cannot show one. An entry means "the bus wrote this audit record",
// not "the bus accepted the message" (DECISIONS.md 2026-10-10 ADMIN-7 item 3);
// the pane says so. Every string the bus supplies goes through
// client.TerminalSafe before it is drawn.
//
// # Pages
//
// The route pages forward only: a page is read from a cursor (next_cursor of
// the page before it, "" for the start of the trail). The pane keeps the
// cursor each page starts at (opAuditMark), so paging back re-reads an
// earlier page from its cursor. On open it reads from the start of the trail
// and follows next_cursor, one page per call, until a page is not full; that
// last page holds the newest entries and is what the pane shows. At most
// opAuditMaxMarks page cursors are kept; past that the oldest are dropped and
// the pane says how many pages it can no longer reach.
//
// # Following
//
// While the newest page is shown and the pane is visible (on screen in the
// operator view while that view is the active one), it is re-read every
// opAuditRefreshInterval, so new entries appear; when it fills, the pane moves
// on to the next page. Each call runs in a tea.Cmd under its own timeout
// (opAuditCallTimeout). At most one call is in flight: a tick, key or result
// that would start another while one is outstanding starts nothing. The tick
// chain is the status pane's (operator_status.go): each open bumps a
// generation, a stale or closed chain ends, and while the pane is hidden the
// chain ticks without calling the bus. An older page is not re-read on a
// tick; it is read when the operator moves to it.
//
// # Stream signals
//
// Nothing the route reports about an incomplete read is hidden:
//   - the stop reason of the page on screen (end, bound, torn-tail, damaged);
//   - a torn tail with its offset and reason, and, highlighted, the bus's
//     alarm when the torn tail has persisted;
//   - a damaged record, highlighted, with its offset and reason; the pane
//     never skips it (SkipCursor), it names the CLI command that does;
//   - gaps, highlighted, as LOSSES: records the bus's recovery discarded,
//     for the page on screen and in total over the pages read;
//   - a replaced or truncated trail (409 audit_stream_replaced): the pane
//     drops its page cursors, restarts from the start of the new trail and
//     says so, highlighted, with the time.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// opAuditKey opens the audit pane from the operator view's home screen.
const opAuditKey = "a"

const (
	// opAuditRefreshInterval is how often the newest page is re-read while
	// the pane is visible.
	opAuditRefreshInterval = 5 * time.Second
	// opAuditCallTimeout bounds one audit call, handshake included. It is
	// shorter than the interval so a call that times out has ended before
	// the next tick.
	opAuditCallTimeout = 4 * time.Second
	// opAuditPageSize is the entries asked for per page (the bus may return
	// fewer to keep a page under its byte bound).
	opAuditPageSize = client.AuditDefaultLimit
	// opAuditMaxMarks bounds the page cursors kept for paging back.
	opAuditMaxMarks = 10000
)

// opAuditFunc reads one page of the audit trail as the operator.
type opAuditFunc func(ctx context.Context, opts client.AuditOptions) (client.AuditPage, error)

func init() {
	registerOperatorPane(operatorPane{
		key:    opAuditKey,
		legend: opAuditKey + " audit trail",
		// available is nil: offered whenever the view has an operator
		// connection, which is exactly when attach has wired it.
		attach: func(ov *operatorView, op *client.Operator) {
			ov.auditPane().fetch = op.Audit
		},
		open: func(ov *operatorView) tea.Cmd {
			ov.notice = ""
			return ov.auditPane().open(ov)
		},
		onScreen: func(ov *operatorView) bool {
			st := ov.findAuditPane()
			return ov.mode == opBrowse && st != nil && st.shown
		},
		handleKey: func(ov *operatorView, k tea.KeyMsg) (tea.Cmd, bool) {
			return ov.auditPane().key(ov, k)
		},
		handleMsg: func(ov *operatorView, msg tea.Msg) (tea.Cmd, bool) {
			switch msg := msg.(type) {
			case opAuditMsg:
				return ov.auditPane().done(ov, msg), true
			case opAuditTickMsg:
				return ov.auditPane().tick(ov, msg), true
			}
			return nil, false
		},
		rows: func(ov *operatorView, width, budget int) ([]string, string) {
			return ov.auditPane().rows(ov, width, budget)
		},
	})
}

// opAuditMark is where one page starts, and the gaps its last read reported.
type opAuditMark struct {
	cursor string
	gaps   int
	read   bool
}

// opAuditState is the audit pane's state, kept in the operator view's pane
// slot (paneState). It holds audit metadata, cursors and error text; no
// secret and no message body.
type opAuditState struct {
	fetch opAuditFunc

	// interval, timeout and pageSize default to the constants above; tests
	// shorten them. now is the clock; nil means time.Now.
	interval, timeout time.Duration
	pageSize          int
	now               func() time.Time

	shown   bool
	gen     int // the current tick chain; bumped on every open
	loading bool

	// marks[i] is where page i starts; cur is the page on screen (or being
	// read). droppedPages counts marks dropped past opAuditMaxMarks, and
	// droppedGaps the gaps those pages reported.
	marks        []opAuditMark
	cur          int
	droppedPages int
	droppedGaps  int
	// catchingUp: the newest page came back full and the pane is reading
	// the next one; cleared by a page that is not full. Display only.
	catchingUp bool

	// The page on screen, which page it is, and when it was read.
	page   *client.AuditPage
	pageAt int
	readAt time.Time
	// sel is the selected entry of page; atEnd keeps the selection on the
	// newest entry as the page grows.
	sel   int
	atEnd bool

	// stalled: the last read was a full page that did not move the cursor
	// forward; the pane did not follow it.
	stalled bool

	// Replaced-trail restarts: how many, and when the last one happened.
	restarts    int
	restartedAt time.Time

	// The last call's failure, cleared by a success.
	err, remedy string
	errAt       time.Time
}

type (
	opAuditMsg struct {
		mark    int    // the page it read, as an index into marks then
		dropped int    // droppedPages then, to re-index mark after a drop
		after   string // the cursor it read from
		res     client.AuditPage
		err     error
	}
	opAuditTickMsg struct{ gen int }
)

// opAuditPaneSlot names this file's state in operatorView.panes.
const opAuditPaneSlot = "audit"

// auditPane returns the audit pane's state, creating it on first use.
func (ov *operatorView) auditPane() *opAuditState {
	return ov.paneState(opAuditPaneSlot, func() any { return &opAuditState{} }).(*opAuditState)
}

// findAuditPane returns the state if it exists, without creating it.
func (ov *operatorView) findAuditPane() *opAuditState {
	for _, s := range ov.panes {
		if s.key == opAuditPaneSlot {
			st, _ := s.state.(*opAuditState)
			return st
		}
	}
	return nil
}

func (st *opAuditState) clock() time.Time {
	if st.now != nil {
		return st.now()
	}
	return time.Now()
}

func (st *opAuditState) refreshEvery() time.Duration {
	if st.interval > 0 {
		return st.interval
	}
	return opAuditRefreshInterval
}

func (st *opAuditState) limit() int {
	if st.pageSize > 0 {
		return st.pageSize
	}
	return opAuditPageSize
}

// visible reports whether the pane is what the operator sees now.
func (st *opAuditState) visible(ov *operatorView) bool {
	return st.shown && ov.active && ov.mode == opBrowse
}

func (st *opAuditState) newest() bool { return st.cur == len(st.marks)-1 }

// open shows the pane and starts a new refresh chain. The first open walks
// from the start of the trail to its newest page; a later open re-reads the
// page that was on screen.
func (st *opAuditState) open(ov *operatorView) tea.Cmd {
	st.shown = true
	st.gen++
	if len(st.marks) == 0 {
		st.restart()
	}
	return tea.Batch(st.load(ov), st.scheduleTick())
}

// restart forgets every page cursor and starts again at the beginning of the
// trail, walking to its newest page.
func (st *opAuditState) restart() {
	st.marks = []opAuditMark{{cursor: ""}}
	st.cur, st.droppedPages, st.droppedGaps = 0, 0, 0
	st.catchingUp, st.atEnd = true, true
	st.page, st.sel = nil, 0
}

func (st *opAuditState) scheduleTick() tea.Cmd {
	gen := st.gen
	return tea.Tick(st.refreshEvery(), func(time.Time) tea.Msg { return opAuditTickMsg{gen: gen} })
}

// tick is one step of the refresh chain: it ends a stale or closed chain,
// calls the bus only while the pane is visible and shows the newest page,
// and schedules the next step.
func (st *opAuditState) tick(ov *operatorView, msg opAuditTickMsg) tea.Cmd {
	if msg.gen != st.gen || !st.shown {
		return nil
	}
	if !st.visible(ov) || !st.newest() {
		return st.scheduleTick()
	}
	return tea.Batch(st.load(ov), st.scheduleTick())
}

// load starts one call for page st.cur unless one is outstanding.
func (st *opAuditState) load(ov *operatorView) tea.Cmd {
	if st.loading {
		return nil
	}
	if st.fetch == nil {
		st.err, st.remedy, st.errAt = "reading the audit trail is not available on this view", "", st.clock()
		return nil
	}
	st.loading = true
	fetch, parent, timeout := st.fetch, ov.ctx, st.timeout
	if timeout <= 0 {
		timeout = opAuditCallTimeout
	}
	mark, dropped, after, limit := st.cur, st.droppedPages, st.marks[st.cur].cursor, st.limit()
	return func() tea.Msg {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		res, err := fetch(ctx, client.AuditOptions{After: after, Limit: limit})
		return opAuditMsg{mark: mark, dropped: dropped, after: after, res: res, err: err}
	}
}

// done takes one call's answer. It may start the next call: the next page
// while catching up, or a restart after the trail was replaced, and only
// while the pane is visible; otherwise the next tick resumes.
func (st *opAuditState) done(ov *operatorView, msg opAuditMsg) tea.Cmd {
	st.loading = false
	msg.mark -= st.droppedPages - msg.dropped
	if msg.mark < 0 || msg.mark >= len(st.marks) || st.marks[msg.mark].cursor != msg.after {
		// The pane restarted while this call was out; its page is gone.
		return st.next(ov)
	}
	if msg.err != nil {
		var ce *client.Error
		if errors.As(msg.err, &ce) && ce.Code == client.ErrorCodeAuditStreamReplaced && msg.after != "" {
			st.restarts++
			st.restartedAt = st.clock()
			st.restart()
			st.err, st.remedy, st.errAt = "", "", time.Time{}
			return st.next(ov)
		}
		st.err, st.remedy = opErrorText(msg.err)
		st.errAt = st.clock()
		return nil
	}
	res := msg.res
	wasNewest := msg.mark == len(st.marks)-1
	st.err, st.remedy, st.errAt = "", "", time.Time{}
	// A full page must move the cursor forward. One that does not (no
	// entries, or the cursor it was read from) is not followed, so a buggy
	// or hostile bus cannot make the pane call it back-to-back; the next
	// tick reads it again.
	full := res.Stop == client.AuditStopBound
	st.stalled = full && (len(res.Entries) == 0 || res.NextCursor == msg.after)
	if st.stalled {
		full = false
	}
	if wasNewest && msg.mark > 0 && msg.mark == st.cur && len(res.Entries) == 0 &&
		res.Stop == client.AuditStopEnd && res.Gaps == 0 {
		// The bus reports a page that holds exactly the page size as
		// full (stop bound) even when nothing follows it, so the page
		// after it is empty. Keep showing the full page instead; the
		// next tick re-reads the full page and, while it stays full,
		// moves on to read the empty one again (two calls per tick).
		st.marks = st.marks[:msg.mark]
		st.cur = msg.mark - 1
		st.catchingUp = false
		return nil
	}
	st.marks[msg.mark].gaps, st.marks[msg.mark].read = res.Gaps, true
	if full {
		next := opAuditMark{cursor: res.NextCursor}
		switch {
		case msg.mark+1 == len(st.marks):
			st.marks = append(st.marks, next)
		case st.marks[msg.mark+1].cursor != res.NextCursor:
			// The page ends somewhere else than when it was last read:
			// what followed it is no longer known.
			st.marks = append(st.marks[:msg.mark+1], next)
		}
	} else if msg.mark+1 < len(st.marks) {
		// The page no longer fills; nothing past it is known.
		st.marks = st.marks[:msg.mark+1]
	}
	if msg.mark != st.cur {
		st.dropOldMarks()
		return nil
	}
	if st.pageAt != msg.mark || st.page == nil {
		st.sel = 0
	}
	st.page, st.pageAt, st.readAt = &res, msg.mark, st.clock()
	n := len(res.Entries)
	switch {
	case n == 0:
		st.sel = 0
	case st.atEnd || st.sel >= n:
		st.sel = n - 1
	}
	if wasNewest && full {
		// The newest page filled: move on to the next one, so following
		// continues (and the first open reaches the end of the trail).
		st.cur++
		st.catchingUp = true
		st.dropOldMarks()
		return st.next(ov)
	}
	if !full {
		st.catchingUp = false
	}
	st.dropOldMarks()
	return nil
}

// next reads page st.cur now if the pane is visible; otherwise the tick
// chain reads it when the pane is visible again.
func (st *opAuditState) next(ov *operatorView) tea.Cmd {
	if !st.visible(ov) {
		return nil
	}
	return st.load(ov)
}

// dropOldMarks keeps at most opAuditMaxMarks page cursors.
func (st *opAuditState) dropOldMarks() {
	over := len(st.marks) - opAuditMaxMarks
	if over <= 0 {
		return
	}
	for _, m := range st.marks[:over] {
		st.droppedGaps += m.gaps
	}
	st.marks = append([]opAuditMark(nil), st.marks[over:]...)
	st.droppedPages += over
	st.cur -= over
	st.pageAt -= over
	if st.cur < 0 {
		st.cur = 0
	}
}

// totalGaps is the gaps reported over every page read since the last
// restart.
func (st *opAuditState) totalGaps() int {
	n := st.droppedGaps
	for _, m := range st.marks {
		n += m.gaps
	}
	return n
}

// goTo shows page i and reads it.
func (st *opAuditState) goTo(ov *operatorView, i int) tea.Cmd {
	if i < 0 || i >= len(st.marks) || st.loading {
		return nil
	}
	if i != st.cur {
		st.atEnd = i == len(st.marks)-1
	}
	st.cur = i
	return st.load(ov)
}

func (st *opAuditState) key(ov *operatorView, k tea.KeyMsg) (tea.Cmd, bool) {
	n := 0
	if st.page != nil && st.pageAt == st.cur {
		n = len(st.page.Entries)
	}
	switch k.String() {
	case "up", "k":
		if st.sel > 0 {
			st.sel--
		}
		st.atEnd = false
		return nil, true
	case "down", "j":
		if st.sel < n-1 {
			st.sel++
		}
		st.atEnd = n > 0 && st.sel == n-1 && st.newest()
		return nil, true
	case "pgup", "b":
		return st.goTo(ov, st.cur-1), true
	case "pgdown", "f":
		return st.goTo(ov, st.cur+1), true
	case "home", "g":
		return st.goTo(ov, 0), true
	case "end", "G":
		if st.newest() {
			st.atEnd = true
			if n > 0 {
				st.sel = n - 1
			}
		}
		return st.goTo(ov, len(st.marks)-1), true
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

// auditLine is one drawn line; warn lines are highlighted.
type auditLine struct {
	text string
	warn bool
}

func auditTime(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05Z") }

// safeJoin passes each bus-supplied id through client.TerminalSafe and joins
// them.
func safeJoin(ids []string, sep string) string {
	out := make([]string, len(ids))
	for i, s := range ids {
		out[i] = client.TerminalSafe(s, false)
	}
	return strings.Join(out, sep)
}

// auditRecipients is an entry's recipients, or "broadcast".
func auditRecipients(e client.AuditEntry) string {
	if e.Broadcast {
		return "broadcast"
	}
	return safeJoin(e.Recipients, ", ")
}

// headLines is the pane's status block: what is shown, every stream signal,
// and the selected entry in full. Every bus string in it has been through
// client.TerminalSafe.
func (st *opAuditState) headLines(ov *operatorView) []auditLine {
	bus := client.TerminalSafe(ov.conn.BusURL(), false)
	var out []auditLine
	add := func(s string) { out = append(out, auditLine{text: s}) }
	warn := func(s string) { out = append(out, auditLine{text: s, warn: true}) }

	where := fmt.Sprintf("audit trail of %s · page %d of %d", bus, st.droppedPages+st.cur+1, st.droppedPages+len(st.marks))
	if st.catchingUp && st.loading {
		where += " · reading to the newest page…"
	} else if st.loading {
		where += " · reading…"
	}
	add(where)
	add("Metadata only: the trail holds no message body. An entry means the bus wrote an audit record, not that the message was accepted.")

	// Warnings first: the view cuts lines from the bottom on a short
	// terminal.
	if st.restarts > 0 {
		warn(fmt.Sprintf("TRAIL REPLACED: the audit trail was replaced or truncated (%s; %d time(s) since the pane opened). The pane restarted from the start of the new trail; earlier pages are gone.",
			st.restartedAt.UTC().Format("15:04:05Z"), st.restarts))
	}
	if st.err != "" {
		warn("audit read failed (" + st.errAt.UTC().Format("15:04:05Z") + "): " + st.err)
		if st.remedy != "" {
			add("  remedy: " + st.remedy)
		}
	}
	if g := st.totalGaps(); g > 0 {
		warn(fmt.Sprintf("LOSS: %d audit record(s) missing from the trail over the pages read: the bus's recovery discarded them. The bus log names each discard.", g))
	}
	if st.stalled {
		warn("The bus reported a full page that did not move forward (no entries, or the same cursor). The pane did not follow it; the next refresh reads it again.")
	}
	if st.droppedPages > 0 {
		add(fmt.Sprintf("%d older page(s) are no longer reachable here; `agent-bus operator audit` reads the whole trail.", st.droppedPages))
	}

	p := st.page
	if p == nil || st.pageAt != st.cur {
		if !st.loading && st.err == "" {
			add("not read yet; r reads it")
		} else if st.loading {
			add("loading…")
		}
		return out
	}
	read := "read at " + st.readAt.UTC().Format("15:04:05Z") + " (" + age(st.clock().Sub(st.readAt)) + " ago)"
	if st.err != "" {
		read = "LAST GOOD PAGE, " + read
	}
	add(read)
	if p.Gaps > 0 {
		warn(fmt.Sprintf("LOSS: %d record(s) missing before or among the entries on this page.", p.Gaps))
	}
	switch p.Stop {
	case client.AuditStopEnd:
		if st.newest() {
			add("stop: end -- every record in the trail is read; following new entries every " + st.refreshEvery().String() + " while shown")
		} else {
			add("stop: end")
		}
	case client.AuditStopBound:
		add("stop: bound -- this page is full; PgDn reads the next page")
	case client.AuditStopTornTail:
		t := p.Tail
		add(fmt.Sprintf("stop: torn-tail -- the trail ends partway through a record at offset %d (%s); usually an append in flight", t.Offset, client.TerminalSafe(t.Reason, false)))
		if t.Alarm {
			since := ""
			if !t.FirstSeen.IsZero() {
				since = " since " + auditTime(t.FirstSeen)
			}
			warn(fmt.Sprintf("ALARM: the torn tail at offset %d has persisted %s%s. This is damage or a stuck writer, not an append in flight.",
				t.Offset, age(time.Duration(t.PersistedSeconds*float64(time.Second))), since))
		}
	case client.AuditStopDamaged:
		t := p.Tail
		warn(fmt.Sprintf("DAMAGED: the audit record at offset %d does not verify (%s). Nothing at or past it is shown.", t.Offset, client.TerminalSafe(t.Reason, false)))
		if t.SkipCursor != "" {
			add("This pane does not skip it. `agent-bus operator audit -after " + client.TerminalSafe(t.SkipCursor, false) + "` reads past it; the skipped record then counts as a gap.")
		} else {
			add("Its length cannot be verified, so it cannot be skipped.")
		}
	default:
		add("stop: " + client.TerminalSafe(p.Stop, false))
	}

	if len(p.Entries) == 0 {
		add("")
		add("no entries on this page")
		return out
	}
	e := p.Entries[st.sel]
	add("")
	add(fmt.Sprintf("entry %d of %d on this page", st.sel+1, len(p.Entries)))
	add("  message id   " + client.TerminalSafe(e.MessageID, false))
	add(fmt.Sprintf("  seq          %d   (trail index %d, WAL prepare index %d)", e.Seq, e.Index, e.PrepareIndex))
	add("  sent at      " + auditTime(e.SentAt))
	add("  sender       " + client.TerminalSafe(e.Sender, false))
	add("  recipients   " + auditRecipients(e))
	add("  bus path     " + safeJoin(e.BusPath, " -> "))
	add(fmt.Sprintf("  size         %d bytes", e.Size))
	// content_sha256 is signing.CanonicalDigest (PROTOCOL.md 8.6,
	// internal/hub/audit.go): over the signed canonical bytes, not the body
	// alone.
	add("  signed hash  " + client.TerminalSafe(e.ContentSHA256, false) + "  (SHA-256 of the signed canonical message bytes, not of the body alone)")
	add("")
	return out
}

// entryLine is one entry in the list: time, seq, sender, recipients, size and
// message id.
func entryLine(e client.AuditEntry) string {
	return fmt.Sprintf("%s  #%d  %s -> %s  %dB  %s", auditTime(e.SentAt), e.Seq,
		client.TerminalSafe(e.Sender, false), auditRecipients(e), e.Size, client.TerminalSafe(e.MessageID, false))
}

// rows draws the pane in budget lines: the status block wrapped to the
// width, then a window of the page's entries that always contains the
// selection.
func (st *opAuditState) rows(ov *operatorView, width, budget int) ([]string, string) {
	var lines []string
	for _, l := range st.headLines(ov) {
		for _, w := range wrapWidth(l.text, width) {
			if l.warn {
				w = warnStyle.Render(fitWidth(w, width))
			}
			lines = append(lines, w)
		}
	}
	keys := "↑/↓ select · PgUp/PgDn page · Home/End first/newest · r reread · Esc back · q quit"
	if st.loading {
		keys = "loading… · Esc back · q quit"
	}
	p := st.page
	if p == nil || st.pageAt != st.cur || len(p.Entries) == 0 {
		return lines, keys
	}
	room := budget - len(lines)
	if room < 1 {
		room = 1
	}
	top := 0
	if st.sel >= room {
		top = st.sel - room + 1
	}
	for i := top; i < len(p.Entries) && i < top+room; i++ {
		prefix := "  "
		if i == st.sel {
			prefix = "> "
		}
		lines = append(lines, fitWidth(prefix+entryLine(p.Entries[i]), width))
	}
	return lines, keys
}
