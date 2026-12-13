package plugin

// PLUGIN-139 — .github/workflows/plugin-release.yml builds the plugin zip, creates the GitHub
// Release and commits marketplace.json to the `marketplace` branch. The user's loop pushes local
// main to GitHub every 60 seconds, so the workflow goes live on the next commit; these rows pin
// its safety properties from the YAML text (stdlib only, no YAML parser: the assertions read the
// file line by line and the workflow is written in a plain block style that keeps that exact).

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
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
		// `go list -deps ./cmd/agent-busctl` at the time of writing: client, client/artifact,
		// client/artifact/gitadapter, cmd/agent-busctl. A new import under internal/ or another
		// top-level dir must be added to the paths filter and to this list.
		root := repoRoot(t)
		var imports []string
		err := filepath.Walk(filepath.Join(root, "cmd", "agent-busctl"), func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			src, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, m := range regexp.MustCompile(`"github\.com/dodgymike/agent-bus/([^"]+)"`).FindAllStringSubmatch(string(src), -1) {
				imports = append(imports, m[1])
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(imports) == 0 {
			t.Fatal("found no in-module import in cmd/agent-busctl; the check would be vacuous")
		}
		for _, imp := range imports {
			if imp != "client" && !strings.HasPrefix(imp, "client/") {
				t.Errorf("cmd/agent-busctl imports %s, which the paths filter (client/**) does not cover", imp)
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
}
