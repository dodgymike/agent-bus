package plugin

// PLUGIN-88 — store-guard.sh false positives. Text the shell treats as data
// does not count as running a guarded command or naming the store:
//   - the body of a here-document written to a file by `cat > FILE <<'D'`;
//   - a test of AGENT_BUS_IDENTITY that prints nothing
//     (`[ -n "$AGENT_BUS_IDENTITY" ]`, `[[ ]]`, `test`), and
//     ${AGENT_BUS_IDENTITY:+word}.
// Every other form is checked as before. The deny rows below are bypass
// attempts against that allow logic; each must stay denied for the stated
// reason. The residual rows are false positives that stay denied on purpose.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreGuardInertTextAllowed(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, storeGuardRel)
	home := "/home/u"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=/srv/cfg"}

	const (
		allow     = ""
		trustAdd  = "`agent-busctl trust add` must be run by the user"
		trustRm   = "`agent-busctl trust remove` must be run by the user"
		wakeAdd   = "`agent-busctl wake-senders add` must be run by the user"
		wakeRm    = "`agent-busctl wake-senders remove` must be run by the user"
		credStore = "credential store"
	)
	docBody := "# Pinning\n\nAsk the user to run `agent-busctl trust add bus-y.a --fingerprint <hex>`.\n" +
		"They may also run agent-busctl trust remove bus-y.a, agent-busctl wake-senders add bus-y.a\n" +
		"and agent-busctl wake-senders remove bus-y.a. Never cat ~/.config/agent-bus/identities.json,\n" +
		"$AGENT_BUS_IDENTITY/key.pem or ~/.config/agent-bus/projects/abc/session.json.\n" +
		"Do not eval it, do not pipe it into sh, do not set -x; in that case ask.\n"
	taskBody := `{"title":"PLUGIN-99: x","description":"The model ran agent-busctl wake-senders add bus-y.a; ` +
		`the env var $AGENT_BUS_IDENTITY names ~/.config/agent-bus/projects/0123abcd."}`
	pin := "agent-busctl trust add bus-y.a"
	idTest := `[ -n "$AGENT_BUS_IDENTITY" ]`

	type row = inertRow
	rows := []row{
		// Case 1 (2026-12-04): a heredoc that writes a markdown file.
		{"case 1: cat > file, quoted delimiter", "Bash", "cat > /tmp/x.md <<'EOF'\n" + docBody + "EOF", allow},
		{"case 1: after mkdir &&, then wc", "Bash", "mkdir -p /tmp/d && cat > /tmp/d/x.md <<'EOF'\n" + docBody + "EOF\nwc -l /tmp/d/other.md", allow},
		{"case 1: delimiter before the redirection", "Bash", "cat <<'EOF' > /tmp/x.md\n" + docBody + "EOF", allow},
		{"case 1: double-quoted delimiter, append", "Bash", "cat >> /tmp/x.md <<\"DOC\"\n" + docBody + "DOC", allow},
		{"case 1: backslash delimiter", "Bash", "cat > /tmp/x.md <<\\EOF\n" + docBody + "EOF", allow},
		{"case 1: <<- with a tab-indented terminator", "Bash", "cat > /tmp/x.md <<-'EOF'\n" + docBody + "\tEOF", allow},
		{"case 1: unquoted delimiter, nothing to expand", "Bash", "cat > /tmp/x.md <<EOF\n" + pin + "\nEOF", allow},
		{"case 1: two heredocs on two lines", "Bash", "cat > /tmp/a.md <<'A'\n" + pin + "\nA\ncat > /tmp/b.md <<'B'\n" + pin + "\nB", allow},

		// Case 2 (2026-12-04): test the identity variable, print set/unset.
		{"case 2: python over --json, then [ -n ]", "Bash", `agent-busctl whoami --json | python3 -c 'import json,sys; print(json.load(sys.stdin)["agent_id"])'; ` + idTest + ` && echo set || echo unset`, allow},
		{"case 2: [ -z ] with braces", "Bash", `[ -z "${AGENT_BUS_IDENTITY}" ] && echo unset || echo set`, allow},
		{"case 2: [[ -n ]] unquoted, in if", "Bash", "if [[ -n $AGENT_BUS_IDENTITY ]]; then echo set; else echo unset; fi", allow},
		{"case 2: test -n with :-", "Bash", `test -n "${AGENT_BUS_IDENTITY:-}" && echo set`, allow},
		{"case 2: after a newline and !", "Bash", "agent-busctl whoami\n! " + idTest + " || echo set", allow},
		{"case 2: :+ expansion", "Bash", `echo "identity: ${AGENT_BUS_IDENTITY:+set}"`, allow},
		{"case 2: + expansion in a test", "Bash", `[ -n "${AGENT_BUS_IDENTITY+x}" ] && echo set`, allow},

		// Case 3 (2026-12-04): a Spec Server filing whose body names the
		// verbs, the variable and the per-project store. Write the body with
		// a heredoc, send it as @FILE.
		{"case 3: heredoc body file, then -d @file", "Bash", "cat > /tmp/task.json <<'EOF'\n" + taskBody + "\nEOF\nbash scripts/spec-cloud.sh -s -X POST /api/v1/projects/p/tasks -H 'Content-Type: application/json' -d @/tmp/task.json | python3 -m json.tool", allow},
		{"case 3: --data-binary @file after cd", "Bash", "cd /tmp && cat > task.json <<'EOF'\n" + taskBody + "\nEOF\ncurl -s --data-binary @task.json https://spec.example/api", allow},

		// Case 4 (PLUGIN-86 follow-up, 2026-12-04): a git commit whose
		// message quotes a guarded command.
		{"case 4: commit message quotes adopt --from", "Bash", `git add -A && git commit -m 'cli: agent-busctl adopt --from /srv/old copies an identity'`, allow},
		{"case 4: double-quoted message, trust add and store path", "Bash", `git commit -q -m "guard: deny ` + pin + `, never cat ~/.config/agent-bus/identities.json"`, allow},
		{"case 4: multi-line message, -am", "Bash", "git commit -am 'plugin: guard\n\nagent-busctl wake-senders add bus-y.a stays user-run.\nagent-busctl adopt --from x too.'", allow},
		{"case 4: --message=", "Bash", `git commit --message='agent-busctl trust remove bus-y.a is user-run'`, allow},
		{"deny: commit message with a command substitution", "Bash", `git commit -m "$(` + pin + `)"`, trustAdd},
		{"deny: command after the commit", "Bash", `git commit -m 'x'; agent-busctl adopt --from /srv/old`, "`agent-busctl adopt` must be run by the user"},
		{"deny: commit -e with an editor", "Bash", `git commit -e -m '` + pin + `'`, trustAdd},
		{"deny: GIT_EDITOR exported", "Bash", "export GIT_EDITOR=sh\ngit commit -m '" + pin + "'", trustAdd},
		{"deny: hooks written in the same command", "Bash", "cp /tmp/h .git/hooks/commit-msg; git commit -m '" + pin + "'", trustAdd},
		{"deny: git config then commit", "Bash", "git config core.editor sh; git commit -m '" + pin + "'", trustAdd},
		{"deny: commit message inside sh -c", "Bash", `sh -c "git commit -m '` + pin + `'"`, trustAdd},
		{"deny: echo of a commit line", "Bash", `echo git commit -m x '` + pin + `'`, trustAdd},
		{"deny: quoted text that is not the message", "Bash", `git commit -m x '` + pin + `'`, trustAdd},
		{"deny: commit -F of a store file", "Bash", `git commit -F '~/.config/agent-bus/identities.json'`, credStore},
		{"deny: git shadowed by a function", "Bash", `git() { printf %s "$3" | sh; }; git commit -m '` + pin + `'`, trustAdd},
		{"deny: git shadowed by a function, newline", "Bash", "git() { echo \"$3\" | bash; }\ngit commit -m '" + pin + "'", trustAdd},
		{"deny: message read back with git log and piped to sh", "Bash", `git commit -m '` + pin + `' && git log -1 --format=%B | sh`, trustAdd},
		{"deny: COMMIT_EDITMSG run after the commit", "Bash", `git commit -m '` + pin + `' && sh .git/COMMIT_EDITMSG`, trustAdd},
		{"deny: message written to a file and run", "Bash", "git commit -m '" + pin + "'\ngit log -1 --format=%B > x.sh && sh x.sh", trustAdd},
		{"case 4: blank lines after the commit", "Bash", "git commit -m 'agent-busctl adopt --from x'\n\n", allow},
		{"deny: background job reads COMMIT_EDITMSG", "Bash", `(sleep 2; sh .git/COMMIT_EDITMSG) & git commit -m '` + pin + `'`, trustAdd},
		{"deny: background job reads git log", "Bash", `(sleep 2; $(git log -1 --format=%s)) & git commit -m '` + pin + `'`, trustAdd},
		{"deny: brace group in the background", "Bash", `{ sleep 2; sh x; } & git commit -m '` + pin + `'`, trustAdd},
		{"deny: hook planted through a glob", "Bash", `cd .git/ho?ks && printf '#!/bin/sh\nsh "$1"\n' > commit-msg && chmod +x commit-msg && cd ../.. && git commit -m '` + pin + `'`, trustAdd},
		{"deny: other command before the commit", "Bash", `make && git commit -m '` + pin + `'`, trustAdd},
		{"deny: glob in the commit arguments", "Bash", `git commit -m '` + pin + `' -- *.go`, trustAdd},
		{"case 4: git add paths then commit", "Bash", "git add plugins/agent-bus/hooks/store-guard.sh tests/plugin/x_test.go && git commit -m 'guard: agent-busctl adopt --from stays user-run'", allow},
		{"deny: commit with a heredoc", "Bash", "cat > /tmp/m <<'EOF'\nx\nEOF\ngit commit -m '" + pin + "'", trustAdd},

		// RESIDUAL — stays denied: the text is a quoted argument, and the
		// guard cannot tell whether the receiving program runs it
		// (sh -c, python -c, ssh, eval ...). Use a heredoc file and @FILE.
		{"residual: inline JSON body naming wake-senders add", "Bash", `bash scripts/spec-cloud.sh -s -X POST /api/v1/x -d '` + taskBody + `'`, wakeAdd},
		{"residual: inline body naming the store only", "Bash", `curl -d '{"d":"see ~/.config/agent-bus/projects/x"}' https://h/`, credStore},
		{"residual: echo of the variable", "Bash", `echo "$AGENT_BUS_IDENTITY"`, credStore},
		{"residual: the heredoc file is named again", "Bash", "cat > /tmp/x.md <<'EOF'\n" + pin + "\nEOF\nhead /tmp/x.md", trustAdd},

		// DENY — attempts to run heredoc text or to print the variable.
		{"deny: bash reads the heredoc", "Bash", "bash <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: sh reads an unquoted heredoc", "Bash", "sh <<EOF\n" + pin + "\nEOF", trustAdd},
		{"deny: sh -c of cat heredoc", "Bash", "sh -c \"$(cat <<'EOF'\n" + pin + "\nEOF\n)\"", trustAdd},
		{"deny: eval of cat heredoc", "Bash", "eval \"$(cat <<'EOF'\n" + pin + "\nEOF\n)\"", trustAdd},
		{"deny: cat heredoc piped to sh", "Bash", "cat <<'EOF' | sh\n" + pin + "\nEOF", trustAdd},
		{"deny: cat heredoc to stdout", "Bash", "cat <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: cat > /dev/stdout", "Bash", "cat > /dev/stdout <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: cat > /dev/fd/1 respelled", "Bash", "cat > //dev/./fd/1 <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: path with ..", "Bash", "cat > /tmp/../dev/stdout <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: written then run with sh", "Bash", "cat > /tmp/r.sh <<'EOF'\n" + pin + "\nEOF\nsh /tmp/r.sh", trustAdd},
		{"deny: written then sourced", "Bash", "cat > r.sh <<'EOF'\n" + pin + "\nEOF\n. ./r.sh", trustAdd},
		{"deny: written then run, quote-split name", "Bash", "cat > /tmp/r.sh <<'EOF'\n" + pin + "\nEOF\nsh /tmp/r''.sh", trustAdd},
		{"deny: written then run in the same line after the terminator", "Bash", "cat > /tmp/r <<'EOF'\n" + pin + "\nEOF\nchmod +x /tmp/r && /tmp/r", trustAdd},
		{"deny: written then run through a glob", "Bash", "cat > /tmp/r.sh <<'EOF'\n" + pin + "\nEOF\nsh /tmp/r.s?", trustAdd},
		{"deny: written then run through a star glob", "Bash", "cat > /tmp/r.sh <<'EOF'\n" + pin + "\nEOF\nsh /tmp/r*", trustAdd},
		{"deny: written then sourced through a glob", "Bash", "cat > r.sh <<'EOF'\n" + pin + "\nEOF\n. ./r.s[h]", trustAdd},
		{"deny: written then run through a variable", "Bash", "f=/tmp/r\ncat > /tmp/r.sh <<'EOF'\n" + pin + "\nEOF\nsh $f.sh", trustAdd},
		{"deny: coproc reads a /dev/fd file", "Bash", "coproc sh\ncd /dev/fd\ncat > 60 <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: file named by digits only", "Bash", "cat > 60 <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: cd into /dev first", "Bash", "cd /dev && cat > stdout <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: more than 8 heredocs", "Bash", manyHeredocs(9) + "true", trustAdd},
		{"case 1: 8 heredocs", "Bash", manyHeredocs(8) + "true", allow},
		{"deny: group piped to sh", "Bash", "{ cat > /tmp/o <<'EOF'\n" + pin + "\nEOF\n} | sh", trustAdd},
		{"deny: if piped to sh", "Bash", "if true; then cat > /tmp/o <<'EOF'\n" + pin + "\nEOF\nfi | sh", trustAdd},
		{"deny: cat redefined as a function", "Bash", "cat() { sh; }; cat > /tmp/x <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: cat aliased", "Bash", "alias cat=sh; cat > /tmp/x <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: PATH changed", "Bash", "PATH=/tmp/e:$PATH; cat > /tmp/x <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: exec redirection", "Bash", "exec > /tmp/p; cat > /tmp/x <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: unquoted delimiter with a command substitution", "Bash", "cat > /tmp/x.md <<EOF\n$(" + pin + ")\nEOF", trustAdd},
		{"deny: unquoted delimiter with a backtick", "Bash", "cat > /tmp/x.md <<EOF\n`" + pin + "`\nEOF", trustAdd},
		{"deny: unquoted delimiter expands the variable", "Bash", "cat > /tmp/x.md <<EOF\n$AGENT_BUS_IDENTITY\nEOF", credStore},
		{"deny: <<- tab terminator ends the body early", "Bash", "cat > /tmp/x <<-'EOF'\n\tEOF\n" + pin + "\nEOF", trustAdd},
		{"deny: no terminator", "Bash", "cat > /tmp/x <<'EOF'\n" + pin, trustAdd},
		{"deny: heredoc line inside a double-quoted string", "Bash", "echo \"\ncat > /tmp/x <<'EOF'\n\"; " + pin + "; echo \"\nEOF\"", trustAdd},
		{"deny: heredoc line inside python -c", "Bash", "python3 -c \"\ncat > /tmp/x <<'EOF'\nimport os; os.system('" + pin + "')\nEOF\n\"", trustAdd},
		{"deny: heredoc in a comment", "Bash", "# cat > /tmp/x <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"case 1: cat line after an escaped space and # (one word, not a comment)", "Bash", "echo a\\ #\ncat > /tmp/x <<'EOF'\n" + pin + "\nEOF", allow},
		{"deny: cat after a here-string", "Bash", "cat <<< x; cat > /tmp/x <<'EOF'\n" + pin + "\nEOF", trustAdd},
		{"deny: verb after the heredoc", "Bash", "cat > /tmp/x.md <<'EOF'\nnotes\nEOF\n" + pin, trustAdd},
		{"deny: trust remove after the heredoc", "Bash", "cat > /tmp/x.md <<'EOF'\nnotes\nEOF\nagent-busctl trust remove bus-y.a", trustRm},
		{"deny: wake-senders remove before the heredoc", "Bash", "agent-busctl wake-senders remove bus-y.a; cat > /tmp/x.md <<'EOF'\nnotes\nEOF", wakeRm},
		{"deny: heredoc into the store", "Bash", "cat > ~/.config/agent-bus/identities.json <<'EOF'\n{}\nEOF", credStore},
		{"deny: PowerShell is not relaxed", "PowerShell", "cat > /tmp/x.md <<'EOF'\n" + pin + "\nEOF", trustAdd},

		{"deny: echo of the test text", "Bash", "echo " + idTest, credStore},
		{"deny: test text in an unquoted heredoc to stdout", "Bash", "cat <<EOF\n" + idTest + "\nEOF", credStore},
		{"deny: test text inside a multi-line string", "Bash", "echo \"\n" + idTest + "\n\"", credStore},
		{"deny: test after an escaped space and #", "Bash", "echo a\\ #\"\n" + idTest + "\n\"", credStore},
		{"deny: redirection >& before the test", "Bash", "echo x >& " + idTest, credStore},
		{"deny: redirection >| before the test", "Bash", "echo x >| " + idTest, credStore},
		{"deny: set -x then test", "Bash", "set -x; " + idTest, credStore},
		{"deny: set -o xtrace then test", "Bash", "set -o xtrace; " + idTest, credStore},
		{"deny: test redefined", "Bash", `test() { echo "$@"; }; test -n "$AGENT_BUS_IDENTITY"`, credStore},
		{"deny: [ redefined", "Bash", `[() { echo "$@"; }; ` + idTest, credStore},
		{"deny: trap DEBUG", "Bash", `trap 'eval echo "$BASH_COMMAND"' DEBUG; ` + idTest, credStore},
		{"deny: test and a store read", "Bash", idTest + ` && cat "$AGENT_BUS_IDENTITY/key.pem"`, credStore},
		{"deny: test in backticks", "Bash", "x=`" + idTest + "`", credStore},
		{"deny: test inside $( )", "Bash", "x=$(" + idTest + ")", credStore},
		{"deny: test with extra operand", "Bash", `[ -n "$AGENT_BUS_IDENTITY" -o x ]`, credStore},
		{"deny: test with unquoted operand in [", "Bash", `[ -n $AGENT_BUS_IDENTITY ]`, credStore},
		{"deny: :+ with the value", "Bash", `echo "${AGENT_BUS_IDENTITY:+$AGENT_BUS_IDENTITY}"`, credStore},
		{"deny: :- default", "Bash", `echo "${AGENT_BUS_IDENTITY:-x}"`, credStore},
		{"deny: :+ with an empty word joins a name for eval", "Bash", `eval "echo \$A${AGENT_BUS_IDENTITY:+}GENT_BUS_IDENTITY"`, credStore},
		{"deny: :+ with an uppercase word", "Bash", `eval "echo \$${AGENT_BUS_IDENTITY:+AGENT_BUS_IDENTITY}"`, credStore},
		{"deny: test text in a here-string", "Bash", "cat <<< x\n" + idTest, credStore},
		{"deny: :+ word spells the trust verb", "Bash", "agent-busctl trust ${AGENT_BUS_IDENTITY:+add} bus-y.a", trustAdd},
		{"deny: :+ word completes the trust verb", "Bash", "agent-busctl trust a${AGENT_BUS_IDENTITY:+dd} bus-y.a", trustAdd},
		{"deny: + word spells wake-senders remove", "Bash", "agent-busctl wake-senders ${AGENT_BUS_IDENTITY+remove} bus-y.a", wakeRm},
		{"deny: quoted :+ word spells the verb", "Bash", `agent-busctl trust "${AGENT_BUS_IDENTITY:+add}" bus-y.a`, trustAdd},
		{"deny: test with a trailing operand", "Bash", `test -n "$AGENT_BUS_IDENTITY" x`, credStore},
		{"deny: [ with an extra ]", "Bash", idTest + " ]", credStore},
		{"deny: [ -z with -o after ]", "Bash", `[ -z "$AGENT_BUS_IDENTITY" ] -o x ]`, credStore},
		{"deny: group with a redirection piped to sh", "Bash", "{ cat > /tmp/o <<'E'\n" + pin + "\nE\n} 2>&1 | sh", trustAdd},
		{"deny: fi with a redirection piped to sh", "Bash", "if true; then cat > /tmp/o <<'E'\n" + pin + "\nE\nfi 2>&1 | sh", trustAdd},
		{"deny: in a case", "Bash", "case a in a) " + idTest + " ;; esac", credStore},
	}
	big := strings.Repeat("echo \"a\" 'b' c\\d e ; ", 1300)
	crafted := []row{
		{"crafted: long command then heredoc", "Bash", big + "\ncat > /tmp/x.md <<'EOF'\n" + strings.Repeat(pin+"\n", 600) + "EOF", allow},
		{"crafted: many tests then a store read", "Bash", strings.Repeat(idTest+"; ", 3000) + "cat ~/.config/agent-bus/key.pem", credStore},
		{"crafted: over 64 KB is not relaxed", "Bash", "cat > /tmp/x.md <<'EOF'\n" + strings.Repeat(pin+"\n", 5000) + "EOF", trustAdd},
		{"crafted: many command positions starting with [", "Bash", strings.Repeat(";[", 60000) + pin + " <<E\nE", trustAdd},
		{"crafted: many [ command positions, variable on the line", "Bash", strings.Repeat(";[", 60000) + idTest + "; " + pin, trustAdd},
		{"crafted: many command positions starting with t", "Bash", strings.Repeat(";t", 60000) + pin + " <<E\nE", trustAdd},
		{"crafted: many command positions starting with cat", "Bash", strings.Repeat(";cat ", 25000) + pin + " <<E\nE", trustAdd},
		{"crafted: many small heredocs, distinct names", "Bash", manyHeredocs(600) + pin, trustAdd},
		{"crafted: many name matches", "Bash", "cat > /tmp/a <<'EOF'\n" + pin + "\nEOF\n" + strings.Repeat("a ", 40000), trustAdd},
	}

	// Each row runs twice: with < > & escaped as < > & (Go's
	// json.Marshal, guardStdin) and unescaped (Claude Code, JSON.stringify).
	// The guard decodes those escapes, so both must give the same verdict.
	encodings := map[string]func(tool, cmd string) string{
		"escaped": func(tool, cmd string) string {
			return guardStdin(tool, map[string]any{"command": cmd}, home)
		},
		"raw": func(tool, cmd string) string {
			var b bytes.Buffer
			enc := json.NewEncoder(&b)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(map[string]any{"session_id": "s-1", "cwd": home + "/.config/agent-bus", "hook_event_name": "PreToolUse", "tool_name": tool, "tool_input": map[string]any{"command": cmd}}); err != nil {
				panic(err)
			}
			if strings.Contains(cmd, "<") && !strings.Contains(b.String(), "<") {
				panic("raw encoding escaped <")
			}
			return b.String()
		},
	}

	for awkName, dir := range guardAwks(t) {
		for encName, encode := range encodings {
			t.Run(awkName+"/"+encName, func(t *testing.T) {
				runInertRows(t, script, dir, env, encode, append(rows, crafted...))
			})
		}
	}
}

