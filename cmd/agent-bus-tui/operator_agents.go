package main

// Operator actions on ONE ENROLLED AGENT, in the operator view (TUI-34). c
// opens the clear-sessions pane: the operator TYPES the agent's fully
// qualified id, the TUI checks its shape, asks for an explicit y, and calls
// client.(*Operator).ClearAgentSessions (AUTH-7). x opens the remove pane
// (ADMIN-11, TUI-33), which reuses the id prompt and check (opAgentFlow,
// agentIDProblem), adds a required reason, and confirms by the id typed a
// second time, because a removal is permanent; see opRemoveFlow.
//
// Nothing here builds a request (invariant 7): the client package does.
//
// # Picking the agent (TUI-36)
//
// On either pane's id prompt, ctrl+p opens a picker over the bus's roster as
// the OPERATOR reads it (client.(*Operator).ListAgents, GET
// /v1/operator/agents). The participant roster is not used: it is the AGENT
// identity's view, possibly of another bus. Picking fills the id field and
// returns to the prompt; nothing is sent until the usual confirmation (y for
// a clear, the id typed again for a removal), and typing the id by hand still
// works. The roster is loaded each time the picker opens. Every id and name
// the bus returned is drawn through client.TerminalSafe.
//
// # Ids (invariant 2)
//
// The id must be fully qualified, <bus-id>.<name>-<n>, and is checked here
// before any round trip (agentIDProblem). The check is a pre-filter: the bus
// is authoritative and may still refuse an id this accepts.
//
// # Idempotency (invariant 10)
//
// Each clear carries an idempotency key generated here. The key is HELD while
// the outcome is inconclusive (network failure, bus busy or failing), so Enter,
// y retries the SAME request and the bus answers a clear that already happened
// with its original counts instead of dropping the agent's newer sessions. The
// key is replaced when the id is changed, and dropped after any conclusive
// answer, so a later clear is a new request.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// opClearSessionsKey opens the clear-sessions pane from the operator view's
// home screen.
const opClearSessionsKey = "c"

// opMaxAgentIDInput bounds the id prompt: the longest fully qualified id the
// bus can mint (64-byte bus id, '.', 64-byte name, '-', 20 digits).
const opMaxAgentIDInput = 64 + 1 + 64 + 1 + 20

// opClearSessionsFunc clears every session of one agent.
type opClearSessionsFunc func(ctx context.Context, agentID, idempotencyKey string) (client.OperatorSessionsCleared, error)

func init() {
	registerOperatorPane(operatorPane{
		key:    opClearSessionsKey,
		legend: opClearSessionsKey + " clear agent sessions",
		// available is nil: the pane is offered whenever the view has an
		// operator connection, which is exactly when attach has wired it.
		attach: func(ov *operatorView, op *client.Operator) {
			ov.agentActions().clear = op.ClearAgentSessions
			ov.agentActions().list = op.ListAgents
		},
		open: func(ov *operatorView) tea.Cmd {
			ov.agentActions().openPrompt()
			ov.notice = ""
			return nil
		},
		onScreen: func(ov *operatorView) bool {
			st := ov.findAgentActions()
			return ov.mode == opBrowse && st != nil && st.onScreen()
		},
		handleKey: func(ov *operatorView, k tea.KeyMsg) (tea.Cmd, bool) {
			return ov.agentActions().keyClear(ov, k), true
		},
		handleMsg: func(ov *operatorView, msg tea.Msg) (tea.Cmd, bool) {
			switch m := msg.(type) {
			case opClearSessionsMsg:
				ov.agentActions().clearDone(m)
				return nil, true
			case opAgentRosterMsg:
				// The roster serves both panes' pickers; it is handled here
				// once.
				ov.agentActions().rosterDone(m)
				return nil, true
			}
			return nil, false
		},
		rows: func(ov *operatorView, width, budget int) ([]string, string) {
			return ov.agentActions().clearRows(ov, width, budget)
		},
	})
}

// opAgentScreen is which part of an agent action is on screen.
type opAgentScreen int

const (
	opAgentOff     opAgentScreen = iota // the pane is not on screen
	opAgentInput                        // typing the agent id
	opAgentConfirm                      // the y/n confirmation
	opAgentPick                         // picking the id from the roster (TUI-36)
)

