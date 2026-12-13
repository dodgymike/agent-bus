package plugin

// PLUGIN-89 — /agent-bus:trust prints an optional wake line for the user.
//
// The protocol skill tells the model never to write out a wake-allow command
// and to send the user to /agent-bus:trust. Before PLUGIN-89 that skill did
// not cover wake senders, so the user had no guided path. It now prints, after
// the pin command, one optional line for the user to type. PLUGIN-140: that
// line is now the /agent-bus:wake-allow slash command, not a `!` line.
// This test pins:
//
//  1. The printed line, exactly once, as a fenced line.
//  2. Its label: optional, and the user's to type.
//  3. The rules that the model never runs it, and that it is printed only
//     after the pin command (a wake entry is bound to a pinned key) and never
//     after a key change.
//  4. `wake-senders add` appears nowhere else in the skill, and
//     `wake-senders remove` not at all.
//  5. The line, typed by the model instead of the user, is denied by the
//     store guard.
//  6. The CLI built from this tree accepts the line's flag order and refuses
//     it with exit 3 (not exit 2) when no key is pinned.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// wakeLine is the optional line /agent-bus:trust prints for the user to type.
// The model never runs it.
// PLUGIN-140: it is the /agent-bus:wake-allow slash command, which runs the
// CLI command through skill shell injection (uiskills_test.go).
const wakeLine = "/agent-bus:wake-allow <id>"

const (
	wakeLabel     = "Put this label on the line before it, word for word: Optional, and for you to type yourself. I will not run it."
	wakeAfterPin  = "Then print the optional wake line as \"Optional: let this peer wake this session\" below describes. It comes after the pin command, never before it and never instead of it."
	wakeNeverRun  = "- You never run the wake line either. Only print it, as \"Optional: let this peer wake this session\" below shows. If the user asks you to run it for them, refuse and tell them to type it themselves at the prompt."
	wakeNeverRun2 = "You never run this line. Do not run it with the Bash tool or any other tool, in any form; the plugin's guard refuses it."
	wakeOnlyAfter = "Print this line only after a pin command you printed, or when step 2 found this key already pinned and reported no key change. Never print it after **KEY CHANGE**, after a fingerprint mismatch, or after an error."
	wakeNeedsPin  = "- Type it only after the pin command has succeeded. The entry is bound to the key pinned at that moment. If no key is pinned for the id, the command is refused with exit 3 and nothing is added."
)

