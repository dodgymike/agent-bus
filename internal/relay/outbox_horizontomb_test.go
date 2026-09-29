package relay

// RELAY-15-FU-SWEEP-TOMBSTONE: a pending job dropped at the retry horizon (or by
// the FutureDated guard) gets a DURABLE `abandoned` record, on both drop sites:
//
//   - the runtime sweep (sweepLocked), which holds mu and so cannot write; the
//     tombstone is written by the next Enqueue/Settle, outside the lock;
//   - the replay path, where Apply must never write; the tombstone is written
//     at Attach, which is the end of replay.
//
// Every test here is matched by -run "TestOutboxHorizonTombstone". The crash
// half is in outbox_horizontomb_crash_test.go.

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// htOutbox builds an outbox with NO durable log, the shape main.go builds
// before wal.Open: it can be replayed into and must be Attach-ed to write.
func htOutbox(t *testing.T) (*Outbox, *obClock, *obLogSink) {
	t.Helper()
	clk := newOBClock()
	sink := &obLogSink{}
	ob, err := NewOutbox(OutboxOptions{
		BusID:  obLocalBus,
		Logger: logging.New(sink, logging.LevelDebug),
		Now:    clk.Now,
	})
	if err != nil {
		t.Fatalf("NewOutbox: %v", err)
	}
	return ob, clk, sink
}

// htRecord builds one canonical record body for a replay fixture.
func htRecord(t *testing.T, r OutboxRecord) []byte {
	t.Helper()
	body, err := r.Encode()
	if err != nil {
		t.Fatalf("Encode(%+v): %v", r, err)
	}
	return body
}

func htPending(t *testing.T, seq uint64, enq time.Time) OutboxRecord {
	t.Helper()
	msg := obMessageID(t, seq)
	return OutboxRecord{
		JobID: DeriveJobID(obPeerBus, msg), PeerBusID: obPeerBus, OriginMessageID: msg,
		Size: 11, ContentSHA256: obHash, EnqueuedAt: enq.UTC(), State: OutboxPending,
	}
}

// htApply replays bodies in order, the way wal.Open hands them to the applier.
func htApply(t *testing.T, ob *Outbox, bodies ...[]byte) {
	t.Helper()
	for i, b := range bodies {
		if err := ob.Apply(wal.Committed{PrepareIndex: uint64(2*i + 1), CommitIndex: uint64(2*i + 2), Entry: wal.Entry{Kind: OutboxRecordKind, Body: b}}); err != nil {
			t.Fatalf("Apply #%d returned %v; Apply must never return an error", i, err)
		}
	}
}

// htAbandonedIn returns the abandoned records d was handed for jobID.
func htAbandonedIn(t *testing.T, d *obNullDurable, jobID string) []OutboxRecord {
	t.Helper()
	d.mu.Lock()
	entries := append([]wal.Entry(nil), d.entries...)
	d.mu.Unlock()
	var out []OutboxRecord
	for _, e := range entries {
		if e.Kind != OutboxRecordKind {
			continue
		}
		r, err := DecodeOutboxRecord(e.Body)
		if err != nil {
			t.Fatalf("a written outbox record does not decode: %v", err)
		}
		if r.JobID == jobID && r.State == OutboxAbandoned {
			out = append(out, r)
		}
	}
	return out
}

// htErrorLinesFor returns every level=error log line that names jobID.
func htErrorLinesFor(sink *obLogSink, jobID string) []string {
	var out []string
	for _, line := range strings.Split(sink.String(), "\n") {
		if strings.Contains(line, "level=error") && strings.Contains(line, jobID) {
			out = append(out, line)
		}
	}
	return out
}

// (1a) RUNTIME: the sweep drops a job past the horizon, and the next write path
// records a durable abandonment for it.
func TestOutboxHorizonTombstoneRuntimeSweepWritesAbandoned(t *testing.T) {
	ob, d, clk, sink := obNewOutbox(t, nil)
	first, err := ob.Enqueue(obJob(t, 1))
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clk.Advance(OutboxRetryHorizon + time.Minute)
	// Any write path sweeps and then records what the sweep dropped.
	if _, err := ob.Enqueue(obJob(t, 2)); err != nil {
		t.Fatalf("second Enqueue: %v", err)
	}
	got := htAbandonedIn(t, d, first.JobID)
	if len(got) != 1 {
		t.Fatalf("the durable log holds %d abandoned records for the swept job %s, want exactly 1; a horizon drop with no durable settlement is re-detected and re-logged on every boot", len(got), first.JobID)
	}
	if got[0].Reason == "" || !strings.Contains(got[0].Reason, "retry horizon") {
		t.Errorf("abandoned reason = %q, want it to name the retry horizon", got[0].Reason)
	}
	if !got[0].EnqueuedAt.Equal(first.EnqueuedAt) {
		t.Errorf("the tombstone re-anchored the job: enqueued_at %s, want the original %s", got[0].EnqueuedAt, first.EnqueuedAt)
	}
	if r, ok := ob.Lookup(first.JobID); !ok || r.State != OutboxAbandoned {
		t.Errorf("Lookup(%s) = (%+v, %v) after the tombstone, want abandoned", first.JobID, r, ok)
	}
	// The drop itself is still loud at the moment it happens.
	sink.mustLogAtLevel(t, "the runtime drop", "warn", "DROPPING an outbox job that has passed the retry horizon")
}

