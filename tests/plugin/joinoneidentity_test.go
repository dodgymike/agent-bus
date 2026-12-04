package plugin

// PLUGIN-100 — /agent-bus:join says up front that a project directory holds one
// identity per bus, and that a second agent from the same repository needs a
// separate directory such as a git worktree.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const joinOneIdentityLine = "A project directory holds one identity per bus."

const joinSecondAgentLine = "To\nrun a second agent on the same bus from the same repository, join from a\nseparate directory, such as a git worktree."

func TestJoinSkillSaysOneIdentityPerBus(t *testing.T) {
	root := repoRoot(t)
	rel := "plugins/agent-bus/skills/join/SKILL.md"
	raw, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	skill := string(raw)
	for _, line := range []string{joinOneIdentityLine, joinSecondAgentLine} {
		if n := strings.Count(skill, line); n != 1 {
			t.Fatalf("%s has %q %d times, want 1", rel, line, n)
		}
	}
	// Up front: before the invite rules and the steps.
	i := strings.Index(skill, joinOneIdentityLine)
	if r := strings.Index(skill, "## Rules for the invite"); r < 0 || i > r {
		t.Errorf("%s: the one-identity-per-bus statement must come before `## Rules for the invite`", rel)
	}
	// The exit-2 failure line names the remedy too.
	if !strings.Contains(skill, "- Exit 2: bad usage. Report the error. If it says this store already holds an identity on the bus") {
		t.Errorf("%s: the exit 2 failure line does not explain the one-identity-per-bus refusal", rel)
	}
}