// opAgentFlow is the prompt -> confirm -> send flow an action on one agent
// shares: the typed id, its check, and the request's idempotency key.
type opAgentFlow struct {
	screen opAgentScreen
	id     []rune
	idErr  string

	// key is the idempotency key of the last request not yet answered
	// conclusively; keyFor is the id it was issued for.
	key, keyFor string
	sending     bool
	outcome     string

	// filter and pick are the picker's filter text and the cursor's index
	// into the agents that match it (TUI-36).
	filter []rune
	pick   int
}

func (f *opAgentFlow) onScreen() bool { return f.screen != opAgentOff }

func (f *opAgentFlow) openPrompt() {
	f.screen, f.idErr = opAgentInput, ""
}

// typedID is the id as typed. It is NOT trimmed: an id with surrounding
// whitespace is refused, not silently corrected.
func (f *opAgentFlow) typedID() string { return string(f.id) }

// requestKey returns the key for a request about id: the held key when it was
// issued for this id, otherwise a fresh one.
func (f *opAgentFlow) requestKey(id string) (string, error) {
	if f.key != "" && f.keyFor == id {
		return f.key, nil
	}
	k, err := newIdemKey()
	if err != nil {
		return "", err
	}
	f.key, f.keyFor = k, id
	return k, nil
}

// spendKey drops the held key after a conclusive answer.
func (f *opAgentFlow) spendKey() { f.key, f.keyFor = "", "" }

// keyFlow handles the prompt and the confirmation. It returns confirmed true
// when the operator pressed y on the confirmation.
func (f *opAgentFlow) keyFlow(k tea.KeyMsg) (confirmed bool) {
	switch f.screen {
	case opAgentConfirm:
		switch k.String() {
		case "y":
			f.screen = opAgentInput
			return true
		case "n", "esc":
			f.screen = opAgentInput
		}
		return false
	}
	switch k.String() {
	case "esc":
		f.screen, f.idErr = opAgentOff, ""
		return false
	case "enter":
		if f.sending {
			return false
		}
		if p := agentIDProblem(f.typedID()); p != "" {
			f.idErr = p
			return false
		}
		f.idErr, f.screen = "", opAgentConfirm
		return false
	}
	if f.sending {
		return false // the id is frozen while its request is outstanding
	}
	f.id = editRunes(f.id, k, opMaxAgentIDInput)
	f.idErr = ""
	return false
}

// agentIDProblem checks that s has the shape of a fully qualified agent id,
// <bus-id>.<name>-<n> (invariant 2): a bus id of 1-64 bytes of
// [A-Za-z0-9_-], one '.', a name of [A-Za-z0-9_-], '-', and a decimal suffix
// from 1 with no leading zero. It returns "" when s passes. The bus applies
// the exact rules and may still refuse.
func agentIDProblem(s string) string {
	const shape = "a fully qualified agent id is <bus-id>.<name>-<n>, as `agent-busctl agents` lists it"
	bad := func(why string) string { return "not a fully qualified agent id: " + why + "; " + shape }
	idByte := func(c byte) bool {
		return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-'
	}
	switch {
	case s == "":
		return "type the agent's id; " + shape
	case strings.TrimSpace(s) != s || strings.ContainsAny(s, " \t\r\n"):
		return bad("it contains whitespace")
	case len(s) > opMaxAgentIDInput:
		return bad(fmt.Sprintf("it is %d bytes, longer than any id the bus mints (%d)", len(s), opMaxAgentIDInput))
	case strings.Count(s, ".") != 1:
		return bad("it must contain exactly one '.', between the bus id and the agent's name")
	}
	busID, rest := s[:strings.Index(s, ".")], s[strings.Index(s, ".")+1:]
	if busID == "" || len(busID) > 64 {
		return bad("the bus id before the '.' must be 1-64 bytes")
	}
	for i := 0; i < len(s); i++ {
		if s[i] != '.' && !idByte(s[i]) {
			return bad("it contains a character other than letters, digits, '_', '-' and the one '.'")
		}
	}
	j := strings.LastIndex(rest, "-")
	if j <= 0 {
		return bad("the agent half has no <name>-<n> form")
	}
	n := rest[j+1:]
	if n == "" || strings.Trim(n, "0123456789") != "" {
		return bad("the suffix after the last '-' must be the number the bus minted")
	}
	if n[0] == '0' {
		return bad("the suffix must be written without a leading zero and is never 0")
	}
	return ""
}

