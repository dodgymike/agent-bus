package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// inboxLog is a fake message history behind GET /v1/messages. Its cursor is
// "p-<n>", the count of log entries before the position. The token is opaque to
// the client; only this stub interprets it.
type inboxLog struct {
	t *testing.T

	mu sync.Mutex

	// msgs is the history. gen, when set, replaces it: entry i is gen(i), and
	// the history never ends.
	msgs []Message
	gen  func(i int) Message

	// pageCap caps one page below the requested limit, as the bus's 1 MiB
	// batch budget does. 0 means no cap.
	pageCap int

	// stuck makes every read return no messages, More set and the cursor
	// unchanged: a bus that claims more but makes no progress.
	stuck bool

	// rejectAt adds one rejected entry to the page that contains this index.
	rejectAt int

	// afterFirstRead runs once, after the first read is answered.
	afterFirstRead func(l *inboxLog)
	reads          int

	// queries records each read's cursor and limit.
	queries []string
}

func newInboxLog(t *testing.T, n int) *inboxLog {
	l := &inboxLog{t: t, rejectAt: -1}
	for i := 1; i <= n; i++ {
		l.msgs = append(l.msgs, stubMessage(uint64(i), "bus-x.alice", fmt.Sprintf("message %d", i)))
	}
	return l
}

func (l *inboxLog) handler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case routeMessages:
	case routeWait:
		l.t.Errorf("inbox called %s; it must never park", routeWait)
		w.WriteHeader(http.StatusConflict)
		return
	default:
		l.t.Errorf("inbox called unexpected route %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	q := r.URL.Query()
	l.queries = append(l.queries, "cursor="+q.Get("cursor")+" limit="+q.Get("limit"))
	pos := 0
	if c := q.Get("cursor"); c != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(c, "p-"))
		if err != nil {
			l.t.Errorf("client sent a cursor this stub never issued: %q", c)
		}
		pos = n
	}
	limit := DefaultBatchLimit
	if s := q.Get("limit"); s != "" {
		limit, _ = strconv.Atoi(s)
	}
	if l.pageCap > 0 && limit > l.pageCap {
		limit = l.pageCap
	}

	var page []Message
	more := false
	if !l.stuck {
		for i := pos; i < pos+limit; i++ {
			if l.gen != nil {
				page = append(page, l.gen(i))
				continue
			}
			if i >= len(l.msgs) {
				break
			}
			page = append(page, l.msgs[i])
		}
		more = l.gen != nil || pos+len(page) < len(l.msgs)
	} else {
		more = true
	}
	cursor := q.Get("cursor")
	if len(page) > 0 {
		cursor = "p-" + strconv.Itoa(pos+len(page))
	}
	body := map[string]interface{}{
		"messages":  page,
		"cursor":    cursor,
		"more":      more,
		"timed_out": false,
	}
	if l.rejectAt >= pos && l.rejectAt < pos+len(page) {
		body["rejected"] = []RejectedMessage{{
			MessageID: "bus-x-999", Seq: 999, From: "bus-x.mallory",
			Reason: RejectedSignatureInvalid, Detail: "test rejection",
		}}
	}
	stubWriteJSON(w, http.StatusOK, body)

	l.reads++
	if l.reads == 1 && l.afterFirstRead != nil {
		l.afterFirstRead(l)
	}
}

func (l *inboxLog) queryLog() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.queries...)
}

const inboxAgent = "bus-x.agent-1"

func newInboxBus(t *testing.T, l *inboxLog) (*stubBus, *Client) {
	t.Helper()
	b := newStubBus(t, inboxAgent, l.handler)
	return b, b.client(t, nil)
}

func storedCursor(t *testing.T, c *Client) string {
	t.Helper()
	cur, err := c.Store().Cursor(inboxAgent, "bus-x")
	if err != nil {
		t.Fatalf("Cursor: %v", err)
	}
	return cur
}

