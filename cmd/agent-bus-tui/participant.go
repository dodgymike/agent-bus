package main

// The participant view (TUI-5): the human operating the TUI is an ordinary
// enrolled bus principal. It reads its OWN inbox, sees the roster, sends DMs to
// fully qualified agent ids, and sends to the conversations it is a member of.
//
// # Message bodies and invariant 6
//
// This view shows message BODIES. That is not an invariant-6 issue, and the
// distinction is about the SOURCE of a body, not about whether a client may see
// one. Invariant 6 constrains the bus's append-only LOG: the log records
// metadata and routing only, never bodies. Every body shown here was delivered
// to THIS principal over its own long-poll (client.Watch, the same path every
// agent reads its inbox through) or was typed by this principal. Nothing here
// reads the log, the audit view, or another principal's traffic. A future view
// that sourced someone else's bodies from the log WOULD breach invariant 6;
// this one cannot, because client/ offers no route that returns them.
//
// # Untrusted text
//
// Message bodies, agent ids, names, conversation ids and server error details
// are attacker-influenced and are written to a full-screen terminal, where an
// escape sequence can move the cursor and overwrite other panes. Every such
// string passes through client.TerminalSafe (the one shared neutraliser,
// CLI-3-FU-SAFETEXT) at render time, in View. Nothing bus-sourced is written to
// the screen any other way.
//
// # Idempotency keys and drafts (invariant 10)
//
// A draft owns at most one idempotency key. The first attempt sends with no
// key and the client mints one; the key comes back on the result and, on
// failure, on the error (client.IdempotencyKeyOf). A failed draft keeps that
// key, so pressing Enter again retries the SAME logical message and the bus
// collapses it. ANY edit to the draft's text clears the key: an edited draft
// is a different payload, and reusing the key for it would be the
// same-key-different-payload protocol violation. A draft is tied to one
// recipient; opening another recipient parks it (text and key) rather than
// discarding it, and a send result attaches its key only to the draft whose
// target AND body match what was sent. A successful send clears the draft and
// its key. A broadcast draft (`b`, TUI-15) follows exactly the same
// discipline as a DM or conversation send — it is just another target.

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// busClient is the slice of *client.Client the TUI uses. It exists so the
// model can be driven in unit tests with a fake; production passes the real
// client, and every method here is a client/ method (TUI-3: the TUI reaches the
// bus only through the client package).
type busClient interface {
	Identity() (client.Identity, error)
	Agents(ctx context.Context) (client.AgentList, error)
	ListConversations(ctx context.Context) (client.ConversationList, error)
	Send(ctx context.Context, opts client.SendOptions) (client.SendResult, error)
	SendToConversation(ctx context.Context, opts client.ConversationSendOptions) (client.SendResult, error)
	Broadcast(ctx context.Context, opts client.BroadcastOptions) (client.SendResult, error)
	Watch(ctx context.Context, opts client.WatchOptions, handle func(client.Message) error) (client.WatchStats, error)
	Warnings() []string
}

var _ busClient = (*client.Client)(nil)

// maxInbox bounds the in-memory inbox. Older entries are dropped from the
// view; they were delivered and the cursor has moved past them.
const maxInbox = 1000

// maxStatus bounds the status line so a hostile error detail cannot fill the
// screen.
const maxStatus = 400

type view int

const (
	viewInbox view = iota
	viewAgents
	viewConversations
)

var viewNames = []string{"inbox", "agents", "conversations"}

type mode int

const (
	modeBrowse mode = iota
	modeComposeTo
	modeComposeBody
)

// target is where a draft goes: a fully qualified agent id, a conversation
// id, or every agent on the bus (broadcast, TUI-15 — id is always "" for
// this case). The zero value target{} is never a real target (a DM's id is
// never empty, and a broadcast always has broadcast=true), so it doubles as
// the "no draft open" sentinel compared against below.
type target struct {
	conversation bool
	broadcast    bool
	id           string
}

// draft is one logical message being composed. key is the idempotency key of
// its most recent failed attempt, or "" if it has never been attempted since
// its last edit.
type draft struct {
	to   target
	body []rune
	key  string
}

