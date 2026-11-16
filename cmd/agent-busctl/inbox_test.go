package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

const stubRouteMessages = "/v1/messages"

// inboxStub is a fake history behind GET /v1/messages, and a /v1/wait that
// models the bus's one-poll-per-agent slot: the first poll parks until its
// request ends, and a second concurrent poll is refused 409, as the real hub
// does. Cursors are "p-<n>", opaque to the client.
type inboxStub struct {
	t *testing.T

	mu       sync.Mutex
	msgs     []client.Message
	rejected bool
	parked   bool
	parkedCh chan struct{}
}

func newInboxStub(t *testing.T, bodies ...string) *inboxStub {
	s := &inboxStub{t: t, parkedCh: make(chan struct{}, 1)}
	for i, b := range bodies {
		s.msgs = append(s.msgs, stubMessage(uint64(i+1), "bus-x.alice-1", "bus-x.agent-1", b))
	}
	return s
}

func (s *inboxStub) handler(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case stubRouteWait:
		s.mu.Lock()
		if s.parked {
			s.mu.Unlock()
			stubWriteJSON(w, http.StatusConflict, map[string]string{"error": "poll_active", "message": "a poll is already active for this agent"})
			return
		}
		s.parked = true
		s.mu.Unlock()
		select {
		case s.parkedCh <- struct{}{}:
		default:
		}
		<-r.Context().Done()
		s.mu.Lock()
		s.parked = false
		s.mu.Unlock()
		return
	case stubRouteMessages:
	default:
		s.t.Errorf("unexpected route %s", r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	q := r.URL.Query()
	pos := 0
	if c := q.Get("cursor"); c != "" {
		n, err := strconv.Atoi(strings.TrimPrefix(c, "p-"))
		if err != nil {
			s.t.Errorf("client sent a cursor this stub never issued: %q", c)
		}
		pos = n
	}
	limit := client.DefaultBatchLimit
	if l := q.Get("limit"); l != "" {
		limit, _ = strconv.Atoi(l)
	}
	end := pos + limit
	if end > len(s.msgs) {
		end = len(s.msgs)
	}
	page := []client.Message{}
	if pos < end {
		page = s.msgs[pos:end]
	}
	cursor := q.Get("cursor")
	if len(page) > 0 {
		cursor = "p-" + strconv.Itoa(end)
	}
	body := map[string]interface{}{
		"messages":  page,
		"cursor":    cursor,
		"more":      end < len(s.msgs),
		"timed_out": false,
	}
	if s.rejected && pos == 0 {
		// An UNSIGNED message from mallory, whose key the test pinned
		// (pinStubSender): the CLI's read path rejects it (SIGN-9). A
		// "rejected" field the bus itself sent would be ignored.
		bad := stubMessage(999, "bus-x.mallory-1", "bus-x.agent-1", "mallory's unsigned body")
		bad.Signature = ""
		body["messages"] = append(append([]client.Message{}, page...), bad)
		if len(page) == 0 {
			body["cursor"] = "p-0"
		}
	}
	stubWriteJSON(w, http.StatusOK, body)
}

type inboxJSON struct {
	OK       bool `json:"ok"`
	Messages []struct {
		MessageID string `json:"message_id"`
		From      string `json:"from"`
		Text      string `json:"text"`
		Body      []byte `json:"body"`
	} `json:"messages"`
	Count      int                      `json:"count"`
	Rejected   []client.RejectedMessage `json:"rejected"`
	Duplicates int                      `json:"duplicates"`
	Unread     int                      `json:"unread"`
	More       bool                     `json:"more"`
	Cursor     string                   `json:"cursor"`
	Peek       bool                     `json:"peek"`
}

func decodeInbox(t *testing.T, res cliResult) inboxJSON {
	t.Helper()
	var doc inboxJSON
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("inbox --json stdout is not one JSON object: %v\nstdout: %s\nstderr: %s", err, res.Stdout, res.Stderr)
	}
	return doc
}

func inboxTexts(doc inboxJSON) string {
	var out []string
	for _, m := range doc.Messages {
		out = append(out, m.Text)
	}
	return strings.Join(out, ",")
}

func TestInboxIsRegistered(t *testing.T) {
	if _, ok := lookupCommand("inbox"); !ok {
		t.Fatalf("inbox is not in commands()")
	}
}

