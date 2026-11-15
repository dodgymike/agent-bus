package plugin

// PLUGIN-16 — the user-invoked skills /agent-bus:join, /agent-bus:send and
// /agent-bus:inbox.
//
// These skills are control text. This test pins:
//
//  1. Frontmatter: only allow-listed keys, no YAML lists or nested values,
//     `name` equal to the directory, a description, and
//     `disable-model-invocation: true` (the model cannot start them).
//  2. allowed-tools: no skill has it, send included. A pre-approval of
//     `Bash(agent-busctl send *)` also approves `send --file <any path>` in
//     a turn whose context may hold peer messages, so every send keeps the
//     Bash permission prompt (DECISIONS.md, PLUGIN-16, 2026-11-15).
//  3. Forbidden text: the operator CLI, the broadcast subcommand, curl, and
//     the unbuilt --hook-context flag.
//  4. Every agent-busctl invocation uses the project store via
//     --project-scope '${CLAUDE_PROJECT_DIR}'. Claude Code substitutes that
//     placeholder in the skill body; the CLAUDE_PROJECT_DIR environment
//     variable is NOT set for Bash-tool commands, so "$CLAUDE_PROJECT_DIR"
//     would expand to empty and is refused here.
//  5. join redeems the invite with --invite-file and checks the result with
//     whoami --verify.
//  6. Every command, subcommand and flag named exists in the CLI built from
//     this tree (same parse as TestPluginSkillSafetyRules).

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var userSkills = []string{"join", "send", "inbox"}

const projectScopeArg = "--project-scope '${CLAUDE_PROJECT_DIR}'"

// userSkillForbidden is matched case-insensitively.
var userSkillForbidden = []string{
	"agent-bus operator",
	"broadcast",
	"curl",
	"--hook-context",      // PLUGIN-28, not on main
	"$CLAUDE_PROJECT_DIR", // env var is unset in Bash; use ${CLAUDE_PROJECT_DIR}
	"\"${CLAUDE_PROJECT_DIR}\"",
}

func frontmatter(t *testing.T, rel, skill string) (string, []string) {
	t.Helper()
	if !strings.HasPrefix(skill, "---\n") {
		t.Fatalf("%s does not start with YAML frontmatter", rel)
	}
	end := strings.Index(skill[4:], "\n---\n")
	if end < 0 {
		t.Fatalf("%s frontmatter is not closed", rel)
	}
	fm := skill[4 : 4+end]
	return fm, strings.Split(fm, "\n")
}

