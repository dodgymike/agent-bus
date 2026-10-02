package gitadapter

// ART-23: white-box proof that each lazy-fetch control in the hardened git
// runner blocks a promisor fetch ON ITS OWN. The exported entry points refuse
// a partial clone before any object is read (newGitRunner), so the external
// tests in git_test.go cannot reach the fetch path at all. This file builds a
// gitRunner directly, skipping that refusal, and runs the same
// `cat-file --batch-check` that commitsPresent runs, on an object the repo
// does not have. The argv and environment come from the production
// g.command / hardeningConfig / g.env, with ONE control removed per case, so
// deleting a control from git.go turns the matching case red.

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// lazyFetchMissingOID is an object id no fixture repo contains.
const lazyFetchMissingOID = "0123456789abcdef0123456789abcdef01234567"

// noLazyFetchMinVersion is the first git release treated as honouring
// GIT_NO_LAZY_FETCH. Upstream git before it may ignore the variable silently
// (ART-14 security re-verification; PROTOCOL.md section 15.1 item 9). A
// distribution build can carry a backport (Ubuntu's 2.43.0-1ubuntu7.3
// honours it), but the version string cannot show that, so older versions
// skip rather than assert.
var noLazyFetchMinVersion = [3]int{2, 45, 1}

// lfGit runs a setup git command in dir, isolated from user and system
// config. It is not the adapter's runner.
func lfGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	home := t.TempDir()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home, "XDG_CONFIG_HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid",
		"LC_ALL=C",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
}

// gitVersion returns the major, minor and patch numbers of the git on PATH.
func gitVersion(t *testing.T) ([3]int, string, error) {
	t.Helper()
	out, err := exec.Command("git", "--version").Output()
	raw := strings.TrimSpace(string(out))
	if err != nil {
		return [3]int{}, raw, err
	}
	m := regexp.MustCompile(`^git version (\d+)\.(\d+)(?:\.(\d+))?`).FindStringSubmatch(raw)
	if m == nil {
		return [3]int{}, raw, fmt.Errorf("unrecognised git --version output %q", raw)
	}
	var v [3]int
	for i := 0; i < 3; i++ {
		if m[i+1] != "" {
			v[i], _ = strconv.Atoi(m[i+1])
		}
	}
	return v, raw, nil
}

func versionLess(a, b [3]int) bool {
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] < b[i]
		}
	}
	return false
}

// newPromisorFixture makes a partial clone whose promisor remote is
// ext::<program>. The program appends to <markers>/lazy-fetch when git runs
// it, which is what a lazy fetch of a missing object does. The repo also
// sets protocol.ext.allow=always, which outranks a generic protocol.allow
// (security F1 on ART-14).
func newPromisorFixture(t *testing.T) (repo, marker string) {
	t.Helper()
	root := t.TempDir()
	repo = filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	marker = filepath.Join(root, "markers", "lazy-fetch")
	if err := os.Mkdir(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	lfGit(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "f"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	lfGit(t, repo, "add", "f")
	lfGit(t, repo, "commit", "-q", "-m", "base")
	prog := filepath.Join(root, "lazy-fetch.sh")
	if err := os.WriteFile(prog, []byte(fmt.Sprintf("#!/bin/sh\necho ran >> %q\nexit 1\n", marker)), 0o755); err != nil {
		t.Fatal(err)
	}
	lfGit(t, repo, "config", "core.repositoryformatversion", "1")
	lfGit(t, repo, "config", "extensions.partialClone", "origin")
	lfGit(t, repo, "config", "remote.origin.url", "ext::"+prog)
	lfGit(t, repo, "config", "remote.origin.promisor", "true")
	lfGit(t, repo, "config", "protocol.ext.allow", "always")
	return repo, marker
}

// rawRunner builds a gitRunner for repo WITHOUT newGitRunner, so the
// partial-clone refusal is not applied. Test-only: production code always
// goes through newGitRunner.
func rawRunner(t *testing.T, repo string) *gitRunner {
	t.Helper()
	gitPath, err := exec.LookPath("git")
	if err == nil {
		gitPath, err = filepath.Abs(gitPath)
	}
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	tmp := t.TempDir()
	if err := os.Mkdir(filepath.Join(tmp, "home"), 0o700); err != nil {
		t.Fatal(err)
	}
	return &gitRunner{git: gitPath, dir: dir, tmp: tmp}
}

// isProtocolKey reports whether a hardeningConfig entry is a protocol
// allow key, generic or per-transport.
func isProtocolKey(kv string) bool {
	return strings.HasPrefix(kv, "protocol.") && strings.HasSuffix(strings.SplitN(kv, "=", 2)[0], ".allow")
}

// dropConfig removes every "-c <kv>" pair from argv whose kv satisfies drop,
// and returns the new argv and the number of pairs removed.
func dropConfig(argv []string, drop func(string) bool) ([]string, int) {
	out := []string{argv[0]}
	n := 0
	for i := 1; i < len(argv); i++ {
		if argv[i] == "-c" && i+1 < len(argv) && drop(argv[i+1]) {
			i++
			n++
			continue
		}
		out = append(out, argv[i])
	}
	return out, n
}

// dropEnv removes every NAME=... entry for name.
func dropEnv(env []string, name string) ([]string, int) {
	var out []string
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, name+"=") {
			n++
			continue
		}
		out = append(out, kv)
	}
	return out, n
}

