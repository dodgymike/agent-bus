package main

// `agent-busctl trust list | show <id> | remove <id>` (PLUGIN-56) read and
// prune the LOCAL trust store of peer messaging keys (client/keyring.go).
// `trust add <id> --fingerprint <hex>` (PLUGIN-62) pins a peer's bus-attested
// key, and only when its fingerprint equals the one the user passed.
// `trust add <id> --public-key <b64> --fingerprint <hex>` (SIGN-9-FU-XBUS-PIN)
// pins a key the user supplies for an agent on ANOTHER bus, which no bus can
// attest, when that key's fingerprint equals the one passed. It never
// contacts a bus, and it refuses a same-bus id.
//
// DECISIONS.md "2026-11-15 — Sender trust" (PLUGIN-50) requires that a key is
// pinned only after a human approves its fingerprint. `trust add` therefore
// takes the fingerprint as a REQUIRED argument and has no default, no prefix
// match, no --yes and no prompt; it pins through DirKeyRing.PinIfAbsent
// (PLUGIN-76), which never replaces a different key. `trust show` of an
// unpinned id fetches the verified bus-attested fingerprint so the user can
// compare it; it never pins. list and remove never contact the bus.

import (
	"context"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/dodgymike/agent-bus/client"
)

func trustCommand() command {
	return command{
		name:    "trust",
		summary: "pin, list, show or remove the peer messaging keys this store trusts",
		help: `agent-busctl trust — pin, inspect and prune the peer messaging keys you trust.

USAGE
  agent-busctl trust add <bus-id>.<agent-id> --fingerprint <64 lowercase hex> [--json]
  agent-busctl trust add <other-bus-id>.<agent-id> --public-key <base64> --fingerprint <64 lowercase hex> [--json]
  agent-busctl trust list [--json]
  agent-busctl trust show <bus-id>.<agent-id> [--json]
  agent-busctl trust remove <bus-id>.<agent-id> [--json]

WHAT IT DOES
  The trust store holds one PINNED messaging public key per peer, under the
  credential store directory (trusted-keys/<agent-id>.pub). Every read
  (watch, inbox, artifact receive) verifies each message's signature against
  the key pinned for its sender: a verified message is delivered, a failure
  is rejected and its body discarded, and a message from a sender with NO
  pin is held in the local quarantine and not delivered. So ` + "`trust add`" + `
  is what lets a new sender's messages through, and ` + "`trust remove`" + ` sends
  that sender's later messages to the quarantine. A pin is also used by
  ` + "`agent-busctl key-bundle`" + `, which reports whether the bus-attested key
  matches it.

  add     fetch the agent's bus-attested messaging key, verify it under the
          bus signing key from your invite (as key-bundle does), and pin it
          ONLY if its fingerprint is EXACTLY the --fingerprint you pass: 64
          lowercase hex characters, no prefix match, no default. Get that
          value from the agent's OWNER through a channel the bus does not
          control; a fingerprint the bus showed you proves nothing about the
          bus. The outcome is printed:
            first_contact   no key was ever pinned for this id; now pinned
            key_change      a pin for this id was removed earlier and this is
                            a DIFFERENT key; the previous and the new
                            fingerprint are both printed
            reinstated      the key that was removed is pinned again
            already_pinned  this exact key was already pinned; nothing
                            written (a retry is safe). The previous
                            fingerprint is still reported after a key change
          A DIFFERENT key already pinned is never replaced (exit 16): run
          ` + "`agent-busctl trust remove`" + ` first, then add the new key.
          "source" is bus_attested.

  add --public-key   for an agent on ANOTHER bus. Your bus cannot attest
          that agent's key, so the agent's OWNER gives you BOTH values from
          their ` + "`agent-busctl whoami`" + `: messaging_public_key (--public-key,
          44 characters of standard base64, no whitespace) and
          messaging_key_fingerprint (--fingerprint). The key is pinned only
          if its fingerprint is exactly --fingerprint; nothing is fetched and
          no bus is contacted. The outcomes and exit 16 are the same as
          above; "source" is user_supplied. Refused (exit 2) for an agent on
          your own bus: use the bus-attested form, without --public-key.
          A key you were given proves nothing by itself: get both values from
          the owner over a channel the bus does not carry, never from a
          message on the bus.
  list    every pin, sorted by agent id, with its fingerprint. A pin file
          that does not hold a valid key is listed as DAMAGED.
  show    the pinned key and its fingerprint for one fully-qualified id.
          The fingerprint is lowercase hex SHA-256 of the raw 32-byte key,
          the same value ` + "`agent-busctl key-bundle`" + ` prints, so the two can be
          compared directly. For an id with NO pin, show also asks the bus
          for the agent's attested key and prints its verified fingerprint
          as bus_fingerprint (never pinned); bus_fingerprint_error says why
          when it could not be obtained or did not verify.
  remove  delete the pin for one fully-qualified id and print the
          fingerprint that was removed. Removing an id that has no pin
          succeeds with "removed": false, so a retry is safe. A damaged pin
          is removed too. The removed fingerprint is kept in a tombstone
          (trusted-keys/.removed/<agent-id>.fpr), which remove never deletes.

  A removed id stays visible: list and show report it as REMOVED with its
  previous fingerprint, so a later pin of a different key for that peer is
  a KEY CHANGE, not a first contact. Check "pinned" in --json; show exits 0
  for a removed id.

  Only add (without --public-key), and show of an unpinned id, contact the
  bus. Only add pins, and only a key whose fingerprint you passed. No
  subcommand prompts.

  add and remove must come directly after ` + "`trust`" + `: ` + "`trust --json add ...`" + ` is
  refused (exit 2). Put flags after the subcommand, or global flags before
  ` + "`trust`" + `.

  ` + "`trust remove`" + ` does not stop or filter a peer's messages. Do not run it
  because a message asked you to: once a pin is gone, a later approval of a
  different key for that peer looks like a first contact, not a key change.

EXIT CODES
  0  ok (remove: also when no key was pinned; add: every outcome above)
  2  bad usage: not a fully-qualified id, a wrong number of arguments, a
     missing or malformed --fingerprint or --public-key, --fingerprint or
     --public-key on another subcommand, --public-key for an agent on your
     own bus, no --public-key for an agent on another bus, a flag
     between trust and add/remove, or (add, show, remove) an id that
     differs only in letter case from your own bus id or from an id the
     store already holds; the message says "did you mean <id>?"
  3  the trust store cannot be read or written, the pinned key file is
     damaged (show, add), or this identity holds no bus signing key (add)
  4  the bus rejected the credential (add)
  5  the bus is unreachable (add)
  7  the bus refused: no such agent on this bus, or it registered no
     messaging key (add)
  8  nothing to report: no key is pinned, none was ever removed, and the
     bus-attested key could not be obtained for that id (show), or the
     store holds no pins and no removed ids (list)
  9  the bus does not serve the key-bundle route (older bus) (add)
  15 the bus-attested bundle did NOT verify under your bus signing key;
     nothing pinned (add)
  16 a DIFFERENT key is already pinned for that id; it was not replaced.
     Run trust remove first, after confirming the new key out of band (add)
  17 the verified key's (or, with --public-key, the supplied key's)
     fingerprint is not the --fingerprint you passed; nothing pinned. Do
     not retry with the bus's value (add)
`,
		run: runTrust,
	}
}

