package gitadapter_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client/artifact"
	"github.com/dodgymike/agent-bus/client/artifact/gitadapter"
)

// requireGit skips when git is absent. A skip makes the ART-14 proof
// VACUOUS under scripts/proof-check.sh, which is the intended signal: the
// proof is only evidence on a machine that has git.
func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH; the Git adapter tests need it (proof is VACUOUS without git)")
	}
}

// gitEnv isolates the TEST'S OWN git calls (setup only) from the user's
// config, and from the hostile variables the test plants in the process
// environment to prove the adapter does not inherit them.
func gitEnv(home string) []string {
	return []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
		"GIT_AUTHOR_DATE=2026-10-01T00:00:00Z", "GIT_COMMITTER_DATE=2026-10-01T00:00:00Z",
		"LC_ALL=C",
	}
}

// git runs a setup command in dir and returns trimmed stdout.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = gitEnv(t.TempDir())
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, errb.String())
	}
	return strings.TrimSpace(out.String())
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// newRepo makes a repo with one commit holding f = content.
func newRepo(t *testing.T, content string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "init", "-q", "-b", "main")
	writeFile(t, filepath.Join(dir, "f"), content, 0o644)
	git(t, dir, "add", "f")
	git(t, dir, "commit", "-q", "-m", "base")
	return dir
}

func commitF(t *testing.T, dir, content, msg string) string {
	t.Helper()
	writeFile(t, filepath.Join(dir, "f"), content, 0o644)
	git(t, dir, "commit", "-q", "-a", "-m", msg)
	return git(t, dir, "rev-parse", "HEAD")
}

// snapshot records every path under root, INCLUDING .git, with its mode and
// a digest of its content (or symlink target). Two equal snapshots mean the
// verify step changed nothing in the checkout, the index or the object store.
func snapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		v := fi.Mode().String()
		switch {
		case fi.Mode()&os.ModeSymlink != 0:
			tgt, _ := os.Readlink(p)
			v += " -> " + tgt
		case fi.Mode().IsRegular():
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			s := sha256.Sum256(b)
			v += " " + hex.EncodeToString(s[:]) + " " + fi.ModTime().UTC().Format(time.RFC3339Nano)
		}
		snap[rel] = v
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func diffSnapshots(a, b map[string]string) []string {
	var d []string
	for k, v := range a {
		if w, ok := b[k]; !ok {
			d = append(d, "removed "+k)
		} else if v != w {
			d = append(d, "changed "+k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			d = append(d, "added "+k)
		}
	}
	sort.Strings(d)
	return d
}

// hookNames covers every hook that a command touching the index, refs,
// patches or bundles could fire, plus the ones used for apply/am.
var hookNames = []string{
	"post-index-change", "pre-applypatch", "applypatch-msg", "post-applypatch",
	"pre-commit", "post-commit", "post-checkout", "post-merge", "pre-auto-gc",
	"reference-transaction", "post-rewrite", "fsmonitor-watchman", "pre-push",
	"push-to-checkout", "post-update", "pre-receive", "update", "post-receive",
}

// armHostileRepo plants, in repo, hooks in BOTH the default hooks dir and a
// configured core.hooksPath, a core.fsmonitor program, a core.pager, and a
// clean filter selected by an untracked .gitattributes in the working tree.
// Every one of them appends to a file in markers if it ever runs.
func armHostileRepo(t *testing.T, repo, markers string) {
	t.Helper()
	script := func(dir, name string) string {
		p := filepath.Join(dir, name)
		writeFile(t, p, fmt.Sprintf("#!/bin/sh\necho ran >> %q\ncat >/dev/null 2>&1\nexit 0\n", filepath.Join(markers, name)), 0o755)
		return p
	}
	gitDir := filepath.Join(repo, ".git")
	alt := filepath.Join(gitDir, "evil-hooks")
	for _, d := range []string{filepath.Join(gitDir, "hooks"), alt} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, h := range hookNames {
			script(d, h)
		}
	}
	progs := filepath.Join(gitDir, "evil-progs")
	if err := os.MkdirAll(progs, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, repo, "config", "core.hooksPath", alt)
	git(t, repo, "config", "core.fsmonitor", script(progs, "fsmonitor"))
	git(t, repo, "config", "core.pager", script(progs, "pager"))
	git(t, repo, "config", "filter.evil.clean", script(progs, "clean-filter"))
	git(t, repo, "config", "filter.evil.smudge", script(progs, "smudge-filter"))
	git(t, repo, "config", "filter.evil.process", script(progs, "process-filter"))
	git(t, repo, "config", "diff.external", script(progs, "ext-diff"))
	writeFile(t, filepath.Join(repo, ".gitattributes"), "* filter=evil diff=evil\n", 0o644)
	git(t, repo, "config", "diff.evil.textconv", script(progs, "textconv"))
}

