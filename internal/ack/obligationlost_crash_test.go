//go:build linux || darwin

// ACK-8-FU-D2-OBLIGATIONLOST crash-injection evidence, on the shared
// internal/crashinject harness: a real SIGKILL inside the two-phase write of the
// undeliverable/obligation_lost settle, then recovery from the log alone.
//
// What each crash point must yield, and what a later offer must then do:
//
//	after COMMIT   the terminal is history: undeliverable/obligation_lost,
//	               attested peer_bus. Re-offering the same outcome (a
//	               re-emission) is a replay; a later horizon bounce is refused.
//	at PREPARE     not history: the row is still accepted, and the outcome can
//	               be offered again and applied (the emitter's retry).
//	before write   the row is accepted and nothing else.
package ack_test

import (
	"errors"
	"os"
	"testing"

	"github.com/dodgymike/agent-bus/internal/ack"
	"github.com/dodgymike/agent-bus/internal/crashinject"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	envD2CrashPoint = "ACK_D2_CRASH_POINT"
	envD2CrashDir   = "ACK_D2_CRASH_DIR"
)

// TestAckD2SettleCrashChild is the child half. Its name deliberately does NOT
// contain the proof's -run pattern: it skips in an ordinary run, and a skipped
// leaf inside the proof would make the proof VACUOUS.
func TestAckD2SettleCrashChild(t *testing.T) {
	at := os.Getenv(envD2CrashPoint)
	if at == "" {
		t.Skip("not a crash child: " + envD2CrashPoint + " is unset")
	}
	dir := os.Getenv(envD2CrashDir)
	if dir == "" {
		t.Fatalf("child: %s is set but %s is empty", envD2CrashPoint, envD2CrashDir)
	}
	// NO Close: a Close that ran would be the graceful shutdown this rules out.
	st := ack.NewStore(ack.Options{})
	l, err := wal.Open(wal.LogOptions{Dir: dir, Applier: st})
	if err != nil {
		t.Fatalf("child: wal.Open: %v", err)
	}
	// Nth = 2: the Accept completes for real; the obligation_lost Settle is cut.
	if err := st.Attach(&crashinject.KillOnNth{Log: l, Kind: ack.RecordKind, Nth: 2, At: at}); err != nil {
		t.Fatalf("child: Attach: %v", err)
	}
	if err := st.Accept(ack8CrashKey, ack8Sender, ack8Recipient); err != nil {
		t.Fatalf("child: Accept must succeed before the settle can be crashed: %v", err)
	}
	err = st.Settle(ack8CrashKey, ack8Recipient, ack.StateUndeliverable, ack.ClassObligationLost, ack.AttestedByPeerBus)
	t.Fatalf("child: Settle returned %v; the crash at %q was never injected", err, at)
}

func olCrash(t *testing.T, at string) (*ack.Store, func()) {
	t.Helper()
	dir := t.TempDir()
	crashinject.RunChild(t, "TestAckD2SettleCrashChild", envD2CrashPoint+"="+at, envD2CrashDir+"="+dir)
	st, l, _, _ := openAck8(t, dir)
	return st, func() { _ = l.Close() }
}

func TestObligationLostSettleCrashedAfterCommitIsRecoveredAndAbsorbing(t *testing.T) {
	st, done := olCrash(t, crashinject.AtCommit)
	defer done()

	r, ok := st.Lookup(ack8CrashKey, ack8Recipient)
	if !ok {
		t.Fatal("no row after a crash that had already fsynced the obligation_lost COMMIT; what is durable is history (invariant 4)")
	}
	if r.State != ack.StateUndeliverable || r.Class != ack.ClassObligationLost || r.AttestedBy != ack.AttestedByPeerBus {
		t.Fatalf("recovered row = %s/%s/%s, want undeliverable/obligation_lost/peer_bus", r.State, r.Class, r.AttestedBy)
	}
	// A re-emission of the same loss is a legitimate retry.
	if err := st.Settle(ack8CrashKey, ack8Recipient, ack.StateUndeliverable, ack.ClassObligationLost, ack.AttestedByPeerBus); err != nil {
		t.Fatalf("re-offering the recovered obligation_lost returned %v, want nil (replay)", err)
	}
	// The retry engine's bounce arriving later is refused; the first terminal stands.
	if err := st.Settle(ack8CrashKey, ack8Recipient, ack.StateUndeliverable, ack.ClassHorizonExpired, ack.AttestedByPeerBus); !errors.Is(err, ack.ErrTerminal) {
		t.Fatalf("a horizon bounce over the recovered obligation_lost returned %v, want ErrTerminal", err)
	}
	if r2, _ := st.Lookup(ack8CrashKey, ack8Recipient); r2.Class != ack.ClassObligationLost {
		t.Fatalf("row class = %s after the refused bounce, want obligation_lost", r2.Class)
	}
}

func TestObligationLostSettleCrashedAtPrepareIsNotRecoveredAndCanBeRetried(t *testing.T) {
	st, done := olCrash(t, crashinject.AtPrepare)
	defer done()

	r, ok := st.Lookup(ack8CrashKey, ack8Recipient)
	if !ok {
		t.Fatal("the accepted row is missing; its write completed before the crash window")
	}
	if r.State != ack.StateAccepted {
		t.Fatalf("recovered state = %s, want accepted: the obligation_lost settle reached PREPARE only and is not history (invariant 5)", r.State)
	}
	if err := st.Settle(ack8CrashKey, ack8Recipient, ack.StateUndeliverable, ack.ClassObligationLost, ack.AttestedByPeerBus); err != nil {
		t.Fatalf("retrying obligation_lost after the crash: %v", err)
	}
	if r2, _ := st.Lookup(ack8CrashKey, ack8Recipient); r2.Class != ack.ClassObligationLost {
		t.Fatalf("row class = %s after the retry, want obligation_lost", r2.Class)
	}
}

func TestObligationLostSettleCrashedBeforeAnyWriteLeavesTheRowAccepted(t *testing.T) {
	st, done := olCrash(t, crashinject.BeforeWrite)
	defer done()

	r, ok := st.Lookup(ack8CrashKey, ack8Recipient)
	if !ok || r.State != ack.StateAccepted {
		t.Fatalf("row = %+v (present=%v), want accepted: no settle byte was written", r, ok)
	}
}
