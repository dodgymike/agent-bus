package plugin

// PLUGIN-139 — .github/workflows/plugin-release.yml builds the plugin zip, creates the GitHub
// Release and commits marketplace.json to the `marketplace` branch. The user's loop pushes local
// main to GitHub every 60 seconds, so the workflow goes live on the next commit; these rows pin
// its safety properties from the YAML text (stdlib only, no YAML parser: the assertions read the
// file line by line and the workflow is written in a plain block style that keeps that exact).

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// topBlock returns the lines of the top-level YAML key `key:` up to the next top-level key.
func topBlock(lines []string, key string) []string {
	var out []string
	in := false
	for _, l := range lines {
		if len(l) > 0 && l[0] != ' ' && l[0] != '#' {
			in = strings.HasPrefix(l, key+":")
			if in {
				out = append(out, l)
			}
			continue
		}
		if in {
			out = append(out, l)
		}
	}
	return out
}

// meaningful drops blank and comment-only lines and trailing spaces.
func meaningful(lines []string) []string {
	var out []string
	for _, l := range lines {
		t := strings.TrimRight(l, " ")
		if strings.TrimSpace(t) == "" || strings.HasPrefix(strings.TrimSpace(t), "#") {
			continue
		}
		out = append(out, t)
	}
	return out
}

// runBlocks returns the body of every `run:` key: a `run: |` block (every following line indented
// deeper than the key) or a one-line `run: cmd`.
func runBlocks(lines []string) []string {
	var out []string
	for i := 0; i < len(lines); i++ {
		l := lines[i]
		t := strings.TrimLeft(l, " ")
		t = strings.TrimPrefix(t, "- ")
		if !strings.HasPrefix(t, "run:") {
			continue
		}
		ind := len(l) - len(strings.TrimLeft(l, " "))
		rest := strings.TrimSpace(strings.TrimPrefix(t, "run:"))
		if rest != "|" && rest != ">" && rest != "|-" && rest != ">-" {
			out = append(out, rest)
			continue
		}
		var b []string
		for i+1 < len(lines) {
			n := lines[i+1]
			if strings.TrimSpace(n) != "" && len(n)-len(strings.TrimLeft(n, " ")) <= ind {
				break
			}
			b = append(b, n)
			i++
		}
		out = append(out, strings.Join(b, "\n"))
	}
	return out
}

