package main

// `agent-bus operator agent <verb>` (AUTH-7): operator actions on ONE enrolled
// agent of a RUNNING bus, with the operator credential. Built on the online
// plumbing in operator_online.go (operatorConnFlags,
// classifyOperatorOnlineError) and dispatched from runOperatorCommand in
// operator.go. AUTH-7 added `clear-sessions`; ADMIN-11 adds `remove`.
// Neither verb ever prompts: confirmation belongs to the TUI (invariant 7).
//
// Every request goes through client.Operator (invariant 7). This file parses
// flags, prints, and maps errors to exit codes. It prints no token: the bus
// returns counts only.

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

const operatorAgentUsage = `agent-bus operator agent — act on ONE enrolled agent of the RUNNING bus, as an operator

USAGE
  agent-bus operator agent list <connection flags> [-json]
  agent-bus operator agent clear-sessions -id <bus-id>.<name>-<n>
        [-idempotency-key <key>] <connection flags> [-json]
  agent-bus operator agent remove -id <bus-id>.<name>-<n> -reason <text>
        [-idempotency-key <key>] <connection flags> [-json]
  agent-bus operator agent remove <bus-id>.<name>-<n> -reason <text> ...
        (the id may be given as the first argument instead of -id)

  <connection flags> are whoami's: -bus-url, -bus-fingerprint (repeatable),
  -operator-id, -identity-dir, -timeout, each with its AGENT_BUS_OPERATOR_*
  environment fallback (see: agent-bus operator -h).

list   prints every agent enrolled on the bus, sorted by id: its FULLY-
       QUALIFIED id (the value -id takes), the name it enrolled under, and
       when the bus accepted the enrolment. Metadata only: no key, certificate
       or session is sent. It writes nothing on the bus.

clear-sessions drops every active session and pending challenge of the agent,
       at once, without restarting the bus. Use it when an agent is refused at
       its per-agent session cap ("holds 32 active sessions"). The agent stays
       ENROLLED: its next request with an old token is refused 401, and it
       handshakes again with its own key. Nothing else on the bus is affected.
       -id is the FULLY-QUALIFIED agent id (invariant 2); a bare name is
       refused. Clearing an agent that holds no sessions succeeds and reports
       0. The clear is sent under an idempotency key (generated unless given,
       and printed back); repeating the command with the SAME key returns the
       original counts with replayed=true and clears nothing again. The bus
       logs the operator id, the agent id and the counts; it never logs a
       token. A request the agent had already started (a parked wait) runs to
       completion.

remove REMOVES the agent from the bus's roster, durably, without restarting
       the bus. The removal is written and fsynced before the command reports
       success. The agent's sessions are dropped at once: its next request is
       refused 401 and it cannot handshake again. Its id is NEVER reissued; to
       bring it back it needs a new invite and gets a new id. Messages already
       addressed to it are not delivered to anyone. -reason (1-128 bytes, no
       control characters) is REQUIRED; the bus logs it with your operator id
       and the agent id, and does not store it on disk. Repeating the command
       with the SAME idempotency key returns the original result with
       replayed=true. Removing an agent that already left (removed earlier, or
       left by itself) succeeds with already_removed=true and the original
       removal time. This command never asks for confirmation.

EXIT CODES
  0  success (including 0 sessions cleared, a replayed clear or removal, an
     agent that was already removed, and an empty roster)
  1  failed (including the bus refusing at capacity: retry later; and, for
     list, a bus that predates the list route)
  2  usage: bad flag, missing or unqualified id, missing or bad -reason,
     malformed idempotency key
  7-10  as for "agent-bus operator whoami"
  18 the bus has no enrolled agent with that id (remove: has never had one);
     nothing changed
  19 the idempotency key was already used for a different agent (remove: or a
     different reason); nothing changed
  With -json, a refusal also carries the bus's error_code: agent_unknown or
  idempotency_key_reused, and every result and failure carries idempotency_key.
`

// runOperatorAgent dispatches `agent-bus operator agent <verb>`.
func runOperatorAgent(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, operatorAgentUsage)
		return exitOperatorUsage
	}
	switch args[0] {
	case "list":
		return runOperatorAgentList(args[1:], stdout, stderr)
	case "clear-sessions":
		return runOperatorAgentClearSessions(args[1:], stdout, stderr)
	case "remove":
		return runOperatorAgentRemove(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, operatorAgentUsage)
		return exitOperatorOK
	default:
		fmt.Fprintf(stderr, "agent-bus operator agent: unknown subcommand %q\n\n", client.TerminalSafe(args[0], false))
		fmt.Fprint(stderr, operatorAgentUsage)
		return exitOperatorUsage
	}
}

