package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-142: the desktop app runs no plugin monitor, so the plugin also
// starts `watch --signal --rewake` from an asyncRewake hook. These tests pin:
//
//   - the rewake waiter exits 2 with exactly the metadata-only wake line on
//     stderr and nothing on stdout, and never exits 2 for anything else;
//   - one message wakes a session once per credential store, whichever wake
//     path (rewake hook, Stop hook, monitor) announces it first;
//   - the newest waiter of a store supersedes older ones;
//   - the rewake waiter never long-polls (the bus admits one /v1/wait per
//     agent, and the monitor holds it).

const rewakeSecret = "rewake body text that must never be printed"

const rewakeWantLine = "agent-bus: 1 new message(s) from bus-x.alice-1. Run agent-busctl inbox --wake-read to read them."

// fastRewake shortens the waiter's read interval for one test.
func fastRewake(t *testing.T) {
	t.Helper()
	old := rewakePollInterval
	rewakePollInterval = 20 * time.Millisecond
	t.Cleanup(func() { rewakePollInterval = old })
}

func rewakeRun(t *testing.T, b *stubBus, forDur string, extra ...string) cliResult {
	t.Helper()
	args := append([]string{"watch", "--signal", "--rewake", "--for", forDur}, extra...)
	return b.run(t, "", false, false, args...)
}

func assertNoWaitPoll(t *testing.T, b *stubBus) {
	t.Helper()
	if n := len(b.calls(stubRouteWait)); n != 0 {
		t.Fatalf("the rewake waiter long-polled /v1/wait %d time(s); it must use the non-parking read only", n)
	}
}

func TestWatchRewakeWakesOnce(t *testing.T) {
	fastRewake(t)
	b := newStubBus(t, "bus-x.agent-1", newHookStub(t, rewakeSecret).handler)
	allowSender(t, b, "bus-x.alice-1")

	res := rewakeRun(t, b, "10s")
	if res.Code != 2 {
		t.Fatalf("exit %d, want 2 (a wake)\nstdout %q\nstderr %q", res.Code, res.Stdout, res.Stderr)
	}
	if res.Stdout != "" {
		t.Fatalf("stdout %q; the rewake waiter never writes stdout", res.Stdout)
	}
	if res.Stderr != rewakeWantLine+"\n" {
		t.Fatalf("stderr %q, want exactly the wake line %q", res.Stderr, rewakeWantLine)
	}
	if strings.Contains(res.Stderr, rewakeSecret) {
		t.Fatal("a message body reached the wake output")
	}
	assertNoWaitPoll(t, b)

	// The same unread message does not wake again.
	res = rewakeRun(t, b, "300ms")
	if res.Code != 0 || res.Stdout != "" || strings.Contains(res.Stderr, "new message") {
		t.Fatalf("second waiter: exit %d stdout %q stderr %q; want exit 0 and no wake for an announced message", res.Code, res.Stdout, res.Stderr)
	}
}

