package main

// TUI-35: the operator view's audit pane (operator_audit.go). Every test here
// is named TestTUIOperatorAuditPane* (the task's proof pattern).

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// fakeTrail stands in for client.(*Operator).Audit over a trail held in
// memory. A cursor is "<epoch>.<n>": n entries of epoch's trail already read.
type fakeTrail struct {
	mu      sync.Mutex
	epoch   int
	entries []client.AuditEntry
	// gapsAt[i] is reported as gaps by the page that contains entry i.
	gapsAt map[int]int
	// tail, when set, ends every page that reaches the end of the trail.
	tailStop string
	tail     *client.AuditTail
	// errNext is returned by the next call, once.
	errNext error
	// block makes every call wait for ctx to end.
	block bool
	// exactEnd reports stop end, not bound, for a page that ends exactly at
	// the end of the trail (the bus does not; a test can).
	exactEnd bool
	// stall, when set, makes a read from that cursor a full page with no
	// entries and the same cursor.
	stall string

	calls     []client.AuditOptions
	deadlines []bool
	inFlight  int
	maxFlight int
}

func (f *fakeTrail) audit(ctx context.Context, opts client.AuditOptions) (client.AuditPage, error) {
	f.mu.Lock()
	f.calls = append(f.calls, opts)
	_, ok := ctx.Deadline()
	f.deadlines = append(f.deadlines, ok)
	f.inFlight++
	if f.inFlight > f.maxFlight {
		f.maxFlight = f.inFlight
	}
	block := f.block
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inFlight--
		f.mu.Unlock()
	}()
	if block {
		<-ctx.Done()
		return client.AuditPage{}, ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.errNext; err != nil {
		f.errNext = nil
		return client.AuditPage{}, err
	}
	start := 0
	if opts.After != "" {
		ep, n, _ := strings.Cut(opts.After, ".")
		if ep != strconv.Itoa(f.epoch) {
			return client.AuditPage{}, &client.Error{Kind: client.KindRejected, Op: "operator audit", Status: 409,
				Code: client.ErrorCodeAuditStreamReplaced, Message: "the audit trail was replaced or truncated since this cursor was issued",
				Remedy: "restart with no cursor"}
		}
		start, _ = strconv.Atoi(n)
	}
	limit := opts.Limit
	if limit == 0 {
		limit = client.AuditDefaultLimit
	}
	// As the bus does (internal/wal/auditstream.go): a page that reaches
	// the limit is "bound" even when nothing follows it.
	end := start + limit
	stop := client.AuditStopBound
	if end > len(f.entries) {
		end = len(f.entries)
		stop = client.AuditStopEnd
	} else if end == len(f.entries) && f.exactEnd {
		stop = client.AuditStopEnd
	}
	if f.stall != "" && opts.After == f.stall {
		return client.AuditPage{Stop: client.AuditStopBound, NextCursor: f.stall}, nil
	}
	p := client.AuditPage{
		Entries:    append([]client.AuditEntry(nil), f.entries[start:end]...),
		Stop:       stop,
		NextCursor: fmt.Sprintf("%d.%d", f.epoch, end),
	}
	for i := start; i < end; i++ {
		p.Gaps += f.gapsAt[i]
	}
	if stop == client.AuditStopEnd && f.tail != nil {
		t := *f.tail
		p.Stop, p.Tail = f.tailStop, &t
	}
	return p, nil
}

// add appends n entries to the trail.
func (f *fakeTrail) add(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := 0; i < n; i++ {
		k := len(f.entries) + 1
		e := client.AuditEntry{
			MessageID:     fmt.Sprintf("msg-%04d", k),
			Seq:           uint64(k),
			Sender:        "bus-x.alice-1",
			Recipients:    []string{"bus-x.bob-2"},
			BusPath:       []string{"bus-x"},
			SentAt:        time.Date(2026, 10, 10, 12, 0, k%60, 0, time.UTC),
			Size:          int64(100 + k),
			ContentSHA256: strings.Repeat("ab", 32),
			Index:         uint64(k),
			PrepareIndex:  uint64(1000 + k),
		}
		if k%3 == 0 {
			e.Broadcast, e.Recipients = true, nil
		}
		f.entries = append(f.entries, e)
	}
}