func TestPluginReleaseWorkflow(t *testing.T) {
	path := filepath.Join(repoRoot(t), ".github", "workflows", "plugin-release.yml")
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the plugin release workflow is missing: %v", err)
	}
	text := string(b)
	lines := strings.Split(text, "\n")

	t.Run("triggers are push to main and workflow_dispatch only", func(t *testing.T) {
		got := meaningful(topBlock(lines, "on"))
		want := []string{
			"on:",
			"  push:",
			"    branches:",
			"      - main",
			"    paths:",
			"      - 'plugins/agent-bus/**'",
			"      - 'cmd/agent-busctl/**'",
			"      - 'client/**'",
			"      - 'go.mod'",
			"      - 'go.sum'",
			"      - 'scripts/build-plugin-release.sh'",
			"      - 'scripts/release-plugin.sh'",
			"      - '.claude-plugin/marketplace.json'",
			"      - '.github/workflows/plugin-release.yml'",
			"  workflow_dispatch:",
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("on: block\n got: %q\nwant: %q", got, want)
		}
		for _, bad := range []string{"pull_request", "pull_request_target", "workflow_run", "issue_comment", "schedule:"} {
			if strings.Contains(text, bad) {
				t.Errorf("workflow mentions trigger %q", bad)
			}
		}
	})

	t.Run("paths filter covers every in-module package agent-busctl imports", func(t *testing.T) {
		// The transitive closure (PLUGIN-139-FU-HARDENING), from `go list -deps`: at the time of
		// writing client, client/artifact, client/artifact/gitadapter, cmd/agent-busctl. A package
		// under internal/ or another top-level dir reached through any import chain must be added
		// to the paths filter and to this check. Third-party modules are covered by go.mod/go.sum.
		const mod = "github.com/dodgymike/agent-bus/"
		goBin, err := exec.LookPath("go")
		if err != nil {
			goBin = filepath.Join(runtime.GOROOT(), "bin", "go")
		}
		cmd := exec.Command(goBin, "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "./cmd/agent-busctl")
		cmd.Dir = repoRoot(t)
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=readonly")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go list -deps ./cmd/agent-busctl: %v\n%s", err, out)
		}
		var pkgs []string
		for _, p := range strings.Fields(string(out)) {
			if strings.HasPrefix(p, mod) {
				pkgs = append(pkgs, strings.TrimPrefix(p, mod))
			}
		}
		if len(pkgs) < 2 {
			t.Fatalf("go list found %d in-module packages (%q); the check would be vacuous", len(pkgs), pkgs)
		}
		for _, p := range pkgs {
			if p != "client" && !strings.HasPrefix(p, "client/") && p != "cmd/agent-busctl" && !strings.HasPrefix(p, "cmd/agent-busctl/") {
				t.Errorf("cmd/agent-busctl depends on %s, which the paths filter (client/**, cmd/agent-busctl/**) does not cover", p)
			}
		}
	})

	t.Run("permissions are exactly contents write", func(t *testing.T) {
		got := meaningful(topBlock(lines, "permissions"))
		want := []string{"permissions:", "  contents: write"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("permissions block\n got: %q\nwant: %q", got, want)
		}
		if n := strings.Count(text, "permissions:"); n != 1 {
			t.Errorf("permissions: appears %d times; a job-level block would override the workflow level", n)
		}
	})

	t.Run("concurrency group plugin-release does not cancel in progress", func(t *testing.T) {
		got := meaningful(topBlock(lines, "concurrency"))
		want := []string{"concurrency:", "  group: plugin-release", "  cancel-in-progress: false"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("concurrency block\n got: %q\nwant: %q", got, want)
		}
	})

	t.Run("every uses is pinned to a full commit sha with a version comment", func(t *testing.T) {
		re := regexp.MustCompile(`^\s*(- )?uses: [A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+@[0-9a-f]{40} # v\d+\.\d+\.\d+$`)
		n := 0
		for _, l := range lines {
			if strings.Contains(l, "uses:") {
				n++
				if !re.MatchString(l) {
					t.Errorf("uses: line not pinned to a 40-hex sha with '# vX.Y.Z': %q", l)
				}
			}
		}
		if n == 0 {
			t.Fatal("no uses: line found; the check would be vacuous")
		}
	})

	t.Run("checkout does not persist the token and setup-go reads go.mod", func(t *testing.T) {
		for _, want := range []string{
			"          persist-credentials: false",
			"          go-version-file: go.mod",
			"          ref: ${{ github.sha }}",
			// PLUGIN-141: the version is a commit count, which needs the full history.
			"          fetch-depth: 0",
		} {
			found := false
			for _, l := range lines {
				if strings.TrimRight(l, " ") == want {
					found = true
				}
			}
			if !found {
				t.Errorf("missing line %q", want)
			}
		}
	})

	runs := runBlocks(lines)
	if len(runs) < 3 {
		t.Fatalf("found %d run: blocks; want at least 3 (build, release, marketplace)", len(runs))
	}

	t.Run("no expression is interpolated into a run block", func(t *testing.T) {
		for _, r := range runs {
			if strings.Contains(r, "${{") {
				t.Errorf("run: block interpolates an expression; pass it through env: instead:\n%s", r)
			}
		}
	})

	t.Run("pushes go only to the marketplace branch, never forced", func(t *testing.T) {
		pushes := 0
		for _, r := range runs {
			for _, l := range strings.Split(r, "\n") {
				if !regexp.MustCompile(`\bgit\b.*\bpush\b`).MatchString(l) {
					continue
				}
				pushes++
				if strings.TrimSpace(l) != "git push origin HEAD:refs/heads/marketplace" {
					t.Errorf("git push line is not exactly 'git push origin HEAD:refs/heads/marketplace': %q", l)
				}
			}
		}
		if pushes != 1 {
			t.Errorf("found %d git push lines; want exactly 1", pushes)
		}
		for _, bad := range []string{"--force", "push -f", "+HEAD", "+refs/heads/main", "refs/heads/main:", ":refs/heads/main", "--mirror", "--delete"} {
			if strings.Contains(text, bad) {
				t.Errorf("workflow contains %q", bad)
			}
		}
	})

	t.Run("release script runs in ci mode and writes marketplace.json outside the tree", func(t *testing.T) {
		found := false
		for _, r := range runs {
			if strings.Contains(r, "bash scripts/release-plugin.sh --ci ") && strings.Contains(r, `--marketplace-out "$RUNNER_TEMP/`) && strings.Contains(r, `--out "$RUNNER_TEMP/`) {
				found = true
			}
		}
		if !found {
			t.Error("no run: block calls 'bash scripts/release-plugin.sh --ci' with --out and --marketplace-out under $RUNNER_TEMP")
		}
	})

	t.Run("release title carries the version and the commit", func(t *testing.T) {
		// PLUGIN-141: the version no longer holds the sha, so the title does.
		if !strings.Contains(text, `--title "agent-bus plugin $VERSION (${GITHUB_SHA:0:12})"`) {
			t.Error(`gh release create has no --title "agent-bus plugin $VERSION (${GITHUB_SHA:0:12})"`)
		}
	})

	t.Run("uploaded asset is verified before the marketplace commit", func(t *testing.T) {
		iCreate := strings.Index(text, "gh release create ")
		iVerify := strings.Index(text, `[ "$got" = "$SHA256" ]`)
		iPush := strings.Index(text, "git push origin HEAD:refs/heads/marketplace")
		iDownload := strings.Index(text, "gh release download ")
		if iCreate < 0 || iVerify < 0 || iPush < 0 || iDownload < 0 {
			t.Fatalf("missing a step: create=%d download=%d verify=%d push=%d", iCreate, iDownload, iVerify, iPush)
		}
		if !(iCreate < iDownload && iDownload < iVerify && iVerify < iPush) {
			t.Errorf("order is not create < download < verify < push: %d %d %d %d", iCreate, iDownload, iVerify, iPush)
		}
		if strings.Contains(text, "continue-on-error") || strings.Contains(text, "if: always()") || strings.Contains(text, "if: failure()") {
			t.Error("a step can run after a failed sha256 check")
		}
	})

	// PLUGIN-139-FU-HARDENING rows below.

	t.Run("tags are resolved under refs/tags only", func(t *testing.T) {
		// commits/<name> resolves any ref, so a branch named like the tag could stand in for it.
		ghAPI := regexp.MustCompile(`gh api "([^"]*)"`)
		n := 0
		for _, r := range runs {
			for _, m := range ghAPI.FindAllStringSubmatch(r, -1) {
				n++
				if !strings.HasPrefix(m[1], "repos/$repo/git/ref/tags/") && !strings.HasPrefix(m[1], "repos/$repo/compare/") {
					t.Errorf("gh api path %q is neither repos/$repo/git/ref/tags/<tag> nor repos/$repo/compare/", m[1])
				}
			}
		}
		if n == 0 {
			t.Fatal("no gh api call found; the check would be vacuous")
		}
		for _, want := range []string{`gh api "repos/$repo/git/ref/tags/$TAG"`, `"refs/tags/$TAG commit $GITHUB_SHA"`} {
			if !strings.Contains(text, want) {
				t.Errorf("release step does not contain %s", want)
			}
		}
		if strings.Contains(text, "/commits/") {
			t.Error("workflow resolves a ref through the commits endpoint")
		}
	})

	t.Run("steps that read the build outputs refuse empty ones", func(t *testing.T) {
		n := 0
		for _, r := range runs {
			if !strings.Contains(r, "$TAG") {
				continue
			}
			n++
			if !strings.Contains(r, `: "${TAG:?`) || !strings.Contains(r, `"${VERSION:?`) {
				t.Errorf("a run: block uses $TAG without failing on an empty TAG and VERSION:\n%s", r)
			}
		}
		if n < 2 {
			t.Errorf("found %d run: blocks that use $TAG; want the release and marketplace steps", n)
		}
	})

	t.Run("marketplace step never rolls the branch back", func(t *testing.T) {
		var step string
		for _, r := range runs {
			if strings.Contains(r, "git push origin HEAD:refs/heads/marketplace") {
				step = r
			}
		}
		if step == "" {
			t.Fatal("no run: block pushes the marketplace branch")
		}
		runMarketplaceStep(t, step)
	})
}

