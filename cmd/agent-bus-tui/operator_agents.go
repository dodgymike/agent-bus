package main

// Operator actions on ONE ENROLLED AGENT, in the operator view (TUI-34). c
// opens the clear-sessions pane: the operator TYPES the agent's fully
// qualified id, the TUI checks its shape, asks for an explicit y, and calls
// client.(*Operator).ClearAgentSessions (AUTH-7). Removing an agent (ADMIN-11,
// TUI-33) is expected to register a second pane in this file and reuse the id
// prompt, the id check and the confirmation (opAgentFlow, agentIDProblem).
//
// Nothing here builds a request (invariant 7): the client package does. The
// id is typed rather than picked from a list because the operator view has no
// roster of its own (the participant roster is the AGENT identity's view, of
// possibly another bus), and because typing the whole id is the confirmation
// that the operator means that agent.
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
			if m, ok := msg.(opClearSessionsMsg); ok {
				ov.agentActions().clearDone(m)
				return nil, true
			}
			return nil, false
		},
		rows: func(ov *operatorView, width, budget int) ([]string, string) {
			return ov.agentActions().clearRows(ov, width)
		},
	})
}

// opAgentScreen is which part of an agent action is on screen.
type opAgentScreen int

const (
	opAgentOff     opAgentScreen = iota // the pane is not on screen
	opAgentInput                        // typing the agent id
	opAgentConfirm                      // the y/n confirmation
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
func (st *opAgentState) clearRows(ov *operatorView, width int) ([]string, string) {
	bus := client.TerminalSafe(ov.conn.BusURL(), false)
	lines := []string{"clear one agent's sessions on " + bus}
	if st.outcome != "" {
		lines = append(lines, wrapWidth(st.outcome, width)...)
	}
	lines = append(lines, "")
	id := client.TerminalSafe(st.typedID(), false)
	keys := "Enter continue · Esc back"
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
