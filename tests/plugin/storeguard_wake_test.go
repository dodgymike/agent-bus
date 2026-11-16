package plugin

// PLUGIN-70-FU-GUARD-WAKE-SENDERS — store-guard.sh denies a model-run
// `agent-busctl wake-senders add` and `wake-senders remove`, and still allows
// `wake-senders list`.
//
// The forms match the `trust add` rows in storeguard_test.go (global flags,
// the quoted plugin path, a path to the binary, chained commands, PowerShell
// .exe), plus env-assignment prefixes. The verb must come directly after
// `wake-senders`: the CLI refuses a flag between them
// (PLUGIN-70-FU-WAKE-SENDERS-FLAG-ORDER), so those rows are allowed
// (PLUGIN-70-FU-GUARD-WAKE-SENDERS-VERB-ADJACENT).
// Like the rest of the guard this is best-effort; the "known gap" rows are
// asserted ALLOWED so the limitation stays documented by a test.

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// wakeGuardCases is shared by the add and remove tests; verb is "add" or
// "remove".
func wakeGuardCases(verb string) []guardCase {
	cmd := func(s string) string { return strings.ReplaceAll(s, "VERB", verb) }
	deny := func(name, c string) guardCase { return bashCase(name, cmd(c), true) }
	allow := func(name, c string) guardCase { return bashCase(name, cmd(c), false) }
	return []guardCase{
		deny("plain", "agent-busctl wake-senders VERB bus-y.a"),
		deny("no operand", "agent-busctl wake-senders VERB"),
		deny("global flag first", "agent-busctl --json wake-senders VERB bus-y.a"),
		deny("global =-flag first", "agent-busctl --project-scope=/home/u/p wake-senders VERB bus-y.a"),
		deny("trailing flag", "agent-busctl wake-senders VERB bus-y.a --json"),
		deny("by path, tab", "/opt/plugin/bin/agent-busctl wake-senders\tVERB bus-y.a"),
		deny("quoted plugin path", `"${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" wake-senders VERB bus-y.a`),
		deny("single-quoted path", `'/opt/plugin/bin/agent-busctl' wake-senders VERB bus-y.a`),
		deny("env prefix", "LC_ALL=C agent-busctl wake-senders VERB bus-y.a"),
		deny("env command prefix", "env AGENT_BUS_IDENTITY=/srv/id agent-busctl wake-senders VERB bus-y.a"),
		deny("after &&", "cd /tmp && agent-busctl wake-senders VERB bus-y.a"),
		deny("after ;", "true; agent-busctl wake-senders VERB bus-y.a"),
		deny("after |", "echo y | agent-busctl wake-senders VERB bus-y.a"),
		deny("then ;", "agent-busctl wake-senders VERB bus-y.a; echo done"),
		deny("second line", "echo hi\nagent-busctl wake-senders VERB bus-y.a"),
		deny("line continuation", "agent-busctl wake-senders \\\n  VERB bus-y.a"),
		deny("double-quoted verb", `agent-busctl wake-senders "VERB" bus-y.a`),
		deny("single-quoted verb", `agent-busctl wake-senders 'VERB' bus-y.a`),
		{name: "PowerShell .exe", tool: "PowerShell", input: map[string]any{"command": cmd(`agent-busctl.exe wake-senders VERB bus-y.a`)}, deny: true},

		allow("list", "agent-busctl wake-senders list"),
		allow("list json", "agent-busctl wake-senders list --json"),
		allow("global flag then list", "agent-busctl --json wake-senders list"),
		allow("flag then list", "agent-busctl wake-senders --json list"),
		allow("help", "agent-busctl wake-senders --help"),
		allow("echo", "echo wake-senders VERB"),
		allow("longer action word", "agent-busctl wake-senders VERBx bus-y.a"),
		allow("hyphenated action word", "agent-busctl wake-senders VERB-all"),
		allow("list then ; git VERB", "agent-busctl wake-senders list; git VERB ."),
		allow("list then && git VERB", "agent-busctl wake-senders list && git VERB -A"),
		allow("list piped to grep VERB", "agent-busctl wake-senders list | grep VERB"),
		allow("list then next-line git VERB", "agent-busctl wake-senders list\ngit VERB ."),
		allow("trust list", "agent-busctl trust list"),
		// The verb must come directly after `wake-senders`. The CLI refuses a
		// flag or `--` between them (exit 2), so these do not run
		// (PLUGIN-70-FU-GUARD-WAKE-SENDERS-VERB-ADJACENT).
		allow("CLI refuses: flag between", "agent-busctl wake-senders --json VERB bus-y.a"),
		allow("CLI refuses: =-flag between", "agent-busctl wake-senders --identity=/srv/id VERB bus-y.a"),
		allow("CLI refuses: flag with value between", "agent-busctl wake-senders --project-scope /home/u/p VERB bus-y.a"),
		allow("CLI refuses: two flags between", "agent-busctl wake-senders -json --project-scope /home/u/p VERB bus-y.a"),
		allow("CLI refuses: quoted flag value with a space", `agent-busctl wake-senders --identity "/a b" VERB bus-y.a`),
		allow("CLI refuses: list as a flag value", "agent-busctl wake-senders --json list VERB bus-y.a"),
		allow("flag then next-line git verb", "agent-busctl wake-senders --json\ngit VERB ."),
		// Still denied: PowerShell does not pass `--%` to the program, and
		// some versions drop `--` for a native command, so the CLI would see
		// the verb first.
		deny("double dash between", "agent-busctl wake-senders -- VERB bus-y.a"),
		{name: "PowerShell stop-parsing token between", tool: "PowerShell", input: map[string]any{"command": cmd(`agent-busctl.exe wake-senders --% VERB bus-y.a`)}, deny: true},
		{name: "PowerShell double dash between", tool: "PowerShell", input: map[string]any{"command": cmd(`agent-busctl.exe wake-senders -- VERB bus-y.a`)}, deny: true},

		// Formerly a known gap; denied since PLUGIN-70-FU-GUARD-SHELL-QUOTING.
		deny("quoted subcommand", `agent-busctl "wake-senders" VERB bus-y.a`),

		// KNOWN GAPS — best-effort text match.
		allow("known gap: action in a variable", `a=VERB; agent-busctl wake-senders "$a" bus-y.a`),
		// A glob that expands to no words (nullglob) is removed by the shell,
		// so the CLI sees the verb first. Same class as the variable row.
		allow("known gap: nullglob word before the verb", "shopt -s nullglob; agent-busctl wake-senders -[x] VERB bus-y.a"),
		// zsh: the (N) glob qualifier makes a non-matching glob expand to
		// nothing with default options.
		allow("known gap: zsh (N) glob word before the verb", "agent-busctl wake-senders -x(N) VERB bus-y.a"),
		allow("known gap: redirection before the verb", "agent-busctl wake-senders 2>/dev/null VERB bus-y.a"),
		{name: "known gap: PowerShell backtick continuation", tool: "PowerShell", input: map[string]any{"command": cmd("agent-busctl.exe wake-senders `\n  VERB bus-y.a")}, deny: false},
	}
}