// entry is one line of the inbox: a delivered message, or one this principal
// sent. The strings are raw bus values; View sanitises them.
type entry struct {
	outgoing  bool
	id        string
	from      string
	to        []string
	broadcast bool
	conv      string // outgoing conversation target, or a delivered message's conversation_id (TUI-19); "" = none
	sentAt    string
	body      []byte
}

// Messages flowing into Update.
type (
	identityMsg struct {
		id  client.Identity
		err error
	}
	agentsMsg struct {
		list client.AgentList
		err  error
	}
	conversationsMsg struct {
		list client.ConversationList
		err  error
	}
	inboundMsg    struct{ m client.Message }
	watchRetryMsg struct {
		err   error
		delay time.Duration
	}
	rejectedMsg   struct{ n int }
	watchEndedMsg struct{ err error }
	warningsMsg   struct{ w []string }
	sendDoneMsg   struct {
		to   target
		body []byte
		res  client.SendResult
		err  error
	}
)

// participant is the participant state carried by the model.
type participant struct {
	bus    busClient
	ctx    context.Context
	events chan tea.Msg

	self     client.Identity
	hasSelf  bool
	agents   []client.AgentSummary
	convs    []client.ConversationSummary
	inbox    []entry
	seen     map[string]bool
	watching bool

	view   view
	mode   mode
	sel    [3]int
	follow bool // inbox selection tracks the newest entry

	toInput []rune
	draft   draft
	sending bool
	// parked holds the drafts of targets the human moved away from, so
	// opening another recipient never discards a draft or the idempotency
	// key of its failed attempt. Re-opening the target restores it.
	parked map[target]draft

	status string
	width  int
	height int
}

func newParticipant(ctx context.Context, bus busClient) participant {
	return participant{
		bus:    bus,
		ctx:    ctx,
		events: make(chan tea.Msg),
		seen:   map[string]bool{},
		parked: map[target]draft{},
		follow: true,
		// Init starts the watch. bubbletea's Init cannot change the model, so
		// the flag is set here, where the model is built.
		watching: bus != nil,
	}
}

// initCmd loads identity, roster and conversations and starts the inbox watch.
// It must not change p: bubbletea calls Init on a copy of the model.
func (p participant) initCmd() tea.Cmd {
	if p.bus == nil {
		return nil
	}
	return tea.Batch(p.loadIdentity(), p.loadAgents(), p.loadConversations(), p.startWatch(), p.listen())
}

func (p *participant) loadIdentity() tea.Cmd {
	bus := p.bus
	return func() tea.Msg {
		id, err := bus.Identity()
		return identityMsg{id: id, err: err}
	}
}

func (p *participant) loadAgents() tea.Cmd {
	bus, ctx := p.bus, p.ctx
	return func() tea.Msg {
		l, err := bus.Agents(ctx)
		return agentsMsg{list: l, err: err}
	}
}

func (p *participant) loadConversations() tea.Cmd {
	bus, ctx := p.bus, p.ctx
	return func() tea.Msg {
		l, err := bus.ListConversations(ctx)
		return conversationsMsg{list: l, err: err}
	}
}

// startWatch runs client.Watch on its own goroutine for the life of the
// program. The cursor is persisted per identity and bus in the credential
// store (WatchOptions.Persist), exactly as `agent-busctl watch` does by
// default, so a restarted TUI resumes where it left off.
//
// The handler blocks until Update has taken the message (an unbuffered
// channel), so the cursor — which client.Watch advances only after a whole
// batch has been handed over — never moves past a message the model has not
// received. If the program stops first, the handler returns the context error
// and the batch is re-delivered next time.
func (p *participant) startWatch() tea.Cmd {
	bus, ctx, events := p.bus, p.ctx, p.events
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
			_, err := bus.Watch(ctx, client.WatchOptions{
				Persist: true,
				OnRetry: func(err error, d time.Duration) { send(watchRetryMsg{err: err, delay: d}) },
				OnPoll: func(b client.Batch) {
					if len(b.Rejected) > 0 {
						send(rejectedMsg{n: len(b.Rejected)})
					}
				},
			}, func(m client.Message) error {
				if !send(inboundMsg{m: m}) {
					return ctx.Err()
				}
				return nil
			})
			send(watchEndedMsg{err: err})
		}()
		return nil
	}
}

