package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/client/artifact"
	"github.com/dodgymike/agent-bus/client/artifact/gitadapter"
)

// `agent-busctl artifact` is the agent-facing half of ART Phase 1 (ART-1,
// ART-15). An inline artifact is an ordinary direct message whose body is a v1
// envelope (client/artifact, PROTOCOL.md section 15), so:
//
//   - send is client.Send with an envelope for a body: the same idempotency
//     key handling, the same size limit, the same signature;
//   - receive reads messages, writes each artifact with artifact.WriteFile,
//     and then acknowledges it with client.Ack. The ACK correlation key is the
//     message's correlation key. No new id, state, frame or class exists.
//
// This file holds flag parsing, the exit-code mapping and rendering only. The
// envelope, the safe write and the git calls are in the importable packages,
// so an embedding agent can do the same thing without this binary.

const (
	// artifactDefaultMediaType is the --type default for --file.
	artifactDefaultMediaType = "application/octet-stream"
	// artifactDefaultPatchName and artifactDefaultBundleName are the --name
	// defaults for the git sources. Both pass artifact.ValidateFileName.
	artifactDefaultPatchName  = "changes.patch"
	artifactDefaultBundleName = "changes.bundle"
)

// artifactExitCodes is the EXIT CODES table both subcommands share. It is the
// group help's table too, which TestHelpExitCodeTablesAgreeWithClientExitCodes
// checks against client/errors.go. One column, so no row can be read as
// belonging to its neighbour.
const artifactExitCodes = `EXIT CODES
  0 ok: every artifact handled was delivered (receive), or the send is durable
  1 internal error
  2 bad usage, or a --dir, --repo or --verify-git directory that is not usable
  3 no usable identity, or git is not installed
  4 credential rejected
  5 the bus is unreachable
  6 the bus reported an error of its own
  7 the bus refused the request (incl. a 409: a send key reused for other
    content, or an ack that conflicts with an outcome already recorded)
  8 nothing to report: no artifact was pending (receive)
  9 the bus has no route for this request: it is older than this client
  10 a different file already exists at the target name
  11 published, but a step after publishing failed; the file is on disk and
     verified, and it was NOT acknowledged
  12 the envelope is not valid, or its content does not match its declared
     size or sha256
  13 unsafe filename: outside [A-Za-z0-9._-], 1-128 bytes, no leading '.'
  14 the git check ran and did not pass, or the content is not the git data
     its media type names
`

func artifactCommand() command {
	return command{
		name:    "artifact",
		summary: "send or receive a file as an inline artifact",
		help: `agent-busctl artifact — send or receive one file as an inline artifact.

USAGE
  agent-busctl artifact send --to <id> --file <path> [--type <media>] [--name <name>]
  agent-busctl artifact send --to <id> --git-patch <range> [--base <rev>] [--repo <dir>]
  agent-busctl artifact send --to <id> --git-bundle <rev> [--git-bundle <rev> ...] [--repo <dir>]
  agent-busctl artifact receive --dir <dir> [--verify-git <repo>] [--cursor <c>]

SUBCOMMANDS
  send     wrap one file, git patch or git bundle in a v1 envelope and send it
           to ONE agent as an ordinary direct message
  receive  write each pending artifact into a directory you name, then
           acknowledge it: delivered once the file is durable, refused otherwise

WHAT AN ARTIFACT IS
  A direct message whose body is a v1 envelope: one header line (media type,
  filename, size, sha256) and the bytes. The bus does not know it is an
  artifact. The content limit is 64512 bytes. There is no encryption beyond
  TLS, and nothing scans the content. Run ` + "`agent-busctl artifact send --help`" + `
  and ` + "`agent-busctl artifact receive --help`" + ` for the details.

` + artifactExitCodes,
		run: runArtifact,
	}
}

