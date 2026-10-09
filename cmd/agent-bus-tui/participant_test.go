package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// fakeBus is a busClient that records every send and serves a scripted inbox.
type fakeBus struct {
	mu sync.Mutex

	self      client.Identity
	identErr  error
	agents    client.AgentList
	agentsErr error
	convs     client.ConversationList

	inbox     []client.Message
	watchOpts []client.WatchOptions
	watchErr  error

	sends      []client.SendOptions
	convSends  []client.ConversationSendOptions
	broadcasts []client.BroadcastOptions
	// sendErrs is consumed one per send attempt (any kind); nil means success.
	sendErrs []error
	minted   int
	// gate, when set, holds every send until it is closed or receives.
	gate chan struct{}
}

func (f *fakeBus) Identity() (client.Identity, error) { return f.self, f.identErr }
func (f *fakeBus) Agents(context.Context) (client.AgentList, error) {
	return f.agents, f.agentsErr
}
func (f *fakeBus) ListConversations(context.Context) (client.ConversationList, error) {
	return f.convs, nil
}
func (f *fakeBus) Warnings() []string { return nil }

func (f *fakeBus) Watch(ctx context.Context, opts client.WatchOptions, handle func(client.Message) error) (client.WatchStats, error) {
	f.mu.Lock()
	f.watchOpts = append(f.watchOpts, opts)
	msgs, werr := f.inbox, f.watchErr
	f.mu.Unlock()
	if werr != nil {
		return client.WatchStats{}, werr
	}
	for _, m := range msgs {
		if err := handle(m); err != nil {
			return client.WatchStats{}, err
		}
	}
	<-ctx.Done()
	return client.WatchStats{}, nil
}

// attempt resolves the key the way client.Send does: the caller's, or a fresh
// one. It returns the scripted error, carrying the key, as the client does.
func (f *fakeBus) attempt(key string, to []string) (client.SendResult, error) {
	if key == "" {
		f.minted++
		key = fmt.Sprintf("fake-key-%d", f.minted)
	}
	var err error
	if len(f.sendErrs) > 0 {
		err, f.sendErrs = f.sendErrs[0], f.sendErrs[1:]
	}
	if err != nil {
		var e *client.Error
		if errors.As(err, &e) {
			e.IdempotencyKey = key
		}
		return client.SendResult{IdempotencyKey: key}, err
	}
	return client.SendResult{
		MessageID:      fmt.Sprintf("bus-a-%d", len(f.sends)+len(f.convSends)+len(f.broadcasts)),
		From:           f.self.AgentID,
		To:             to,
		SentAt:         "2026-10-01T00:00:00Z",
		IdempotencyKey: key,
	}, nil
}

func (f *fakeBus) Send(_ context.Context, opts client.SendOptions) (client.SendResult, error) {
	f.mu.Lock()
	gate := f.gate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sends = append(f.sends, opts)
	return f.attempt(opts.IdempotencyKey, []string{opts.To})
}

func (f *fakeBus) SendToConversation(_ context.Context, opts client.ConversationSendOptions) (client.SendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.convSends = append(f.convSends, opts)
	return f.attempt(opts.IdempotencyKey, []string{"bus-a.bob"})
}

func (f *fakeBus) Broadcast(_ context.Context, opts client.BroadcastOptions) (client.SendResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.broadcasts = append(f.broadcasts, opts)
	res, err := f.attempt(opts.IdempotencyKey, nil)
	if err == nil {
		res.Broadcast = true
	}
	return res, err
}

func (f *fakeBus) snapshotSends() []client.SendOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]client.SendOptions(nil), f.sends...)
}

func (f *fakeBus) snapshotBroadcasts() []client.BroadcastOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]client.BroadcastOptions(nil), f.broadcasts...)
}

// harness drives a model the way bubbletea does: Update on one goroutine,
// commands on others, their messages fed back in.
type harness struct {
	t    *testing.T
	m    model
	msgs chan tea.Msg
	done chan struct{}
}

func newHarness(t *testing.T, bus busClient) *harness {
	t.Helper()
	h := &harness{t: t, m: newModelWith(bus), msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() {
		close(h.done)
		h.m.stop()
	})
	h.exec(h.m.Init())
	return h
}