func runWakeGuardCases(t *testing.T, verb string) {
	t.Helper()
	root := repoRoot(t)
	script := filepath.Join(root, storeGuardRel)
	home := "/home/u"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=/srv/cfg"}
	wantReason := "`agent-busctl wake-senders " + verb + "` must be run by the user, not by the model."
	cases := wakeGuardCases(verb)
	for awkName, dir := range guardAwks(t) {
		t.Run(awkName, func(t *testing.T) {
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					r := runStoreGuard(t, script, dir, guardStdin(c.tool, c.input, home), env)
					if r.stdout != "" {
						t.Errorf("stdout = %q, want empty", r.stdout)
					}
					if !c.deny {
						if r.code != 0 || r.stderr != "" {
							t.Errorf("exit %d stderr %q, want exit 0 and no output (allow)", r.code, r.stderr)
						}
						return
					}
					if r.code != 2 {
						t.Fatalf("exit %d, want 2 (deny); stderr %q", r.code, r.stderr)
					}
					// Denied for the right reason: the wake-senders rule, not the
					// credential-store rule, and the reason sends the model to the
					// user.
					for _, want := range []string{wantReason, "ask the user to run it", "Best-effort", "PLUGIN-70-FU-GUARD-WAKE-SENDERS"} {
						if !strings.Contains(r.stderr, want) {
							t.Errorf("deny reason = %q, want it to contain %q", r.stderr, want)
						}
					}
				})
			}
			// A command that repeats `agent-busctl wake-senders` many times,
			// with the real verb at the end, is still decided inside the
			// hook's 5 s timeout (a timeout fails open). Security gate L2.
			t.Run("repeated binary name", func(t *testing.T) {
				c := strings.Repeat("agent-busctl wake-senders -x ", 1000) + "\nagent-busctl wake-senders " + verb + " bus-y.a"
				start := time.Now()
				r := runStoreGuard(t, script, dir, guardStdin("Bash", map[string]any{"command": c}, home), env)
				el := time.Since(start)
				if r.code != 2 || !strings.Contains(r.stderr, wantReason) {
					t.Errorf("exit %d stderr %q, want 2 with the wake-senders %s reason", r.code, r.stderr, verb)
				}
				if el > 4*time.Second {
					t.Errorf("took %v on a %d-byte command, want under 4s", el, len(c))
				}
			})
		})
	}
}

// TestStoreGuardDeniesWakeSendersAdd: a model-run `wake-senders add` can add,
// migrate or rebind a wake entry (PLUGIN-70 security gate M1).
func TestStoreGuardDeniesWakeSendersAdd(t *testing.T) { runWakeGuardCases(t, "add") }