// listen delivers the next watch event to Update. Update re-issues it after
// every watch event, so exactly one listener is outstanding.
func (p *participant) listen() tea.Cmd {
	ctx, events := p.ctx, p.events
	return func() tea.Msg {
		select {
		case m := <-events:
			return m
		case <-ctx.Done():
			return nil
		}
	}
}

func (p *participant) drainWarnings() tea.Cmd {
	bus := p.bus
	return func() tea.Msg {
		if w := bus.Warnings(); len(w) > 0 {
			return warningsMsg{w: w}
		}
		return nil
	}
}

// update handles one message. handled is false for a key the participant
// view does not use, so the caller can apply the global bindings.
func (p *participant) update(msg tea.Msg) (cmd tea.Cmd, handled bool) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		p.width, p.height = msg.Width, msg.Height
		return nil, true
	case identityMsg:
		if msg.err != nil {
			p.setErr("no usable identity", msg.err)
			return nil, true
		}
		p.self, p.hasSelf = msg.id, true
		return p.drainWarnings(), true
	case agentsMsg:
		if msg.err != nil {
			p.setErr("roster", msg.err)
			return nil, true
		}
		p.agents = msg.list.Agents
		p.clampSel(viewAgents, len(p.agents))
		return p.drainWarnings(), true
	case conversationsMsg:
		if msg.err != nil {
			p.setErr("conversations", msg.err)
			return nil, true
		}
		p.convs = msg.list.Conversations
		p.clampSel(viewConversations, len(p.convs))
		return nil, true
	case warningsMsg:
		p.status = "WARNING: " + strings.Join(msg.w, "; ")
		return nil, true
	case inboundMsg:
		p.addInbound(msg.m)
		return p.listen(), true
	case watchRetryMsg:
		p.status = fmt.Sprintf("inbox: retrying in %s: %s", msg.delay.Round(time.Millisecond), msg.err.Error())
		return p.listen(), true
	case rejectedMsg:
		p.status = fmt.Sprintf("inbox: %d message(s) refused: signature did not verify against a trusted key (see agent-busctl watch)", msg.n)
		return p.listen(), true
	case watchEndedMsg:
		p.watching = false
		if msg.err != nil {
			p.setErr("inbox stopped (r restarts it)", msg.err)
		}
		return nil, true
	case sendDoneMsg:
		return p.sendDone(msg), true
	case tea.KeyMsg:
		return p.key(msg)
	}
	return nil, false
}

func (p *participant) setErr(what string, err error) {
	p.status = what + ": " + err.Error()
}

func (p *participant) addInbound(m client.Message) {
	// Delivery is at-least-once; a re-delivered message is the same message.
	// Key on the id the signature covers: a bus can re-serve a relayed message
	// under a fresh local message_id (SIGN-9-FU-ORIGIN-DEDUPE-TUI).
	key := m.DedupeKey()
	if key != "" {
		if p.seen[key] {
			return
		}
		p.seen[key] = true
	}
	p.appendEntry(entry{
		id:        key,
		from:      m.From,
		to:        m.To,
		broadcast: m.Broadcast,
		conv:      m.ConversationID,
		sentAt:    m.SentAt,
		body:      m.Body,
	})
}

func (p *participant) appendEntry(e entry) {
	p.inbox = append(p.inbox, e)
	if len(p.inbox) > maxInbox {
		drop := len(p.inbox) - maxInbox
		for _, old := range p.inbox[:drop] {
			delete(p.seen, old.id)
		}
		p.inbox = append([]entry(nil), p.inbox[drop:]...)
		p.sel[viewInbox] -= drop
	}
	if p.follow || p.sel[viewInbox] < 0 {
		p.sel[viewInbox] = len(p.inbox) - 1
	}
}

func (p *participant) clampSel(v view, n int) {
	if p.sel[v] >= n {
		p.sel[v] = n - 1
	}
	if p.sel[v] < 0 {
		p.sel[v] = 0
	}
}

func (p *participant) listLen(v view) int {
	switch v {
	case viewInbox:
		return len(p.inbox)
	case viewAgents:
		return len(p.agents)
	default:
		return len(p.convs)
	}
}