func messageIDs(ms []Message) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		out = append(out, m.MessageID)
	}
	return out
}

func wantIDs(t *testing.T, what string, got []Message, want ...string) {
	t.Helper()
	g := strings.Join(messageIDs(got), ",")
	w := strings.Join(want, ",")
	if g != w {
		t.Fatalf("%s: got messages [%s], want [%s]", what, g, w)
	}
}

func TestInboxReadsWithoutParkingAndCommits(t *testing.T) {
	l := newInboxLog(t, 3)
	b, c := newInboxBus(t, l)

	res, err := c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	wantIDs(t, "first call", res.Messages, "bus-x-1", "bus-x-2", "bus-x-3")
	if res.Cursor != "p-3" || res.More || res.Unread != 0 || res.Peek {
		t.Fatalf("result = %+v; want cursor p-3, more false, unread 0, peek false", res)
	}
	if got := storedCursor(t, c); got != "p-3" {
		t.Fatalf("stored cursor = %q, want p-3", got)
	}

	res, err = c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("second Inbox: %v", err)
	}
	wantIDs(t, "second call", res.Messages)

	// Only the handshake and /v1/messages: no /v1/wait (asserted in the
	// handler) and no ack route of any kind.
	b.mu.Lock()
	reqs := append([]stubRequest(nil), b.requests...)
	b.mu.Unlock()
	for _, r := range reqs {
		if strings.HasPrefix(r.Path, "/v1/session/") || r.Path == routeMessages {
			continue
		}
		t.Errorf("inbox made a request to %s; it may only read /v1/messages (it never acks)", r.Path)
	}
}

func TestInboxAdmitKOfNLeavesRestUnread(t *testing.T) {
	l := newInboxLog(t, 5)
	_, c := newInboxBus(t, l)

	var delivered []Message
	res, err := c.Inbox(context.Background(), InboxOptions{
		Admit:   func(ms []Message) int { return 2 },
		Deliver: func(r InboxResult) error { delivered = r.Messages; return nil },
	})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	wantIDs(t, "admitted", res.Messages, "bus-x-1", "bus-x-2")
	wantIDs(t, "delivered", delivered, "bus-x-1", "bus-x-2")
	if res.Unread != 3 {
		t.Fatalf("Unread = %d, want 3", res.Unread)
	}
	if got := storedCursor(t, c); got != "p-2" {
		t.Fatalf("stored cursor = %q, want p-2 (the position after exactly 2 messages)", got)
	}
	// The cursor for 2 came from a re-read of 2 from the start, not from
	// parsing the batch cursor.
	q := l.queryLog()
	if len(q) != 2 || q[1] != "cursor= limit=2" {
		t.Fatalf("reads = %q; want the drain read then a re-read with limit=2 from the start", q)
	}

	res, err = c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("second Inbox: %v", err)
	}
	wantIDs(t, "next call", res.Messages, "bus-x-3", "bus-x-4", "bus-x-5")
	if res.Duplicates != 0 {
		t.Fatalf("Duplicates = %d, want 0", res.Duplicates)
	}
}

func TestInboxAdmitAcrossPages(t *testing.T) {
	l := newInboxLog(t, 5)
	l.pageCap = 2
	_, c := newInboxBus(t, l)

	res, err := c.Inbox(context.Background(), InboxOptions{
		Limit: 5,
		Admit: func(ms []Message) int {
			if len(ms) != 5 {
				t.Errorf("Admit saw %d messages, want all 5 across 3 pages", len(ms))
			}
			return 3
		},
	})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	wantIDs(t, "admitted", res.Messages, "bus-x-1", "bus-x-2", "bus-x-3")
	if got := storedCursor(t, c); got != "p-3" {
		t.Fatalf("stored cursor = %q, want p-3", got)
	}

	res, err = c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("second Inbox: %v", err)
	}
	wantIDs(t, "next call", res.Messages, "bus-x-4", "bus-x-5")
}