// runMarketplaceStep runs the marketplace run: block with bash against a local bare repository
// standing in for github.com/o/r (a git wrapper adds url.<bare>.insteadOf) and a gh stub that
// answers the tag lookup and the compare call from the case. It asserts that the branch moves only
// for a commit that is the named release's commit or a descendant of it.
func runMarketplaceStep(t *testing.T, step string) {
	for _, tool := range []string{"bash", "git", "base64", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s not found: %v", tool, err)
		}
	}
	realGit, _ := exec.LookPath("git")
	const (
		repo = "o/r"
		// PLUGIN-141: tags are plugin-v<X.Y.Z>; the branch may still name an older
		// plugin-v0.1.0-<sha12> release from before the change.
		oldTag  = "plugin-v0.1.0-aaaaaaaaaaaa"
		prevTag = "plugin-v0.1.1234"
		newTag  = "plugin-v0.1.1240"
		prevSHA = "aaaaaaaaaaaa0000000000000000000000000000"
		newSHA  = "bbbbbbbbbbbb0000000000000000000000000000"
	)
	mpJSON := func(r, tag string) string {
		return `{"name": "agent-bus", "plugins": [{"name": "agent-bus", "source": {"source": "archive", "url": "https://github.com/` +
			r + `/releases/download/` + tag + `/agent-bus-plugin.zip", "sha256": "00"}}]}` + "\n"
	}
	gitRun := func(t *testing.T, dir string, args ...string) string {
		t.Helper()
		c := exec.Command(realGit, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
		c.Dir = dir
		c.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}

	cases := []struct {
		name       string
		seedRepo   string // "" = no marketplace branch yet
		seedTag    string // tag the seeded branch names; "" = prevTag
		tagRef     string // gh stub answer for git/ref/tags/<prevTag>
		compare    string // gh stub answer for compare
		wantOK     bool
		wantPushed bool
		wantOut    string
	}{
		{name: "no marketplace branch yet", wantOK: true, wantPushed: true},
		{name: "descendant", seedRepo: repo, tagRef: "refs/tags/" + prevTag + " commit " + prevSHA, compare: "ahead", wantOK: true, wantPushed: true},
		{name: "same commit", seedRepo: repo, tagRef: "refs/tags/" + prevTag + " commit " + prevSHA, compare: "identical", wantOK: true, wantPushed: true},
		{name: "older commit (re-run of an old run)", seedRepo: repo, tagRef: "refs/tags/" + prevTag + " commit " + prevSHA, compare: "behind", wantOK: true, wantOut: "not a descendant"},
		{name: "diverged commit", seedRepo: repo, tagRef: "refs/tags/" + prevTag + " commit " + prevSHA, compare: "diverged", wantOK: true, wantOut: "not a descendant"},
		{name: "unknown compare status", seedRepo: repo, tagRef: "refs/tags/" + prevTag + " commit " + prevSHA, compare: "", wantOut: "returned status"},
		{name: "named tag is annotated", seedRepo: repo, tagRef: "refs/tags/" + prevTag + " tag " + prevSHA, compare: "ahead", wantOut: "not a lightweight tag"},
		{name: "branch names an old-form tag, descendant", seedRepo: repo, seedTag: oldTag, tagRef: "refs/tags/" + oldTag + " commit " + prevSHA, compare: "ahead", wantOK: true, wantPushed: true},
		{name: "branch names an old-form tag, older commit", seedRepo: repo, seedTag: oldTag, tagRef: "refs/tags/" + oldTag + " commit " + prevSHA, compare: "behind", wantOK: true, wantOut: "not a descendant"},
		{name: "branch names a tag with build metadata", seedRepo: repo, seedTag: "plugin-v0.1.0+aaaaaaaaaaaa", compare: "ahead", wantOut: "does not name a plugin release of o/r"},
		{name: "branch names a tag of another form", seedRepo: repo, seedTag: "plugin-vlatest", compare: "ahead", wantOut: "does not name a plugin release of o/r"},
		{name: "branch names a two-part version tag", seedRepo: repo, seedTag: "plugin-v0.1", compare: "ahead", wantOut: "does not name a plugin release of o/r"},
		{name: "branch names an old-form tag with a short sha", seedRepo: repo, seedTag: "plugin-v0.1.0-aaaa", compare: "ahead", wantOut: "does not name a plugin release of o/r"},
		{name: "branch names another repository's release", seedRepo: "evil/r", tagRef: "refs/tags/" + prevTag + " commit " + prevSHA, compare: "ahead", wantOut: "does not name a plugin release of o/r"},
	}
	for _, tc := range cases {
		tc := tc
		seedTag := tc.seedTag
		if seedTag == "" {
			seedTag = prevTag
		}
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			bare := filepath.Join(tmp, "origin.git")
			gitRun(t, tmp, "init", "-q", "--bare", bare)
			before := ""
			if tc.seedRepo != "" {
				seed := filepath.Join(tmp, "seed")
				gitRun(t, tmp, "init", "-q", "--initial-branch=marketplace", seed)
				if err := os.MkdirAll(filepath.Join(seed, ".claude-plugin"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(seed, ".claude-plugin", "marketplace.json"), []byte(mpJSON(tc.seedRepo, seedTag)), 0o644); err != nil {
					t.Fatal(err)
				}
				gitRun(t, seed, "add", "-A")
				gitRun(t, seed, "commit", "-q", "-m", "seed")
				gitRun(t, seed, "push", "-q", bare, "HEAD:refs/heads/marketplace")
				before = gitRun(t, bare, "rev-parse", "refs/heads/marketplace")
			}

			stubs := filepath.Join(tmp, "stubs")
			rt := filepath.Join(tmp, "runner")
			for _, d := range []string{stubs, rt} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			gitWrap := "#!/bin/sh\nexec '" + realGit + "' -c 'url." + bare + ".insteadOf=https://github.com/" + repo + ".git' \"$@\"\n"
			ghStub := `#!/bin/sh
printf '%s\n' "$*" >>"$GHSTUB_LOG"
case "$2" in
repos/o/r/git/ref/tags/` + seedTag + `) printf '%s\n' "$GHSTUB_TAGREF" ;;
repos/o/r/compare/*) printf '%s\n' "$GHSTUB_COMPARE" ;;
*) echo "gh stub: unexpected call: $*" >&2; exit 9 ;;
esac
`
			for name, body := range map[string]string{"git": gitWrap, "gh": ghStub} {
				if err := os.WriteFile(filepath.Join(stubs, name), []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(rt, "marketplace.json"), []byte(mpJSON(repo, newTag)), 0o644); err != nil {
				t.Fatal(err)
			}
			script := filepath.Join(tmp, "step.sh")
			if err := os.WriteFile(script, []byte(step+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			ghLog := filepath.Join(tmp, "gh.log")
			cmd := exec.Command("bash", script)
			cmd.Dir = tmp
			cmd.Env = append(os.Environ(),
				"PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"),
				"HOME="+tmp, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
				"RUNNER_TEMP="+rt, "GH_TOKEN=stub-token", "GITHUB_REPOSITORY="+repo, "GITHUB_SHA="+newSHA,
				"TAG="+newTag, "VERSION=0.1.1240",
				"GHSTUB_LOG="+ghLog, "GHSTUB_TAGREF="+tc.tagRef, "GHSTUB_COMPARE="+tc.compare)
			var out bytes.Buffer
			cmd.Stdout, cmd.Stderr = &out, &out
			err := cmd.Run()
			if tc.wantOK && err != nil {
				t.Fatalf("step failed: %v\n%s", err, out.String())
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("step succeeded; want a failure\n%s", out.String())
			}
			if tc.wantOut != "" && !strings.Contains(out.String(), tc.wantOut) {
				t.Errorf("output does not contain %q:\n%s", tc.wantOut, out.String())
			}
			// Exit 1 with no output when the branch does not exist; after is then "".
			afterb, _ := exec.Command(realGit, "--git-dir", bare, "rev-parse", "-q", "--verify", "refs/heads/marketplace").Output()
			after := strings.TrimSpace(string(afterb))
			if tc.wantPushed {
				if after == "" || after == before {
					t.Fatalf("marketplace branch was not updated (before %q, after %q)\n%s", before, after, out.String())
				}
				got := gitRun(t, bare, "show", "refs/heads/marketplace:.claude-plugin/marketplace.json")
				if got+"\n" != mpJSON(repo, newTag) {
					t.Errorf("pushed marketplace.json is %q", got)
				}
			} else if after != before {
				t.Fatalf("marketplace branch moved from %q to %q\n%s", before, after, out.String())
			}
			logb, _ := os.ReadFile(ghLog)
			ghCalls := string(logb)
			if tc.seedRepo == repo && tc.tagRef == "" {
				if ghCalls != "" {
					t.Errorf("gh was called for a tag the step must refuse: %s", ghCalls)
				}
			} else if tc.seedRepo == repo {
				for _, want := range []string{"api repos/o/r/git/ref/tags/" + seedTag + " ", "api repos/o/r/compare/" + prevSHA + "..." + newSHA + " "} {
					if tc.name == "named tag is annotated" && strings.Contains(want, "compare") {
						continue
					}
					if !strings.Contains(ghCalls, want) {
						t.Errorf("gh was not called with %q; calls:\n%s", want, ghCalls)
					}
				}
			} else if tc.seedRepo == "" && ghCalls != "" {
				t.Errorf("gh was called with no marketplace branch: %s", ghCalls)
			}
		})
	}
}