func (p *participant) key(k tea.KeyMsg) (tea.Cmd, bool) {
	switch p.mode {
	case modeComposeTo:
		return p.keyComposeTo(k), true
	case modeComposeBody:
		return p.keyComposeBody(k), true
	}
	switch k.String() {
	case "tab":
		p.view = (p.view + 1) % 3
	case "shift+tab":
		p.view = (p.view + 2) % 3
	case "1", "2", "3":
		p.view = view(k.String()[0] - '1')
	case "up", "k":
		if p.sel[p.view] > 0 {
			p.sel[p.view]--
		}
		if p.view == viewInbox {
			p.follow = false
		}
	case "down", "j":
		if p.sel[p.view] < p.listLen(p.view)-1 {
			p.sel[p.view]++
		}
		if p.view == viewInbox {
			p.follow = p.sel[viewInbox] == len(p.inbox)-1
		}
	case "enter":
		p.openSelected()
	case "d":
		p.mode = modeComposeTo
		p.toInput = nil
	case "b":
		p.startDraft(target{broadcast: true})
	case "c":
		if p.draft.to != (target{}) {
			p.mode = modeComposeBody
		}
	case "r":
		if p.bus == nil {
			return nil, true
		}
		cmds := []tea.Cmd{p.loadAgents(), p.loadConversations()}
		if !p.watching {
			p.watching = true
			p.status = "inbox: restarting"
			cmds = append(cmds, p.startWatch(), p.listen())
		}
		return tea.Batch(cmds...), true
	default:
		return nil, false
	}
	return nil, true
}

// openSelected starts a draft to whatever the selection names. Every id is
// used exactly as the bus sent it — fully qualified, never shortened
// (invariant 2).
func (p *participant) openSelected() {
	i := p.sel[p.view]
	switch p.view {
	case viewInbox:
		if i < 0 || i >= len(p.inbox) {
			return
		}
		e := p.inbox[i]
		if e.outgoing {
			if e.conv != "" {
				p.startDraft(target{conversation: true, id: e.conv})
			} else if len(e.to) == 1 {
				p.startDraft(target{id: e.to[0]})
			}
			return
		}
		p.startDraft(target{id: e.from})
	case viewAgents:
		if i >= 0 && i < len(p.agents) {
			p.startDraft(target{id: p.agents[i].AgentID})
		}
	case viewConversations:
		if i >= 0 && i < len(p.convs) {
			p.startDraft(target{conversation: true, id: p.convs[i].ConversationID})
		}
	}
}

// startDraft opens the composer on t. A draft is never discarded by moving
// to another target: the current one is parked (if it has text or a key) and
// t's parked draft, if any, is restored with its key. That matters after an
// ambiguous failure: the key is the only thing that makes a later retry the
// SAME message, and the TUI has no way to type one back in.
func (p *participant) startDraft(t target) {
	if p.draft.to != t {
		if p.draft.to != (target{}) && (len(p.draft.body) > 0 || p.draft.key != "") {
			if p.parked == nil {
				p.parked = map[target]draft{}
			}
			p.parked[p.draft.to] = p.draft
		}
		if d, ok := p.parked[t]; ok {
			p.draft = d
			delete(p.parked, t)
		} else {
			p.draft = draft{to: t}
		}
	}
	p.mode = modeComposeBody
}

// draftFor returns the draft (current or parked) for t whose body is exactly
// body, so a send result is attached only to the payload that was sent.
func (p *participant) draftFor(t target, body []byte) *draft {
	if p.draft.to == t && string(p.draft.body) == string(body) {
		return &p.draft
	}
	return nil
}

func (p *participant) keyComposeTo(k tea.KeyMsg) tea.Cmd {
	switch k.Type {
	case tea.KeyEsc:
		p.mode = modeBrowse
	case tea.KeyEnter:
		id := strings.TrimSpace(string(p.toInput))
		if !strings.Contains(id, ".") {
			p.status = "recipient must be a fully qualified id: <bus-id>.<agent-id>"
			return nil
		}
		p.startDraft(target{id: id})
	case tea.KeyBackspace:
		if n := len(p.toInput); n > 0 {
			p.toInput = p.toInput[:n-1]
		}
	case tea.KeyCtrlU:
		p.toInput = nil
	case tea.KeyRunes, tea.KeySpace:
		p.toInput = append(p.toInput, keyRunes(k)...)
	}
	return nil
}

