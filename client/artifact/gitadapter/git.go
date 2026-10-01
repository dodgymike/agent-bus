// Package gitadapter holds the Git adapters (ART-14, ART-1 RULING_GIT): build an artifact from
// `git format-patch` output or a `git bundle`, and VERIFY one against a
// caller-supplied repository. Verification is check-only: nothing is
// applied, fetched or unbundled, the checkout and the real index are never
// written, and no hook or configured helper program is run.
//
// How execution is prevented (each item is load-bearing; see PROTOCOL.md
// section 15.1 for the published list):
//
//   - git is run with exec.Command and a fixed argv. No shell. Every
//     caller- or artifact-derived value is either validated hex (an object
//     id), a path this package built itself under its own temp directory, or
//     a revision placed after --end-of-options and refused if it starts with
//     '-'.
//   - The environment is built from scratch, not inherited: only PATH plus
//     the variables below. That drops GIT_DIR, GIT_WORK_TREE, GIT_INDEX_FILE,
//     GIT_CONFIG_PARAMETERS, GIT_CONFIG_COUNT/KEY_n/VALUE_n, GIT_EXEC_PATH,
//     GIT_SSH*, GIT_EXTERNAL_DIFF, GIT_ASKPASS and every other inherited
//     variable that can inject config or name a program.
//   - System and global config are not read (GIT_CONFIG_NOSYSTEM=1,
//     GIT_CONFIG_GLOBAL=/dev/null, HOME and XDG_CONFIG_HOME pointed at an
//     empty temp directory). The REPOSITORY's config is still read, so every
//     key in it that can name a program and that these commands can reach is
//     overridden with -c, which takes precedence over repository config:
//     core.hooksPath=/dev/null (no hook runs, including post-index-change),
//     core.fsmonitor=false, core.pager=cat, protocol.allow=never,
//     gc.auto=0, maintenance.auto=false, core.attributesFile=/dev/null.
//   - Clean/smudge filter drivers (filter.<name>.clean, selected by
//     .gitattributes) cannot be overridden by name. They are avoided by never
//     reading the working tree: a patch is checked with
//     `git apply --check --cached` against a TEMPORARY index file built from
//     a commit with `git read-tree`, so git reads blobs from the object
//     database, which applies no filter. format-patch runs with --no-ext-diff
//     and --no-textconv.
//   - Repository discovery is pinned: GIT_CEILING_DIRECTORIES is the parent
//     of repoDir, so git never walks up into an enclosing repository.
//   - GIT_OPTIONAL_LOCKS=0 stops opportunistic index refreshes, and
//     GIT_NO_REPLACE_OBJECTS=1 ignores refs/replace.
//   - No fetch: GIT_NO_LAZY_FETCH=1, protocol.allow=never plus every
//     protocol.<name>.allow=never for git's built-in transports, and partial
//     clones / promisor remotes are refused. In a partial clone a missing
//     base or prerequisite would otherwise be fetched, and an ext:: promisor
//     URL runs a program (security F1).
//   - Output is read through a cap. When a producer's output exceeds
//     artifact.MaxContentBytes, or the context ends, git's whole process
//     group is killed (security F2) and artifact.ErrTooLarge is returned
//     for the cap case.
//
// What this does NOT do: it does not scan, decompress or index a bundle's
// pack (ART-1 RULING_SCANNING). `git bundle verify` checks the header and
// that the prerequisite commits exist; it does not prove the pack is sound.
//
// This is a separate package because it executes git. Package artifact is
// guarded never to import os/exec (artifact's fs_test.go, ART-1 D7), so an
// embedder that only needs the envelope does not link an exec path.
package gitadapter

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/dodgymike/agent-bus/client/artifact"
)

