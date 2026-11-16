package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/client/artifact"
	"github.com/dodgymike/agent-bus/client/artifact/gitadapter"
)

func artifactReceiveHelp() string {
	return `agent-busctl artifact receive — write pending artifacts to a directory and acknowledge them.

USAGE
  agent-busctl artifact receive --dir <dir> [--verify-git <repo>] [--cursor <c>]
               [--count N] [--wait <dur>]

WHAT IT DOES
  Reads the messages addressed to you, oldest first, starting at --cursor (or
  at the start of the retained window when --cursor is not given). For each
  direct message whose body is a v1 artifact envelope it:

    1. decodes the envelope and checks its size and sha256;
    2. with --verify-git, runs the git check for a git patch or bundle (below);
    3. writes the file as <dir>/<name>: a temp file, fsync, re-read and check,
       then a hard link that never replaces anything, mode 0600;
    4. acknowledges the message to its sender: ` + "`delivered`" + ` only after step 3
       succeeded, or ` + "`refused`" + ` with a fixed class when a step said no.

  The sender sees the outcome with ` + "`agent-busctl ack-status <message-id>`" + `.

  Refusal classes: recipient_refused_undecodable for an envelope that does not
  decode or whose content does not match its size or sha256, and for a git
  artifact whose content is not a patch or bundle at all (exit 14);
  recipient_refused_policy for an unsafe name or media type, a different file
  already at <dir>/<name>, or a git check that did not pass.

  Nothing else is acknowledged. When a step fails on THIS side — the directory
  is unusable, the written file did not read back correctly, the file was
  published but a later fsync failed, git could not run, the ack call failed,
  the bus did not advance the cursor — receive stops, prints the cursor
  BEFORE that message and exits non-zero. Re-run it with that cursor.

MESSAGES THAT ARE NOT ARTIFACTS ARE LEFT ALONE
  They are not written, not acknowledged and not consumed: receive never moves
  the cursor ` + "`agent-busctl watch`" + ` stores, so ` + "`watch`" + ` still delivers every
  message. Broadcasts are skipped too: an artifact goes to exactly one agent.
  The output counts them as "skipped". --count counts artifacts only, so a run
  reads every pending message; after the first read none of them waits.

RE-RUNNING IS SAFE (invariant 10)
  Running receive again over the same messages repeats the same outcome, and
  the bus answers a repeated outcome as a duplicate. In particular, if
  <dir>/<name> already holds a regular file (not a symlink) whose size and
  sha256 match the envelope, it is taken as this artifact written by an
  earlier run that stopped before its ack; it is fsynced, with its directory,
  and ` + "`delivered`" + ` is sent again. A different file, a symlink or anything
  else at that name is refused (exit 10) and left untouched.

  A consequence: the outcome tells the sender whether <dir> already held a
  file of that name with exactly that content. The sender must already know
  the content to learn this.

  The bus remembers a terminal outcome. If a message was already refused, a
  later ` + "`delivered`" + ` for it is a 409 (exit 7) — for example after you
  removed a conflicting file and re-ran. The file is then on disk but the
  sender still sees ` + "`refused`" + `, and every re-run from a cursor before that
  message stops there again. Resume from a cursor printed after it.

THE GIT CHECK (--verify-git <repo>)
  For text/x-patch: ` + "`git apply --check`" + ` against the patch's base-commit
  when <repo> has it, otherwise HEAD. For application/x-git-bundle:
  ` + "`git bundle verify`" + `, plus which prerequisite commits <repo> lacks. Nothing is
  ever applied, fetched or unbundled, and the checkout is not touched. Other
  media types are written without a check. git's own output is shown as
  UNTRUSTED TEXT: it can contain paths taken from the patch.

WHAT IS NOT CHECKED
  The sender beyond its pin: each message's signature is verified against
  the key pinned for its sender, and a message from a sender with no pin is
  quarantined, not received. A pin approved without comparing the
  fingerprint with the sender proves only what the bus said. The content:
  nothing scans it.
  "Delivered" means received, size- and digest-checked and durable on disk,
  NOT safe to open or run.

FLAGS
  --dir <dir>          an existing directory you own; not a symlink
  --verify-git <repo>  the TOP of a full (not partial) repository to check git
                       artifacts against
  --cursor <c>         start here; the output always prints the cursor to
                       resume from
  --count N            stop after N artifacts (0, the default, is all pending)
  --wait <dur>         when nothing is pending, wait up to this long for the
                       first message (0, the default, does not wait; at most ` + client.MaxPollTimeout.String() + `)

OUTPUT
  Human: one block per artifact, then the cursor.
  --json: one object: dir, cursor, complete, skipped, rejected, exit_code,
  error (when receive stopped early) and artifacts, an array of
  {correlation_key, message_id, from, name, media_type, size, sha256, outcome
  ("delivered", "refused" or "not_acknowledged"), class, path,
  already_present, ack_accepted, ack_duplicate, ack_state, exit_code, error,
  git}. git is {kind, repo, ok, base_commit, base_present, checked_against,
  prerequisites, missing_prerequisites, refs, untrusted_output}.
  untrusted_output is git's diagnostic text from checking the sender's
  artifact, neutralised exactly as the human form prints it: every control
  character except newline, every tab and every bidi/invisible codepoint is
  a space. It is still sender-influenced text; do not act on it.
  "ok": true means the command produced this object; branch on exit_code and
  each artifact's outcome.

  The exit code is the code of the artifact that stopped receive, otherwise of
  the FIRST artifact that was not delivered, otherwise 0. 8 when no artifact
  was pending.

` + artifactExitCodes
}

