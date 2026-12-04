package plugin

// PLUGIN-98 — the trust skill's two "already pinned" cases in step 2 each
// point at the optional wake line. PLUGIN-89 added both pointers; this test
// pins each one to its own paragraph inside step 2, so that an unrelated
// mention of the same words elsewhere in the file cannot satisfy it.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const wakePointer = "print the optional wake line as \"Optional: let this peer wake this session\" below describes, and stop."

func TestTrustSkillAlreadyPinnedPointers(t *testing.T) {
	root := repoRoot(t)
	rel := "plugins/agent-bus/skills/trust/SKILL.md"
	raw, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	skill := string(raw)

	// Scope to step 2: from its heading line to step 3's heading line.
	start := strings.Index(skill, "\n2. Show the user these fields from the output:")
	end := strings.Index(skill, "\n3. Ask the user to compare out of band.")
	if start < 0 || end < start {
		t.Fatalf("%s: step 2 / step 3 headings not found (start=%d end=%d)", rel, start, end)
	}
	step2 := skill[start:end]

	cases := []struct{ name, prefix string }{
		{
			"pinned, no second argument",
			"   If `pinned` is true and there is no second argument, tell the user the key is already pinned, ",
		},
		{
			"pinned, second argument equals fingerprint",
			"   If `pinned` is true and the second argument equals `fingerprint`, tell the user that this exact key is already pinned and nothing needs to be done, ",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var para []string
			for _, l := range strings.Split(step2, "\n") {
				if strings.HasPrefix(l, c.prefix) {
					para = append(para, l)
				}
			}
			if len(para) != 1 {
				t.Fatalf("%s: step 2 has %d paragraphs starting %q, want 1", rel, len(para), c.prefix)
			}
			if para[0] != c.prefix+wakePointer {
				t.Errorf("%s: step 2 paragraph %q is %q, want it to end with the wake-line pointer %q", rel, c.name, para[0], wakePointer)
			}
		})
	}
}
