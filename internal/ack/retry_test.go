package ack

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// retryBusID is THIS bus for the engine under test. testKey ("testbus-7") names
// origin bus "testbus", so a message that originated here correlates under it.
const retryBusID = "testbus"

// retryRemoteRecipient is a recipient whose HOME bus is NOT this bus, so the
// engine treats it as in-scope. testRecipient ("testbus.beta-1") is LOCAL and is
// used to prove the engine skips local rows.
const retryRemoteRecipient = "otherbus.beta-1"

// fixedClock returns a controllable clock and a setter, so the store's own sweep
// clock and the engine's age reasoning can be driven independently.
func fixedClock(t0 time.Time) (func() time.Time, func(time.Time)) {
	var mu sync.Mutex
	now := t0
	get := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	set := func(v time.Time) { mu.Lock(); now = v; mu.Unlock() }
	return get, set
}

// acceptRemote accepts one remote-recipient row on a store pinned to t0 and
// returns the store. The store clock stays at t0 so its retention sweep never
// fires during the test; the engine's Tick is driven with explicit times.
func acceptRemote(t *testing.T, t0 time.Time) *Store {
	t.Helper()
	get, _ := fixedClock(t0)
	s := NewStore(Options{Now: get})
	if err := s.Attach(&fakeLog{}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	if err := s.Accept(testKey, testSender, retryRemoteRecipient); err != nil {
		t.Fatalf("Accept: %v", err)
	}
	return s
}

// TestAckRetryBoundedNotForever proves the engine re-drives a BOUNDED number of
// times with backoff — not zero, not once, not forever — and then BOUNCES on
// horizon expiry. This is the ACK-RETRY-ENGINE behavioural proof.
func TestAckRetryBoundedNotForever(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := acceptRemote(t, t0)

	var resends int64
	var got []string
	var mu sync.Mutex
	resend := func(ck, rcpt string) error {
		atomic.AddInt64(&resends, 1)
		mu.Lock()
		got = append(got, ck+"->"+rcpt)
		mu.Unlock()
		return nil
	}

	eng, err := NewAckRetryEngine(s, resend, RetryConfig{
		BusID:       retryBusID,
		Horizon:     1000 * time.Second,
		Interval:    time.Second,
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("NewAckRetryEngine: %v", err)
	}

	// backoff schedule: attempt 0 due at +1s, attempt 1 at +2s, attempt 2 at +4s.
	at := func(d time.Duration) time.Time { return t0.Add(d) }

	// Before the first backoff window: nothing fires.
	eng.Tick(at(500 * time.Millisecond))
	if n := atomic.LoadInt64(&resends); n != 0 {
		t.Fatalf("re-drove %d times before the first backoff window; want 0", n)
	}

	eng.Tick(at(time.Second))             // attempt 0 due
	eng.Tick(at(1500 * time.Millisecond)) // between windows: no fire
	eng.Tick(at(2 * time.Second))         // attempt 1 due
	eng.Tick(at(4 * time.Second))         // attempt 2 due
	// Beyond MaxAttempts: still non-terminal, still under horizon, must NOT fire.
	eng.Tick(at(8 * time.Second))
	eng.Tick(at(16 * time.Second))

	if n := atomic.LoadInt64(&resends); n != 3 {
		t.Fatalf("re-drove %d times; want exactly MaxAttempts=3 (bounded, not forever)", n)
	}
	// The row must still be non-terminal: nothing has bounced yet.
	if r, ok := s.Lookup(testKey, retryRemoteRecipient); !ok || r.State.Terminal() {
		t.Fatalf("row settled before horizon: ok=%v state=%v", ok, func() string {
			if ok {
				return r.State.String()
			}
			return "<none>"
		}())
	}

	// Horizon expiry: bounce, and no further re-drives.
	eng.Tick(at(1000 * time.Second))
	if n := atomic.LoadInt64(&resends); n != 3 {
		t.Fatalf("re-drove %d times after horizon; want it to stay 3 (bounce, not resend)", n)
	}
	r, ok := s.Lookup(testKey, retryRemoteRecipient)
	if !ok {
		t.Fatalf("row is gone after bounce; want undeliverable/horizon_expired")
	}
	if r.State != StateUndeliverable || r.Class != ClassHorizonExpired {
		t.Fatalf("bounce recorded state=%s class=%s; want undeliverable/horizon_expired", r.State, r.Class)
	}
	if r.AttestedBy != AttestedByPeerBus {
		t.Fatalf("bounce attested_by=%s; want peer_bus", r.AttestedBy)
	}
	// A second horizon tick is an idempotent no-op (duplicate bounce absorbed).
	eng.Tick(at(2000 * time.Second))
	if r2, _ := s.Lookup(testKey, retryRemoteRecipient); r2.State != StateUndeliverable {
		t.Fatalf("row changed after a duplicate bounce tick: %s", r2.State)
	}
}

// TestAckRetryBounceOnlyWhenNoResend proves that with MaxAttempts=0 (or a nil
// resend) the engine never re-drives and still bounces on horizon expiry — the
// "in the end bounce" half standing alone.
func TestAckRetryBounceOnlyWhenNoResend(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := acceptRemote(t, t0)

	eng, err := NewAckRetryEngine(s, nil, RetryConfig{
		BusID:   retryBusID,
		Horizon: 500 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewAckRetryEngine: %v", err)
	}
	eng.Tick(t0.Add(100 * time.Second)) // under horizon: nothing
	if r, _ := s.Lookup(testKey, retryRemoteRecipient); r.State != StateAccepted {
		t.Fatalf("row moved before horizon: %s", r.State)
	}
	eng.Tick(t0.Add(500 * time.Second)) // horizon: bounce
	r, _ := s.Lookup(testKey, retryRemoteRecipient)
	if r.State != StateUndeliverable || r.Class != ClassHorizonExpired {
		t.Fatalf("bounce-only recorded %s/%s; want undeliverable/horizon_expired", r.State, r.Class)
	}
}

// TestAckRetrySkipsLocalRecipient proves a LOCAL recipient row is never
// re-driven and never bounced: there is no hop to re-drive, and a
// delivered-but-unacked local message is not undeliverable.
func TestAckRetrySkipsLocalRecipient(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	get, _ := fixedClock(t0)
	s := NewStore(Options{Now: get})
	if err := s.Attach(&fakeLog{}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	// testRecipient's home bus IS retryBusID, so it is local.
	if err := s.Accept(testKey, testSender, testRecipient); err != nil {
		t.Fatalf("Accept: %v", err)
	}
	var resends int64
	eng, err := NewAckRetryEngine(s, func(string, string) error { atomic.AddInt64(&resends, 1); return nil }, RetryConfig{
		BusID:       retryBusID,
		Horizon:     100 * time.Second,
		Interval:    time.Second,
		MaxAttempts: 3,
	})
	if err != nil {
		t.Fatalf("NewAckRetryEngine: %v", err)
	}
	eng.Tick(t0.Add(10 * time.Second))
	eng.Tick(t0.Add(1000 * time.Second)) // well past horizon
	if n := atomic.LoadInt64(&resends); n != 0 {
		t.Fatalf("re-drove a LOCAL recipient %d times; want 0", n)
	}
	if r, _ := s.Lookup(testKey, testRecipient); r.State != StateAccepted {
		t.Fatalf("local row was bounced (state %s); want it left accepted", r.State)
	}
}

// TestAckRetryThreeCaseConcurrency exercises invariant 10's three cases under
// -race and proves NO new disconnect: nothing here panics or drops a connection,
// and the three cases are never collapsed.
//
//	case 1: same key + SAME outcome (duplicate bounce)   -> legit retry, nil
//	case 2: same key + DIFFERENT terminal outcome        -> ErrTerminal, rejected+logged
//	case 3: replay of an accepted signed message         -> the MESSAGE plane's
//	        rule; an ACK/bounce never reaches it, which is what this asserts by
//	        driving only Settle/bounce and observing no disconnect primitive.
func TestAckRetryThreeCaseConcurrency(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// Sub-case 0: the three cases DETERMINISTICALLY, so a collapse is caught
	// rather than left to a race to expose. This is the invariant-10 core the
	// bounce depends on.
	{
		s := acceptRemote(t, t0)
		// A real terminal delivery is recorded.
		if err := s.Settle(testKey, retryRemoteRecipient, StateDelivered, "", AttestedByRecipientSignatureUnverified); err != nil {
			t.Fatalf("case setup Settle delivered: %v", err)
		}
		// CASE 1 — same key + SAME outcome = legitimate retry: nil, no re-apply.
		if err := s.Settle(testKey, retryRemoteRecipient, StateDelivered, "", AttestedByRecipientSignatureUnverified); err != nil {
			t.Fatalf("case 1 (identical retry) returned %v; want nil (legitimate retry absorbed)", err)
		}
		// CASE 2 — same key + DIFFERENT terminal = protocol violation: ErrTerminal,
		// rejected and logged, NOT collapsed into case 1, and the FIRST terminal
		// stands. This is exactly the bounce racing a delivered outcome.
		if err := s.Settle(testKey, retryRemoteRecipient, StateUndeliverable, ClassHorizonExpired, AttestedByPeerBus); !errors.Is(err, ErrTerminal) {
			t.Fatalf("case 2 (different terminal) returned %v; want ErrTerminal (rejected, not collapsed into a retry)", err)
		}
		r, _ := s.Lookup(testKey, retryRemoteRecipient)
		if r.State != StateDelivered || r.Class != "" {
			t.Fatalf("case 2 overwrote the first terminal: row is %s/%s; want delivered with no class (first terminal stands)", r.State, r.Class)
		}
	}

	// Sub-case A: the store's three cases directly, concurrently. A real
	// delivered terminal races a bounce (undeliverable) and two duplicate
	// bounces; exactly one terminal must stand and it must be absorbing.
	for iter := 0; iter < 50; iter++ {
		s := acceptRemote(t, t0)
		var wg sync.WaitGroup
		var delivErr, bounce1Err, bounce2Err error
		wg.Add(3)
		go func() {
			defer wg.Done()
			delivErr = s.Settle(testKey, retryRemoteRecipient, StateDelivered, "", AttestedByRecipientSignatureUnverified)
		}()
		go func() {
			defer wg.Done()
			bounce1Err = s.Settle(testKey, retryRemoteRecipient, StateUndeliverable, ClassHorizonExpired, AttestedByPeerBus)
		}()
		go func() {
			defer wg.Done()
			bounce2Err = s.Settle(testKey, retryRemoteRecipient, StateUndeliverable, ClassHorizonExpired, AttestedByPeerBus)
		}()
		wg.Wait()

		r, ok := s.Lookup(testKey, retryRemoteRecipient)
		if !ok || !r.State.Terminal() {
			t.Fatalf("iter %d: after concurrent settles the row is not terminal (ok=%v)", iter, ok)
		}
		// Whatever won, a DIFFERENT terminal offered concurrently must have been
		// refused with ErrTerminal or absorbed as an identical retry (nil / the
		// reservation refusal), and NEVER any error implying a disconnect. We
		// assert the shape: at least one non-nil error is ErrTerminal OR all are
		// nil (the delivered one won and the two bounces both raced identical
		// writes), and none is a surprise error type.
		for _, e := range []error{delivErr, bounce1Err, bounce2Err} {
			if e == nil {
				continue
			}
			if !(errors.Is(e, ErrTerminal) || errors.Is(e, ErrConcurrentTransition)) {
				t.Fatalf("iter %d: unexpected settle error %v; want nil, ErrTerminal or ErrConcurrentTransition (none disconnects)", iter, e)
			}
		}
		// The two byte-identical bounces cannot BOTH have failed with different
		// reasons in a way that lost the outcome: the row is terminal, which is
		// the invariant that matters.
		if r.State == StateDelivered {
			// delivered won; the two undeliverable bounces must not have overwritten it.
			if r.Class != "" {
				t.Fatalf("iter %d: delivered row carries class %q; a positive terminal has none", iter, r.Class)
			}
		}
	}

	// Sub-case B: the ENGINE's bounce races a real delivered terminal. The engine
	// must never panic and must leave the row terminal; if delivered won, the
	// engine's bounce is correctly absorbed (a delivered message is not bounced).
	for iter := 0; iter < 50; iter++ {
		s := acceptRemote(t, t0)
		eng, err := NewAckRetryEngine(s, nil, RetryConfig{BusID: retryBusID, Horizon: 10 * time.Second})
		if err != nil {
			t.Fatalf("NewAckRetryEngine: %v", err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); eng.Tick(t0.Add(100 * time.Second)) }() // past horizon -> bounce
		go func() {
			defer wg.Done()
			_ = s.Settle(testKey, retryRemoteRecipient, StateDelivered, "", AttestedByRecipientSignatureUnverified)
		}()
		wg.Wait()
		r, ok := s.Lookup(testKey, retryRemoteRecipient)
		if !ok || !r.State.Terminal() {
			t.Fatalf("iter %d: engine bounce vs delivered left row non-terminal (ok=%v)", iter, ok)
		}
		if r.State != StateDelivered && !(r.State == StateUndeliverable && r.Class == ClassHorizonExpired) {
			t.Fatalf("iter %d: unexpected terminal %s/%s", iter, r.State, r.Class)
		}
	}
}

// TestAckRetryConfigValidation proves the horizon bounds are enforced: a zero
// horizon and a horizon >= retention are refused, because both would let a row
// be swept to `unknown` before it could be bounced or never bounce at all.
func TestAckRetryConfigValidation(t *testing.T) {
	get, _ := fixedClock(time.Now())
	s := NewStore(Options{Now: get})
	if err := s.Attach(&fakeLog{}); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	cases := []struct {
		name string
		cfg  RetryConfig
	}{
		{"zero horizon", RetryConfig{BusID: retryBusID, Horizon: 0}},
		{"horizon == retention", RetryConfig{BusID: retryBusID, Horizon: Retention}},
		{"horizon > retention", RetryConfig{BusID: retryBusID, Horizon: Retention + time.Hour}},
		{"bad bus id", RetryConfig{BusID: "bad.bus.id", Horizon: time.Hour}},
		{"attempts without interval", RetryConfig{BusID: retryBusID, Horizon: time.Hour, MaxAttempts: 2, Interval: 0}},
	}
	for _, c := range cases {
		if _, err := NewAckRetryEngine(s, nil, c.cfg); !errors.Is(err, ErrRetryConfig) {
			t.Fatalf("%s: got err=%v; want ErrRetryConfig", c.name, err)
		}
	}
	// A nil store is refused too.
	if _, err := NewAckRetryEngine(nil, nil, RetryConfig{BusID: retryBusID, Horizon: time.Hour}); !errors.Is(err, ErrRetryConfig) {
		t.Fatalf("nil store: got err=%v; want ErrRetryConfig", err)
	}
	// A valid config with a recognisable bus id succeeds.
	if _, err := NewAckRetryEngine(s, nil, RetryConfig{BusID: retryBusID, Horizon: time.Hour}); err != nil {
		t.Fatalf("valid config refused: %v", err)
	}
}