func (p *participant) keyComposeBody(k tea.KeyMsg) tea.Cmd {
	if k.Type == tea.KeyEsc {
		// The draft, and the key of a failed attempt, are kept: `c` resumes.
		p.mode = modeBrowse
		return nil
	}
	if p.sending {
		// No edits while an attempt is in flight: the result's key belongs to
		// exactly the payload that was sent.
		return nil
	}
	switch k.Type {
	case tea.KeyEnter:
		return p.send()
	case tea.KeyBackspace:
		if n := len(p.draft.body); n > 0 {
			p.edit(p.draft.body[:n-1])
		}
	case tea.KeyCtrlU:
		p.edit(nil)
	case tea.KeyRunes, tea.KeySpace:
		p.edit(append(p.draft.body, keyRunes(k)...))
	}
	return nil
}

// edit replaces the draft body. It ALWAYS discards the idempotency key: an
// edited draft is a new message, and the old key with a new payload is the
// protocol violation invariant 10 names.
func (p *participant) edit(body []rune) {
	p.draft.body = body
	p.draft.key = ""
}

func keyRunes(k tea.KeyMsg) []rune {
	if k.Type == tea.KeySpace {
		return []rune{' '}
	}
	out := make([]rune, 0, len(k.Runes))
	for _, r := range k.Runes {
		// A pasted newline or tab is kept as content; any other control is
		// dropped at input.
		if r == '\n' || r == '\t' || r >= 0x20 && r != 0x7f {
			out = append(out, r)
		}
	}
	return out
}

func (p *participant) send() tea.Cmd {
	if p.bus == nil {
		p.status = "not connected to a bus"
		return nil
	}
	if len(p.draft.body) == 0 {
		p.status = "nothing to send"
		return nil
	}
	p.sending = true
	p.status = "sending…"
	bus, ctx := p.bus, p.ctx
	to, body, key := p.draft.to, []byte(string(p.draft.body)), p.draft.key
	return func() tea.Msg {
		var res client.SendResult
		var err error
		switch {
		case to.broadcast:
			res, err = bus.Broadcast(ctx, client.BroadcastOptions{Body: body, IdempotencyKey: key})
		case to.conversation:
			res, err = bus.SendToConversation(ctx, client.ConversationSendOptions{ConversationID: to.id, Body: body, IdempotencyKey: key})
		default:
			res, err = bus.Send(ctx, client.SendOptions{To: to.id, Body: body, IdempotencyKey: key})
		}
		return sendDoneMsg{to: to, body: body, res: res, err: err}
	}
}

func (p *participant) sendDone(msg sendDoneMsg) tea.Cmd {
	p.sending = false
	if msg.err == nil {
		e := entry{
			outgoing:  true,
			id:        msg.res.MessageID,
			from:      msg.res.From,
			to:        msg.res.To,
			broadcast: msg.res.Broadcast,
			sentAt:    msg.res.SentAt,
			body:      msg.body,
		}
		if msg.to.conversation {
			e.conv = msg.to.id
		}
		p.appendEntry(e)
		p.status = "sent " + msg.res.MessageID
		if msg.res.Replayed {
			p.status += " (the bus already had this message from an earlier attempt; it was not sent twice)"
		}
		if d := p.draftFor(msg.to, msg.body); d != nil {
			*d = draft{}
			if p.mode == modeComposeBody {
				p.mode = modeBrowse
			}
		} else if d, ok := p.parked[msg.to]; ok && string(d.body) == string(msg.body) {
			delete(p.parked, msg.to)
		}
		return nil
	}
	key := client.IdempotencyKeyOf(msg.err)
	if key == "" {
		key = msg.res.IdempotencyKey
	}
	// The key belongs to exactly the payload that was sent. Attach it to the
	// draft holding that payload, current or parked; never to another one.
	if d := p.draftFor(msg.to, msg.body); d != nil {
		d.key = key
	} else if d, ok := p.parked[msg.to]; ok && string(d.body) == string(msg.body) {
		d.key = key
		p.parked[msg.to] = d
	}
	p.status = "send failed: " + msg.err.Error()
	// keyNote is "" when no key came back at all (TUI-18): the old code
	// always printed "(key <key>)", which read as the cosmetic "(key )"
	// when key was empty.
	keyNote := ""
	if key != "" {
		keyNote = " (key " + key + ")"
	}
	switch {
	case client.IsFatalUnavailable(msg.err):
		p.status = "send failed — the message MAY OR MAY NOT have been delivered, and the bus cannot durably accept messages now. " +
			"Do NOT retry until it can; then Enter retries the SAME message" + keyNote + ". " + msg.err.Error()
	case client.KindOf(msg.err) == client.KindNetwork, client.KindOf(msg.err) == client.KindServer:
		p.status = "send failed — the message MAY OR MAY NOT have been delivered. Enter retries the SAME message" +
			keyNote + "; editing makes it a new one. " + msg.err.Error()
	}
	return nil
}