func runArtifact(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("artifact", env.g)
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			return err
		}
		return flagError("agent-busctl artifact", diagnostics, err)
	}
	env.out.json = env.g.json

	rest := fs.Args()
	if len(rest) == 0 {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "artifact",
			Message: "no subcommand",
			Remedy:  "run `agent-busctl artifact send --help` or `agent-busctl artifact receive --help`",
		}
	}
	switch rest[0] {
	case "send":
		return runArtifactSend(ctx, env, rest[1:])
	case "receive":
		return runArtifactReceive(ctx, env, rest[1:])
	default:
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "artifact",
			Message: fmt.Sprintf("unknown subcommand %q", rest[0]),
			Remedy:  "known subcommands: send, receive",
		}
	}
}

// artifactExit carries an artifact exit code to root.go after the result (or
// the failure object) has already been written. root.go returns ExitCode()
// and renders nothing more.
type artifactExit struct{ code int }

func (e artifactExit) Error() string { return fmt.Sprintf("artifact: exit %d", e.code) }
func (e artifactExit) ExitCode() int { return e.code }

// artifactErrorExit maps a client/artifact or gitadapter error to its exit
// code. One sentinel maps to one code whichever function returned it
// (Encode, Decode, WriteFile). ok is false when err is none of them.
func artifactErrorExit(err error) (code int, ok bool) {
	switch {
	case errors.Is(err, artifact.ErrExists):
		return client.ExitArtifactExists, true
	case errors.Is(err, artifact.ErrPublished):
		return client.ExitArtifactPublished, true
	case errors.Is(err, artifact.ErrInvalidName):
		return client.ExitArtifactUnsafeName, true
	case errors.Is(err, artifact.ErrDigestMismatch),
		errors.Is(err, artifact.ErrSizeMismatch),
		errors.Is(err, artifact.ErrTrailingBytes):
		return client.ExitArtifactIntegrity, true
	}
	return 0, false
}

// failArtifact writes err as the standard failure object with an artifact
// exit code in it, and returns the carrier for that code. Used where a
// failure has an artifact code rather than the code its Kind implies.
func failArtifact(env *cliEnv, err *client.Error, code int) error {
	payload := client.NewErrorPayload(err)
	payload.ExitCode = code
	if env.out.json {
		// The same object output.Fail writes, on stdout, with the code set.
		if body, merr := json.Marshal(payload); merr == nil {
			_, _ = env.stdout.Write(append(body, '\n'))
			return artifactExit{code: code}
		}
	}
	fmt.Fprintf(env.stderr, "agent-busctl: %s\n", payload.Error)
	if payload.Remedy != "" {
		fmt.Fprintf(env.stderr, "  try: %s\n", payload.Remedy)
	}
	return artifactExit{code: code}
}

// ---- send ------------------------------------------------------------------