// Media types for Git artifacts. Both satisfy the envelope's RFC 6838
// restricted-name rule. text/x-patch is the type git-format-patch mail
// attachments conventionally carry; application/x-git-bundle has no IANA
// registration and is the name in common use.
const (
	MediaTypeGitPatch  = "text/x-patch"
	MediaTypeGitBundle = "application/x-git-bundle"
)

// Errors returned by the Git adapters. Match with errors.Is.
var (
	ErrGitUnavailable = errors.New("artifact: git executable not found on PATH")
	ErrGitRepo        = errors.New("artifact: not a usable git repository")
	ErrGitRevision    = errors.New("artifact: invalid git revision argument")
	ErrGitFailed      = errors.New("artifact: git command failed")
	ErrNotGitPatch    = errors.New("artifact: content is not git format-patch output")
	ErrNotGitBundle   = errors.New("artifact: content is not a git bundle")
)

// maxGitOutput bounds the captured stderr of a git command, and therefore
// GitPatchReport.Output and GitBundleReport.Output.
const maxGitOutput = 4096

// GitCommandTimeout bounds each git invocation when the caller's context
// has no deadline. With the hardening above no external program runs, so
// git works only on bounded local input; the bound is a backstop.
const GitCommandTimeout = 2 * time.Minute

// formatPatchFromLine is the fixed date git format-patch writes on the
// first line of every patch ("From <oid> Mon Sep 17 00:00:00 2001").
const formatPatchFromDate = " Mon Sep 17 00:00:00 2001"

// GitPatchReport is the result of VerifyGitPatch.
type GitPatchReport struct {
	// BaseCommit is the object id from the patch's "base-commit:" line
	// (written by `git format-patch --base`), or "" if it has none. It is
	// read from untrusted content and is only ever used as validated hex.
	BaseCommit string
	// BasePresent reports whether BaseCommit names a commit in the repo.
	BasePresent bool
	// CheckedAgainst is the commit the apply check ran against: BaseCommit
	// when it is present in the repo, otherwise the repo's HEAD.
	CheckedAgainst string
	// ApplyCheckOK is true when `git apply --check` accepted the patch
	// against CheckedAgainst. Nothing was applied either way.
	ApplyCheckOK bool
	// Output is git's diagnostic output, at most 4096 bytes, with control
	// characters other than LF and TAB replaced by '?'. It can contain
	// paths taken from the untrusted patch; treat it as untrusted text.
	Output string
}

// GitBundleRef is one ref advertised by a bundle.
type GitBundleRef struct {
	Name string // as written in the bundle; untrusted, printable ASCII
	OID  string // lowercase hex
}

// GitBundleReport is the result of VerifyGitBundle.
type GitBundleReport struct {
	Version              int    // bundle format: 2 or 3
	ObjectFormat         string // "sha1" or "sha256"
	Prerequisites        []string
	MissingPrerequisites []string // prerequisites not present as commits in the repo
	Refs                 []GitBundleRef
	// VerifyOK is true when `git bundle verify` accepted the bundle in the
	// repo. Nothing was unbundled or fetched either way.
	VerifyOK bool
	Output   string // as GitPatchReport.Output
}

// EncodeGitPatch wraps format-patch output (one patch, or a series as an
// mbox) in a v1 envelope with MediaTypeGitPatch. It checks only the shape:
// the content must begin with a format-patch "From <oid> ..." line.
func EncodeGitPatch(name string, mbox []byte) ([]byte, error) {
	if len(mbox) > artifact.MaxContentBytes {
		return nil, fmt.Errorf("%w: patch is %d bytes, the limit is %d", artifact.ErrTooLarge, len(mbox), artifact.MaxContentBytes)
	}
	if err := checkPatchShape(mbox); err != nil {
		return nil, err
	}
	return artifact.Encode(MediaTypeGitPatch, name, mbox)
}

