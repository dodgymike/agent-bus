//go:build linux || darwin

// CONV-EXPIRY-SWEEP-FU-SEND-TOUCH crash-injection evidence: a real SIGKILL in the
// two-phase write of a member MESSAGE record that names a conversation, and what
// recovery then yields for that conversation's idle clock.
//
// The child creates one conversation at the fixed instant touchT0 (injected
// clock), then writes a member message stamped touchT0+500h and is killed:
//
//	touchCrashCommit   after the message COMMIT record is fsynced. The message is
//	                   accepted history, so recovery must rebuild the touch: the
//	                   conversation is NOT evicted at touchT0+721h.
//	touchCrashPrepare  after only the PREPARE record is fsynced. The message is
//	                   not history, so recovery must not touch: the conversation
//	                   IS evicted at touchT0+721h.
package store_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	envTouchCrashPoint = "CONV_TOUCH_CRASH_POINT"
	envTouchCrashDir   = "CONV_TOUCH_CRASH_DIR"

	touchCrashPrepare = "prepare"
	touchCrashCommit  = "commit"
)

// TestConvSendTouchCrashChild is the child half. Without envTouchCrashPoint
// it skips immediately.
func TestConvSendTouchCrashChild(t *testing.T) {
	point := os.Getenv(envTouchCrashPoint)
	if point == "" {
		t.Skip("not a send-touch crash child: " + envTouchCrashPoint + " is unset")
	}
	dir := os.Getenv(envTouchCrashDir)
	if dir == "" {
		t.Fatalf("child: %s=%q but %s is empty", envTouchCrashPoint, point, envTouchCrashDir)
	}

	// No Close anywhere: a graceful Close is what this test rules out.
	st, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: convBusID, Now: func() time.Time { return touchT0 }})
	if err != nil {
		t.Fatalf("child: NewConversationStore: %v", err)
	}
	l, err := wal.Open(wal.LogOptions{Dir: dir, Applier: st})
	if err != nil {
		t.Fatalf("child: wal.Open: %v", err)
	}
	if err := st.Attach(l); err != nil {
		t.Fatalf("child: Attach: %v", err)
	}
	rec, err := st.Create(convCreator, "touch-crash", []string{convRecipient})
	if err != nil {
		t.Fatalf("child: Create: %v", err)
	}
	if !rec.CreatedAt.Equal(touchT0) {
		t.Fatalf("child: CreatedAt = %s, want the injected %s", rec.CreatedAt, touchT0)
	}
	if err := os.WriteFile(filepath.Join(dir, convFirstIDFile), []byte(rec.ID), 0o600); err != nil {
		t.Fatalf("child: recording the conversation id: %v", err)
	}

	e := touchMessageEntry(t, convRecipient, 1, touchT0.Add(500*time.Hour), rec.ID)
	switch point {
	case touchCrashPrepare:
		// Begin returns once the PREPARE record is fsynced; no COMMIT follows.
		if _, err := l.Begin(e); err != nil {
			t.Fatalf("child: Begin: %v", err)
		}
		convKillSelf()
	case touchCrashCommit:
		// Write returns once the COMMIT record is fsynced.
		if _, err := l.Write(e); err != nil {
			t.Fatalf("child: Write: %v", err)
		}
		convKillSelf()
	}
	t.Fatalf("child: unknown crash point %q; THE CRASH WAS NEVER INJECTED", point)
}

func runTouchCrashChild(t *testing.T, dir, point string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConvSendTouchCrashChild$", "-test.v")
	cmd.Env = append(os.Environ(),
		envTouchCrashPoint+"="+point,
		envTouchCrashDir+"="+dir,
	)
	out, err := cmd.CombinedOutput()

	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("send-touch crash child at %q returned err=%v, want an ExitError from SIGKILL; the crash was never injected.\nchild output:\n%s", point, err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("send-touch crash child at %q did not die of SIGKILL (waitstatus %v).\nchild output:\n%s", point, ee.Sys(), out)
	}
	if strings.Contains(string(out), "--- SKIP") {
		t.Fatalf("send-touch crash child at %q SKIPPED; the crash window was never entered.\nchild output:\n%s", point, out)
	}
}

// TestConversationTouchCrashedAfterCommitKeepsConversation — invariants 4 and 5.
// The member message COMMIT is fsynced before the kill, so the send is accepted
// history and recovery must rebuild its touch: the conversation must not be
// evicted at the old (create-based) idle deadline.
func TestConversationTouchCrashedAfterCommitKeepsConversation(t *testing.T) {
	dir := t.TempDir()
	runTouchCrashChild(t, dir, touchCrashCommit)
	id := readFirstConvID(t, dir)

	st, l, _ := openConvStore(t, dir)
	defer l.Close()
	if _, ok := st.Get(id); !ok {
		t.Fatalf("conversation %s missing after recovery; its create was committed before the kill", id)
	}
	if touchEvicts(t, st, id, afterTTL(touchT0)) {
		t.Fatalf("recovery evicted the conversation at create+721h although a member message stamped create+500h was COMMITTED before the kill; the touch must be rebuilt from the durable message record")
	}
	if !touchEvicts(t, st, id, afterTTL(touchT0.Add(500*time.Hour))) {
		t.Fatalf("conversation not evicted once the recovered member send is past the TTL")
	}
}

// TestConversationTouchCrashedAtPrepareDoesNotTouch — invariant 5. Only the
// message PREPARE is fsynced, so the message is not history and must not touch:
// the conversation is evicted at create+721h.
func TestConversationTouchCrashedAtPrepareDoesNotTouch(t *testing.T) {
	dir := t.TempDir()
	runTouchCrashChild(t, dir, touchCrashPrepare)
	id := readFirstConvID(t, dir)

	st, l, _ := openConvStore(t, dir)
	defer l.Close()
	if d := l.Recovered().Dangling; len(d) == 0 {
		t.Fatalf("recovery reports no dangling prepare, but the child was killed between the message prepare fsync and its commit; the crash was not injected where this test believes")
	}
	if _, ok := st.Get(id); !ok {
		t.Fatalf("conversation %s missing after recovery; its create was committed before the kill", id)
	}
	if !touchEvicts(t, st, id, afterTTL(touchT0)) {
		t.Fatalf("recovery kept the conversation alive at create+721h on the strength of a message that never COMMITTED; an un-committed record must not touch")
	}
}
