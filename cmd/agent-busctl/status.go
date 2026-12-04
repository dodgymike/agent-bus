package main

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

func statusCommand() command {
	return command{
		name:    "status",
		summary: "check a bus is up and show its id, version and enrolment policy",
		help: `agent-busctl status — check a bus is up and show what it is.

USAGE
  agent-busctl status [--json]

WHAT IT DOES
  Asks the bus for its health, its id and version, and its enrolment policy
  (GET /healthz, /v1/info, /v1/discovery). None of these needs a session, so
  this works before you enrol: pass --bus and --bus-fingerprint (the values
  from the invite), or rely on the stored identity. The connection is still
  pinned TLS — a bus presenting a different certificate is not contacted.

WHICH BUS
  --bus / AGENT_BUS_URL if given; otherwise the bus URL recorded on the
  selected identity (--as, AGENT_BUS_AGENT_ID, or the store's current one, in
  the store chosen by --identity, --project-scope or AGENT_BUS_IDENTITY),
  pinned to that identity's recorded fingerprints. If that bus cannot be
  reached, the remedy names the identity the URL came from: an identity
  enrolled on a bus that has since gone keeps pointing at it until you select
  another identity or re-enrol.

OUTPUT
  Human: one line each for bus, health, version, client (this binary's own
  version, "unversioned" unless set at build time), uptime and enrolment.
  --json: {"client_version":…,"health":{"status":…},"info":{"bus_id":…,"version":…,
  "uptime_seconds":…,"discovery":…},"enrolment":{"invite_required":…,
  "invite_accepted":…},"ok":true}

EXIT CODES
  0 ok                          5 the bus is unreachable
  1 internal error              6 the bus reported an error of its own
  2 bad usage                   7 the bus refused the request
  3 no bus to ask: pass --bus   9 the bus has no route for this request:
    and --bus-fingerprint         it is older than this client
`,
		run: runStatus,
	}
}

// statusEnrolment is the enrolment-policy slice of the discovery document.
// The full document is not printed: it is large, and embedders get it from
// client.Discovery.
type statusEnrolment struct {
	InviteRequired bool `json:"invite_required"`
	InviteAccepted bool `json:"invite_accepted"`
}

// statusResult is the JSON shape of `status`. Emit adds "ok".
type statusResult struct {
	ClientVersion string              `json:"client_version"`
	Health        client.HealthStatus `json:"health"`
	Info          client.BusInfo      `json:"info"`
	Enrolment     statusEnrolment     `json:"enrolment"`
}

func runStatus(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("status", env.g)
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			return err
		}
		return flagError("agent-busctl status", diagnostics, err)
	}
	if err := requireNoArgs("status", fs.Args()); err != nil {
		return err
	}
	env.out.json = env.g.json

	c, err := env.client()
	if err != nil {
		return err
	}

	health, err := c.Health(ctx)
	if err != nil {
		return err
	}
	info, err := c.Info(ctx)
	if err != nil {
		return err
	}
	doc, err := c.Discovery(ctx)
	if err != nil {
		return err
	}

	res := statusResult{
		ClientVersion: version,
		Health:        health,
		Info:          info,
		Enrolment: statusEnrolment{
			InviteRequired: doc.Enrolment.InviteRequired,
			InviteAccepted: doc.Enrolment.InviteAccepted,
		},
	}
	return env.out.Emit(res, func(w io.Writer) {
		// The client has already checked these against the id alphabet;
		// TerminalSafe is the second, independent check on the way to a
		// terminal.
		fmt.Fprintf(w, "bus       %s\n", client.TerminalSafe(info.BusID, false))
		fmt.Fprintf(w, "health    %s\n", client.TerminalSafe(health.Status, false))
		fmt.Fprintf(w, "version   %s\n", client.TerminalSafe(info.Version, false))
		fmt.Fprintf(w, "client    %s\n", client.TerminalSafe(version, false))
		fmt.Fprintf(w, "uptime    %s\n", time.Duration(info.UptimeSeconds*float64(time.Second)).Round(time.Second))
		var policy string
		switch {
		case res.Enrolment.InviteRequired:
			policy = "invite required"
		case res.Enrolment.InviteAccepted:
			policy = "invite accepted, not required"
		default:
			policy = "invites not accepted"
		}
		fmt.Fprintf(w, "enrolment %s\n", policy)
	})
}