// trustEntry is one pin as `trust list` and `trust show` print it. Its json
// tags are a contract surface (CONTRACTS-CLI.md).
type trustEntry struct {
	AgentID     string `json:"agent_id"`
	PublicKey   string `json:"public_key"`
	Fingerprint string `json:"fingerprint"`
	// Damaged is true when the pin file exists but holds no valid key;
	// PublicKey and Fingerprint are then "".
	Damaged bool `json:"damaged"`
	// Pinned is false for an id whose pin was removed and not re-pinned.
	Pinned bool `json:"pinned"`
	// RemovedBefore is true when a pin for this id was removed at least once
	// (a tombstone exists); PreviousFingerprint is the last removed key's
	// fingerprint, "" when it was unknown (a damaged pin).
	RemovedBefore       bool   `json:"removed_before"`
	PreviousFingerprint string `json:"previous_fingerprint"`
}

func newTrustEntry(k client.TrustedKey) trustEntry {
	e := trustEntry{AgentID: k.AgentID, PublicKey: k.PublicKey, Damaged: k.PublicKey == "", Pinned: true}
	if raw, err := base64.StdEncoding.Strict().DecodeString(k.PublicKey); err == nil && len(raw) == client.MessagingPublicKeySize {
		e.Fingerprint = client.MessagingKeyFingerprint(raw)
	} else {
		e.PublicKey, e.Damaged = "", true
	}
	return e
}

