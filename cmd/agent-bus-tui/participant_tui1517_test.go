package main

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// TestTUIParticipantBroadcast is TUI-15's proof: the participant view has a
// broadcast affordance (client.Broadcast was wired into client/ but
// unreachable from the TUI), driven by the same per-draft idempotency
// discipline (invariant 10) already proven for DMs and conversation sends —
// a retry of an unchanged draft reuses the key, an edit takes a new one, and
// switching targets parks the draft rather than discarding it.
func TestTUIParticipantBroadcast(t *testing.T) {
	t.Run("SendsAndShowsInInbox", func(t *testing.T) {
		f := newFake()
		h := newHarness(t, f)
		h.settle()
		h.typ("b")
		if h.m.p.mode != modeComposeBody || !h.m.p.draft.to.broadcast {
			t.Fatalf("b did not open a broadcast draft: mode=%v draft=%+v", h.m.p.mode, h.m.p.draft)
		}
		h.typ("all hands")
		h.press(tea.KeyEnter)
		h.until("the send result", func(m model) bool { return !m.p.sending && strings.HasPrefix(m.p.status, "sent ") })
		bs := f.snapshotBroadcasts()
		if len(bs) != 1 || string(bs[0].Body) != "all hands" {
			t.Fatalf("broadcasts = %+v; want one broadcast of %q", bs, "all hands")
		}
		if len(f.snapshotSends()) != 0 {
			t.Fatalf("a broadcast went out as a DM")
		}
		if h.m.p.mode != modeBrowse || len(h.m.p.draft.body) != 0 || h.m.p.draft.key != "" {
			t.Fatalf("after a successful broadcast the draft must be cleared: mode=%v draft=%+v", h.m.p.mode, h.m.p.draft)
		}
		last := h.m.p.inbox[len(h.m.p.inbox)-1]
		if !last.outgoing || !last.broadcast || string(last.body) != "all hands" {
			t.Fatalf("the sent broadcast is not shown as such in the inbox: %+v", last)
		}
	})

	t.Run("RetryOfUnchangedDraftReusesKey", func(t *testing.T) {
		f := newFake()
		f.sendErrs = []error{netErr(), nil}
		h := newHarness(t, f)
		h.settle()
		h.typ("b")
		h.typ("deploy now")
		h.press(tea.KeyEnter)
		h.until("the failure", func(m model) bool { return !m.p.sending && len(f.snapshotBroadcasts()) == 1 })
		if h.m.p.draft.key != "fake-key-1" {
			t.Fatalf("failed broadcast draft key = %q, want fake-key-1", h.m.p.draft.key)
		}
		h.press(tea.KeyEnter)
		h.until("the retry", func(m model) bool { return !m.p.sending && len(f.snapshotBroadcasts()) == 2 })
		bs := f.snapshotBroadcasts()
		if bs[0].IdempotencyKey != "" {
			t.Fatalf("first attempt carried key %q; the client mints the first key", bs[0].IdempotencyKey)
		}
		if bs[1].IdempotencyKey != "fake-key-1" || string(bs[1].Body) != "deploy now" {
			t.Fatalf("retry key %q body %q; want reused fake-key-1 and the same body", bs[1].IdempotencyKey, bs[1].Body)
		}
	})

	t.Run("EditClearsKey", func(t *testing.T) {
		f := newFake()
		f.sendErrs = []error{netErr()}
		h := newHarness(t, f)
		h.settle()
		h.typ("b")
		h.typ("deploy now")
		h.press(tea.KeyEnter)
		h.until("the failure", func(m model) bool { return !m.p.sending && len(f.snapshotBroadcasts()) == 1 })
		h.typ("!")
		h.press(tea.KeyEnter)
		h.until("the second attempt", func(m model) bool { return !m.p.sending && len(f.snapshotBroadcasts()) == 2 })
		bs := f.snapshotBroadcasts()
		if bs[1].IdempotencyKey != "" {
			t.Fatalf("an edited broadcast draft was sent under the old key %q — invariant 10", bs[1].IdempotencyKey)
		}
	})

	t.Run("ParkedAcrossTargetSwitch", func(t *testing.T) {
		f := newFake()
		f.sendErrs = []error{netErr()}
		h := newHarness(t, f)
		h.settle()
		h.typ("b")
		h.typ("x")
		h.press(tea.KeyEnter)
		h.until("the failure", func(m model) bool { return !m.p.sending && len(f.snapshotBroadcasts()) == 1 })
		h.press(tea.KeyEsc)
		h.typ("d")
		h.typ(aliceID)
		h.press(tea.KeyEnter)
		if h.m.p.draft.to.broadcast {
			t.Fatalf("a new DM draft inherited the broadcast target")
		}
		h.press(tea.KeyEsc)
		h.typ("b")
		if !h.m.p.draft.to.broadcast || string(h.m.p.draft.body) != "x" || h.m.p.draft.key != "fake-key-1" {
			t.Fatalf("returning to broadcast lost the failed draft or its key: %+v", h.m.p.draft)
		}
	})
}