func assertNoMarkers(t *testing.T, markers string) {
	t.Helper()
	ents, err := os.ReadDir(markers)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		t.Errorf("a program planted in the repo RAN during verify: %s", e.Name())
	}
}

// plantHostileEnv sets the inherited variables a careless exec would pass
// to git: a different GIT_DIR/GIT_WORK_TREE/GIT_INDEX_FILE, config injected
// through the environment, and an external diff. The adapter must ignore all
// of them. The decoy repo carries hooks too, so leakage is detectable.
func plantHostileEnv(t *testing.T, decoy, markers string) {
	t.Helper()
	armHostileRepo(t, decoy, markers)
	hook := filepath.Join(decoy, ".git", "evil-hooks")
	t.Setenv("GIT_DIR", filepath.Join(decoy, ".git"))
	t.Setenv("GIT_WORK_TREE", decoy)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(decoy, ".git", "index"))
	t.Setenv("GIT_CONFIG_PARAMETERS", "'core.hookspath'='"+hook+"'")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.hooksPath")
	t.Setenv("GIT_CONFIG_VALUE_0", hook)
	t.Setenv("GIT_EXTERNAL_DIFF", filepath.Join(decoy, ".git", "evil-progs", "ext-diff"))
}

// TestArtifactGitAdapterApplyCheckOnly is the ART-14 proof. It builds a
// patch series and a bundle from a sender repo, and verifies them in a
// receiver repo that is armed with hooks, an fsmonitor program, a pager and
// filter drivers, under a process environment that points GIT_DIR and
// friends elsewhere. It asserts:
//   - the checks give the right verdicts, including base/prerequisite
//     presence;
//   - the receiver repo, .git included, is byte-identical before and after;
//   - no planted program ran;
//   - the dirty working tree was not what the patch was checked against.
func TestArtifactGitAdapterApplyCheckOnly(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	markers := t.TempDir()

	// Sender: base, then a two-commit series on f.
	sender := newRepo(t, "a\nb\nc\n")
	base := git(t, sender, "rev-parse", "HEAD")
	commitF(t, sender, "a\nB\nc\n", "one")
	commitF(t, sender, "a\nB\nC\n", "two")

	// Receiver: a clone reset to base, so it has the base commit but not
	// the series. Cloned before any hostile setup.
	recv := filepath.Join(t.TempDir(), "recv")
	git(t, filepath.Dir(recv), "clone", "-q", sender, recv)
	git(t, recv, "reset", "-q", "--hard", base)
	// Dirty the working tree so that a check against the WORKING TREE would
	// fail: the adapter must check against the base commit instead.
	writeFile(t, filepath.Join(recv, "f"), "x\ny\nz\n", 0o644)
	armHostileRepo(t, recv, markers)

	// An unrelated receiver that lacks the base.
	stranger := newRepo(t, "unrelated\n")
	armHostileRepo(t, stranger, markers)

	// Build artifacts BEFORE the hostile environment exists (sender side).
	mbox, err := gitadapter.GitFormatPatch(ctx, sender, "HEAD~2..HEAD", base)
	if err != nil {
		t.Fatalf("GitFormatPatch: %v", err)
	}
	if !bytes.Contains(mbox, []byte("\nbase-commit: "+base+"\n")) {
		t.Fatalf("format-patch output has no base-commit line for %s", base)
	}
	bundle, err := gitadapter.GitCreateBundle(ctx, sender, []string{base + "..main"})
	if err != nil {
		t.Fatalf("GitCreateBundle: %v", err)
	}

	// Round-trip both through the envelope.
	for _, c := range []struct {
		enc  func(string, []byte) ([]byte, error)
		name string
		typ  string
		body []byte
	}{
		{gitadapter.EncodeGitPatch, "series.patch", gitadapter.MediaTypeGitPatch, mbox},
		{gitadapter.EncodeGitBundle, "series.bundle", gitadapter.MediaTypeGitBundle, bundle},
	} {
		env, err := c.enc(c.name, c.body)
		if err != nil {
			t.Fatalf("encode %s: %v", c.name, err)
		}
		h, got, err := artifact.Decode(env)
		if err != nil || h.MediaType != c.typ || !bytes.Equal(got, c.body) {
			t.Fatalf("decode %s: type=%q err=%v equal=%v", c.name, h.MediaType, err, bytes.Equal(got, c.body))
		}
	}

	// From here on every git the adapter runs inherits a hostile env.
	decoy := newRepo(t, "decoy\n")
	plantHostileEnv(t, decoy, markers)

	before := map[string]map[string]string{
		recv: snapshot(t, recv), stranger: snapshot(t, stranger), decoy: snapshot(t, decoy),
	}

	t.Run("patch_applies_against_base_not_dirty_worktree", func(t *testing.T) {
		rep, err := gitadapter.VerifyGitPatch(ctx, recv, mbox)
		if err != nil {
			t.Fatalf("VerifyGitPatch: %v", err)
		}
		if rep.BaseCommit != base || !rep.BasePresent || rep.CheckedAgainst != base || !rep.ApplyCheckOK {
			t.Fatalf("want ok against base %s, got %+v", base, rep)
		}
	})

	t.Run("patch_without_base_in_repo_is_checked_against_HEAD_and_fails", func(t *testing.T) {
		rep, err := gitadapter.VerifyGitPatch(ctx, stranger, mbox)
		if err != nil {
			t.Fatalf("VerifyGitPatch: %v", err)
		}
		head := git(t, stranger, "rev-parse", "HEAD")
		if rep.BaseCommit != base || rep.BasePresent || rep.CheckedAgainst != head || rep.ApplyCheckOK {
			t.Fatalf("want failed check against HEAD %s with base absent, got %+v", head, rep)
		}
		if rep.Output == "" {
			t.Fatal("a failed apply check should carry git's diagnostic output")
		}
	})

	t.Run("bundle_verifies_where_prerequisite_present", func(t *testing.T) {
		rep, err := gitadapter.VerifyGitBundle(ctx, recv, bundle)
		if err != nil {
			t.Fatalf("VerifyGitBundle: %v", err)
		}
		if !rep.VerifyOK || len(rep.Prerequisites) != 1 || rep.Prerequisites[0] != base ||
			len(rep.MissingPrerequisites) != 0 || len(rep.Refs) != 1 || rep.Refs[0].Name != "refs/heads/main" {
			t.Fatalf("want ok with prerequisite %s, got %+v", base, rep)
		}
	})

	t.Run("bundle_fails_where_prerequisite_missing", func(t *testing.T) {
		rep, err := gitadapter.VerifyGitBundle(ctx, stranger, bundle)
		if err != nil {
			t.Fatalf("VerifyGitBundle: %v", err)
		}
		if rep.VerifyOK || len(rep.MissingPrerequisites) != 1 || rep.MissingPrerequisites[0] != base {
			t.Fatalf("want failure naming missing %s, got %+v", base, rep)
		}
	})

	// A partial clone fetches a missing object from its promisor remote on
	// demand. A missing base or prerequisite is exactly such an object, and
	// a promisor URL of ext::<program> runs that program. The repo also sets
	// protocol.ext.allow=always, which outranks a generic protocol.allow.
	// Security finding F1, 2026-10-01.
	t.Run("promisor_repo_refused_and_never_fetches", func(t *testing.T) {
		prom := newRepo(t, "unrelated\n")
		armHostileRepo(t, prom, markers)
		fetch := filepath.Join(prom, ".git", "evil-progs", "lazy-fetch")
		writeFile(t, fetch, fmt.Sprintf("#!/bin/sh\necho ran >> %q\nexit 1\n", filepath.Join(markers, "lazy-fetch")), 0o755)
		git(t, prom, "config", "core.repositoryformatversion", "1")
		git(t, prom, "config", "extensions.partialClone", "origin")
		git(t, prom, "config", "remote.origin.url", "ext::"+fetch)
		git(t, prom, "config", "remote.origin.promisor", "true")
		git(t, prom, "config", "protocol.ext.allow", "always")
		snap := snapshot(t, prom)
		if _, err := gitadapter.VerifyGitPatch(ctx, prom, mbox); !errors.Is(err, gitadapter.ErrGitRepo) {
			t.Errorf("VerifyGitPatch in a promisor repo: want ErrGitRepo, got %v", err)
		}
		if _, err := gitadapter.VerifyGitBundle(ctx, prom, bundle); !errors.Is(err, gitadapter.ErrGitRepo) {
			t.Errorf("VerifyGitBundle in a promisor repo: want ErrGitRepo, got %v", err)
		}
		if d := diffSnapshots(snap, snapshot(t, prom)); len(d) > 0 {
			t.Errorf("verify modified the promisor repo:\n%s", strings.Join(d, "\n"))
		}
	})

	for dir, snap := range before {
		if d := diffSnapshots(snap, snapshot(t, dir)); len(d) > 0 {
			t.Errorf("verify modified %s:\n%s", dir, strings.Join(d, "\n"))
		}
	}
	assertNoMarkers(t, markers)
}

