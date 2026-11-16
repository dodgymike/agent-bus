package main

import (
	"context"
	"fmt"
	"io"

	"github.com/dodgymike/agent-bus/client"
)

func wakeSendersCommand() command {
	return command{
		name:    "wake-senders",
		summary: "list, add or remove the senders allowed to WAKE this identity",
		help: `agent-busctl wake-senders — manage the wake sender allowlist.

USAGE
  agent-busctl wake-senders list   [--json]
  agent-busctl wake-senders add    <bus-id>.<agent-id> [--json]
  agent-busctl wake-senders remove <bus-id>.<agent-id> [--json]

WHAT IT GATES
  Only whether a message may WAKE an idle session. Every message from an
  enrolled sender is still delivered and labelled with its sender; this list
  never filters read, watch or inbox. A sender that is not on the list yields a
  metadata-only signal (count and sender id) and no wake.

NOT CONSULTED YET
  As of PLUGIN-44 nothing reads this list: wiring it into the wake path
  (watch --signal) is PLUGIN-23. Until that lands, editing the list changes no
  wake behaviour.

OFF BY DEFAULT
  An empty list, the default, wakes nobody. There is no enabled switch: adding
  the first sender turns wake on, removing the last turns it off.

A WAKE IS NOT SENDER AUTHENTICATION
  The sender id is the one the BUS reports. Recipients cannot verify message
  signatures yet, so this list trusts the bus you enrolled with (and any peer
  bus upstream on a relayed message) to report senders honestly. A wake means
  "the bus says an allowed sender wrote", never proof of who wrote.

IDS
  Fully qualified <bus-id>.<agent-id>, exactly as ` + "`agent-busctl agents`" + ` prints it.
  A short, padded or otherwise malformed id is REFUSED (exit 2), never trimmed
  or completed. Adding a present id and removing an absent id both succeed with
  "changed": false.

WHERE IT LIVES
  sender-policy.json in the identity store (--identity, --project-scope or
  AGENT_BUS_IDENTITY select the store). The list is per store, not per identity.
  This command needs no bus connection and no enrolled identity.

OUTPUT
  --json: {"action":"list|add|remove","changed":bool,"sender":"<id>" (add and
           remove only),"senders":[…sorted…],"count":N,"store_dir":"…"}

EXIT CODES
  0 ok                          3 the policy file is damaged (never overwritten,
  1 internal error                and a damaged list means no wake)
  2 bad usage or a malformed id
`,
		run: runWakeSenders,
	}
}

// wakeSendersResult is the JSON shape of every wake-senders subcommand. It
// reports the full resulting list rather than a diff.
type wakeSendersResult struct {
	Action   string   `json:"action"`
	Changed  bool     `json:"changed"`
	Sender   string   `json:"sender,omitempty"`
	Senders  []string `json:"senders"`
	Count    int      `json:"count"`
	StoreDir string   `json:"store_dir"`
}

func wakeSendersUsage(message, remedy string) error {
	return &client.Error{Kind: client.KindUsage, Op: "wake-senders", Message: message, Remedy: remedy}
}

func runWakeSenders(_ context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("wake-senders", env.g)
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			return err
		}
		return flagError("agent-busctl wake-senders", diagnostics, err)
	}
	env.out.json = env.g.json

	rest := fs.Args()
	if len(rest) == 0 {
		return wakeSendersUsage("no subcommand",
			"run `agent-busctl wake-senders list`, `... add <id>` or `... remove <id>`")
	}
	action := rest[0]
	// Go's flag package stops at the first positional word, so flags written
	// after the action or the id (`add bus1.alice --json`) are parsed by
	// further passes. The globals keep their current values when re-registered.
	var operands []string
	tail := rest[1:]
	for {
		fsN, diagN := newCommandFlagSet("wake-senders", env.g)
		if err := fsN.Parse(tail); err != nil {
			if err == flagErrHelp {
				return err
			}
			return flagError("agent-busctl wake-senders", diagN, err)
		}
		if fsN.NArg() == 0 {
			break
		}
		operands = append(operands, fsN.Arg(0))
		tail = fsN.Args()[1:]
	}
	env.out.json = env.g.json
	switch action {
	case "list":
		if len(operands) != 0 {
			return wakeSendersUsage(fmt.Sprintf("unexpected argument %q", client.TerminalSafe(operands[0], false)),
				"run `agent-busctl wake-senders list`")
		}
	case "add", "remove":
		if len(operands) != 1 {
			return wakeSendersUsage(fmt.Sprintf("`wake-senders %s` takes exactly one sender id, got %d", action, len(operands)),
				"run `agent-busctl wake-senders "+action+" <bus-id>.<agent-id>`")
		}
	default:
		return wakeSendersUsage(fmt.Sprintf("unknown subcommand %q", client.TerminalSafe(action, false)),
			"known subcommands: add, list, remove")
	}

	c, err := env.client()
	if err != nil {
		return err
	}
	store := c.Store()

	res := wakeSendersResult{Action: action, StoreDir: store.Dir()}
	var p client.SenderPolicy
	switch action {
	case "list":
		p, err = store.LoadSenderPolicy()
	case "add":
		res.Sender = operands[0]
		p, res.Changed, err = store.AddAllowedSender(operands[0])
	case "remove":
		res.Sender = operands[0]
		p, res.Changed, err = store.RemoveAllowedSender(operands[0])
	}
	if err != nil {
		return err
	}
	res.Senders = p.Allowed()
	if res.Senders == nil {
		res.Senders = []string{}
	}
	res.Count = len(res.Senders)

	return env.out.Emit(res, func(w io.Writer) {
		sender := client.TerminalSafe(res.Sender, false)
		switch action {
		case "add":
			if res.Changed {
				fmt.Fprintf(w, "%s may now wake this identity\n", sender)
			} else {
				fmt.Fprintf(w, "%s was already allowed (no change)\n", sender)
			}
		case "remove":
			if res.Changed {
				fmt.Fprintf(w, "%s may no longer wake this identity\n", sender)
			} else {
				fmt.Fprintf(w, "%s was not on the list (no change)\n", sender)
			}
		}
		if res.Count == 0 {
			fmt.Fprintf(w, "no senders allowed: nothing wakes this identity\n")
			return
		}
		fmt.Fprintf(w, "senders allowed to wake (%d):\n", res.Count)
		for _, s := range res.Senders {
			fmt.Fprintf(w, "  %s\n", client.TerminalSafe(s, false))
		}
	})
}