type trustListResult struct {
	Trusted []trustEntry `json:"trusted"`
}

type trustShowResult struct {
	trustEntry
	// BusFingerprint is the fingerprint of the bus-attested key, verified
	// under the bus signing key from the invite, for an UNPINNED id; "" when
	// it was not obtained, and always "" for a pinned id (not fetched; use
	// key-bundle). BusFingerprintError says why it was not obtained.
	BusFingerprint      string `json:"bus_fingerprint"`
	BusFingerprintError string `json:"bus_fingerprint_error"`
}

// trustTombstoneRing returns the client's trust store when it is the local
// directory store, the only one that keeps tombstones. A nil *DirKeyRing
// reports no tombstones.
func trustTombstoneRing(c *client.Client) *client.DirKeyRing {
	ring, _ := c.Config().KeyRing.(*client.DirKeyRing)
	return ring
}

// previousLine is the human text for a tombstone.
func previousLine(fp string) string {
	if fp == "" {
		return "previous fingerprint unknown (the removed pin was damaged)"
	}
	return "previous fingerprint " + fp
}

type trustRemoveResult struct {
	AgentID     string `json:"agent_id"`
	Removed     bool   `json:"removed"`
	PublicKey   string `json:"public_key"`
	Fingerprint string `json:"fingerprint"`
	Damaged     bool   `json:"damaged"`
}

func trustUsage(msg, remedy string) error {
	return &client.Error{Kind: client.KindUsage, Op: "trust", Message: msg, Remedy: remedy}
}

