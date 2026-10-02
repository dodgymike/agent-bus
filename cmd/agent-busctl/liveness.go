package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

func livenessCommand() command {
	return command{
		name:    "liveness",
		summary: "show which agents on this bus are alive, once or as a live stream",
		help: `agent-busctl liveness — show which agents on this bus are alive.

USAGE
  agent-busctl liveness [--json]
  agent-busctl liveness --watch [--json] [--poll-timeout <dur>] [--for <dur>]

WHAT IT DOES
  Asks the bus for the liveness of every agent on its roster — the same agents
  ` + "`agent-busctl agents`" + ` lists, by fully-qualified id, and no others.

  The bus derives liveness from authenticated activity it already sees; there
  is no heartbeat. Each agent is one of:

    alive    a request from it is in progress (a parked ` + "`watch`" + ` counts), or
             its last authenticated request was LESS than N seconds ago
    stale    it was seen since the bus started, nothing is in progress, and
             its last request was N or more seconds ago
    unknown  the bus has not seen it since the bus last started

  N is the bus's threshold (threshold_s, default 90). age_s is whole seconds
  since the agent was last seen, present for alive and stale only. Nothing is
  stored: after a bus restart every agent is unknown until it next
  authenticates. There is no reason field: the bus never says WHY an agent is
  stale or gone.

  Liveness is information for you, not a gate: a send to a stale agent is
  accepted and queued exactly like a send to an alive one.

WATCH
  --watch long-polls and prints each change as it happens, until stopped. The
  first record is the FULL roster with "reset":true. After that each record
  carries only what changed: agents whose state changed (at their CURRENT
  state) and agents that left the roster ("removed"). A later "reset":true
  means the bus restarted: replace what you hold, do not merge. Two changes to
  one agent between polls may arrive as one record — you always get the latest
  state, not every transition.

  The bus allows ONE liveness watch per identity at a time; a second is
  refused (exit 7). It does not compete with ` + "`agent-busctl watch`" + `.

OUTPUT
  Snapshot, human: a table of AGENT ID, STATE, LAST SEEN.
  Snapshot, --json: one object — {"agents":[…],"cursor":"…","ok":true,
    "threshold_s":N} — each agent {"agent_id","state","age_s"}; age_s is
    absent for unknown.
  Watch, --json or stdout not a terminal: NDJSON, one object per update —
    {"agents":[…],"cursor":"…","removed":[{"agent_id":"…"}],"reset":bool,
     "threshold_s":N,"timed_out":false} — flushed as it arrives.
  Watch, terminal: one line per change.
  Diagnostics go to stderr. Under --json a failure is one object on stdout.

FLAGS
  --watch              stream changes instead of printing one snapshot
  --poll-timeout <dur> how long each poll parks, default ` + client.DefaultPollTimeout.String() + `, ceiling ` + client.MaxPollTimeout.String() + `
  --for <dur>          stop a watch after this much wall-clock time, exit 0

  Ctrl-C or SIGTERM stops a watch cleanly, exit 0.

EXIT CODES
  0 ok, or a watch stopped      5 the bus could not be reached
  1 internal error              6 the bus reported an error of its own
  2 bad usage                   7 the bus refused the request, including a
  3 no usable identity            second liveness watch on this identity
  4 credential rejected,        9 the bus has no liveness route: it is
    including after you left      older than this client

  8 is not used by this command.
`,
		run: runLiveness,
	}
}