// opAgentState is the agent-actions state, kept in the operator view's pane
// slot (paneState). It holds no secret: ids, counts and keys only.
type opAgentState struct {
	clear opClearSessionsFunc
	opAgentFlow

	// remove and rm are the remove pane's action and flow (TUI-33).
	remove opRemoveAgentFunc
	rm     opRemoveFlow

	// list reads the roster for the picker (TUI-36); roster is its last
	// answer and rosterErr the text of its last failure.
	list          opListAgentsFunc
	roster        []client.OperatorAgent
	rosterLoaded  bool
	rosterLoading bool
	rosterErr     string
}

// opAgentPaneSlot names this file's state in operatorView.panes.
const opAgentPaneSlot = "agents"

// agentActions returns the agent-actions state, creating it on first use.
func (ov *operatorView) agentActions() *opAgentState {
	return ov.paneState(opAgentPaneSlot, func() any { return &opAgentState{} }).(*opAgentState)
}

// findAgentActions returns the state if it exists, without creating it, for
// callers that may run on a copy of the view (availability, rendering).
func (ov *operatorView) findAgentActions() *opAgentState {
	for _, s := range ov.panes {
		if s.key == opAgentPaneSlot {
			st, _ := s.state.(*opAgentState)
			return st
		}
	}
	return nil
}

type opClearSessionsMsg struct {
	id, key string
	res     client.OperatorSessionsCleared
	err     error
}

func (st *opAgentState) keyClear(ov *operatorView, k tea.KeyMsg) tea.Cmd {
	if cmd, ok := st.keyPicker(ov, &st.opAgentFlow, k, nil); ok {
		return cmd
	}
	if !st.keyFlow(k) {
		return nil
	}
	return st.sendClear(ov)
}

func (st *opAgentState) sendClear(ov *operatorView) tea.Cmd {
	if st.sending {
		return nil
	}
	if st.clear == nil {
		st.outcome = "clearing sessions is not available on this view. Nothing was sent."
		return nil
	}
	id := st.typedID()
	if p := agentIDProblem(id); p != "" { // checked at Enter; re-checked at send
		st.idErr = p
		return nil
	}
	key, err := st.requestKey(id)
	if err != nil {
		st.outcome = "could not generate an idempotency key: " + opSafe(err.Error()) + ". Nothing was sent."
		return nil
	}
	st.sending = true
	st.outcome = "clearing the sessions of " + opSafe(id) + "…"
	clear, parent := st.clear, ov.ctx
	return func() tea.Msg {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, opCallTimeout)
		defer cancel()
		res, err := clear(ctx, id, key)
		return opClearSessionsMsg{id: id, key: key, res: res, err: err}
	}
}

// clearDone renders the bus's answer next to the agent it is about. The key
// is held only when the answer was inconclusive.
func (st *opAgentState) clearDone(msg opClearSessionsMsg) {
	st.sending = false
	id := opSafe(msg.id)
	keep := false
	var ce *client.Error
	rejected := func(code string) bool {
		return errors.As(msg.err, &ce) && ce.Kind == client.KindRejected && ce.Code == code
	}
	counts := func(r client.OperatorSessionsCleared) string {
		return fmt.Sprintf("%d active session(s) and %d pending challenge(s) dropped at %s",
			r.ActiveSessionsCleared, r.PendingChallengesCleared, r.ClearedAt.UTC().Format("2006-01-02 15:04:05Z"))
	}
	switch {
	case msg.err == nil && msg.res.Replayed:
		st.outcome = "agent " + id + ": ALREADY cleared by an earlier attempt of this request whose answer was lost: " +
			counts(msg.res) + ". Nothing more was dropped."
	case msg.err == nil && msg.res.ActiveSessionsCleared == 0 && msg.res.PendingChallengesCleared == 0:
		st.outcome = "agent " + id + " held no sessions: nothing to drop. It stays enrolled."
	case msg.err == nil:
		st.outcome = "agent " + id + ": CLEARED, " + counts(msg.res) + ". It stays enrolled: its next request is refused (401) " +
			"and it must handshake again with its own key."
	case rejected(client.ErrorCodeAgentUnknown):
		st.outcome = "agent " + id + ": the bus has no enrolled agent with this id (check it against `agent-busctl agents` run by an agent on that bus). " +
			"Nothing was changed."
	case errors.Is(msg.err, client.ErrClearSessionsKeyReused), rejected(client.ErrorCodeIdempotencyKeyReused):
		st.outcome = "agent " + id + ": the bus refused the clear because this request's idempotency key was already used for a different agent; " +
			"nothing was cleared. Enter, y sends it again with a new key."
	case client.KindOf(msg.err) == client.KindNetwork, client.KindOf(msg.err) == client.KindServer:
		keep = true
		e, r := opErrorText(msg.err)
		st.outcome = "agent " + id + ": the clear got no conclusive answer: " + e
		if r != "" {
			st.outcome += " -- " + r
		}
		st.outcome += ". The bus may or may not have cleared it. Retry with Enter, y: retrying is safe -- it carries the same idempotency key, " +
			"so a clear that already happened is reported with its counts and not repeated."
	default:
		e, r := opErrorText(msg.err)
		st.outcome = "agent " + id + ": the clear was refused: " + e
		if r != "" {
			st.outcome += " -- " + r
		}
		st.outcome += ". Nothing was cleared."
	}
	if !keep && st.key == msg.key {
		st.spendKey()
	}
}

