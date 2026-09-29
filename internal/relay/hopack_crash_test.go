//go:build linux || darwin

// ACK-8-FU-HOPBOUNDARY: crash-injection evidence for the PEER-HOP boundary of
// the delivery-acknowledgement plane.
//
// ACK-8 (internal/ack/crash_ack8_test.go) covers the local-accept and settle
// boundaries inside internal/ack. This file covers the hop: E3, a HOP ACK
// (relay.RelayResponse.Accepted, recorded as Outbox.Settle(job,
// OutboxDelivered) — forward.go's deliver), and E4's hop half, a HOP NACK
// (Outbox.Settle(job, OutboxAbandoned, reason) — the permanent-refusal and
// horizon arms in forward.go).
//
// # WHAT A HOP SETTLE IS, AND WHAT IT MUST NOT BE
//
// A hop settle records that THIS BUS's obligation TO THAT PEER is discharged.
// It is plane B (ACK-CONTRACT.md §1). The sender-visible row in ack.Store is
// plane C, and §8.2 note 3 / §8.4 rule that a hop ACK moves it NOT AT ALL.
// ack.Store deliberately has no method a hop ACK could call; that absence is the
// enforcement (internal/ack/state.go, store.go MarkInFlight's comment). The
// tests below ASSERT it across a crash rather than assume it: in every kill
// point and for both outcomes, the recovered sender row is still exactly
// `in_flight` with no settlement fields, and the WAL holds exactly the two
// ack-kind records the child wrote BEFORE the hop (accept, in-flight) — the hop
// settle contributed no ack record, committed or otherwise.
//
// The hop NACK case asserts the same thing about the OUTBOX WRITE ALONE. §8.2
// maps E4 to `undeliverable`, but that transition is a separate
// ack.Store.Settle written by whoever reacts to the abandonment; the outbox's
// own durable record must never be readable as a sender-visible terminal.
//
// # THE KILL POINTS (the shared harness in internal/crashinject)
//
//	before-write  killed before any byte of the hop settle reaches the file.
//	              Recovery: job still PENDING (the enqueue was accepted and must
//	              not be lost), no dangling prepare.
//	prepare       killed after the settle's PREPARE is fsynced, before COMMIT.
//	              Recovery: job still PENDING (no resurrection of an uncommitted
//	              terminal), a dangling prepare is reported, and the index it
//	              burned is never reused (invariant 1) — proven with a real
//	              post-recovery write.
//	commit        killed after the settle's COMMIT is fsynced, before Settle
//	              returns and before foldIn. Recovery: job TERMINAL with its
//	              outcome and reason (no lost accepted hop ACK/NACK, invariant 4),
//	              absent from Pending() so it is not re-sent, and not re-queueable.
package relay

import (
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/dodgymike/agent-bus/internal/ack"
	"github.com/dodgymike/agent-bus/internal/crashinject"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	envHopAckCrashPoint   = "HOPACK_CRASH_POINT"
	envHopAckCrashOutcome = "HOPACK_CRASH_OUTCOME"
	envHopAckCrashDir     = "HOPACK_CRASH_DIR"

	hopAckOriginBus = "bus-hop-origin"
	hopAckPeerBus   = "bus-hop-peer"
	hopAckSender    = hopAckOriginBus + ".alpha-1"
	hopAckRecipient = hopAckPeerBus + ".beta-1"
	hopAckSeq       = 4242
	// hopAckReason is already in sanitiseOutboxReason's fixed point, so the
	// recovered reason must equal it byte for byte.
	hopAckReason = "the peer refused permanently"
)

// hopAckKey is the correlation key: the ORIGIN bus's server-minted message id,
// which is also the outbox job's origin message id.
func hopAckKey(t testing.TB) string {
	t.Helper()
	k, err := ids.MessageID(hopAckOriginBus, hopAckSeq)
	if err != nil {
		t.Fatalf("ids.MessageID: %v", err)
	}
	return k
}

func hopAckOutcome(t testing.TB, name string) (OutboxState, string) {
	t.Helper()
	switch name {
	case "delivered":
		return OutboxDelivered, ""
	case "abandoned":
		return OutboxAbandoned, hopAckReason
	}
	t.Fatalf("unknown hop outcome %q", name)
	return 0, ""
}