func (h *harness) exec(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go func() {
		msg := cmd()
		if b, ok := msg.(tea.BatchMsg); ok {
			for _, c := range b {
				h.exec(c)
			}
			return
		}
		if msg == nil {
			return
		}
		select {
		case h.msgs <- msg:
		case <-h.done:
		}
	}()
}

func (h *harness) apply(msg tea.Msg) {
	nm, cmd := h.m.Update(msg)
	h.m = nm.(model)
	h.exec(cmd)
}

// until applies incoming messages until cond holds.
func (h *harness) until(what string, cond func(m model) bool) {
	h.t.Helper()
	deadline := time.After(10 * time.Second)
	for !cond(h.m) {
		select {
		case msg := <-h.msgs:
			h.apply(msg)
		case <-time.After(20 * time.Millisecond):
			// Re-check: some conditions (a fake's call log) change with no
			// message to the model.
		case <-deadline:
			h.t.Fatalf("timed out waiting for %s; view:\n%s", what, h.m.View())
		}
	}
}

func (h *harness) key(k tea.KeyMsg) { h.apply(k) }
func (h *harness) typ(s string) {
	for _, r := range s {
		if r == ' ' {
			h.key(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
			continue
		}
		h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
}
func (h *harness) press(t tea.KeyType) { h.key(tea.KeyMsg{Type: t}) }

func (h *harness) settle() {
	h.until("roster, conversations and identity", func(m model) bool {
		return m.p.hasSelf && len(m.p.agents) > 0
	})
}

const (
	selfID  = "bus-a.me"
	aliceID = "bus-a.alice"
	bobID   = "bus-b.bob"
	convID  = "bus-a.6f1c2e1a-1111-4a2b-8c3d-000000000001"
)

func newFake() *fakeBus {
	return &fakeBus{
		self: client.Identity{AgentID: selfID, BusID: "bus-a"},
		agents: client.AgentList{Agents: []client.AgentSummary{
			{AgentID: aliceID, Name: "alice"},
			{AgentID: bobID, Name: "bob"},
			{AgentID: selfID, Name: "me"},
		}},
		convs: client.ConversationList{Conversations: []client.ConversationSummary{
			{ConversationID: convID, Name: "standup", Creator: selfID, Recipients: []string{aliceID}},
		}},
	}
}

func netErr() error {
	return &client.Error{Kind: client.KindNetwork, Op: "send", Message: "connection reset"}
}

// TestTUIParticipantSendReceive is TUI-5's proof: the participant view reads
// its own inbox live, sends DMs and conversation messages through client/, and
// handles idempotency keys per draft (invariant 10): a retry of an unchanged
// draft reuses the key, an edited draft takes a new one.
func TestTUIParticipantSendReceive(t *testing.T) {
	t.Run("InboxIsLiveAndPersistsTheCursor", func(t *testing.T) {
		f := newFake()
		f.inbox = []client.Message{{MessageID: "bus-a-7", From: aliceID, To: []string{selfID}, SentAt: "2026-10-01T09:00:00Z", Body: []byte("hello there")}}
		h := newHarness(t, f)
		h.until("the inbound message", func(m model) bool { return len(m.p.inbox) == 1 })
		v := h.m.View()
		if !strings.Contains(v, aliceID) || !strings.Contains(v, "hello there") {
			t.Fatalf("inbox view does not show the delivered message:\n%s", v)
		}
		f.mu.Lock()
		opts := f.watchOpts
		f.mu.Unlock()
		if len(opts) != 1 || !opts[0].Persist || opts[0].Cursor != "" || opts[0].Replay {
			t.Fatalf("Watch options = %+v; want exactly one watch that persists the stored cursor, like agent-busctl watch", opts)
		}
	})

	t.Run("DuplicateDeliveryShownOnce", func(t *testing.T) {
		f := newFake()
		m := client.Message{MessageID: "bus-a-7", From: aliceID, To: []string{selfID}, Body: []byte("x")}
		f.inbox = []client.Message{m, m, {MessageID: "bus-a-8", From: aliceID, To: []string{selfID}, Body: []byte("y")}}
		h := newHarness(t, f)
		h.until("the second distinct message", func(m model) bool {
			return len(m.p.inbox) > 0 && m.p.inbox[len(m.p.inbox)-1].id == "bus-a-8"
		})
		if len(h.m.p.inbox) != 2 {
			t.Fatalf("inbox has %d entries; an at-least-once re-delivery must not be shown twice", len(h.m.p.inbox))
		}
	})

	t.Run("DMToRosterAgentUsesFullyQualifiedID", func(t *testing.T) {
		f := newFake()
		h := newHarness(t, f)
		h.settle()
		h.typ("2")
		h.press(tea.KeyDown) // bob
		h.press(tea.KeyEnter)
		h.typ("hi bob")
		h.press(tea.KeyEnter)
		h.until("the send result", func(m model) bool { return !m.p.sending && strings.HasPrefix(m.p.status, "sent ") })
		s := f.snapshotSends()
		if len(s) != 1 || s[0].To != bobID || string(s[0].Body) != "hi bob" {
			t.Fatalf("sends = %+v; want one send of %q to %q", s, "hi bob", bobID)
		}
		if h.m.p.mode != modeBrowse || len(h.m.p.draft.body) != 0 || h.m.p.draft.key != "" {
			t.Fatalf("after a successful send the draft must be cleared: mode=%v draft=%+v", h.m.p.mode, h.m.p.draft)
		}
		last := h.m.p.inbox[len(h.m.p.inbox)-1]
		if !last.outgoing || string(last.body) != "hi bob" {
			t.Fatalf("the sent message is not shown in the inbox: %+v", last)
		}
	})

	t.Run("RetryOfUnchangedDraftReusesKey", func(t *testing.T) {
		f := newFake()
		f.sendErrs = []error{netErr(), netErr(), nil}
		h := newHarness(t, f)
		h.settle()
		h.typ("2")
		h.press(tea.KeyEnter) // alice
		h.typ("deploy now")
		for i := 1; i <= 3; i++ {
			h.press(tea.KeyEnter)
			n := i
			h.until(fmt.Sprintf("attempt %d", n), func(m model) bool { return !m.p.sending && len(f.snapshotSends()) == n })
		}
		s := f.snapshotSends()
		if s[0].IdempotencyKey != "" {
			t.Fatalf("first attempt carried key %q; the client mints the first key", s[0].IdempotencyKey)
		}
		for i := 1; i < 3; i++ {
			if s[i].IdempotencyKey != "fake-key-1" || string(s[i].Body) != "deploy now" {
				t.Fatalf("attempt %d sent key %q body %q; a retry of an unchanged draft must reuse the minted key fake-key-1 and the same body", i+1, s[i].IdempotencyKey, s[i].Body)
			}
		}
		if f.minted != 1 {
			t.Fatalf("%d keys were minted for one logical message; want 1", f.minted)
		}
	})

	t.Run("AmbiguousFailureSaysSoAndKeepsDraft", func(t *testing.T) {
		f := newFake()
		f.sendErrs = []error{netErr()}
		h := newHarness(t, f)
		h.settle()
		h.typ("2")
		h.press(tea.KeyEnter)
		h.typ("x")
		h.press(tea.KeyEnter)
		h.until("the failure", func(m model) bool { return !m.p.sending && len(f.snapshotSends()) == 1 })
		if !strings.Contains(h.m.p.status, "MAY OR MAY NOT") || !strings.Contains(h.m.p.status, "fake-key-1") {
			t.Fatalf("status %q does not say the outcome is unknown and name the key", h.m.p.status)
		}
		// Leaving and re-opening the same target keeps the draft and its key.
		h.press(tea.KeyEsc)
		if h.m.p.mode != modeBrowse {
			t.Fatalf("Esc did not leave the composer")
		}
		h.typ("c")
		if h.m.p.mode != modeComposeBody || h.m.p.draft.key != "fake-key-1" || string(h.m.p.draft.body) != "x" {
			t.Fatalf("resumed draft = %+v mode=%v; want body x with key fake-key-1", h.m.p.draft, h.m.p.mode)
		}
	})

	t.Run("EditedDraftTakesNewKey", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			edit func(h *harness)
			want string
		}{
			{"Append", func(h *harness) { h.typ("!") }, "deploy now!"},
			{"Backspace", func(h *harness) { h.press(tea.KeyBackspace) }, "deploy no"},
			{"ClearAndRetype", func(h *harness) { h.press(tea.KeyCtrlU); h.typ("deploy now") }, "deploy now"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newFake()
				f.sendErrs = []error{netErr()}
				h := newHarness(t, f)
				h.settle()
				h.typ("2")
				h.press(tea.KeyEnter)
				h.typ("deploy now")
				h.press(tea.KeyEnter)
				h.until("the failure", func(m model) bool { return !m.p.sending && len(f.snapshotSends()) == 1 })
				if h.m.p.draft.key != "fake-key-1" {
					t.Fatalf("failed draft kept key %q, want fake-key-1", h.m.p.draft.key)
				}
				tc.edit(h)
				h.press(tea.KeyEnter)
				h.until("the second attempt", func(m model) bool { return !m.p.sending && len(f.snapshotSends()) == 2 })
				s := f.snapshotSends()
				if s[1].IdempotencyKey == "fake-key-1" {
					t.Fatalf("an edited draft was sent under the old key fake-key-1 — same key, different payload is the protocol violation invariant 10 names")
				}
				if s[1].IdempotencyKey != "" || string(s[1].Body) != tc.want {
					t.Fatalf("second attempt key %q body %q; want a fresh key (empty, minted by the client) and body %q", s[1].IdempotencyKey, s[1].Body, tc.want)
				}
			})
		}
	})

	t.Run("NewTargetIsANewDraft", func(t *testing.T) {
		f := newFake()
		f.sendErrs = []error{netErr()}
		h := newHarness(t, f)
		h.settle()
		h.typ("2")
		h.press(tea.KeyEnter) // alice
		h.typ("x")
		h.press(tea.KeyEnter)
		h.until("the failure", func(m model) bool { return !m.p.sending && len(f.snapshotSends()) == 1 })
		h.press(tea.KeyEsc)
		h.press(tea.KeyDown)
		h.press(tea.KeyEnter) // bob
		if h.m.p.draft.key != "" || len(h.m.p.draft.body) != 0 || h.m.p.draft.to.id != bobID {
			t.Fatalf("a draft to a different recipient inherited state: %+v", h.m.p.draft)
		}
		// Going back to alice restores her failed draft WITH its key, so the
		// retry is the same message rather than a second one.
		h.press(tea.KeyEsc)
		h.press(tea.KeyUp)
		h.press(tea.KeyEnter) // alice
		if h.m.p.draft.to.id != aliceID || string(h.m.p.draft.body) != "x" || h.m.p.draft.key != "fake-key-1" {
			t.Fatalf("returning to alice lost the failed draft or its key: %+v", h.m.p.draft)
		}
		h.press(tea.KeyEnter)
		h.until("the retry", func(m model) bool { return !m.p.sending && len(f.snapshotSends()) == 2 })
		if s := f.snapshotSends(); s[1].IdempotencyKey != "fake-key-1" || s[1].To != aliceID {
			t.Fatalf("retry after switching targets sent key %q to %q; want fake-key-1 to %s", s[1].IdempotencyKey, s[1].To, aliceID)
		}
	})

	t.Run("InFlightDraftSurvivesTargetSwitch", func(t *testing.T) {
		f := newFake()
		f.sendErrs = []error{netErr()}
		f.gate = make(chan struct{})
		h := newHarness(t, f)
		h.settle()
		h.typ("2")
		h.press(tea.KeyEnter) // alice
		h.typ("x")
		h.press(tea.KeyEnter)
		if !h.m.p.sending {
			t.Fatalf("send did not start")
		}
		h.press(tea.KeyEsc)
		h.press(tea.KeyDown)
		h.press(tea.KeyEnter) // bob, while alice's send is in flight
		close(f.gate)
		h.until("the in-flight failure", func(m model) bool { return !m.p.sending && len(f.snapshotSends()) == 1 })
		if h.m.p.draft.to.id != bobID || h.m.p.draft.key != "" {
			t.Fatalf("alice's result attached to bob's draft: %+v", h.m.p.draft)
		}
		h.press(tea.KeyEsc)
		h.press(tea.KeyUp)
		h.press(tea.KeyEnter) // alice
		if string(h.m.p.draft.body) != "x" || h.m.p.draft.key != "fake-key-1" {
			t.Fatalf("alice's in-flight draft or its key was lost: %+v", h.m.p.draft)
		}
	})

	t.Run("ReplyAndTypedDMUseFullyQualifiedIDs", func(t *testing.T) {
		f := newFake()
		f.inbox = []client.Message{{MessageID: "bus-b-3", From: bobID, To: []string{selfID}, Body: []byte("ping")}}
		h := newHarness(t, f)
		h.settle()
		h.until("the message", func(m model) bool { return len(m.p.inbox) == 1 })
		h.press(tea.KeyEnter)
		if h.m.p.draft.to != (target{id: bobID}) {
			t.Fatalf("reply target = %+v, want %s", h.m.p.draft.to, bobID)
		}
		h.press(tea.KeyEsc)

		h.typ("d")
		h.typ("bob")
		h.press(tea.KeyEnter)
		if h.m.p.mode != modeComposeTo || !strings.Contains(h.m.p.status, "fully qualified") {
			t.Fatalf("an unqualified recipient was accepted: mode=%v status=%q", h.m.p.mode, h.m.p.status)
		}
		h.press(tea.KeyCtrlU)
		h.typ(aliceID)
		h.press(tea.KeyEnter)
		h.typ("yo")
		h.press(tea.KeyEnter)
		h.until("the send", func(m model) bool { return !m.p.sending && len(f.snapshotSends()) == 1 })
		if s := f.snapshotSends(); s[0].To != aliceID {
			t.Fatalf("typed DM went to %q, want %q", s[0].To, aliceID)
		}
	})

	t.Run("ConversationSendByID", func(t *testing.T) {
		f := newFake()
		f.inbox = []client.Message{{MessageID: "bus-a-9", From: aliceID, To: []string{selfID}, Body: []byte("in the room")}}
		h := newHarness(t, f)
		h.settle()
		h.until("conversations and the message", func(m model) bool { return len(m.p.convs) == 1 && len(m.p.inbox) == 1 })
		h.typ("3")
		v := h.m.View()
		if !strings.Contains(v, convID) || !strings.Contains(v, "in the room") {
			t.Fatalf("conversation view does not show the conversation and its members' messages:\n%s", v)
		}
		h.press(tea.KeyEnter)
		h.typ("agenda")
		h.press(tea.KeyEnter)
		h.until("the conversation send", func(m model) bool { return !m.p.sending && strings.HasPrefix(m.p.status, "sent ") })
		f.mu.Lock()
		cs := append([]client.ConversationSendOptions(nil), f.convSends...)
		f.mu.Unlock()
		if len(cs) != 1 || cs[0].ConversationID != convID || string(cs[0].Body) != "agenda" {
			t.Fatalf("conversation sends = %+v; want one send of agenda to %s", cs, convID)
		}
		if len(f.snapshotSends()) != 0 {
			t.Fatalf("a conversation message went out as a DM")
		}
	})
}

