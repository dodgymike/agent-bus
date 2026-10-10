package main

// The operator view's invite list and revoke (INVMINT-11). i opens the list
// of every invite the bus retains; d revokes the selected one after a
// REQUIRED reason and an explicit y.
//
// Both actions are thin shells over client.(*Operator).ListInvites and
// RevokeInvite (INVMINT-5): no request is built here (invariant 7). The list
// carries no invite secret and no digest -- client.OperatorInvite has no field
// for either -- so nothing on this screen is a credential. Every string the
// bus chose (label, minted_by, redeemed_by, revoked_reason, the id) is passed
// through client.TerminalSafe when the list is loaded, before it is stored.
//
// Revoke has no idempotency key: the bus answers a repeat for an
// already-revoked invite with the ORIGINAL revocation and already_revoked
// set, and writes nothing, so a retry after a lost answer is safe and is
// shown as "already revoked" (invariant 10).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// opListFunc lists every invite the bus retains, oldest first.
type opListFunc func(ctx context.Context) ([]client.OperatorInvite, error)

// opRevokeFunc revokes one invite with a reason.
type opRevokeFunc func(ctx context.Context, inviteID, reason string) (client.OperatorInviteRevocation, error)

// The invites pane (TUI-32 registry, operator_panes.go): i opens it from the
// operator view's home screen when the list action is wired.
func init() {
	registerOperatorPane(operatorPane{
		key:       "i",
		legend:    "i invites",
		available: func(ov *operatorView) bool { return ov.list != nil },
		attach: func(ov *operatorView, op *client.Operator) {
			ov.list = listVia(op)
			ov.revoke = revokeVia(op)
		},
		open:      (*operatorView).openInvites,
		onScreen:  (*operatorView).inviteMode,
		handleKey: (*operatorView).keyInvites,
		handleMsg: func(ov *operatorView, msg tea.Msg) (tea.Cmd, bool) {
			switch msg := msg.(type) {
			case opInvitesMsg:
				return ov.invitesDone(msg), true
			case opRevokeMsg:
				return ov.revokeDone(msg), true
			}
			return nil, false
		},
		rows: (*operatorView).inviteRows,
	})
}

func listVia(op *client.Operator) opListFunc {
	if op == nil {
		return nil
	}
	return op.ListInvites
}

func revokeVia(op *client.Operator) opRevokeFunc {
	if op == nil {
		return nil
	}
	return op.RevokeInvite
}

type (
	opInvitesMsg struct {
		invites []client.OperatorInvite
		err     error
	}
	opRevokeMsg struct {
		id, reason string
		rev        client.OperatorInviteRevocation
		err        error
	}
)

// opInviteRow is one invite as drawn. Every field is already terminal-safe
// and bounded; id is also the value sent back to revoke, and the client only
// accepts an id of the form inv-<base32>, which TerminalSafe leaves unchanged.
type opInviteRow struct {
	id, label, state, created, expires, detail string
	open                                       bool
}

// opInviteState is the list and the revoke flow.
type opInviteState struct {
	rows    []opInviteRow // newest first
	sel     int
	loading bool
	// reload: a reload was asked for while a load was in flight (for
	// example after a revoke), so the answer of that load may predate it.
	reload   bool
	loaded   bool
	loadedAt time.Time
	listErr  string

	revID     string // the invite the reason prompt / confirmation is for
	revReason []rune // kept for revID until the bus answers it conclusively
	revErr    string // the reason prompt's validation error
	revoking  bool
	outcome   string
}

const opTimeFormat = "2006-01-02 15:04Z"

func opTime(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(opTimeFormat)
}

func opSafe(s string) string { return truncate(client.TerminalSafe(s, false), opErrMax) }

// inviteRow converts one client invite for display.
func inviteRow(inv client.OperatorInvite) opInviteRow {
	r := opInviteRow{
		id:      client.TerminalSafe(inv.InviteID, false),
		label:   truncate(client.TerminalSafe(inv.Label, false), opMaxLabelBytes),
		state:   client.TerminalSafe(inv.State, false),
		created: opTime(inv.CreatedAt),
		expires: opTime(inv.ExpiresAt),
	}
	var d []string
	if inv.MintedBy != "" {
		d = append(d, "minted by "+opSafe(inv.MintedBy)+" at "+r.created)
	} else {
		d = append(d, "minted at "+r.created)
	}
	switch inv.State {
	case "open":
		r.open = !inv.Expired
		if inv.Expired {
			r.state = "expired"
			d = append(d, "expired at "+r.expires+" (it can no longer be redeemed)")
		} else {
			d = append(d, "redeemable until "+r.expires)
		}
	case "redeemed":
		by := "an agent"
		if inv.RedeemedBy != "" {
			by = opSafe(inv.RedeemedBy)
		}
		d = append(d, "redeemed by "+by+" at "+opTime(inv.RedeemedAt))
	case "revoked":
		d = append(d, "revoked at "+opTime(inv.RevokedAt)+": "+opSafe(inv.RevokedReason))
	}
	r.detail = strings.Join(d, " · ")
	return r
}

