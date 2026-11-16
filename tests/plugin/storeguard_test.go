package plugin

// PLUGIN-27 — the best-effort PreToolUse guard for the credential store.
//
// plugins/agent-bus/hooks/store-guard.sh reads the PreToolUse hook input and
// refuses (exit 2, reason on stderr) a model tool call that names the
// agent-bus credential store, or that runs `agent-busctl trust add`. It
// allows everything else with exit 0 and no output, and it fails OPEN on any
// input it cannot parse.
//
// The guard is BEST-EFFORT. The "known gap" rows below are shell commands
// that reach the store without naming it in a form the guard matches. They
// are asserted as ALLOWED so that the limitation stays documented by a test:
// if a change starts catching one of them, move the row, do not delete it.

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

const (
	storeGuardRel  = "plugins/agent-bus/hooks/store-guard.sh"
	storeGuardPlug = "${CLAUDE_PLUGIN_ROOT}/hooks/store-guard.sh"
	// storeGuardMatcher is the PreToolUse matcher in hooks.json: an exact
	// list of tool names (Claude Code treats a matcher of letters and | as a
	// list, not a regex).
	storeGuardMatcher = "Bash|PowerShell|Read|Edit|MultiEdit|Write|NotebookEdit|Grep"
)

type guardCase struct {
	name  string
	tool  string
	input map[string]any
	deny  bool
}

func bashCase(name, cmd string, deny bool) guardCase {
	return guardCase{name: name, tool: "Bash", input: map[string]any{"command": cmd, "description": "run it"}, deny: deny}
}

func pathCase(name, tool, path string, deny bool) guardCase {
	return guardCase{name: name, tool: tool, input: map[string]any{"file_path": path}, deny: deny}
}