func runLiveness(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("liveness", env.g)
	var (
		watch       = fs.Bool("watch", false, "stream changes instead of printing one snapshot")
		pollTimeout = fs.Duration("poll-timeout", client.DefaultPollTimeout, "how long each poll parks (with --watch)")
		forDur      = fs.Duration("for", 0, "stop a watch after this much wall-clock time")
	)
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			return err
		}
		return flagError("agent-busctl liveness", diagnostics, err)
	}
	if err := requireNoArgs("liveness", fs.Args()); err != nil {
		return err
	}
	env.out.json = env.g.json

	usage := func(msg, remedy string) error {
		return &client.Error{Kind: client.KindUsage, Op: "agent-busctl liveness", Message: msg, Remedy: remedy}
	}
	pollSet, forSet := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "poll-timeout":
			pollSet = true
		case "for":
			forSet = true
		}
	})
	if !*watch && (pollSet || forSet) {
		return usage("--poll-timeout and --for apply only to --watch", "add --watch, or drop the flag for a one-off snapshot")
	}
	if *pollTimeout <= 0 || *pollTimeout > client.MaxPollTimeout {
		return usage("--poll-timeout "+pollTimeout.String()+" must be positive and at most "+client.MaxPollTimeout.String(),
			"pass a positive duration of at most "+client.MaxPollTimeout.String()+" (a value under 1s is rounded up to 1s), e.g. --poll-timeout "+client.DefaultPollTimeout.String())
	}
	if *forDur < 0 {
		return usage("--for must not be negative, got "+forDur.String(), "pass a positive duration, or omit --for for an unbounded watch")
	}

	c, err := env.client()
	if err != nil {
		return err
	}

	if !*watch {
		snap, err := c.Liveness(ctx)
		if err != nil {
			return err
		}
		return env.out.Emit(snap, func(w io.Writer) { writeLivenessTable(w, snap) })
	}

	drainClientWarnings := func() {
		for _, w := range c.Warnings() {
			fmt.Fprintf(env.stderr, "agent-busctl: WARNING: %s\n", w)
		}
	}
	defer drainClientWarnings()

	ndjson := env.g.json || !env.stdoutIsTTY
	_, werr := c.WatchLiveness(ctx, client.LivenessWatchOptions{
		PollTimeout: *pollTimeout,
		For:         *forDur,
		OnRetry: func(err error, delay time.Duration) {
			fmt.Fprintf(env.stderr, "agent-busctl liveness: %s; retrying in %s\n", err, delay.Round(time.Millisecond))
		},
	}, func(u client.LivenessUpdate) error {
		drainClientWarnings()
		if ndjson {
			if err := env.out.Stream(u); err != nil {
				return &client.Error{
					Kind:    client.KindInternal,
					Op:      "liveness",
					Message: "could not write an update to stdout: " + err.Error(),
					Remedy:  "the consumer of this stream closed it or the destination is full",
					Err:     err,
				}
			}
			return nil
		}
		writeLivenessUpdate(env.stdout, u, time.Now())
		return nil
	})
	return werr
}

// livenessAge renders age_s for a human.
func livenessAge(e client.LivenessEntry) string {
	if e.AgeS == nil {
		return "-"
	}
	return strconv.FormatInt(*e.AgeS, 10) + "s ago"
}

// writeLivenessTable renders a snapshot. Every bus-supplied string goes through
// client.TerminalSafe even though client.Liveness has already rejected any id
// or state containing a control character: the table is printed to a terminal,
// and the neutraliser is the one place that owns that threat model.
func writeLivenessTable(w io.Writer, snap client.LivenessSnapshot) {
	const idHead, stateHead, seenHead, gap = "AGENT ID", "STATE", "LAST SEEN", "  "
	idW, stateW := len(idHead), len(stateHead)
	ids := make([]string, len(snap.Agents))
	states := make([]string, len(snap.Agents))
	for i, e := range snap.Agents {
		ids[i] = client.TerminalSafe(e.AgentID, false)
		states[i] = client.TerminalSafe(e.State, false)
		idW = maxInt(idW, len(ids[i]))
		stateW = maxInt(stateW, len(states[i]))
	}
	fmt.Fprintln(w, trimTrailingSpace(pad(idHead, idW)+gap+pad(stateHead, stateW)+gap+seenHead))
	for i, e := range snap.Agents {
		fmt.Fprintln(w, trimTrailingSpace(pad(ids[i], idW)+gap+pad(states[i], stateW)+gap+livenessAge(e)))
	}
	fmt.Fprintf(w, "\n%d agent(s); alive means seen less than %ds ago or a request in progress\n", len(snap.Agents), snap.ThresholdS)
}

// writeLivenessUpdate renders one watch update for a terminal, one line per
// change, neutralised like every other bus-supplied string.
func writeLivenessUpdate(w io.Writer, u client.LivenessUpdate, now time.Time) {
	stamp := now.Local().Format("15:04:05")
	if u.Reset {
		fmt.Fprintf(w, "%s snapshot: %d agent(s), threshold %ds\n", stamp, len(u.Agents), u.ThresholdS)
		for _, e := range u.Agents {
			fmt.Fprintf(w, "  %s %s (%s)\n", client.TerminalSafe(e.AgentID, false), client.TerminalSafe(e.State, false), livenessAge(e))
		}
		return
	}
	for _, e := range u.Agents {
		fmt.Fprintf(w, "%s %s %s (%s)\n", stamp, client.TerminalSafe(e.AgentID, false), client.TerminalSafe(e.State, false), livenessAge(e))
	}
	for _, r := range u.Removed {
		fmt.Fprintf(w, "%s %s removed\n", stamp, client.TerminalSafe(r.AgentID, false))
	}
}
