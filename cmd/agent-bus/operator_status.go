package main

// `agent-bus operator status` (ADMIN-8): read the running bus's in-process
// counters as an OPERATOR, through client.Operator.Status. ONLINE: the
// authority is the operator credential (operatorConnFlags), and the bus must
// be RUNNING. It writes nothing on the bus and never prompts.
//
// Exit codes are the `agent-bus operator` table (operator.go): 0 ok, 1 failed
// (including a bus that predates the route, or a malformed answer), 2 usage,
// 7 bus unreachable, 8 pin mismatch, 9 operator credential refused, 10
// operator identity unusable.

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

// operatorStatusResult is `operator status -json`'s success shape: the bus's
// answer under "status", plus the bus URL this command was given.
type operatorStatusResult struct {
	OK       bool                  `json:"ok"`
	BusURL   string                `json:"bus_url"`
	Status   client.OperatorStatus `json:"status"`
	Warnings []string              `json:"warnings,omitempty"`
}

// runOperatorStatus is `agent-bus operator status`.
func runOperatorStatus(args []string, stdout, stderr io.Writer) int {
	const sub = "status"
	var (
		conn   operatorConnFlags
		asJSON bool
	)
	fs := flag.NewFlagSet("agent-bus operator status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	conn.register(fs)
	fs.BoolVar(&asJSON, "json", false, "emit the result as one JSON object on stdout")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, operatorUsage)
			return exitOperatorOK
		}
		fmt.Fprint(stderr, operatorUsage)
		return exitOperatorUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprint(stderr, "agent-bus operator status: unexpected argument\n")
		return exitOperatorUsage
	}

	op, cmdErr := conn.connect()
	if cmdErr != nil {
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	st, err := op.Status(context.Background())
	warnings := op.Warnings()
	if err != nil {
		cmdErr := classifyOperatorOnlineError(err)
		cmdErr.warnings = warnings
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	res := operatorStatusResult{OK: true, BusURL: op.BusURL(), Status: st, Warnings: warnings}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(res); err != nil {
			fmt.Fprintf(stderr, "agent-bus operator %s: writing the JSON result failed: %v\n", sub, err)
			return exitOperatorFailed
		}
		return exitOperatorOK
	}
	writeOperatorStatusHuman(stdout, res)
	return exitOperatorOK
}

// writeOperatorStatusHuman prints the counters. bus_id and version were
// checked against the id alphabet by the client, so they are safe to print;
// TerminalSafe is applied anyway to the one value this command was given.
func writeOperatorStatusHuman(w io.Writer, res operatorStatusResult) {
	st := res.Status
	uptime := time.Duration(st.UptimeSeconds * float64(time.Second)).Round(time.Second)
	fmt.Fprintf(w, "Bus %s at %s\n", st.BusID, client.TerminalSafe(res.BusURL, false))
	fmt.Fprintf(w, "  version            %s\n", st.Version)
	fmt.Fprintf(w, "  uptime             %s\n", uptime)
	if m := st.Messages; m != nil {
		fmt.Fprintf(w, "  messages retained  %d (%d bytes), sequences %d..%d, dropped by retention %d\n",
			m.Retained, m.RetainedBytes, m.OldestSeq, m.HeadSeq, m.Dropped)
	} else {
		fmt.Fprintf(w, "  messages           not served by this bus build\n")
	}
	if a := st.Agents; a != nil {
		fmt.Fprintf(w, "  agents enrolled    %d\n", a.Enrolled)
		fmt.Fprintf(w, "  agent sessions     %d (pending and active)\n", a.Sessions)
	} else {
		fmt.Fprintf(w, "  agents             not reported by this bus build\n")
	}
	fmt.Fprintf(w, "  operator sessions  %d (pending and active)\n", st.OperatorSessions)
	if i := st.Invites; i != nil {
		d := i.ReplayDiscards
		fmt.Fprintf(w, "  invites retained   %d (any state, until retention ends)\n", i.Retained)
		fmt.Fprintf(w, "  invite replay discards  undecodable %d (no invite id %d), refused %d, withdrawn %d, unremembered %d\n",
			d.Undecodable, d.Unattributed, d.Refused, d.Withdrawn, d.Unremembered)
	} else {
		fmt.Fprintf(w, "  invites            not served by this bus build\n")
	}
	for _, warn := range res.Warnings {
		fmt.Fprintf(w, "WARNING: %s\n", client.TerminalSafe(warn, false))
	}
}