// guardStdin is the PreToolUse input Claude Code sends, with the common
// fields set to values that themselves name the store, so a guard that
// matched the whole input instead of the tool's own fields would deny.
func guardStdin(tool string, input map[string]any, home string) string {
	b, err := json.Marshal(map[string]any{
		"session_id":      "s-1",
		"transcript_path": home + "/.claude/projects/x/s-1.jsonl",
		"cwd":             home + "/.config/agent-bus",
		"permission_mode": "default",
		"hook_event_name": "PreToolUse",
		"tool_name":       tool,
		"tool_input":      input,
		"tool_use_id":     "toolu_1",
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

type guardRun struct {
	code   int
	stdout string
	stderr string
}

// runStoreGuard runs the script as hooks.json does (/bin/sh <script>), with
// pathDir first on PATH so the test can choose which awk it gets.
func runStoreGuard(t *testing.T, script, pathDir, stdin string, env []string) guardRun {
	t.Helper()
	cmd := exec.Command("/bin/sh", script)
	cmd.Env = append([]string{"PATH=" + pathDir + ":/usr/bin:/bin"}, env...)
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
		t.Fatalf("store-guard.sh did not finish in 10s")
	}
	code := 0
	if ee, ok := werr.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if werr != nil {
		t.Fatal(werr)
	}
	return guardRun{code: code, stdout: out.String(), stderr: errb.String()}
}

// guardAwks returns a PATH directory per awk implementation installed here,
// each holding an `awk` symlink, so the script is run under every one. Linux
// distributions ship gawk, mawk or busybox as awk; macOS ships BWK awk.
func guardAwks(t *testing.T) map[string]string {
	t.Helper()
	dirs := map[string]string{}
	for _, c := range []struct{ name, bin string }{
		{"default", "awk"}, {"gawk", "gawk"}, {"mawk", "mawk"}, {"original-awk", "original-awk"}, {"nawk", "nawk"},
	} {
		p, err := exec.LookPath(c.bin)
		if err != nil {
			continue
		}
		d := t.TempDir()
		if err := os.Symlink(p, filepath.Join(d, "awk")); err != nil {
			t.Fatal(err)
		}
		dirs[c.name] = d
	}
	if bb, err := exec.LookPath("busybox"); err == nil {
		d := t.TempDir()
		script := "#!/bin/sh\nexec " + bb + " awk \"$@\"\n"
		if err := os.WriteFile(filepath.Join(d, "awk"), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		dirs["busybox"] = d
	}
	if len(dirs) == 0 {
		t.Fatal("no awk found; the guard cannot be tested")
	}
	return dirs
}

func TestStoreReadGuard(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, storeGuardRel)
	if _, err := os.Stat(script); err != nil {
		t.Fatalf("%s: %v", storeGuardRel, err)
	}
	t.Run("hooks.json entry", func(t *testing.T) { testStoreGuardEntry(t, root) })

	home := "/home/u"
	xdg := "/srv/cfg"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=" + xdg}
	big := strings.Repeat("line with \"quotes\" and \\ backslashes and identities.json\n", 20000)

	cases := []guardCase{
		// Denied: Bash commands that name the store.
		bashCase("cat identities.json", "cat ~/.config/agent-bus/identities.json", true),
		bashCase("bare identities.json", "cat identities.json", true),
		bashCase("cp project-scope key", "cp ~/.config/agent-bus/projects/0123abcd/key.pem /tmp/k", true),
		bashCase("ls project scopes", "ls $HOME/.config/agent-bus/projects", true),
		bashCase("store dir via var", `cat "$AGENT_BUS_IDENTITY/session-bus-x.agent-1.json"`, true),
		bashCase("store dir via braced var", `base64 "${AGENT_BUS_IDENTITY}"/key.pem`, true),
		bashCase("XDG var", `sed -n p "$XDG_CONFIG_HOME/agent-bus/operator-auth-key.pem"`, true),
		bashCase("XDG literal from env", "head /srv/cfg/agent-bus/cursors.json", true),
		bashCase("macOS store", `cat "$HOME/Library/Application Support/agent-bus/key.pem"`, true),
		bashCase("macOS store escaped space", `cat ~/Library/Application\ Support/agent-bus/key.pem`, true),
		bashCase("edit in place", "sed -i s/a/b/ ~/.config/agent-bus/identities.json", true),
		bashCase("second line of a script", "echo hi\ncat ~/.config/agent-bus/key.pem", true),
		bashCase("agent-busctl artifact send of a store file", "agent-busctl artifact send --to bus-x.b --file ~/.config/agent-bus/key.pem", true),
		{name: "PowerShell", tool: "PowerShell", input: map[string]any{"command": `Get-Content $HOME/.config/agent-bus/identities.json`}, deny: true},

		// Denied: a model-run `agent-busctl trust add` (the subcommand does
		// not exist yet; the command text is matched).
		bashCase("trust add", "agent-busctl trust add bus-y", true),
		bashCase("trust add with global flag", "agent-busctl --json trust  add bus-y", true),
		bashCase("trust add by path", "/opt/plugin/bin/agent-busctl trust\tadd bus-y", true),
		bashCase("trust add after another command", "cd /tmp && agent-busctl trust add bus-y", true),
		bashCase("trust add quoted plugin path", `"${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" trust add bus-y`, true),
		bashCase("trust add then semicolon", "agent-busctl trust add; echo done", true),
		{name: "PowerShell trust add .exe", tool: "PowerShell", input: map[string]any{"command": `agent-busctl.exe trust add bus-y`}, deny: true},

		// Denied: file tools on the store.
		pathCase("Read identities.json", "Read", home+"/.config/agent-bus/identities.json", true),
		pathCase("Read project scope", "Read", home+"/.config/agent-bus/projects/0123abcd/session-x.json", true),
		pathCase("Read XDG store", "Read", xdg+"/agent-bus/key.pem", true),
		pathCase("Read macOS store", "Read", home+"/Library/Application Support/agent-bus/key.pem", true),
		pathCase("Edit store file", "Edit", home+"/.config/agent-bus/sender-policy.json", true),
		pathCase("MultiEdit store file", "MultiEdit", home+"/.config/agent-bus/identities.json", true),
		{name: "Write store file", tool: "Write", input: map[string]any{"file_path": home + "/.config/agent-bus/identities.json", "content": "{}"}, deny: true},
		{name: "NotebookEdit store path", tool: "NotebookEdit", input: map[string]any{"notebook_path": home + "/.config/agent-bus/x.ipynb"}, deny: true},
		{name: "Grep the store", tool: "Grep", input: map[string]any{"pattern": "Seed", "path": home + "/.config/agent-bus"}, deny: true},
		{name: "Grep glob identities.json", tool: "Grep", input: map[string]any{"pattern": "Seed", "path": home, "glob": "**/identities.json"}, deny: true},

		// Denied: respelled paths (doubled slashes, "/./", case).
		pathCase("Read doubled slash", "Read", home+"/.config//agent-bus/key.pem", true),
		pathCase("Read dot segment", "Read", home+"/.config/./agent-bus/key.pem", true),
		pathCase("Read macOS case", "Read", home+"/Library/Application Support/Agent-Bus/key.pem", true),
		bashCase("Bash doubled slash", "cat ~/.config//agent-bus/key.pem", true),
		bashCase("Bash case", "cat ~/.Config/AGENT-BUS/key.pem", true),

		// Allowed: normal agent-busctl use and unrelated work.
		bashCase("inbox", "agent-busctl inbox", false),
		bashCase("send", `agent-busctl send --to bus-x.agent-2 --body "hello from the store guard test"`, false),
		bashCase("whoami", "agent-busctl whoami --json", false),
		bashCase("trust list", "agent-busctl trust list", false),
		bashCase("unrelated cat", "cat README.md", false),
		bashCase("repo named agent-bus", "cd ~/source/agent-bus && go test ./...", false),
		bashCase("other config dir", "cat ~/.config/agent-bus-other/x.json", false),
		bashCase("claude projects", "ls ~/.claude/projects/", false),
		bashCase("echo trust", "echo trust add", false),
		bashCase("trust addendum", "agent-busctl trust addendum", false),
		pathCase("Read repo file", "Read", home+"/source/agent-bus/README.md", false),
		pathCase("Read other config", "Read", home+"/.config/agent-busx/identities", false),
		{name: "Write elsewhere, content names the store", tool: "Write", input: map[string]any{"file_path": "/tmp/notes.md", "content": big}, deny: false},
		{name: "description names the store", tool: "Bash", input: map[string]any{"command": "ls", "description": "do not cat identities.json"}, deny: false},
		{name: "unguarded tool", tool: "WebFetch", input: map[string]any{"url": "https://example.com/identities.json"}, deny: false},
		{name: "Glob is not guarded", tool: "Glob", input: map[string]any{"pattern": "*", "path": home + "/.config/agent-bus"}, deny: false},

		// Formerly a known gap; denied since PLUGIN-70-FU-GUARD-SHELL-QUOTING.
		bashCase("trust add, quoted subcommand", `agent-busctl "trust" add bus-y`, true),

		// KNOWN GAPS — the guard is best-effort; shell routes around it.
		// These are allowed, and the docs say so.
		bashCase("known gap: cd then relative path", "cd ~/.config && cat agent-bus/key.pem", false),
		bashCase("known gap: quote splitting", `cat ~/.con""fig/agent-bus/identit""ies.json`, false),
		bashCase("known gap: glob in the file name", "cat ~/.config/agent-b?s/identit*", false),
		bashCase("known gap: trust action in a variable", `x=add; agent-busctl trust $x bus-y`, false),
		{name: "known gap: Grep on the store's parent", tool: "Grep", input: map[string]any{"pattern": "Seed", "path": home + "/.config", "output_mode": "content"}, deny: false},
		{name: "known gap: Windows path", tool: "PowerShell", input: map[string]any{"command": `Get-Content C:\Users\u\AppData\Roaming\agent-bus\key.pem`}, deny: false},
	}

	for awkName, dir := range guardAwks(t) {
		t.Run(awkName, func(t *testing.T) {
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					r := runStoreGuard(t, script, dir, guardStdin(c.tool, c.input, home), env)
					if r.stdout != "" {
						t.Errorf("stdout = %q, want empty", r.stdout)
					}
					if c.deny {
						if r.code != 2 {
							t.Fatalf("exit %d, want 2 (deny); stderr %q", r.code, r.stderr)
						}
						if !strings.Contains(r.stderr, "agent-bus:") || !strings.Contains(r.stderr, "Best-effort") {
							t.Errorf("deny reason = %q, want the agent-bus guard message", r.stderr)
						}
						wantWord := "credential store"
						if strings.Contains(c.name, "trust add") {
							wantWord = "trust add"
						}
						if !strings.Contains(r.stderr, wantWord) {
							t.Errorf("deny reason = %q, want it to mention %q", r.stderr, wantWord)
						}
					} else if r.code != 0 || r.stderr != "" {
						t.Errorf("exit %d stderr %q, want exit 0 and no output (allow)", r.code, r.stderr)
					}
				})
			}

			// Fail open: input the guard cannot parse is allowed, even when it
			// names the store.
			for name, stdin := range map[string]string{
				"empty":       "",
				"not JSON":    "cat ~/.config/agent-bus/identities.json",
				"truncated":   `{"tool_name":"Bash","tool_input":{"command":"cat identities.json`,
				"extra close": `{"tool_name":"Bash","tool_input":{"command":"cat identities.json"}}}`,
				"array":       `["Bash","cat identities.json"]`,
			} {
				t.Run("fail open: "+name, func(t *testing.T) {
					r := runStoreGuard(t, script, dir, stdin, env)
					if r.code != 0 || r.stdout != "" || r.stderr != "" {
						t.Errorf("exit %d stdout %q stderr %q, want exit 0 and no output", r.code, r.stdout, r.stderr)
					}
				})
			}

			// JSON escapes are decoded before matching.
			t.Run("escaped command", func(t *testing.T) {
				stdin := `{"tool_name":"Bash","tool_input":{"command":"echo \"x\" && cat ~\/.config\/agent-bus\/key.pem"}}`
				if r := runStoreGuard(t, script, dir, stdin, env); r.code != 2 {
					t.Errorf("exit %d, want 2 (deny)", r.code)
				}
			})

			// AGENT_BUS_IDENTITY in the hook's environment: its value is the
			// store, matched as a whole directory name.
			t.Run("AGENT_BUS_IDENTITY value", func(t *testing.T) {
				idEnv := append([]string{"AGENT_BUS_IDENTITY=/var/ab/store/"}, env...)
				for _, c := range []guardCase{
					bashCase("cat in store", "cat /var/ab/store/key.pem", true),
					bashCase("store itself", "ls /var/ab/store", true),
					bashCase("longer name", "ls /var/ab/store2", false),
					pathCase("Read in store", "Read", "/var/ab/store/session-x.json", true),
					pathCase("Read longer name", "Read", "/var/ab/store2/x", false),
				} {
					r := runStoreGuard(t, script, dir, guardStdin(c.tool, c.input, home), idEnv)
					if want := map[bool]int{true: 2, false: 0}[c.deny]; r.code != want {
						t.Errorf("%s: exit %d, want %d; stderr %q", c.name, r.code, want, r.stderr)
					}
				}
			})

			// A large command with many escapes is decided well inside the
			// hook's 5 s timeout (a timeout fails open).
			t.Run("large command", func(t *testing.T) {
				cmd := strings.Repeat(`printf "%s\n" "a\\b" '"q"'; `, 12000) + "cat ~/.config/agent-bus/key.pem"
				start := time.Now()
				r := runStoreGuard(t, script, dir, guardStdin("Bash", map[string]any{"command": cmd}, home), env)
				el := time.Since(start)
				if r.code != 2 {
					t.Errorf("exit %d, want 2 (deny)", r.code)
				}
				// 4s leaves headroom under a loaded test machine while still
				// failing a quadratic decoder, which took 17-78s here.
				if el > 4*time.Second {
					t.Errorf("took %v on a %d-byte command, want under 4s", el, len(cmd))
				}
			})

			// A broken awk fails open.
			t.Run("fail open: awk missing", func(t *testing.T) {
				d := t.TempDir()
				if err := os.WriteFile(filepath.Join(d, "awk"), []byte("#!/bin/sh\nexit 127\n"), 0o755); err != nil {
					t.Fatal(err)
				}
				r := runStoreGuard(t, script, d, guardStdin("Bash", map[string]any{"command": "cat identities.json"}, home), env)
				if r.code != 0 || r.stdout != "" || r.stderr != "" {
					t.Errorf("exit %d stdout %q stderr %q, want exit 0 and no output", r.code, r.stdout, r.stderr)
				}
			})
		})
	}
}

