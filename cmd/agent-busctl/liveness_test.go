package main

import (
	"bufio"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// TestCLILivenessAgainstRealBus drives `agent-busctl liveness` the way an agent
// would: the COMPILED agent-busctl binary against the REAL agent-bus server
// (LIVE-6, invariant 7). It checks the snapshot's id set equals `agents`, the
// --watch NDJSON stream (a reset first, then a removed record when an agent
// leaves), the one-watch-per-identity refusal (exit 7), a clean stop on
// SIGTERM (exit 0), and the usage errors (exit 2).
func TestCLILivenessAgainstRealBus(t *testing.T) {
	b := startArtifactBus(t, 3)
	alpha := b.enrol(t, 0, "alpha")
	beta := b.enrol(t, 1, "beta")
	gamma := b.enrol(t, 2, "gamma")

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	ctl := filepath.Join(t.TempDir(), "agent-busctl-test")
	build := exec.Command("go", "build", "-o", ctl, "./cmd/agent-busctl")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building ./cmd/agent-busctl: %v\n%s", err, out)
	}
	runCtl := func(a artifactAgent, args ...string) (int, string, string) {
		cmd := exec.Command(ctl, append([]string{"--identity", a.dir, "--persist-session"}, args...)...)
		var stdout, stderr strings.Builder
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("running agent-busctl: %v", err)
		}
		return code, stdout.String(), stderr.String()
	}

	// Snapshot: same ids as `agents`, LIVE-7 field set, the caller alive.
	agents := alpha.runJSON(client.ExitOK, "agents")
	var rosterIDs []string
	for _, e := range agents["agents"].([]interface{}) {
		rosterIDs = append(rosterIDs, e.(map[string]interface{})["agent_id"].(string))
	}
	sort.Strings(rosterIDs)

	code, out, errOut := runCtl(alpha, "liveness", "--json")
	if code != client.ExitOK {
		t.Fatalf("liveness --json exit %d\nstdout=%s\nstderr=%s\nserver=%s", code, out, errOut, b.stderr.String())
	}
	var snap struct {
		OK         bool                     `json:"ok"`
		Cursor     string                   `json:"cursor"`
		ThresholdS int64                    `json:"threshold_s"`
		Agents     []map[string]interface{} `json:"agents"`
	}
	if err := json.Unmarshal([]byte(out), &snap); err != nil {
		t.Fatalf("liveness --json stdout is not one object: %v\n%s", err, out)
	}
	if !snap.OK || snap.Cursor == "" || snap.ThresholdS != 90 {
		t.Fatalf("snapshot = %+v, want ok, a cursor and the default threshold 90", snap)
	}
	var liveIDs []string
	for _, e := range snap.Agents {
		for k := range e {
			if k != "agent_id" && k != "state" && k != "age_s" {
				t.Errorf("entry carries %q; the field set is agent_id, state, age_s", k)
			}
		}
		id := e["agent_id"].(string)
		liveIDs = append(liveIDs, id)
		if id == alpha.id && e["state"] != client.LivenessAlive {
			t.Errorf("alpha's own entry is %v, want alive", e)
		}
	}
	if strings.Join(liveIDs, ",") != strings.Join(rosterIDs, ",") {
		t.Fatalf("liveness ids %v != agents ids %v", liveIDs, rosterIDs)
	}

	// Human output names every id and never needs a TTY to run.
	if code, out, errOut := runCtl(alpha, "liveness"); code != client.ExitOK || !strings.Contains(out, beta.id) || !strings.Contains(out, "LAST SEEN") {
		t.Fatalf("liveness (human) exit %d\nstdout=%s\nstderr=%s", code, out, errOut)
	}

	// Usage errors are exit 2 and contact nothing.
	if code, _, _ := runCtl(alpha, "liveness", "--for", "1s"); code != client.ExitUsage {
		t.Fatalf("--for without --watch exit %d, want %d", code, client.ExitUsage)
	}
	if code, _, _ := runCtl(alpha, "liveness", "--watch", "--poll-timeout", "6m"); code != client.ExitUsage {
		t.Fatalf("--poll-timeout above the ceiling exit %d, want %d", code, client.ExitUsage)
	}

	// --watch as a subprocess: NDJSON on stdout.
	watch := exec.Command(ctl, "--identity", beta.dir, "--persist-session", "liveness", "--watch", "--json", "--poll-timeout", "5s", "--for", "60s")
	stdout, err := watch.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var watchErr strings.Builder
	watch.Stderr = &watchErr
	if err := watch.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = watch.Process.Kill() })
	lines := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	next := func(what string) map[string]interface{} {
		t.Helper()
		select {
		case l, ok := <-lines:
			if !ok {
				t.Fatalf("the watch stream ended while waiting for %s; stderr=%s", what, watchErr.String())
			}
			var m map[string]interface{}
			if err := json.Unmarshal([]byte(l), &m); err != nil {
				t.Fatalf("watch line is not JSON: %v\n%s", err, l)
			}
			if _, has := m["ok"]; has {
				t.Fatalf("watch emitted a failure object while waiting for %s: %s", what, l)
			}
			return m
		case <-time.After(30 * time.Second):
			t.Fatalf("no watch record for %s within 30s; stderr=%s server=%s", what, watchErr.String(), b.stderr.String())
		}
		return nil
	}

	first := next("the initial snapshot")
	if first["reset"] != true || len(first["agents"].([]interface{})) != len(rosterIDs) {
		t.Fatalf("first watch record = %v, want reset with all %d agents", first, len(rosterIDs))
	}

	// A second liveness watch on the same identity is refused: exit 7.
	if code, out, _ := beta.run("liveness", "--watch", "--json", "--for", "5s"); code != client.ExitRejected {
		t.Fatalf("second liveness watch on one identity exit %d, want %d; stdout=%s", code, client.ExitRejected, out)
	}

	// gamma leaves; within the bus's 1s sweep the watch reports it removed.
	if code, out, errOut := gamma.run("leave", "--json"); code != client.ExitOK {
		t.Fatalf("gamma leave exit %d\nstdout=%s\nstderr=%s", code, out, errOut)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		rec := next("gamma's removal")
		found := false
		for _, r := range rec["removed"].([]interface{}) {
			if r.(map[string]interface{})["agent_id"] == gamma.id {
				found = true
			}
		}
		// gamma's own leave request is an authenticated request, so a record
		// BEFORE the removal may show gamma alive. The record that reports the
		// removal must not also list it.
		inAgents := false
		for _, e := range rec["agents"].([]interface{}) {
			if e.(map[string]interface{})["agent_id"] == gamma.id {
				inAgents = true
			}
		}
		if found && inAgents {
			t.Fatalf("one record lists gamma as both an entry and removed: %v", rec)
		}
		if found {
			if rec["reset"] != false {
				t.Fatalf("the removed record is a reset: %v", rec)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no removed record for gamma")
		}
	}

	// SIGTERM stops the watch cleanly.
	_ = watch.Process.Signal(syscall.SIGTERM)
	if err := watch.Wait(); err != nil {
		t.Fatalf("watch after SIGTERM: %v (want exit 0); stderr=%s", err, watchErr.String())
	}

	// gamma is gone from the snapshot.
	code, out, _ = runCtl(alpha, "liveness", "--json")
	if code != client.ExitOK || strings.Contains(out, gamma.id) {
		t.Fatalf("after gamma left: exit %d, stdout %s", code, out)
	}
}