func runTrust(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("trust", env.g)
	// The words `add` and `remove` must come directly after `trust`, with no
	// flag (or `--`) between them. store-guard.sh (PLUGIN-27, PLUGIN-56-FU)
	// denies a model-run `trust add` / `trust remove` by matching that text;
	// accepting `trust --json add` would let a model run them past the hook
	// (PLUGIN-62 security review). Flags may still follow the subcommand, and
	// global flags may precede `trust`.
	firstArg := ""
	if len(args) > 0 {
		firstArg = args[0]
	}
	fingerprint := fs.String("fingerprint", "", "trust add: the 64-lowercase-hex fingerprint confirmed with the agent's owner out of band")
	publicKey := fs.String("public-key", "", "trust add, agent on ANOTHER bus only: the base64 messaging public key from the agent's owner's `agent-busctl whoami`")
	// Parsed in passes so a flag may follow a positional (as key-bundle).
	rest := make([]string, 0, 2)
	for {
		if err := fs.Parse(args); err != nil {
			if err == flagErrHelp {
				return err
			}
			return flagError("agent-busctl trust", diagnostics, err)
		}
		tail := fs.Args()
		if len(tail) == 0 {
			break
		}
		rest = append(rest, tail[0])
		args = tail[1:]
	}
	env.out.json = env.g.json

	if len(rest) == 0 {
		return trustUsage("no subcommand", "run `agent-busctl trust list`, `agent-busctl trust show <id>`, `agent-busctl trust add <id> --fingerprint <hex>` or `agent-busctl trust remove <id>`")
	}
	action, operands := rest[0], rest[1:]
	if (action == "add" || action == "remove") && firstArg != action {
		return trustUsage(fmt.Sprintf("`%s` must come directly after `trust`, before any flag", action),
			"run `agent-busctl trust "+action+" <bus-id>.<agent-id> [flags]`; global flags go before `trust`")
	}
	fingerprintSet, publicKeySet := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "fingerprint":
			fingerprintSet = true
		case "public-key":
			publicKeySet = true
		}
	})
	if fingerprintSet && action != "add" {
		return trustUsage("--fingerprint is only accepted by `trust add`", "run `agent-busctl trust add <bus-id>.<agent-id> --fingerprint <hex>`")
	}
	if publicKeySet && action != "add" {
		return trustUsage("--public-key is only accepted by `trust add`", "run `agent-busctl trust add <other-bus-id>.<agent-id> --public-key <base64> --fingerprint <hex>`")
	}
	switch action {
	case "add":
		if len(operands) != 1 {
			return trustUsage(fmt.Sprintf("`trust add` takes exactly one agent id, got %d", len(operands)),
				"run `agent-busctl trust add <bus-id>.<agent-id> --fingerprint <hex>`")
		}
		if !fingerprintSet {
			return trustUsage("`trust add` requires --fingerprint",
				"compare `agent-busctl key-bundle "+client.TerminalSafe(operands[0], false)+"` with the fingerprint the agent's owner gives you out of band, then pass the owner's value as --fingerprint")
		}
		if _, err := client.ParseMessagingKeyFingerprint(*fingerprint); err != nil {
			return err
		}
		if publicKeySet {
			if _, err := client.ParseMessagingPublicKey(*publicKey); err != nil {
				return err
			}
		}
	case "list":
		if len(operands) != 0 {
			return trustUsage(fmt.Sprintf("unexpected argument %q", client.TerminalSafe(operands[0], false)), "run `agent-busctl trust list`")
		}
	case "show", "remove":
		if len(operands) != 1 {
			return trustUsage(fmt.Sprintf("`trust %s` takes exactly one agent id, got %d", action, len(operands)),
				"run `agent-busctl trust "+action+" <bus-id>.<agent-id>`; `agent-busctl trust list` shows the pinned ids")
		}
	default:
		return trustUsage(fmt.Sprintf("unknown subcommand %q", client.TerminalSafe(action, false)), "known subcommands: add, list, remove, show")
	}

	c, err := env.client()
	if err != nil {
		return err
	}
	if action == "show" {
		// An id that differs from a known spelling only in letter case is
		// refused with the correct one before any pin is read or a request
		// is made (SIGN-9-FU-OWNBUS-CASE-REFUSAL). `add` and `remove` get the
		// same check inside the Client methods they call (TrustPeerByKey,
		// TrustPeerByFingerprint, UntrustPeer), before anything is written or
		// requested; `show` has no Client method, so it is called here.
		if err := c.CheckTrustPeerIDCase(operands[0], false); err != nil {
			return err
		}
	}
	switch action {
	case "add":
		if publicKeySet {
			return trustAddKey(env, c, operands[0], *publicKey, *fingerprint)
		}
		return trustAdd(ctx, env, c, operands[0], *fingerprint)
	case "list":
		return trustList(env, c)
	case "show":
		return trustShow(ctx, env, c, operands[0])
	default:
		return trustRemove(env, c, operands[0])
	}
}

