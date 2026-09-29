package ack

// ACK-8-FU-D2-OBLIGATIONLOST, the ack-plane half: an obligation_lost terminal
// and the sender-side retry engine's horizon_expired bounce can both be offered
// for one row. Terminal is ABSORBING (ACK-CONTRACT.md §8): whichever settles
// first stands, the other is refused as ErrTerminal (reject and log, no
// disconnect — there is no connection here at all), and nothing is written
// twice. A byte-identical obligation_lost offered again is a replay: nil, no
// write (invariant 10's first case).

import (
	"errors"
	"testing"
	"time"
)

func olRow(t *testing.T, s *Store) Record {
	t.Helper()
	r, ok := s.Lookup(testKey, retryRemoteRecipient)
	if !ok {
		t.Fatalf("no row for (%s, %s)", testKey, retryRemoteRecipient)
	}
	return r
}

func olWrites(s *Store) int {
	f := s.durableLog().(*fakeLog)
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.entries)
}

func TestObligationLostAndTheRetryEngineSettleOnce(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const horizon = time.Hour

	newEngine := func(t *testing.T, s *Store) *AckRetryEngine {
		t.Helper()
		e, err := NewAckRetryEngine(s, nil, RetryConfig{BusID: retryBusID, Horizon: horizon})
		if err != nil {
			t.Fatalf("NewAckRetryEngine: %v", err)
		}
		return e
	}

	t.Run("obligation_lost first: the engine never bounces the row", func(t *testing.T) {
		s := acceptRemote(t, t0)
		if err := s.Settle(testKey, retryRemoteRecipient, StateUndeliverable, ClassObligationLost, AttestedByPeerBus); err != nil {
			t.Fatalf("obligation_lost settle: %v", err)
		}
		before := olWrites(s)

		newEngine(t, s).Tick(t0.Add(2 * horizon))

		if got := olRow(t, s); got.State != StateUndeliverable || got.Class != ClassObligationLost {
			t.Fatalf("row after the engine ticked past the horizon = %s/%s, want undeliverable/obligation_lost: terminal is absorbing", got.State, got.Class)
		}
		if after := olWrites(s); after != before {
			t.Fatalf("the engine wrote %d record(s) for a row that was already terminal; it must not even attempt a second settle", after-before)
		}
	})

	t.Run("horizon bounce first: a later obligation_lost is refused and changes nothing", func(t *testing.T) {
		s := acceptRemote(t, t0)
		newEngine(t, s).Tick(t0.Add(2 * horizon))
		if got := olRow(t, s); got.Class != ClassHorizonExpired {
			t.Fatalf("precondition: the engine did not bounce the row (class %s)", got.Class)
		}
		before := olWrites(s)

		err := s.Settle(testKey, retryRemoteRecipient, StateUndeliverable, ClassObligationLost, AttestedByPeerBus)
		if !errors.Is(err, ErrTerminal) {
			t.Fatalf("obligation_lost over an existing horizon_expired returned %v, want ErrTerminal (invariant 10's second case: reject and log)", err)
		}
		if got := olRow(t, s); got.Class != ClassHorizonExpired {
			t.Fatalf("row class = %s, want horizon_expired: the first terminal stands", got.Class)
		}
		if after := olWrites(s); after != before {
			t.Fatalf("a refused second terminal wrote %d record(s)", after-before)
		}
	})

	t.Run("obligation_lost offered twice is a replay", func(t *testing.T) {
		s := acceptRemote(t, t0)
		for i := 0; i < 2; i++ {
			if err := s.Settle(testKey, retryRemoteRecipient, StateUndeliverable, ClassObligationLost, AttestedByPeerBus); err != nil {
				t.Fatalf("offer %d: %v; a byte-identical terminal is a legitimate retry", i+1, err)
			}
		}
		// Accept + one settle.
		if n := olWrites(s); n != 2 {
			t.Fatalf("durable writes = %d, want 2: the replay must re-apply nothing", n)
		}
	})
}