func (f *fakeTrail) set(fn func(f *fakeTrail)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeTrail) log() []client.AuditOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]client.AuditOptions(nil), f.calls...)
}

func (f *fakeTrail) count() int { return len(f.log()) }

func auditPaneOf(m model) *opAuditState { return m.op.auditPane() }

// auditHarness is operatorHarness with the audit action wired to f, a page
// size of pageSize, the refresh interval set to interval, and the connection
// checked.
func auditHarness(t *testing.T, f *fakeTrail, pageSize int, interval time.Duration) *harness {
	t.Helper()
	h := operatorHarness(t, &fakeOpConn{me: client.OperatorWhoAmI{OperatorID: "op:bus-x.alice-1", ExpiresAt: time.Now().Add(time.Hour)}}, nil)
	st := h.m.op.auditPane()
	if f != nil {
		st.fetch = f.audit
	}
	st.pageSize, st.interval = pageSize, interval
	h.m.p.width, h.m.p.height = 220, 60
	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil })
	return h
}

// idle waits until the pane has no call outstanding and has read the page it
// shows (or failed).
func idle(h *harness, what string) {
	h.t.Helper()
	h.until(what, func(m model) bool {
		st := auditPaneOf(m)
		return !st.loading && (st.err != "" || (st.page != nil && st.pageAt == st.cur))
	})
}

func openAudit(h *harness) {
	h.t.Helper()
	h.key(runeKey(opAuditKey))
	idle(h, "the audit pane's first read")
}