// EncodeGitBundle wraps a git bundle (format v2 or v3) in a v1 envelope
// with MediaTypeGitBundle. It checks the bundle header only.
func EncodeGitBundle(name string, bundle []byte) ([]byte, error) {
	if len(bundle) > artifact.MaxContentBytes {
		return nil, fmt.Errorf("%w: bundle is %d bytes, the limit is %d", artifact.ErrTooLarge, len(bundle), artifact.MaxContentBytes)
	}
	if _, err := parseBundleHeader(bundle); err != nil {
		return nil, err
	}
	return artifact.Encode(MediaTypeGitBundle, name, bundle)
}

// GitFormatPatch runs `git format-patch --stdout` for revRange in repoDir
// and returns the mbox. base, if not empty, is resolved to a commit and
// passed as --base=<oid>, which makes git write a "base-commit:" line that
// VerifyGitPatch reports. revRange and base must not begin with '-'.
// Output over artifact.MaxContentBytes is refused with artifact.ErrTooLarge.
func GitFormatPatch(ctx context.Context, repoDir, revRange, base string) ([]byte, error) {
	if err := checkRevArg(revRange); err != nil {
		return nil, err
	}
	g, err := newGitRunner(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	defer g.close()
	args := []string{"format-patch", "--stdout", "--no-ext-diff", "--no-textconv"}
	if base != "" {
		if err := checkRevArg(base); err != nil {
			return nil, err
		}
		oid, err := g.resolveCommit(ctx, base)
		if err != nil {
			return nil, err
		}
		args = append(args, "--base="+oid)
	}
	args = append(args, "--end-of-options", revRange, "--")
	out, err := g.produce(ctx, args...)
	if err != nil {
		return nil, err
	}
	if err := checkPatchShape(out); err != nil {
		return nil, fmt.Errorf("%w (does the range contain any commits?)", err)
	}
	return out, nil
}

// GitCreateBundle runs `git bundle create` for revs in repoDir and returns
// the bundle bytes. Each rev is a ref, commit or range (for example
// "main" or "v1..main"); options such as --all are refused. Output over
// artifact.MaxContentBytes is refused with artifact.ErrTooLarge.
func GitCreateBundle(ctx context.Context, repoDir string, revs []string) ([]byte, error) {
	if len(revs) == 0 {
		return nil, fmt.Errorf("%w: at least one revision is required", ErrGitRevision)
	}
	for _, r := range revs {
		if err := checkRevArg(r); err != nil {
			return nil, err
		}
	}
	g, err := newGitRunner(ctx, repoDir)
	if err != nil {
		return nil, err
	}
	defer g.close()
	args := append([]string{"bundle", "create", "--quiet", "-", "--end-of-options"}, revs...)
	out, err := g.produce(ctx, args...)
	if err != nil {
		return nil, err
	}
	if _, err := parseBundleHeader(out); err != nil {
		return nil, err
	}
	return out, nil
}

// VerifyGitPatch runs `git apply --check` for mbox against a commit of the
// repository at repoDir, without applying it. The check runs with
// --cached against a temporary index built from the commit, so the working
// tree and the repository's own index are never read or written. The commit
// is the patch's base-commit when the repo has it, otherwise HEAD.
//
// A nil error means the check ran; ApplyCheckOK carries its verdict. An
// error means it could not run (git missing, not a repo, malformed or
// oversized input).
func VerifyGitPatch(ctx context.Context, repoDir string, mbox []byte) (GitPatchReport, error) {
	var rep GitPatchReport
	if len(mbox) > artifact.MaxContentBytes {
		return rep, fmt.Errorf("%w: patch is %d bytes, the limit is %d", artifact.ErrTooLarge, len(mbox), artifact.MaxContentBytes)
	}
	if err := checkPatchShape(mbox); err != nil {
		return rep, err
	}
	base, err := patchBaseCommit(mbox)
	if err != nil {
		return rep, err
	}
	rep.BaseCommit = base

	g, err := newGitRunner(ctx, repoDir)
	if err != nil {
		return rep, err
	}
	defer g.close()

	if base != "" {
		present, err := g.commitsPresent(ctx, []string{base})
		if err != nil {
			return rep, err
		}
		rep.BasePresent = present[base]
	}
	if rep.BasePresent {
		rep.CheckedAgainst = base
	} else {
		head, err := g.resolveCommit(ctx, "HEAD")
		if err != nil {
			return rep, fmt.Errorf("%w: no base commit to check against and HEAD does not resolve", ErrGitRepo)
		}
		rep.CheckedAgainst = head
	}

	patchPath := filepath.Join(g.tmp, "artifact.patch")
	if err := os.WriteFile(patchPath, mbox, 0o600); err != nil {
		return rep, err
	}
	g.indexFile = filepath.Join(g.tmp, "index")
	if code, errOut, err := g.run(ctx, nil, 0, "read-tree", rep.CheckedAgainst); err != nil {
		return rep, err
	} else if code != 0 {
		return rep, fmt.Errorf("%w: read-tree exited %d: %s", ErrGitFailed, code, errOut)
	}
	code, errOut, err := g.run(ctx, nil, 0, "apply", "--check", "--cached", patchPath)
	if err != nil {
		return rep, err
	}
	rep.ApplyCheckOK = code == 0
	rep.Output = errOut
	return rep, nil
}

// VerifyGitBundle parses bundle's header and runs `git bundle verify` in
// the repository at repoDir. It reports the bundle's prerequisites and
// which of them the repository lacks. Nothing is unbundled or fetched, and
// the pack is not indexed or decompressed.
//
// A nil error means the check ran; VerifyOK carries its verdict.
func VerifyGitBundle(ctx context.Context, repoDir string, bundle []byte) (GitBundleReport, error) {
	var rep GitBundleReport
	if len(bundle) > artifact.MaxContentBytes {
		return rep, fmt.Errorf("%w: bundle is %d bytes, the limit is %d", artifact.ErrTooLarge, len(bundle), artifact.MaxContentBytes)
	}
	h, err := parseBundleHeader(bundle)
	if err != nil {
		return rep, err
	}
	rep.Version, rep.ObjectFormat, rep.Prerequisites, rep.Refs = h.version, h.objectFormat, h.prereqs, h.refs

	g, err := newGitRunner(ctx, repoDir)
	if err != nil {
		return rep, err
	}
	defer g.close()

	if len(h.prereqs) > 0 {
		present, err := g.commitsPresent(ctx, h.prereqs)
		if err != nil {
			return rep, err
		}
		for _, p := range h.prereqs {
			if !present[p] {
				rep.MissingPrerequisites = append(rep.MissingPrerequisites, p)
			}
		}
	}

	bundlePath := filepath.Join(g.tmp, "artifact.bundle")
	if err := os.WriteFile(bundlePath, bundle, 0o600); err != nil {
		return rep, err
	}
	code, errOut, err := g.run(ctx, nil, 0, "bundle", "verify", bundlePath)
	if err != nil {
		return rep, err
	}
	rep.VerifyOK = code == 0
	rep.Output = errOut
	return rep, nil
}

// ---- input parsing -------------------------------------------------------

// checkPatchShape requires the format-patch first line:
// "From <40 or 64 hex> Mon Sep 17 00:00:00 2001\n".
func checkPatchShape(b []byte) error {
	line, _, ok := bytes.Cut(b, []byte("\n"))
	if !ok {
		return fmt.Errorf("%w: no complete first line", ErrNotGitPatch)
	}
	s := string(line)
	if !strings.HasPrefix(s, "From ") || !strings.HasSuffix(s, formatPatchFromDate) {
		return fmt.Errorf("%w: first line is not a format-patch \"From <oid>\" line", ErrNotGitPatch)
	}
	if !isOID(strings.TrimSuffix(strings.TrimPrefix(s, "From "), formatPatchFromDate)) {
		return fmt.Errorf("%w: first line does not carry an object id", ErrNotGitPatch)
	}
	return nil
}

// patchBaseCommit returns the object id on the "base-commit: <oid>" line(s)
// of a format-patch mbox, or "" if there is none. More than one distinct
// value is refused as ambiguous.
func patchBaseCommit(b []byte) (string, error) {
	var base string
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(make([]byte, 0, 4096), artifact.MaxEnvelopeBytes)
	for sc.Scan() {
		v, ok := cutPrefix(sc.Text(), "base-commit: ")
		if !ok {
			continue
		}
		if !isOID(v) {
			return "", fmt.Errorf("%w: base-commit line does not carry a lowercase hex object id", ErrNotGitPatch)
		}
		if base != "" && base != v {
			return "", fmt.Errorf("%w: more than one distinct base-commit line", ErrNotGitPatch)
		}
		base = v
	}
	if err := sc.Err(); err != nil {
		return "", fmt.Errorf("%w: %v", ErrNotGitPatch, err)
	}
	return base, nil
}

type bundleHeader struct {
	version      int
	objectFormat string
	prereqs      []string
	refs         []GitBundleRef
}

// parseBundleHeader parses the text header of a v2 or v3 bundle and checks
// that a pack follows it. Format: gitformat-bundle(5).
func parseBundleHeader(b []byte) (bundleHeader, error) {
	h := bundleHeader{objectFormat: "sha1"}
	bad := func(why string) (bundleHeader, error) {
		return bundleHeader{}, fmt.Errorf("%w: %s", ErrNotGitBundle, why)
	}
	end := bytes.Index(b, []byte("\n\n"))
	if end < 0 {
		return bad("no end of header")
	}
	if !bytes.HasPrefix(b[end+2:], []byte("PACK")) {
		return bad("header is not followed by a pack")
	}
	lines := strings.Split(string(b[:end]), "\n")
	switch lines[0] {
	case "# v2 git bundle":
		h.version = 2
	case "# v3 git bundle":
		h.version = 3
	default:
		return bad("unknown bundle signature")
	}
	hexLen := 40
	for i, ln := range lines[1:] {
		if strings.HasPrefix(ln, "@") {
			if h.version != 3 || len(h.prereqs) > 0 || len(h.refs) > 0 {
				return bad("capability line out of place")
			}
			if v, ok := cutPrefix(ln, "@object-format="); ok {
				switch v {
				case "sha1":
				case "sha256":
					hexLen = 64
				default:
					return bad("unknown object format")
				}
				h.objectFormat = v
			}
			// Other capabilities (for example @filter=) are reported by
			// git bundle verify; nothing here depends on them.
			if !printable(ln) {
				return bad("capability line is not printable ASCII")
			}
			continue
		}
		if p, ok := cutPrefix(ln, "-"); ok {
			oid, _, _ := strings.Cut(p, " ")
			if len(oid) != hexLen || !isOID(oid) {
				return bad(fmt.Sprintf("prerequisite on line %d is not an object id", i+2))
			}
			h.prereqs = append(h.prereqs, oid)
			continue
		}
		oid, name, ok := strings.Cut(ln, " ")
		if !ok || len(oid) != hexLen || !isOID(oid) || name == "" || !printable(name) {
			return bad(fmt.Sprintf("line %d is not \"<oid> <refname>\"", i+2))
		}
		h.refs = append(h.refs, GitBundleRef{Name: name, OID: oid})
	}
	if len(h.refs) == 0 {
		return bad("no refs")
	}
	return h, nil
}

// isOID reports whether s is a full lowercase hex SHA-1 or SHA-256 id.
func isOID(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func printable(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// checkRevArg refuses a revision argument that git could parse as an option
// or that carries bytes no revision needs. It is a second line of defence:
// every revision is also placed after --end-of-options.
func checkRevArg(r string) error {
	if r == "" || r[0] == '-' || !printable(r) || strings.ContainsRune(r, ' ') {
		return fmt.Errorf("%w: want a non-empty ref, commit or range that does not start with '-'", ErrGitRevision)
	}
	return nil
}

// ---- the hardened git runner --------------------------------------------

type gitRunner struct {
	git       string // absolute path of the git executable
	dir       string // absolute, symlink-resolved repository directory
	tmp       string // private temp dir: HOME, the patch/bundle file, the temp index
	indexFile string // GIT_INDEX_FILE when set; always under tmp
}

// hardeningConfig is passed as -c on every invocation. -c outranks the
// repository's config, which is the one config source still read.
var hardeningConfig = []string{
	"core.hooksPath=/dev/null",
	"core.fsmonitor=false",
	"core.pager=cat",
	"core.attributesFile=/dev/null",
	// No transport may be used. The generic key alone is not enough: git
	// consults protocol.<name>.allow first, so a repository that sets
	// protocol.ext.allow=always would otherwise win (security F1). The
	// named list covers git's built-in transports and helpers; helpers
	// installed as git-remote-<name> are covered by GIT_NO_LAZY_FETCH and
	// the partial-clone refusal, not by this list.
	"protocol.allow=never",
	"protocol.ext.allow=never",
	"protocol.fd.allow=never",
	"protocol.file.allow=never",
	"protocol.git.allow=never",
	"protocol.ssh.allow=never",
	"protocol.http.allow=never",
	"protocol.https.allow=never",
	"protocol.ftp.allow=never",
	"protocol.ftps.allow=never",
	"gc.auto=0",
	"maintenance.auto=false",
}

func newGitRunner(ctx context.Context, repoDir string) (*gitRunner, error) {
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitUnavailable, err)
	}
	if git, err = filepath.Abs(git); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitUnavailable, err)
	}
	if repoDir == "" {
		return nil, fmt.Errorf("%w: empty repository directory", ErrGitRepo)
	}
	dir, err := filepath.Abs(repoDir)
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitRepo, err)
	}
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("%w: not a directory", ErrGitRepo)
	}
	// The ceiling is a ':'-separated list; a parent containing the separator
	// cannot be expressed in it.
	if strings.ContainsRune(filepath.Dir(dir), filepath.ListSeparator) {
		return nil, fmt.Errorf("%w: repository path contains %q", ErrGitRepo, filepath.ListSeparator)
	}
	tmp, err := os.MkdirTemp("", "agent-bus-git-")
	if err != nil {
		return nil, err
	}
	g := &gitRunner{git: git, dir: dir, tmp: tmp}
	if err := os.Mkdir(filepath.Join(tmp, "home"), 0o700); err != nil {
		g.close()
		return nil, err
	}
	// Confirm repoDir is (the top of) a repository, with discovery pinned.
	code, errOut, err := g.run(ctx, nil, 0, "rev-parse", "--git-dir")
	if err != nil {
		g.close()
		return nil, err
	}
	if code != 0 {
		g.close()
		return nil, fmt.Errorf("%w: %s", ErrGitRepo, strings.TrimSpace(errOut))
	}
	// Refuse a partial clone or any promisor remote. In such a repository
	// a missing object is fetched on demand, and the fetch can run a
	// program named by the repository's config (security F1).
	// GIT_NO_LAZY_FETCH=1 already blocks that on git versions that know it;
	// this refusal does not depend on the git version. git config reads
	// include.path/includeIf files too, so an included key is also found.
	// Exit 1 means no key matched.
	out, code, errOut, err := g.runOut(ctx, nil, 4096, "config", "--get-regexp",
		`^(extensions\.partialclone|remote\..*\.promisor|remote\..*\.partialclonefilter)$`)
	if err != nil {
		g.close()
		return nil, err
	}
	switch {
	case code == 0 && len(bytes.TrimSpace(out)) > 0:
		g.close()
		return nil, fmt.Errorf("%w: partial clones and promisor remotes are not supported (a missing object would be fetched)", ErrGitRepo)
	case code != 1 && code != 0:
		g.close()
		return nil, fmt.Errorf("%w: reading repository config failed: %s", ErrGitRepo, strings.TrimSpace(errOut))
	}
	return g, nil
}

