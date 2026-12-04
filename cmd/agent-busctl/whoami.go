package main

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"

	"github.com/dodgymike/agent-bus/client"
)

func whoamiCommand() command {
	return command{
		name:    "whoami",
		summary: "show the identity this shell acts as",
		help: `agent-busctl whoami — show which identity commands will act as.

USAGE
  agent-busctl whoami [--verify] [--all]

WHAT IT DOES
  Prints the current identity from the credential store. Nothing is sent to
  the bus unless you pass --verify.

FLAGS
  --all      list every enrolled identity, marking the current one with '*'.
  --verify   actually authenticate: ask the bus for a session token, sign it,
             and report when the session expires. This is the only way to
             tell a stored credential the bus still honours from one it has
             forgotten — sessions do not survive a bus restart, and neither
             does an enrolment if the bus was rebuilt with a fresh data
             directory.

WHICH IDENTITY
  --as <agent-id> (or ` + client.EnvAgentID + `) for one command, without changing
  anything; ` + "`agent-busctl use`" + ` to change the stored selection. Parallel agents
  sharing a credential store should prefer --as.

EXIT CODES
  0 ok                          4 the bus rejected the credential (--verify)
  2 bad usage                   5 the bus is unreachable (--verify)
  3 no identity enrolled or selected
  8 nothing to report (--all found an empty store)

MESSAGING KEY
  Prints the fingerprint (lowercase hex SHA-256 of the 32-byte public key) of
  the messaging key stored in the credential, as messaging_key_fingerprint in
  --json. It is "" in --json and "none" in human output when the credential
  has no key. Also prints the messaging PUBLIC key itself (standard base64,
  44 characters), as messaging_public_key in --json ("" when there is no
  key). Give BOTH values to the owner of an agent on ANOTHER bus, over a
  channel the bus does not carry, so they can pin you with
  ` + "`agent-busctl trust add <your-id> --public-key <key> --fingerprint <fp>`" + `.
  whoami only reads the key; it never creates one.

STORE DIRECTORY
  The resolved credential store directory is reported as store_dir in --json
  and as a "store" line in human output. It is reported even when nothing is
  enrolled: exit 3 still applies, and the --json failure object carries
  store_dir alongside ok/error/kind/remedy/exit_code, so a hook can read the
  path to export as ` + client.EnvIdentityDir + ` before the first enrolment.
  Works with --project-scope <dir>.
`,
		run: runWhoami,
	}
}

// whoamiResult is the JSON shape of `whoami`. It embeds Identity, so agent_id,
// bus_id, name, bus_url, public_key and enrolled_at appear at the top level.
type whoamiResult struct {
	client.Identity

	// IsCurrent reports whether this identity is the STORED selection, as
	// opposed to one chosen for this command alone by --as / AGENT_BUS_AGENT_ID.
	//
	// Named is_current rather than current because `whoami --all` and `logout`
	// carry a `current_agent_id` STRING; one key that is a bool in one
	// subcommand and a string in another makes `jq .current` unpredictable.
	IsCurrent bool `json:"is_current"`

	// StoreDir is the credential store directory this command resolved
	// (--project-scope, --identity, AGENT_BUS_IDENTITY or the default). The
	// plugin's SessionStart hook reads it to export AGENT_BUS_IDENTITY.
	StoreDir string `json:"store_dir"`

	// MessagingKeyFingerprint is the lowercase hex SHA-256 of the raw 32-byte
	// public messaging key stored in the credential (client.MessagingKeyFingerprint),
	// the same value a peer compares out of band. Always present; "" means the
	// credential has no messaging key. whoami never mints one.
	MessagingKeyFingerprint string `json:"messaging_key_fingerprint"`

	// MessagingPublicKey is the standard base64 of that same public key, the
	// value a peer on ANOTHER bus passes to `trust add --public-key`
	// (SIGN-9-FU-XBUS-PIN). Always present; "" exactly when
	// MessagingKeyFingerprint is "". Distinct from public_key, which is the
	// AUTH key the bus holds.
	MessagingPublicKey string `json:"messaging_public_key"`

	// MessagingKeyError is set only when a key is stored but cannot be read
	// (damaged seed). It never contains key bytes.
	MessagingKeyError string `json:"messaging_key_error,omitempty"`

	// Session is present only with --verify.
	Session *client.SessionInfo `json:"session,omitempty"`
}

// whoamiNoIdentity is the --json failure object when the resolved store has no
// usable identity. It is client.ErrorPayload plus store_dir, so a caller that
// needs the path before anything is enrolled can still read it. Exit code 3.
type whoamiNoIdentity struct {
	client.ErrorPayload
	StoreDir string `json:"store_dir"`
}