// catFileMissing runs `git cat-file --batch-check` on lazyFetchMissingOID
// with the production argv and environment, after edit adjusts them. It
// returns git's stdout and stderr.
func catFileMissing(t *testing.T, g *gitRunner, edit func(cmd *exec.Cmd)) (string, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := g.command(ctx, []string{"cat-file", "--batch-check"})
	edit(cmd)
	cmd.Stdin = strings.NewReader(lazyFetchMissingOID + "\n")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	stop, err := startCmd(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	werr := cmd.Wait()
	stop()
	if ctx.Err() != nil {
		t.Fatalf("cat-file did not finish: %v", ctx.Err())
	}
	if werr != nil {
		t.Logf("cat-file exit: %v", werr)
	}
	return out.String(), errb.String()
}

func markerExists(t *testing.T, marker string) bool {
	t.Helper()
	_, err := os.Stat(marker)
	if err == nil {
		return true
	}
	if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return false
}

// TestGitAdapterLazyFetchBlocked is the ART-23 proof.
func TestGitAdapterLazyFetchBlocked(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not on PATH; this proof needs it (VACUOUS without git)")
	}

	// The production env and argv must carry both controls, or the cases
	// below would test nothing.
	{
		g := rawRunner(t, t.TempDir())
		cmd := g.command(context.Background(), []string{"version"})
		if _, n := dropEnv(cmd.Env, "GIT_NO_LAZY_FETCH"); n != 1 || !containsString(cmd.Env, "GIT_NO_LAZY_FETCH=1") {
			t.Fatalf("production env does not set GIT_NO_LAZY_FETCH=1 exactly once: %q", cmd.Env)
		}
		if !containsString(cmd.Args, "protocol.ext.allow=never") {
			t.Fatalf("production argv does not force protocol.ext.allow=never: %q", cmd.Args)
		}
	}

	// The fixture really is a promisor repo: the exported path refuses it.
	t.Run("fixture_is_refused_by_newGitRunner", func(t *testing.T) {
		repo, marker := newPromisorFixture(t)
		g, err := newGitRunner(context.Background(), repo)
		if err == nil {
			g.close()
			t.Fatal("newGitRunner accepted a partial clone; the refusal this test bypasses is gone")
		}
		if markerExists(t, marker) {
			t.Fatal("the lazy-fetch program ran during newGitRunner")
		}
	})

	// Control case: with BOTH controls removed the fixture does fetch. Without
	// this, "no marker" below could mean the fixture never fetches at all.
	t.Run("fixture_fetches_with_both_controls_removed", func(t *testing.T) {
		repo, marker := newPromisorFixture(t)
		g := rawRunner(t, repo)
		catFileMissing(t, g, func(cmd *exec.Cmd) {
			var n int
			cmd.Args, n = dropConfig(cmd.Args, isProtocolKey)
			if n == 0 {
				t.Fatal("no protocol.*.allow keys found in the production argv")
			}
			cmd.Env, _ = dropEnv(cmd.Env, "GIT_NO_LAZY_FETCH")
		})
		if !markerExists(t, marker) {
			t.Fatal("the fixture did not lazy-fetch with both controls removed; the other cases would pass vacuously")
		}
	})

	// (a) GIT_NO_LAZY_FETCH=1 alone: every protocol.*.allow -c key removed,
	// so the repository's protocol.ext.allow=always is in force.
	t.Run("GIT_NO_LAZY_FETCH_alone_blocks", func(t *testing.T) {
		v, raw, err := gitVersion(t)
		if err != nil {
			t.Skipf("cannot determine the git version (%v); GIT_NO_LAZY_FETCH is honoured only from git %d.%d.%d, so this case cannot be judged", err, noLazyFetchMinVersion[0], noLazyFetchMinVersion[1], noLazyFetchMinVersion[2])
		}
		if versionLess(v, noLazyFetchMinVersion) {
			t.Skipf("%q is older than git %d.%d.%d; upstream git before that release may ignore GIT_NO_LAZY_FETCH (distribution backports vary), so this case is not judged and is VACUOUS on this machine", raw, noLazyFetchMinVersion[0], noLazyFetchMinVersion[1], noLazyFetchMinVersion[2])
		}
		repo, marker := newPromisorFixture(t)
		g := rawRunner(t, repo)
		out, errOut := catFileMissing(t, g, func(cmd *exec.Cmd) {
			cmd.Args, _ = dropConfig(cmd.Args, isProtocolKey)
		})
		if markerExists(t, marker) {
			t.Fatalf("lazy fetch ran with GIT_NO_LAZY_FETCH=1 set; stderr:\n%s", errOut)
		}
		if !strings.Contains(out, lazyFetchMissingOID+" missing") {
			t.Fatalf("want %s reported missing, got stdout %q stderr %q", lazyFetchMissingOID, out, errOut)
		}
	})

	// (b) The per-transport protocol.<name>.allow=never keys alone:
	// GIT_NO_LAZY_FETCH removed, and the generic protocol.allow=never removed
	// too, since the repo's protocol.ext.allow=always outranks it anyway.
	t.Run("per_transport_protocol_keys_alone_block", func(t *testing.T) {
		repo, marker := newPromisorFixture(t)
		g := rawRunner(t, repo)
		out, errOut := catFileMissing(t, g, func(cmd *exec.Cmd) {
			var n int
			cmd.Env, n = dropEnv(cmd.Env, "GIT_NO_LAZY_FETCH")
			if n != 1 {
				t.Fatalf("removed %d GIT_NO_LAZY_FETCH entries, want 1", n)
			}
			cmd.Args, n = dropConfig(cmd.Args, func(kv string) bool { return kv == "protocol.allow=never" })
			if n != 1 {
				t.Fatalf("removed %d generic protocol.allow entries, want 1", n)
			}
		})
		if markerExists(t, marker) {
			t.Fatalf("lazy fetch ran with the per-transport protocol keys set; stderr:\n%s", errOut)
		}
		// The fetch was attempted and refused by the transport policy. Do
		// not also require "<oid> missing" on stdout: the fetch child exits
		// before reading the object list cat-file writes to it, so cat-file
		// can die of SIGPIPE before printing (seen under the full -race run).
		if !strings.Contains(errOut, "transport 'ext' not allowed") {
			t.Fatalf("want the ext transport refused by policy, got stdout %q stderr %q", out, errOut)
		}
	})
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