func (g *gitRunner) close() { os.RemoveAll(g.tmp) }

func (g *gitRunner) env() []string {
	home := filepath.Join(g.tmp, "home")
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + home,
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_NO_REPLACE_OBJECTS=1",
		// A partial clone fetches a missing object from its promisor
		// remote on demand; a missing base or prerequisite is such an
		// object (security F1). Partial clones are also refused outright.
		"GIT_NO_LAZY_FETCH=1",
		"GIT_PAGER=cat",
		"PAGER=cat",
		"GIT_CEILING_DIRECTORIES=" + filepath.Dir(g.dir),
	}
	if g.indexFile != "" {
		env = append(env, "GIT_INDEX_FILE="+g.indexFile)
	}
	return env
}

// withDeadline applies GitCommandTimeout when ctx has no deadline.
func withDeadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, GitCommandTimeout)
}

func (g *gitRunner) command(ctx context.Context, args []string) *exec.Cmd {
	full := make([]string, 0, 2*len(hardeningConfig)+len(args))
	for _, kv := range hardeningConfig {
		full = append(full, "-c", kv)
	}
	full = append(full, args...)
	// Not CommandContext: on cancellation it kills only git itself, and a
	// child such as pack-objects would keep the pipes open so Wait never
	// returns (security F2). startCmd kills the whole process group.
	cmd := exec.Command(g.git, full...)
	cmd.Dir = g.dir
	cmd.Env = g.env()
	setProcessGroup(cmd)
	return cmd
}