// (1b) RUNTIME, FutureDated guard: a job the clock moved backwards under is
// dropped and tombstoned the same way.
func TestOutboxHorizonTombstoneFutureDatedSweepWritesAbandoned(t *testing.T) {
	ob, d, clk, _ := obNewOutbox(t, nil)
	first, err := ob.Enqueue(obJob(t, 1))
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	clk.Advance(-(OutboxClockSkewAllowance + time.Hour))
	if _, err := ob.Enqueue(obJob(t, 2)); err != nil {
		t.Fatalf("second Enqueue: %v", err)
	}
	got := htAbandonedIn(t, d, first.JobID)
	if len(got) != 1 {
		t.Fatalf("the durable log holds %d abandoned records for the future-dated job, want 1", len(got))
	}
	if !strings.Contains(got[0].Reason, "ahead of the clock") {
		t.Errorf("abandoned reason = %q, want it to name the clock step", got[0].Reason)
	}
}

// (1c) REPLAY: a pending record past the horizon at replay is held, and Attach
// (the end of replay) writes its durable abandonment and logs the loss ONCE at
// ERROR.
func TestOutboxHorizonTombstoneReplayDropIsRecordedAtAttach(t *testing.T) {
	ob, clk, sink := htOutbox(t)
	stale := htPending(t, 1, clk.Now().Add(-(OutboxRetryHorizon + time.Hour)))
	htApply(t, ob, htRecord(t, stale))

	d := &obNullDurable{}
	if err := ob.Attach(d); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	got := htAbandonedIn(t, d, stale.JobID)
	if len(got) != 1 {
		t.Fatalf("Attach wrote %d abandoned records for the replay-dropped job %s, want exactly 1", len(got), stale.JobID)
	}
	if r, ok := ob.Lookup(stale.JobID); !ok || r.State != OutboxAbandoned {
		t.Errorf("Lookup(%s) = (%+v, %v) after Attach, want the abandoned tombstone", stale.JobID, r, ok)
	}
	if n := len(htErrorLinesFor(sink, stale.JobID)); n != 1 {
		t.Errorf("the replay drop was logged at ERROR %d times, want exactly once (loud, not repeated).\n--- log ---\n%s", n, sink.String())
	}
	if got := obPendingIDs(ob); len(got) != 0 {
		t.Errorf("pending set = %v, want empty", got)
	}
}

// (2) A log holding the enqueue AND a later abandonment for the job replays
// with NO error line for that job and writes nothing — including when the
// tombstone itself is past its retention window.
func TestOutboxHorizonTombstoneRecordedDropReplaysQuietly(t *testing.T) {
	for _, tc := range []struct {
		name       string
		settledAgo time.Duration
		wantHeld   bool
	}{
		{"tombstone inside its retention window", time.Hour, true},
		{"tombstone past its retention window", OutboxSettledRetention + time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ob, clk, sink := htOutbox(t)
			now := clk.Now()
			p := htPending(t, 1, now.Add(-(tc.settledAgo + OutboxRetryHorizon + time.Minute)))
			a := p
			a.State = OutboxAbandoned
			a.SettledAt = now.Add(-tc.settledAgo).UTC()
			a.Reason = "the retry horizon elapsed"
			htApply(t, ob, htRecord(t, p), htRecord(t, a))

			d := &obNullDurable{}
			if err := ob.Attach(d); err != nil {
				t.Fatalf("Attach: %v", err)
			}
			if lines := htErrorLinesFor(sink, p.JobID); len(lines) != 0 {
				t.Fatalf("a drop whose abandonment is ALREADY DURABLE was logged at ERROR on replay:\n%s", strings.Join(lines, "\n"))
			}
			if strings.Contains(sink.String(), "level=error") {
				t.Fatalf("replaying a recorded drop logged an ERROR:\n%s", sink.String())
			}
			if n := d.count(); n != 0 {
				t.Fatalf("Attach wrote %d records for a job already settled in the log, want 0 (no duplicate settlement)", n)
			}
			r, ok := ob.Lookup(p.JobID)
			if tc.wantHeld && (!ok || r.State != OutboxAbandoned) {
				t.Errorf("Lookup = (%+v, %v), want the abandoned tombstone held", r, ok)
			}
			if !tc.wantHeld && ok {
				t.Errorf("Lookup = (%+v, true), want the retired pair dropped from memory", r)
			}
		})
	}
}