// TestTUIParticipantShortTerminal is TUI-17's proof: render() never draws
// more lines than height-reserved, even when header+footer alone would meet
// or exceed it (short terminal, or compose mode's larger footer) — the old
// code forced the list budget to a minimum of 1 regardless, which overflowed
// in exactly that case.
func TestTUIParticipantShortTerminal(t *testing.T) {
	ctx := context.Background()
	const reserved = 2
	for _, height := range []int{1, 3, 5, 7, 9, 11, 12, 14, 20} {
		for _, mode := range []mode{modeBrowse, modeComposeTo, modeComposeBody} {
			p := newParticipant(ctx, nil)
			p.self, p.hasSelf = client.Identity{AgentID: selfID, BusID: "bus-a"}, true
			p.height = height
			p.mode = mode
			p.draft = draft{to: target{id: aliceID}, body: []rune(strings.Repeat("line\n", 10) + "tail")}
			p.toInput = []rune("bus-a.someone")
			p.status = "sending…"
			v := p.render(reserved)
			n := len(strings.Split(v, "\n"))
			want := height - reserved
			if want < 1 {
				want = 1
			}
			if n > want {
				t.Errorf("height=%d mode=%v: rendered %d lines, want <= %d:\n%q", height, mode, n, want, v)
			}
		}
	}
}

// TestTUIParticipantStatusLine is TUI-18's proof: the retry-key parenthetical
// is omitted entirely when no key is available, instead of printing the
// cosmetic "(key )".
func TestTUIParticipantStatusLine(t *testing.T) {
	t.Run("EmptyKeyOmitsParenthetical", func(t *testing.T) {
		p := newParticipant(context.Background(), nil)
		p.draft = draft{to: target{id: aliceID}, body: []rune("x")}
		p.sendDone(sendDoneMsg{
			to:   target{id: aliceID},
			body: []byte("x"),
			err:  &client.Error{Kind: client.KindNetwork, Op: "send", Message: "connection reset"},
		})
		if strings.Contains(p.status, "(key )") || strings.Contains(p.status, "key )") {
			t.Fatalf("status has the empty-key artifact: %q", p.status)
		}
		if strings.Contains(p.status, "(key") {
			t.Fatalf("status still carries a key parenthetical though no key was returned: %q", p.status)
		}
	})

	t.Run("PresentKeyIsShown", func(t *testing.T) {
		p := newParticipant(context.Background(), nil)
		p.draft = draft{to: target{id: aliceID}, body: []rune("x")}
		p.sendDone(sendDoneMsg{
			to:   target{id: aliceID},
			body: []byte("x"),
			res:  client.SendResult{IdempotencyKey: "fake-key-9"},
			err:  &client.Error{Kind: client.KindNetwork, Op: "send", Message: "connection reset"},
		})
		if !strings.Contains(p.status, "(key fake-key-9)") {
			t.Fatalf("status does not show the retry key: %q", p.status)
		}
	})
}