func artifactSendHelp() string {
	return `agent-busctl artifact send — send one file, git patch or git bundle to ONE agent.

USAGE
  agent-busctl artifact send --to <id> --file <path> [--type <media>] [--name <name>]
  agent-busctl artifact send --to <id> --git-patch <range> [--base <rev>] [--repo <dir>] [--name <name>]
  agent-busctl artifact send --to <id> --git-bundle <rev> [--git-bundle <rev> ...] [--repo <dir>] [--name <name>]

WHAT IT DOES
  Builds a v1 artifact envelope (PROTOCOL.md section 15) and sends it as an
  ordinary direct message, exactly as ` + "`agent-busctl send`" + ` would: the bus makes
  it durable before this returns. The artifact's id is the message id the bus
  mints; pass it to ` + "`agent-busctl ack-status <message-id>`" + ` to see whether the
  recipient wrote it (delivered) or refused it.

  EXACTLY ONE recipient (ART-1 D6). Sending to several agents is several sends.
  Broadcast is not supported.

SOURCES (exactly one)
  --file <path>         a regular file of at most 64512 bytes
  --git-patch <range>   ` + "`git format-patch --stdout <range>`" + ` run in --repo; with
                        --base <rev> git also writes a base-commit line
  --git-bundle <rev>    ` + "`git bundle create`" + ` for the revs, run in --repo; repeat
                        the flag for each rev, e.g. --git-bundle v1..main

FLAGS
  --to <id>                the recipient's fully-qualified ` + "`<bus-id>.<agent-id>`" + `
  --type <media>           media type for --file, lowercase type/subtype, no
                           parameters; default ` + artifactDefaultMediaType + `. The git
                           sources always use text/x-patch or
                           application/x-git-bundle
  --name <name>            the advisory filename: 1-128 bytes of [A-Za-z0-9._-],
                           not starting with '.'. Default: the --file base name,
                           ` + artifactDefaultPatchName + ` or ` + artifactDefaultBundleName + `. Anything else is
                           refused, never rewritten (exit 13)
  --repo <dir>             the TOP of the repository for the git sources;
                           default the current directory. git runs with hooks,
                           pagers, external diff and every fetch transport off
  --idempotency-key <key>  retry a specific earlier send (see ` + "`agent-busctl send --help`" + `)

IDEMPOTENCY
  As for ` + "`agent-busctl send`" + `: omit --idempotency-key and one key is minted and
  printed. Re-running with that key and the SAME artifact is a retry that
  returns the original message; the same key with different content is a 409
  (exit 7). A git source must produce the same bytes on the retry, so retry
  from the same repository state.

OUTPUT
  Human: the message id, recipient, artifact name, type, size and sha256, and
  the idempotency key.
  --json: the ` + "`agent-busctl send`" + ` fields (message_id, seq, from, broadcast, to,
  sent_at, content_sha256, replayed, idempotency_key) plus "artifact":
  {source, name, media_type, size, sha256}. content_sha256 is the hash of the
  whole envelope; artifact.sha256 is the hash of the file.

` + artifactExitCodes
}

// revList accumulates a repeated --git-bundle flag.
type revList []string

func (r *revList) String() string { return strings.Join(*r, " ") }
func (r *revList) Set(v string) error {
	*r = append(*r, v)
	return nil
}

// artifactMeta describes the artifact inside a sent envelope.
type artifactMeta struct {
	Source    string `json:"source"` // "file", "git-patch" or "git-bundle"
	Name      string `json:"name"`
	MediaType string `json:"media_type"`
	Size      int    `json:"size"`
	SHA256    string `json:"sha256"`
}

// artifactSendOutput is the send result: client.SendResult's fields, flattened,
// plus the artifact.
type artifactSendOutput struct {
	client.SendResult
	Artifact artifactMeta `json:"artifact"`
}