// TestTUIParticipantRendersBusTextSafely: every bus-sourced string — body,
// sender id, agent name, conversation name, error detail — is neutralised
// before it reaches the terminal.
func TestTUIParticipantRendersBusTextSafely(t *testing.T) {
	const (
		clear  = "\x1b[2J"
		title  = "\x1b]0;pwned\x07"
		csi8   = "\u009b31m"
		bidi   = "‮"
		evilID = "bus-a.ev\x1b[Hil"
	)
	f := newFake()
	f.agents.Agents = append(f.agents.Agents, client.AgentSummary{AgentID: evilID, Name: "n" + title})
	f.convs.Conversations[0].Name = "room" + bidi
	f.inbox = []client.Message{{
		MessageID: "bus-a-1" + clear,
		From:      evilID,
		To:        []string{selfID + csi8},
		SentAt:    "t" + title,
		Body:      []byte("line1" + clear + "\nline2" + bidi + csi8 + "\r\x08"),
	}}
	h := newHarness(t, f)
	h.settle()
	h.until("the message", func(m model) bool { return len(m.p.inbox) == 1 })
	var views []string
	for _, k := range []string{"1", "2", "3"} {
		h.typ(k)
		views = append(views, h.m.View())
	}
	h.apply(agentsMsg{err: &client.Error{Kind: client.KindServer, Op: "agents", Message: "bad" + clear + title}})
	views = append(views, h.m.View())
	h.apply(watchEndedMsg{err: errors.New("gone" + csi8)})
	views = append(views, h.m.View())

	for i, v := range views {
		for _, bad := range []string{"\x1b", "\u009b", bidi, "\x07", "\r", "\x08"} {
			if strings.Contains(v, bad) {
				t.Errorf("view %d contains %q, an unneutralised control from bus text:\n%q", i, bad, v)
			}
		}
	}
	if !strings.Contains(views[0], "line1") || !strings.Contains(views[0], "    line2") {
		t.Errorf("body was not rendered with its continuation line indented:\n%s", views[0])
	}
}