// --- rendering --------------------------------------------------------------

func safe(s string) string { return client.TerminalSafe(s, false) }

func safeIDs(ids []string) string {
	out := make([]string, len(ids))
	for i, s := range ids {
		out[i] = safe(s)
	}
	return strings.Join(out, ", ")
}

// maxBodyLines bounds how many lines of one body the inbox and conversation
// views draw. Without it a single message of newlines fills the screen and
// pushes every sender header off it, and the remaining lines no longer show
// who wrote them.
const maxBodyLines = 6

// maxDraftLines bounds the composer's echo of a (pasted) multi-line draft.
const maxDraftLines = 4

// defaultHeight is used until the terminal reports its size: bubbletea's
// first frame can be drawn before the initial WindowSizeMsg arrives. 24 is a
// deliberately conservative guess (the traditional VT100 default) rather
// than the old 40 (TUI-17) — the render() budget-exhaustion fallback above
// still bounds any single frame to the HEIGHT GIVEN, real or guessed, but a
// guess that is too large does not catch a real terminal that is smaller
// than the guess. Narrowing the guess narrows that window; it does not close
// it — only a synchronous terminal-size query at startup (outside this
// file's boundary) would.
const defaultHeight = 24

// bodyLines renders a body as terminal-safe lines, each prefixed with indent
// so a continuation line cannot read as a new message header, capped at max
// lines with a note saying how many were not drawn.
func bodyLines(b []byte, indent string, max int) []string {
	ls := strings.Split(client.TerminalSafe(string(b), true), "\n")
	if len(ls) > max {
		hidden := len(ls) - (max - 1)
		ls = append(append([]string(nil), ls[:max-1]...),
			fmt.Sprintf("… (%d more lines not shown)", hidden))
	}
	for i := range ls {
		ls[i] = indent + ls[i]
	}
	return ls
}