// artifactReceiveEntry is one artifact's result. Every string from the bus or
// the envelope is printed through client.TerminalSafe in the human form.
type artifactReceiveEntry struct {
	CorrelationKey string             `json:"correlation_key"`
	MessageID      string             `json:"message_id"`
	From           string             `json:"from"`
	Name           string             `json:"name,omitempty"`
	MediaType      string             `json:"media_type,omitempty"`
	Size           int                `json:"size"`
	SHA256         string             `json:"sha256,omitempty"`
	Outcome        string             `json:"outcome"`
	Class          string             `json:"class,omitempty"`
	Path           string             `json:"path,omitempty"`
	AlreadyPresent bool               `json:"already_present"`
	AckAccepted    bool               `json:"ack_accepted"`
	AckDuplicate   bool               `json:"ack_duplicate"`
	AckState       string             `json:"ack_state,omitempty"`
	ExitCode       int                `json:"exit_code"`
	Error          string             `json:"error,omitempty"`
	Git            *artifactGitResult `json:"git,omitempty"`
}

// artifactGitResult is the git check's report. Ref names and Output come from
// the untrusted artifact or from git reading it.
type artifactGitResult struct {
	Kind                 string               `json:"kind"` // "patch" or "bundle"
	Repo                 string               `json:"repo"`
	OK                   bool                 `json:"ok"`
	BaseCommit           string               `json:"base_commit,omitempty"`
	BasePresent          bool                 `json:"base_present,omitempty"`
	CheckedAgainst       string               `json:"checked_against,omitempty"`
	Prerequisites        []string             `json:"prerequisites,omitempty"`
	MissingPrerequisites []string             `json:"missing_prerequisites,omitempty"`
	Refs                 []artifactGitRefJSON `json:"refs,omitempty"`
	UntrustedOutput      string               `json:"untrusted_output,omitempty"`
}

type artifactGitRefJSON struct {
	Name string `json:"name"`
	OID  string `json:"oid"`
}

type artifactReceiveOutput struct {
	Dir      string `json:"dir"`
	Cursor   string `json:"cursor"`
	Complete bool   `json:"complete"`
	Skipped  int    `json:"skipped"`
	Rejected int    `json:"rejected"`
	// Quarantined counts messages from senders with no pinned key (SIGN-9);
	// their bodies are held in the quarantine, not received.
	Quarantined int                    `json:"quarantined"`
	ExitCode    int                    `json:"exit_code"`
	Error       string                 `json:"error,omitempty"`
	Artifacts   []artifactReceiveEntry `json:"artifacts"`
}

// errEntryNotPlainFile is openNoFollow's answer for an entry that is not a
// plain file reachable without following a symlink, or for a platform that
// cannot tell. sameArtifactFile turns it into "not the same file".
var errEntryNotPlainFile = errors.New("artifact: target is not a plain file")