func TestInboxCLIJSONAndCursorAdvance(t *testing.T) {
	s := newInboxStub(t, "one", "two")
	b := newStubBus(t, "bus-x.agent-1", s.handler)

	res := b.run(t, "", false, false, "inbox", "--json")
	if res.Code != client.ExitOK {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	doc := decodeInbox(t, res)
	if !doc.OK || doc.Count != 2 || inboxTexts(doc) != "one,two" || doc.Peek || doc.Cursor != "p-2" {
		t.Fatalf("doc = %+v; want ok, 2 messages one,two, peek false, cursor p-2", doc)
	}
	if doc.Messages[0].MessageID != "bus-x-1" || doc.Messages[0].From != "bus-x.alice-1" {
		t.Fatalf("first message = %+v", doc.Messages[0])
	}
	if doc.Rejected == nil {
		t.Fatalf("rejected must be [] when empty, not absent")
	}
	if strings.Count(res.Stdout, "\n") != 1 {
		t.Fatalf("stdout must be exactly one JSON object:\n%s", res.Stdout)
	}

	// Moved: the second run has nothing and says so with exit 8.
	res = b.run(t, "", false, false, "inbox", "--json")
	if res.Code != client.ExitEmpty {
		t.Fatalf("second run exit %d, want %d (empty)\nstdout: %s", res.Code, client.ExitEmpty, res.Stdout)
	}
	if n := len(b.calls(stubRouteWait)); n != 0 {
		t.Fatalf("inbox made %d /v1/wait calls; it must never park", n)
	}
}

func TestInboxCLIEmptyReturnsImmediately(t *testing.T) {
	s := newInboxStub(t)
	b := newStubBus(t, "bus-x.agent-1", s.handler)

	start := time.Now()
	res := b.run(t, "", false, false, "inbox")
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("empty inbox took %s; it must not park", took)
	}
	if res.Code != client.ExitEmpty {
		t.Fatalf("exit %d, want %d\nstderr: %s", res.Code, client.ExitEmpty, res.Stderr)
	}
	if res.Stdout != "" {
		t.Fatalf("human empty inbox wrote to stdout: %q", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "no new messages") {
		t.Fatalf("stderr does not say the inbox is empty: %q", res.Stderr)
	}
}

func TestInboxCLIPeekMovesNothing(t *testing.T) {
	s := newInboxStub(t, "one", "two")
	b := newStubBus(t, "bus-x.agent-1", s.handler)

	for i := 0; i < 2; i++ {
		res := b.run(t, "", false, false, "inbox", "--json", "--peek")
		if res.Code != client.ExitOK {
			t.Fatalf("peek %d exit %d\nstdout: %s\nstderr: %s", i, res.Code, res.Stdout, res.Stderr)
		}
		doc := decodeInbox(t, res)
		if !doc.Peek || doc.Cursor != "" || inboxTexts(doc) != "one,two" {
			t.Fatalf("peek %d doc = %+v; want peek true, cursor unchanged, both messages", i, doc)
		}
	}
	res := b.run(t, "", false, false, "inbox", "--json")
	if doc := decodeInbox(t, res); inboxTexts(doc) != "one,two" || doc.Duplicates != 0 {
		t.Fatalf("read after peek = %+v; want both messages, no duplicates", doc)
	}
}

func TestInboxCLILimitBoundsOutput(t *testing.T) {
	s := newInboxStub(t, "a", "b", "c", "d", "e")
	b := newStubBus(t, "bus-x.agent-1", s.handler)

	res := b.run(t, "", false, false, "inbox", "--json", "--limit", "2")
	doc := decodeInbox(t, res)
	if inboxTexts(doc) != "a,b" || !doc.More {
		t.Fatalf("--limit 2 doc = %+v; want a,b and more true", doc)
	}
	res = b.run(t, "", false, false, "inbox", "--json", "--limit", "2")
	if doc := decodeInbox(t, res); inboxTexts(doc) != "c,d" {
		t.Fatalf("second --limit 2 = %q, want c,d", inboxTexts(doc))
	}
	res = b.run(t, "", false, false, "inbox", "--json")
	if doc := decodeInbox(t, res); inboxTexts(doc) != "e" || doc.More {
		t.Fatalf("final run = %+v; want e and more false", doc)
	}
}

func TestInboxCLIBadLimitExitsUsage(t *testing.T) {
	s := newInboxStub(t, "one")
	b := newStubBus(t, "bus-x.agent-1", s.handler)
	for _, v := range []string{"0", "-1", strconv.Itoa(client.MaxInboxLimit + 1), "x"} {
		res := b.run(t, "", false, false, "inbox", "--limit", v)
		if res.Code != client.ExitUsage {
			t.Fatalf("--limit %s: exit %d, want %d\nstderr: %s", v, res.Code, client.ExitUsage, res.Stderr)
		}
		// Exit 2 alone would also pass for an unknown command; the refusal
		// must be about the flag.
		if !strings.Contains(res.Stderr, "limit") || strings.Contains(res.Stderr, "unknown command") {
			t.Fatalf("--limit %s: exit 2 for the wrong reason:\n%s", v, res.Stderr)
		}
	}
	if n := len(b.calls(stubRouteMessages)); n != 0 {
		t.Fatalf("a bad --limit still made %d reads", n)
	}
}

// TestInboxCLIWorksWhileWatchParked: a `watch` holds the agent's one long-poll
// slot (a second /v1/wait would be refused 409). `inbox` uses /v1/messages and
// so is not affected.
func TestInboxCLIWorksWhileWatchParked(t *testing.T) {
	s := newInboxStub(t, "while parked")
	b := newStubBus(t, "bus-x.agent-1", s.handler)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan cliResult, 1)
	go func() { done <- b.runCtx(t, ctx, "", false, false, "watch", "--no-cursor") }()
	select {
	case <-s.parkedCh:
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatalf("watch never parked on /v1/wait")
	}

	res := b.run(t, "", false, false, "inbox", "--json")
	cancel()
	<-done
	if res.Code != client.ExitOK {
		t.Fatalf("inbox beside a parked watch: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	if doc := decodeInbox(t, res); inboxTexts(doc) != "while parked" {
		t.Fatalf("inbox beside a parked watch read %q", inboxTexts(doc))
	}
	if n := len(b.calls(stubRouteWait)); n != 1 {
		t.Fatalf("saw %d /v1/wait calls; want only the watch's one", n)
	}
}

func TestInboxCLIHumanOutputNeutralisesAndReportsRejected(t *testing.T) {
	s := newInboxStub(t, "hi\x1b[2Kforged")
	s.rejected = true
	b := newStubBus(t, "bus-x.agent-1", s.handler)
	pinStubSender(t, b.Dir, "bus-x.mallory-1")

	res := b.run(t, "", true, false, "inbox")
	if res.Code != client.ExitOK {
		t.Fatalf("exit %d\nstderr: %s", res.Code, res.Stderr)
	}
	if strings.Contains(res.Stdout, "\x1b") {
		t.Fatalf("human output carries a raw ESC: %q", res.Stdout)
	}
	for _, want := range []string{"bus-x.alice-1", "rejected bus-x-999 from bus-x.mallory-1", "1 message(s), 1 rejected on read"} {
		if !strings.Contains(res.Stdout, want) {
			t.Fatalf("human output lacks %q:\n%s", want, res.Stdout)
		}
	}
}

func TestInboxCLIRejectedOnlyIsNotEmpty(t *testing.T) {
	s := newInboxStub(t)
	s.rejected = true
	b := newStubBus(t, "bus-x.agent-1", s.handler)
	pinStubSender(t, b.Dir, "bus-x.mallory-1")

	res := b.run(t, "", false, false, "inbox", "--json")
	if res.Code != client.ExitOK {
		t.Fatalf("a batch of only rejections exited %d; it must not look like an empty inbox\nstdout: %s", res.Code, res.Stdout)
	}
	if doc := decodeInbox(t, res); len(doc.Rejected) != 1 || doc.Count != 0 {
		t.Fatalf("doc = %+v; want 1 rejected, 0 messages", doc)
	}
}

// failingWriter fails every write.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestInboxCLIWriteErrorRedelivers(t *testing.T) {
	s := newInboxStub(t, "one")
	b := newStubBus(t, "bus-x.agent-1", s.handler)

	var stderr bytes.Buffer
	// Human mode, so the failure is reported on stderr (under --json it would
	// go to the broken stdout) and the test can check WHY it failed.
	code := runWithTTY(context.Background(), b.args("inbox"), strings.NewReader(""), failingWriter{}, &stderr, emptyEnv, false, false)
	if code != client.ExitError {
		t.Fatalf("inbox exited %d with an unwritable stdout, want %d\nstderr: %s", code, client.ExitError, stderr.String())
	}
	if !strings.Contains(stderr.String(), "could not write the messages to stdout") {
		t.Fatalf("exit %d for the wrong reason:\n%s", code, stderr.String())
	}
	res := b.run(t, "", false, false, "inbox", "--json")
	if doc := decodeInbox(t, res); inboxTexts(doc) != "one" {
		t.Fatalf("after a failed write the next run read %q; the message must be printed again", inboxTexts(doc))
	}
}
