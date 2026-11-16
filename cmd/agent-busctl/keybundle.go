package main

// `agent-busctl key-bundle <agent-id>` (CRYPTO-4): fetch a bus-attested
// messaging-key bundle, verify it under the bus signing key this identity took
// from its INVITE, compare it with the local pin, and print the fingerprint.
// READ-ONLY: it never pins.
//
// It is its own command rather than `trust show` on purpose (DECISIONS.md,
// CRYPTO-4): PLUGIN-56 owns `trust list|show|remove`, which read only the LOCAL
// trust store, and PLUGIN-62 owns `trust add`, which writes it. Keeping the
// network fetch here leaves the `trust` group local-only, avoids two tasks
// editing one command, and gives PLUGIN-62 client.FetchKeyBundle to call.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/dodgymike/agent-bus/client"
)

func keyBundleCommand() command {
	return command{
		name:    "key-bundle",
		summary: "fetch and verify a bus-attested messaging key (read-only)",
		help: `agent-busctl key-bundle — fetch and VERIFY another agent's messaging key.

USAGE
  agent-busctl key-bundle <bus-id>.<agent-id> [--json]

WHAT IT DOES
  Asks your bus for the agent's messaging-key bundle (GET /v1/keys/bundle),
  verifies the bus's Ed25519 signature over it with the bus SIGNING key your
  identity stored from its invite, and prints the key and its fingerprint
  (lowercase hex SHA-256 of the raw 32-byte key). Compare that fingerprint
  with the agent's owner OUT OF BAND before trusting it.

  It NEVER pins. It only reads the local trust store to compare: "pinned"
  is true when the same key is already pinned. Pinning is a separate,
  deliberate act.

  The agent must be on YOUR bus: a bus attests only its own agents.

THE BUS SIGNING KEY COMES ONLY FROM YOUR INVITE
  An identity enrolled from an invite minted before this feature, or
  without an invite, holds no bus signing key and is refused (exit 3). The
  client never asks the bus for that key. Re-enrol from a fresh invite.

EXIT CODES
  0  verified
  2  bad usage (not a fully-qualified id, or an agent on another bus)
  3  this identity holds no bus signing key, or the trust store is unreadable
  4  the bus rejected the credential
  5  the bus is unreachable
  7  the bus refused: no such agent on this bus (never enrolled, or left),
     or the agent registered no messaging key at enrolment
  9  the bus does not serve this route (older bus)
  15 the bundle did NOT verify under your bus signing key — do not trust it
  16 the bundle verified, but the key differs from the one pinned locally —
     treat as a possible substitution; never re-pin without an out-of-band
     check
`,
		run: runKeyBundle,
	}
}

// keyBundleResult is the --json success shape: ok plus client.KeyBundle.
type keyBundleResult struct {
	OK bool `json:"ok"`
	client.KeyBundle
}

// keyBundleExit carries the reserved exit code (15/16) to root.go after the
// failure object is written.
type keyBundleExit struct{ code int }

func (e keyBundleExit) Error() string { return fmt.Sprintf("key-bundle: exit %d", e.code) }
func (e keyBundleExit) ExitCode() int { return e.code }

func runKeyBundle(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("key-bundle", env.g)
	// Parsed in passes so a flag may follow the positional (as ack-status).
	rest := make([]string, 0, 1)
	for {
		if err := fs.Parse(args); err != nil {
			if err == flagErrHelp {
				return err
			}
			return flagError("agent-busctl key-bundle", diagnostics, err)
		}
		tail := fs.Args()
		if len(tail) == 0 {
			break
		}
		rest = append(rest, tail[0])
		args = tail[1:]
	}
	if len(rest) != 1 {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "key-bundle",
			Message: fmt.Sprintf("expected exactly one agent id, got %d arguments", len(rest)),
			Remedy:  "run `agent-busctl key-bundle <bus-id>.<agent-id>`; find ids with `agent-busctl agents`",
		}
	}
	env.out.json = env.g.json

	c, err := env.client()
	if err != nil {
		return err
	}
	bundle, err := c.FetchKeyBundle(ctx, rest[0])
	if err != nil {
		code := client.KeyBundleExitCode(err)
		if code != client.ExitKeyBundleInvalid && code != client.ExitKeyBundlePinMismatch {
			return err
		}
		return failKeyBundle(env, err, code)
	}
	return env.out.Emit(keyBundleResult{OK: true, KeyBundle: bundle}, func(w io.Writer) {
		pinned := "no (not pinned locally)"
		if bundle.Pinned {
			pinned = "yes (matches the local pin)"
		}
		fmt.Fprintf(w, "agent         %s\n", client.TerminalSafe(bundle.AgentID, false))
		fmt.Fprintf(w, "fingerprint   %s\n", bundle.Fingerprint)
		fmt.Fprintf(w, "messaging key %s\n", bundle.MessagingPublicKey)
		fmt.Fprintf(w, "key epoch     %d\n", bundle.KeyEpoch)
		fmt.Fprintf(w, "issued at     %s\n", bundle.IssuedAt)
		fmt.Fprintf(w, "not after     %s\n", bundle.NotAfter)
		fmt.Fprintf(w, "pinned        %s\n", pinned)
		fmt.Fprintf(w, "verified under the bus signing key from your invite; compare the fingerprint out of band before trusting it\n")
	})
}

// failKeyBundle writes the standard failure object with a reserved key-bundle
// exit code in it, and returns the carrier for that code.
func failKeyBundle(env *cliEnv, err error, code int) error {
	payload := client.NewErrorPayload(err)
	payload.ExitCode = code
	if env.out.json {
		if body, merr := json.Marshal(payload); merr == nil {
			_, _ = env.stdout.Write(append(body, '\n'))
			return keyBundleExit{code: code}
		}
	}
	fmt.Fprintf(env.stderr, "agent-busctl: %s\n", payload.Error)
	if payload.Remedy != "" {
		fmt.Fprintf(env.stderr, "  try: %s\n", payload.Remedy)
	}
	return keyBundleExit{code: code}
}