func (ov *operatorView) selectedInvite() (opInviteRow, bool) {
	if ov.inv.sel < 0 || ov.inv.sel >= len(ov.inv.rows) {
		return opInviteRow{}, false
	}
	return ov.inv.rows[ov.inv.sel], true
}

// openInvites shows the invite list and loads it.
func (ov *operatorView) openInvites() tea.Cmd {
	ov.mode = opInvites
	ov.notice = ""
	return ov.loadInvites()
}

func (ov *operatorView) loadInvites() tea.Cmd {
	if ov.list == nil {
		return nil
	}
	if ov.inv.loading {
		ov.inv.reload = true
		return nil
	}
	ov.inv.loading = true
	list, parent := ov.list, ov.ctx
	return func() tea.Msg {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, opCallTimeout)
		defer cancel()
		invs, err := list(ctx)
		return opInvitesMsg{invites: invs, err: err}
	}
}

// invitesDone applies a list answer. If a reload was asked for while it was
// in flight, the answer may predate that change (a revoke, say), so it is
// applied and the list is asked for again.
func (ov *operatorView) invitesDone(msg opInvitesMsg) tea.Cmd {
	ov.inv.loading = false
	ov.applyInvites(msg)
	if ov.inv.reload {
		ov.inv.reload = false
		return ov.loadInvites()
	}
	return nil
}

func (ov *operatorView) applyInvites(msg opInvitesMsg) {
	if msg.err != nil {
		e, r := opErrorText(msg.err)
		ov.inv.listErr = "could not list invites: " + e
		if r != "" {
			ov.inv.listErr += " -- " + r
		}
		if len(ov.inv.rows) > 0 {
			ov.inv.listErr += ". Showing the list loaded at " + ov.inv.loadedAt.UTC().Format("15:04:05Z") + "; r reloads"
		}
		return
	}
	keep := ""
	if r, ok := ov.selectedInvite(); ok {
		keep = r.id
	}
	rows := make([]opInviteRow, 0, len(msg.invites))
	for i := len(msg.invites) - 1; i >= 0; i-- {
		rows = append(rows, inviteRow(msg.invites[i]))
	}
	ov.inv.rows, ov.inv.sel = rows, 0
	for i, r := range rows {
		if r.id == keep {
			ov.inv.sel = i
		}
	}
	ov.inv.listErr, ov.inv.loaded, ov.inv.loadedAt = "", true, time.Now()
}

// revokeReasonProblem checks a revoke reason the way the bus will: 1 to
// client.MaxInviteRevokeReasonLen bytes of UTF-8 with no control characters.
// It also refuses an all-blank reason, which says nothing.
func revokeReasonProblem(s string) string {
	switch {
	case strings.TrimSpace(s) == "":
		return "a reason is required: say why the invite is being revoked, for example \"leaked in chat\""
	case len(s) > client.MaxInviteRevokeReasonLen:
		return fmt.Sprintf("the reason is %d bytes; at most %d bytes are allowed", len(s), client.MaxInviteRevokeReasonLen)
	case !utf8.ValidString(s):
		return "the reason is not valid UTF-8"
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f || (c >= 0x80 && c < 0xa0) {
			return "the reason contains a control character; use printable text only"
		}
	}
	return ""
}

func (ov *operatorView) sendRevoke() tea.Cmd {
	if ov.revoke == nil || ov.inv.revoking {
		return nil
	}
	id, reason := ov.inv.revID, strings.TrimSpace(string(ov.inv.revReason))
	ov.inv.revoking = true
	ov.inv.outcome = "revoking invite " + id + "…"
	revoke, parent := ov.revoke, ov.ctx
	return func() tea.Msg {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, opCallTimeout)
		defer cancel()
		rev, err := revoke(ctx, id, reason)
		return opRevokeMsg{id: id, reason: reason, rev: rev, err: err}
	}
}