// TestTUIParticipantErrorsNeverCrash: failures land in the status line and the
// UI keeps running; a stopped watch can be restarted.
func TestTUIParticipantErrorsNeverCrash(t *testing.T) {
	f := newFake()
	f.identErr = &client.Error{Kind: client.KindConfig, Op: "whoami", Message: "no identity is enrolled"}
	f.agentsErr = &client.Error{Kind: client.KindNetwork, Op: "agents", Message: "connection refused"}
	f.watchErr = &client.Error{Kind: client.KindAuth, Op: "watch", Message: "credential rejected"}
	h := newHarness(t, f)
	h.until("the watch to stop", func(m model) bool { return !m.p.watching })
	if !strings.Contains(h.m.View(), "inbox: stopped") {
		t.Fatalf("status does not report the stopped inbox:\n%s", h.m.View())
	}
	f.mu.Lock()
	f.watchErr = nil
	f.mu.Unlock()
	h.typ("r")
	h.until("the watch to restart", func(m model) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.watchOpts) == 2
	})
	// Sending with an empty draft or no bus reports, never panics.
	h.typ("d")
	h.typ(aliceID)
	h.press(tea.KeyEnter)
	h.press(tea.KeyEnter)
	if h.m.p.status != "nothing to send" {
		t.Fatalf("empty send status = %q", h.m.p.status)
	}
	var zero model
	zero.p.mode = modeComposeBody
	zero.p.draft.body = []rune("x")
	if _, cmd := zero.Update(tea.KeyMsg{Type: tea.KeyEnter}); cmd != nil {
		t.Fatalf("a model with no bus returned a command for send")
	}
}

