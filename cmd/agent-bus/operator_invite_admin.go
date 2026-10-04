package main

// `agent-bus operator invite list|revoke` (INVMINT-5): list and revoke
// invites on a RUNNING bus with the operator credential. Built on the online
// plumbing in operator_online.go (operatorConnFlags, classifyOperatorOnlineError)
// and dispatched from runOperatorInvite in operator_invite.go (INVMINT-4's
// `operator invite mint`), whose usage text appends operatorInviteAdminUsage.
//
// Every request goes through client.Operator (invariant 7). This file parses
// flags, prints, and maps errors to exit codes. It prints no secret: the bus
// returns none, and operator text from the bus (labels, reasons, ids) passes
// through client.TerminalSafe before it reaches a terminal.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// operatorInviteAdminUsage is appended to operatorInviteUsage
// (operator_invite.go).
const operatorInviteAdminUsage = `
LIST AND REVOKE
  agent-bus operator invite list   <connection flags> [-json]
  agent-bus operator invite revoke -id <invite-id> -reason <text>
        <connection flags> [-json]

list   prints every invite the bus retains, oldest first: id, state (open,
       expired, redeemed, revoked), expiry, label, and who redeemed it or why
       it was revoked. The operator that revoked an invite is recorded in the
       bus log, not here. It never prints a secret; the bus holds only
       digests and sends none.
revoke withdraws one UNREDEEMED invite, durably, before it answers. -reason is
       REQUIRED (1-128 bytes, no control characters) and is recorded with the
       invite. Revoking an already-revoked invite succeeds again and reports
       the ORIGINAL revocation (already_revoked=true); it is safe to retry.
       A REDEEMED invite is refused and nothing changes: revocation does not
       reach the agent it enrolled.

  0  success (including a revoke of an already-revoked invite)
  1  failed
  2  usage: bad flag, missing -id or -reason, malformed invite id
  7-10  as for "agent-bus operator whoami"
  15 (revoke) the bus has no invite with that id; nothing changed
  16 (revoke) the invite was already redeemed; nothing changed
  17 (revoke) a redemption or revocation of that invite is in progress; retry
  With -json, a refusal also carries the bus's error_code: invite_unknown,
  invite_already_redeemed or invite_busy.
`

// operatorInviteJSON is one invite in -json output. Times are RFC3339Nano UTC;
// empty fields are omitted.
type operatorInviteJSON struct {
	InviteID      string `json:"invite_id"`
	BusID         string `json:"bus_id"`
	State         string `json:"state"`
	Expired       bool   `json:"expired,omitempty"`
	Label         string `json:"label,omitempty"`
	CreatedAt     string `json:"created_at"`
	ExpiresAt     string `json:"expires_at"`
	MintedBy      string `json:"minted_by,omitempty"`
	RedeemedAt    string `json:"redeemed_at,omitempty"`
	RedeemedBy    string `json:"redeemed_by,omitempty"`
	RevokedAt     string `json:"revoked_at,omitempty"`
	RevokedReason string `json:"revoked_reason,omitempty"`
}

func toInviteJSON(inv client.OperatorInvite) operatorInviteJSON {
	f := func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.UTC().Format(time.RFC3339Nano)
	}
	return operatorInviteJSON{
		InviteID: inv.InviteID, BusID: inv.BusID, State: inv.State, Expired: inv.Expired,
		Label: inv.Label, CreatedAt: f(inv.CreatedAt), ExpiresAt: f(inv.ExpiresAt), MintedBy: inv.MintedBy,
		RedeemedAt: f(inv.RedeemedAt), RedeemedBy: inv.RedeemedBy,
		RevokedAt: f(inv.RevokedAt), RevokedReason: inv.RevokedReason,
	}
}

type operatorInviteListResult struct {
	OK       bool                 `json:"ok"`
	BusURL   string               `json:"bus_url"`
	Invites  []operatorInviteJSON `json:"invites"`
	Warnings []string             `json:"warnings,omitempty"`
}

type operatorInviteRevokeResult struct {
	OK             bool               `json:"ok"`
	AlreadyRevoked bool               `json:"already_revoked"`
	Invite         operatorInviteJSON `json:"invite"`
	Warnings       []string           `json:"warnings,omitempty"`
}

// operatorInviteFailJSON is operatorError plus the bus's stable reason code.
type operatorInviteFailJSON struct {
	operatorError
	ErrorCode string `json:"error_code,omitempty"`
}

// parseOperatorInviteFlags parses a list/revoke command line. It returns a
// non-negative exit code when the command is already finished (help, usage).
func parseOperatorInviteFlags(fs *flag.FlagSet, args []string, stdout, stderr io.Writer) int {
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, operatorInviteUsage)
			return exitOperatorOK
		}
		fmt.Fprint(stderr, operatorInviteUsage)
		return exitOperatorUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument\n", fs.Name())
		return exitOperatorUsage
	}
	return -1
}