// whoamiExit carries the exit code to root.go after whoami has already written
// its own failure object (the ExitCode() mechanism `ack-status` uses), so root
// renders nothing more.
type whoamiExit struct{ code int }

func (e whoamiExit) Error() string { return fmt.Sprintf("whoami: exit %d", e.code) }
func (e whoamiExit) ExitCode() int { return e.code }

// reportNoIdentity renders a "local config not ready" failure (exit 3) with the
// store directory included, and returns the exit carrier. Any other error is
// returned unchanged for root.go to render as usual.
func reportNoIdentity(env *cliEnv, storeDir string, err error) error {
	if client.ExitCode(err) != client.ExitConfig {
		return err
	}
	if env.out.json {
		payload := whoamiNoIdentity{ErrorPayload: client.NewErrorPayload(err), StoreDir: storeDir}
		body, merr := json.Marshal(payload)
		if merr != nil {
			return err
		}
		fmt.Fprintf(env.out.stdout, "%s\n", body)
		return whoamiExit{code: payload.ExitCode}
	}
	code := env.out.Fail(err)
	fmt.Fprintf(env.out.stderr, "  store: %s\n", client.TerminalSafe(storeDir, false))
	return whoamiExit{code: code}
}

// whoamiListResult is the JSON shape of `whoami --all`.
type whoamiListResult struct {
	Identities []client.Identity `json:"identities"`

	// CurrentAgentID is the stored selection, or "" when none is selected.
	CurrentAgentID string `json:"current_agent_id"`

	// StoreDir is the credential store directory that was listed.
	StoreDir string `json:"store_dir"`

	// Pending lists enrolments whose outcome is unknown — an attempt that was
	// interrupted before the bus answered. Each carries the idempotency key
	// that RESUMES it, which is the only handle to key material already on
	// disk. Omitted when there are none.
	Pending []client.PendingEnrolment `json:"pending,omitempty"`
}

func runWhoami(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("whoami", env.g)
	var (
		all    = fs.Bool("all", false, "list every enrolled identity")
		verify = fs.Bool("verify", false, "authenticate against the bus")
	)
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			return err
		}
		return flagError("agent-busctl whoami", diagnostics, err)
	}
	if err := requireNoArgs("whoami", fs.Args()); err != nil {
		return err
	}
	env.out.json = env.g.json

	c, err := env.client()
	if err != nil {
		return err
	}

	storeDir := c.Store().Dir()

	if *all {
		if *verify {
			return &client.Error{
				Kind:    client.KindUsage,
				Op:      "whoami",
				Message: "--all and --verify cannot be combined",
				Remedy:  "verify one identity at a time: `agent-busctl whoami --verify --as <agent-id>`",
			}
		}
		return runWhoamiAll(env, c, storeDir)
	}

	id, err := c.Identity()
	if err != nil {
		return reportNoIdentity(env, storeDir, err)
	}
	// Ask the STORE which identity is selected. Deriving it from env.g.as was
	// wrong in both directions: that field holds the --as FLAG only, so
	// AGENT_BUS_AGENT_ID (which CONTRACTS-CLI.md tells parallel agents to
	// prefer) reported is_current=true for a non-current identity, and
	// `--as <the actual selection>` reported false.
	_, current, err := c.Identities()
	if err != nil {
		return err
	}
	res := whoamiResult{Identity: id, IsCurrent: id.AgentID == current, StoreDir: storeDir}

	// Read the key already in the credential. Resolve + Credential.MessagingPublicKey
	// are read-only; Client.MessagingPublicKey and Store.EnsureMessagingKey
	// MINT on first use and must not be called from here.
	cred, err := c.Store().Resolve(id.AgentID)
	if err != nil {
		return err
	}
	if cred.MessagingKeySeed != "" {
		// A damaged seed must not fail the whole command: whoami is the
		// diagnostic, and plugin hooks read store_dir from it. Report the
		// damage in the output instead.
		encoded, perr := cred.MessagingPublicKey()
		raw, derr := base64.StdEncoding.DecodeString(encoded)
		switch {
		case perr != nil:
			res.MessagingKeyError = perr.Error()
		case derr != nil:
			res.MessagingKeyError = derr.Error()
		default:
			res.MessagingKeyFingerprint = client.MessagingKeyFingerprint(ed25519.PublicKey(raw))
			res.MessagingPublicKey = base64.StdEncoding.EncodeToString(raw)
		}
	}

	if *verify {
		// VerifySession, NOT EnsureSession: --verify must hit the bus. See
		// client.VerifySession for why the cached path is wrong here.
		info, verr := c.VerifySession(ctx)
		if verr != nil {
			return verr
		}
		res.Session = &info
	}

	return env.out.Emit(res, func(w io.Writer) {
		fmt.Fprintf(w, "%s\n", res.AgentID)
		fmt.Fprintf(w, "  bus      %s (%s)\n", res.BusID, res.BusURL)
		writePinnedCerts(w, "  cert     ", res.BusFingerprints)
		fmt.Fprintf(w, "  name     %s\n", client.TerminalSafe(res.Name, false))
		fmt.Fprintf(w, "  enrolled %s\n", res.EnrolledAt)
		if res.MessagingKeyError != "" {
			fmt.Fprintf(w, "  msg key  damaged: %s\n", client.TerminalSafe(res.MessagingKeyError, false))
		} else if res.MessagingKeyFingerprint == "" {
			fmt.Fprintf(w, "  msg key  none (this credential has no messaging key)\n")
		} else {
			fmt.Fprintf(w, "  msg key  %s\n", res.MessagingKeyFingerprint)
			fmt.Fprintf(w, "  msg pub  %s\n", res.MessagingPublicKey)
		}
		fmt.Fprintf(w, "  store    %s\n", client.TerminalSafe(res.StoreDir, false))
		if res.Session != nil {
			fmt.Fprintf(w, "  session  verified, expires %s (refresh at %s)\n",
				res.Session.ExpiresAt, res.Session.RefreshAt)
		}
	})
}

