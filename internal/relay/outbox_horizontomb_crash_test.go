//go:build linux || darwin

package relay

// RELAY-15-FU-SWEEP-TOMBSTONE crash evidence, on the shared internal/crashinject
// harness: a real SIGKILL inside the durable write of a horizon drop's
// `abandoned` record, then restarts over the same directory.
//
//	killed at PREPARE  the tombstone is not history. The next boot detects the
//	                   drop again, logs it ONCE at ERROR and writes exactly one
//	                   tombstone, at an index past the burned prepare.
//	killed at COMMIT   the tombstone is history. The next boot logs NO error
//	                   for the job and writes nothing: no duplicate settlement.
//
// In both cases a THIRD boot is quiet and writes nothing.

import (
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/crashinject"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	envHTCrashPoint = "RELAY_SWEEP_TOMBSTONE_CRASH_POINT"
	envHTCrashDir   = "RELAY_SWEEP_TOMBSTONE_CRASH_DIR"
)

// TestOutboxDropTombstoneCrashChild is the child half; it skips in an ordinary
// run. Its name deliberately does NOT contain the proof's -run pattern, so the
// skip is never a leaf of the proof.
func TestOutboxDropTombstoneCrashChild(t *testing.T) {
	at := os.Getenv(envHTCrashPoint)
	if at == "" {
		t.Skip("not a crash child: " + envHTCrashPoint + " is unset")
	}
	dir := os.Getenv(envHTCrashDir)
	if dir == "" {
		t.Fatalf("child: %s is set but %s is empty", envHTCrashPoint, envHTCrashDir)
	}
	// NO Close: a Close that ran would be the graceful shutdown this rules out.
	lg, err := wal.Open(wal.LogOptions{Dir: dir})
	if err != nil {
		t.Fatalf("child: wal.Open: %v", err)
	}
	// The job is enqueued under a clock one hour past a full horizon ago, and
	// the clock then returns to real time, so the sweep drops it.
	var mu sync.Mutex
	now := time.Now().Add(-(OutboxRetryHorizon + time.Hour))
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	// Nth = 2: write 1 is the PENDING enqueue, which completes for real; write
	// 2 is the drop's ABANDONED tombstone.
	ob, err := NewOutbox(OutboxOptions{BusID: obLocalBus, Now: clock,
		Durable: &crashinject.KillOnNth{Log: lg, Kind: OutboxRecordKind, Nth: 2, At: at}})
	if err != nil {
		t.Fatalf("child: NewOutbox: %v", err)
	}
	if _, err := ob.Enqueue(obJob(t, 1)); err != nil {
		t.Fatalf("child: Enqueue: %v", err)
	}
	mu.Lock()
	now = time.Now()
	mu.Unlock()
	n, err := ob.RecordDroppedJobs()
	t.Fatalf("child: RecordDroppedJobs returned (%d, %v) but the durable log kills this process inside the tombstone write; the crash was never injected", n, err)
}

// htBoot is one server start over dir: replay, then Attach — the order
// main.go uses. It returns the outbox and the captured log.
func htBoot(t *testing.T, dir string) (*Outbox, *obLogSink) {
	t.Helper()
	sink := &obLogSink{}
	ob, err := NewOutbox(OutboxOptions{BusID: obLocalBus, Logger: logging.New(sink, logging.LevelDebug)})
	if err != nil {
		t.Fatalf("NewOutbox: %v", err)
	}
	lg, err := wal.Open(wal.LogOptions{Dir: dir, Applier: ob})
	if err != nil {
		t.Fatalf("wal.Open(%s): %v", dir, err)
	}
	if err := ob.Attach(lg); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if err := lg.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return ob, sink
}