// hopAckRouter is the one Applier both projections replay through, so the ack
// rows and the outbox jobs share ONE WAL exactly as they do on a running bus.
// An unknown kind is an error, not a skip: a record neither projection claims
// must not vanish silently.
type hopAckRouter struct {
	st *ack.Store
	ob *Outbox
}

func (r hopAckRouter) Apply(c wal.Committed) error {
	switch c.Entry.Kind {
	case ack.RecordKind:
		return r.st.Apply(c)
	case OutboxRecordKind:
		return r.ob.Apply(c)
	}
	return fmt.Errorf("hop crash test: unrouted WAL kind %q", c.Entry.Kind)
}

// hopAckIndexSpy records every committed write, so a test can see the prepare
// index a post-recovery write actually took and prove a repeat wrote nothing.
type hopAckIndexSpy struct {
	l      *wal.Log
	writes []wal.Committed
}

func (s *hopAckIndexSpy) Write(e wal.Entry) (wal.Committed, error) {
	c, err := s.l.Write(e)
	if err == nil {
		s.writes = append(s.writes, c)
	}
	return c, err
}

// ---------------------------------------------------------------------------
// The child
// ---------------------------------------------------------------------------

// TestHopAckCrashChild is the child half. Without envHopAckCrashPoint it skips,
// so it costs nothing in an ordinary run.
func TestHopAckCrashChild(t *testing.T) {
	point := os.Getenv(envHopAckCrashPoint)
	if point == "" {
		t.Skip("not a crash child: " + envHopAckCrashPoint + " is unset")
	}
	dir := os.Getenv(envHopAckCrashDir)
	if dir == "" {
		t.Fatalf("child: %s is empty", envHopAckCrashDir)
	}
	state, reason := hopAckOutcome(t, os.Getenv(envHopAckCrashOutcome))

	// NO Close anywhere: a graceful close is what this test exists to rule out.
	st := ack.NewStore(ack.Options{})
	ob, err := NewOutbox(OutboxOptions{BusID: hopAckOriginBus})
	if err != nil {
		t.Fatalf("child: NewOutbox: %v", err)
	}
	l, err := wal.Open(wal.LogOptions{Dir: dir, Applier: hopAckRouter{st: st, ob: ob}})
	if err != nil {
		t.Fatalf("child: wal.Open: %v", err)
	}
	if err := st.Attach(l); err != nil {
		t.Fatalf("child: ack Attach: %v", err)
	}
	// Nth = 2 of the OUTBOX kind: the first is the Enqueue below, which must
	// complete for real; the second is the hop settle, and that is the one cut
	// into. Ack-kind writes go through st's own, unwrapped, attachment.
	if err := ob.Attach(&crashinject.KillOnNth{Log: l, Kind: OutboxRecordKind, Nth: 2, At: point}); err != nil {
		t.Fatalf("child: outbox Attach: %v", err)
	}

	key := hopAckKey(t)
	// E1 then E2: the sender-visible row is accepted, then in_flight because a
	// hop is owed. Both must complete before the crash window opens.
	if err := st.Accept(key, hopAckSender, hopAckRecipient); err != nil {
		t.Fatalf("child: Accept: %v", err)
	}
	if err := st.MarkInFlight(key, hopAckRecipient); err != nil {
		t.Fatalf("child: MarkInFlight: %v", err)
	}
	rec, err := ob.Enqueue(OutboxJob{PeerBusID: hopAckPeerBus, OriginMessageID: key, Size: 11, ContentSHA256: obHash})
	if err != nil {
		t.Fatalf("child: Enqueue: %v", err)
	}
	_, err = ob.Settle(rec.JobID, state, reason)
	t.Fatalf("child: hop Settle(%s) returned %v but the durable log kills this process at %q; THE CRASH WAS NEVER INJECTED", state, err, point)
}

// ---------------------------------------------------------------------------
// The parent
// ---------------------------------------------------------------------------