// (3) THE INVARIANT-6 FLOOR. A drop that is NOT recorded is still logged
// loudly: at ERROR, naming the job, even when the tombstone write fails — and
// the failure itself is logged at ERROR. A later write path retries it.
func TestOutboxHorizonTombstoneUnrecordedDropIsStillLoud(t *testing.T) {
	ob, clk, sink := htOutbox(t)
	stale := htPending(t, 1, clk.Now().Add(-(OutboxRetryHorizon + time.Hour)))
	htApply(t, ob, htRecord(t, stale))

	d := &obNullDurable{err: errors.New("disk full")}
	if err := ob.Attach(d); err != nil {
		t.Fatalf("Attach must not fail over a tombstone write: %v", err)
	}
	lines := htErrorLinesFor(sink, stale.JobID)
	if len(lines) == 0 {
		t.Fatalf("an unrecorded horizon drop was not logged at ERROR; silent discard is the defect invariant 6 names.\n--- log ---\n%s", sink.String())
	}
	joined := strings.Join(lines, "\n")
	for _, want := range []string{stale.OriginMessageID, "past the retry horizon", "disk full"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the ERROR lines for the unrecorded drop do not mention %q:\n%s", want, joined)
		}
	}
	// Retried by the next write path once the disk recovers.
	d.mu.Lock()
	d.err = nil
	d.mu.Unlock()
	if _, err := ob.Enqueue(obJob(t, 2)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if n := len(htAbandonedIn(t, d, stale.JobID)); n != 1 {
		t.Fatalf("after the disk recovered, %d abandoned records were written for the job, want 1", n)
	}
}

// (4) A job id dropped past the horizon cannot be enqueued again as a fresh
// pending job — neither before its tombstone is written, nor after.
func TestOutboxHorizonTombstoneBlocksFreshReEnqueue(t *testing.T) {
	t.Run("runtime drop, before and after the tombstone", func(t *testing.T) {
		ob, _, clk, _ := obNewOutbox(t, nil)
		job := obJob(t, 1)
		if _, err := ob.Enqueue(job); err != nil {
			t.Fatalf("Enqueue: %v", err)
		}
		clk.Advance(OutboxRetryHorizon + time.Minute)
		_ = ob.Pending() // sweeps: dropped, tombstone not yet written
		if _, err := ob.Enqueue(job); !errors.Is(err, ErrOutboxSettled) {
			t.Fatalf("re-Enqueue of a job dropped past the horizon returned %v, want ErrOutboxSettled; admitting it restarts the horizon from now", err)
		}
		if _, err := ob.Enqueue(job); !errors.Is(err, ErrOutboxSettled) {
			t.Fatalf("re-Enqueue after the tombstone returned %v, want ErrOutboxSettled", err)
		}
		if got := obPendingIDs(ob); len(got) != 0 {
			t.Fatalf("pending set = %v, want empty", got)
		}
	})
	t.Run("replay drop", func(t *testing.T) {
		ob, clk, _ := htOutbox(t)
		stale := htPending(t, 1, clk.Now().Add(-(OutboxRetryHorizon + time.Hour)))
		htApply(t, ob, htRecord(t, stale))
		if err := ob.Attach(&obNullDurable{}); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		if _, err := ob.Enqueue(obJob(t, 1)); !errors.Is(err, ErrOutboxSettled) {
			t.Fatalf("re-Enqueue of a replay-dropped job returned %v, want ErrOutboxSettled", err)
		}
	})
	t.Run("a later pending record in the log does not re-anchor the job", func(t *testing.T) {
		ob, clk, _ := htOutbox(t)
		now := clk.Now()
		p1 := htPending(t, 1, now.Add(-(OutboxRetryHorizon + time.Hour)))
		p2 := htPending(t, 1, now.Add(-time.Minute))
		htApply(t, ob, htRecord(t, p1), htRecord(t, p2))
		if got := obPendingIDs(ob); len(got) != 0 {
			t.Fatalf("pending set = %v; a second pending record for a job already dropped past the horizon restarted its horizon", got)
		}
		d := &obNullDurable{}
		if err := ob.Attach(d); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		if n := len(htAbandonedIn(t, d, p1.JobID)); n != 1 {
			t.Fatalf("Attach wrote %d abandoned records, want 1", n)
		}
	})
}
