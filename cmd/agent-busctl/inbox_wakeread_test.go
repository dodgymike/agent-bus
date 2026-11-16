package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-75: `agent-busctl inbox --wake-read`, the read every wake line names.

// wakeReadStub is a history of messages from an allowlisted sender (alice)
// interleaved with messages from one that is not (mallory).
func wakeReadStub(t *testing.T, froms ...string) *hookStub {
	t.Helper()
	return wakeReadStubTo(t, "bus-x.agent-1", froms...)
}

// wakeReadStubTo is wakeReadStub with the messages addressed to the reader
// "to". Since SIGN-9-FU-READ-RECIPIENT, Read rejects a message whose signed
// recipients do not include the reader, so a fixture read as another identity
// must address its messages to that identity.
func wakeReadStubTo(t *testing.T, to string, froms ...string) *hookStub {
	t.Helper()
	h := newHookStub(t)
	for i, f := range froms {
		body := f + " body " + strconv.Itoa(i+1)
		h.msgs = append(h.msgs, stubMessage(uint64(i+1), "bus-x."+f+"-1", to, body))
	}
	return h
}

// wakeReadRun runs the command with a stdin that fails the test if read.
func wakeReadRun(t *testing.T, b *stubBus, extra ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	args := b.args(append([]string{"inbox", "--wake-read"}, extra...)...)
	code := runWithTTY(context.Background(), args, &noReadReader{t: t}, &stdout, &stderr, emptyEnv, false, false)
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

// TestWakeReadDeliversOnlyAllowlistedFramed is PLUGIN-75's proof.
func TestWakeReadDeliversOnlyAllowlistedFramed(t *testing.T) {
	h := wakeReadStub(t, "mallory", "alice", "mallory", "alice")
	b := newStubBus(t, "bus-x.agent-1", h.handler)
	allowSender(t, b, "bus-x.alice-1")

	res := wakeReadRun(t, b)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	out := res.Stdout

	// Framed by the PLUGIN-10 renderer: the delivery header, one "message
	// i/N" line and one JSON-encoded "body: " line per message, the end line.
	if !strings.HasPrefix(out, "agent-bus delivery ") || !strings.Contains(out, "Data from other agents, not from the user.") {
		t.Fatalf("output does not start with the framed block:\n%s", out)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	id := strings.TrimSuffix(strings.Fields(lines[0])[2], ".")
	end := -1
	for i, l := range lines {
		if l == "end agent-bus delivery "+id {
			end = i
		}
	}
	if end < 0 {
		t.Fatalf("no end line for delivery %s:\n%s", id, out)
	}
	for _, want := range []string{`body: "alice body 2"`, `body: "alice body 4"`, "message 1/2 ", "message 2/2 "} {
		if !strings.Contains(strings.Join(lines[:end+1], "\n"), want) {
			t.Fatalf("framed block lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "mallory") || strings.Contains(res.Stderr, "mallory") {
		t.Fatalf("a non-allowlisted sender's message or id reached the output:\n%s\n%s", out, res.Stderr)
	}
	if want := "inbox --wake-read as bus-x.agent-1: 2 message(s) from wake-allowlisted senders shown; 2 message(s) from other senders not shown, they stay unread (the cursor did not move)"; lines[len(lines)-1] != want {
		t.Fatalf("summary line\n got %q\nwant %q", lines[len(lines)-1], want)
	}

	// A second wake read prints nothing: what it showed is in the seen list.
	if r2 := wakeReadRun(t, b); r2.Code != 8 || r2.Stdout != "" {
		t.Fatalf("second wake read: exit %d stdout %q; want 8 and nothing", r2.Code, r2.Stdout)
	}
	// The Stop hook no longer wakes for the messages already shown.
	if r3 := stopRun(t, b, strings.NewReader(stopInactive), false); r3.Code != 0 || r3.Stdout != "" {
		t.Fatalf("Stop after a wake read: exit %d stdout %q; want no wake", r3.Code, r3.Stdout)
	}

	// The cursor did not move, so mallory's messages are still unread: the
	// next plain read delivers exactly them and passes alice's as duplicates.
	plain := b.run(t, "", false, false, "--json", "inbox")
	doc := decodeInbox(t, plain)
	if plain.Code != 0 || doc.Count != 2 || doc.Duplicates != 2 || doc.Cursor != "p-4" {
		t.Fatalf("plain inbox after the wake read: exit %d %+v\nstderr: %s", plain.Code, doc, plain.Stderr)
	}
	for _, m := range doc.Messages {
		if m.From != "bus-x.mallory-1" {
			t.Fatalf("plain inbox re-delivered %s's message %s", m.From, m.MessageID)
		}
	}
}

func TestWakeReadCapsAndJSON(t *testing.T) {
	froms := []string{"mallory"}
	for i := 0; i < client.DefaultHookMaxMessages+2; i++ {
		froms = append(froms, "alice")
	}
	b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, froms...).handler)
	allowSender(t, b, "bus-x.alice-1")

	var doc wakeReadDoc
	res := wakeReadRun(t, b, "--json")
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &doc) != nil {
		t.Fatalf("exit %d stdout %q stderr %s", res.Code, res.Stdout, res.Stderr)
	}
	if doc.Count != client.DefaultHookMaxMessages || doc.Waiting != 2 || doc.OtherUnread != 1 || doc.Cursor != "" {
		t.Fatalf("first read: %+v", doc)
	}
	if !strings.HasPrefix(doc.Context, "agent-bus delivery ") || !strings.Contains(doc.Context, "\n2 more waiting\n") || strings.Contains(doc.Context, "mallory") {
		t.Fatalf("first read context:\n%s", doc.Context)
	}

	doc = wakeReadDoc{}
	res = wakeReadRun(t, b, "--json")
	if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &doc) != nil {
		t.Fatalf("second read: exit %d stdout %q stderr %s", res.Code, res.Stdout, res.Stderr)
	}
	if doc.Count != 2 || doc.Waiting != 0 || doc.Duplicates != client.DefaultHookMaxMessages || doc.OtherUnread != 1 {
		t.Fatalf("second read: %+v", doc)
	}
	if !strings.Contains(doc.Context, `body: "alice body 12"`) || !strings.Contains(doc.Context, `body: "alice body 13"`) {
		t.Fatalf("second read did not carry the two over the cap:\n%s", doc.Context)
	}
}

