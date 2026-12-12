package e2e

// AUTH-1-FU-ACTIVECAP-RETRYAFTER — driven through the COMPILED agent-busctl
// against one real bus started by scripts/bus-serve.sh. No HTTP calls here
// (invariant 7).
//
// With AGENT_BUS_PERSIST_SESSION unset, every agent-busctl call opens a new
// session. After DefaultMaxActiveSessionsPerAgent (32) such calls inside one
// session lifetime the bus refuses the next completion. Before this task the
// agent saw exit 6 and "the bus is at capacity ... retry in a few seconds".
// Now it must see exit 7 (refused), code agent_session_limit, status 429, and a remedy
// that says it is its own count, not to loop, and to persist the session.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type sessionCapErrorDoc struct {
	OK       bool   `json:"ok"`
	Error    string `json:"error"`
	Kind     string `json:"kind"`
	Remedy   string `json:"remedy"`
	Status   int    `json:"status"`
	ExitCode int    `json:"exit_code"`
	Code     string `json:"code"`
}

func TestSessionCapRetryAfterEndToEnd(t *testing.T) {
	repo := repoRoot(t)
	base := t.TempDir()
	port := freePorts(t, 1)[0]

	bs := &bus{
		name:    "sessioncap",
		root:    filepath.Join(base, "bus"),
		listen:  fmt.Sprintf("127.0.0.1:%d", port),
		url:     fmt.Sprintf("https://127.0.0.1:%d", port),
		runDir:  filepath.Join(base, "bus", "run"),
		dataDir: filepath.Join(base, "bus", "data"),
	}
	bs.server = filepath.Join(bs.runDir, "bin", "agent-bus")
	mustMkdir(t, bs.runDir)
	mustMkdir(t, bs.dataDir)

	f := &fixture{repo: repo}
	binDir := filepath.Join(base, "bin")
	mustMkdir(t, binDir)
	f.ctl = filepath.Join(binDir, "agent-busctl")
	build := exec.Command("go", "build", "-o", f.ctl, "./cmd/agent-busctl")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("BLOCKED: could not build cmd/agent-busctl: %v\n%s", err, out)
	}

	t.Cleanup(func() { _ = f.serve(t, bs, "stop") })
	f.mustServe(t, bs, "start")
	f.mustServe(t, bs, "stop")

	raw := mustRun(t, "invite mint", nil, bs.server,
		"invite", "mint", "-data-dir", bs.dataDir, "-bus-address", bs.url,
		"-label", "sessioncap", "-json")
	var inv inviteDoc
	decode(t, "invite mint", raw, &inv)
	if !inv.OK || inv.BusID == "" {
		t.Fatalf("invite mint returned an unusable document: %s", raw)
	}
	dir := filepath.Join(base, "identity")
	mustMkdir(t, dir)
	invPath := filepath.Join(dir, "invite.json")
	if err := os.WriteFile(invPath, []byte(strings.TrimSpace(raw)+"\n"), 0o600); err != nil {
		t.Fatalf("writing invite: %v", err)
	}
	f.mustServe(t, bs, "start")

	raw = mustRun(t, "enrol", nil, f.ctl, "--identity", dir, "--json", "enrol", "--invite-file", invPath, "--name", "sessioncap")
	var doc enrolDoc
	decode(t, "enrol", raw, &doc)
	if !doc.OK || doc.AgentID == "" {
		t.Fatalf("enrol returned an unusable document: %s", raw)
	}
	who := agent{identity: dir, id: doc.AgentID}

	// Each call opens a fresh session (no AGENT_BUS_PERSIST_SESSION reaches
	// the child: childEnv strips every ambient AGENT_BUS_* entry). The cap is
	// 32; enrolment may already hold some, so the refusal must come within
	// 33 calls. 40 bounds the loop.
	var res runResult
	calls := 0
	for calls < 40 {
		calls++
		// ctlPaced waits out the bus's separate per-source auth rate limit
		// (429 "rate limit exceeded", exit 6), which is not this cap.
		res = f.ctlPaced(t, who, "--json", "agents")
		if res.code != 0 {
			break
		}
	}
	if res.code == 0 {
		t.Fatalf("40 session-opening calls all succeeded; the per-agent cap of 32 did not refuse any")
	}
	if calls > 33 {
		t.Fatalf("first refusal on call %d, want at most 33", calls)
	}
	if res.code != 7 {
		t.Fatalf("call %d: exit %d, want 7 (refused: per-agent session limit)\nstdout:\n%s\nstderr:\n%s", calls, res.code, res.stdout, res.stderr)
	}
	var e sessionCapErrorDoc
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &e); err != nil {
		t.Fatalf("--json failure output is not one JSON object: %v\nstdout:\n%s\nstderr:\n%s", err, res.stdout, res.stderr)
	}
	if e.OK || e.Kind != "rejected" || e.Status != 429 || e.ExitCode != 7 || e.Code != "agent_session_limit" {
		t.Fatalf("failure document = %+v, want ok=false kind=rejected status=429 exit_code=7 code=agent_session_limit", e)
	}
	for _, want := range []string{"holds 32 active sessions", "limit of 32", "oldest session expires in"} {
		if !strings.Contains(e.Error, want) {
			t.Errorf("error %q does not contain %q", e.Error, want)
		}
	}
	if strings.Contains(e.Error, "…") {
		t.Errorf("error %q was truncated by the client's detail limit", e.Error)
	}
	if strings.Contains(e.Error, "server at capacity") {
		t.Errorf("error %q still blames the server", e.Error)
	}
	for _, want := range []string{"THIS identity's own count", "Do not retry in a loop", "AGENT_BUS_PERSIST_SESSION=1"} {
		if !strings.Contains(e.Remedy, want) {
			t.Errorf("remedy %q does not contain %q", e.Remedy, want)
		}
	}

	t.Logf("refused on call %d; --json document: %s", calls, strings.TrimSpace(res.stdout))

	// Without --json, the same failure reaches a human on stderr with the
	// remedy, and the same exit code.
	// ctlPaced only recognises the throttle in --json output, so pace the
	// human-mode call here.
	var plain runResult
	for deadline := time.Now().Add(60 * time.Second); ; {
		plain = f.ctlRun(t, who, "agents")
		if plain.code != 6 || !strings.Contains(plain.stderr, "rate limit exceeded") || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Second)
	}
	if plain.code != 7 || !strings.Contains(plain.stdout+plain.stderr, "AGENT_BUS_PERSIST_SESSION=1") {
		t.Fatalf("human-mode refusal: exit %d, want 7 with the remedy\nstdout:\n%s\nstderr:\n%s", plain.code, plain.stdout, plain.stderr)
	}
}