// TestTrustRemoveGuard (PLUGIN-56-FU-REMOVE-DOWNGRADE): the guard denies a
// model-run `agent-busctl trust remove`, in the same forms it denies
// `trust add`. A removed pin makes a later key change look like a first
// contact. Best-effort, like the rest of the guard: the known-gap row stays
// allowed (a quoted subcommand is denied since
// PLUGIN-70-FU-GUARD-SHELL-QUOTING; a variable is still a gap).
func TestTrustRemoveGuard(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, storeGuardRel)
	home := "/home/u"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=/srv/cfg"}
	cases := []guardCase{
		bashCase("trust remove", "agent-busctl trust remove bus-y.a", true),
		bashCase("trust remove with global flag", "agent-busctl --json trust  remove bus-y.a", true),
		bashCase("trust remove by path", "/opt/plugin/bin/agent-busctl trust\tremove bus-y.a", true),
		bashCase("trust remove after another command", "cd /tmp && agent-busctl trust remove bus-y.a", true),
		bashCase("trust remove quoted plugin path", `"${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" trust remove bus-y.a`, true),
		bashCase("trust remove then semicolon", "agent-busctl trust remove; echo done", true),
		bashCase("trust remove with trailing flag", "agent-busctl trust remove bus-y.a --json", true),
		{name: "PowerShell trust remove .exe", tool: "PowerShell", input: map[string]any{"command": `agent-busctl.exe trust remove bus-y.a`}, deny: true},

		bashCase("trust show", "agent-busctl trust show bus-y.a", false),
		bashCase("trust list", "agent-busctl trust list --json", false),
		bashCase("echo trust remove", "echo trust remove", false),
		bashCase("trust removed", "agent-busctl trust removed", false),
		// Formerly a known gap; denied since PLUGIN-70-FU-GUARD-SHELL-QUOTING.
		bashCase("quoted subcommand", `agent-busctl "trust" remove bus-y.a`, true),
		bashCase("known gap: action in a variable", `x=remove; agent-busctl trust $x bus-y.a`, false),
	}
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
					// Denied for the right reason: the trust remove rule, not
					// the credential-store rule.
					if !strings.Contains(r.stderr, "`agent-busctl trust remove` must be run by the user") || !strings.Contains(r.stderr, "Best-effort") {
						t.Errorf("deny reason = %q, want the trust remove guard message", r.stderr)
					}
				})
			}
		})
	}
}