func runArtifactSend(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("artifact send", env.g)
	var (
		to                   recipientList
		bundle               revList
		file                 = fs.String("file", "", "send this regular file")
		mtype                = fs.String("type", "", "media type for --file (default "+artifactDefaultMediaType+")")
		name                 = fs.String("name", "", "advisory filename, [A-Za-z0-9._-], 1-128 bytes")
		patch                = fs.String("git-patch", "", "send `git format-patch --stdout` for this range")
		base                 = fs.String("base", "", "with --git-patch: write a base-commit line for this revision")
		repo                 = fs.String("repo", ".", "the top of the repository the git sources run in")
		idemKey              = fs.String("idempotency-key", "", "retry a specific earlier send under its own key")
		repoGiven, typeGiven bool
	)
	fs.Var(&to, "to", "the recipient's fully-qualified <bus-id>.<agent-id>")
	fs.Var(&bundle, "git-bundle", "send a git bundle of this rev; repeat for each rev")
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			fmt.Fprint(env.stdout, artifactSendHelp())
			return printedHelp{}
		}
		return flagError("agent-busctl artifact send", diagnostics, err)
	}
	env.out.json = env.g.json
	if err := requireNoArgs("artifact send", fs.Args()); err != nil {
		return err
	}
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "repo":
			repoGiven = true
		case "type":
			typeGiven = true
		}
	})

	usage := func(msg, remedy string) error {
		return &client.Error{Kind: client.KindUsage, Op: "artifact send", Message: msg, Remedy: remedy}
	}
	switch len(to) {
	case 0:
		return usage("no recipient", "pass --to <bus-id>.<agent-id>; list agents with `agent-busctl agents`")
	case 1:
		if to[0] == "" {
			// An unset shell variable. Named here so the failure says
			// "artifact send", not the generic send's "no recipient".
			return usage("--to was given an empty value", "pass --to <bus-id>.<agent-id>; list agents with `agent-busctl agents`")
		}
	default:
		return usage("an artifact goes to exactly one recipient; --to was given more than once",
			"send once per recipient (ART-1 D6: no fan-out for artifacts)")
	}

	sources := 0
	for _, set := range []bool{*file != "", *patch != "", len(bundle) > 0} {
		if set {
			sources++
		}
	}
	if sources != 1 {
		return usage("give exactly one of --file, --git-patch and --git-bundle",
			"run `agent-busctl artifact send --help`")
	}
	if *base != "" && *patch == "" {
		return usage("--base applies only to --git-patch", "drop --base, or send with --git-patch")
	}
	if typeGiven && *file == "" {
		return usage("--type applies only to --file; the git sources have fixed media types",
			"drop --type")
	}
	if repoGiven && *file != "" {
		return usage("--repo applies only to --git-patch and --git-bundle", "drop --repo")
	}

	var (
		envelope []byte
		meta     artifactMeta
		content  []byte
		err      error
	)
	switch {
	case *file != "":
		meta.Source = "file"
		meta.Name = *name
		if meta.Name == "" {
			meta.Name = filepath.Base(*file)
		}
		meta.MediaType = *mtype
		if meta.MediaType == "" {
			meta.MediaType = artifactDefaultMediaType
		}
		content, err = readArtifactFile(*file)
		if err != nil {
			return err
		}
		envelope, err = artifact.Encode(meta.MediaType, meta.Name, content)
	default:
		gctx, cancel := context.WithTimeout(ctx, gitadapter.GitCommandTimeout)
		defer cancel()
		if *patch != "" {
			meta.Source, meta.MediaType, meta.Name = "git-patch", gitadapter.MediaTypeGitPatch, *name
			if meta.Name == "" {
				meta.Name = artifactDefaultPatchName
			}
			// The name is checked before git runs, so a bad --name fails fast
			// with exit 13 instead of after a format-patch.
			if err = artifact.ValidateFileName(meta.Name); err == nil {
				content, err = gitadapter.GitFormatPatch(gctx, *repo, *patch, *base)
			}
			if err == nil {
				envelope, err = gitadapter.EncodeGitPatch(meta.Name, content)
			}
		} else {
			meta.Source, meta.MediaType, meta.Name = "git-bundle", gitadapter.MediaTypeGitBundle, *name
			if meta.Name == "" {
				meta.Name = artifactDefaultBundleName
			}
			if err = artifact.ValidateFileName(meta.Name); err == nil {
				content, err = gitadapter.GitCreateBundle(gctx, *repo, bundle)
			}
			if err == nil {
				envelope, err = gitadapter.EncodeGitBundle(meta.Name, content)
			}
		}
	}
	if err != nil {
		return artifactSendError(env, err)
	}
	meta.Size = len(content)
	sum := sha256.Sum256(content)
	meta.SHA256 = hex.EncodeToString(sum[:])

	c, err := env.client()
	if err != nil {
		return err
	}
	res, err := c.Send(ctx, client.SendOptions{To: to[0], Body: envelope, IdempotencyKey: *idemKey})
	if err != nil {
		return err
	}
	out := artifactSendOutput{SendResult: res, Artifact: meta}
	return env.out.Emit(out, func(w io.Writer) {
		fmt.Fprintf(w, "sent artifact %s as %s\n", client.TerminalSafe(meta.Name, false), client.TerminalSafe(res.MessageID, false))
		fmt.Fprintf(w, "  to         %s\n", client.TerminalSafe(strings.Join(res.To, ", "), false))
		fmt.Fprintf(w, "  type       %s\n", client.TerminalSafe(meta.MediaType, false))
		fmt.Fprintf(w, "  size       %d bytes\n", meta.Size)
		fmt.Fprintf(w, "  sha256     %s\n", meta.SHA256)
		fmt.Fprintf(w, "  key        %s\n", client.TerminalSafe(res.IdempotencyKey, false))
		if res.Replayed {
			fmt.Fprintf(w, "  note       replayed — the bus had already accepted this artifact under this key; this is the ORIGINAL result\n")
		}
		fmt.Fprintf(w, "  delivery   agent-busctl ack-status %s\n", client.TerminalSafe(res.MessageID, false))
	})
}