// TestTUIParticipantTabsListOperatorKey is TUI-31: the participant view's tab
// legend must list key 5 (the operator view, ADMIN-10/INVMINT-11) the same
// way TUI-26 added "4 monitor" to it — neither key is a view/tab in
// viewNames, so an operator with no prior knowledge has no other on-screen
// way to discover either.
func TestTUIParticipantTabsListOperatorKey(t *testing.T) {
	h := newHarness(t, newFake())
	h.settle()
	v := h.m.View()
	if !strings.Contains(v, "5 operator") {
		t.Fatalf("participant tabs do not list key 5 (operator):\n%s", v)
	}
}

// TestTUIParticipantViewFitsTerminal: the view never draws more lines than the
// terminal has, so the renderer never drops the top lines — which hold the
// identity line and the selected message's sender header. A body of newlines
// must not be able to push the sender off the screen.
func TestTUIParticipantViewFitsTerminal(t *testing.T) {
	const height = 30
	f := newFake()
	for i := 0; i < 30; i++ {
		f.inbox = append(f.inbox, client.Message{MessageID: fmt.Sprintf("bus-a-%d", i), From: aliceID, To: []string{selfID}, SentAt: "t", Body: []byte("short\nsecond line")})
	}
	f.inbox = append(f.inbox, client.Message{MessageID: "bus-b-99", From: bobID, To: []string{selfID}, SentAt: "t", Body: []byte(strings.Repeat("\n", 10000) + "FORGED")})
	h := newHarness(t, f)
	h.apply(tea.WindowSizeMsg{Width: 120, Height: height})
	h.settle()
	h.until("all messages", func(m model) bool { return len(m.p.inbox) == 31 })

	check := func(name, mustShow string) {
		t.Helper()
		v := h.m.View()
		if n := len(strings.Split(v, "\n")); n > height {
			t.Errorf("%s: view is %d lines on a %d-line terminal; the top lines would be dropped", name, n, height)
		}
		for _, want := range []string{"you: " + selfID, mustShow} {
			if !strings.Contains(v, want) {
				t.Errorf("%s: view does not show %q:\n%s", name, want, v)
			}
		}
	}
	check("selected flood message", "> t "+bobID)
	if strings.Contains(h.m.View(), "FORGED") {
		t.Errorf("a 10000-line body was drawn in full")
	}
	h.press(tea.KeyUp)
	check("selected message above the flood", "> t "+aliceID)
	h.typ("3")
	check("conversations", "members:")
	h.typ("1")
	h.press(tea.KeyEnter)
	h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(strings.Repeat("pasted\n", 200)), Paste: true})
	check("composer with a long paste", "you: ")
}