// clearRows draws the pane: the last outcome, the prompt or the
// confirmation, then what the action does. The view cuts lines from the
// bottom on a short terminal, so the outcome (which may carry the bus's
// refusal reason) comes first and the explanation last.
func (st *opAgentState) clearRows(ov *operatorView, width, budget int) ([]string, string) {
	bus := client.TerminalSafe(ov.conn.BusURL(), false)
	lines := []string{"clear one agent's sessions on " + bus}
	if st.outcome != "" {
		lines = append(lines, wrapWidth(st.outcome, width)...)
	}
	lines = append(lines, "")
	if st.screen == opAgentPick {
		return st.pickRows(&st.opAgentFlow, lines, width, budget)
	}
	id := client.TerminalSafe(st.typedID(), false)
	keys := "Enter continue · " + st.pickHint() + "Esc back"
	switch {
	case st.screen == opAgentConfirm:
		lines = append(lines, wrapWidth("CLEAR every session of "+id+" on "+bus+"? This takes effect immediately.", width)...)
		keys = "y clear · n/Esc back"
	default:
		lines = append(lines, wrapWidth("agent id (<bus-id>.<name>-<n>): "+id+"▌", width)...)
		if st.idErr != "" {
			lines = append(lines, wrapWidth("  "+st.idErr, width)...)
		}
		if st.sending {
			keys = "clearing… · Esc back"
		}
	}
	lines = append(lines, "")
	lines = append(lines, wrapWidth("Drops the agent's live sessions and pending challenges. The agent stays enrolled and keeps its key: "+
		"its next request is refused (401) and it signs in again; a request it already started completes.", width)...)
	return lines, keys
}

// Removing an agent (ADMIN-11, TUI-33). x opens the remove pane. It reuses
// the clear pane's flow (opAgentFlow: the typed id, agentIDProblem, the held
// idempotency key) and adds a REQUIRED reason and a stronger confirmation:
// removal is permanent and the id is never reissued (invariant 1), so the
// operator types the whole id a SECOND time on a screen that says so. A y
// alone does nothing there.
//
// The idempotency key is issued for the id AND the reason: the bus refuses a
// key reused with a different reason (invariant 10), so editing either field
// sends a new key, while an unchanged retry after an inconclusive answer
// carries the held one and learns the original result.

// opRemoveAgentKey opens the remove pane from the operator view's home
// screen.
const opRemoveAgentKey = "x"

// opRemoveAgentFunc removes one agent from the running bus.
type opRemoveAgentFunc func(ctx context.Context, agentID, reason, idempotencyKey string) (client.OperatorAgentRemoved, error)

func init() {
	registerOperatorPane(operatorPane{
		key:    opRemoveAgentKey,
		legend: opRemoveAgentKey + " remove an agent",
		// available is nil: offered whenever the view has an operator
		// connection, which is exactly when attach has wired it.
		attach: func(ov *operatorView, op *client.Operator) {
			ov.agentActions().remove = op.RemoveAgent
		},
		open: func(ov *operatorView) tea.Cmd {
			ov.agentActions().rm.open()
			ov.notice = ""
			return nil
		},
		onScreen: func(ov *operatorView) bool {
			st := ov.findAgentActions()
			return ov.mode == opBrowse && st != nil && st.rm.onScreen()
		},
		handleKey: func(ov *operatorView, k tea.KeyMsg) (tea.Cmd, bool) {
			return ov.agentActions().keyRemove(ov, k), true
		},
		handleMsg: func(ov *operatorView, msg tea.Msg) (tea.Cmd, bool) {
			if m, ok := msg.(opRemoveAgentMsg); ok {
				ov.agentActions().removeDone(m)
				return nil, true
			}
			return nil, false
		},
		rows: func(ov *operatorView, width, budget int) ([]string, string) {
			return ov.agentActions().removeRows(ov, width, budget)
		},
	})
}