// startCmd starts cmd and kills its process group when ctx ends. The
// returned stop function must be called after Wait; it ends the watcher.
func startCmd(ctx context.Context, cmd *exec.Cmd) (stop func(), err error) {
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			killProcessGroup(cmd)
		case <-done:
		}
	}()
	return func() { close(done) }, nil
}

// run executes git with stdin (may be nil), discards stdout beyond
// stdoutCap (0 discards it all) and returns git's exit code and its
// sanitized, bounded stderr. err is non-nil only when git could not be run
// or was killed by ctx.
func (g *gitRunner) run(ctx context.Context, stdin []byte, stdoutCap int, args ...string) (int, string, error) {
	_, code, errOut, err := g.runOut(ctx, stdin, stdoutCap, args...)
	return code, errOut, err
}

func (g *gitRunner) runOut(ctx context.Context, stdin []byte, stdoutCap int, args ...string) ([]byte, int, string, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	cmd := g.command(ctx, args)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out := &capWriter{max: stdoutCap}
	errBuf := &capWriter{max: maxGitOutput}
	cmd.Stdout, cmd.Stderr = out, errBuf
	stop, err := startCmd(ctx, cmd)
	if err != nil {
		return nil, -1, "", fmt.Errorf("%w: %v", ErrGitFailed, err)
	}
	err = cmd.Wait()
	stop()
	if ctx.Err() != nil {
		return nil, -1, "", fmt.Errorf("%w: %v", ErrGitFailed, ctx.Err())
	}
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		return nil, -1, "", fmt.Errorf("%w: %v", ErrGitFailed, err)
	}
	code := 0
	if ee != nil {
		code = ee.ExitCode()
	}
	return out.buf.Bytes(), code, sanitize(errBuf.buf.Bytes()), nil
}