// TestTUIConversationNonMemberSenderMarked is TUI-19-FU-NONMEMBERMARKER's
// proof: a delivered message whose conversation_id matches but whose sender
// is NOT a current member of that conversation is shown (never hidden) and
// marked, because the id is bus-asserted and unsigned (relay ingest checks
// its shape only, not that the sender is a tracked member).
func TestTUIConversationNonMemberSenderMarked(t *testing.T) {
	const (
		selfID = "bus-a.me"
		alice  = "bus-a.alice"
		zed    = "bus-a.zed"
		c1     = "bus-a.11111111-1111-4111-8111-111111111111"
	)
	p := newParticipant(context.Background(), nil)
	p.self, p.hasSelf = client.Identity{AgentID: selfID, BusID: "bus-a"}, true
	p.convs = []client.ConversationSummary{
		{ConversationID: c1, Creator: alice, Recipients: []string{selfID}},
	}
	for _, m := range []client.Message{
		{MessageID: "bus-a-1", From: alice, To: []string{selfID}, ConversationID: c1, Body: []byte("BODY-MEMBER")},
		{MessageID: "bus-a-2", From: zed, To: []string{selfID, zed}, ConversationID: c1, Body: []byte("BODY-NONMEMBER")},
	} {
		p.addInbound(m)
	}
	p.sel[viewConversations] = 0
	v := strings.Join(p.conversationLines(200), "\n")

	if !strings.Contains(v, "BODY-MEMBER") || !strings.Contains(v, "BODY-NONMEMBER") {
		t.Fatalf("a non-member sender's message must never be hidden:\n%s", v)
	}
	const marker = "sender is not a current member; conversation id is set by the bus, unsigned"
	if !strings.Contains(v, marker) {
		t.Fatalf("non-member sender's message is not marked:\n%s", v)
	}
	if n := strings.Count(v, marker); n != 1 {
		t.Fatalf("marker appears %d times, want exactly 1 (only the non-member message):\n%s", n, v)
	}
	// The member's own header line must not carry the non-member marker.
	for _, line := range strings.Split(v, "\n") {
		if strings.Contains(line, "alice:") && strings.Contains(line, marker) {
			t.Fatalf("the member's message was marked as non-member:\n%s", v)
		}
	}
}

// A relayed message re-served by the bus under a fresh local message_id carries
// the same correlation_key (the signed origin id); it is shown once
// (SIGN-9-FU-ORIGIN-DEDUPE-TUI).
func TestParticipantWatchDedupesOnDedupeKey(t *testing.T) {
	const selfID, alice = "bus-a.self", "bus-b.alice"
	p := newParticipant(context.Background(), nil)
	p.self, p.hasSelf = client.Identity{AgentID: selfID, BusID: "bus-a"}, true
	msgs := []client.Message{
		{MessageID: "bus-a-1", CorrelationKey: "bus-b-9", From: alice, To: []string{selfID}, Body: []byte("one")},
		{MessageID: "bus-a-2", CorrelationKey: "bus-b-9", From: alice, To: []string{selfID}, Body: []byte("one")},
		{MessageID: "bus-a-3", CorrelationKey: "bus-b-10", From: alice, To: []string{selfID}, Body: []byte("two")},
		{MessageID: "bus-a-4", From: alice, To: []string{selfID}, Body: []byte("three")},
		{MessageID: "bus-a-4", From: alice, To: []string{selfID}, Body: []byte("three")},
	}
	for _, m := range msgs {
		p.addInbound(m)
	}
	if n := len(p.inbox); n != 3 {
		t.Fatalf("inbox has %d entries, want 3 (relayed re-serve under a new local id shown once)", n)
	}
}