// TestHopAckCrashRecovery runs the child at every kill point for both a hop ACK
// and a hop NACK, then recovers the directory in THIS process and asserts what
// recovery yields.
func TestHopAckCrashRecovery(t *testing.T) {
	for _, outcome := range []string{"delivered", "abandoned"} {
		for _, point := range []string{crashinject.BeforeWrite, crashinject.AtPrepare, crashinject.AtCommit} {
			outcome, point := outcome, point
			t.Run(outcome+"/"+point, func(t *testing.T) {
				hopAckCrashCase(t, outcome, point)
			})
		}
	}
}

func hopAckCrashCase(t *testing.T, outcome, point string) {
	state, reason := hopAckOutcome(t, outcome)
	key := hopAckKey(t)
	jobID := DeriveJobID(hopAckPeerBus, key)

	dir := t.TempDir()
	crashinject.RunChild(t, "TestHopAckCrashChild",
		envHopAckCrashPoint+"="+point,
		envHopAckCrashOutcome+"="+outcome,
		envHopAckCrashDir+"="+dir,
	)

	// WHAT THE CHILD LEFT ON DISK, read before anything reopens the log.
	var ackCommits, outboxCommits int
	for _, c := range obReplayCommitted(t, dir) {
		switch c.Entry.Kind {
		case ack.RecordKind:
			ackCommits++
		case OutboxRecordKind:
			outboxCommits++
		}
	}
	// The hop settle wrote NO ack-kind record at any kill point: exactly the
	// accept and the in-flight the child wrote before the hop.
	if ackCommits != 2 {
		t.Errorf("committed ack-kind records = %d, want exactly 2 (accept, in_flight). A hop %s must not write the sender-visible record (ACK-CONTRACT.md §8.2 note 3, §8.4).", ackCommits, outcome)
	}
	wantOutbox := 1 // the enqueue
	if point == crashinject.AtCommit {
		wantOutbox = 2 // enqueue + the committed hop settle
	}
	if outboxCommits != wantOutbox {
		t.Errorf("committed outbox records = %d, want %d at kill point %q", outboxCommits, wantOutbox, point)
	}

	// RECOVER.
	st := ack.NewStore(ack.Options{})
	ob, err := NewOutbox(OutboxOptions{BusID: hopAckOriginBus})
	if err != nil {
		t.Fatalf("NewOutbox: %v", err)
	}
	l, err := wal.Open(wal.LogOptions{Dir: dir, Applier: hopAckRouter{st: st, ob: ob}})
	if err != nil {
		t.Fatalf("wal.Open after the crash: %v. Invariant 6: recovery always reaches a running server.", err)
	}
	defer l.Close()
	if err := st.Attach(l); err != nil {
		t.Fatalf("ack Attach: %v", err)
	}
	spy := &hopAckIndexSpy{l: l}
	if err := ob.Attach(spy); err != nil {
		t.Fatalf("outbox Attach: %v", err)
	}

	hopAckAssertSenderRowUntouched(t, st, key, outcome, point)

	job, ok := ob.Lookup(jobID)
	if !ok {
		t.Fatalf("outbox job %s is missing after recovery. Its Enqueue completed before the crash window opened, so losing it loses an accepted obligation to the peer (invariant 4).", jobID)
	}
	rec := l.Recovered()
	inPending := false
	for _, p := range ob.Pending() {
		if p.JobID == jobID {
			inPending = true
		}
	}

	switch point {
	case crashinject.BeforeWrite:
		if job.State != OutboxPending || !inPending {
			t.Errorf("recovered job state=%s inPending=%v, want pending and listed: no byte of the hop settle was written", job.State, inPending)
		}
		if len(rec.Dangling) != 0 {
			t.Errorf("recovery reports dangling prepares %v, want none: the child died before the settle's Write", rec.Dangling)
		}

	case crashinject.AtPrepare:
		if job.State != OutboxPending || !inPending || !job.SettledAt.IsZero() || job.Reason != "" {
			t.Errorf("recovered job = {state:%s pending:%v settled_at:%v reason:%q}, want a bare pending job. The hop %s reached PREPARE and never COMMIT; recovering it as settled resurrects a transaction that did not happen (invariant 5).", job.State, inPending, job.SettledAt, job.Reason, outcome)
		}
		// INVARIANT 1: the index the discarded prepare burned is never reused.
		if len(rec.Dangling) == 0 {
			t.Fatalf("recovery reports NO dangling prepare, but the child was killed between the prepare fsync and the commit; either the crash was not injected there, or the discard left no trace (invariant 6)")
		}
		burned := rec.Dangling[len(rec.Dangling)-1]
		if rec.NextIndex <= burned {
			t.Errorf("Recovered().NextIndex = %d but the discarded prepare burned %d; the sequence must advance past the hole (invariant 1)", rec.NextIndex, burned)
		}
		// Prove it with a real append: the retry the forwarder would make.
		if _, err := ob.Settle(jobID, state, reason); err != nil {
			t.Fatalf("re-settling the recovered pending job: %v", err)
		}
		if len(spy.writes) != 1 {
			t.Fatalf("post-recovery settle made %d writes, want 1", len(spy.writes))
		}
		if got := spy.writes[0].PrepareIndex; got <= burned {
			t.Errorf("the first write after recovery took prepare index %d, but the discarded prepare had already burned %d (invariant 1: never reused)", got, burned)
		}
		// And the retried hop settle, now COMMITTED, still did not move the
		// sender-visible row.
		hopAckAssertSenderRowUntouched(t, st, key, outcome, point+"+retry")

	case crashinject.AtCommit:
		if job.State != state || job.SettledAt.IsZero() || job.Reason != reason {
			t.Errorf("recovered job = {state:%s settled_at:%v reason:%q}, want {state:%s reason:%q}. The hop %s's COMMIT was fsynced before the kill; it is accepted history and recovery must produce it from the log alone (invariant 4).", job.State, job.SettledAt, job.Reason, state, reason, outcome)
		}
		if inPending {
			t.Errorf("a job whose hop %s COMMITTED is listed in Pending() after recovery; the forwarder would re-send it (resurrection)", outcome)
		}
		if len(rec.Dangling) != 0 {
			t.Errorf("recovery reports dangling prepares %v, want none: the settle committed", rec.Dangling)
		}
		// Not re-queueable: re-enqueueing a settled job is the resurrection that
		// turns at-least-once into at-least-twice.
		if _, err := ob.Enqueue(OutboxJob{PeerBusID: hopAckPeerBus, OriginMessageID: key, Size: 11, ContentSHA256: obHash}); !errors.Is(err, ErrOutboxSettled) {
			t.Errorf("re-Enqueue of the recovered settled job returned %v, want ErrOutboxSettled", err)
		}
		// A verbatim repeat of the settle is idempotent and writes nothing
		// (invariant 10, first case).
		if _, err := ob.Settle(jobID, state, reason); err != nil {
			t.Errorf("repeating the recovered settlement: %v, want idempotent success", err)
		}
		if len(spy.writes) != 0 {
			t.Errorf("post-recovery repeat/refusal made %d durable writes, want 0", len(spy.writes))
		}
	}
}