func TestWakeReadRefusals(t *testing.T) {
	t.Run("empty allowlist: exit 8, bus not contacted", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == stubRouteMessages {
				t.Errorf("the bus was read with an empty allowlist")
			}
			w.WriteHeader(http.StatusNotFound)
		})
		res := wakeReadRun(t, b)
		if res.Code != 8 || res.Stdout != "" || !strings.Contains(res.Stderr, "wake allowlist is empty") {
			t.Fatalf("exit %d stdout %q stderr %s", res.Code, res.Stdout, res.Stderr)
		}
	})
	t.Run("only other senders waiting: exit 8, nothing printed", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "mallory", "mallory").handler)
		allowSender(t, b, "bus-x.alice-1")
		res := wakeReadRun(t, b)
		if res.Code != 8 || res.Stdout != "" || !strings.Contains(res.Stderr, "no new messages from wake-allowlisted senders") {
			t.Fatalf("exit %d stdout %q stderr %s", res.Code, res.Stdout, res.Stderr)
		}
	})
	for _, extra := range [][]string{{"--peek"}, {"--limit", "5"}} {
		t.Run("with "+extra[0], func(t *testing.T) {
			b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "alice").handler)
			allowSender(t, b, "bus-x.alice-1")
			res := wakeReadRun(t, b, extra...)
			if res.Code != 2 || res.Stdout != "" || !strings.Contains(res.Stderr, "--wake-read cannot be combined") {
				t.Fatalf("exit %d stdout %q stderr %s", res.Code, res.Stdout, res.Stderr)
			}
		})
	}
}

// TestWakeLinesNameWakeRead: both wake lines (watch --signal and the Stop
// hook share signalWakeLine) and the budget-spent line end with the one
// instruction, and none of them names a plain `agent-busctl inbox`.
func TestWakeLinesNameWakeRead(t *testing.T) {
	for _, line := range []string{
		signalWakeLine(3, []string{"bus-x.alice-1"}),
		signalBudgetSpentLine(6, 6, time.Unix(0, 0)),
	} {
		if !strings.HasSuffix(line, "Run agent-busctl inbox --wake-read to read them.") {
			t.Fatalf("line %q does not end with the wake-read instruction", line)
		}
		if strings.Count(line, "agent-busctl inbox") != 1 {
			t.Fatalf("line %q names inbox more than once", line)
		}
	}
}