// opRemoveFlow is opAgentFlow plus the reason and the retyped id.
type opRemoveFlow struct {
	opAgentFlow
	reason    []rune
	reasonErr string
	// field is the focused input on the prompt: 0 the id, 1 the reason.
	field int
	// retype is the id typed again on the confirmation screen.
	retype     []rune
	confirmErr string
}

func (f *opRemoveFlow) open() {
	f.openPrompt()
	f.reasonErr, f.retype, f.confirmErr = "", nil, ""
}

// typedReason is the reason as typed; it is sent unmodified.
func (f *opRemoveFlow) typedReason() string { return string(f.reason) }

// removeKeyFor is what the held idempotency key is issued for: the id and
// the reason together, NUL-separated (neither can contain a NUL).
func removeKeyFor(id, reason string) string { return id + "\x00" + reason }

// removeReasonProblem pre-checks a removal reason with the bus's rule
// (client.MaxRemoveReasonLen bytes of UTF-8, no C0, DEL or C1 control
// character) and additionally refuses a blank one. "" when it passes.
func removeReasonProblem(s string) string {
	switch {
	case strings.TrimSpace(s) == "":
		return "type a reason: it is required, and the bus logs it with your operator id"
	case len(s) > client.MaxRemoveReasonLen:
		return fmt.Sprintf("the reason is %d bytes; the bus accepts at most %d", len(s), client.MaxRemoveReasonLen)
	case !utf8.ValidString(s):
		return "the reason is not valid UTF-8"
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f || (c >= 0x80 && c < 0xa0) {
			return "the reason contains a control character; the bus refuses it"
		}
	}
	return ""
}

type opRemoveAgentMsg struct {
	id, reason, key string
	res             client.OperatorAgentRemoved
	err             error
}

// keyRemove handles the prompt (id and reason) and the retype confirmation.
func (st *opAgentState) keyRemove(ov *operatorView, k tea.KeyMsg) tea.Cmd {
	f := &st.rm
	// A picked id moves the focus to the reason, the next field to fill.
	if cmd, ok := st.keyPicker(ov, &f.opAgentFlow, k, func() { f.field = 1 }); ok {
		return cmd
	}
	if f.screen == opAgentConfirm {
		switch k.String() {
		case "esc":
			f.screen, f.retype, f.confirmErr = opAgentInput, nil, ""
			return nil
		case "enter":
			if string(f.retype) != f.typedID() {
				f.confirmErr = "the id typed again does not match the id to remove; nothing was sent"
				return nil
			}
			f.screen, f.retype, f.confirmErr = opAgentInput, nil, ""
			return st.sendRemove(ov)
		}
		f.retype = editRunes(f.retype, k, opMaxAgentIDInput)
		f.confirmErr = ""
		return nil
	}
	switch k.String() {
	case "esc":
		f.screen, f.idErr, f.reasonErr = opAgentOff, "", ""
		return nil
	case "tab", "shift+tab", "up", "down":
		f.field = 1 - f.field
		return nil
	case "enter":
		if f.sending {
			return nil
		}
		f.idErr = agentIDProblem(f.typedID())
		f.reasonErr = removeReasonProblem(f.typedReason())
		switch {
		case f.idErr != "":
			f.field = 0
		case f.reasonErr != "":
			f.field = 1
		default:
			f.screen, f.retype, f.confirmErr = opAgentConfirm, nil, ""
		}
		return nil
	}
	if f.sending {
		return nil // the inputs are frozen while their request is outstanding
	}
	if f.field == 0 {
		f.id = editRunes(f.id, k, opMaxAgentIDInput)
		f.idErr = ""
	} else {
		f.reason = editRunes(f.reason, k, client.MaxRemoveReasonLen)
		f.reasonErr = ""
	}
	return nil
}

func (st *opAgentState) sendRemove(ov *operatorView) tea.Cmd {
	f := &st.rm
	if f.sending {
		return nil
	}
	if st.remove == nil {
		f.outcome = "removing an agent is not available on this view. Nothing was sent."
		return nil
	}
	id, reason := f.typedID(), f.typedReason()
	// Checked at Enter; re-checked at send.
	if p := agentIDProblem(id); p != "" {
		f.idErr, f.field = p, 0
		return nil
	}
	if p := removeReasonProblem(reason); p != "" {
		f.reasonErr, f.field = p, 1
		return nil
	}
	key, err := f.requestKey(removeKeyFor(id, reason))
	if err != nil {
		f.outcome = "could not generate an idempotency key: " + opSafe(err.Error()) + ". Nothing was sent."
		return nil
	}
	f.sending = true
	f.outcome = "removing " + opSafe(id) + "…"
	remove, parent := st.remove, ov.ctx
	return func() tea.Msg {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, opCallTimeout)
		defer cancel()
		res, err := remove(ctx, id, reason, key)
		return opRemoveAgentMsg{id: id, reason: reason, key: key, res: res, err: err}
	}
}