// operatorAgentJSON is one agent in `operator agent list -json`.
type operatorAgentJSON struct {
	AgentID    string `json:"agent_id"`
	Name       string `json:"name"`
	EnrolledAt string `json:"enrolled_at"`
}

// operatorAgentListResult is `operator agent list -json`'s success shape.
type operatorAgentListResult struct {
	OK       bool                `json:"ok"`
	BusURL   string              `json:"bus_url"`
	Count    int                 `json:"count"`
	Agents   []operatorAgentJSON `json:"agents"`
	Warnings []string            `json:"warnings,omitempty"`
}

// runOperatorAgentList is `agent-bus operator agent list` (TUI-36).
func runOperatorAgentList(args []string, stdout, stderr io.Writer) int {
	const sub = "agent list"
	var (
		conn   operatorConnFlags
		asJSON bool
	)
	fs := flag.NewFlagSet("agent-bus operator agent list", flag.ContinueOnError)
	conn.register(fs)
	fs.BoolVar(&asJSON, "json", false, "emit the result as one JSON object on stdout")
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, operatorAgentUsage)
			return exitOperatorOK
		}
		fmt.Fprint(stderr, operatorAgentUsage)
		return exitOperatorUsage
	}
	if fs.NArg() > 0 {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError("unexpected argument", "list takes only the connection flags and -json"))
	}
	op, cmdErr := conn.connect()
	if cmdErr != nil {
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	agents, err := op.ListAgents(context.Background())
	warnings := op.Warnings()
	if err != nil {
		e := classifyOperatorOnlineError(err)
		e.warnings = warnings
		return operatorFail(stdout, stderr, asJSON, sub, e)
	}
	if asJSON {
		res := operatorAgentListResult{OK: true, BusURL: op.BusURL(), Count: len(agents), Agents: make([]operatorAgentJSON, 0, len(agents)), Warnings: warnings}
		for _, a := range agents {
			res.Agents = append(res.Agents, operatorAgentJSON{AgentID: a.AgentID, Name: a.Name, EnrolledAt: a.EnrolledAt.UTC().Format(time.RFC3339Nano)})
		}
		return writeOperatorJSON(stdout, stderr, sub, res)
	}
	safe := func(s string) string { return client.TerminalSafe(s, false) }
	if len(agents) == 0 {
		fmt.Fprintf(stdout, "No agents are enrolled on %s.\n", safe(op.BusURL()))
	}
	for _, a := range agents {
		fmt.Fprintf(stdout, "%s  name %s  enrolled %s\n", safe(a.AgentID), safe(a.Name), a.EnrolledAt.UTC().Format(time.RFC3339))
	}
	for _, w := range warnings {
		fmt.Fprintf(stdout, "WARNING: %s\n", safe(w))
	}
	return exitOperatorOK
}

// operatorClearSessionsResult is `operator agent clear-sessions -json`'s
// success shape. It carries counts, never a token.
type operatorClearSessionsResult struct {
	OK                       bool     `json:"ok"`
	BusURL                   string   `json:"bus_url"`
	AgentID                  string   `json:"agent_id"`
	ActiveSessionsCleared    int      `json:"active_sessions_cleared"`
	PendingChallengesCleared int      `json:"pending_challenges_cleared"`
	ClearedAt                string   `json:"cleared_at"`
	Replayed                 bool     `json:"replayed"`
	IdempotencyKey           string   `json:"idempotency_key"`
	Warnings                 []string `json:"warnings,omitempty"`
}