// artifactSendError classifies a local failure to build the envelope.
func artifactSendError(env *cliEnv, err error) error {
	e := &client.Error{Kind: client.KindUsage, Op: "artifact send", Message: err.Error(), Err: err}
	if code, ok := artifactErrorExit(err); ok {
		e.Remedy = "name the artifact with --name: 1-128 bytes of [A-Za-z0-9._-], not starting with '.'"
		return failArtifact(env, e, code)
	}
	switch {
	case errors.Is(err, artifact.ErrTooLarge):
		e.Remedy = fmt.Sprintf("an inline artifact holds at most %d bytes; send a smaller range or a reference to the content", artifact.MaxContentBytes)
	case errors.Is(err, artifact.ErrInvalidMediaType):
		e.Remedy = "pass --type as lowercase type/subtype with no parameters, e.g. text/plain"
	case errors.Is(err, gitadapter.ErrGitUnavailable):
		e.Kind = client.KindConfig
		e.Remedy = "install git 2.24 or later and put it on PATH"
	case errors.Is(err, gitadapter.ErrGitRepo):
		e.Remedy = "pass --repo as the TOP directory of a full (not partial) clone"
	case errors.Is(err, gitadapter.ErrGitRevision):
		e.Remedy = "pass a ref, commit or range that does not start with '-' and has no spaces"
	case errors.Is(err, gitadapter.ErrNotGitPatch), errors.Is(err, gitadapter.ErrNotGitBundle):
		e.Remedy = "check the range or revs name at least one commit"
	default:
		e.Kind = client.KindInternal
		e.Remedy = "check the file or repository is readable"
	}
	return e
}

// readArtifactFile reads a regular file of at most artifact.MaxContentBytes.
func readArtifactFile(path string) ([]byte, error) {
	usage := func(msg string, err error) error {
		return &client.Error{Kind: client.KindUsage, Op: "artifact send", Message: msg,
			Remedy: "pass --file as a readable regular file of at most " + fmt.Sprint(artifact.MaxContentBytes) + " bytes", Err: err}
	}
	// Stat before open: opening a FIFO or a device would block or read
	// without end. The fstat below re-checks the file actually opened.
	if pre, err := os.Stat(path); err != nil {
		return nil, usage("cannot open "+path, err)
	} else if !pre.Mode().IsRegular() {
		return nil, usage(path+" is not a regular file", nil)
	}
	// O_NONBLOCK as well: if the path is swapped for a FIFO after the Stat,
	// the open returns at once and the fstat below refuses it. It has no
	// effect on a regular file.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, usage("cannot open "+path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, usage("cannot stat "+path, err)
	}
	if !info.Mode().IsRegular() {
		return nil, usage(path+" is not a regular file", nil)
	}
	if info.Size() > artifact.MaxContentBytes {
		return nil, usage(fmt.Sprintf("%s is %d bytes; an inline artifact holds at most %d", path, info.Size(), artifact.MaxContentBytes), nil)
	}
	b, err := io.ReadAll(io.LimitReader(f, artifact.MaxContentBytes+1))
	if err != nil {
		return nil, usage("cannot read "+path, err)
	}
	if len(b) > artifact.MaxContentBytes {
		return nil, usage(fmt.Sprintf("%s grew past %d bytes while it was read", path, artifact.MaxContentBytes), nil)
	}
	return b, nil
}
