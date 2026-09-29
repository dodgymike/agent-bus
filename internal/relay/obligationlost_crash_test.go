//go:build linux || darwin

package relay

// ACK-8-FU-D2-OBLIGATIONLOST crash evidence on the relay side, on the shared
// internal/crashinject harness: a real SIGKILL inside the durable write of
// Resume's ABANDONED tombstone, then a restart over the same directory.
//
//	killed at PREPARE  the tombstone is not history: the job is still pending,
//	                   and the next Resume re-detects it and reports it ONCE.
//	                   Nothing was reported before the kill (the hook fires
//	                   only after the tombstone is durable).
//	killed at COMMIT   the tombstone is history: the job is retired, and the
//	                   next Resume reports nothing. The loss is NOT reported
//	                   by this bus — the accepted cost documented in
//	                   cmd/agent-bus/obligationlost.go; the sender's backstop
//	                   is the ack retry engine's horizon_expired bounce.

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dodgymike/agent-bus/internal/crashinject"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	envOLCrashPoint = "RELAY_D2_TOMBSTONE_CRASH_POINT"
	envOLCrashDir   = "RELAY_D2_TOMBSTONE_CRASH_DIR"

	// olHookFile is where the child records a hook call, so the parent can
	// prove nothing was reported before the kill.
	olHookFile = "obligation-lost-hook.log"
)

// TestRelayD2TombstoneCrashChild is the child half; it skips in an ordinary
// run. Its name deliberately does NOT contain the proof's -run pattern, so the
// skip is never a leaf of the proof.
func TestRelayD2TombstoneCrashChild(t *testing.T) {
	at := os.Getenv(envOLCrashPoint)
	if at == "" {
		t.Skip("not a crash child: " + envOLCrashPoint + " is unset")
	}
	dir := os.Getenv(envOLCrashDir)
	if dir == "" {
		t.Fatalf("child: %s is set but %s is empty", envOLCrashPoint, envOLCrashDir)
	}

	// NO Close: a Close that ran would be the graceful shutdown this rules out.
	lg, err := wal.Open(wal.LogOptions{Dir: dir})
	if err != nil {
		t.Fatalf("child: wal.Open: %v", err)
	}
	// Nth = 2: the first outbox write is the PENDING enqueue below, which must
	// complete for real; the second is Resume's ABANDONED tombstone.
	ob, err := NewOutbox(OutboxOptions{BusID: fwdCrashLocalBus, Durable: &crashinject.KillOnNth{Log: lg, Kind: OutboxRecordKind, Nth: 2, At: at}})
	if err != nil {
		t.Fatalf("child: NewOutbox: %v", err)
	}
	olSeed(t, ob, fwdCrashMessage())

	rec := &olRecorder{}
	fwd := olForwarder(t, ob, func(string) (RelayedMessage, bool, error) {
		return RelayedMessage{}, false, errNoAttestation
	}, true, rec)
	// A hook that writes to disk first, so a hook that fired ahead of the
	// tombstone's fsync would leave a trace the parent can see.
	fwd.onObligationLost = func(ObligationLost) {
		f, err := os.OpenFile(filepath.Join(dir, olHookFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err == nil {
			_, _ = f.WriteString("fired\n")
			_ = f.Sync()
			_ = f.Close()
		}
	}
	n, err := fwd.Resume()
	t.Fatalf("child: Resume returned (%d, %v) but the durable log kills this process inside the abandoned tombstone write; the crash was never injected", n, err)
}

func olRunCrashChild(t *testing.T, dir, at string) {
	t.Helper()
	crashinject.RunChild(t, "TestRelayD2TombstoneCrashChild", envOLCrashPoint+"="+at, envOLCrashDir+"="+dir)
}

func olRestartAndResume(t *testing.T, dir string) (*Outbox, []ObligationLost) {
	t.Helper()
	ob, lg := fwdOpenOutbox(t, dir)
	t.Cleanup(func() { _ = lg.Close() })
	rec := &olRecorder{ob: ob}
	fwd := olForwarder(t, ob, func(string) (RelayedMessage, bool, error) {
		return RelayedMessage{}, false, errNoAttestation
	}, true, rec)
	t.Cleanup(func() { closeForwarder(t, fwd) })
	if _, err := fwd.Resume(); err != nil {
		t.Fatalf("Resume after restart: %v", err)
	}
	ev, _ := rec.snapshot()
	return ob, ev
}

func TestObligationLostTombstoneCrashedAtPrepareIsReDetectedOnce(t *testing.T) {
	dir := t.TempDir()
	olRunCrashChild(t, dir, crashinject.AtPrepare)
	if _, err := os.Stat(filepath.Join(dir, olHookFile)); err == nil {
		t.Fatal("the hook fired before the abandoned tombstone was durable (invariant 4)")
	}
	wantJob := DeriveJobID(fwdCrashPeerBus, fwdCrashMessage().OriginMessageID)
	ob, events := olRestartAndResume(t, dir)
	if len(events) != 1 || events[0].JobID != wantJob {
		t.Fatalf("after a crash at the tombstone PREPARE the restart reported %+v, want exactly one report for %s: the job was still pending, so it must be re-detected", events, wantJob)
	}
	if r, ok := ob.Lookup(wantJob); !ok || r.State != OutboxAbandoned {
		t.Fatalf("job %s is %+v after the restart, want abandoned", wantJob, r)
	}
}

func TestObligationLostTombstoneCrashedAfterCommitIsNotReReported(t *testing.T) {
	dir := t.TempDir()
	olRunCrashChild(t, dir, crashinject.AtCommit)
	if _, err := os.Stat(filepath.Join(dir, olHookFile)); err == nil {
		t.Fatal("the child reached the hook; the kill was expected inside the tombstone write, before it returned")
	}
	wantJob := DeriveJobID(fwdCrashPeerBus, fwdCrashMessage().OriginMessageID)
	ob, events := olRestartAndResume(t, dir)
	if len(events) != 0 {
		t.Fatalf("the restart reported %+v for a job whose abandoned tombstone was already durable; the tombstone retires it", events)
	}
	if r, ok := ob.Lookup(wantJob); !ok || r.State != OutboxAbandoned {
		t.Fatalf("job %s is %+v after the restart, want the durable abandoned tombstone", wantJob, r)
	}
}