func TestInboxAdmitAtPageBoundaryUsesPageStart(t *testing.T) {
	l := newInboxLog(t, 4)
	l.pageCap = 2
	_, c := newInboxBus(t, l)

	if _, err := c.Inbox(context.Background(), InboxOptions{Limit: 4, Admit: func([]Message) int { return 2 }}); err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	// Message 3 starts page 2, so the commit is that page's start cursor and no
	// re-read is needed.
	if got := storedCursor(t, c); got != "p-2" {
		t.Fatalf("stored cursor = %q, want p-2", got)
	}
	if q := l.queryLog(); len(q) != 2 {
		t.Fatalf("reads = %q; want exactly the two drain reads", q)
	}
}

func TestInboxDeliverErrorRedelivers(t *testing.T) {
	l := newInboxLog(t, 3)
	_, c := newInboxBus(t, l)

	writeErr := errors.New("stdout closed")
	_, err := c.Inbox(context.Background(), InboxOptions{
		Deliver: func(InboxResult) error { return writeErr },
	})
	if !errors.Is(err, writeErr) {
		t.Fatalf("Inbox err = %v, want the Deliver error", err)
	}
	if got := storedCursor(t, c); got != "" {
		t.Fatalf("stored cursor = %q after a failed Deliver; it must not move", got)
	}
	if _, err := os.Stat(filepath.Join(c.Store().Dir(), inboxSeenFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("seen-set written after a failed Deliver (stat err %v)", err)
	}

	res, err := c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("second Inbox: %v", err)
	}
	wantIDs(t, "redelivery", res.Messages, "bus-x-1", "bus-x-2", "bus-x-3")
}

func TestInboxCommitFailureRedelivers(t *testing.T) {
	l := newInboxLog(t, 3)
	_, c := newInboxBus(t, l)

	// A directory where cursors.json should be: the atomic rename over it
	// fails, so SetCursor fails.
	blocker := c.Store().CursorPath()
	if err := os.Remove(blocker); err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("remove cursors.json: %v", err)
	}
	if err := os.Mkdir(blocker, 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	delivered := 0
	_, err := c.Inbox(context.Background(), InboxOptions{
		Deliver: func(r InboxResult) error { delivered = len(r.Messages); return nil },
	})
	if err == nil {
		t.Fatalf("Inbox succeeded although the cursor could not be written")
	}
	if delivered != 3 {
		t.Fatalf("Deliver saw %d messages, want 3", delivered)
	}
	if err := os.Remove(blocker); err != nil {
		t.Fatalf("remove blocker: %v", err)
	}

	res, err := c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("second Inbox: %v", err)
	}
	// Redelivered, and NOT suppressed as duplicates: the seen-set is written
	// only after a successful commit.
	wantIDs(t, "redelivery", res.Messages, "bus-x-1", "bus-x-2", "bus-x-3")
	if res.Duplicates != 0 {
		t.Fatalf("Duplicates = %d; a failed commit must not record the ids as seen", res.Duplicates)
	}
}

func TestInboxPeekMovesNothing(t *testing.T) {
	l := newInboxLog(t, 3)
	_, c := newInboxBus(t, l)

	for i := 0; i < 2; i++ {
		res, err := c.Inbox(context.Background(), InboxOptions{Peek: true, Admit: func([]Message) int { return 1 }})
		if err != nil {
			t.Fatalf("peek %d: %v", i, err)
		}
		wantIDs(t, "peek", res.Messages, "bus-x-1")
		if !res.Peek || res.Cursor != "" || res.Unread != 2 {
			t.Fatalf("peek result = %+v; want peek true, cursor unchanged, unread 2", res)
		}
	}
	if got := storedCursor(t, c); got != "" {
		t.Fatalf("stored cursor = %q after peek, want unchanged", got)
	}
	if _, err := os.Stat(filepath.Join(c.Store().Dir(), inboxSeenFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("peek wrote the seen-set (stat err %v)", err)
	}
	// A peek with Admit < n makes no commit re-read.
	for _, q := range l.queryLog() {
		if q != "cursor= limit=64" {
			t.Fatalf("peek made read %q; want only drain reads from the start", q)
		}
	}

	res, err := c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("Inbox after peek: %v", err)
	}
	wantIDs(t, "read after peek", res.Messages, "bus-x-1", "bus-x-2", "bus-x-3")
}