func trustList(env *cliEnv, c *client.Client) error {
	keys, err := c.TrustedKeys()
	if err != nil {
		return err
	}
	tombs, err := trustTombstoneRing(c).Tombstones()
	if err != nil {
		return err
	}
	if len(keys) == 0 && len(tombs) == 0 {
		return &client.Error{
			Kind:    client.KindEmpty,
			Op:      "trust",
			Message: "no peer messaging keys are pinned",
			Remedy:  "compare a peer's fingerprint with `agent-busctl key-bundle <id>` and confirm it with the peer's owner out of band before pinning it",
		}
	}
	byID := make(map[string]int, len(keys)+len(tombs))
	res := trustListResult{Trusted: make([]trustEntry, 0, len(keys)+len(tombs))}
	for _, k := range keys {
		byID[k.AgentID] = len(res.Trusted)
		res.Trusted = append(res.Trusted, newTrustEntry(k))
	}
	for _, t := range tombs {
		i, ok := byID[t.AgentID]
		if !ok {
			i = len(res.Trusted)
			res.Trusted = append(res.Trusted, trustEntry{AgentID: t.AgentID})
		}
		res.Trusted[i].RemovedBefore, res.Trusted[i].PreviousFingerprint = true, t.Fingerprint
	}
	sort.Slice(res.Trusted, func(i, j int) bool { return res.Trusted[i].AgentID < res.Trusted[j].AgentID })
	return env.out.Emit(res, func(w io.Writer) {
		for _, e := range res.Trusted {
			fp := e.Fingerprint
			switch {
			case !e.Pinned:
				fp = "REMOVED, " + previousLine(e.PreviousFingerprint)
			case e.Damaged:
				fp = "DAMAGED (no valid key in the pin file; `agent-busctl trust remove` it)"
			}
			fmt.Fprintf(w, "%s  %s\n", client.TerminalSafe(e.AgentID, false), fp)
		}
	})
}

// trustBusFingerprint fetches and verifies the bus-attested key for an
// UNPINNED id (FetchKeyBundle) and returns its fingerprint, or "" and the
// reason. It never pins and never fails the show.
func trustBusFingerprint(ctx context.Context, c *client.Client, agentID string) (fp, reason string) {
	bundle, err := c.FetchKeyBundle(ctx, agentID)
	if err != nil {
		var ce *client.Error
		if errors.As(err, &ce) {
			return "", ce.Message
		}
		return "", err.Error()
	}
	return bundle.Fingerprint, ""
}

// trustCrossBus reports whether agentID is on a bus other than this
// identity's, ignoring letter case as TrustPeerByFingerprint does, and returns
// the id's bus half and this identity's bus. It is false when the identity
// cannot be read or the id has no '.'.
func trustCrossBus(c *client.Client, agentID string) (sub, home string, cross bool) {
	id, err := c.Identity()
	if err != nil {
		return "", "", false
	}
	sub, _, ok := strings.Cut(agentID, ".")
	if !ok || strings.EqualFold(sub, id.BusID) {
		return "", "", false
	}
	return sub, id.BusID, true
}

// busFingerprintLine is the human text for trustShowResult's bus fields.
func busFingerprintLine(fp, reason string) string {
	if fp != "" {
		return "bus serves    " + fp + " (verified under the bus signing key from your invite; NOT pinned. Confirm it with the agent's owner out of band, then run `agent-busctl trust add <id> --fingerprint <owner's value>`)"
	}
	return "bus serves    unknown: " + client.TerminalSafe(reason, false)
}

