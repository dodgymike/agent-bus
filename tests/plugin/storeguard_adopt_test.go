package plugin

// PLUGIN-86 — store-guard.sh denies a model-run `agent-busctl adopt --from
// <store>`: it copies an enrolled identity into a project store, so only the
// user may run it. A command naming `adopt` without `--from` is allowed: the
// CLI refuses it (exit 2) before reading anything, and requiring `--from`
// keeps a message body containing the word "adopt" from being denied.

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStoreGuardDeniesAdopt(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, storeGuardRel)
	home := "/home/u"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=/srv/cfg"}
	const wantReason = "`agent-busctl adopt` must be run by the user, not by the model."
	deny := func(name, c string) guardCase { return bashCase(name, c, true) }
	allow := func(name, c string) guardCase { return bashCase(name, c, false) }
	cases := []guardCase{
		deny("plain", "agent-busctl adopt --from /srv/old --project-scope ."),
		deny("single-dash flag", "agent-busctl adopt -from /srv/old --project-scope ."),
		deny("=-flag", "agent-busctl adopt --from=/srv/old --project-scope ."),
		deny("scope first", "agent-busctl --project-scope . adopt --from /srv/old"),
		deny("json first", "agent-busctl --json adopt --project-scope . --from /srv/old"),
		deny("from last", "agent-busctl adopt --project-scope . --json --from /srv/old"),
		deny("by path, tab", "/opt/plugin/bin/agent-busctl adopt\t--from /srv/old"),
		deny("quoted plugin path", `"${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" adopt --from /srv/old --project-scope .`),
		deny("after &&", "cd /tmp && agent-busctl adopt --from /srv/old --project-scope ."),
		deny("second line", "echo hi\nagent-busctl adopt --from /srv/old --project-scope ."),
		deny("line continuation", "agent-busctl adopt \\\n  --from /srv/old --project-scope ."),
		deny("quoted verb", `agent-busctl "adopt" --from /srv/old --project-scope .`),
		deny("quoted flag", `agent-busctl adopt "--from" /srv/old --project-scope .`),
		deny("empty-quote split verb", `agent-busctl ad""opt --from /srv/old --project-scope .`),
		{name: "PowerShell .exe", tool: "PowerShell", input: map[string]any{"command": `agent-busctl.exe adopt --from C:\old --project-scope .`}, deny: true},

		allow("help", "agent-busctl adopt --help"),
		allow("no --from (CLI refuses)", "agent-busctl adopt --project-scope ."),
		allow("message body with the word", `agent-busctl send bus-y.a "we should adopt the plan"`),
		allow("echo", "echo adopt --from x"),
		allow("adopted is another word", "agent-busctl adopted --from x"),
		allow("whoami", "agent-busctl whoami --project-scope ."),
		allow("separator before adopt", "agent-busctl whoami; adopt --from x"),
		allow("known gap: verb in a variable", `v=adopt; agent-busctl $v --from /srv/old`),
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
					// Denied by the adopt rule, not the store rule.
					for _, want := range []string{wantReason, "ask the user to run it", "Best-effort", "PLUGIN-86"} {
						if !strings.Contains(r.stderr, want) {
							t.Errorf("deny reason = %q, want it to contain %q", r.stderr, want)
						}
					}
				})
			}
			// A long command that repeats the binary name is decided well
			// inside the 5 s hook timeout (a timeout fails open).
			t.Run("repeated binary name", func(t *testing.T) {
				c := strings.Repeat("agent-busctl adopt x ", 5000) + "; agent-busctl adopt --from /srv/old"
				start := time.Now()
				r := runStoreGuard(t, script, dir, guardStdin("Bash", map[string]any{"command": c}, home), env)
				if el := time.Since(start); el > 2*time.Second {
					t.Errorf("took %v on a %d-byte command, want under 2s", el, len(c))
				}
				if r.code != 2 || !strings.Contains(r.stderr, wantReason) {
					t.Errorf("exit %d stderr %q, want 2 with the adopt reason", r.code, r.stderr)
				}
			})
		})
	}
}
