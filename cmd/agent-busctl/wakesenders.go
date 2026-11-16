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
  The action must come directly after wake-senders: a flag before it is
  refused (exit 2). Put --json after the action; global flags such as
  --identity go before wake-senders.
  agent-busctl wake-senders list   [--json]
  agent-busctl wake-senders add    <bus-id>.<agent-id> [--json]
  agent-busctl wake-senders remove <bus-id>.<agent-id> [--json]

WHAT IT GATES
  Only whether a message may WAKE an idle session (watch --signal, the Stop
  hook, inbox --wake-read). Every message is still delivered and labelled with
  its sender; this list never filters read, watch or inbox. A sender that is
  not on the list yields a metadata-only signal and no wake.

KEYED TO THE PINNED KEY (PLUGIN-70)
  An entry records the fingerprint of the sender's messaging key pinned in
  this store's trust store when the entry was added. add with no pinned key
  is REFUSED (exit 3); pin it first with ` + "`agent-busctl trust add`" + ` (or
  /agent-bus:trust), after comparing the fingerprint with the sender. A
  message wakes only if its signature verifies under the key pinned now AND
  that key's fingerprint equals the entry's. If the pin is removed or changed
  after the add, the sender no longer wakes and a line is written to stderr;
  run add again to bind the entry to the new pin (outcome "rebound").
  Rejected and quarantined messages, including key_changed, never wake.

OLDER ENTRIES
  Entries written before PLUGIN-70 have no fingerprint. They never wake and
  are never bound to a key automatically. list shows them with state
  needs-re-add; run add for each after checking its pin (outcome "migrated").

OFF BY DEFAULT
  An empty list, the default, wakes nobody. There is no enabled switch: adding
  the first sender turns wake on, removing the last turns it off.

IDS
  Fully qualified <bus-id>.<agent-id>, exactly as ` + "`agent-busctl agents`" + ` prints it.
  A short, padded or otherwise malformed id is REFUSED (exit 2), never trimmed
  or completed. Re-adding an entry with an unchanged pin and removing an
  absent id both succeed with "changed": false.

WHERE IT LIVES
  sender-policy.json in the identity store (--identity, --project-scope or
  AGENT_BUS_IDENTITY select the store); the pins are in trusted-keys/ beside
  it. The list is per store, not per identity. This command needs no bus
  connection and no enrolled identity.

OUTPUT
  --json: {"action":"list|add|remove","changed":bool,
           "sender":"<id>" (add and remove only),
           "outcome":"added|unchanged|rebound|migrated" (add only),
           "fingerprint":"<hex>" (add only: the key the entry is bound to),
           "previous_fingerprint":"<hex>" (add, rebound only),
           "senders":[ids of keyed entries, sorted],"count":N,
           "entries":[{"id","fingerprint","state","pinned_fingerprint"?}],
           "needs_re_add":N,"store_dir":"..."}
  state is one of keyed | needs-re-add | no-pinned-key | pin-mismatch |
  pin-unreadable; only keyed entries can wake.

EXIT CODES
  0 ok
  1 internal error
  2 bad usage or a malformed id
  3 add: no messaging key is pinned for the id, or the pin cannot be read;
    any action: the policy file is damaged (never overwritten, and a
    damaged list means no wake)
