package plugin

// PLUGIN-70-FU-GUARD-SHELL-QUOTING — store-guard.sh sees through the shell
// quoting that the text match could not: a quoted command word
// (`"trust" add`), an empty-quote split (`a''dd`, `tr""ust`) and a backslash
// escape (`\add`, `tr\ust`). The command is matched as written first and then
// in a shell-normalised form, so nothing denied before is allowed now.
//
// Still allowed: forms the shell keeps as one literal word (an escaped space,
// an escaped backslash, an escaped quote, a message body in quotes), and the
// known gaps a text guard cannot close (a variable, ANSI-C or locale
// $-quoting, brace expansion, a separator inside a global flag value, a
// redirection or a removed word before the verb, a command substitution, a
// script file written by another tool and run).

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// quotingBound is far below the 5 s hook timeout and far above what the
// match needs at ~116 KB on every awk here, so a loaded machine does not make
// it flaky.
const quotingBound = 2 * time.Second

func TestStoreGuardShellQuotingForms(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, storeGuardRel)
	home := "/home/u"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=/srv/cfg"}

	type row struct {
		name   string
		tool   string
		cmd    string
		reason string // "" = allow
	}
	reason := map[string]string{
		"trust add":           "`agent-busctl trust add` must be run by the user",
		"trust remove":        "`agent-busctl trust remove` must be run by the user",
		"wake-senders add":    "`agent-busctl wake-senders add` must be run by the user",
		"wake-senders remove": "`agent-busctl wake-senders remove` must be run by the user",
	}

	var rows []row
	for _, sub := range []string{"trust", "wake-senders"} {
		for _, verb := range []string{"add", "remove"} {
			want := reason[sub+" "+verb]
			// The longer placeholders are replaced before SUB and VERB.
			v := strings.NewReplacer(
				"SPLITSUB", sub[:2]+`""`+sub[2:],
				"SQSUB", sub[:2]+"''"+sub[2:],
				"BSSUB", sub[:2]+`\`+sub[2:],
				"SPLITVERB", verb[:1]+"''"+verb[1:],
				"QVERB", `"`+verb[:1]+`"`+verb[1:],
				"BSVERB", verb[:1]+`\`+verb[1:],
				"LONGVERB", verb[:1]+`""`+verb[1:]+"x",
				"SUB", sub,
				"VERB", verb,
			).Replace
			p := sub + " " + verb + ": "
			deny := func(name, c string) row { return row{p + name, "Bash", v(c), want} }
			allow := func(name, c string) row { return row{p + name, "Bash", v(c), ""} }
			rows = append(rows,
				// Quoted command word.
				deny("double-quoted command word", `agent-busctl "SUB" VERB bus-y.a`),
				deny("single-quoted command word", `agent-busctl 'SUB' VERB bus-y.a`),
				deny("quoted command word and verb", `agent-busctl "SUB" 'VERB' bus-y.a`),
				deny("quoted command word, global flag", `agent-busctl --json "SUB" VERB bus-y.a`),
				deny("quoted command word after &&", `cd /tmp && agent-busctl "SUB" VERB bus-y.a`),
				deny("quoted command word, quoted plugin path", `"${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" "SUB" VERB bus-y.a`),
				// Empty-quote split.
				deny("empty double quotes in the command word", `agent-busctl SPLITSUB VERB bus-y.a`),
				deny("empty single quotes in the command word", `agent-busctl SQSUB VERB bus-y.a`),
				deny("empty quotes in the verb", `agent-busctl SUB SPLITVERB bus-y.a`),
				deny("partly quoted verb", `agent-busctl SUB QVERB bus-y.a`),
				deny("empty quotes in the binary name", `agent-b""usctl SUB VERB bus-y.a`),
				// Backslash escape.
				deny("backslash before the verb", `agent-busctl SUB \VERB bus-y.a`),
				deny("backslash inside the verb", `agent-busctl SUB BSVERB bus-y.a`),
				deny("backslash inside the command word", `agent-busctl BSSUB VERB bus-y.a`),
				deny("backslash before the command word", `agent-busctl \SUB VERB bus-y.a`),
				deny("backslash-newline inside the command word", "agent-busctl "+sub[:2]+"\\\n"+sub[2:]+" VERB bus-y.a"),
				deny("all three", `agent-busctl "SPLITSUB" \SPLITVERB bus-y.a`),
				row{p + "PowerShell quoted command word", "PowerShell", v(`agent-busctl.exe "SUB" VERB bus-y.a`), want},

				// The shell keeps these as one literal word, so the CLI does
				// not see the action. Allowed.
				allow("message body in quotes", `agent-busctl send bus-y.a "SUB VERB now"`),
				allow("single-quoted message body", `agent-busctl send bus-y.a 'SUB VERB x'`),
				allow("escaped space joins the words", `agent-busctl SUB\ VERB bus-y.a`),
				allow("escaped backslash is literal", `agent-busctl `+sub[:2]+`\\`+sub[2:]+` VERB bus-y.a`),
				allow("escaped quotes are literal", `agent-busctl \"SUB\" VERB bus-y.a`),
				allow("split longer word", `agent-busctl SUB LONGVERB bus-y.a`),
				allow("list, split", `agent-busctl SUB li""st`),
				allow("echo, quoted", `echo "SUB" VERB`),

				// KNOWN GAPS — a text guard cannot see these. Asserted allowed
				// so the limit stays documented by a test.
				allow("known gap: verb in a variable", `x=VERB; agent-busctl SUB $x bus-y.a`),
				allow("known gap: command word in a variable", `s=SUB; agent-busctl "$s" VERB bus-y.a`),
				allow("known gap: ANSI-C quoting", `agent-busctl SUB $'VERB' bus-y.a`),
				allow("known gap: command substitution", `agent-busctl SUB $(echo VERB) bus-y.a`),
				allow("known gap: locale quoting", `agent-busctl $"SUB" VERB bus-y.a`),
				allow("known gap: brace expansion", `agent-busctl SUB {VERB,} bus-y.a`),
				allow("known gap: separator inside a global flag value", `agent-busctl --bus 'https://h/#;' SUB VERB bus-y.a`),
				allow("known gap: redirection before the verb", `agent-busctl SUB >/dev/null VERB bus-y.a`),
				allow("known gap: unset variable before the verb", `agent-busctl SUB ${u} VERB bus-y.a`),
				allow("known gap: script file written by another tool, then run", `sh /tmp/run.sh`),
				// The guard checks a Write path, not its content.
				row{p + "known gap: the script file itself (Write content is not checked)", "Write", v("agent-busctl SUB VERB bus-y.a"), ""},
			)
		}
	}

	// A command denied as written keeps its reason: the store check on the
	// command as written runs before the normalised trust check.
	rows = append(rows,
		row{"store path and a quoted trust add: store reason kept", "Bash", `cat ~/.config/agent-bus/identities.json; agent-busctl "trust" add x`, "credential store"},
		row{"store path and a plain trust add: trust reason, as before", "Bash", `cat ~/.config/agent-bus/identities.json; agent-busctl trust add x`, reason["trust add"]},
	)

	// Crafted ~116 KB commands full of quotes and backslashes, to show the
	// normalised pass stays linear on every awk.
	crafted := []row{
		{"crafted: many quoted words, quoted trust add at the end", "Bash", strings.Repeat(`agent-busctl "trust" x''y \z `, 4300) + `; agent-busctl "trust" a''dd a.b`, reason["trust add"]},
		{"crafted: many quoted words, wake-senders remove at the end", "Bash", strings.Repeat(`"a" 'b' c\d e""f `, 6500) + `agent-busctl wa""ke-senders \remove a.b`, reason["wake-senders remove"]},
		{"crafted: one long word of empty quotes, no verb", "Bash", "agent-busctl trust " + strings.Repeat(`a""`, 39000), ""},
		{"crafted: repeated quoted binary and command, no verb", "Bash", strings.Repeat(`"agent-busctl" "trust" `, 5100) + "x", ""},
	}
	for _, c := range crafted {
		if n := len(c.cmd); n < 110_000 {
			t.Fatalf("%s: %d bytes, want ~116 KB", c.name, n)
		}
	}

	for awkName, dir := range guardAwks(t) {
		t.Run(awkName, func(t *testing.T) {
			check := func(t *testing.T, c row) time.Duration {
				t.Helper()
				input := map[string]any{"command": c.cmd}
				if c.tool == "Write" {
					input = map[string]any{"file_path": "/tmp/run.sh", "content": c.cmd}
				}
				start := time.Now()
				r := runStoreGuard(t, script, dir, guardStdin(c.tool, input, home), env)
				el := time.Since(start)
				if r.stdout != "" {
					t.Errorf("stdout = %q, want empty", r.stdout)
				}
				if c.reason == "" {
					if r.code != 0 || r.stderr != "" {
						t.Errorf("exit %d stderr %q, want exit 0 and no output (allow)", r.code, r.stderr)
					}
					return el
				}
				if r.code != 2 {
					t.Fatalf("exit %d, want 2 (deny); stderr %q", r.code, r.stderr)
				}
				// Denied by the right rule, not the store rule.
				if !strings.Contains(r.stderr, c.reason) || !strings.Contains(r.stderr, "Best-effort") {
					t.Errorf("deny reason = %q, want it to contain %q", r.stderr, c.reason)
				}
				return el
			}
			for _, c := range rows {
				t.Run(c.name, func(t *testing.T) { check(t, c) })
			}
			for _, c := range crafted {
				t.Run(c.name, func(t *testing.T) {
					if el := check(t, c); el > quotingBound {
						t.Errorf("took %v on a %d-byte command, want under %v (hook timeout 5 s fails open)", el, len(c.cmd), quotingBound)
					}
				})
			}
		})
	}
}
