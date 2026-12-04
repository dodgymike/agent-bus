package main

import (
	"context"
	"fmt"
	"io"

	"github.com/dodgymike/agent-bus/client"
)

// adoptCommand is PLUGIN-86: copy an identity that is already enrolled into
// the project's credential store, so the plugin can use it without a new
// enrolment. The plugin's store guard refuses it when the model runs it; the
// user runs it.
func adoptCommand() command {
	return command{
		name:    "adopt",
		summary: "copy an enrolled identity into a project's store (user-run)",
		help: `agent-busctl adopt — copy an enrolled identity into a project's store.

USAGE
  agent-busctl adopt --from <store-dir> --project-scope <project-dir> [--as <agent-id>] [--json]

WHAT IT DOES
  Copies ONE enrolled identity from the credential store directory <store-dir>
  into the store for <project-dir> (the one --project-scope selects, which the
  agent-bus plugin uses). The identity keeps its agent id, keys, bus
  certificate pins and client certificate, so no new enrolment or invite is
  needed. Peer key pins (trusted-keys), the wake sender list, read cursors and
  the quarantine are copied too. Lock files, temp files and cached session
  tokens are not.

  The copied identity is selected as current in the target store. Files are
  written 0600 and directories 0700. The source is never changed: remove it
  yourself once ` + "`agent-busctl whoami --project-scope <project-dir>`" + ` shows the
  identity. Until then the same identity is in two stores.

  Nothing is sent to the bus. No key material is printed.

  Run it yourself. The agent-bus plugin refuses it when the model runs it.

REFUSED (nothing copied; the target store directory may be created)
  - <store-dir> is missing, is a symlink, or is not a directory (exit 2)
  - <store-dir> is the project's store already (exit 2)
  - <store-dir> holds several identities and --as is not given (exit 2)
  - <store-dir> holds no identity, or not the --as one (exit 3)
  - <store-dir> contains a symlink or a special file (exit 3)
  - the project's store already holds an identity or a pending enrolment,
    or a file adopt would replace with different content (exit 3)

  A re-run after an interrupted adopt completes it: a file already in the
  target with the same content is accepted.

FLAGS
  --from <dir>     the credential store directory that holds the identity
                   (the directory with identities.json in it). Required.
  --project-scope  the project directory whose store receives it. Required;
                   --identity is not accepted as the target.
  --as <agent-id>  choose the identity when <store-dir> holds several.

  If ` + client.EnvIdentityDir + ` is set to another store (often the source),
  adopt is refused, exit 2, as every command with --project-scope is. Unset
  it for this command.

EXIT CODES
  0 adopted                     3 nothing to adopt, or the target is in use
  2 bad usage
`,
		run: runAdopt,
	}
}

func runAdopt(_ context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("adopt", env.g)
	from := fs.String("from", "", "the credential store directory that holds the identity")
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			return err
		}
		return flagError("agent-busctl adopt", diagnostics, err)
	}
	env.out.json = env.g.json

	if rest := fs.Args(); len(rest) > 0 {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "adopt",
			Message: fmt.Sprintf("unexpected argument %q", client.TerminalSafe(rest[0], false)),
			Remedy:  "run `agent-busctl adopt --from <store-dir> --project-scope <project-dir>`",
		}
	}
	if *from == "" {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "adopt",
			Message: "--from is required",
			Remedy:  "pass --from <store-dir>, the directory that holds the enrolled identity",
		}
	}
	if !env.g.projectScope.set {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "adopt",
			Message: "--project-scope is required",
			Remedy:  "pass --project-scope <project-dir>, the project whose store receives the identity",
		}
	}
	to, err := env.resolveIdentityDir()
	if err != nil {
		return err
	}

	res, warnings, err := client.Adopt(*from, to, env.g.as)
	for _, w := range warnings {
		fmt.Fprintf(env.stderr, "agent-busctl: WARNING: %s\n", client.TerminalSafe(w, false))
	}
	if err != nil {
		return err
	}
	return env.out.Emit(res, func(w io.Writer) {
		fmt.Fprintf(w, "adopted %s\n", client.TerminalSafe(res.Identity.AgentID, false))
		fmt.Fprintf(w, "  bus   %s (%s)\n", client.TerminalSafe(res.Identity.BusID, false), client.TerminalSafe(res.Identity.BusURL, false))
		fmt.Fprintf(w, "  store %s\n", client.TerminalSafe(res.StoreDir, false))
		fmt.Fprintf(w, "  from  %s (left in place)\n", client.TerminalSafe(res.From, false))
		fmt.Fprintf(w, "  copied %d entries\n", len(res.Copied))
	})
}