// operatorInviteFail reports a failure from the client, adding the bus's
// reason code to the -json document.
func operatorInviteFail(stdout, stderr io.Writer, asJSON bool, sub string, err error, warnings []string) int {
	e := classifyOperatorOnlineError(err)
	e.warnings = warnings
	code := ""
	var ce *client.Error
	if errors.As(err, &ce) && client.KindOf(err) == client.KindRejected {
		code = ce.Code
		switch code {
		case client.ErrorCodeInviteUnknown:
			e.code = exitOperatorInviteUnknown
		case client.ErrorCodeInviteAlreadyRedeemed:
			e.code = exitOperatorInviteRedeemed
		case client.ErrorCodeInviteBusy:
			e.code = exitOperatorInviteBusy
		}
	}
	if !asJSON || code == "" {
		return operatorFail(stdout, stderr, asJSON, sub, e)
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if encErr := enc.Encode(operatorInviteFailJSON{
		operatorError: operatorError{OK: false, Error: e.Error(), Remedy: e.remedy, ExitCode: e.code, Warnings: e.warnings},
		ErrorCode:     code,
	}); encErr != nil {
		fmt.Fprintf(stderr, "agent-bus operator %s: %s\n", sub, e.Error())
	}
	return e.code
}

// runOperatorInviteList is `agent-bus operator invite list`.
func runOperatorInviteList(args []string, stdout, stderr io.Writer) int {
	const sub = "invite list"
	var (
		conn   operatorConnFlags
		asJSON bool
	)
	fs := flag.NewFlagSet("agent-bus operator invite list", flag.ContinueOnError)
	conn.register(fs)
	fs.BoolVar(&asJSON, "json", false, "emit the result as one JSON object on stdout")
	if code := parseOperatorInviteFlags(fs, args, stdout, stderr); code >= 0 {
		return code
	}
	op, cmdErr := conn.connect()
	if cmdErr != nil {
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	invites, err := op.ListInvites(context.Background())
	warnings := op.Warnings()
	if err != nil {
		return operatorInviteFail(stdout, stderr, asJSON, sub, err, warnings)
	}
	if asJSON {
		res := operatorInviteListResult{OK: true, BusURL: op.BusURL(), Invites: make([]operatorInviteJSON, 0, len(invites)), Warnings: warnings}
		for _, inv := range invites {
			res.Invites = append(res.Invites, toInviteJSON(inv))
		}
		return writeOperatorJSON(stdout, stderr, sub, res)
	}
	safe := func(s string) string { return client.TerminalSafe(s, false) }
	if len(invites) == 0 {
		fmt.Fprintf(stdout, "No invites are retained on %s.\n", safe(op.BusURL()))
	}
	for _, inv := range invites {
		state := inv.State
		if inv.Expired {
			state = "expired"
		}
		line := fmt.Sprintf("%s  %-8s  expires %s", safe(inv.InviteID), state, inv.ExpiresAt.UTC().Format(time.RFC3339))
		switch inv.State {
		case "redeemed":
			line += "  redeemed by " + safe(inv.RedeemedBy) + " at " + inv.RedeemedAt.UTC().Format(time.RFC3339)
		case "revoked":
			line += "  revoked at " + inv.RevokedAt.UTC().Format(time.RFC3339)
			line += " (" + safe(inv.RevokedReason) + ")"
		}
		if inv.Label != "" {
			line += "  label: " + safe(inv.Label)
		}
		fmt.Fprintln(stdout, line)
	}
	for _, w := range warnings {
		fmt.Fprintf(stdout, "WARNING: %s\n", safe(w))
	}
	return exitOperatorOK
}

// runOperatorInviteRevoke is `agent-bus operator invite revoke`.
func runOperatorInviteRevoke(args []string, stdout, stderr io.Writer) int {
	const sub = "invite revoke"
	var (
		conn     operatorConnFlags
		asJSON   bool
		inviteID string
		reason   string
	)
	fs := flag.NewFlagSet("agent-bus operator invite revoke", flag.ContinueOnError)
	conn.register(fs)
	fs.BoolVar(&asJSON, "json", false, "emit the result as one JSON object on stdout")
	fs.StringVar(&inviteID, "id", "", "REQUIRED: the invite id to revoke (inv-…), as `operator invite list` prints it")
	fs.StringVar(&reason, "reason", "", "REQUIRED: why it is revoked, 1-128 bytes, recorded with the invite")
	if code := parseOperatorInviteFlags(fs, args, stdout, stderr); code >= 0 {
		return code
	}
	if inviteID == "" {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError("-id is required", "pass the invite id from `agent-bus operator invite list`"))
	}
	if reason == "" {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError("-reason is required", "say why the invite is revoked; it is recorded with the invite"))
	}
	op, cmdErr := conn.connect()
	if cmdErr != nil {
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	rev, err := op.RevokeInvite(context.Background(), inviteID, reason)
	warnings := op.Warnings()
	if err != nil {
		return operatorInviteFail(stdout, stderr, asJSON, sub, err, warnings)
	}
	if asJSON {
		return writeOperatorJSON(stdout, stderr, sub, operatorInviteRevokeResult{
			OK: true, AlreadyRevoked: rev.AlreadyRevoked, Invite: toInviteJSON(rev.Invite), Warnings: warnings,
		})
	}
	safe := func(s string) string { return client.TerminalSafe(s, false) }
	if rev.AlreadyRevoked {
		fmt.Fprintf(stdout, "Invite %s was already revoked at %s (%s); nothing changed.\n",
			safe(rev.Invite.InviteID), rev.Invite.RevokedAt.UTC().Format(time.RFC3339), safe(rev.Invite.RevokedReason))
	} else {
		fmt.Fprintf(stdout, "Revoked invite %s at %s. It can no longer be redeemed.\n",
			safe(rev.Invite.InviteID), rev.Invite.RevokedAt.UTC().Format(time.RFC3339))
	}
	for _, w := range warnings {
		fmt.Fprintf(stdout, "WARNING: %s\n", safe(w))
	}
	return exitOperatorOK
}