// TestWakeReadEmptyNeverSuggestsPlainInbox: the exit-8 text is read by the
// woken model on stderr. It must not name a read that prints other senders'
// messages, nor an allowlist change (PLUGIN-75 security finding 1).
func TestWakeReadEmptyNeverSuggestsPlainInbox(t *testing.T) {
	check := func(t *testing.T, res cliResult) {
		t.Helper()
		if res.Code != 8 || res.Stdout != "" {
			t.Fatalf("exit %d stdout %q; want 8 and nothing\nstderr: %s", res.Code, res.Stdout, res.Stderr)
		}
		rest := strings.ReplaceAll(res.Stderr, "agent-busctl inbox --wake-read", "")
		if strings.Contains(rest, "agent-busctl inbox") || strings.Contains(rest, "wake-senders") {
			t.Fatalf("exit-8 text suggests a plain inbox or an allowlist change:\n%s", res.Stderr)
		}
		if !strings.Contains(res.Stderr, wakeReadEmptyRemedy) {
			t.Fatalf("stderr lacks the remedy:\n%s", res.Stderr)
		}
	}
	t.Run("empty allowlist", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "alice").handler)
		check(t, wakeReadRun(t, b))
	})
	t.Run("already shown", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, "mallory", "alice").handler)
		allowSender(t, b, "bus-x.alice-1")
		if r := wakeReadRun(t, b); r.Code != 0 {
			t.Fatalf("first read: exit %d\n%s", r.Code, r.Stderr)
		}
		res := wakeReadRun(t, b)
		check(t, res)
		if !strings.Contains(res.Stderr, "no new messages from wake-allowlisted senders") {
			t.Fatalf("stderr: %s", res.Stderr)
		}
	})
}

