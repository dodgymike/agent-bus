package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// TestWatchNoIdentitySignalForRemainingBudget (PLUGIN-81): when an identity
// appears during the `watch --signal` identity wait, the time already spent
// waiting is subtracted from --for, so the watch that follows is bounded by
// the REMAINING budget. If the full --for were passed on, the run would end
// about (install time + --for) after it started.
//
// Timing, all measured from the process start: --for is 4s and the identity
// is installed after about 2.5s. The correct run ends near 4s. A run that
// used the full budget would end no earlier than install time + 4s, which is
// at least 6.5s. The upper bound is --for + 1s = 5s, so the correct run has
// about 1s of slack for scheduler delay and the wrong one overshoots by at
// least 1.5s. The stub bus never answers a wait, so only --for can end the
// watch.
func TestWatchNoIdentitySignalForRemainingBudget(t *testing.T) {
	const (
		forBudget = 4 * time.Second
		appearAt  = 2500 * time.Millisecond
	)
	project, scoped := noIdentityScope(t)
	shortIdentityPoll(t)

	bus := signalBus(t) // no batches: a wait blocks until the client gives up
	bus.mu.Lock()
	bus.PinDirs = append(bus.PinDirs, scoped)
	bus.mu.Unlock()

	// Build the complete store elsewhere and move it into place in one
	// rename, so the waiting watch never sees a partial store.
	staging := filepath.Join(t.TempDir(), "store")
	copyStoreFiles(t, bus.Dir, staging)
	seedSignalStore(t, staging, true)
	if err := os.MkdirAll(filepath.Dir(scoped), 0o700); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	stdout, stderr, done := startWatch(context.Background(), "--project-scope", project, "--bus", bus.srv.URL,
		"watch", "--signal", "--for", forBudget.String(), "--poll-timeout", "30s")

	time.Sleep(appearAt)
	select {
	case code := <-done:
		t.Fatalf("watch exited %d before the identity existed\nstdout: %q\nstderr: %q", code, stdout.String(), stderr.String())
	default:
	}
	installed := time.Since(start)
	if err := os.Rename(staging, scoped); err != nil {
		t.Fatal(err)
	}

	code := waitExit(t, done, stdout, stderr)
	elapsed := time.Since(start)

	if installed > 3500*time.Millisecond {
		// A skip would pass vacuously; a slow host is reported as a failure.
		t.Fatalf("identity installed after %s, expected about %s: host too slow to tell the budgets apart", installed, appearAt)
	}
	if code != client.ExitOK && code != client.ExitEmpty {
		t.Fatalf("exit = %d, want %d or %d (--for elapsed with a working identity)\nstderr: %q", code, client.ExitOK, client.ExitEmpty, stderr.String())
	}
	if elapsed < forBudget-200*time.Millisecond {
		t.Fatalf("watch ended after %s, before --for %s elapsed (exit %d)\nstderr: %q", elapsed, forBudget, code, stderr.String())
	}
	limit := forBudget + time.Second
	if elapsed > limit {
		t.Fatalf("watch ended after %s (identity installed at %s, --for %s): it ran past the remaining budget, limit %s (exit %d)\nstderr: %q",
			elapsed, installed, forBudget, limit, code, stderr.String())
	}
	if got := stdout.String(); got != "" {
		t.Fatalf("stdout = %q; want nothing (no message was sent)", got)
	}
}