// produce runs a git command whose stdout is the artifact content. It reads
// at most artifact.MaxContentBytes+1 bytes and kills git if there are more.
func (g *gitRunner) produce(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := withDeadline(ctx)
	defer cancel()
	cmd := g.command(ctx, args)
	errBuf := &capWriter{max: maxGitOutput}
	cmd.Stderr = errBuf
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stop, err := startCmd(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitFailed, err)
	}
	defer stop()
	out, readErr := io.ReadAll(io.LimitReader(pipe, artifact.MaxContentBytes+1))
	if len(out) > artifact.MaxContentBytes {
		// Kill the group, not just git: bundle create's pack-objects child
		// would otherwise block on the pipe and hold stderr open.
		killProcessGroup(cmd)
		// Close our read end too. Where only git itself can be killed
		// (non-Unix), a surviving child then gets EPIPE instead of
		// blocking on a pipe nobody reads, which would stop Wait from ever
		// returning.
		_ = pipe.Close()
		_ = cmd.Wait()
		return nil, fmt.Errorf("%w: git output exceeds the %d-byte inline limit", artifact.ErrTooLarge, artifact.MaxContentBytes)
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitFailed, ctx.Err())
	}
	if readErr != nil {
		return nil, fmt.Errorf("%w: %v", ErrGitFailed, readErr)
	}
	if waitErr != nil {
		return nil, fmt.Errorf("%w: %s: %v: %s", ErrGitFailed, args[0], waitErr, sanitize(errBuf.buf.Bytes()))
	}
	return out, nil
}