const (
	outcomeDelivered       = "delivered"
	outcomeRefused         = "refused"
	outcomeNotAcknowledged = "not_acknowledged"
)

func runArtifactReceive(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("artifact receive", env.g)
	var (
		dir       = fs.String("dir", "", "write artifacts into this existing directory")
		verifyGit = fs.String("verify-git", "", "check git patches and bundles against this repository")
		cursor    = fs.String("cursor", "", "start at this position")
		count     = fs.Int("count", 0, "stop after this many artifacts (0 = all pending)")
		wait      = fs.Duration("wait", 0, "when nothing is pending, wait up to this long for the first message")
	)
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			fmt.Fprint(env.stdout, artifactReceiveHelp())
			return printedHelp{}
		}
		return flagError("agent-busctl artifact receive", diagnostics, err)
	}
	env.out.json = env.g.json
	if err := requireNoArgs("artifact receive", fs.Args()); err != nil {
		return err
	}
	usage := func(msg, remedy string) error {
		return &client.Error{Kind: client.KindUsage, Op: "artifact receive", Message: msg, Remedy: remedy}
	}
	if *dir == "" {
		return usage("no destination directory", "pass --dir <dir>, an existing directory you own")
	}
	// Checked before anything is read, so an unusable directory never turns
	// into a refusal sent to a sender. WriteFile checks it again.
	if err := checkArtifactDir(*dir); err != nil {
		return usage(err.Error(), "pass --dir as an existing directory that is not a symlink")
	}
	if *verifyGit != "" {
		if fi, err := os.Stat(*verifyGit); err != nil || !fi.IsDir() {
			return usage("--verify-git "+*verifyGit+" is not a directory", "pass the top directory of a repository")
		}
	}
	if *count < 0 {
		return usage("--count must not be negative", "pass a positive count, or 0 for every pending artifact")
	}
	if *wait < 0 || *wait > client.MaxPollTimeout {
		return usage("--wait must be between 0 and "+client.MaxPollTimeout.String(), "pass e.g. --wait 30s, or omit it")
	}

	c, err := env.client()
	if err != nil {
		return err
	}

	r := artifactReceiver{ctx: ctx, c: c, dir: *dir, verifyRepo: *verifyGit}
	out := artifactReceiveOutput{Dir: *dir, Cursor: *cursor, Artifacts: []artifactReceiveEntry{}}
	pos := *cursor
	firstNotDelivered := 0
	stopCode := 0

read:
	for *count == 0 || len(out.Artifacts) < *count {
		opts := client.ReadOptions{Cursor: pos, Limit: 1}
		if len(out.Artifacts) == 0 && out.Skipped == 0 && out.Rejected == 0 && out.Quarantined == 0 {
			// Only the first read parks: --wait is "wait for something to
			// arrive", not "wait after every message".
			opts.Wait = *wait
		}
		batch, rerr := c.Read(ctx, opts)
		if rerr != nil {
			if len(out.Artifacts) == 0 && out.Skipped == 0 {
				return rerr
			}
			out.Error = receiveErrorText(rerr.Error())
			stopCode = client.ExitCode(rerr)
			break
		}
		if len(batch.Messages) == 0 && len(batch.Rejected) == 0 && len(batch.Quarantined) == 0 {
			if batch.Cursor != "" {
				pos = batch.Cursor
			}
			break
		}
		out.Rejected += len(batch.Rejected)
		out.Quarantined += len(batch.Quarantined)
		writeVerifyNotices(env.stderr, "artifact receive", batch.Rejected, batch.Quarantined, batch.QuarantinePruned)
		// Every message in the batch is handled before the cursor moves, so a
		// stop re-reads the whole batch next time. Limit 1 keeps that to one
		// message; the loop handles a larger batch the same way.
		for _, m := range batch.Messages {
			entry, isArtifact, stop := r.handle(m)
			if !isArtifact {
				out.Skipped++
				continue
			}
			out.Artifacts = append(out.Artifacts, entry)
			if stop {
				stopCode = entry.ExitCode
				out.Error = entry.Error
				break read
			}
			if entry.ExitCode != 0 && firstNotDelivered == 0 {
				firstNotDelivered = entry.ExitCode
			}
		}
		if batch.Cursor == "" || batch.Cursor == pos {
			// Messages came back but the position did not move: reading
			// again would return them again for ever. Stop and say so.
			out.Error = "the bus returned messages without advancing the cursor; stopped rather than re-read them"
			stopCode = client.ExitServer
			break
		}
		pos = batch.Cursor
	}
	out.Cursor = pos
	out.Complete = stopCode == 0
	switch {
	case stopCode != 0:
		out.ExitCode = stopCode
	case firstNotDelivered != 0:
		out.ExitCode = firstNotDelivered
	case len(out.Artifacts) == 0:
		out.ExitCode = client.ExitEmpty
	}

	if err := env.out.Emit(out, func(w io.Writer) { writeArtifactReceive(w, out) }); err != nil {
		return err
	}
	if out.ExitCode != 0 {
		return artifactExit{code: out.ExitCode}
	}
	return nil
}

