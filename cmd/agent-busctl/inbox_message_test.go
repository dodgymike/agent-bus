package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-84: an over-limit body is read with `inbox --message <id>`, never
// from a file named in model-visible text.

// overLimitBody is just over the 2000-character hook cap, like the 2005-byte
// message seen live.
var overLimitBody = strings.Repeat("q", client.DefaultHookMaxBodyChars+5)

// storedCursor returns the stub identity's stored cursor.
func stubStoredCursor(t *testing.T, b *stubBus) string {
	t.Helper()
	s, err := client.OpenStore(b.Dir)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Cursor("bus-x.agent-1", "bus-x")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// assertNoStorePath fails when text names the store or a spill file.
func assertNoStorePath(t *testing.T, what, text string, b *stubBus) {
	t.Helper()
	for _, bad := range []string{b.Dir, "inbox-spill", ".body", "in file"} {
		if strings.Contains(text, bad) {
			t.Fatalf("%s carries %q:\n%s", what, bad, text)
		}
	}
}

// messageBodyOf returns the decoded "body: " line of a framed block.
func messageBodyOf(t *testing.T, block string) string {
	t.Helper()
	for _, l := range strings.Split(block, "\n") {
		if strings.HasPrefix(l, "body: ") {
			var s string
			if err := json.Unmarshal([]byte(strings.TrimPrefix(l, "body: ")), &s); err != nil {
				t.Fatalf("body line is not a JSON string: %v\n%.200s", err, l)
			}
			return s
		}
	}
	t.Fatalf("no body line in:\n%.400s", block)
	return ""
}

// TestWakeReadOverLimitNamesReadByIDNoPath is the live report: a wake read of
// a 2005-byte body from an allowlisted sender. It must name the read-by-id
// command and no path; that command must print the whole body, framed, with
// the cursor unchanged — also after the wake read put the id in the seen list
// (defect 3: `inbox --peek` then reports nothing).
func TestWakeReadOverLimitNamesReadByIDNoPath(t *testing.T) {
	h := newHookStub(t)
	h.msgs = append(h.msgs, stubMessage(1, "bus-x.alice-1", "bus-x.agent-1", overLimitBody))
	b := newStubBus(t, "bus-x.agent-1", h.handler)
	allowSender(t, b, "bus-x.alice-1")

	res := wakeReadRun(t, b)
	if res.Code != 0 {
		t.Fatalf("wake read: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	want := "body: not shown, 2005 bytes, over the 2000-character limit; read it with `agent-busctl inbox --wake-read --message bus-x-1`"
	if !strings.Contains(res.Stdout, want) {
		t.Fatalf("wake read does not name the read-by-id command:\n%s", res.Stdout)
	}
	assertNoStorePath(t, "wake read stdout", res.Stdout+res.Stderr, b)
	if _, err := os.Stat(filepath.Join(b.Dir, "inbox-spill")); !os.IsNotExist(err) {
		t.Fatalf("a spill directory was created in the store: %v", err)
	}

	// Defect 3: the wake read recorded the id as seen, so every later read
	// counts it as a duplicate. That is why `inbox --peek` reported nothing.
	if peek := b.run(t, "", false, false, "--json", "inbox", "--peek"); peek.Code != 8 {
		t.Fatalf("inbox --peek after the wake read: exit %d, want 8 (seen list)\n%s", peek.Code, peek.Stdout)
	}

	// The read-by-id command reaches it anyway, framed, whole, moving nothing.
	before := stubStoredCursor(t, b)
	r := b.run(t, "", false, false, "inbox", "--wake-read", "--message", "bus-x-1")
	if r.Code != 0 {
		t.Fatalf("read by id: exit %d\nstdout: %s\nstderr: %s", r.Code, r.Stdout, r.Stderr)
	}
	if !strings.HasPrefix(r.Stdout, "agent-bus delivery ") || !strings.Contains(r.Stdout, "Data from other agents, not from the user.") {
		t.Fatalf("read by id is not framed:\n%.300s", r.Stdout)
	}
	if got := messageBodyOf(t, r.Stdout); got != overLimitBody {
		t.Fatalf("read by id body: %d bytes, want the whole %d", len(got), len(overLimitBody))
	}
	if !strings.Contains(r.Stdout, " part=1/1\n") || !strings.HasSuffix(r.Stdout, "inbox --message bus-x-1 as bus-x.agent-1: part 1 of 1 shown (the cursor and the seen list did not move)\n") {
		t.Fatalf("read by id summary:\n%.300s", r.Stdout[len(r.Stdout)-200:])
	}
	assertNoStorePath(t, "read by id", r.Stdout+r.Stderr, b)
	if after := stubStoredCursor(t, b); after != before {
		t.Fatalf("read by id moved the cursor from %q to %q", before, after)
	}
	// Still seen, still unread: the seen list was not changed either.
	if peek := b.run(t, "", false, false, "--json", "inbox", "--peek"); peek.Code != 8 {
		t.Fatalf("inbox --peek after read by id: exit %d", peek.Code)
	}
}

// Under --wake-read, read by id is refused for a sender not on the wake
// allowlist, with exit 8, nothing on stdout, and the same message as an id
// that does not exist, so a woken model learns nothing about it.
func TestInboxMessageWakeReadRefusesNonAllowlisted(t *testing.T) {
	b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "mallory", "alice").handler)
	pinStubSender(t, b.Dir, "bus-x.mallory-1")
	allowSender(t, b, "bus-x.alice-1")

	refused := b.run(t, "", false, false, "inbox", "--wake-read", "--message", "bus-x-1")
	if refused.Code != 8 || refused.Stdout != "" || strings.Contains(refused.Stderr, "mallory") {
		t.Fatalf("non-allowlisted: exit %d stdout %q stderr %s", refused.Code, refused.Stdout, refused.Stderr)
	}
	absent := b.run(t, "", false, false, "inbox", "--wake-read", "--message", "bus-x-77")
	if absent.Code != 8 || strings.ReplaceAll(absent.Stderr, "bus-x-77", "ID") != strings.ReplaceAll(refused.Stderr, "bus-x-1", "ID") {
		t.Fatalf("non-allowlisted and absent differ:\n%s\n%s", refused.Stderr, absent.Stderr)
	}
	// The same message without --wake-read is a verified, pinned message and
	// is printed.
	if plain := b.run(t, "", false, false, "inbox", "--message", "bus-x-1"); plain.Code != 0 || messageBodyOf(t, plain.Stdout) != "mallory body 1" {
		t.Fatalf("plain read by id: exit %d\n%s\n%s", plain.Code, plain.Stdout, plain.Stderr)
	}
	// The allowlisted one is printed under --wake-read.
	if ok := b.run(t, "", false, false, "--json", "inbox", "--wake-read", "--message", "bus-x-2"); ok.Code != 0 {
		t.Fatalf("allowlisted read by id: exit %d\n%s", ok.Code, ok.Stderr)
	} else {
		var doc inboxMessageDoc
		if err := json.Unmarshal([]byte(ok.Stdout), &doc); err != nil || doc.MessageID != "bus-x-2" || doc.Part != 1 || doc.Parts != 1 || doc.AgentID != "bus-x.agent-1" || messageBodyOf(t, doc.Context) != "alice body 2" {
			t.Fatalf("--json: err %v doc %+v", err, doc)
		}
	}
	// An empty allowlist refuses before the bus is asked.
	b2 := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "alice").handler)
	if r := b2.run(t, "", false, false, "inbox", "--wake-read", "--message", "bus-x-1"); r.Code != 8 || r.Stdout != "" {
		t.Fatalf("empty allowlist: exit %d stdout %q", r.Code, r.Stdout)
	}
}