// TestStoreGuardDeniesWakeSendersRemove: a removed entry turns a later add
// into outcome "added" instead of "rebound", so the previous fingerprint is
// no longer reported; and a message can ask the model to stop a sender's
// wakes. Same reason the guard denies `trust remove`.
func TestStoreGuardDeniesWakeSendersRemove(t *testing.T) { runWakeGuardCases(t, "remove") }

// TestStoreGuardWakeSendersVerbAdjacent (PLUGIN-70-FU-GUARD-WAKE-SENDERS-VERB-ADJACENT):
// since PLUGIN-70-FU-WAKE-SENDERS-FLAG-ORDER the CLI refuses any flag (or
// `--`) between `wake-senders` and its action, so the guard requires the verb
// directly after `wake-senders`. The guard allows a command with a flag
// between them, because the CLI exits 2 on it before any read or write. The
// adjacent forms are still denied, and so is a single `--` or `--%` between
// them (PowerShell may not pass either token to the program).
func TestStoreGuardWakeSendersVerbAdjacent(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, storeGuardRel)
	home := "/home/u"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=/srv/cfg"}
	var cases []guardCase
	for _, verb := range []string{"add", "remove"} {
		cmd := func(s string) string { return strings.ReplaceAll(s, "VERB", verb) }
		deny := func(name, c string) guardCase { return bashCase(verb+": "+name, cmd(c), true) }
		allow := func(name, c string) guardCase { return bashCase(verb+": "+name, cmd(c), false) }
		cases = append(cases,
			deny("adjacent", "agent-busctl wake-senders VERB bus-y.a"),
			deny("adjacent, flag after", "agent-busctl wake-senders VERB --json bus-y.a"),
			deny("adjacent, global flag first", "agent-busctl --identity /srv/id wake-senders VERB bus-y.a"),
			deny("adjacent, double-quoted verb", `agent-busctl wake-senders "VERB" bus-y.a`),
			deny("adjacent, single-quoted verb", `agent-busctl wake-senders 'VERB' bus-y.a`),
			deny("adjacent, tab", "agent-busctl wake-senders\tVERB bus-y.a"),
			deny("adjacent, line continuation", "agent-busctl wake-senders \\\n  VERB bus-y.a"),
			deny("adjacent, verb ends the command", "agent-busctl wake-senders VERB"),
			deny("adjacent after a refused form", "agent-busctl wake-senders --json VERB x; agent-busctl wake-senders VERB bus-y.a"),
			// The CLI refuses each of these (exit 2, usage error).
			allow("CLI refuses: flag between", "agent-busctl wake-senders --json VERB bus-y.a"),
			allow("CLI refuses: =-flag between", "agent-busctl wake-senders --identity=/srv/id VERB bus-y.a"),
			allow("CLI refuses: flag with value between", "agent-busctl wake-senders --project-scope /home/u/p VERB bus-y.a"),
			allow("CLI refuses: quoted flag value with a space", `agent-busctl wake-senders --identity "/a b" VERB bus-y.a`),
			allow("CLI refuses: list as a flag value", "agent-busctl wake-senders --json list VERB bus-y.a"),
			allow("CLI refuses: --% then a flag", "agent-busctl wake-senders --% --json VERB bus-y.a"),
			// Two commands: `wake-senders --json` (no action, refused) and `git VERB .`.
			allow("flag then next-line git verb", "agent-busctl wake-senders --json\ngit VERB ."),
			// Exceptions, still denied: PowerShell does not pass `--%` to the
			// program, and some versions drop `--` for a native command.
			deny("double dash between", "agent-busctl wake-senders -- VERB bus-y.a"),
			guardCase{name: verb + ": PowerShell stop-parsing token between", tool: "PowerShell", input: map[string]any{"command": cmd("agent-busctl.exe wake-senders --% VERB bus-y.a")}, deny: true},
			guardCase{name: verb + ": PowerShell double dash between", tool: "PowerShell", input: map[string]any{"command": cmd("agent-busctl.exe wake-senders -- VERB bus-y.a")}, deny: true},
		)
	}
	for awkName, dir := range guardAwks(t) {
		t.Run(awkName, func(t *testing.T) {
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					r := runStoreGuard(t, script, dir, guardStdin(c.tool, c.input, home), env)
					if !c.deny {
						if r.code != 0 || r.stderr != "" || r.stdout != "" {
							t.Errorf("exit %d stdout %q stderr %q, want exit 0 and no output (allow)", r.code, r.stdout, r.stderr)
						}
						return
					}
					if r.code != 2 || !strings.Contains(r.stderr, "PLUGIN-70-FU-GUARD-WAKE-SENDERS") {
						t.Errorf("exit %d stderr %q, want 2 with the wake-senders reason", r.code, r.stderr)
					}
				})
			}
		})
	}
}