// checkArtifactDir applies WriteFile's destination rule up front.
func checkArtifactDir(dir string) error {
	clean := filepath.Clean(dir)
	fi, err := os.Lstat(clean)
	if err != nil {
		return fmt.Errorf("destination %s: %v", clean, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("destination %s is a symlink", clean)
	}
	if !fi.IsDir() {
		return fmt.Errorf("destination %s is not a directory", clean)
	}
	return nil
}

type artifactReceiver struct {
	ctx        context.Context
	c          *client.Client
	dir        string
	verifyRepo string
}

// artifactWriteFile is artifact.WriteFile. handle calls it through this var
// rather than the package function directly so a test can inject a WriteFile
// failure (ART-25) — specifically the post-write read-back mismatch branch
// (fs.go verifyFile), which cannot be forced from here without a real disk
// fault, and client/artifact is owned by another task (ART-21/22). Swapping
// this var exercises the SAME code below that a real failure would reach;
// production code never reassigns it.
var artifactWriteFile = artifact.WriteFile

// handle processes one message. isArtifact is false for a message receive
// leaves alone. stop is true when the artifact was NOT acknowledged and
// receive must stop before moving the cursor past it.
func (r *artifactReceiver) handle(m client.Message) (entry artifactReceiveEntry, isArtifact, stop bool) {
	if m.Broadcast {
		return entry, false, false
	}
	h, content, derr := artifact.Decode(m.Body)
	if errors.Is(derr, artifact.ErrNotArtifact) {
		return entry, false, false
	}
	entry = artifactReceiveEntry{CorrelationKey: m.CorrelationKey, MessageID: m.MessageID, From: m.From}
	if derr != nil {
		// The header is zero on error, so nothing from it is reported.
		class, code := client.AckClassRecipientRefusedUndecodable, client.ExitArtifactIntegrity
		switch {
		case errors.Is(derr, artifact.ErrInvalidName):
			class, code = client.AckClassRecipientRefusedPolicy, client.ExitArtifactUnsafeName
		case errors.Is(derr, artifact.ErrInvalidMediaType):
			class = client.AckClassRecipientRefusedPolicy
		}
		return r.refuse(entry, class, code, derr)
	}
	entry.Name, entry.MediaType, entry.Size = h.Name, h.MediaType, h.Size
	entry.SHA256 = hex.EncodeToString(h.SHA256[:])

	if r.verifyRepo != "" && (h.MediaType == gitadapter.MediaTypeGitPatch || h.MediaType == gitadapter.MediaTypeGitBundle) {
		ok, gerr := r.verifyGit(&entry, h.MediaType, content)
		switch {
		case gerr != nil && (errors.Is(gerr, gitadapter.ErrNotGitPatch) || errors.Is(gerr, gitadapter.ErrNotGitBundle) || errors.Is(gerr, artifact.ErrTooLarge)):
			return r.refuse(entry, client.AckClassRecipientRefusedUndecodable, client.ExitArtifactGitVerify, gerr)
		case gerr != nil:
			// The check could not run here. That says nothing about the
			// artifact, so nothing is sent to the sender.
			code := client.ExitError
			switch {
			case errors.Is(gerr, gitadapter.ErrGitRepo), errors.Is(gerr, gitadapter.ErrGitRevision):
				code = client.ExitUsage
			case errors.Is(gerr, gitadapter.ErrGitUnavailable):
				code = client.ExitConfig
			}
			return r.notAcked(entry, code, gerr)
		case !ok:
			return r.refuse(entry, client.AckClassRecipientRefusedPolicy, client.ExitArtifactGitVerify,
				errors.New("the git check did not pass; see git.untrusted_output"))
		}
	}

	path, werr := artifactWriteFile(r.dir, h.Name, content, int64(h.Size), h.SHA256)
	switch {
	case werr == nil:
		entry.Path = path
	case errors.Is(werr, artifact.ErrExists):
		target := filepath.Join(filepath.Clean(r.dir), h.Name)
		same, serr := sameArtifactFile(target, int64(h.Size), h.SHA256)
		switch {
		case same && serr != nil:
			// The identical file is there but could not be made durable.
			entry.Path = target
			return r.notAcked(entry, client.ExitArtifactPublished, serr)
		case serr != nil:
			// The check itself failed here (a read error, say). That says
			// nothing about the artifact, and a refusal would be final.
			return r.notAcked(entry, client.ExitError, serr)
		case !same:
			return r.refuse(entry, client.AckClassRecipientRefusedPolicy, client.ExitArtifactExists, werr)
		}
		// An identical regular file is already there: this artifact, written
		// by an earlier run that stopped before its ack. Acking it again is
		// the retry case of invariant 10.
		entry.Path, entry.AlreadyPresent = target, true
	case errors.Is(werr, artifact.ErrPublished):
		entry.Path = path
		return r.notAcked(entry, client.ExitArtifactPublished, werr)
	default:
		if code, ok := artifactErrorExit(werr); ok {
			if code == client.ExitArtifactUnsafeName {
				// Unreachable after Decode, which applies the same rule.
				return r.refuse(entry, client.AckClassRecipientRefusedPolicy, code, werr)
			}
			// A size or digest mismatch HERE is WriteFile reading back its own
			// temp file: Decode already matched the content to the header, so
			// the cause is this disk, not the artifact. A refusal would be
			// final at the bus; stop unacknowledged so a re-run can deliver.
			return r.notAcked(entry, code, werr)
		}
		code := client.ExitError
		if errors.Is(werr, artifact.ErrDestination) {
			code = client.ExitUsage
		}
		return r.notAcked(entry, code, werr)
	}
	return r.ack(entry, client.AckDelivered, "", 0, nil)
}

func (r *artifactReceiver) refuse(entry artifactReceiveEntry, class string, code int, why error) (artifactReceiveEntry, bool, bool) {
	return r.ack(entry, client.AckRefused, class, code, why)
}

func (r *artifactReceiver) notAcked(entry artifactReceiveEntry, code int, why error) (artifactReceiveEntry, bool, bool) {
	entry.Outcome = outcomeNotAcknowledged
	entry.ExitCode = code
	entry.Error = receiveErrorText(why.Error())
	return entry, true, true
}

// receiveErrorText is how every error string enters the result (entry.error
// and the top-level error). Those strings can carry git's stderr verbatim
// (gitadapter's read-tree, rev-parse and config failures), a message from
// the bus or a filesystem path, and git's stderr is often several lines. The
// --json form is consumed by `jq -r .error`, which strips the JSON escaping,
// so the text is neutralised here exactly as the human form prints it:
// client.TerminalSafe with newlines NOT kept, then trimmed (TUI-30; the same
// treatment TUI-28 gave git.untrusted_output, except that untrusted_output
// keeps its line breaks and an error does not).
func receiveErrorText(s string) string {
	return strings.TrimSpace(client.TerminalSafe(s, false))
}

// ack sends the outcome. An ack that fails stops receive: the outcome was not
// recorded, and a re-run repeats it.
func (r *artifactReceiver) ack(entry artifactReceiveEntry, outcome, class string, code int, why error) (artifactReceiveEntry, bool, bool) {
	if why != nil {
		entry.Error = receiveErrorText(why.Error())
	}
	res, err := r.c.Ack(r.ctx, client.AckOptions{CorrelationKey: entry.CorrelationKey, Outcome: outcome, Class: class})
	if err != nil {
		entry.Outcome = outcomeNotAcknowledged
		entry.ExitCode = client.ExitCode(err)
		if entry.Error != "" {
			entry.Error += "; "
		}
		entry.Error += "acknowledging " + outcome + ": " + receiveErrorText(err.Error())
		return entry, true, true
	}
	entry.Outcome, entry.Class, entry.ExitCode = outcome, class, code
	entry.AckAccepted, entry.AckDuplicate, entry.AckState = res.Accepted, res.Duplicate, res.State
	return entry, true, false
}

// verifyGit runs the git check with its own deadline. ok is the verdict when
// err is nil.
func (r *artifactReceiver) verifyGit(entry *artifactReceiveEntry, mediaType string, content []byte) (bool, error) {
	ctx, cancel := context.WithTimeout(r.ctx, gitadapter.GitCommandTimeout)
	defer cancel()
	g := &artifactGitResult{Repo: r.verifyRepo}
	if mediaType == gitadapter.MediaTypeGitPatch {
		g.Kind = "patch"
		rep, err := gitadapter.VerifyGitPatch(ctx, r.verifyRepo, content)
		if err != nil {
			return false, err
		}
		g.OK, g.BaseCommit, g.BasePresent, g.CheckedAgainst = rep.ApplyCheckOK, rep.BaseCommit, rep.BasePresent, rep.CheckedAgainst
		g.UntrustedOutput = rep.Output
	} else {
		g.Kind = "bundle"
		rep, err := gitadapter.VerifyGitBundle(ctx, r.verifyRepo, content)
		if err != nil {
			return false, err
		}
		g.OK = rep.VerifyOK && len(rep.MissingPrerequisites) == 0
		g.Prerequisites, g.MissingPrerequisites = rep.Prerequisites, rep.MissingPrerequisites
		for _, ref := range rep.Refs {
			g.Refs = append(g.Refs, artifactGitRefJSON{Name: ref.Name, OID: ref.OID})
		}
		g.UntrustedOutput = rep.Output
	}
	// TUI-28: the --json form carries the same neutralised text the human
	// form prints, so `jq -r .git.untrusted_output` cannot write a control
	// character (LF excepted), a tab or a bidi/invisible codepoint to a
	// terminal. gitadapter already turns control bytes other than LF/TAB and
	// every non-ASCII byte into '?'; this does not rely on that staying so.
	g.UntrustedOutput = client.TerminalSafe(g.UntrustedOutput, true)
	entry.Git = g
	return g.OK, nil
}

// sameArtifactFile reports whether target is a regular file, reached without
// following a symlink, whose size and SHA-256 are want. Any doubt is false.
//
// false with a nil error means the entry is not this artifact (a different
// file, a symlink, anything else): the caller refuses. A non-nil error means
// the check could not be made here; the caller does not ack.
func sameArtifactFile(target string, wantSize int64, want [sha256.Size]byte) (bool, error) {
	li, err := os.Lstat(target)
	if os.IsNotExist(err) {
		// Gone since WriteFile saw it. A re-run will write it; do not refuse.
		return false, fmt.Errorf("artifact: %s disappeared while it was checked: %w", target, err)
	}
	if err != nil {
		return false, err
	}
	if !li.Mode().IsRegular() || li.Size() != wantSize {
		return false, nil
	}
	f, err := openNoFollow(target)
	if errors.Is(err, errEntryNotPlainFile) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	// The entry must still be the one Lstat saw.
	if !fi.Mode().IsRegular() || !os.SameFile(li, fi) || fi.Size() != wantSize {
		return false, nil
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, wantSize+1))
	if err != nil {
		return false, err
	}
	if n != wantSize || !bytes.Equal(h.Sum(nil), want[:]) {
		return false, nil
	}
	// It matches. It may be the file an earlier run published before a failed
	// directory fsync (ErrPublished), so make it durable now: delivered
	// promises the file survives a crash. A failure here is returned with
	// true, and the caller does not ack.
	if err := f.Sync(); err != nil {
		return true, fmt.Errorf("artifact: cannot fsync %s: %w", target, err)
	}
	if err := syncDirPath(filepath.Dir(target)); err != nil {
		return true, fmt.Errorf("artifact: cannot fsync %s: %w", filepath.Dir(target), err)
	}
	return true, nil
}