// htOutboxHistory returns the committed outbox records for jobID and asserts
// no WAL index was ever handed out twice (invariant 1).
func htOutboxHistory(t *testing.T, dir, jobID string) []wal.Committed {
	t.Helper()
	seen := map[uint64]bool{}
	var out []wal.Committed
	for _, c := range obReplayCommitted(t, dir) {
		for _, idx := range []uint64{c.PrepareIndex, c.CommitIndex} {
			if seen[idx] {
				t.Fatalf("WAL index %d was issued twice; recovery must advance past a burned index, never reuse it", idx)
			}
			seen[idx] = true
		}
		if c.Entry.Kind != OutboxRecordKind {
			continue
		}
		r, err := DecodeOutboxRecord(c.Entry.Body)
		if err != nil {
			t.Fatalf("a committed outbox record does not decode: %v", err)
		}
		if r.JobID == jobID {
			out = append(out, c)
		}
	}
	return out
}

func htAbandonedCommits(t *testing.T, hist []wal.Committed) []wal.Committed {
	t.Helper()
	var out []wal.Committed
	for _, c := range hist {
		r, _ := DecodeOutboxRecord(c.Entry.Body)
		if r.State == OutboxAbandoned {
			out = append(out, c)
		}
	}
	return out
}

func TestOutboxHorizonTombstoneCrash(t *testing.T) {
	jobID := DeriveJobID(obPeerBus, obMessageID(t, 1))
	for _, tc := range []struct {
		at             string
		wantBootErrors int
	}{
		{crashinject.AtPrepare, 1},
		{crashinject.AtCommit, 0},
	} {
		t.Run(tc.at, func(t *testing.T) {
			dir := t.TempDir()
			crashinject.RunChild(t, "TestOutboxDropTombstoneCrashChild", envHTCrashPoint+"="+tc.at, envHTCrashDir+"="+dir)

			before := htOutboxHistory(t, dir, jobID)
			if n := len(htAbandonedCommits(t, before)); n != 1-tc.wantBootErrors {
				t.Fatalf("after the kill at %s the log holds %d abandoned records, want %d", tc.at, n, 1-tc.wantBootErrors)
			}

			// Boot 2: detect-and-record, or nothing to do.
			ob, sink := htBoot(t, dir)
			var errLines []string
			for _, line := range strings.Split(sink.String(), "\n") {
				if strings.Contains(line, "level=error") && strings.Contains(line, jobID) {
					errLines = append(errLines, line)
				}
			}
			if len(errLines) != tc.wantBootErrors {
				t.Fatalf("boot after a kill at %s logged %d ERROR lines for the job, want %d.\n--- log ---\n%s", tc.at, len(errLines), tc.wantBootErrors, sink.String())
			}
			if tc.wantBootErrors == 1 && !strings.Contains(errLines[0], "DROPPED during recovery") {
				t.Fatalf("the ERROR line is not the drop report:\n%s", errLines[0])
			}
			if r, ok := ob.Lookup(jobID); !ok || r.State != OutboxAbandoned {
				t.Fatalf("job after boot = (%+v, %v), want the abandoned tombstone", r, ok)
			}

			after := htOutboxHistory(t, dir, jobID)
			abandoned := htAbandonedCommits(t, after)
			if len(abandoned) != 1 {
				t.Fatalf("the log holds %d abandoned records for the job after the boot, want exactly 1 (no duplicate settlement)", len(abandoned))
			}
			if tc.at == crashinject.AtPrepare {
				// The pending enqueue is commit 2; the killed prepare burned
				// index 3. The tombstone must be written past it.
				pending := after[0]
				if abandoned[0].PrepareIndex <= pending.CommitIndex+1 {
					t.Fatalf("the tombstone was prepared at index %d, which does not advance past the prepare the crash burned (pending committed at %d)", abandoned[0].PrepareIndex, pending.CommitIndex)
				}
			}

			// Boot 3: quiet, and writes nothing.
			_, sink3 := htBoot(t, dir)
			if strings.Contains(sink3.String(), "level=error") {
				t.Fatalf("a boot over a recorded drop logged an ERROR:\n%s", sink3.String())
			}
			if n := len(htOutboxHistory(t, dir, jobID)); n != len(after) {
				t.Fatalf("a boot over a recorded drop wrote %d more records for the job, want 0", n-len(after))
			}
		})
	}
}