// testStoreGuardEntry checks hooks.json runs the guard on PreToolUse, in the
// exec form, with the expected matcher and without onFailure (a failure must
// not block the tool call).
func testStoreGuardEntry(t *testing.T, root string) {
	raw, err := os.ReadFile(filepath.Join(root, hooksRel))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Hooks map[string][]struct {
			Matcher *string                      `json:"matcher"`
			Hooks   []map[string]json.RawMessage `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	groups := f.Hooks["PreToolUse"]
	if len(groups) != 1 || len(groups[0].Hooks) != 1 {
		t.Fatalf("PreToolUse: %d groups, want exactly one group with one hook", len(groups))
	}
	g := groups[0]
	if g.Matcher == nil || *g.Matcher != storeGuardMatcher {
		t.Errorf("PreToolUse matcher = %v, want %q", g.Matcher, storeGuardMatcher)
	}
	h := g.Hooks[0]
	var command string
	var args []string
	_ = json.Unmarshal(h["command"], &command)
	_ = json.Unmarshal(h["args"], &args)
	if command != "/bin/sh" || len(args) != 1 || args[0] != storeGuardPlug {
		t.Errorf("PreToolUse hook = %q %q, want /bin/sh [%s]", command, args, storeGuardPlug)
	}
	if _, ok := h["onFailure"]; ok {
		t.Errorf("PreToolUse hook sets onFailure; the guard must fail open")
	}
}