// hopAckAssertSenderRowUntouched asserts the sender-visible row is exactly what
// E1+E2 left: in_flight, no settlement, no class, no attestation, one row.
func hopAckAssertSenderRowUntouched(t *testing.T, st *ack.Store, key, outcome, at string) {
	t.Helper()
	r, ok := st.Lookup(key, hopAckRecipient)
	if !ok {
		t.Fatalf("[%s] the sender-visible row is missing after recovery; its accept and in-flight writes completed before the crash window opened (invariant 4)", at)
	}
	if r.State != ack.StateInFlight || !r.SettledAt.IsZero() || r.Class != "" || r.AttestedBy != "" {
		t.Errorf("[%s] sender-visible row = {state:%s settled_at:%v class:%q attested_by:%q}, want in_flight with no settlement. A hop %s settles this bus's obligation TO THE PEER and must not advance the sender-visible state (ACK-CONTRACT.md §8.2 note 3, §8.4).", at, r.State, r.SettledAt, r.Class, r.AttestedBy, outcome)
	}
	if r.Sender != hopAckSender || r.AcceptedAt.IsZero() {
		t.Errorf("[%s] sender-visible row lost its accept fields: sender=%q accepted_at=%v", at, r.Sender, r.AcceptedAt)
	}
	if n := st.Len(); n != 1 {
		t.Errorf("[%s] ack.Store holds %d rows, want exactly 1", at, n)
	}
}