// operatorAgentFailJSON is operatorError plus the bus's stable reason code and
// the idempotency key the clear was sent under.
type operatorAgentFailJSON struct {
	operatorError
	ErrorCode      string `json:"error_code,omitempty"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
}

// operatorAgentFail reports a client failure, mapping the per-agent reason
// codes onto exits 18 and 19.
func operatorAgentFail(stdout, stderr io.Writer, asJSON bool, sub string, err error, warnings []string) int {
	e := classifyOperatorOnlineError(err)
	e.warnings = warnings
	code := ""
	var ce *client.Error
	if errors.As(err, &ce) && client.KindOf(err) == client.KindRejected {
		switch ce.Code {
		case client.ErrorCodeAgentUnknown:
			code, e.code = ce.Code, exitOperatorAgentUnknown
		case client.ErrorCodeIdempotencyKeyReused:
			code, e.code = ce.Code, exitOperatorAgentKeyReused
		}
	}
	key := client.IdempotencyKeyOf(err)
	if !asJSON || (code == "" && key == "") {
		if !asJSON && key != "" && e.code != exitOperatorUsage {
			e.remedy += " (idempotency key: " + key + ")"
		}
		return operatorFail(stdout, stderr, asJSON, sub, e)
	}
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if encErr := enc.Encode(operatorAgentFailJSON{
		operatorError:  operatorError{OK: false, Error: e.Error(), Remedy: e.remedy, ExitCode: e.code, Warnings: e.warnings},
		ErrorCode:      code,
		IdempotencyKey: key,
	}); encErr != nil {
		fmt.Fprintf(stderr, "agent-bus operator %s: %s\n", sub, e.Error())
	}
	return e.code
}

// runOperatorAgentClearSessions is `agent-bus operator agent clear-sessions`.
func runOperatorAgentClearSessions(args []string, stdout, stderr io.Writer) int {
	const sub = "agent clear-sessions"
	var (
		conn    operatorConnFlags
		asJSON  bool
		agentID string
		key     string
	)
	fs := flag.NewFlagSet("agent-bus operator agent clear-sessions", flag.ContinueOnError)
	conn.register(fs)
	fs.BoolVar(&asJSON, "json", false, "emit the result as one JSON object on stdout")
	fs.StringVar(&agentID, "id", "", "REQUIRED: the fully-qualified agent id, <bus-id>.<name>-<n>")
	fs.StringVar(&key, "idempotency-key", "", "the key to send the clear under (1-128 bytes of [A-Za-z0-9._-]); generated when omitted")
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, operatorAgentUsage)
			return exitOperatorOK
		}
		fmt.Fprint(stderr, operatorAgentUsage)
		return exitOperatorUsage
	}
	if fs.NArg() > 0 {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError("unexpected argument", "pass the agent id as -id"))
	}
	if agentID == "" {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError("-id is required", "pass the fully-qualified agent id, <bus-id>.<name>-<n>"))
	}
	op, cmdErr := conn.connect()
	if cmdErr != nil {
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	res, err := op.ClearAgentSessions(context.Background(), agentID, key)
	warnings := op.Warnings()
	if err != nil {
		return operatorAgentFail(stdout, stderr, asJSON, sub, err, warnings)
	}
	at := res.ClearedAt.UTC().Format(time.RFC3339Nano)
	if asJSON {
		return writeOperatorJSON(stdout, stderr, sub, operatorClearSessionsResult{
			OK: true, BusURL: op.BusURL(), AgentID: res.AgentID,
			ActiveSessionsCleared: res.ActiveSessionsCleared, PendingChallengesCleared: res.PendingChallengesCleared,
			ClearedAt: at, Replayed: res.Replayed, IdempotencyKey: res.IdempotencyKey, Warnings: warnings,
		})
	}
	safe := func(s string) string { return client.TerminalSafe(s, false) }
	if res.Replayed {
		fmt.Fprintf(stdout, "Sessions of %s were already cleared at %s under idempotency key %s (%d active, %d pending); nothing more was cleared.\n",
			safe(res.AgentID), at, safe(res.IdempotencyKey), res.ActiveSessionsCleared, res.PendingChallengesCleared)
	} else {
		fmt.Fprintf(stdout, "Cleared %d active session(s) and %d pending challenge(s) of %s at %s. The agent stays enrolled and must handshake again.\n",
			res.ActiveSessionsCleared, res.PendingChallengesCleared, safe(res.AgentID), at)
		fmt.Fprintf(stdout, "idempotency key: %s\n", safe(res.IdempotencyKey))
	}
	for _, w := range warnings {
		fmt.Fprintf(stdout, "WARNING: %s\n", safe(w))
	}
	return exitOperatorOK
}

// operatorRemoveAgentResult is `operator agent remove -json`'s success shape.
type operatorRemoveAgentResult struct {
	OK              bool     `json:"ok"`
	BusURL          string   `json:"bus_url"`
	AgentID         string   `json:"agent_id"`
	RemovedAt       string   `json:"removed_at"`
	SessionsDropped int      `json:"sessions_dropped"`
	AlreadyRemoved  bool     `json:"already_removed"`
	Replayed        bool     `json:"replayed"`
	IdempotencyKey  string   `json:"idempotency_key"`
	Warnings        []string `json:"warnings,omitempty"`
}

// runOperatorAgentRemove is `agent-bus operator agent remove`. It never
// prompts.
func runOperatorAgentRemove(args []string, stdout, stderr io.Writer) int {
	const sub = "agent remove"
	var (
		conn    operatorConnFlags
		asJSON  bool
		agentID string
		reason  string
		key     string
	)
	fs := flag.NewFlagSet("agent-bus operator agent remove", flag.ContinueOnError)
	conn.register(fs)
	fs.BoolVar(&asJSON, "json", false, "emit the result as one JSON object on stdout")
	fs.StringVar(&agentID, "id", "", "the fully-qualified agent id, <bus-id>.<name>-<n> (or give it as the first argument)")
	fs.StringVar(&reason, "reason", "", "REQUIRED: why the agent is removed (1-128 bytes, no control characters); logged by the bus, not stored")
	fs.StringVar(&key, "idempotency-key", "", "the key to send the removal under (1-128 bytes of [A-Za-z0-9._-]); generated when omitted")
	fs.SetOutput(stderr)
	fs.Usage = func() {}

	// The id may come first, before the flags: `remove <id> -reason x`. The
	// flag package stops at the first non-flag argument, so take it here.
	positional := ""
	if len(args) > 0 && args[0] != "" && args[0][0] != '-' {
		positional, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, operatorAgentUsage)
			return exitOperatorOK
		}
		fmt.Fprint(stderr, operatorAgentUsage)
		return exitOperatorUsage
	}
	if fs.NArg() > 0 {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError("unexpected argument", "pass the agent id once, as -id or as the first argument, and every other value as a flag"))
	}
	if positional != "" {
		if agentID != "" {
			return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError("the agent id was given twice", "pass it as -id or as the first argument, not both"))
		}
		agentID = positional
	}
	if agentID == "" {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError("the agent id is required", "pass the fully-qualified agent id, <bus-id>.<name>-<n>"))
	}
	if reason == "" {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError("-reason is required", "say why the agent is removed; the bus logs it with your operator id"))
	}
	op, cmdErr := conn.connect()
	if cmdErr != nil {
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	res, err := op.RemoveAgent(context.Background(), agentID, reason, key)
	warnings := op.Warnings()
	if err != nil {
		return operatorAgentFail(stdout, stderr, asJSON, sub, err, warnings)
	}
	at := res.RemovedAt.UTC().Format(time.RFC3339Nano)
	if asJSON {
		return writeOperatorJSON(stdout, stderr, sub, operatorRemoveAgentResult{
			OK: true, BusURL: op.BusURL(), AgentID: res.AgentID, RemovedAt: at,
			SessionsDropped: res.SessionsDropped, AlreadyRemoved: res.AlreadyRemoved,
			Replayed: res.Replayed, IdempotencyKey: res.IdempotencyKey, Warnings: warnings,
		})
	}
	fmt.Fprint(stdout, removeAgentText(res))
	for _, w := range warnings {
		fmt.Fprintf(stdout, "WARNING: %s\n", client.TerminalSafe(w, false))
	}
	return exitOperatorOK
}

// removeAgentText is the human-readable result of a removal.
//
// A replay of an attempt that itself found the agent already gone
// (Replayed && AlreadyRemoved) is worded differently from a replay of a real
// removal: the original attempt wrote nothing, so it must not read as "was
// already removed ... dropped then" (TUI-33-FU-REMOVE-WORDING-FU-CLI). On the
// AlreadyRemoved paths the bus may still have dropped sessions (an earlier
// tombstone whose session sweep never ran is swept now, internal/auth
// removeagent.go), so a nonzero count is reported there too
// (TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT).
func removeAgentText(res client.OperatorAgentRemoved) string {
	safe := func(s string) string { return client.TerminalSafe(s, false) }
	at := res.RemovedAt.UTC().Format(time.RFC3339Nano)
	id, key := safe(res.AgentID), safe(res.IdempotencyKey)
	swept := func(who string) string {
		if res.SessionsDropped <= 0 {
			return ""
		}
		return fmt.Sprintf(" %s dropped %d session(s) the agent still held.", who, res.SessionsDropped)
	}
	switch {
	case res.Replayed && res.AlreadyRemoved:
		return fmt.Sprintf("%s: this replays an earlier attempt under idempotency key %s, which found the agent had already left the roster at %s; that attempt wrote nothing.%s Nothing more was done.\n",
			id, key, at, swept("That attempt"))
	case res.Replayed:
		return fmt.Sprintf("%s was already removed at %s under idempotency key %s (%d session(s) dropped then); nothing more was done.\n",
			id, at, key, res.SessionsDropped)
	case res.AlreadyRemoved:
		return fmt.Sprintf("%s had already left the roster at %s; nothing was written.%s\nidempotency key: %s\n", id, at, swept("The bus"), key)
	default:
		return fmt.Sprintf("Removed %s from the roster at %s and dropped %d session(s). Its id is never reissued; to return it needs a new invite and gets a new id.\nidempotency key: %s\n",
			id, at, res.SessionsDropped, key)
	}
}