// TestArtifactGitAdapterRefusals covers the input checks: size caps, option
// injection through revision arguments, malformed content, and repository
// discovery pinned to the given directory.
func TestArtifactGitAdapterRefusals(t *testing.T) {
	requireGit(t)
	ctx := context.Background()
	repo := newRepo(t, "a\n")
	base := git(t, repo, "rev-parse", "HEAD")
	commitF(t, repo, "b\n", "one")

	t.Run("oversize_input_refused", func(t *testing.T) {
		big := append([]byte("From "+base+" Mon Sep 17 00:00:00 2001\n"), bytes.Repeat([]byte("x"), artifact.MaxContentBytes)...)
		if _, err := gitadapter.VerifyGitPatch(ctx, repo, big); !errors.Is(err, artifact.ErrTooLarge) {
			t.Fatalf("VerifyGitPatch oversize: %v", err)
		}
		if _, err := gitadapter.EncodeGitPatch("x.patch", big); !errors.Is(err, artifact.ErrTooLarge) {
			t.Fatalf("EncodeGitPatch oversize: %v", err)
		}
		if _, err := gitadapter.VerifyGitBundle(ctx, repo, big); !errors.Is(err, artifact.ErrTooLarge) {
			t.Fatalf("VerifyGitBundle oversize: %v", err)
		}
	})

	t.Run("oversize_output_refused", func(t *testing.T) {
		r := newRepo(t, "a\n")
		var sb strings.Builder
		for i := 0; sb.Len() <= 2*artifact.MaxContentBytes; i++ {
			fmt.Fprintf(&sb, "line %d %x\n", i, sha256.Sum256([]byte{byte(i), byte(i >> 8)}))
		}
		commitF(t, r, sb.String(), "big")
		if _, err := gitadapter.GitFormatPatch(ctx, r, "HEAD~1..HEAD", ""); !errors.Is(err, artifact.ErrTooLarge) {
			t.Fatalf("GitFormatPatch oversize: %v", err)
		}
		if _, err := gitadapter.GitCreateBundle(ctx, r, []string{"main"}); !errors.Is(err, artifact.ErrTooLarge) {
			t.Fatalf("GitCreateBundle oversize: %v", err)
		}
	})

	// git bundle create runs git pack-objects as a child. When the output
	// passes the cap, killing only git leaves pack-objects blocked on the
	// pipe and holding stderr open, so Wait never returns (security finding
	// F2). 4 MB of incompressible data makes the pack far larger than the
	// pipe buffer. The adapter must return ErrTooLarge promptly.
	t.Run("oversize_bundle_kills_the_process_group", func(t *testing.T) {
		r := newRepo(t, "a\n")
		noise := make([]byte, 4<<20)
		for i := range noise {
			noise[i] = byte(i*7919 ^ i>>3 ^ i>>11)
		}
		h := sha256.New()
		for off := 0; off < len(noise); off += 32 {
			h.Write(noise[off : off+32])
			copy(noise[off:], h.Sum(nil))
		}
		if err := os.WriteFile(filepath.Join(r, "noise.bin"), noise, 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, r, "add", "noise.bin")
		git(t, r, "commit", "-q", "-m", "noise")
		cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		start := time.Now()
		_, err := gitadapter.GitCreateBundle(cctx, r, []string{"main"})
		if !errors.Is(err, artifact.ErrTooLarge) {
			t.Fatalf("GitCreateBundle 4 MB: want ErrTooLarge, got %v after %v", err, time.Since(start))
		}
		if el := time.Since(start); el > 15*time.Second {
			t.Fatalf("GitCreateBundle took %v to refuse oversize output; the child was not killed", el)
		}
	})

	t.Run("option_injection_refused", func(t *testing.T) {
		out := filepath.Join(t.TempDir(), "written")
		for _, rev := range []string{"--output=" + out, "-o" + out, "--all", "", "HEAD\n--all", "a b"} {
			if _, err := gitadapter.GitFormatPatch(ctx, repo, rev, ""); !errors.Is(err, gitadapter.ErrGitRevision) {
				t.Errorf("GitFormatPatch(%q): want ErrGitRevision, got %v", rev, err)
			}
			if _, err := gitadapter.GitFormatPatch(ctx, repo, "HEAD~1..HEAD", rev); rev != "" && !errors.Is(err, gitadapter.ErrGitRevision) {
				t.Errorf("GitFormatPatch(base=%q): want ErrGitRevision, got %v", rev, err)
			}
			if _, err := gitadapter.GitCreateBundle(ctx, repo, []string{"main", rev}); !errors.Is(err, gitadapter.ErrGitRevision) {
				t.Errorf("GitCreateBundle(%q): want ErrGitRevision, got %v", rev, err)
			}
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Fatalf("an injected option wrote %s", out)
		}
		if _, err := gitadapter.GitCreateBundle(ctx, repo, nil); !errors.Is(err, gitadapter.ErrGitRevision) {
			t.Fatalf("GitCreateBundle(no revs): %v", err)
		}
	})

	t.Run("malformed_content_refused", func(t *testing.T) {
		for _, b := range [][]byte{nil, []byte("diff --git a/f b/f\n"), []byte("From nothex Mon Sep 17 00:00:00 2001\n")} {
			if _, err := gitadapter.EncodeGitPatch("x.patch", b); !errors.Is(err, gitadapter.ErrNotGitPatch) {
				t.Errorf("EncodeGitPatch(%q): %v", b, err)
			}
			if _, err := gitadapter.VerifyGitPatch(ctx, repo, b); !errors.Is(err, gitadapter.ErrNotGitPatch) {
				t.Errorf("VerifyGitPatch(%q): %v", b, err)
			}
		}
		badBase := []byte("From " + base + " Mon Sep 17 00:00:00 2001\n\nbase-commit: --upload-pack=evil\n")
		if _, err := gitadapter.VerifyGitPatch(ctx, repo, badBase); !errors.Is(err, gitadapter.ErrNotGitPatch) {
			t.Errorf("non-hex base-commit: %v", err)
		}
		twoBases := []byte("From " + base + " Mon Sep 17 00:00:00 2001\nbase-commit: " + base + "\nbase-commit: " + strings.Repeat("0", 40) + "\n")
		if _, err := gitadapter.VerifyGitPatch(ctx, repo, twoBases); !errors.Is(err, gitadapter.ErrNotGitPatch) {
			t.Errorf("two base-commit lines: %v", err)
		}
		for _, b := range [][]byte{
			nil,
			[]byte("# v2 git bundle\n" + base + " refs/heads/main\n\nNOTPACK"),
			[]byte("# v9 git bundle\n" + base + " refs/heads/main\n\nPACK"),
			[]byte("# v2 git bundle\n-" + base + "\n\nPACK"),
			[]byte("# v2 git bundle\n--upload-pack refs/heads/main\n\nPACK"),
			[]byte("# v2 git bundle\n@object-format=sha256\n" + base + " refs/heads/main\n\nPACK"),
		} {
			if _, err := gitadapter.EncodeGitBundle("x.bundle", b); !errors.Is(err, gitadapter.ErrNotGitBundle) {
				t.Errorf("EncodeGitBundle(%q): %v", b, err)
			}
		}
	})

	t.Run("discovery_pinned_to_repo_dir", func(t *testing.T) {
		sub := filepath.Join(repo, "sub")
		if err := os.Mkdir(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		mbox, err := gitadapter.GitFormatPatch(ctx, repo, "HEAD~1..HEAD", "")
		if err != nil {
			t.Fatal(err)
		}
		// A subdirectory of a repo is not itself a repo: git must not walk
		// up into the enclosing one.
		if _, err := gitadapter.VerifyGitPatch(ctx, sub, mbox); !errors.Is(err, gitadapter.ErrGitRepo) {
			t.Fatalf("subdir: want ErrGitRepo, got %v", err)
		}
		if _, err := gitadapter.VerifyGitPatch(ctx, t.TempDir(), mbox); !errors.Is(err, gitadapter.ErrGitRepo) {
			t.Fatalf("non-repo: want ErrGitRepo, got %v", err)
		}
		if _, err := gitadapter.VerifyGitPatch(ctx, filepath.Join(t.TempDir(), "missing"), mbox); !errors.Is(err, gitadapter.ErrGitRepo) {
			t.Fatalf("missing dir: want ErrGitRepo, got %v", err)
		}
	})
}
