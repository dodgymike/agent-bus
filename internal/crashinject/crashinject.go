//go:build linux || darwin

package crashinject

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/wal"
)

// The three points in the two-phase cycle a KillOnNth cuts at.
const (
	// BeforeWrite: not one byte of the transaction reaches the file.
	BeforeWrite = "before-write"
	// AtPrepare: the PREPARE record is fsynced and no COMMIT is ever written.
	AtPrepare = "prepare"
	// AtCommit: the COMMIT record is fsynced; the caller is never told and the
	// in-memory fold never runs.
	AtCommit = "commit"
)

// KillOnNth kills the process at a chosen point in the write path, on the Nth
// write of entry kind Kind.
//
// Counting is not a convenience. A child usually performs several writes of the
// same kind before the one under test (an accept before a settle, an enqueue
// before a hop settle); killing on the first one that arrives would cut the
// wrong transition, and the test would still look like an injected crash while
// asserting something else entirely. Every other kind is passed through
// untouched for the same reason.
//
// It satisfies ack.DurableLog and relay.OutboxDurableLog (both are
// Write(wal.Entry) (wal.Committed, error)).
type KillOnNth struct {
	Log  *wal.Log
	Kind string
	Nth  int
	At   string

	n int
}

// Write passes every entry through to Log except the Nth of Kind, where it
// kills the process at At. An unknown At is returned as an error rather than
// treated as any kill point: the child then fails normally, and RunChild
// refuses a child that did not die of SIGKILL.
func (k *KillOnNth) Write(e wal.Entry) (wal.Committed, error) {
	if e.Kind != k.Kind {
		return k.Log.Write(e)
	}
	k.n++
	if k.n != k.Nth {
		return k.Log.Write(e)
	}
	switch k.At {
	case BeforeWrite:
		KillSelf()
	case AtPrepare:
		if _, err := k.Log.Begin(e); err != nil {
			return wal.Committed{}, err
		}
		// Begin returns only once the PREPARE record is FSYNCED. The Txn is
		// deliberately never resolved and the transaction lock is never
		// released: nothing runs after the kill, so there is nothing to release
		// it for.
		KillSelf()
	case AtCommit:
		c, err := k.Log.Write(e)
		if err != nil {
			return wal.Committed{}, err
		}
		// Write returns only once the COMMIT record is fsynced. The entry is
		// accepted history; the caller is about to not be told.
		KillSelf()
		return c, nil
	}
	return wal.Committed{}, fmt.Errorf("crashinject: unknown kill point %q; no crash was injected", k.At)
}

// KillSelf is a real SIGKILL to this process. Not os.Exit: os.Exit still runs
// the runtime's exit path, and the point is that NOTHING runs.
func KillSelf() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	select {} // unreachable; the signal is not catchable
}

// RunChild re-executes the current test binary running ONLY childTest, with env
// appended to the environment, and REQUIRES that the child died of SIGKILL. It
// returns the child's combined output.
//
// The requirement is the load-bearing part. A child that exited normally — or
// failed to build, or skipped — would leave the parent asserting against a
// directory nothing crashed in, and every assertion would pass for the wrong
// reason. That is the stale-fixture failure mode, and this is the check that
// makes it impossible.
func RunChild(t testing.TB, childTest string, env ...string) []byte {
	t.Helper()

	// A DEADLINE, matching internal/hub/ack_crash_test.go. A child that hangs
	// instead of dying must fail the test in seconds; without a deadline it
	// would hang until the PACKAGE timeout and report as an unrelated panic.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+childTest+"$", "-test.v")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()

	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("crash child %s %v returned err=%v, want an ExitError from SIGKILL.\nIf it exited cleanly the crash was never injected and nothing asserted afterwards is evidence.\nchild output:\n%s", childTest, env, err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("crash child %s %v did not die of SIGKILL (waitstatus %v).\nchild output:\n%s", childTest, env, ee.Sys(), out)
	}
	// A child that SKIPPED is a child that never ran the write path.
	if strings.Contains(string(out), "--- SKIP") {
		t.Fatalf("crash child %s %v SKIPPED; the crash window was never entered.\nchild output:\n%s", childTest, env, out)
	}
	return out
}