func TestWatchRewakeAndStopHookWakeOnce(t *testing.T) {
	fastRewake(t)

	t.Run("Stop first", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t, rewakeSecret).handler)
		allowSender(t, b, "bus-x.alice-1")
		out := decodeHook(t, stopRun(t, b, strings.NewReader(stopInactive), false))
		if out == nil || out.HookSpecificOutput == nil || out.HookSpecificOutput.AdditionalContext != rewakeWantLine {
			t.Fatalf("Stop hook: %+v; want the wake line", out)
		}
		res := rewakeRun(t, b, "300ms")
		if res.Code != 0 || strings.Contains(res.Stderr, "new message") {
			t.Fatalf("rewake after Stop: exit %d stderr %q; want no second wake", res.Code, res.Stderr)
		}
	})

	t.Run("rewake first", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t, rewakeSecret).handler)
		allowSender(t, b, "bus-x.alice-1")
		if res := rewakeRun(t, b, "10s"); res.Code != 2 {
			t.Fatalf("rewake: exit %d stderr %q; want 2", res.Code, res.Stderr)
		}
		res := stopRun(t, b, strings.NewReader(stopInactive), false)
		if res.Code != 0 || res.Stdout != "" {
			t.Fatalf("Stop after rewake: stdout %q; want no second announcement", res.Stdout)
		}
	})

	t.Run("a new message wakes again", func(t *testing.T) {
		stub := newHookStub(t, rewakeSecret)
		b := newStubBus(t, "bus-x.agent-1", stub.handler)
		allowSender(t, b, "bus-x.alice-1")
		if res := rewakeRun(t, b, "10s"); res.Code != 2 {
			t.Fatalf("first: exit %d; want 2", res.Code)
		}
		stub.mu.Lock()
		stub.msgs = append(stub.msgs, stubMessage(2, "bus-x.alice-1", "bus-x.agent-1", "second"))
		stub.mu.Unlock()
		res := rewakeRun(t, b, "10s")
		if res.Code != 2 || res.Stderr != rewakeWantLine+"\n" {
			t.Fatalf("second message: exit %d stderr %q; want 2 and a wake for the one new message", res.Code, res.Stderr)
		}
	})
}

// monitorAndInboxStub serves /v1/wait once with the inbox stub's messages
// (as the monitor sees them), then parks, and /v1/messages from the inbox
// stub.
func monitorAndInboxStub(t *testing.T, stub *hookStub) http.HandlerFunc {
	served := false
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != stubRouteWait {
			stub.handler(w, r)
			return
		}
		stub.mu.Lock()
		first := !served
		served = true
		msgs := append([]client.Message(nil), stub.msgs...)
		stub.mu.Unlock()
		if first {
			stubWriteJSON(w, http.StatusOK, client.Batch{Messages: msgs, Cursor: "w-1"})
			return
		}
		<-r.Context().Done()
	}
}

func TestWatchSignalMonitorAndRewakeWakeOnce(t *testing.T) {
	fastRewake(t)
	stub := newHookStub(t, rewakeSecret)
	b := newStubBus(t, "bus-x.agent-1", monitorAndInboxStub(t, stub))
	allowSender(t, b, "bus-x.alice-1")

	mon := b.run(t, "", false, false, "watch", "--signal", "--for", "500ms")
	if got := stdoutLines(mon.Stdout); len(got) != 1 || got[0] != rewakeWantLine {
		t.Fatalf("monitor stdout %q; want the one wake line\nstderr %s", mon.Stdout, mon.Stderr)
	}
	res := rewakeRun(t, b, "300ms")
	if res.Code != 0 || strings.Contains(res.Stderr, "new message") {
		t.Fatalf("rewake after the monitor announced: exit %d stderr %q; want no second wake", res.Code, res.Stderr)
	}
}