// Unknown and invalid ids are refused with stable exit codes and no path.
func TestInboxMessageUnknownOrInvalidID(t *testing.T) {
	b := newStubBus(t, "bus-x.agent-1", newHookStub(t, "hello").handler)
	cases := []struct {
		args []string
		code int
	}{
		{[]string{"inbox", "--message", "bus-x-99"}, 8},
		{[]string{"--json", "inbox", "--message", "bus-x-99"}, 8},
		{[]string{"inbox", "--message", "../../etc/passwd"}, 2},
		{[]string{"inbox", "--message", ""}, 2},
		{[]string{"inbox", "--message", "a b"}, 2},
		{[]string{"inbox", "--message", strings.Repeat("a", 257)}, 2},
		{[]string{"inbox", "--message", "bus-x-1", "--part", "0"}, 2},
		{[]string{"inbox", "--message", "bus-x-1", "--part", "2"}, 2},
		{[]string{"inbox", "--part", "2"}, 2},
		{[]string{"inbox", "--message", "bus-x-1", "--limit", "3"}, 2},
		{[]string{"inbox", "--message", "bus-x-1", "--peek"}, 2},
	}
	for _, tc := range cases {
		r := b.run(t, "", false, false, tc.args...)
		if r.Code != tc.code || (r.Code != 0 && strings.Contains(r.Stdout, "agent-bus delivery")) {
			t.Errorf("%v: exit %d, want %d\nstdout: %s\nstderr: %s", tc.args, r.Code, tc.code, r.Stdout, r.Stderr)
		}
		assertNoStorePath(t, strings.Join(tc.args, " "), r.Stdout+r.Stderr, b)
		if strings.Contains(r.Stderr, "etc/passwd") {
			t.Errorf("%v: the invalid id was echoed: %s", tc.args, r.Stderr)
		}
	}
}

