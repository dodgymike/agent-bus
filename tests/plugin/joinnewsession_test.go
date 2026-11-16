package plugin

// PLUGIN-75-FU-JOIN-NEWSESSION — after a successful enrolment, /agent-bus:join
// tells the user to start a new Claude Code session. env.sh exports
// AGENT_BUS_IDENTITY only at SessionStart, so bus commands run through Bash in
// the current session, including the wake read, do not select the new identity.
// The hooks pass --project-scope and are unaffected (DECISIONS.md,
// PLUGIN-75-FU-JOIN-NEWSESSION, 2026-11-16).

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const joinNewSessionLine = "5. Tell the user to start a new Claude Code session now. The bus commands that run through Bash, including the wake read, choose this identity only when a session starts, so the current session keeps using the old selection until then."

func TestJoinSkillTellsUserToStartNewSession(t *testing.T) {
	root := repoRoot(t)
	rel := "plugins/agent-bus/skills/join/SKILL.md"
	raw, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	skill := string(raw)
	if n := strings.Count(skill, joinNewSessionLine); n != 1 {
		t.Fatalf("%s has the new-session line %d times, want 1:\n%s", rel, n, joinNewSessionLine)
	}
	// The line belongs to the success path: after step 4, before the failure section.
	i := strings.Index(skill, joinNewSessionLine)
	if s4 := strings.Index(skill, "\n4. Tell the user the fully qualified"); s4 < 0 || s4 > i {
		t.Errorf("%s: the new-session step must come after step 4", rel)
	}
	if f := strings.Index(skill, "## If a step fails"); f < 0 || f < i {
		t.Errorf("%s: the new-session step must come before `## If a step fails`", rel)
	}
}