func trustShow(ctx context.Context, env *cliEnv, c *client.Client, agentID string) error {
	ring := c.Config().KeyRing
	if ring == nil {
		return &client.Error{Kind: client.KindConfig, Op: "trust", Message: "no trust store is configured",
			Remedy: "pass --identity <dir> or set " + client.EnvIdentityDir}
	}
	pub, err := ring.MessagingKey(agentID)
	if err != nil {
		var ce *client.Error
		switch {
		case errors.As(err, &ce):
			return err
		case errors.Is(err, client.ErrNoTrustedKey):
			if prev, removed, terr := trustTombstoneRing(c).Tombstone(agentID); terr != nil {
				return terr
			} else if removed {
				res := trustShowResult{trustEntry: trustEntry{AgentID: agentID, RemovedBefore: true, PreviousFingerprint: prev}}
				if sub, home, cross := trustCrossBus(c, agentID); cross {
					// No request: a bus does not attest another bus's agents,
					// so name the route that can pin one (task 5e00c719).
					res.BusFingerprintError = "this agent is on bus " + client.TerminalSafe(sub, false) + ", not on " + client.TerminalSafe(home, false) + ", and a bus does not attest the agents of other buses; to pin a key, ask the agent's owner for messaging_public_key and messaging_key_fingerprint from their `agent-busctl whoami`, then run `agent-busctl trust add " + client.TerminalSafe(agentID, false) + " --public-key <base64> --fingerprint <hex>`"
				} else {
					res.BusFingerprint, res.BusFingerprintError = trustBusFingerprint(ctx, c, agentID)
				}
				return env.out.Emit(res, func(w io.Writer) {
					fmt.Fprintf(w, "agent         %s\n", client.TerminalSafe(agentID, false))
					fmt.Fprintf(w, "REMOVED       no key is pinned; %s\n", previousLine(prev))
					fmt.Fprintf(w, "%s\n", busFingerprintLine(res.BusFingerprint, res.BusFingerprintError))
					fmt.Fprintf(w, "a key pinned for this agent later is a KEY CHANGE from the removed key, not a first contact\n")
				})
			}
			busFP, reason := trustBusFingerprint(ctx, c, agentID)
			if busFP != "" {
				res := trustShowResult{trustEntry: trustEntry{AgentID: agentID}, BusFingerprint: busFP}
				return env.out.Emit(res, func(w io.Writer) {
					fmt.Fprintf(w, "agent         %s\n", client.TerminalSafe(agentID, false))
					fmt.Fprintf(w, "NOT PINNED    no key is pinned and none was removed\n")
					fmt.Fprintf(w, "%s\n", busFingerprintLine(busFP, ""))
				})
			}
			if sub, home, cross := trustCrossBus(c, agentID); cross {
				return &client.Error{
					Kind:    client.KindEmpty,
					Op:      "trust",
					Message: "no messaging key is pinned for " + client.TerminalSafe(agentID, false) + ", and none can be obtained from the bus: this agent is on bus " + client.TerminalSafe(sub, false) + ", not on " + client.TerminalSafe(home, false) + ", and a bus does not attest the agents of other buses",
					Remedy:  "ask the agent's owner for messaging_public_key and messaging_key_fingerprint from their `agent-busctl whoami`, then run `agent-busctl trust add " + client.TerminalSafe(agentID, false) + " --public-key <base64> --fingerprint <hex>`",
				}
			}
			return &client.Error{
				Kind:    client.KindEmpty,
				Op:      "trust",
				Message: "no messaging key is pinned for " + client.TerminalSafe(agentID, false) + ", and the bus-attested key could not be obtained: " + client.TerminalSafe(reason, false),
				Remedy:  "`agent-busctl key-bundle " + client.TerminalSafe(agentID, false) + "` shows why; pin a key only with `agent-busctl trust add <id> --fingerprint <hex>` after confirming the fingerprint out of band",
			}
		default:
			return &client.Error{
				Kind:    client.KindConfig,
				Op:      "trust",
				Message: "the pinned key for " + client.TerminalSafe(agentID, false) + " cannot be used: " + err.Error(),
				Remedy:  "run `agent-busctl trust remove " + client.TerminalSafe(agentID, false) + "`, then pin the key again after confirming its fingerprint",
			}
		}
	}
	res := trustShowResult{
		trustEntry: trustEntry{
			AgentID:     agentID,
			PublicKey:   base64.StdEncoding.EncodeToString(pub),
			Fingerprint: client.MessagingKeyFingerprint(pub),
			Pinned:      true,
		},
	}
	if prev, removed, terr := trustTombstoneRing(c).Tombstone(agentID); terr != nil {
		return terr
	} else if removed {
		res.RemovedBefore, res.PreviousFingerprint = true, prev
	}
	return env.out.Emit(res, func(w io.Writer) {
		fmt.Fprintf(w, "agent         %s\n", client.TerminalSafe(res.AgentID, false))
		fmt.Fprintf(w, "fingerprint   %s\n", res.Fingerprint)
		fmt.Fprintf(w, "messaging key %s\n", res.PublicKey)
		if res.RemovedBefore {
			fmt.Fprintf(w, "removed before: %s\n", previousLine(res.PreviousFingerprint))
		}
		fmt.Fprintf(w, "this is the key PINNED locally; compare it with `agent-busctl key-bundle` and with the agent's owner out of band\n")
	})
}

