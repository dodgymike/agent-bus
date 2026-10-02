package e2e

import (
	"os/exec"
	"strings"
	"testing"
)

// TestE2ERunStripsAgentBusEnv is LIVE-19's proof: run(), the shared helper
// most e2e commands go through (the CLI, the server and bus-serve.sh), must
// not pass an AGENT_BUS_* variable from the invoking shell to the child. Only
// the AGENT_BUS_* values the test passes as extraEnv may reach it. Three
// launches in liveness_e2e_test.go build their exec.Cmd directly rather than
// through run() and do not get this strip yet (a separate follow-up).
//
// It drives run() itself (not childEnv alone), so reverting run() to
// append(os.Environ(), extraEnv...) turns it red.
func TestE2ERunStripsAgentBusEnv(t *testing.T) {
	envBin, err := exec.LookPath("env")
	if err != nil {
		t.Fatalf("env(1) not found on PATH; this test needs it to read a child's environment: %v", err)
	}

	// Ambient values that must NOT reach the child. AGENT_BUS_URL is the one
	// the task names: the CLI gives it precedence over the identity's bus.
	ambient := map[string]string{
		"AGENT_BUS_URL":       "https://ambient-leak.invalid:1",
		"AGENT_BUS_IDENTITY":  "/nonexistent/ambient-leak-identity",
		"AGENT_BUS_AGENT_ID":  "ambient.leak",
		"AGENT_BUS_LISTEN":    "127.0.0.1:1",
		"AGENT_BUS_DATA_DIR":  "/nonexistent/ambient-leak-data",
		"AGENT_BUS_LIVE19_XX": "ambient",
	}
	for k, v := range ambient {
		t.Setenv(k, v)
	}
	// A non-AGENT_BUS_ variable must still pass through: the fix strips one
	// prefix, it does not empty the environment.
	t.Setenv("E2E_LIVE19_KEEP", "kept")

	res := run(t, []string{"AGENT_BUS_AGENT_ID=explicit.agent"}, envBin)
	if res.code != 0 {
		t.Fatalf("env exited %d\nstderr:\n%s", res.code, res.stderr)
	}

	got := map[string][]string{}
	lines := 0
	for _, line := range strings.Split(res.stdout, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		lines++
		got[k] = append(got[k], v)
	}
	if lines == 0 {
		t.Fatalf("child printed no environment at all; nothing was checked\nstdout:\n%q", res.stdout)
	}

	for k := range got {
		if !strings.HasPrefix(k, "AGENT_BUS_") {
			continue
		}
		if k != "AGENT_BUS_AGENT_ID" {
			t.Errorf("ambient %s=%v reached the child; run() must strip every AGENT_BUS_* entry", k, got[k])
		}
	}
	if v := got["AGENT_BUS_AGENT_ID"]; len(v) != 1 || v[0] != "explicit.agent" {
		t.Errorf("AGENT_BUS_AGENT_ID in child = %v, want exactly [explicit.agent] (the extraEnv value, no ambient duplicate)", v)
	}
	if v := got["E2E_LIVE19_KEEP"]; len(v) != 1 || v[0] != "kept" {
		t.Errorf("E2E_LIVE19_KEEP in child = %v, want [kept]: non-AGENT_BUS_ variables must pass through", v)
	}
	if _, ok := got["PATH"]; !ok {
		t.Errorf("PATH missing from child environment: run() must keep the ambient environment apart from AGENT_BUS_*")
	}
}