func TestWatchRewakeNeverExits2Otherwise(t *testing.T) {
	fastRewake(t)
	cases := []struct {
		name string
		args []string
		want int
		why  string
	}{
		{"no --for", []string{"watch", "--signal", "--rewake"}, 1, "--rewake needs --signal"},
		{"no --signal", []string{"watch", "--rewake", "--for", "1s"}, 1, "--rewake needs --signal"},
		{"other watch flag", []string{"watch", "--signal", "--rewake", "--for", "1s", "--limit", "5"}, 1, "limit"},
		{"unknown flag", []string{"watch", "--signal", "--rewake", "--for", "1s", "--nope"}, 1, "nope"},
		{"stray argument", []string{"watch", "--signal", "--rewake", "--for", "1s", "extra"}, 1, "extra"},
		{"--for too long", []string{"watch", "--signal", "--rewake", "--for", "25h"}, 1, "at most"},
		{"help", []string{"watch", "--signal", "--rewake", "--for", "1s", "--help"}, 1, "help is not printed"},
		{"json", []string{"--json", "watch", "--signal", "--rewake", "--for", "1s", "--nope"}, 1, "nope"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b := newStubBus(t, "bus-x.agent-1", newHookStub(t, rewakeSecret).handler)
			allowSender(t, b, "bus-x.alice-1")
			res := b.run(t, "", false, false, tc.args...)
			if res.Code != tc.want || res.Stdout != "" || !strings.Contains(res.Stderr, tc.why) {
				t.Fatalf("exit %d stdout %q stderr %q; want exit %d, empty stdout, stderr naming %q", res.Code, res.Stdout, res.Stderr, tc.want, tc.why)
			}
		})
	}

	t.Run("bus down", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t, rewakeSecret).handler)
		allowSender(t, b, "bus-x.alice-1")
		b.srv.Close()
		res := rewakeRun(t, b, "300ms")
		if res.Code == 2 || res.Stdout != "" || res.Stderr == "" {
			t.Fatalf("exit %d stdout %q stderr %q; want no wake, no stdout, a diagnostic", res.Code, res.Stdout, res.Stderr)
		}
	})

	t.Run("sender not allowlisted", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t, rewakeSecret).handler)
		allowSender(t, b, "bus-x.bob-1")
		res := rewakeRun(t, b, "300ms")
		if res.Code != 0 || strings.Contains(res.Stderr, "new message") {
			t.Fatalf("exit %d stderr %q; want exit 0 and no wake", res.Code, res.Stderr)
		}
	})

	t.Run("spent budget", func(t *testing.T) {
		b := newStubBus(t, "bus-x.agent-1", newHookStub(t, rewakeSecret).handler)
		allowSender(t, b, "bus-x.alice-1")
		s := openSigStore(t, b.Dir)
		for i := 0; i < client.DefaultWakeBudgetPerHour; i++ {
			if _, err := s.ConsumeWake(signalSessionKey, client.WakeLimits{}, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		res := rewakeRun(t, b, "300ms")
		if res.Code != 0 || !strings.Contains(res.Stderr, "not waking") {
			t.Fatalf("exit %d stderr %q; want exit 0 and a not-waking note", res.Code, res.Stderr)
		}
	})
}

func TestWatchRewakeNoIdentityExitsAtOnce(t *testing.T) {
	fastRewake(t)
	b := newStubBus(t, "bus-x.agent-1", newHookStub(t, rewakeSecret).handler)
	missing := filepath.Join(t.TempDir(), "no-store")
	var start = time.Now()
	var stdout, stderr bytes.Buffer
	code := runWithTTY(context.Background(), []string{"--identity", missing, "--bus", b.srv.URL, "watch", "--signal", "--rewake", "--for", "30s"},
		strings.NewReader(""), &stdout, &stderr, emptyEnv, false, false)
	res := cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
	if res.Code != 0 || res.Stdout != "" {
		t.Fatalf("exit %d stdout %q stderr %q; want exit 0", res.Code, res.Stdout, res.Stderr)
	}
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("took %s; with no identity the waiter must exit at once, not wait out --for", el)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("the store directory was created (stat err %v)", err)
	}
}

