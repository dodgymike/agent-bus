package hub_test

import (
	"bytes"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/ack"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// TestRetryHorizonExpiryBouncesToSender is the ACK-14 proof. It drives a REAL
// (shortened) retry horizon to expiry — never a 24h wait — and asserts:
//
//   - the SENDER observes a bounce naming the correlation key and the terminal
//     class (undeliverable / horizon_expired), through the same durable
//     sender-visible lifecycle row that GET /v1/ack reads;
//   - the bounce is DURABLE (it survives a replay of the WAL), so invariant 4
//     holds for the terminal transition;
//   - a bounce that CANNOT be delivered is logged loudly and DROPPED, never
//     retried into a loop — a bounce must never generate a bounce.
//
// The engine, store and bounce live in internal/ack; this test exercises them
// through a real wal.Log so the durability claim is measured, not asserted.
func TestRetryHorizonExpiryBouncesToSender(t *testing.T) {
	const busID = testBusID
	correlationKey := busID + "-1"              // an origin-minted message id on THIS bus
	sender := agentID(t, busID, "alpha")        // testbus.alpha-1
	recipient := agentID(t, "otherbus", "beta") // REMOTE: home bus is not this bus

	t.Run("bounce lands and is durable", func(t *testing.T) {
		dir := t.TempDir()
		lg := openTestLog(t, dir, true)

		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		acks := ack.NewStore(ack.Options{Now: func() time.Time { return t0 }})
		if err := acks.Attach(lg); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		// The sender's bus accepts the message locally (plane A) — this is the row
		// the sender will later read as `undeliverable`.
		if err := acks.Accept(correlationKey, sender, recipient); err != nil {
			t.Fatalf("Accept: %v", err)
		}

		var buf bytes.Buffer
		eng, err := ack.NewAckRetryEngine(acks, nil, ack.RetryConfig{
			BusID:   busID,
			Horizon: 2 * time.Second, // REAL, shortened — no 24h wait
			Logger:  logging.New(&buf, logging.LevelDebug),
		})
		if err != nil {
			t.Fatalf("NewAckRetryEngine: %v", err)
		}

		// Before the horizon: the sender still sees a non-terminal row.
		eng.Tick(t0.Add(time.Second))
		if r, ok := acks.Lookup(correlationKey, recipient); !ok || r.State.Terminal() {
			t.Fatalf("row settled before horizon: ok=%v", ok)
		}

		// Horizon expiry: the sender-visible state becomes the bounce.
		eng.Tick(t0.Add(2 * time.Second))
		r, ok := acks.Lookup(correlationKey, recipient)
		if !ok {
			t.Fatalf("no sender-visible row after horizon; want the bounce")
		}
		if r.State != ack.StateUndeliverable || r.Class != ack.ClassHorizonExpired || r.AttestedBy != ack.AttestedByPeerBus {
			t.Fatalf("bounce recorded %s/%s/%s; want undeliverable/horizon_expired/peer_bus", r.State, r.Class, r.AttestedBy)
		}
		if r.CorrelationKey != correlationKey || r.Recipient != recipient || r.Sender != sender {
			t.Fatalf("bounce names %s->%s (sender %s); want %s->%s (sender %s)", r.CorrelationKey, r.Recipient, r.Sender, correlationKey, recipient, sender)
		}
		if !strings.Contains(buf.String(), "BOUNCED") || !strings.Contains(buf.String(), correlationKey) {
			t.Fatalf("bounce was not logged with the correlation key; log:\n%s", buf.String())
		}

		// DURABILITY: replay the WAL and confirm the terminal bounce is on disk.
		var found bool
		if _, err := wal.Replay(filepath.Join(dir, wal.WALFileName), func(c wal.Committed) error {
			if c.Entry.Kind != ack.RecordKind {
				return nil
			}
			rec, err := ack.DecodeRecord(c.Entry.Body)
			if err != nil {
				return err
			}
			if rec.State == ack.StateUndeliverable && rec.Class == ack.ClassHorizonExpired && rec.CorrelationKey == correlationKey {
				found = true
			}
			return nil
		}); err != nil {
			t.Fatalf("replaying the WAL: %v", err)
		}
		if !found {
			t.Fatalf("the bounce is not durable: no undeliverable/horizon_expired record for %s in the WAL", correlationKey)
		}
	})

	t.Run("undeliverable bounce is not applied to a delivered row (terminal is absorbing)", func(t *testing.T) {
		dir := t.TempDir()
		lg := openTestLog(t, dir, true)
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		acks := ack.NewStore(ack.Options{Now: func() time.Time { return t0 }})
		if err := acks.Attach(lg); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		if err := acks.Accept(correlationKey, sender, recipient); err != nil {
			t.Fatalf("Accept: %v", err)
		}
		// A real terminal delivery arrives first.
		if err := acks.Settle(correlationKey, recipient, ack.StateDelivered, "", ack.AttestedByRecipientSignatureUnverified); err != nil {
			t.Fatalf("Settle delivered: %v", err)
		}
		eng, err := ack.NewAckRetryEngine(acks, nil, ack.RetryConfig{BusID: busID, Horizon: 2 * time.Second})
		if err != nil {
			t.Fatalf("NewAckRetryEngine: %v", err)
		}
		// The engine reads only NON-terminal rows, so it never even tries; the
		// delivered outcome stands.
		eng.Tick(t0.Add(10 * time.Second))
		r, _ := acks.Lookup(correlationKey, recipient)
		if r.State != ack.StateDelivered {
			t.Fatalf("a delivered row was overwritten to %s; terminal must be absorbing", r.State)
		}
	})

	t.Run("a bounce that cannot be recorded is dropped and logged, never looped", func(t *testing.T) {
		dir := t.TempDir()
		lg := openTestLog(t, dir, true)
		t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		// A durable log that succeeds for the acceptance write and then FAILS every
		// subsequent write, so the bounce's Settle cannot be recorded.
		fail := &failAfterN{inner: lg, ok: 1}
		acks := ack.NewStore(ack.Options{Now: func() time.Time { return t0 }})
		if err := acks.Attach(fail); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		if err := acks.Accept(correlationKey, sender, recipient); err != nil {
			t.Fatalf("Accept: %v", err)
		}

		var buf bytes.Buffer
		eng, err := ack.NewAckRetryEngine(acks, nil, ack.RetryConfig{
			BusID:   busID,
			Horizon: 2 * time.Second,
			Logger:  logging.New(&buf, logging.LevelDebug),
		})
		if err != nil {
			t.Fatalf("NewAckRetryEngine: %v", err)
		}
		// Several ticks past the horizon: each tries to record the bounce, each
		// fails, each is dropped and logged. The row stays non-terminal (the
		// durable write failed) — proving no phantom terminal was written — and the
		// engine does NOT spin into a bounce-of-a-bounce loop.
		for i := 0; i < 5; i++ {
			eng.Tick(t0.Add(time.Duration(3+i) * time.Second))
		}
		if r, ok := acks.Lookup(correlationKey, recipient); !ok || r.State != ack.StateAccepted {
			t.Fatalf("after failed bounces the row is %v (ok=%v); want it left accepted (the durable write failed, so nothing terminal was recorded)", func() string {
				if ok {
					return r.State.String()
				}
				return "<gone>"
			}(), ok)
		}
		log := buf.String()
		if !strings.Contains(log, "DROPPED") || !strings.Contains(log, "not looped") {
			t.Fatalf("a bounce that could not be recorded was not logged as dropped-and-not-looped; log:\n%s", log)
		}
		// The engine must not have written any terminal record to the log despite
		// the repeated ticks (all writes after the first failed).
		if n := fail.writes(); n < 2 {
			t.Fatalf("the engine attempted %d writes; want it to have tried and failed at least once", n)
		}
	})
}

// failAfterN is a DurableLog that forwards the first `ok` writes to inner and
// fails every write after that. It is how the "bounce cannot be recorded" arm is
// made deterministic.
type failAfterN struct {
	inner interface {
		Write(wal.Entry) (wal.Committed, error)
	}
	mu    sync.Mutex
	ok    int
	count int
}

func (f *failAfterN) Write(e wal.Entry) (wal.Committed, error) {
	f.mu.Lock()
	f.count++
	n := f.count
	f.mu.Unlock()
	if n <= f.ok {
		return f.inner.Write(e)
	}
	return wal.Committed{}, errors.New("injected durable-write failure")
}

func (f *failAfterN) writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count
}