// resolveCommit resolves a caller-supplied revision to a commit id.
func (g *gitRunner) resolveCommit(ctx context.Context, rev string) (string, error) {
	out, code, _, err := g.runOut(ctx, nil, 256, "rev-parse", "--verify", "--quiet", "--end-of-options", rev+"^{commit}")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(out))
	if code != 0 || !isOID(oid) {
		return "", fmt.Errorf("%w: does not resolve to a commit", ErrGitRevision)
	}
	return oid, nil
}

// commitsPresent reports, for each validated object id, whether the repo
// has it as a commit. One `git cat-file --batch-check` reads them all.
func (g *gitRunner) commitsPresent(ctx context.Context, oids []string) (map[string]bool, error) {
	var in bytes.Buffer
	for _, o := range oids {
		if !isOID(o) { // callers pass parsed ids; refuse anything else
			return nil, fmt.Errorf("%w: not an object id", ErrGitRevision)
		}
		in.WriteString(o + "\n")
	}
	out, code, errOut, err := g.runOut(ctx, in.Bytes(), 128*len(oids)+128, "cat-file", "--batch-check")
	if err != nil {
		return nil, err
	}
	if code != 0 {
		return nil, fmt.Errorf("%w: cat-file exited %d: %s", ErrGitFailed, code, errOut)
	}
	present := make(map[string]bool, len(oids))
	for _, ln := range strings.Split(string(out), "\n") {
		f := strings.Fields(ln)
		if len(f) == 3 && f[1] == "commit" {
			present[f[0]] = true
		}
	}
	return present, nil
}

// cutPrefix returns s without prefix.
func cutPrefix(s, prefix string) (string, bool) {
	if !strings.HasPrefix(s, prefix) {
		return "", false
	}
	return s[len(prefix):], true
}

// capWriter keeps the first max bytes and discards the rest, always
// reporting success so the child is never blocked on a full pipe.
type capWriter struct {
	max int
	buf bytes.Buffer
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := w.max - w.buf.Len(); room > 0 {
		if len(p) < room {
			room = len(p)
		}
		w.buf.Write(p[:room])
	}
	return len(p), nil
}

// sanitize replaces control bytes other than LF and TAB, and non-ASCII
// bytes, with '?', so git output that quotes untrusted paths cannot carry
// terminal escape sequences.
func sanitize(b []byte) string {
	out := make([]byte, len(b))
	for i, c := range b {
		if c == '\n' || c == '\t' || (c >= 0x20 && c < 0x7f) {
			out[i] = c
		} else {
			out[i] = '?'
		}
	}
	return string(out)
}
