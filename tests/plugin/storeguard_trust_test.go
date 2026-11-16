package plugin

// PLUGIN-70-FU-GUARD-TRUST-LINEAR — store-guard.sh decides `trust add` and
// `trust remove` in linear time, and denies a quoted verb.
//
// The previous single regex (`agent-busctl...( [^;&|]*)? trust add`) took
// 9-21 s under mawk on a ~116 KB command that repeats `agent-busctl`. The
// hook timeout is 5 s and a timeout fails OPEN, so such a command bypassed
// the guard. The rows here run under each installed awk.

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// trustLinearBound is far below the 5 s hook timeout and far above what the
// linear match needs (under 0.1 s at ~116 KB on every awk here), so a loaded
// machine does not make it flaky.
const trustLinearBound = 2 * time.Second

func TestStoreGuardTrustMatchIsLinear(t *testing.T) {
	root := repoRoot(t)
	script := filepath.Join(root, storeGuardRel)
	home := "/home/u"
	env := []string{"HOME=" + home, "XDG_CONFIG_HOME=/srv/cfg"}

	reason := map[string]string{
		"add":    "`agent-busctl trust add` must be run by the user",
		"remove": "`agent-busctl trust remove` must be run by the user",
	}

	type row struct {
		name string
		cmd  string
		verb string // "" = allow
	}
	var rows []row
	for _, verb := range []string{"add", "remove"} {
		v := func(s string) string { return strings.ReplaceAll(s, "VERB", verb) }
		deny := func(name, c string) row { return row{verb + ": " + name, v(c), verb} }
		allow := func(name, c string) row { return row{verb + ": " + name, v(c), ""} }
		rows = append(rows,
			// Quoted verb: denied (new in this task).
			deny("double-quoted verb", `agent-busctl trust "VERB" bus-y.a`),
			deny("single-quoted verb", `agent-busctl trust 'VERB' bus-y.a`),
			deny("quoted verb, no operand", `agent-busctl trust "VERB"`),
			deny("quoted verb, quoted plugin path", `"${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" trust 'VERB' bus-y.a`),
			deny("quoted verb, global flag", `agent-busctl --json trust "VERB" bus-y.a`),
			deny("quoted verb after &&", `cd /tmp && agent-busctl trust "VERB" bus-y.a`),
			deny("quoted verb then ;", `agent-busctl trust 'VERB'; echo done`),
			deny("quoted verb .exe", `agent-busctl.exe trust "VERB" bus-y.a`),
			// Unquoted forms still denied (regression).
			deny("plain", "agent-busctl trust VERB bus-y.a"),
			deny("second line", "echo hi\nagent-busctl trust VERB bus-y.a"),
			deny("second binary name in the part", "agent-busctl agent-busctl trust VERB bus-y.a"),
			// Still allowed.
			allow("quoted longer word", `agent-busctl trust "VERBx" bus-y.a`),
			allow("echo quoted", `echo trust "VERB"`),
			allow("separator before trust", `agent-busctl list; trust "VERB"`),
			allow("pipe before trust", `agent-busctl list | trust 'VERB'`),
		)
	}

	// Crafted ~116 KB commands. Each repeats the binary name so the old
	// regex retried its `[^;&|]*` scan from every occurrence.
	crafted := []row{
		{"crafted: repeated `agent-busctl trust x`, add at the end", strings.Repeat("agent-busctl trust x ", 5600) + "; agent-busctl trust add a.b", "add"},
		{"crafted: repeated binary name, remove at the end", strings.Repeat("agent-busctl ", 9000) + " trust remove a.b", "remove"},
		{"crafted: repeated `agent-busctl trust`, no verb", strings.Repeat("agent-busctl trust ", 6200) + "x", ""},
		{"crafted: repeated quoted .exe binary, no boundary", strings.Repeat(`agent-busctl.exe" trust add`, 4300) + "x", ""},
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
				start := time.Now()
				r := runStoreGuard(t, script, dir, guardStdin("Bash", map[string]any{"command": c.cmd}, home), env)
				el := time.Since(start)
				if r.stdout != "" {
					t.Errorf("stdout = %q, want empty", r.stdout)
				}
				if c.verb == "" {
					if r.code != 0 || r.stderr != "" {
						t.Errorf("exit %d stderr %q, want exit 0 and no output (allow)", r.code, r.stderr)
					}
					return el
				}
				if r.code != 2 {
					t.Fatalf("exit %d, want 2 (deny); stderr %q", r.code, r.stderr)
				}
				// Denied by the trust rule, not the store rule.
				if !strings.Contains(r.stderr, reason[c.verb]) || !strings.Contains(r.stderr, "Best-effort") {
					t.Errorf("deny reason = %q, want it to contain %q", r.stderr, reason[c.verb])
				}
				return el
			}
			for _, c := range rows {
				t.Run(c.name, func(t *testing.T) { check(t, c) })
			}
			for _, c := range crafted {
				t.Run(c.name, func(t *testing.T) {
					if el := check(t, c); el > trustLinearBound {
						t.Errorf("took %v on a %d-byte command, want under %v (hook timeout 5 s fails open)", el, len(c.cmd), trustLinearBound)
					}
				})
			}
		})
	}
}