func TestPluginUserSkills(t *testing.T) {
	root := repoRoot(t)
	skills := map[string]string{}
	for _, name := range userSkills {
		rel := "plugins/agent-bus/skills/" + name + "/SKILL.md"
		raw, err := os.ReadFile(filepath.Join(root, rel))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		skills[name] = string(raw)
	}

	allowedKeys := map[string]bool{
		"name": true, "description": true, "disable-model-invocation": true,
		"argument-hint": true,
	}
	keyLine := regexp.MustCompile(`^([a-z][a-z-]*):(.*)$`)

	for _, name := range userSkills {
		name, skill := name, skills[name]
		rel := "plugins/agent-bus/skills/" + name + "/SKILL.md"

		t.Run(name+"/frontmatter", func(t *testing.T) {
			_, lines := frontmatter(t, rel, skill)
			keys := map[string]string{}
			for _, l := range lines {
				m := keyLine.FindStringSubmatch(l)
				if m == nil {
					t.Errorf("%s: frontmatter line is not a single `key: value`: %q", rel, l)
					continue
				}
				if !allowedKeys[m[1]] {
					t.Errorf("%s: frontmatter key %q is not on the allow-list", rel, m[1])
				}
				if _, dup := keys[m[1]]; dup {
					t.Errorf("%s: frontmatter key %q appears twice", rel, m[1])
				}
				keys[m[1]] = l
			}
			if keys["name"] != "name: "+name {
				t.Errorf("%s: want `name: %s`, got %q", rel, name, keys["name"])
			}
			if !regexp.MustCompile(`^description: \S`).MatchString(keys["description"]) {
				t.Errorf("%s: no description", rel)
			}
			if keys["disable-model-invocation"] != "disable-model-invocation: true" {
				t.Errorf("%s: want `disable-model-invocation: true`, got %q", rel, keys["disable-model-invocation"])
			}
		})

		// No skill pre-approves a tool, send included: every send keeps the
		// Bash permission prompt. allowed-tools is also off the frontmatter
		// key allow-list above.
		t.Run(name+"/no allowed-tools", func(t *testing.T) {
			if strings.Contains(strings.ToLower(skill), "allowed-tools") {
				t.Errorf("%s mentions allowed-tools; no user skill may grant a tool", rel)
			}
		})

		t.Run(name+"/forbidden text", func(t *testing.T) {
			low := strings.ToLower(skill)
			for _, bad := range userSkillForbidden {
				if strings.Contains(low, strings.ToLower(bad)) {
					t.Errorf("%s contains %q", rel, bad)
				}
			}
		})

		t.Run(name+"/project scope", func(t *testing.T) {
			calls := invocations(skill)
			if len(calls) == 0 {
				t.Fatalf("%s: no agent-busctl invocations in code spans or blocks", rel)
			}
			for _, c := range calls {
				f := strings.Fields(c)
				if len(f) < 3 || f[1] == "help" {
					continue // a bare command name in prose, not a command line
				}
				if !strings.Contains(c, projectScopeArg) {
					t.Errorf("%s: `%s` does not pass %s", rel, c, projectScopeArg)
				}
			}
		})
	}

	t.Run("join/invite handling", func(t *testing.T) {
		calls := strings.Join(invocations(skills["join"]), "\n")
		for _, want := range []*regexp.Regexp{
			regexp.MustCompile(`(?m)^agent-busctl enrol .*--invite-file '<invite-file>'`),
			regexp.MustCompile(`(?m)^agent-busctl whoami --verify `),
		} {
			if !want.MatchString(calls) {
				t.Errorf("join has no invocation matching %s; have:\n%s", want, calls)
			}
		}
		// Reading or printing the invite would put the bearer credential in
		// the transcript and in argv.
		for _, bad := range []string{"cat ", "--invite-file -"} {
			if strings.Contains(skills["join"], bad) {
				t.Errorf("join contains %q", bad)
			}
		}
	})

	t.Run("send/only send", func(t *testing.T) {
		for _, c := range invocations(skills["send"]) {
			f := strings.Fields(c)
			if len(f) >= 3 && f[1] == "send" {
				for _, bad := range []string{"--file", "--stdin", "--to "} {
					if strings.Contains(c, bad) {
						t.Errorf("send: `%s` uses %s; the body is the user's text only, to one recipient", c, bad)
					}
				}
			}
		}
	})

	t.Run("commands and flags exist", func(t *testing.T) {
		bin := buildCtl(t, root)
		rootHelp := helpText(t, bin, "--help")
		known := map[string]bool{}
		for _, n := range section(rootHelp, "COMMANDS") {
			known[n] = true
		}
		for _, must := range []string{"send", "enrol", "inbox", "whoami"} {
			if !known[must] {
				t.Fatalf("command list parsed from `agent-busctl --help` lacks %q; parsed %v", must, known)
			}
		}
		checked := 0
		for _, name := range userSkills {
			skill := skills[name]
			for _, m := range namedCmd.FindAllStringSubmatch(skill, -1) {
				if !known[m[1]] {
					t.Errorf("%s names `agent-busctl %s`, which is not a command of the CLI at this tree", name, m[1])
				}
			}
			for _, call := range invocations(skill) {
				f := strings.Fields(call)
				if len(f) < 2 || !known[f[1]] {
					continue
				}
				cmdHelp := helpText(t, bin, f[1], "--help")
				for _, tok := range f[2:] {
					fl := flagTok.FindString(tok)
					if fl == "" {
						continue
					}
					checked++
					if !regexp.MustCompile(regexp.QuoteMeta(fl) + `([^a-z0-9-]|$)`).MatchString(cmdHelp + rootHelp) {
						t.Errorf("%s: `%s`: flag %s is not in `agent-busctl %s --help` or the global flags", name, call, fl, f[1])
					}
				}
			}
		}
		if checked < 8 {
			t.Fatalf("only %d flags checked across the user skills; the parse found too little", checked)
		}
	})
}