// drainFor applies whatever messages arrive for d.
func drainFor(h *harness, d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		select {
		case msg := <-h.msgs:
			h.apply(msg)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func auditLineWith(t *testing.T, m model, sub string) auditLine {
	t.Helper()
	for _, l := range auditPaneOf(m).headLines(&m.op) {
		if strings.Contains(l.text, sub) {
			return l
		}
	}
	t.Fatalf("no line contains %q; view:\n%s", sub, m.View())
	return auditLine{}
}

func TestTUIOperatorAuditPane(t *testing.T) {
	t.Run("registered on a free key, offered in the home legend", func(t *testing.T) {
		p, ok := paneForKey(opAuditKey)
		if !ok {
			t.Fatalf("no pane is registered on %q", opAuditKey)
		}
		for _, k := range append(append([]string(nil), opReservedKeys...), "m", "i", "c", "x", "s", "6") {
			if p.key == k {
				t.Fatalf("the audit pane claims %q, which the home screen or another pane binds", k)
			}
		}
		h := auditHarness(t, &fakeTrail{}, 10, time.Hour)
		if v := h.m.View(); !strings.Contains(v, "a audit trail") {
			t.Fatalf("the home legend does not offer the audit pane:\n%s", v)
		}
	})

	t.Run("opens at the newest page and shows each entry's metadata", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(25)
		h := auditHarness(t, f, 10, time.Hour)
		openAudit(h)
		// 0-10 bound, 10-20 bound, 20-25 end: three calls, in order, one
		// cursor each.
		got := f.log()
		want := []string{"", "0.10", "0.20"}
		if len(got) != len(want) {
			t.Fatalf("opening made calls %+v, want afters %q", got, want)
		}
		for i, c := range got {
			if c.After != want[i] || c.Limit != 10 {
				t.Errorf("call %d: %+v, want after %q limit 10", i, c, want[i])
			}
		}
		st := auditPaneOf(h.m)
		if st.cur != 2 || len(st.page.Entries) != 5 || st.sel != 4 {
			t.Fatalf("on page %d with %d entries, selection %d; want the newest page, 5 entries, the newest selected", st.cur, len(st.page.Entries), st.sel)
		}
		v := h.m.View()
		for _, w := range []string{
			"audit trail of https://127.0.0.1:1 · page 3 of 3",
			"Metadata only",
			"stop: end",
			"following new entries every 1h0m0s",
			// the list: time, seq, sender, recipients or broadcast, size, id
			"2026-10-10 12:00:25Z  #25  bus-x.alice-1 -> bus-x.bob-2  125B  msg-0025",
			"#24  bus-x.alice-1 -> broadcast  124B  msg-0024",
			// the selected entry in full
			"message id   msg-0025",
			"seq          25   (trail index 25, WAL prepare index 1025)",
			"bus path     bus-x",
			"size         125 bytes",
			"signed hash  " + strings.Repeat("ab", 32),
		} {
			if !strings.Contains(v, w) {
				t.Errorf("view lacks %q:\n%s", w, v)
			}
		}
		if strings.Contains(v, "msg-0020") {
			t.Errorf("an entry of an older page is on the newest page:\n%s", v)
		}
	})

	t.Run("pages back and forward with the cursors it read", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(25)
		h := auditHarness(t, f, 10, time.Hour)
		openAudit(h)
		h.press(tea.KeyPgUp)
		idle(h, "page 2")
		h.press(tea.KeyPgUp)
		idle(h, "page 1")
		h.press(tea.KeyPgUp) // already the first page: nothing
		calls := f.log()
		if a := calls[len(calls)-2:]; a[0].After != "0.10" || a[1].After != "" || len(calls) != 5 {
			t.Fatalf("paging back read %+v, want the cursors 0.10 then the start", calls)
		}
		v := h.m.View()
		if !strings.Contains(v, "page 1 of 3") || !strings.Contains(v, "msg-0001") || strings.Contains(v, "msg-0011") {
			t.Fatalf("page 1 is not on screen:\n%s", v)
		}
		if !strings.Contains(v, "stop: bound") {
			t.Errorf("a full page does not say so:\n%s", v)
		}
		if st := auditPaneOf(h.m); st.sel != 0 {
			t.Errorf("paging back selected entry %d, want the first", st.sel)
		}
		h.key(runeKey("j"))
		h.key(runeKey("j"))
		if !strings.Contains(h.m.View(), "message id   msg-0003") {
			t.Fatalf("down did not move the selection:\n%s", h.m.View())
		}
		h.press(tea.KeyPgDown)
		idle(h, "page 2")
		if c := f.log(); c[len(c)-1].After != "0.10" {
			t.Fatalf("paging forward read from %q, want 0.10", c[len(c)-1].After)
		}
		h.press(tea.KeyEnd)
		idle(h, "the newest page")
		if v := h.m.View(); !strings.Contains(v, "page 3 of 3") || !strings.Contains(v, "message id   msg-0025") {
			t.Fatalf("End did not return to the newest entry:\n%s", v)
		}
	})

	t.Run("follows new entries while visible, and onto the next page", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(8)
		h := auditHarness(t, f, 10, 20*time.Millisecond)
		openAudit(h)
		f.add(1)
		h.until("entry 9 on screen", func(m model) bool { return strings.Contains(m.View(), "message id   msg-0009") })
		f.add(5) // page 1 fills; 14 is on page 2
		h.until("entry 14 on page 2", func(m model) bool {
			st := auditPaneOf(m)
			return st.cur == 1 && strings.Contains(m.View(), "message id   msg-0014")
		})
		for i, ok := range f.deadlines {
			if !ok {
				t.Fatalf("call %d had no deadline", i)
			}
		}
	})

	t.Run("a trail of exactly whole pages shows its last full page, not an empty one", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(20)
		h := auditHarness(t, f, 10, 20*time.Millisecond)
		openAudit(h)
		h.until("settled on the full page", func(m model) bool {
			st := auditPaneOf(m)
			return !st.loading && st.cur == 1 && len(st.marks) == 2
		})
		v := h.m.View()
		if strings.Contains(v, "no entries on this page") || !strings.Contains(v, "page 2 of 2") || !strings.Contains(v, "message id   msg-0020") {
			t.Fatalf("the newest full page is not what is shown:\n%s", v)
		}
		f.add(1)
		h.until("entry 21 on page 3 by following", func(m model) bool {
			st := auditPaneOf(m)
			return st.cur == 2 && strings.Contains(m.View(), "message id   msg-0021")
		})
	})

	t.Run("a full page that does not move forward is not followed", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(15)
		f.stall = "0.10"
		h := auditHarness(t, f, 10, time.Hour)
		openAudit(h)
		drainFor(h, 100*time.Millisecond)
		if got := f.count(); got != 2 {
			t.Fatalf("%d calls; a stalled full page was followed (want 2: the start, then the stalled page once)", got)
		}
		if l := auditLineWith(t, h.m, "did not move forward"); !l.warn {
			t.Fatalf("the stall is not highlighted: %q", l.text)
		}
	})

	t.Run("an older page is not polled", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(15)
		h := auditHarness(t, f, 10, 20*time.Millisecond)
		openAudit(h)
		h.press(tea.KeyPgUp)
		idle(h, "page 1")
		n := f.count()
		drainFor(h, 150*time.Millisecond)
		if got := f.count(); got != n {
			t.Fatalf("%d calls while an older page was shown, want none", got-n)
		}
	})

	t.Run("closed: no calls", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(3)
		h := auditHarness(t, f, 10, 20*time.Millisecond)
		openAudit(h)
		h.until("a follow call", func(m model) bool { return f.count() >= 2 })
		h.press(tea.KeyEsc)
		drainFor(h, 60*time.Millisecond) // a call already out may land
		n := f.count()
		drainFor(h, 150*time.Millisecond)
		if got := f.count(); got != n {
			t.Fatalf("%d calls after the pane closed, want none", got-n)
		}
	})

	t.Run("hidden behind another tab: no calls; returning resumes", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(3)
		h := auditHarness(t, f, 10, 20*time.Millisecond)
		openAudit(h)
		h.m.op.active = false // what switching tabs does, with the pane still open
		drainFor(h, 60*time.Millisecond)
		n := f.count()
		drainFor(h, 150*time.Millisecond)
		if got := f.count(); got != n {
			t.Fatalf("%d calls while hidden, want none", got-n)
		}
		h.m.op.active = true
		h.until("following resumes", func(m model) bool { return f.count() > n })
	})

	t.Run("one call in flight, each under a timeout", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(3)
		f.set(func(f *fakeTrail) { f.block = true })
		h := auditHarness(t, f, 10, 5*time.Millisecond)
		auditPaneOf(h.m).timeout = 80 * time.Millisecond
		h.key(runeKey(opAuditKey))
		h.key(runeKey("r"))
		h.press(tea.KeyEnd)
		idle(h, "the timed-out call")
		f.mu.Lock()
		maxFlight := f.maxFlight
		f.mu.Unlock()
		if maxFlight != 1 {
			t.Fatalf("%d calls were in flight at once, want 1", maxFlight)
		}
		if l := auditLineWith(t, h.m, "audit read failed"); !l.warn {
			t.Fatalf("the failure is not highlighted: %q", l.text)
		}
	})

	t.Run("a torn tail is shown, and its alarm highlighted", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(2)
		f.tailStop = client.AuditStopTornTail
		f.tail = &client.AuditTail{Offset: 4096, Reason: "short frame"}
		h := auditHarness(t, f, 10, time.Hour)
		openAudit(h)
		l := auditLineWith(t, h.m, "stop: torn-tail")
		if !strings.Contains(l.text, "offset 4096") || !strings.Contains(l.text, "short frame") || !strings.Contains(l.text, "append in flight") {
			t.Fatalf("torn tail line %q", l.text)
		}
		if strings.Contains(h.m.View(), "ALARM") {
			t.Fatalf("an alarm was drawn before the bus raised one:\n%s", h.m.View())
		}
		f.set(func(f *fakeTrail) {
			f.tail = &client.AuditTail{Offset: 4096, Reason: "short frame", Alarm: true, PersistedSeconds: 42,
				FirstSeen: time.Date(2026, 10, 10, 11, 59, 0, 0, time.UTC)}
		})
		h.key(runeKey("r"))
		idle(h, "the re-read")
		a := auditLineWith(t, h.m, "ALARM")
		if !a.warn {
			t.Fatalf("the alarm is not highlighted: %q", a.text)
		}
		for _, w := range []string{"offset 4096", "persisted 42s", "since 2026-10-10 11:59:00Z", "damage or a stuck writer"} {
			if !strings.Contains(a.text, w) {
				t.Errorf("alarm line %q lacks %q", a.text, w)
			}
		}
	})

	t.Run("a damaged record is highlighted and never skipped", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(2)
		f.tailStop = client.AuditStopDamaged
		f.tail = &client.AuditTail{Offset: 777, Reason: "mac mismatch", FrameIntact: true, SkipCursor: "0.skip"}
		h := auditHarness(t, f, 10, 20*time.Millisecond)
		openAudit(h)
		h.until("a few re-reads", func(m model) bool { return f.count() >= 4 })
		for _, c := range f.log() {
			if c.After == "0.skip" {
				t.Fatalf("the pane read past the damaged record with its skip cursor")
			}
		}
		l := auditLineWith(t, h.m, "DAMAGED")
		if !l.warn || !strings.Contains(l.text, "offset 777") || !strings.Contains(l.text, "mac mismatch") {
			t.Fatalf("damaged line %+v", l)
		}
		if s := auditLineWith(t, h.m, "does not skip it"); !strings.Contains(s.text, "agent-bus operator audit -after 0.skip") {
			t.Fatalf("skip hint %q", s.text)
		}
	})

	t.Run("gaps are shown as losses, per page and in total", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(25)
		f.gapsAt = map[int]int{3: 2, 22: 1}
		h := auditHarness(t, f, 10, time.Hour)
		openAudit(h)
		total := auditLineWith(t, h.m, "over the pages read")
		if !total.warn || !strings.Contains(total.text, "LOSS: 3 audit record(s)") || !strings.Contains(total.text, "discarded") {
			t.Fatalf("total loss line %+v", total)
		}
		page := auditLineWith(t, h.m, "on this page")
		if !page.warn || !strings.Contains(page.text, "LOSS: 1 record(s)") {
			t.Fatalf("page loss line %+v", page)
		}
	})

	t.Run("marks dropped past the cap: totals kept, cur clamped, a dropped page's own pointer is invalidated not relabelled", func(t *testing.T) {
		f := &fakeTrail{}
		h := auditHarness(t, f, 10, time.Hour)
		st := auditPaneOf(h.m)

		const extra = 7
		st.marks = make([]opAuditMark, opAuditMaxMarks+extra)
		for i := range st.marks {
			st.marks[i] = opAuditMark{cursor: fmt.Sprintf("0.%d", i), gaps: 1, read: true}
		}
		// The operator is viewing the oldest reachable page (0): loaded, on
		// screen, right before it is the one dropped.
		st.cur, st.pageAt = 0, 0
		st.page = &client.AuditPage{Entries: []client.AuditEntry{{MessageID: "page-0-entry"}}}

		st.dropOldMarks()

		if len(st.marks) != opAuditMaxMarks {
			t.Fatalf("marks kept %d, want %d", len(st.marks), opAuditMaxMarks)
		}
		if st.droppedPages != extra {
			t.Fatalf("droppedPages = %d, want %d", st.droppedPages, extra)
		}
		if st.droppedGaps != extra {
			t.Fatalf("droppedGaps = %d, want %d (one from each of the %d dropped marks)", st.droppedGaps, extra, extra)
		}
		if st.cur != 0 {
			t.Fatalf("cur = %d, want 0 (clamped, not negative)", st.cur)
		}
		if st.marks[0].cursor != fmt.Sprintf("0.%d", extra) {
			t.Fatalf("the surviving marks are not the newest %d: first kept is %q", opAuditMaxMarks, st.marks[0].cursor)
		}
		// The page that was on screen was itself among the dropped marks:
		// pageAt must not coincide with the new cur, or the pane would show
		// that stale content mislabelled as the (different) page now at
		// index 0.
		if st.pageAt == st.cur {
			t.Fatalf("pageAt (%d) == cur (%d) after its own mark was dropped: the pane would show the dropped page's content as the new page 1", st.pageAt, st.cur)
		}
		var lines []string
		for _, l := range st.headLines(&h.m.op) {
			lines = append(lines, l.text)
		}
		v := strings.Join(lines, "\n")
		if strings.Contains(v, "page-0-entry") {
			t.Fatalf("the dropped page's stale content is still shown:\n%s", v)
		}
		if !strings.Contains(v, "not read yet") {
			t.Fatalf("the pane does not fall back to \"not read yet\" once its own page's mark is dropped:\n%s", v)
		}
	})

	t.Run("a call dispatched before a drop still lands on the right page afterward (re-indexed by droppedPages)", func(t *testing.T) {
		f := &fakeTrail{}
		h := auditHarness(t, f, 10, time.Hour)
		st := auditPaneOf(h.m)

		// Marks as they stood when the call for page 7 (cursor "0.7") was
		// dispatched: 10 pages, 0..9.
		for i := 0; i < 10; i++ {
			st.marks = append(st.marks, opAuditMark{cursor: fmt.Sprintf("0.%d", i)})
		}
		st.cur = 7
		callMark, callDropped, callAfter := st.cur, st.droppedPages, st.marks[st.cur].cursor

		// While the call is in flight, 3 older pages are dropped: marks
		// shift left by 3, as dropOldMarks does for cur too. Simulated
		// directly here rather than growing marks to opAuditMaxMarks, which
		// the subtest above already exercises for the drop mechanics
		// themselves; this subtest is only about the re-index arithmetic in
		// done().
		st.marks = append([]opAuditMark(nil), st.marks[3:]...)
		st.droppedPages = 3
		st.cur -= 3
		st.pageAt = st.cur

		res := client.AuditPage{Stop: client.AuditStopEnd, Entries: []client.AuditEntry{{MessageID: "landed"}}}
		st.done(&h.m.op, opAuditMsg{mark: callMark, dropped: callDropped, after: callAfter, res: res})

		if st.page == nil || st.pageAt != 4 || len(st.page.Entries) != 1 || st.page.Entries[0].MessageID != "landed" {
			t.Fatalf("the result for page 7 (now index 4 after the drop) was not applied there: pageAt=%d page=%+v", st.pageAt, st.page)
		}
		if !st.marks[4].read || st.marks[4].cursor != "0.7" {
			t.Fatalf("mark 4 (originally page 7) was not recorded read: %+v", st.marks[4])
		}
	})

	t.Run("a result for a page the operator has navigated away from updates its mark but leaves the screen alone", func(t *testing.T) {
		f := &fakeTrail{}
		h := auditHarness(t, f, 10, time.Hour)
		st := auditPaneOf(h.m)

		st.marks = []opAuditMark{{cursor: ""}, {cursor: "0.10"}, {cursor: "0.20"}}
		st.cur, st.pageAt = 2, 2
		st.page = &client.AuditPage{Stop: client.AuditStopEnd, Entries: []client.AuditEntry{{MessageID: "on-screen"}}}

		// A call dispatched earlier for page 1 (cursor "0.10") returns only
		// after the operator has moved on to page 2.
		res := client.AuditPage{Stop: client.AuditStopBound, NextCursor: "0.20", Gaps: 3, Entries: []client.AuditEntry{{MessageID: "stale-page-1"}}}
		st.done(&h.m.op, opAuditMsg{mark: 1, dropped: 0, after: "0.10", res: res})

		if st.page == nil || st.pageAt != 2 || st.page.Entries[0].MessageID != "on-screen" {
			t.Fatalf("a result for a page no longer on screen overwrote what is shown: pageAt=%d page=%+v", st.pageAt, st.page)
		}
		if !st.marks[1].read || st.marks[1].gaps != 3 {
			t.Fatalf("the stale page's gaps/read were not recorded on its own mark: %+v", st.marks[1])
		}
		if len(st.marks) != 3 {
			t.Fatalf("marks length changed to %d, want 3 (next_cursor matched the already-known mark 2)", len(st.marks))
		}
	})

	t.Run("a replaced trail restarts from its start and says so", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(15)
		h := auditHarness(t, f, 10, time.Hour)
		openAudit(h)
		f.set(func(f *fakeTrail) { f.epoch = 1; f.entries = nil })
		f.add(4)
		h.key(runeKey("r"))
		h.until("the restart", func(m model) bool {
			st := auditPaneOf(m)
			return st.restarts == 1 && !st.loading && st.page != nil && len(st.page.Entries) == 4
		})
		c := f.log()
		if c[len(c)-2].After != "0.10" || c[len(c)-1].After != "" {
			t.Fatalf("restart calls %+v, want the stale cursor then the start", c[len(c)-2:])
		}
		l := auditLineWith(t, h.m, "TRAIL REPLACED")
		if !l.warn || !strings.Contains(l.text, "restarted from the start of the new trail") {
			t.Fatalf("replaced line %+v", l)
		}
		if v := h.m.View(); !strings.Contains(v, "page 1 of 1") {
			t.Fatalf("the old pages are still offered:\n%s", v)
		}
	})

	t.Run("a failure keeps the last page, labelled", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(3)
		h := auditHarness(t, f, 10, time.Hour)
		openAudit(h)
		f.set(func(f *fakeTrail) {
			f.errNext = &client.Error{Kind: client.KindServer, Op: "operator audit", Status: 503, Message: "the bus is busy", Remedy: "retry shortly"}
		})
		h.key(runeKey("r"))
		idle(h, "the failed re-read")
		v := h.m.View()
		for _, w := range []string{"audit read failed", "the bus is busy", "remedy: retry shortly", "LAST GOOD PAGE", "msg-0003"} {
			if !strings.Contains(v, w) {
				t.Errorf("view lacks %q:\n%s", w, v)
			}
		}
	})

	t.Run("every bus string is terminal-safe", func(t *testing.T) {
		const esc = "\x1b]0;pwned\x07"
		f := &fakeTrail{}
		f.add(1)
		f.set(func(f *fakeTrail) {
			e := &f.entries[0]
			e.MessageID, e.Sender = "msg"+esc, "bus-x.e"+esc
			e.Recipients, e.BusPath, e.ContentSHA256 = []string{"bus-x.r" + esc}, []string{"bus" + esc}, "h"+esc
		})
		f.tailStop = client.AuditStopDamaged
		f.tail = &client.AuditTail{Offset: 1, Reason: "why" + esc, FrameIntact: true, SkipCursor: "s" + esc}
		h := auditHarness(t, f, 10, time.Hour)
		openAudit(h)
		if v := h.m.View(); strings.Contains(v, "\x1b]") || strings.Contains(v, "\x07") {
			t.Fatalf("a control sequence from the bus reached the screen: %q", v)
		}
	})

	t.Run("Esc closes the pane and q still quits", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(1)
		h := auditHarness(t, f, 10, time.Hour)
		openAudit(h)
		h.press(tea.KeyEsc)
		if auditPaneOf(h.m).shown || !strings.Contains(h.m.View(), "a audit trail") {
			t.Fatalf("Esc did not return to the home screen:\n%s", h.m.View())
		}
		h.key(runeKey(opAuditKey))
		idle(h, "the re-open")
		if _, handled := auditPaneOf(h.m).key(&h.m.op, runeKey("q")); handled {
			t.Fatal("the pane swallowed q")
		}
	})

	t.Run("a short terminal keeps the warnings and the selection", func(t *testing.T) {
		f := &fakeTrail{}
		f.add(30)
		f.gapsAt = map[int]int{29: 1}
		h := auditHarness(t, f, 30, time.Hour)
		h.m.p.height = 30
		openAudit(h)
		v := h.m.View()
		if !strings.Contains(v, "LOSS") || !strings.Contains(v, "> 2026-10-10 12:00:30Z  #30") {
			t.Fatalf("a short terminal lost the loss warning or the selected entry:\n%s", v)
		}
		if got := len(strings.Split(v, "\n")); got > 30 {
			t.Fatalf("view is %d lines on a 30-line terminal", got)
		}
	})
}