func truncate(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// render draws the participant view in at most height-reserved lines, where
// reserved is what the caller draws above it. The header (identity and view
// tabs) and the footer (composer, key help, status) are always drawn; the
// list in between gets whatever is left. A view taller than the terminal
// would have its TOP lines dropped by the renderer, which is where the
// headers are.
func (p *participant) render(reserved int) string {
	who := "(no identity)"
	if p.hasSelf {
		who = safe(p.self.AgentID)
	}
	first := "you: " + who
	if !p.watching && p.bus != nil {
		first += "   inbox: stopped"
	}
	tabs := ""
	for i, n := range viewNames {
		label := fmt.Sprintf("%d %s", i+1, n)
		if view(i) == p.view {
			label = "[" + label + "]"
		} else {
			label = " " + label + " "
		}
		tabs += label + " "
	}
	tabs += " 4 monitor "  // TUI-26: discoverability — monitor is a key, not a view/tab, so it is not in viewNames
	tabs += " 5 operator " // TUI-31: discoverability — same reasoning for the operator view (key 5, operator.go)
	tabs += " 6 fleet "    // TUI-33: and for the fleet view (key 6, fleet.go, ADMIN-4)
	header := []string{first, tabs, ""}

	footer := []string{""}
	switch p.mode {
	case modeComposeTo:
		footer = append(footer,
			"to (fully qualified <bus-id>.<agent-id>): "+safe(string(p.toInput))+"▏",
			dimStyle.Render("Enter confirm · Esc cancel · Ctrl-U clear"))
	case modeComposeBody:
		kind, label := "to", safe(p.draft.to.id)
		switch {
		case p.draft.to.broadcast:
			kind, label = "broadcast", "(everyone)"
		case p.draft.to.conversation:
			kind = "to conversation"
		}
		footer = append(footer, kind+" "+label+":")
		ls := strings.Split(client.TerminalSafe(string(p.draft.body), true), "\n")
		if len(ls) > maxDraftLines {
			footer = append(footer, fmt.Sprintf("  … (%d earlier lines)", len(ls)-maxDraftLines))
			ls = ls[len(ls)-maxDraftLines:]
		}
		for i, l := range ls {
			prefix := "  "
			if i == 0 {
				prefix = "> "
			}
			footer = append(footer, prefix+l)
		}
		footer[len(footer)-1] += "▏"
		footer = append(footer, dimStyle.Render("Enter send · Esc leave (draft kept, c resumes) · Ctrl-U clear · Ctrl-C quit"))
	default:
		footer = append(footer, dimStyle.Render("Tab/1-3 views · ↑↓ select · Enter reply/compose · d DM by id · b broadcast · c resume draft · r refresh · q quit"))
	}
	if p.status != "" {
		footer = append(footer, truncate(safe(p.status), maxStatus))
	}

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
		// TUI-17: header+footer alone meet or exceed the terminal's height.
		// The old code still forced budget to a minimum of 1 and drew
		// header+list+footer anyway, which overflowed the real terminal —
		// on a terminal that short, the overflow pushes the identity line
		// (header[0]) off screen, the one thing the module doc promises
		// stays visible. Collapse to a single line that always fits
		// (maxTotal is always >= 1) instead of drawing a frame guaranteed
		// to overflow.
		line := first
		if p.status != "" {
			line += "  " + truncate(safe(p.status), maxStatus)
		}
		return line
	}
	var list []string
	switch p.view {
	case viewInbox:
		list = p.inboxLines(budget)
	case viewAgents:
		list = p.agentLines(budget)
	case viewConversations:
		list = p.conversationLines(budget)
	}
	out := append(append(header, list...), footer...)
	// No trailing newline: the renderer splits on "\n", so one would count as
	// an extra (empty) line and push the top line off a full screen.
	return strings.Join(out, "\n")
}

// window returns the [start,end) slice of n items to show with sel visible.
func window(n, sel, rows int) (int, int) {
	start := 0
	if n > rows {
		start = sel - rows + 1
		if start < 0 {
			start = 0
		}
		if start > n-rows {
			start = n - rows
		}
	}
	end := start + rows
	if end > n {
		end = n
	}
	return start, end
}

func marker(selected bool) string {
	if selected {
		return "> "
	}
	return "  "
}

func (p *participant) entryLines(i int) []string {
	e := p.inbox[i]
	var head string
	switch {
	case e.outgoing && e.conv != "":
		head = "you -> conversation " + safe(e.conv)
	case e.outgoing && e.broadcast:
		head = "you -> (broadcast)"
	case e.outgoing:
		head = "you -> " + safeIDs(e.to)
	case e.broadcast:
		head = safe(e.from) + " (broadcast)"
	default:
		head = safe(e.from) + " -> " + safeIDs(e.to)
	}
	return append([]string{marker(i == p.sel[viewInbox]) + safe(e.sentAt) + " " + head},
		bodyLines(e.body, "    ", maxBodyLines)...)
}

// inboxLines draws the selected entry first (its header is always the first
// line drawn for it), then fills the remaining budget with older entries
// above it and newer ones below. Only whole entries are added around it.
func (p *participant) inboxLines(budget int) []string {
	if len(p.inbox) == 0 {
		return []string{dimStyle.Render("(no messages yet — this view shows only messages delivered to you)")}
	}
	sel := p.sel[viewInbox]
	if sel < 0 || sel >= len(p.inbox) {
		sel = len(p.inbox) - 1
	}
	lines := p.entryLines(sel)
	if len(lines) > budget {
		return lines[:budget]
	}
	for i := sel - 1; i >= 0; i-- {
		el := p.entryLines(i)
		if len(lines)+len(el) > budget {
			break
		}
		lines = append(el, lines...)
	}
	for i := sel + 1; i < len(p.inbox); i++ {
		el := p.entryLines(i)
		if len(lines)+len(el) > budget {
			break
		}
		lines = append(lines, el...)
	}
	return lines
}