func TestWatchRewakeNewestWaiterWins(t *testing.T) {
	fastRewake(t)
	b := newStubBus(t, "bus-x.agent-1", newHookStub(t).handler) // nothing waiting
	allowSender(t, b, "bus-x.alice-1")
	done := make(chan cliResult, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { done <- b.runCtx(t, ctx, "", false, false, "watch", "--signal", "--rewake", "--for", "30s") }()

	owner := filepath.Join(b.Dir, rewakeOwnerFileName)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(owner); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the waiter never recorded itself")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A newer waiter records its own token.
	if err := writeFileAtomic(owner, []byte("newer-waiter-token\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.Code != 0 || !strings.Contains(res.Stderr, "newer waiter") {
			t.Fatalf("exit %d stderr %q; want exit 0, superseded", res.Code, res.Stderr)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a superseded waiter kept running")
	}
}

func TestClaimWake(t *testing.T) {
	dir := privateTempDir(t)
	calls := 0
	announce := func(ok bool) func([]string) bool {
		return func(fresh []string) bool { calls++; return ok }
	}

	// Not announced (budget spent, say): not recorded, so a later path may.
	if called, err := claimWake(dir, []string{"a", "b"}, announce(false)); err != nil || !called {
		t.Fatalf("called %v err %v", called, err)
	}
	var got []string
	if called, err := claimWake(dir, []string{"a", "b"}, func(f []string) bool { got = f; return true }); err != nil || !called {
		t.Fatalf("called %v err %v", called, err)
	}
	if strings.Join(got, ",") != "a,b" {
		t.Fatalf("fresh %v, want a,b (an unannounced claim records nothing)", got)
	}
	calls = 0
	if called, err := claimWake(dir, []string{"a", "b", ""}, announce(true)); err != nil || called || calls != 0 {
		t.Fatalf("all claimed: called %v err %v calls %d; want announce not called", called, err, calls)
	}
	got = nil
	if _, err := claimWake(dir, []string{"b", "c"}, func(f []string) bool { got = f; return true }); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "c" {
		t.Fatalf("fresh %v, want c", got)
	}

	// Record file: ids only, mode 0600, bounded.
	path := filepath.Join(dir, wakeClaimFileName)
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("record mode %v err %v; want 0600", fi, err)
	}
	many := make([]string, wakeClaimMaxIDs+10)
	for i := range many {
		many[i] = "m-" + itoa(i)
	}
	if _, err := claimWake(dir, many, func([]string) bool { return true }); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	var doc wakeClaimDoc
	if err := json.Unmarshal(raw, &doc); err != nil || len(doc.IDs) != wakeClaimMaxIDs || doc.IDs[len(doc.IDs)-1] != many[len(many)-1] {
		t.Fatalf("record holds %d ids (err %v); want the newest %d", len(doc.IDs), err, wakeClaimMaxIDs)
	}

	// A corrupt record is treated as empty and replaced.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	got = nil
	if _, err := claimWake(dir, []string{"a"}, func(f []string) bool { got = f; return true }); err != nil || len(got) != 1 {
		t.Fatalf("corrupt record: fresh %v err %v; want a", got, err)
	}

	// A held lock times out and announce is not called.
	release, err := lockWakeClaim(filepath.Join(dir, wakeClaimLockName), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	old := wakeClaimLockTimeout
	wakeClaimLockTimeout = 50 * time.Millisecond
	defer func() { wakeClaimLockTimeout = old }()
	calls = 0
	called, err := claimWake(dir, []string{"z"}, announce(true))
	release()
	if err == nil || called || calls != 0 {
		t.Fatalf("held lock: called %v err %v calls %d; want an error and no announce", called, err, calls)
	}
}

// A panic in the waiter must not exit 2: that would wake the session and show
// the model a stack trace.
func TestWatchRewakePanicExits1(t *testing.T) {
	fastRewake(t)
	old := rewakeCheckFn
	rewakeCheckFn = func(context.Context, *client.Client, func(string, ...interface{})) (string, error) {
		panic("injected panic with data " + rewakeSecret)
	}
	t.Cleanup(func() { rewakeCheckFn = old })
	b := newStubBus(t, "bus-x.agent-1", newHookStub(t, rewakeSecret).handler)
	allowSender(t, b, "bus-x.alice-1")
	res := rewakeRun(t, b, "5s")
	if res.Code != 1 || res.Stdout != "" || strings.Contains(res.Stderr, "new message") || strings.Contains(res.Stderr, rewakeSecret) || !strings.Contains(res.Stderr, "internal error") {
		t.Fatalf("exit %d stdout %q stderr %q; want exit 1, an internal-error line, no wake line and no panic value", res.Code, res.Stdout, res.Stderr)
	}
}