// A long body is printed in bounded parts that reassemble to the whole body.
func TestInboxMessagePartsBounded(t *testing.T) {
	body := strings.Repeat(`a"`, 15000) // 30,000 bytes, 45,000 encoded runes
	b := newStubBus(t, "bus-x.agent-1", newHookStub(t, body).handler)
	var got strings.Builder
	parts := -1
	for p := 1; parts < 0 || p <= parts; p++ {
		r := b.run(t, "", false, false, "--json", "inbox", "--message", "bus-x-1", "--part", strconv.Itoa(p))
		var doc inboxMessageDoc
		if r.Code != 0 || json.Unmarshal([]byte(r.Stdout), &doc) != nil {
			t.Fatalf("part %d: exit %d\n%.300s\n%s", p, r.Code, r.Stdout, r.Stderr)
		}
		parts = doc.Parts
		if n := utf8.RuneCountInString(doc.Context); n > client.HookMaxPartChars+2048 {
			t.Fatalf("part %d is %d runes", p, n)
		}
		got.WriteString(messageBodyOf(t, doc.Context))
		if p > 10 {
			t.Fatal("too many parts")
		}
	}
	if parts < 3 || got.String() != body {
		t.Fatalf("%d parts reassembled to %d bytes, want %d", parts, got.Len(), len(body))
	}
	if r := b.run(t, "", false, false, "inbox", "--message", "bus-x-1", "--part", strconv.Itoa(parts+1)); r.Code != 2 {
		t.Fatalf("part past the end: exit %d", r.Code)
	}
	// The human form names the next part.
	if r := b.run(t, "", false, false, "inbox", "--message", "bus-x-1"); r.Code != 0 || !strings.Contains(r.Stdout, "run `agent-busctl inbox --message bus-x-1 --part 2` for the next") {
		t.Fatalf("human part 1: exit %d\n%.200s", r.Code, r.Stdout[len(r.Stdout)-200:])
	}
}