// removeDone renders the bus's answer next to the agent it is about. The key
// is held only when the answer was inconclusive.
func (st *opAgentState) removeDone(msg opRemoveAgentMsg) {
	f := &st.rm
	f.sending = false
	id := opSafe(msg.id)
	keep := false
	var ce *client.Error
	rejected := func(code string) bool {
		return errors.As(msg.err, &ce) && ce.Kind == client.KindRejected && ce.Code == code
	}
	at := func(r client.OperatorAgentRemoved) string {
		return r.RemovedAt.UTC().Format("2006-01-02 15:04:05Z")
	}
	// swept reports sessions the bus dropped on an already-removed answer: an
	// earlier tombstone whose session sweep never ran is swept on this path
	// (internal/auth removeagent.go), so the count can be nonzero although
	// the roster write was a no-op (TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT).
	swept := func(who string) string {
		if msg.res.SessionsDropped <= 0 {
			return ""
		}
		return fmt.Sprintf(" %s dropped %d session(s) the agent still held.", who, msg.res.SessionsDropped)
	}
	switch {
	case msg.err == nil && msg.res.Replayed && msg.res.AlreadyRemoved:
		f.outcome = "agent " + id + ": this is a replay of an earlier attempt of this request whose answer was lost. " +
			"That earlier attempt found the agent had already left the roster at " + at(msg.res) +
			" (an earlier removal or its own leave); the bus wrote nothing." + swept("That attempt") + " Nothing more was changed."
	case msg.err == nil && msg.res.Replayed:
		f.outcome = "agent " + id + ": ALREADY removed by an earlier attempt of this request whose answer was lost (removed at " +
			at(msg.res) + fmt.Sprintf(", %d session(s) dropped). Nothing more was changed.", msg.res.SessionsDropped)
	case msg.err == nil && msg.res.AlreadyRemoved:
		f.outcome = "agent " + id + " had already left the roster at " + at(msg.res) +
			" (an earlier removal or its own leave). The bus wrote nothing." + swept("The bus") + " Its id stays retired."
	case msg.err == nil:
		f.outcome = "agent " + id + ": REMOVED at " + at(msg.res) + fmt.Sprintf(", %d session(s) dropped.", msg.res.SessionsDropped) +
			" It can no longer sign in. Its id is never reused: re-enrolling needs a new invite and gets a new id."
	case rejected(client.ErrorCodeAgentUnknown):
		f.outcome = "agent " + id + ": the bus has never had an agent with this id (check it against `agent-busctl agents` run by an agent on that bus). " +
			"Nothing was changed."
	case errors.Is(msg.err, client.ErrRemoveAgentKeyReused), rejected(client.ErrorCodeIdempotencyKeyReused):
		f.outcome = "agent " + id + ": the bus refused the removal because this request's idempotency key was already used for a removal " +
			"with a different agent id or reason; nothing was removed. Confirming again sends it with a new key."
	case client.KindOf(msg.err) == client.KindNetwork, client.KindOf(msg.err) == client.KindServer:
		keep = true
		e, r := opErrorText(msg.err)
		f.outcome = "agent " + id + ": the removal got no conclusive answer: " + e
		if r != "" {
			f.outcome += " -- " + r
		}
		f.outcome += ". The bus may or may not have removed it. Retry by confirming again with the same id and reason: retrying is safe -- " +
			"it carries the same idempotency key, so a removal that already happened is reported, not repeated."
	default:
		e, r := opErrorText(msg.err)
		f.outcome = "agent " + id + ": the removal was refused: " + e
		if r != "" {
			f.outcome += " -- " + r
		}
		f.outcome += ". Nothing was removed."
	}
	if !keep && f.key == msg.key {
		f.spendKey()
	}
}