`,
		run: runWakeSenders,
	}
}

// wakeSendersResult is the JSON shape of every wake-senders subcommand. It
// reports the full resulting list rather than a diff.
type wakeSendersResult struct {
	Action              string                     `json:"action"`
	Changed             bool                       `json:"changed"`
	Sender              string                     `json:"sender,omitempty"`
	Outcome             string                     `json:"outcome,omitempty"`
	Fingerprint         string                     `json:"fingerprint,omitempty"`
	PreviousFingerprint string                     `json:"previous_fingerprint,omitempty"`
	Senders             []string                   `json:"senders"`
	Count               int                        `json:"count"`
	Entries             []client.SenderPolicyEntry `json:"entries"`
	NeedsReAdd          int                        `json:"needs_re_add"`
	StoreDir            string                     `json:"store_dir"`
}

func wakeSendersUsage(message, remedy string) error {
	return &client.Error{Kind: client.KindUsage, Op: "wake-senders", Message: message, Remedy: remedy}
}

func runWakeSenders(_ context.Context, env *cliEnv, args []string) error {
	// The action must come directly after `wake-senders`, with no flag (or
	// `--`) between them, exactly as `trust` requires. store-guard.sh denies a
	// model-run `wake-senders add|remove` by matching that text and cannot see
	// the action behind a quoted flag value; refusing the order here closes
	// that gap (PLUGIN-70-FU-WAKE-SENDERS-FLAG-ORDER). Flags may still follow
	// the action or the id, and global flags may precede `wake-senders`.
	firstArg := ""
	if len(args) > 0 {
		firstArg = args[0]
	}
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
	if (action == "list" || action == "add" || action == "remove") && firstArg != action {
		return wakeSendersUsage(fmt.Sprintf("`%s` must come directly after `wake-senders`, before any flag", action),
			"run `agent-busctl wake-senders "+action+" ... [flags]`; global flags go before `wake-senders`, other flags after the action")
	}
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
		var ar client.SenderAddResult
		p, ar, err = store.AddAllowedSender(operands[0])
		res.Changed, res.Outcome = ar.Changed(), string(ar.Outcome)
		res.Fingerprint, res.PreviousFingerprint = ar.Fingerprint, ar.PreviousFingerprint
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
	res.Entries = p.Entries()
	for _, e := range res.Entries {
		if e.State == client.SenderEntryNeedsReAdd {
			res.NeedsReAdd++
		}
	}

	return env.out.Emit(res, func(w io.Writer) {
		sender := client.TerminalSafe(res.Sender, false)
		switch action {
		case "add":
			switch client.SenderAddOutcome(res.Outcome) {
			case client.SenderAddAdded:
				fmt.Fprintf(w, "%s may now wake this identity, bound to key %s\n", sender, res.Fingerprint)
			case client.SenderAddMigrated:
				fmt.Fprintf(w, "%s (an older entry with no key) is now bound to key %s\n", sender, res.Fingerprint)
			case client.SenderAddRebound:
				fmt.Fprintf(w, "%s rebound from key %s to the key pinned now, %s\n", sender, res.PreviousFingerprint, res.Fingerprint)
			default:
				fmt.Fprintf(w, "%s was already allowed with key %s (no change)\n", sender, res.Fingerprint)
			}
		case "remove":
			if res.Changed {
				fmt.Fprintf(w, "%s may no longer wake this identity\n", sender)
			} else {
				fmt.Fprintf(w, "%s was not on the list (no change)\n", sender)
			}
		}
		if len(res.Entries) == 0 {
			fmt.Fprintf(w, "no senders allowed: nothing wakes this identity\n")
			return
		}
		fmt.Fprintf(w, "wake allowlist (%d):\n", len(res.Entries))
		for _, e := range res.Entries {
			fmt.Fprintf(w, "  %s  %s\n", client.TerminalSafe(e.ID, false), wakeEntryStateText(e))
		}
		if res.NeedsReAdd > 0 {
			fmt.Fprintf(w, "%d older entries have no key and do not wake: check each pin with `agent-busctl trust show <id>`, then run `agent-busctl wake-senders add <id>`\n", res.NeedsReAdd)
		}
	})
}

// wakeEntryStateText is the human form of one entry's state. Fingerprints are
// hex this program computed or validated, so they are safe to print.
func wakeEntryStateText(e client.SenderPolicyEntry) string {
	switch e.State {
	case client.SenderEntryKeyed:
		return "key " + e.Fingerprint
	case client.SenderEntryNeedsReAdd:
		return "NO KEY (older entry; does not wake until re-added)"
	case client.SenderEntryNoPinnedKey:
		return "key " + e.Fingerprint + "  PIN REMOVED since added; does not wake"
	case client.SenderEntryPinMismatch:
		return "key " + e.Fingerprint + "  PIN CHANGED to " + e.PinnedFingerprint + " since added; does not wake until re-added"
	default:
		return "key " + e.Fingerprint + "  PIN UNREADABLE; does not wake"
	}
}

// wakeKeyNote is the stderr line for a decision that did not wake because of
// the entry's key binding (PLUGIN-70): an older unkeyed entry, a pin removed
// or changed since the entry was added, or a message that does not verify
// under the pin. ok is false for every other reason, which is not logged. The
// sender id is an entry on the operator's own list; it is still passed
// through TerminalSafe.
func wakeKeyNote(d client.SenderDecision) (line string, ok bool) {
	id := client.TerminalSafe(d.Sender, false)
	switch d.Reason {
	case client.SenderReasonEntryUnkeyed:
		return fmt.Sprintf("not waking for %s: its wake-senders entry is from an older version and has no key; check the pin, then run `agent-busctl wake-senders add %s`", id, id), true
	case client.SenderReasonNoPinnedKey:
		return fmt.Sprintf("not waking for %s: no messaging key is pinned for it now (removed since its wake-senders entry was added)", id), true
	case client.SenderReasonPinMismatch:
		return fmt.Sprintf("not waking for %s: the pinned key changed since its wake-senders entry was added (entry %s, pinned %s); confirm the new key with the sender, then run `agent-busctl wake-senders add %s`", id, d.EntryFingerprint, d.PinnedFingerprint, id), true
	case client.SenderReasonPinUnreadable:
		return fmt.Sprintf("not waking for %s: the messaging key pinned for it cannot be read; run `agent-busctl trust show %s`", id, id), true
	case client.SenderReasonNotVerified:
		return fmt.Sprintf("not waking for message %s from %s: it does not verify under the pinned key", client.TerminalSafe(d.MessageID, false), id), true
	}
	return "", false
}