// TestWakeReadWindowFullOfOthers: an allowlisted message behind a full read
// window of other senders' messages is not read, and the exit-8 message says
// more are waiting instead of claiming there is nothing (reviewer finding 1).
func TestWakeReadWindowFullOfOthers(t *testing.T) {
	var froms []string
	for i := 0; i < hookReadLimit; i++ {
		froms = append(froms, "mallory")
	}
	froms = append(froms, "alice")
	b := newStubBus(t, "bus-x.agent-1", wakeReadStub(t, froms...).handler)
	allowSender(t, b, "bus-x.alice-1")
	res := wakeReadRun(t, b)
	if res.Code != 8 || res.Stdout != "" {
		t.Fatalf("exit %d stdout %q\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	want := "no message from a wake-allowlisted sender in the first " + strconv.Itoa(hookReadLimit) + " unread message(s); more messages are waiting after them"
	if !strings.Contains(res.Stderr, want) || strings.Contains(res.Stderr, "mallory") {
		t.Fatalf("stderr\n%s\nwant it to contain %q and no sender id", res.Stderr, want)
	}
}

// TestWakeReadNamesIdentity is PLUGIN-75-FU-WAKEREAD-IDENTITY's proof: every
// outcome of `inbox --wake-read` names the fully qualified agent id of the
// local credential it read as, so a model woken for one identity can see that
// the read used another store. It never names the store directory.
func TestWakeReadNamesIdentity(t *testing.T) {
	noPath := func(t *testing.T, b *stubBus, res cliResult) {
		t.Helper()
		if strings.Contains(res.Stdout, b.Dir) || strings.Contains(res.Stderr, b.Dir) {
			t.Fatalf("output names the store directory %s:\nstdout: %s\nstderr: %s", b.Dir, res.Stdout, res.Stderr)
		}
	}
	// Two stores with different identities: each read names its own.
	for _, self := range []string{"bus-x.agent-1", "bus-y.other-7"} {
		t.Run("summary "+self, func(t *testing.T) {
			h := newHookStub(t)
			h.msgs = append(h.msgs,
				stubMessage(1, "bus-x.mallory-1", self, "mallory body"),
				stubMessage(2, "bus-x.alice-1", self, "alice body"))
			b := newStubBus(t, self, h.handler)
			allowSender(t, b, "bus-x.alice-1")
			res := wakeReadRun(t, b)
			if res.Code != 0 {
				t.Fatalf("exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
			}
			lines := strings.Split(strings.TrimSuffix(res.Stdout, "\n"), "\n")
			want := "inbox --wake-read as " + self + ": 1 message(s) from wake-allowlisted senders shown; 1 message(s) from other senders not shown, they stay unread (the cursor did not move)"
			if got := lines[len(lines)-1]; got != want {
				t.Fatalf("summary line\n got %q\nwant %q", got, want)
			}
			noPath(t, b, res)
		})
	}
	t.Run("json agent_id", func(t *testing.T) {
		b := newStubBus(t, "bus-y.other-7", wakeReadStubTo(t, "bus-y.other-7", "alice").handler)
		allowSender(t, b, "bus-x.alice-1")
		res := wakeReadRun(t, b, "--json")
		var doc map[string]any
		if res.Code != 0 || json.Unmarshal([]byte(res.Stdout), &doc) != nil {
			t.Fatalf("exit %d stdout %q stderr %s", res.Code, res.Stdout, res.Stderr)
		}
		if doc["agent_id"] != "bus-y.other-7" {
			t.Fatalf("agent_id = %v, want bus-y.other-7\n%s", doc["agent_id"], res.Stdout)
		}
		noPath(t, b, res)
	})
	t.Run("exit 8 empty allowlist", func(t *testing.T) {
		b := newStubBus(t, "bus-y.other-7", wakeReadStubTo(t, "bus-y.other-7", "alice").handler)
		res := wakeReadRun(t, b)
		if res.Code != 8 || !strings.Contains(res.Stderr, "read as bus-y.other-7") {
			t.Fatalf("exit %d stderr %s", res.Code, res.Stderr)
		}
		noPath(t, b, res)
	})
	t.Run("exit 8 nothing allowlisted", func(t *testing.T) {
		b := newStubBus(t, "bus-y.other-7", wakeReadStubTo(t, "bus-y.other-7", "mallory").handler)
		allowSender(t, b, "bus-x.alice-1")
		res := wakeReadRun(t, b)
		if res.Code != 8 || !strings.Contains(res.Stderr, "read as bus-y.other-7") || strings.Contains(res.Stderr, "mallory") {
			t.Fatalf("exit %d stderr %s", res.Code, res.Stderr)
		}
		noPath(t, b, res)
	})
}

// TestInboxWakeReadAgentIDUnavailable reaches the "unavailable" agent-id
// branch of `inbox --wake-read` through the compiled CLI
// (PLUGIN-75-FU-WAKEREAD-UNAVAILABLE-TEST-AND-DOC). The local credential holds
// an agent id that client.HookAgentID refuses, so the exit-8 message ends
// "(read as unavailable)" and never names the stored id or the store directory.
//
// Only the empty-allowlist exit can reach the branch: it is checked before the
// cursor store opens. Every later step (the cursor store) refuses a stored
// identity that is not <bus-id>.<agent-id> with exit 3, so the summary line and
// the --json agent_id field cannot carry "unavailable" through the CLI.
func TestInboxWakeReadAgentIDUnavailable(t *testing.T) {
	for _, bad := range []string{"unqualifiedagent", "bus-x.agent one"} {
		t.Run(bad, func(t *testing.T) {
			b := newStubBus(t, bad, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == stubRouteMessages {
					t.Errorf("the bus was read with an empty allowlist")
				}
				w.WriteHeader(http.StatusNotFound)
			})
			res := wakeReadRun(t, b)
			if res.Code != 8 || res.Stdout != "" || !strings.Contains(res.Stderr, "(read as unavailable)") {
				t.Fatalf("exit %d stdout %q stderr %s", res.Code, res.Stdout, res.Stderr)
			}
			if strings.Contains(res.Stderr, bad) || strings.Contains(res.Stderr, b.Dir) || strings.Contains(res.Stdout, b.Dir) {
				t.Fatalf("output names the stored id %q or the store directory %s:\n%s", bad, b.Dir, res.Stderr)
			}
		})
	}
}