// revokeDone records the outcome and reloads the list so it shows the bus's
// current state. The reason is kept only when retrying the same revoke makes
// sense (busy, or no conclusive answer).
func (ov *operatorView) revokeDone(msg opRevokeMsg) tea.Cmd {
	ov.inv.revoking = false
	id := opSafe(msg.id)
	keepReason := false
	var ce *client.Error
	isCode := func(code string) bool {
		return errors.As(msg.err, &ce) && ce.Code == code && ce.Kind == client.KindRejected
	}
	switch {
	case msg.err == nil && !msg.rev.AlreadyRevoked:
		ov.inv.outcome = "REVOKED invite " + id + " (reason: " + opSafe(msg.reason) + "). It can no longer be redeemed."
	case msg.err == nil:
		ov.inv.outcome = "invite " + id + " was ALREADY revoked at " + opTime(msg.rev.Invite.RevokedAt) +
			" with reason \"" + opSafe(msg.rev.Invite.RevokedReason) + "\" -- by an earlier attempt whose answer was lost, or by another operator. " +
			"Nothing was changed and your reason was not recorded."
	case isCode(client.ErrorCodeInviteUnknown):
		ov.inv.outcome = "the bus has no invite " + id + " (never minted on this bus, or past its retention window). Nothing was changed."
	case isCode(client.ErrorCodeInviteAlreadyRedeemed):
		ov.inv.outcome = "invite " + id + " was already REDEEMED, so it cannot be revoked: revoking it would not affect the agent it enrolled, which keeps its access " +
			"(removing an enrolled agent is a separate operation). Nothing was changed."
	case isCode(client.ErrorCodeInviteBusy):
		keepReason = true
		ov.inv.outcome = "a redemption or revocation of invite " + id + " is in progress on the bus; this attempt changed nothing. " +
			"Retry in a moment: d, Enter, y (the reason is kept)."
	case client.KindOf(msg.err) == client.KindNetwork, client.KindOf(msg.err) == client.KindServer:
		keepReason = true
		e, r := opErrorText(msg.err)
		ov.inv.outcome = "revoke of invite " + id + " got no conclusive answer: " + e
		if r != "" {
			ov.inv.outcome += " -- " + r
		}
		ov.inv.outcome += ". The bus may or may not have revoked it; retry with d, Enter, y (the reason is kept): " +
			"retrying is safe, and an invite this attempt did revoke answers as already revoked."
	default:
		e, r := opErrorText(msg.err)
		ov.inv.outcome = "revoke of invite " + id + " refused: " + e
		if r != "" {
			ov.inv.outcome += " -- " + r
		}
	}
	if !keepReason && ov.inv.revID == msg.id {
		ov.inv.revReason = nil
	}
	return ov.loadInvites()
}

// keyInvites handles keys in the list, the reason prompt and the
// confirmation. handled is false only for q in the list, the global quit.
func (ov *operatorView) keyInvites(k tea.KeyMsg) (tea.Cmd, bool) {
	switch ov.mode {
	case opRevokeReason:
		switch k.String() {
		case "esc":
			// Cancelling the prompt discards what was typed.
			ov.mode, ov.inv.revErr, ov.inv.revReason = opInvites, "", nil
		case "enter":
			if p := revokeReasonProblem(strings.TrimSpace(string(ov.inv.revReason))); p != "" {
				ov.inv.revErr = p
				return nil, true
			}
			ov.inv.revErr, ov.mode = "", opRevokeConfirm
		default:
			ov.inv.revReason = editRunes(ov.inv.revReason, k, client.MaxInviteRevokeReasonLen)
		}
		return nil, true
	case opRevokeConfirm:
		switch k.String() {
		case "y":
			ov.mode = opInvites
			return ov.sendRevoke(), true
		case "n", "esc":
			ov.mode = opInvites
		}
		return nil, true
	}
	switch k.String() {
	case "up", "k":
		if ov.inv.sel > 0 {
			ov.inv.sel--
		}
	case "down", "j":
		if ov.inv.sel < len(ov.inv.rows)-1 {
			ov.inv.sel++
		}
	case "pgup":
		ov.inv.sel = max0(ov.inv.sel - 10)
	case "pgdown":
		if ov.inv.sel = ov.inv.sel + 10; ov.inv.sel > len(ov.inv.rows)-1 {
			ov.inv.sel = max0(len(ov.inv.rows) - 1)
		}
	case "home", "g":
		ov.inv.sel = 0
	case "end", "G":
		ov.inv.sel = max0(len(ov.inv.rows) - 1)
	case "r":
		return ov.loadInvites(), true
	case "d":
		r, ok := ov.selectedInvite()
		switch {
		case ov.revoke == nil || !ok:
		case ov.inv.revoking:
			ov.inv.outcome = "a revocation is in flight; wait for its answer"
		default:
			if ov.inv.revID != r.id {
				ov.inv.revReason = nil
			}
			ov.inv.revID, ov.inv.revErr, ov.mode = r.id, "", opRevokeReason
		}
	case "esc":
		ov.mode = opBrowse
	case "q":
		return nil, false
	}
	return nil, true
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}

