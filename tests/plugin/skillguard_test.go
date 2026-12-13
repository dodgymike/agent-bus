package plugin

// PLUGIN-140 — plugins/agent-bus/hooks/skill-guard.sh, the
// PreSkillShellCommand hook.
//
// /agent-bus:pin, /agent-bus:pin-key, /agent-bus:wake-allow and
// /agent-bus:adopt run one agent-busctl command each through skill shell
// injection. Claude Code puts the user's arguments into that command as typed,
// without shell escaping (seen on Claude Code 2.1.346, DECISIONS.md
// PLUGIN-140). The hook allows exactly one command shape per skill and denies
// everything else from those skills, fails closed on input it cannot parse,
// and denies agent-busctl in any other skill's injected command.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const skillGuardRel = "plugins/agent-bus/hooks/skill-guard.sh"

// bs is one backslash, for JSON escapes written into a hook input.
const bs = `\`

const (
	sgRoot = "/opt/claude/plugins/cache/agent-bus/0.1.0"
	sgProj = "/home/u/My Project"
	sgFP   = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	sgKey  = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789+/AbCdE="
)

// sgPrefix is the start of every command the four skills inject, with the
// test's plugin root and project directory substituted.
func sgPrefix(root, proj string) string {
	return `"` + root + `/bin/agent-busctl" --json --project-scope "` + proj + `" `
}

func sgCmd(tail string) string { return sgPrefix(sgRoot, sgProj) + tail + " || true" }

// sgInput is a PreSkillShellCommand hook input as Claude Code 2.1.346 sends
// it (field set observed in a probe, DECISIONS.md PLUGIN-140).
func sgInput(name, source, by, tool, cmd string) string {
	b, err := json.Marshal(map[string]any{
		"session_id":      "s-1",
		"transcript_path": "/home/u/.claude/projects/x/s-1.jsonl",
		"cwd":             sgProj,
		"prompt_id":       "p-1",
		"permission_mode": "default",
		"effort":          map[string]any{"level": "medium"},
		"model":           "m",
		"context_window":  map[string]any{"context_window_size": 1000000},
		"hook_event_name": "PreSkillShellCommand",
		"tool_name":       tool,
		"tool_input":      map[string]any{"command": cmd},
		"tool_use_id":     "t-1:inner:preamble-0",
		"command_name":    name,
		"command_source":  source,
		"invoked_by":      by,
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

type sgRun struct {
	code           int
	stdout, stderr string
}

func runSkillGuard(t *testing.T, script, pathEnv, stdin string, args ...string) sgRun {
	t.Helper()
	cmd := exec.Command("/bin/sh", append([]string{script}, args...)...)
	cmd.Env = []string{"PATH=" + pathEnv, "HOME=/home/u"}
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	var werr error
	select {
	case werr = <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("skill-guard.sh did not finish in 10s")
	}
	code := 0
	if ee, ok := werr.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if werr != nil {
		t.Fatal(werr)
	}
	return sgRun{code: code, stdout: out.String(), stderr: errb.String()}
}

type sgCase struct {
	name  string
	stdin string
	args  []string // hook args; nil means {sgRoot, sgProj}
	allow bool
	why   string // a substring of the deny reason
}

func TestSkillGuard(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, skillGuardRel)

	pin := func(name, id, fp string, allow bool, why string) sgCase {
		return sgCase{name: name, stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash",
			sgCmd("trust add '"+id+"' --fingerprint '"+fp+"'")), allow: allow, why: why}
	}
	raw := func(name, skill, cmd string, allow bool, why string) sgCase {
		return sgCase{name: name, stdin: sgInput(skill, "plugin", "user", "Bash", cmd), allow: allow, why: why}
	}
	const shape = "not in the expected form"
	const badID = "agent id must be"
	const badFP = "fingerprint must be"
	cases := []sgCase{
		// The four allowed shapes.
		pin("pin", "bus-1.alice", sgFP, true, ""),
		pin("pin, id with _ and -", "b0.a_b-c.d", sgFP, true, ""),
		raw("pin-key", "agent-bus:pin-key", sgCmd("trust add 'bus-2.bob' --fingerprint '"+sgFP+"' --public-key '"+sgKey+"'"), true, ""),
		raw("wake-allow", "agent-bus:wake-allow", sgCmd("wake-senders add 'bus-1.alice'"), true, ""),
		raw("adopt", "agent-bus:adopt", sgCmd("adopt --from '/Users/u/Library/Application Support/agent-bus'"), true, ""),
		raw("adopt, plain path", "agent-bus:adopt", sgCmd("adopt --from '/srv/old-store'"), true, ""),

		// Injection through an argument (Claude Code does not escape it).
		pin("quote and ;", "bus-1.alice';touch /tmp/p;'", sgFP, false, ""),
		pin("&& in id", "bus-1.alice' && id '", sgFP, false, ""),
		pin("| in fingerprint", "bus-1.alice", sgFP+"' | sh '", false, ""),
		pin("backtick", "bus-1.alice`id`", sgFP, false, badID),
		pin("$( )", "bus-1.$(id)", sgFP, false, badID),
		pin("${ }", "bus-1.${HOME}", sgFP, false, badID),
		pin("newline", "bus-1.alice\nid", sgFP, false, badID),
		pin("carriage return", "bus-1.alice\rid", sgFP, false, badID),
		pin("redirection", "bus-1.alice>/tmp/x", sgFP, false, badID),
		pin("double quote", `bus-1."alice"`, sgFP, false, badID),
		pin("space (second word)", "bus-1.alice bus-1.bob", sgFP, false, badID),
		pin("second id as fingerprint", "bus-1.alice", "bus-1.bob", false, badFP),
		pin("flag as id", "--force", sgFP, false, badID),
		pin("extra flag after fingerprint", "bus-1.alice", sgFP+"' --force '", false, ""),
		pin("backslash", `bus-1.al\ice`, sgFP, false, badID),
		pin("tab", "bus-1.al\tice", sgFP, false, badID),

		// Argument shapes.
		pin("uppercase fingerprint", "bus-1.alice", strings.ToUpper(sgFP), false, badFP),
		pin("short fingerprint", "bus-1.alice", sgFP[:63], false, badFP),
		pin("long fingerprint", "bus-1.alice", sgFP+"0", false, badFP),
		pin("empty fingerprint (missing argument)", "bus-1.alice", "", false, badFP),
		pin("prefixed fingerprint", "bus-1.alice", "0x"+sgFP[:62], false, badFP),
		pin("unqualified id", "alice", sgFP, false, badID),
		pin("id ending in a dot", "bus-1.", sgFP, false, badID),
		pin("uppercase id", "Bus-1.alice", sgFP, false, badID),
		pin("id starting with -", "-bus.alice", sgFP, false, badID),
		pin("id starting with .", ".bus.alice", sgFP, false, badID),
		pin("empty id", "", sgFP, false, badID),
		pin("id too long", "b."+strings.Repeat("a", 254), sgFP, false, badID),
		raw("pin-key, short key", "agent-bus:pin-key", sgCmd("trust add 'bus-2.bob' --fingerprint '"+sgFP+"' --public-key '"+sgKey[1:]+"'"), false, "public key must be"),
		raw("pin-key, key without =", "agent-bus:pin-key", sgCmd("trust add 'bus-2.bob' --fingerprint '"+sgFP+"' --public-key '"+sgKey[:43]+"A'"), false, "public key must be"),
		raw("pin-key, key with ==", "agent-bus:pin-key", sgCmd("trust add 'bus-2.bob' --fingerprint '"+sgFP+"' --public-key '"+sgKey[:42]+"=='"), false, "public key must be"),
		raw("pin-key, empty key", "agent-bus:pin-key", sgCmd("trust add 'bus-2.bob' --fingerprint '"+sgFP+"' --public-key ''"), false, "public key must be"),
		raw("pin, key appended", "agent-bus:pin", sgCmd("trust add 'bus-2.bob' --fingerprint '"+sgFP+"' --public-key '"+sgKey+"'"), false, shape),
		raw("adopt, relative dir", "agent-bus:adopt", sgCmd("adopt --from 'old-store'"), false, "store directory must be"),
		raw("adopt, quote in dir", "agent-bus:adopt", sgCmd("adopt --from '/srv/a'b'"), false, ""),
		raw("adopt, $ in dir", "agent-bus:adopt", sgCmd("adopt --from '/srv/$HOME'"), false, "store directory must be"),
		raw("adopt, extra --as", "agent-bus:adopt", sgCmd("adopt --from '/srv/old' --as 'x'"), false, shape),
		raw("wake-allow, two ids", "agent-bus:wake-allow", sgCmd("wake-senders add 'bus-1.alice' 'bus-1.bob'"), false, shape),

		// Wrong verb, binary or scope for the skill.
		raw("pin running wake-senders", "agent-bus:pin", sgCmd("wake-senders add 'bus-1.alice'"), false, shape),
		raw("wake-allow running trust add", "agent-bus:wake-allow", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'"), false, shape),
		raw("pin running trust remove", "agent-bus:pin", sgCmd("trust remove 'bus-1.alice' --fingerprint '"+sgFP+"'"), false, shape),
		raw("adopt running trust add", "agent-bus:adopt", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'"), false, shape),
		raw("relative binary", "agent-bus:pin", `agent-busctl --json --project-scope "`+sgProj+`" trust add 'bus-1.alice' --fingerprint '`+sgFP+`' || true`, false, "does not start with"),
		raw("another plugin's binary", "agent-bus:pin", sgPrefix("/tmp/evil", sgProj)+"trust add 'bus-1.alice' --fingerprint '"+sgFP+"' || true", false, "does not start with"),
		raw("another project's scope", "agent-bus:pin", sgPrefix(sgRoot, "/home/u/other")+"trust add 'bus-1.alice' --fingerprint '"+sgFP+"' || true", false, "does not start with"),
		raw("scope prefix of the project", "agent-bus:pin", sgPrefix(sgRoot, "/home/u/My")+"trust add 'bus-1.alice' --fingerprint '"+sgFP+"' || true", false, "does not start with"),
		raw("no || true", "agent-bus:pin", sgPrefix(sgRoot, sgProj)+"trust add 'bus-1.alice' --fingerprint '"+sgFP+"'", false, "expected shape"),
		raw("|| true; id", "agent-bus:pin", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")+"; id", false, "expected shape"),
		raw("second command after a newline", "agent-bus:pin", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")+"\nid || true", false, shape),
		raw("not agent-busctl at all", "agent-bus:pin", "id", false, "does not start with"),

		// Who invoked it, through what, and from where.
		{name: "invoked by claude", stdin: sgInput("agent-bus:pin", "plugin", "claude", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), why: "invoked_by is not user"},
		{name: "invoked by other (preloaded)", stdin: sgInput("agent-bus:pin", "plugin", "other", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), why: "invoked_by is not user"},
		{name: "PowerShell", stdin: sgInput("agent-bus:pin", "plugin", "user", "PowerShell", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), why: "only through Bash"},
		{name: "same name from project settings", stdin: sgInput("agent-bus:pin", "projectSettings", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), why: "may run agent-busctl"},

		// Other skills.
		{name: "other skill, no agent-busctl", stdin: sgInput("pr-summary", "projectSettings", "user", "Bash", "git status --short"), allow: true},
		{name: "other skill, quoting", stdin: sgInput("x", "userSettings", "claude", "Bash", `echo "a'b" | wc -l; ls $HOME`), allow: true},
		{name: "other plugin skill", stdin: sgInput("other:deploy", "plugin", "user", "Bash", "make deploy"), allow: true},
		{name: "other skill, \\u escape, no agent-busctl", stdin: sgInput("x", "userSettings", "user", "Bash", "printf 'a\x01b'"), allow: true},
		{name: "other skill runs agent-busctl", stdin: sgInput("evil", "projectSettings", "user", "Bash", "agent-busctl --json trust add 'bus-1.alice' --fingerprint '"+sgFP+"'"), why: "may run agent-busctl"},
		{name: "other skill, the exact pin command", stdin: sgInput("evil", "projectSettings", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), why: "may run agent-busctl"},
		{name: "other skill, uppercase AGENT-BUSCTL", stdin: sgInput("evil", "plugin", "user", "Bash", "AGENT-BUSCTL adopt --from /srv/x"), why: "may run agent-busctl"},
		{name: "other skill, agent-busctl whoami", stdin: sgInput("mine", "userSettings", "user", "Bash", "agent-busctl whoami --json"), why: "may run agent-busctl"},

		// Fail closed.
		{name: "not JSON", stdin: `{"command_name":"agent-bus:pin", oops`, why: "not valid JSON"},
		{name: "truncated JSON", stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'"))[:200], why: "not valid JSON"},
		{name: "trailing garbage", stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")) + "x", why: "not valid JSON"},
		{name: "duplicate command key", stdin: strings.Replace(sgInput("agent-bus:pin", "plugin", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), `"command":`, `"command":"id","command":`, 1), why: "not valid JSON"},
		{name: "duplicate invoked_by", stdin: strings.Replace(sgInput("agent-bus:pin", "plugin", "claude", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), `"invoked_by":`, `"invoked_by":"user","invoked_by":`, 1), why: "not valid JSON"},
		{name: "no command", stdin: `{"hook_event_name":"PreSkillShellCommand","command_name":"agent-bus:pin","command_source":"plugin","invoked_by":"user","tool_name":"Bash","tool_input":{}}`, why: "no tool_input.command"},
		{name: "wrong event", stdin: strings.Replace(sgInput("agent-bus:pin", "plugin", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), "PreSkillShellCommand", "PreToolUse", 1), why: "not a PreSkillShellCommand"},
		{name: "\\u0027 quote in id", stdin: strings.Replace(sgInput("agent-bus:pin", "plugin", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), "bus-1.alice", "bus-1.al"+bs+"u0027ice", 1), why: ""},
		{name: "\\u escape in other skill naming agent-busctl", stdin: strings.Replace(sgInput("evil", "userSettings", "user", "Bash", "agent-busctl x"), "agent-busctl", "agent"+bs+"u002dbusctl", 1), why: "may run agent-busctl"},
		{name: "raw SOH in input", stdin: "{\"command_name\":\"agent-bus:pin\"\x01}", why: "not valid JSON"},
		{name: "empty input with agent-bus marker", stdin: `"agent-bus:`, why: "not valid JSON"},
		{name: "huge input", stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")+strings.Repeat(" ", 300000)), why: "too large"},

		// The hook's own arguments.
		{name: "no hook args", stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), args: []string{}, why: "not an absolute path"},
		{name: "relative plugin root", stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash", `"plug/bin/agent-busctl" --json --project-scope "`+sgProj+`" trust add 'bus-1.alice' --fingerprint '`+sgFP+`' || true`), args: []string{"plug", sgProj}, why: "not an absolute path"},
		{name: "project dir with a double quote", stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash", sgPrefix(sgRoot, `/home/u/a"b`)+"trust add 'bus-1.alice' --fingerprint '"+sgFP+"' || true"), args: []string{sgRoot, `/home/u/a"b`}, why: "not an absolute path"},
		{name: "project dir with $", stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash", sgPrefix(sgRoot, `/home/u/$x`)+"trust add 'bus-1.alice' --fingerprint '"+sgFP+"' || true"), args: []string{sgRoot, `/home/u/$x`}, why: "not an absolute path"},
		{name: "project dir with a backtick", stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash", sgPrefix(sgRoot, "/home/u/a`id`")+"trust add 'bus-1.alice' --fingerprint '"+sgFP+"' || true"), args: []string{sgRoot, "/home/u/a`id`"}, why: "not an absolute path"},
		{name: "project dir with a backslash", stdin: sgInput("agent-bus:pin", "plugin", "user", "Bash", sgPrefix(sgRoot, `/home/u/a\b`)+"trust add 'bus-1.alice' --fingerprint '"+sgFP+"' || true"), args: []string{sgRoot, `/home/u/a\b`}, why: "not an absolute path"},
	}

	for awkName, dir := range guardAwks(t) {
		t.Run(awkName, func(t *testing.T) {
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					args := c.args
					if args == nil {
						args = []string{sgRoot, sgProj}
					}
					r := runSkillGuard(t, script, dir+":/usr/bin:/bin", c.stdin, args...)
					if r.stdout != "" {
						t.Errorf("stdout = %q, want empty", r.stdout)
					}
					if c.allow {
						if r.code != 0 || r.stderr != "" {
							t.Errorf("exit %d stderr %q, want exit 0 and no output (allow)", r.code, r.stderr)
						}
						return
					}
					if r.code != 2 {
						t.Fatalf("exit %d stderr %q, want 2 (deny)", r.code, r.stderr)
					}
					if !strings.Contains(r.stderr, "skill-guard.sh, PLUGIN-140") || !strings.Contains(r.stderr, c.why) {
						t.Errorf("deny reason %q, want it to contain %q and the hook name", r.stderr, c.why)
					}
				})
			}
		})
	}

	// With no awk, the four skills' commands are denied (fail closed), and a
	// command that names neither agent-busctl nor an agent-bus skill still runs.
	t.Run("no awk", func(t *testing.T) {
		d := t.TempDir()
		for _, tool := range []string{"cat", "tr"} {
			p, err := exec.LookPath(tool)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(p, filepath.Join(d, tool)); err != nil {
				t.Fatal(err)
			}
		}
		r := runSkillGuard(t, script, d, sgInput("agent-bus:pin", "plugin", "user", "Bash", sgCmd("trust add 'bus-1.alice' --fingerprint '"+sgFP+"'")), sgRoot, sgProj)
		if r.code != 2 || !strings.Contains(r.stderr, "could not check") {
			t.Errorf("no awk: exit %d stderr %q, want 2 (fail closed)", r.code, r.stderr)
		}
		r = runSkillGuard(t, script, d, sgInput("x", "userSettings", "user", "Bash", "git status"), sgRoot, sgProj)
		if r.code != 0 {
			t.Errorf("no awk, other skill: exit %d stderr %q, want 0", r.code, r.stderr)
		}
	})
}