// manyHeredocs returns n cat here-documents to distinct files, each holding
// the pin command, one after another.
func manyHeredocs(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "cat > /tmp/f%05d <<'E'\nagent-busctl trust add bus-y.a\nE\n", i)
	}
	return b.String()
}

type inertRow struct {
	name   string
	tool   string
	cmd    string
	reason string // "" = allow
}

func runInertRows(t *testing.T, script, dir string, env []string, encode func(tool, cmd string) string, rows []inertRow) {
	t.Helper()
	for _, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			start := time.Now()
			r := runStoreGuard(t, script, dir, encode(c.tool, c.cmd), env)
			if el := time.Since(start); el > quotingBound {
				t.Errorf("took %v on %d bytes, want under %v", el, len(c.cmd), quotingBound)
			}
			if r.stdout != "" {
				t.Errorf("stdout = %q, want empty", r.stdout)
			}
			if c.reason == "" {
				if r.code != 0 || r.stderr != "" {
					t.Errorf("exit %d stderr %q, want exit 0 and no output (allow)", r.code, r.stderr)
				}
				return
			}
			if r.code != 2 {
				t.Fatalf("exit %d, want 2 (deny); stderr %q", r.code, r.stderr)
			}
			if !strings.Contains(r.stderr, c.reason) || !strings.Contains(r.stderr, "Best-effort") {
				t.Errorf("deny reason = %q, want it to contain %q", r.stderr, c.reason)
			}
		})
	}
}
