package plugin

// SIGN-9-FU-DOC-TWINS: since SIGN-9, Client.Read verifies received messages
// against the sender's pinned key. These phrases claimed the opposite and
// must not reappear in the files that carried them.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNoStaleUnverifiedSignatureClaims(t *testing.T) {
	root := repoRoot(t)
	stale := []string{
		"recipients CANNOT verify message signatures",
		"does not verify message signatures",
		"which recipients cannot yet verify",
		"Nothing verifies signatures on the read path",
		"recipient\ncannot verify either today",
		"verification is not wired into `client.Read`",
	}
	files := []string{
		"PROTOCOL.md", "CONTRACTS-AGENT.md", "CONTRACTS-HTTP.md", "CLAUDE.md", "AGENTS.md",
		"plugins/agent-bus/skills/agent-bus/SKILL.md", "plugins/agent-bus/skills/inbox/SKILL.md",
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(root, f))
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range stale {
			if strings.Contains(string(b), s) {
				t.Errorf("%s still contains stale claim %q", f, s)
			}
		}
	}
}