func runWhoamiAll(env *cliEnv, c *client.Client, storeDir string) error {
	ids, current, err := c.Identities()
	if err != nil {
		return err
	}
	pending, err := c.Store().ListPending()
	if err != nil {
		return err
	}
	if len(ids) == 0 && len(pending) == 0 {
		// "Nothing to report" is its own exit code so an agent can branch on
		// an empty store without parsing text.
		return &client.Error{
			Kind:    client.KindEmpty,
			Op:      "whoami",
			Message: "no identities are enrolled",
			Remedy:  "enrol with an invite: `agent-busctl enrol --invite-file <file> --name <name>`; in a Claude Code plugin session, ask the user to run `/agent-bus:join <invite-file> <name>`",
		}
	}
	res := whoamiListResult{Identities: ids, CurrentAgentID: current, StoreDir: storeDir, Pending: pending}
	return env.out.Emit(res, func(w io.Writer) {
		for _, id := range ids {
			marker := " "
			if id.AgentID == current {
				marker = "*"
			}
			fmt.Fprintf(w, "%s %-40s %s\n", marker, id.AgentID, id.BusURL)
		}
		if len(pending) > 0 {
			fmt.Fprintf(w, "\nunfinished enrolments — the bus may already have applied these:\n")
			for _, p := range pending {
				fmt.Fprintf(w, "  %s at %s, started %s\n", client.TerminalSafe(p.Name, false), p.BusURL, p.CreatedAt)
				// An INVITED attempt must be resumed with the SAME invite: the
				// bus fingerprints the invite id, so a different one is "same
				// key + different payload" and is refused before it is sent
				// (INVITE-CLIENT-FU-PENDINGINVITE). Printing the --bus form for
				// one of those would be printing a command that now fails, so
				// the invited case gets its own line — and the invite carries
				// the address and the pin, which is why --bus disappears from
				// it rather than being kept alongside.
				if p.InviteID != "" {
					// TerminalSafe for the same reason `enrol` uses it on the
					// invite id it prints: this value came off DISK, and the
					// store is a file. It was charset-checked by
					// client.Invite.Validate before it was written, so this is
					// the second of two independent checks — which is what a
					// line that renders stored text to a terminal has to have,
					// because a raw "\x1b[2K\r…" would erase this line and print
					// a forged one in its place.
					safeInvite := client.TerminalSafe(p.InviteID, false)
					fmt.Fprintf(w, "    redeeming invite %s\n", safeInvite)
					fmt.Fprintf(w, "    resume: agent-busctl enrol --invite-file <the file holding invite %s> --name %s --idempotency-key %s\n",
						safeInvite, client.TerminalSafe(p.Name, false), p.IdempotencyKey)
					continue
				}
				fmt.Fprintf(w, "    resume: agent-busctl enrol --bus %s --name %s --idempotency-key %s\n",
					p.BusURL, client.TerminalSafe(p.Name, false), p.IdempotencyKey)
			}
		}
	})
}