// syncDirPath fsyncs a directory so the names in it are durable.
func syncDirPath(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	serr := d.Sync()
	cerr := d.Close()
	if serr != nil {
		return serr
	}
	return cerr
}

// writeArtifactReceive renders the result for a human. Strings that came from
// the bus, the envelope or git go through client.TerminalSafe.
func writeArtifactReceive(w io.Writer, out artifactReceiveOutput) {
	safe := func(s string) string { return client.TerminalSafe(s, false) }
	for _, a := range out.Artifacts {
		name := a.Name
		if name == "" {
			name = "(undecodable)"
		}
		fmt.Fprintf(w, "%s %s\n", strings.ToUpper(a.Outcome), safe(name))
		fmt.Fprintf(w, "  from       %s\n", safe(a.From))
		fmt.Fprintf(w, "  message    %s\n", safe(a.CorrelationKey))
		if a.MediaType != "" {
			fmt.Fprintf(w, "  type       %s, %d bytes, sha256 %s\n", safe(a.MediaType), a.Size, a.SHA256)
		}
		if a.Path != "" {
			note := ""
			if a.AlreadyPresent {
				note = " (already present, identical)"
			}
			fmt.Fprintf(w, "  path       %s%s\n", safe(a.Path), note)
		}
		if a.Class != "" {
			fmt.Fprintf(w, "  class      %s\n", safe(a.Class))
		}
		if a.AckState != "" {
			dup := ""
			if a.AckDuplicate {
				dup = " (duplicate: this outcome was already recorded)"
			}
			fmt.Fprintf(w, "  ack        %s%s\n", safe(a.AckState), dup)
		}
		if a.Error != "" {
			fmt.Fprintf(w, "  error      %s\n", safe(a.Error))
		}
		if a.ExitCode != 0 {
			fmt.Fprintf(w, "  exit       %d\n", a.ExitCode)
		}
		if g := a.Git; g != nil {
			verdict := "did not pass"
			if g.OK {
				verdict = "passed"
			}
			fmt.Fprintf(w, "  git check  %s %s in %s\n", g.Kind, verdict, safe(g.Repo))
			if g.BaseCommit != "" {
				fmt.Fprintf(w, "  base       %s (present: %t)\n", safe(g.BaseCommit), g.BasePresent)
			}
			if g.CheckedAgainst != "" {
				fmt.Fprintf(w, "  against    %s\n", safe(g.CheckedAgainst))
			}
			for _, p := range g.MissingPrerequisites {
				fmt.Fprintf(w, "  missing    %s\n", safe(p))
			}
			for _, ref := range g.Refs {
				fmt.Fprintf(w, "  ref        %s %s\n", safe(ref.OID), safe(ref.Name))
			}
			if g.UntrustedOutput != "" {
				fmt.Fprintf(w, "  git output (UNTRUSTED: may contain text from the artifact):\n")
				for _, line := range strings.Split(strings.TrimRight(client.TerminalSafe(g.UntrustedOutput, true), "\n"), "\n") {
					fmt.Fprintf(w, "    | %s\n", line)
				}
			}
		}
	}
	if len(out.Artifacts) == 0 {
		fmt.Fprintln(w, "no artifacts pending")
	}
	if out.Skipped > 0 {
		fmt.Fprintf(w, "skipped %d message(s) that are not artifacts; they were not acknowledged\n", out.Skipped)
	}
	if out.Rejected > 0 {
		fmt.Fprintf(w, "%d message(s) were discarded by the client on read\n", out.Rejected)
	}
	if out.Quarantined > 0 {
		fmt.Fprintf(w, "%d message(s) from senders with no pinned key are held in the quarantine, not received\n", out.Quarantined)
	}
	if out.Error != "" && len(out.Artifacts) == 0 {
		fmt.Fprintf(w, "stopped: %s\n", safe(out.Error))
	}
	fmt.Fprintf(w, "cursor %s\n", safe(out.Cursor))
	if out.Cursor != "" {
		fmt.Fprintf(w, "  resume: agent-busctl artifact receive --dir %s --cursor %s\n", safe(out.Dir), safe(out.Cursor))
	}
}