// wrapWidth splits s into lines of at most width runes, breaking at spaces
// where it can.
func wrapWidth(s string, width int) []string {
	if width <= 0 {
		return []string{s}
	}
	var out []string
	for {
		r := []rune(s)
		if len(r) <= width {
			return append(out, s)
		}
		cut := width
		for i := width; i > width/2; i-- {
			if r[i] == ' ' {
				cut = i
				break
			}
		}
		out = append(out, string(r[:cut]))
		s = strings.TrimLeft(string(r[cut:]), " ")
	}
}

// inviteRows draws the list in budget lines: a status block, then a window
// of rows that always contains the selection.
func (ov *operatorView) inviteRows(width, budget int) ([]string, string) {
	bus := client.TerminalSafe(ov.conn.BusURL(), false)
	var lines []string
	switch {
	case !ov.inv.loaded && ov.inv.loading:
		lines = append(lines, "loading invites from "+bus+"…")
	case !ov.inv.loaded:
		lines = append(lines, "invites on "+bus+": not loaded")
	default:
		open := 0
		for _, r := range ov.inv.rows {
			if r.open {
				open++
			}
		}
		head := fmt.Sprintf("invites on %s: %d invites, %d redeemable · loaded %s", bus, len(ov.inv.rows), open, ov.inv.loadedAt.UTC().Format("15:04:05Z"))
		if ov.inv.loading {
			head += " · reloading…"
		}
		lines = append(lines, head)
	}
	if ov.inv.listErr != "" {
		lines = append(lines, wrapWidth(ov.inv.listErr, width)...)
	}
	if ov.inv.outcome != "" {
		lines = append(lines, wrapWidth(ov.inv.outcome, width)...)
	}
	lines = append(lines, "")

	keys := "↑/↓ select · d revoke · r reload · Esc back · q quit"
	sel, hasSel := ov.selectedInvite()
	switch ov.mode {
	case opRevokeReason:
		// Name the invite the revoke is FOR (revID), not the selection,
		// which a reload can move.
		head := "revoke invite " + ov.inv.revID
		for _, r := range ov.inv.rows {
			if r.id == ov.inv.revID {
				head += " (" + r.state + ", label \"" + r.label + "\")"
				break
			}
		}
		lines = append(lines, head,
			fmt.Sprintf("  reason (required, 1-%d bytes): ", client.MaxInviteRevokeReasonLen)+client.TerminalSafe(string(ov.inv.revReason), false)+"▌")
		if ov.inv.revErr != "" {
			lines = append(lines, "  "+ov.inv.revErr)
		}
		keys = "Enter continue · Esc cancel"
	case opRevokeConfirm:
		lines = append(lines, wrapWidth("REVOKE invite "+ov.inv.revID+" with reason \""+client.TerminalSafe(strings.TrimSpace(string(ov.inv.revReason)), false)+
			"\"? Once revoked it can never be redeemed. An agent already enrolled with it is not affected.", width)...)
		keys = "y revoke · n/Esc cancel"
	default:
		if hasSel {
			lines = append(lines, wrapWidth("selected "+sel.id+": "+sel.detail, width)...)
		} else if ov.inv.loaded {
			lines = append(lines, "the bus retains no invites; m in the operator view mints one")
		}
	}
	if len(ov.inv.rows) == 0 {
		return lines, keys
	}
	lines = append(lines, "", fmt.Sprintf("  %-36s %-9s %-17s %s", "INVITE", "STATE", "EXPIRES", "LABEL"))
	window := budget - len(lines)
	if window < 1 {
		window = 1
	}
	top := 0
	if ov.inv.sel >= window {
		top = ov.inv.sel - window + 1
	}
	for i := top; i < len(ov.inv.rows) && i < top+window; i++ {
		r := ov.inv.rows[i]
		mark := "  "
		if i == ov.inv.sel {
			mark = "> "
		}
		lines = append(lines, fmt.Sprintf("%s%-36s %-9s %-17s %s", mark, r.id, r.state, r.expires, r.label))
	}
	return lines, keys
}

// inviteMode reports whether the invite list or its revoke flow is on screen.
// The view draws it only with a connection (operatorView.render); the list is
// only ever opened from a configured view.
func (ov *operatorView) inviteMode() bool {
	return ov.mode == opInvites || ov.mode == opRevokeReason || ov.mode == opRevokeConfirm
}