func (p *participant) agentLines(budget int) []string {
	if len(p.agents) == 0 {
		return []string{dimStyle.Render("(no agents loaded — r refreshes)")}
	}
	var lines []string
	start, end := window(len(p.agents), p.sel[viewAgents], budget)
	for i := start; i < end; i++ {
		a := p.agents[i]
		line := marker(i == p.sel[viewAgents]) + safe(a.AgentID)
		if a.Name != "" {
			line += "  " + safe(a.Name)
		}
		if p.hasSelf && a.AgentID == p.self.AgentID {
			line += "  (you)"
		}
		lines = append(lines, line)
	}
	return lines
}

// conversationMembers is the conversation's creator plus its recipients.
func conversationMembers(c client.ConversationSummary) map[string]bool {
	m := map[string]bool{c.Creator: true}
	for _, r := range c.Recipients {
		m[r] = true
	}
	return m
}

// inConversation reports whether an inbox entry belongs under c, and a
// non-empty marker naming why the match is not a verified membership
// relationship.
//
// An entry carrying a conversation id — an outgoing conversation send, or a
// delivered message whose bus set conversation_id (TUI-19) — belongs under c
// exactly when the ids are equal. That is an identity match: two
// conversations with the same members stay apart, and a message keeps its
// conversation after the membership changes. The id is unsigned and
// asserted by the bus — relay ingest shape-checks it but does not verify the
// sender is a tracked member (TUI-19-FU-NONMEMBERMARKER) — which is
// acceptable for grouping a display and nothing more. A delivered message
// (never an outgoing one — this principal sent it) whose sender is no
// longer, or never was, a member of c is still shown here, NEVER hidden (a
// removed member's earlier messages legitimately carry the id), but marked.
//
// Only a delivered message with NO id falls back to the old membership match
// (sender and every recipient are members): a bus that predates the field
// sends none. The view marks those lines too, because a membership match is
// a guess, not a thread.
func inConversation(e entry, c client.ConversationSummary, members map[string]bool) (in bool, marker string) {
	if e.conv != "" {
		if e.conv != c.ConversationID {
			return false, ""
		}
		if !e.outgoing && !e.broadcast && !members[e.from] {
			return true, "sender is not a current member; conversation id is set by the bus, unsigned"
		}
		return true, ""
	}
	if e.outgoing || e.broadcast || !members[e.from] {
		return false, ""
	}
	for _, to := range e.to {
		if !members[to] {
			return false, ""
		}
	}
	return true, "matched by membership, no conversation id"
}

func (p *participant) conversationLines(budget int) []string {
	if len(p.convs) == 0 {
		return []string{dimStyle.Render("(no conversations — r refreshes; create one with agent-busctl conversation create)")}
	}
	listRows := budget / 3
	if listRows < 1 {
		listRows = 1
	}
	var lines []string
	start, end := window(len(p.convs), p.sel[viewConversations], listRows)
	for i := start; i < end; i++ {
		c := p.convs[i]
		line := marker(i == p.sel[viewConversations]) + safe(c.ConversationID)
		if c.Name != "" {
			line += "  " + safe(c.Name)
		}
		lines = append(lines, line)
	}
	i := p.sel[viewConversations]
	if i < 0 || i >= len(p.convs) || len(lines)+3 > budget {
		return lines
	}
	c := p.convs[i]
	members := conversationMembers(c)
	names := make([]string, 0, len(members))
	for id := range members {
		names = append(names, id)
	}
	sort.Strings(names)
	lines = append(lines, "", "members: "+safeIDs(names),
		dimStyle.Render("messages in this conversation (grouped by the bus-asserted, unsigned conversation id, not a verified identity; "+
			"a message without one is matched by membership instead, and either way a marked line is a guess, not a verified thread membership):"))
	// Newest last; whole messages only, each starting with its sender.
	var msgs []string
	room := budget - len(lines)
	for j := len(p.inbox) - 1; j >= 0; j-- {
		e := p.inbox[j]
		in, marker := inConversation(e, c, members)
		if !in {
			continue
		}
		from := safe(e.from)
		if e.outgoing {
			from = "you"
		}
		head := "  " + from + ":"
		if marker != "" {
			head += dimStyle.Render(" (" + marker + ")")
		}
		el := append([]string{head}, bodyLines(e.body, "    ", maxBodyLines)...)
		if len(msgs)+len(el) > room {
			break
		}
		msgs = append(el, msgs...)
	}
	return append(lines, msgs...)
}