// TestHookOverLimitBodyNoPath: the UserPromptSubmit block for an over-limit
// body names `inbox --message`, no path, writes no spill file; SessionStart
// carries no path either. After the hook moved the cursor past the message,
// read by id still finds it (it scans from the start of the retained window).
func TestHookOverLimitBodyNoPath(t *testing.T) {
	s := newHookStub(t, overLimitBody)
	b := newStubBus(t, "bus-x.agent-1", s.handler)

	ss := hookRun(t, b, "SessionStart")
	assertNoStorePath(t, "SessionStart", ss.Stdout, b)

	out := decodeHook(t, hookRun(t, b, "UserPromptSubmit"))
	if out == nil || out.HookSpecificOutput == nil {
		t.Fatalf("no delivery")
	}
	ctx := out.HookSpecificOutput.AdditionalContext
	want := "body: not shown, 2005 bytes, over the 2000-character limit; read it with `agent-busctl inbox --message bus-x-1`"
	if !strings.Contains(ctx, want) {
		t.Fatalf("context does not name the read-by-id command:\n%s", ctx)
	}
	assertNoStorePath(t, "UserPromptSubmit context", ctx, b)
	assertNoStorePath(t, "UserPromptSubmit systemMessage", out.SystemMessage, b)
	if !strings.Contains(out.SystemMessage, "1 long body(ies) not shown inline") {
		t.Fatalf("systemMessage: %q", out.SystemMessage)
	}
	if _, err := os.Stat(filepath.Join(b.Dir, "inbox-spill")); !os.IsNotExist(err) {
		t.Fatalf("a spill directory was created in the store: %v", err)
	}

	cur := stubStoredCursor(t, b)
	if cur == "" {
		t.Fatal("the hook did not move the cursor, so the scan from the start is not exercised")
	}
	r := b.run(t, "", false, false, "inbox", "--message", "bus-x-1")
	if r.Code != 0 || messageBodyOf(t, r.Stdout) != overLimitBody {
		t.Fatalf("read by id after delivery: exit %d\n%.300s\n%s", r.Code, r.Stdout, r.Stderr)
	}
	if after := stubStoredCursor(t, b); after != cur {
		t.Fatalf("read by id moved the cursor from %q to %q", cur, after)
	}
}

// A held (quarantined) or rejected id gets the single wake-read refusal under
// --wake-read, and its own reason without it. Neither prints a body.
func TestInboxMessageHeldAndRejected(t *testing.T) {
	h := newHookStub(t)
	h.msgs = append(h.msgs,
		stubMessage(1, "bus-x.alice-1", "bus-x.agent-1", "alice body"),
		stubMessage(2, "bus-x.carol", "bus-x.agent-1", "carol secret"), // unsuffixed: unsigned, never pinned, quarantined
	)
	h.rejected = true // adds bus-x-999, mallory's unsigned message; mallory is pinned below
	b := newStubBus(t, "bus-x.agent-1", h.handler)
	pinStubSender(t, b.Dir, "bus-x.mallory-1")
	allowSender(t, b, "bus-x.alice-1")

	absent := b.run(t, "", false, false, "inbox", "--wake-read", "--message", "bus-x-77")
	if absent.Code != 8 {
		t.Fatalf("absent: exit %d\n%s", absent.Code, absent.Stderr)
	}
	for _, tc := range []struct{ id, plainWant string }{
		{"bus-x-2", "held in the quarantine"},
		{"bus-x-999", "failed signature verification"},
	} {
		w := b.run(t, "", false, false, "inbox", "--wake-read", "--message", tc.id)
		if w.Code != 8 || w.Stdout != "" || strings.ReplaceAll(w.Stderr, tc.id, "ID") != strings.ReplaceAll(absent.Stderr, "bus-x-77", "ID") {
			t.Fatalf("%s under --wake-read: exit %d stdout %q\nstderr %s\nwant the absent answer %s", tc.id, w.Code, w.Stdout, w.Stderr, absent.Stderr)
		}
		p := b.run(t, "", false, false, "inbox", "--message", tc.id)
		if p.Code != 8 || p.Stdout != "" || !strings.Contains(p.Stderr, tc.plainWant) {
			t.Fatalf("%s plain: exit %d stdout %q stderr %s", tc.id, p.Code, p.Stdout, p.Stderr)
		}
		if strings.Contains(w.Stderr+p.Stderr, "secret") || strings.Contains(w.Stderr+p.Stderr, "unsigned body") {
			t.Fatalf("%s: a body reached stderr", tc.id)
		}
	}
}
