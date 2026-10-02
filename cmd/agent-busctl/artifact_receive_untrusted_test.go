package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/client/artifact/gitadapter"
)

// fakeGitApply stands in for git on PATH. `git apply` (the check whose
// stderr becomes git.untrusted_output) prints a line carrying ESC/OSC, BEL,
// CR, TAB, a C1 CSI byte and a U+202E bidi override, then fails; every other
// subcommand runs the real git, whose absolute path replaces REALGIT.
const fakeGitApply = `#!/bin/sh
for a in "$@"; do
  if [ "$a" = "apply" ]; then
    printf 'error: \033[2J\033]0;owned\007FORGED\r\tok\302\233x\342\200\256evil\n' >&2
    exit 1
  fi
done
exec "REALGIT" "$@"
`

// TestArtifactReceiveJSONUntrustedOutputNeutralized is TUI-28's proof:
// artifact receive --json carries git.untrusted_output already passed
// through client.TerminalSafe(…, true), the same text the human form
// prints, so `jq -r .git.untrusted_output` cannot write a control
// character (LF excepted), a tab or a bidi/invisible codepoint to a
// terminal. It drives verifyGit against a real repository with a git whose
// apply check emits hostile stderr, and judges the field after a JSON round
// trip.
//
// gitadapter already replaces control bytes other than LF and TAB, and every
// non-ASCII byte, with '?' (git.go sanitize); this test pins the CLI's own
// neutralisation on top of that, and fails if the field differs at all from
// what TerminalSafe would print.
func TestArtifactReceiveJSONUntrustedOutputNeutralized(t *testing.T) {
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not available on PATH")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh not present; cannot run the fake git")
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
	mbox, err := gitadapter.GitFormatPatch(context.Background(), repo, "HEAD~1..HEAD", "HEAD~1")
	if err != nil {
		t.Fatal(err)
	}

	bin := t.TempDir()
	script := strings.Replace(fakeGitApply, "REALGIT", realGit, 1)
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	r := &artifactReceiver{ctx: context.Background(), verifyRepo: repo}
	var entry artifactReceiveEntry
	ok, err := r.verifyGit(&entry, gitadapter.MediaTypeGitPatch, mbox)
	if err != nil {
		t.Fatalf("verifyGit: %v", err)
	}
	if ok || entry.Git == nil {
		t.Fatalf("verifyGit ok=%v git=%+v; want a failed check with a report", ok, entry.Git)
	}
	b, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var round struct {
		Git struct {
			UntrustedOutput string `json:"untrusted_output"`
		} `json:"git"`
	}
	if err := json.Unmarshal(b, &round); err != nil {
		t.Fatal(err)
	}
	got := round.Git.UntrustedOutput
	if !strings.Contains(got, "FORGED") || !strings.Contains(got, "evil") {
		t.Fatalf("untrusted_output %q does not carry the fake git's output; the fixture did not run", got)
	}
	if safe := client.TerminalSafe(got, true); safe != got {
		t.Errorf("--json git.untrusted_output is not terminal-safe:\n got  %q\n safe %q", got, safe)
	}
	for _, c := range got {
		if c != '\n' && (c < 0x20 || c == 0x7f || (c >= 0x80 && c <= 0x9f) || client.IsBidiOrInvisible(c)) {
			t.Errorf("--json git.untrusted_output carries %U: %q", c, got)
		}
	}
}