func TestInboxDrainTerminatesOnMore(t *testing.T) {
	t.Run("no progress", func(t *testing.T) {
		l := newInboxLog(t, 0)
		l.stuck = true
		_, c := newInboxBus(t, l)
		res, err := c.Inbox(context.Background(), InboxOptions{})
		if err != nil {
			t.Fatalf("Inbox: %v", err)
		}
		if len(res.Messages) != 0 || !res.More {
			t.Fatalf("result = %+v; want no messages and more true", res)
		}
		if n := len(l.queryLog()); n != 1 {
			t.Fatalf("made %d reads against a bus that made no progress; want 1", n)
		}
	})
	t.Run("endless history stops at limit", func(t *testing.T) {
		l := newInboxLog(t, 0)
		l.pageCap = 1
		l.gen = func(i int) Message {
			return stubMessage(uint64(i+1), "bus-x.alice", "endless "+strconv.Itoa(i))
		}
		_, c := newInboxBus(t, l)
		res, err := c.Inbox(context.Background(), InboxOptions{Limit: 10})
		if err != nil {
			t.Fatalf("Inbox: %v", err)
		}
		if len(res.Messages) != 10 || !res.More {
			t.Fatalf("got %d messages, more %v; want 10 and more true", len(res.Messages), res.More)
		}
		if n := len(l.queryLog()); n != 10 {
			t.Fatalf("made %d reads; want 10", n)
		}
	})
	t.Run("endless duplicates stop at the read cap", func(t *testing.T) {
		l := newInboxLog(t, 0)
		l.pageCap = 1
		same := stubMessage(1, "bus-x.alice", "same id every time")
		l.gen = func(int) Message { return same }
		_, c := newInboxBus(t, l)
		res, err := c.Inbox(context.Background(), InboxOptions{Limit: 10})
		if err != nil {
			t.Fatalf("Inbox: %v", err)
		}
		if len(res.Messages) != 1 || res.Duplicates != maxInboxReads-1 || !res.More {
			t.Fatalf("result: %d messages, %d duplicates, more %v; want 1, %d, true",
				len(res.Messages), res.Duplicates, res.More, maxInboxReads-1)
		}
		if n := len(l.queryLog()); n != maxInboxReads {
			t.Fatalf("made %d reads; want the cap of %d", n, maxInboxReads)
		}
	})
}

func TestInboxSeenSetSuppressesRedelivery(t *testing.T) {
	l := newInboxLog(t, 3)
	_, c := newInboxBus(t, l)

	if _, err := c.Inbox(context.Background(), InboxOptions{}); err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	// A concurrent writer with no compare-and-set moves the cursor backwards.
	if err := c.Store().ClearCursor(inboxAgent, "bus-x"); err != nil {
		t.Fatalf("ClearCursor: %v", err)
	}
	res, err := c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("second Inbox: %v", err)
	}
	wantIDs(t, "after the cursor moved back", res.Messages)
	if res.Duplicates != 3 {
		t.Fatalf("Duplicates = %d, want 3", res.Duplicates)
	}
	if got := storedCursor(t, c); got != "p-3" {
		t.Fatalf("stored cursor = %q; want p-3, past the suppressed duplicates", got)
	}
}