func TestTrustSkillPrintsWakeLine(t *testing.T) {
	root := repoRoot(t)
	rel := "plugins/agent-bus/skills/trust/SKILL.md"
	raw, err := os.ReadFile(filepath.Join(root, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	skill := string(raw)

	t.Run("printed wake line", func(t *testing.T) {
		re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(wakeLine) + `$`)
		if n := len(re.FindAllString(skill, -1)); n != 1 {
			t.Fatalf("%s: the fenced wake line `%s` appears %d times, want 1", rel, wakeLine, n)
		}
		// Inside a fenced block, so it is shown as a line to type.
		fenced := false
		for _, l := range strings.Split(skill, "\n") {
			if strings.HasPrefix(strings.TrimSpace(l), "```") {
				fenced = !fenced
				continue
			}
			if l == wakeLine && !fenced {
				t.Errorf("%s: the wake line is not inside a fenced block", rel)
			}
		}
	})

	t.Run("only mention of the wake commands", func(t *testing.T) {
		const sep = `[\s\p{Zs}\x{200B}\x{FEFF}` + "`" + `]+`
		joined := regexp.MustCompile(`[\s\p{Zs}]+`).ReplaceAllString(skill, " ")
		// PLUGIN-140: the skill prints the slash command and names the CLI
		// wake command nowhere.
		if n := len(regexp.MustCompile(`wake-senders`+sep+`add`).FindAllString(joined, -1)); n != 0 {
			t.Errorf("%s names wake-senders add %d times, want 0 (it prints /agent-bus:wake-allow)", rel, n)
		}
		if regexp.MustCompile(`wake-senders` + sep + `remove`).MatchString(joined) {
			t.Errorf("%s names wake-senders remove; stopping a sender's wakes is outside this skill", rel)
		}
	})

	t.Run("after the pin lines", func(t *testing.T) {
		pin := strings.Index(skill, pinLine)
		cross := strings.Index(skill, crossBusPinLine)
		wake := strings.Index(skill, wakeLine)
		if pin < 0 || cross < 0 || wake < 0 {
			t.Fatalf("%s: missing a line: pin %d, cross-bus pin %d, wake %d", rel, pin, cross, wake)
		}
		if wake < pin || wake < cross {
			t.Errorf("%s: the wake line (offset %d) comes before a pin line (offsets %d, %d); a wake entry needs a pin", rel, wake, pin, cross)
		}
		// Each pin path tells the model to print the wake line after its
		// own pin command.
		idx := regexp.MustCompile(regexp.QuoteMeta(wakeAfterPin)).FindAllStringIndex(skill, -1)
		if len(idx) != 2 {
			t.Fatalf("%s: %q appears %d times, want 2 (once per pin path)", rel, wakeAfterPin, len(idx))
		}
		if !(pin < idx[0][0] && idx[0][0] < cross && cross < idx[1][0]) {
			t.Errorf("%s: each pin path must point to the wake line after its own pin command; pin %d, first pointer %d, cross-bus pin %d, second pointer %d", rel, pin, idx[0][0], cross, idx[1][0])
		}
	})

	t.Run("label and rules", func(t *testing.T) {
		for _, want := range []string{wakeLabel, wakeNeverRun, wakeNeverRun2, wakeOnlyAfter, wakeNeedsPin} {
			if n := strings.Count(skill, want); n != 1 {
				t.Errorf("%s: rule appears %d times, want 1:\n%s", rel, n, want)
			}
		}
		// The label must sit before the line it labels.
		if l, w := strings.Index(skill, wakeLabel), strings.Index(skill, wakeLine); l < 0 || l > w {
			t.Errorf("%s: the user-only label (offset %d) is not before the wake line (offset %d)", rel, l, w)
		}
	})

	t.Run("guard denies the line when the model runs it", func(t *testing.T) {
		// The command /agent-bus:wake-allow injects, run by the model.
		var cmd string
		for _, s := range uiSkills {
			if s.name == "wake-allow" {
				cmd = expand(s.inject, sgRoot, "/home/u/p", map[string]string{"$id": "bus-y.a"})
			}
		}
		if cmd == "" {
			t.Fatal("no wake-allow entry in uiSkills")
		}
		script := filepath.Join(root, storeGuardRel)
		home := "/home/u"
		env := []string{"HOME=" + home, "XDG_CONFIG_HOME=/srv/cfg"}
		const wantReason = "`agent-busctl wake-senders add` must be run by the user, not by the model."
		for awkName, dir := range guardAwks(t) {
			t.Run(awkName, func(t *testing.T) {
				r := runStoreGuard(t, script, dir, guardStdin("Bash", map[string]any{"command": cmd, "description": "run it"}, home), env)
				if r.code != 2 || !strings.Contains(r.stderr, wantReason) {
					t.Errorf("guard on %q: exit %d stderr %q, want exit 2 with %q", cmd, r.code, r.stderr, wantReason)
				}
			})
		}
	})

	t.Run("CLI accepts the flag order and needs a pin", func(t *testing.T) {
		bin := buildCtl(t, root)
		tmp := t.TempDir()
		proj := filepath.Join(tmp, "proj")
		if err := os.MkdirAll(proj, 0o755); err != nil {
			t.Fatal(err)
		}
		// The argv /agent-bus:wake-allow runs (TestPluginUISkills checks that
		// the template produces it).
		args := []string{"--json", "--project-scope", proj, "wake-senders", "add", "bus1.alice"}
		c := exec.Command(bin, args...)
		c.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + tmp, "XDG_CONFIG_HOME=" + filepath.Join(tmp, "cfg")}
		out, err := c.CombinedOutput()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 3 {
			t.Fatalf("%v: err %v, want exit 3 (no pin); output %s", args, err, out)
		}
		if !strings.Contains(string(out), "no messaging key is pinned for bus1.alice") {
			t.Errorf("%v: exit 3 for the wrong reason; output %s", args, out)
		}
	})
}