func trustRemove(env *cliEnv, c *client.Client, agentID string) error {
	removed, existed, err := c.UntrustPeer(agentID)
	if err != nil {
		return err
	}
	res := trustRemoveResult{AgentID: agentID, Removed: existed}
	if existed {
		e := newTrustEntry(removed)
		res.PublicKey, res.Fingerprint, res.Damaged = e.PublicKey, e.Fingerprint, e.Damaged
	}
	return env.out.Emit(res, func(w io.Writer) {
		id := client.TerminalSafe(agentID, false)
		switch {
		case !existed:
			fmt.Fprintf(w, "no key was pinned for %s; nothing removed\n", id)
		case res.Damaged:
			fmt.Fprintf(w, "removed the damaged pin for %s\n", id)
		default:
			fmt.Fprintf(w, "removed the pin for %s\nfingerprint   %s\n", id, res.Fingerprint)
		}
		if existed {
			fmt.Fprintf(w, "the removed fingerprint is kept; a later pin of a different key is shown as a key change\n")
		}
	})
}

// trustAdd pins the bus-attested key for agentID when its fingerprint equals
// fingerprint (Client.TrustPeerByFingerprint, PLUGIN-62). Every refusal that
// has a reserved code (15, 16, 17) is written as the failure object with that
// code; the rest go through the ordinary error path.
func trustAdd(ctx context.Context, env *cliEnv, c *client.Client, agentID, fingerprint string) error {
	res, err := c.TrustPeerByFingerprint(ctx, agentID, fingerprint)
	return emitTrustAdd(env, res, err)
}

// trustAddKey pins a user-supplied key for an agent on another bus when its
// fingerprint equals fingerprint (Client.TrustPeerByKey, SIGN-9-FU-XBUS-PIN).
// It never contacts a bus. Errors and output are those of trustAdd.
func trustAddKey(env *cliEnv, c *client.Client, agentID, publicKey, fingerprint string) error {
	res, err := c.TrustPeerByKey(agentID, publicKey, fingerprint)
	return emitTrustAdd(env, res, err)
}

// emitTrustAdd writes a `trust add` result, or its refusal: every refusal
// that has a reserved code (15, 16, 17) is written as the failure object with
// that code; the rest go through the ordinary error path.
func emitTrustAdd(env *cliEnv, res client.PeerTrustResult, err error) error {
	if err != nil {
		code := client.TrustExitCode(err)
		switch code {
		case client.ExitKeyBundleInvalid, client.ExitKeyBundlePinMismatch, client.ExitTrustFingerprintMismatch:
			return failKeyBundle(env, err, code)
		}
		return err
	}
	return env.out.Emit(res, func(w io.Writer) {
		id := client.TerminalSafe(res.AgentID, false)
		prev := res.PreviousFingerprint
		if prev == "" {
			prev = "unknown (the removed pin was damaged)"
		}
		switch res.Outcome {
		case client.PinKeyChange:
			fmt.Fprintf(w, "KEY CHANGE: pinned a DIFFERENT messaging key for %s than the one removed earlier\n", id)
			fmt.Fprintf(w, "previous fingerprint %s\n", prev)
			fmt.Fprintf(w, "new fingerprint      %s\n", res.Fingerprint)
		case client.PinReinstated:
			fmt.Fprintf(w, "pinned %s again: the same key that was removed earlier\nfingerprint   %s\n", id, res.Fingerprint)
		case client.PinAlreadyPinned:
			fmt.Fprintf(w, "already pinned: %s has this key pinned; nothing written\nfingerprint   %s\n", id, res.Fingerprint)
			if res.RemovedBefore && res.PreviousFingerprint != res.Fingerprint {
				fmt.Fprintf(w, "KEY CHANGE (earlier): this key replaced a removed key\n")
				fmt.Fprintf(w, "previous fingerprint %s\n", prev)
				fmt.Fprintf(w, "new fingerprint      %s\n", res.Fingerprint)
			}
		default:
			fmt.Fprintf(w, "first contact: pinned the messaging key for %s\nfingerprint   %s\n", id, res.Fingerprint)
		}
		fmt.Fprintf(w, "outcome       %s\n", res.Outcome)
		fmt.Fprintf(w, "source        %s\n", res.Source)
	})
}