// removeRows draws the pane: the last outcome first (the view cuts lines from
// the bottom on a short terminal), then the prompt or the confirmation, then
// what the action does.
func (st *opAgentState) removeRows(ov *operatorView, width, budget int) ([]string, string) {
	f := &st.rm
	bus := client.TerminalSafe(ov.conn.BusURL(), false)
	lines := []string{"remove one agent from " + bus + " -- PERMANENT"}
	if f.outcome != "" {
		lines = append(lines, wrapWidth(f.outcome, width)...)
	}
	lines = append(lines, "")
	if f.screen == opAgentPick {
		return st.pickRows(&f.opAgentFlow, lines, width, budget)
	}
	id := client.TerminalSafe(f.typedID(), false)
	reason := client.TerminalSafe(f.typedReason(), false)
	keys := "Tab next field · Enter continue · " + st.pickHint() + "Esc back"
	switch {
	case f.screen == opAgentConfirm:
		lines = append(lines, wrapWidth("REMOVE "+id+" from "+bus+"? This cannot be undone: the agent's sessions are dropped at once, "+
			"it can no longer sign in, and its id is never reused -- re-enrolling needs a new invite and gets a new id.", width)...)
		lines = append(lines, wrapWidth("reason: "+reason, width)...)
		lines = append(lines, wrapWidth("type the agent id again to confirm: "+client.TerminalSafe(string(f.retype), false)+"▌", width)...)
		if f.confirmErr != "" {
			lines = append(lines, wrapWidth("  "+f.confirmErr, width)...)
		}
		keys = "Enter remove · Esc back"
	default:
		mark := func(i int) string {
			if f.field == i {
				return "> "
			}
			return "  "
		}
		cursor := func(i int) string {
			if f.field == i {
				return "▌"
			}
			return ""
		}
		lines = append(lines, wrapWidth(mark(0)+"agent id (<bus-id>.<name>-<n>): "+id+cursor(0), width)...)
		if f.idErr != "" {
			lines = append(lines, wrapWidth("    "+f.idErr, width)...)
		}
		lines = append(lines, wrapWidth(mark(1)+fmt.Sprintf("reason (required, 1-%d bytes): ", client.MaxRemoveReasonLen)+reason+cursor(1), width)...)
		if f.reasonErr != "" {
			lines = append(lines, wrapWidth("    "+f.reasonErr, width)...)
		}
		if f.sending {
			keys = "removing… · Esc back"
		}
	}
	lines = append(lines, "")
	lines = append(lines, wrapWidth("Removes the agent from the bus's roster for good: its sessions are dropped, it cannot authenticate or "+
		"handshake again, and its id is never reissued. The bus logs the reason with your operator id; it is not stored on disk.", width)...)
	return lines, keys
}

// Picking the agent from the roster (TUI-36). See the file comment.

// opAgentPickKey opens the picker from either pane's id prompt. It is a key
// inside the c and x panes, not a home-screen key, so it needs no pane slot
// and no --help entry of its own; each prompt's key line names it.
const opAgentPickKey = "ctrl+p"

// opAgentReloadKey reloads the roster while the picker is open.
const opAgentReloadKey = "ctrl+r"

// opListAgentsFunc reads the roster of the operator's bus.
type opListAgentsFunc func(ctx context.Context) ([]client.OperatorAgent, error)

type opAgentRosterMsg struct {
	agents []client.OperatorAgent
	err    error
}

// pickHint is the prompt's key-line entry for the picker, or "" when this
// view has no roster source.
func (st *opAgentState) pickHint() string {
	if st.list == nil {
		return ""
	}
	return opAgentPickKey + " pick from the roster · "
}

// keyPicker handles the picker's keys for flow f: opening it from the id
// prompt and every key while it is open. handled false leaves the key to the
// pane. picked, when not nil, runs after an id is picked.
func (st *opAgentState) keyPicker(ov *operatorView, f *opAgentFlow, k tea.KeyMsg, picked func()) (tea.Cmd, bool) {
	switch f.screen {
	case opAgentInput:
		if k.String() != opAgentPickKey {
			return nil, false
		}
		if f.sending {
			return nil, true // the id is frozen while its request is outstanding
		}
		if st.list == nil {
			f.idErr = "picking from the roster is not available on this view; type the agent's id"
			return nil, true
		}
		f.screen, f.idErr, f.pick = opAgentPick, "", 0
		f.filter = append([]rune(nil), f.id...)
		return st.loadRoster(ov), true
	case opAgentPick:
	default:
		return nil, false
	}
	matches := st.pickMatches(string(f.filter))
	switch k.String() {
	case "esc":
		f.screen = opAgentInput
	case "up":
		if f.pick > 0 {
			f.pick--
		}
	case "down":
		if f.pick < len(matches)-1 {
			f.pick++
		}
	case "pgup":
		f.pick -= 10
		if f.pick < 0 {
			f.pick = 0
		}
	case "pgdown":
		f.pick += 10
		if f.pick > len(matches)-1 {
			f.pick = len(matches) - 1
		}
		if f.pick < 0 {
			f.pick = 0
		}
	case opAgentReloadKey:
		return st.loadRoster(ov), true
	case "enter":
		if f.pick < 0 || f.pick >= len(matches) {
			return nil, true
		}
		f.id = []rune(matches[f.pick].AgentID)
		f.idErr, f.screen = "", opAgentInput
		if picked != nil {
			picked()
		}
	default:
		// Anything else edits the filter.
		f.filter = editRunes(f.filter, k, opMaxAgentIDInput)
		f.pick = 0
	}
	return nil, true
}

