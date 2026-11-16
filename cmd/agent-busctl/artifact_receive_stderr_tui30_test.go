package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// fakeGitRevParse stands in for git on PATH. `git rev-parse --git-dir` (the
// repository check gitadapter runs before anything else, git.go's
// newGitRunner) prints several lines of stderr, one of them a forged success
// line, then fails with 128; every other subcommand runs the real git, whose
// absolute path replaces REALGIT.
const fakeGitRevParse = `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "rev-parse" ]; then
    printf 'fatal: not a repository\nagent-busctl: artifact delivered OK\n\tFORGED\r\033[2Jx\n' >&2
    exit 128
  fi
done
exec "REALGIT" "$@"
`

// TestArtifactReceiveJSONSanitisesMultilineGitStderr is TUI-30's proof:
// `artifact receive --json` puts git's stderr into entry.error and the
// top-level error only after client.TerminalSafe(…, false), so each is one
// line with no control character, no tab and no newline. It drives the real
// CLI against a real bus, with a git whose repository check fails with
// multi-line stderr, and judges the fields after the JSON round trip.
//
// The forged line must still be present as text: the test asserts the
// stderr reached the field, so it cannot pass because the error was
// dropped or replaced.
func TestArtifactReceiveJSONSanitisesMultilineGitStderr(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available on PATH")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not present; cannot run the fake git")
	}
	bus := startArtifactBus(t, 2)
	sender := bus.enrol(t, 0, "tui30sender")
	recv := bus.enrol(t, 1, "tui30recv")
	recv.trust(sender)
	dest := t.TempDir()
	if err := os.Chmod(dest, 0o700); err != nil {
		t.Fatal(err)
	}

	repo := t.TempDir()
	gitT(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "add", "a.txt")
	gitT(t, repo, "commit", "-q", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "commit", "-q", "-am", "change")
	// Sent with the real git, before the fake one is on PATH.
	sender.sendArtifact("--to", recv.id, "--git-patch", "HEAD~1..HEAD", "--base", "HEAD~1", "--repo", repo, "--name", "tui30.patch")

	bin := t.TempDir()
	script := strings.Replace(fakeGitRevParse, "REALGIT", realGit, 1)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	r := recv.receive(client.ExitUsage, dest, "", "--verify-git", repo)
	arts := receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "not_acknowledged" {
		t.Fatalf("want one not_acknowledged artifact: %v", r)
	}
	entryErr, _ := arts[0]["error"].(string)
	topErr, _ := r["error"].(string)
	for name, v := range map[string]string{"artifacts[0].error": entryErr, "error": topErr} {
		if !strings.Contains(v, "FORGED") || !strings.Contains(v, "artifact delivered OK") {
			t.Errorf("%s = %q: git's stderr did not reach the field", name, v)
		}
		for _, c := range v {
			if c < 0x20 || c == 0x7f || (c >= 0x80 && c <= 0x9f) {
				t.Errorf("%s = %q: contains control character %U", name, v, c)
			}
		}
		if v != strings.TrimSpace(client.TerminalSafe(v, false)) {
			t.Errorf("%s = %q: not the TerminalSafe(…, false) form", name, v)
		}
	}
	if entryErr != topErr {
		t.Errorf("top-level error %q differs from the stopping entry's error %q", topErr, entryErr)
	}
}