func TestInboxSeenSetFailsOpen(t *testing.T) {
	l := newInboxLog(t, 2)
	_, c := newInboxBus(t, l)
	path := filepath.Join(c.Store().Dir(), inboxSeenFileName)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	res, err := c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("Inbox with a damaged seen-set: %v", err)
	}
	wantIDs(t, "damaged seen-set", res.Messages, "bus-x-1", "bus-x-2")
	warned := false
	for _, w := range c.Store().Warnings() {
		if strings.Contains(w, inboxSeenFileName) {
			warned = true
		}
	}
	if !warned {
		t.Fatalf("no store warning names %s; a damaged file must be reported", inboxSeenFileName)
	}
}

func TestInboxSurfacesRejected(t *testing.T) {
	// Message 2 is from the same (pinned) sender with its signature stripped,
	// so Read rejects it (SIGN-9). The bus ALSO injects a "rejected" entry of
	// its own (rejectAt); that is not this client's verdict and must be
	// ignored, not passed through.
	l := newInboxLog(t, 3)
	l.msgs[1].Signature = ""
	l.rejectAt = 0
	_, c := newInboxBus(t, l)

	res, err := c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(res.Rejected) != 1 || res.Rejected[0].MessageID != "bus-x-2" || res.Rejected[0].Reason != RejectedNoSignature {
		t.Fatalf("Rejected = %+v; want exactly bus-x-2 rejected as %q, and the bus-injected bus-x-999 ignored", res.Rejected, RejectedNoSignature)
	}
	wantIDs(t, "delivered", res.Messages, "bus-x-1", "bus-x-3")
	if got := storedCursor(t, c); got != "p-3" {
		t.Fatalf("stored cursor = %q, want p-3: the cursor moves past a rejected message", got)
	}
}

// TestInboxCommitCountsRejectedInBusPosition: when the caller admits fewer
// messages than were read, the commit re-read's limit counts messages as the
// BUS sent them, including one Read rejected. With [A, rejected, B] and one
// admitted, the commit lands after the rejected message (p-2), not before it.
func TestInboxCommitCountsRejectedInBusPosition(t *testing.T) {
	l := newInboxLog(t, 3)
	l.msgs[1].Signature = ""
	_, c := newInboxBus(t, l)

	res, err := c.Inbox(context.Background(), InboxOptions{Admit: func([]Message) int { return 1 }})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	wantIDs(t, "admitted", res.Messages, "bus-x-1")
	if got := storedCursor(t, c); got != "p-2" {
		t.Fatalf("stored cursor = %q, want p-2 (after the rejected bus-x-2, before the unadmitted bus-x-3)", got)
	}
}

func TestInboxCommitReReadMismatchFallsBack(t *testing.T) {
	l := newInboxLog(t, 4)
	// After the drain read, the head of the history disappears (retention), so
	// the commit re-read returns different messages.
	l.afterFirstRead = func(l *inboxLog) { l.msgs = l.msgs[1:] }
	_, c := newInboxBus(t, l)

	res, err := c.Inbox(context.Background(), InboxOptions{Admit: func([]Message) int { return 2 }})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	wantIDs(t, "admitted", res.Messages, "bus-x-1", "bus-x-2")
	if res.Cursor != "" {
		t.Fatalf("result cursor = %q; a mismatched re-read must fall back to the page start", res.Cursor)
	}
	if got := storedCursor(t, c); got != "" {
		t.Fatalf("stored cursor = %q; want unchanged", got)
	}
}

func TestInboxLimitValidation(t *testing.T) {
	for _, limit := range []int{-1, MaxInboxLimit + 1} {
		l := newInboxLog(t, 1)
		_, c := newInboxBus(t, l)
		_, err := c.Inbox(context.Background(), InboxOptions{Limit: limit})
		if KindOf(err) != KindUsage {
			t.Fatalf("limit %d: err = %v, want a usage error", limit, err)
		}
		if n := len(l.queryLog()); n != 0 {
			t.Fatalf("limit %d: made %d reads before refusing", limit, n)
		}
	}
}