// loadRoster asks the bus for its roster unless a load is already running.
func (st *opAgentState) loadRoster(ov *operatorView) tea.Cmd {
	if st.list == nil || st.rosterLoading {
		return nil
	}
	st.rosterLoading = true
	list, parent := st.list, ov.ctx
	return func() tea.Msg {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, opCallTimeout)
		defer cancel()
		agents, err := list(ctx)
		return opAgentRosterMsg{agents: agents, err: err}
	}
}

// rosterDone applies a roster answer. On a failure the previous list is
// dropped, so the picker never offers ids from an answer it cannot vouch
// for; typing the id still works.
func (st *opAgentState) rosterDone(msg opAgentRosterMsg) {
	st.rosterLoading = false
	if msg.err != nil {
		e, r := opErrorText(msg.err)
		st.rosterErr = "could not read the roster: " + e
		if r != "" {
			st.rosterErr += " -- " + r
		}
		st.roster, st.rosterLoaded = nil, false
	} else {
		st.roster, st.rosterLoaded, st.rosterErr = msg.agents, true, ""
	}
	for _, f := range []*opAgentFlow{&st.opAgentFlow, &st.rm.opAgentFlow} {
		if n := len(st.pickMatches(string(f.filter))); f.pick >= n {
			f.pick = 0
		}
	}
}

// pickMatches returns the roster entries whose id or name contains filter,
// case-insensitively, in the bus's (id) order.
func (st *opAgentState) pickMatches(filter string) []client.OperatorAgent {
	if filter == "" {
		return st.roster
	}
	needle := strings.ToLower(filter)
	var out []client.OperatorAgent
	for _, a := range st.roster {
		if strings.Contains(strings.ToLower(a.AgentID), needle) || strings.Contains(strings.ToLower(a.Name), needle) {
			out = append(out, a)
		}
	}
	return out
}

// pickRows draws the picker under head (the pane's title and outcome) within
// budget lines: the filter, the load state, then a window of matches that
// keeps the cursor visible.
func (st *opAgentState) pickRows(f *opAgentFlow, head []string, width, budget int) ([]string, string) {
	lines := append(head, wrapWidth("pick an agent -- type to filter: "+client.TerminalSafe(string(f.filter), false)+"▌", width)...)
	matches := st.pickMatches(string(f.filter))
	switch {
	case st.rosterErr != "":
		lines = append(lines, wrapWidth(st.rosterErr+". Esc returns to the prompt, where the id can be typed.", width)...)
	case st.rosterLoading && !st.rosterLoaded:
		lines = append(lines, "reading the roster…")
	case len(st.roster) == 0:
		lines = append(lines, "no agents are enrolled on this bus")
	default:
		status := fmt.Sprintf("%d of %d agent(s) match", len(matches), len(st.roster))
		if st.rosterLoading {
			status += " · reloading…"
		}
		lines = append(lines, status)
	}
	keys := "↑/↓ move · Enter use this id · " + opAgentReloadKey + " reload · Esc back"
	if len(matches) == 0 {
		return lines, keys
	}
	room := budget - len(lines)
	if room < 1 {
		room = 1
	}
	first := 0
	if f.pick >= room {
		first = f.pick - room + 1
	}
	last := first + room
	if last > len(matches) {
		last = len(matches)
	}
	for i := first; i < last; i++ {
		a := matches[i]
		mark := "  "
		if i == f.pick {
			mark = "> "
		}
		lines = append(lines, fitWidth(mark+client.TerminalSafe(a.AgentID, false)+"  "+client.TerminalSafe(a.Name, false)+
			"  enrolled "+opTime(a.EnrolledAt), width))
	}
	return lines, keys
}
