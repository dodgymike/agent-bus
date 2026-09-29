package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/dodgymike/agent-bus/internal/ack"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/relay"
)

// ACK-8-FU-D2-OBLIGATIONLOST (ACK-CONTRACT.md §14 D2): tell the SENDER when an
// onward obligation was abandoned at restart.
//
// relay.Forwarder.Resume settles a recovered job ABANDONED when it cannot be
// resumed (the message is gone or unreadable, its content no longer matches the
// job, the peer is now on its traversed path, or the envelope cannot be rebuilt
// — e.g. a record written before RELAY-48 kept the origin attestation). Before
// this file the loss was logged on this bus and the sender was told nothing: its
// row stayed `in_flight` until the 24h retention sweep and then read `unknown`.
// Now each such loss becomes the terminal `undeliverable` / `obligation_lost` —
// EXCEPT the "message gone" arm: recipients and the upstream hop both come from
// the retained message, so when it is gone emit logs a WARN and sends nothing.
//
// # WHERE THE OUTCOME GOES
//
//   - THIS BUS MINTED THE CORRELATION KEY (the loss is on the first hop): the
//     sender's row is HERE, and it is settled directly with ack.Store.Settle.
//   - ANOTHER BUS MINTED IT (this bus is an intermediate): the outcome is sent
//     one hop back through the EXISTING back-propagation adapter (ackTransit:
//     relay.DisposeAck over this bus's own stored path, then
//     relay.BackPropagator.Propagate), and each hop above carries it on exactly
//     as it carries any other bus-emitted terminal. The origin binds it through
//     the unchanged §6.2 obligation check and settles it through the unchanged
//     federation.settleAck path.
//
// # WHAT THIS BUS ASSERTS, AND WHAT IT DOES NOT
//
// The frame is THIS bus's own statement about THIS bus's own hop: a bus-emitted
// class (§5.2), outcome `undeliverable`, and NO attestation — a bus-sourced
// outcome may not carry one (relay.ValidateAckAttestation), so nothing the
// origin or the recipient said is restated or re-signed. The origin records it
// as `peer_bus`, the label for "an adjacent bus said this, over an authenticated
// link, about an obligation the origin wrote".
//
// # WHICH RECIPIENTS
//
// The recipients of the retained message whose BUS HALF equals the job's peer.
// That is exactly the set the job served: relay.Forwarder.targets keys a
// directed job on relay.Registry.Route, which answers the recipient's bus half
// (compared exactly, as Route does). A broadcast has no per-recipient row and
// produces nothing here.
//
// # DURABILITY AND IDEMPOTENCY (invariants 4 and 10)
//
// The forwarder reports a loss only after its abandoned tombstone is fsynced,
// and the tombstone retires the job from Outbox.Pending, so a later restart
// never reports the same loss again. The origin fsyncs the settle before it
// answers 200. A re-sent identical outcome is a replay (200, duplicate) and a
// DIFFERENT terminal already standing — `delivered`, or the sender-side retry
// engine's `horizon_expired` — wins: terminal is absorbing (§8), the origin
// answers its uniform 409, this emitter treats that as FINAL and stops. Nothing
// here disconnects anything.
//
// # THE ACCEPTED COST
//
// Emission is in-process and not itself durable. A crash between the tombstone
// and the emission, a message pruned before the emission, or an upstream that
// stays unreachable through the bounded retry below, each lose the NACK. Each is
// logged. The sender's row then falls back to the retry engine's
// `horizon_expired` bounce when -ack-retry-horizon is set, and otherwise to
// `in_flight` until retention and then `unknown` — the pre-D2 behaviour, for
// those cases only.

// obligationLostRetryDelays is the bounded in-process retry schedule for an
// emission that failed "not now". Five retries over about 31 s: enough to ride
// out an upstream that is restarting at the same moment, and short enough that
// a shutdown is never held by it (every wait selects on ctx).
var obligationLostRetryDelays = []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 16 * time.Second}

// obligationLostEmitter records the losses Resume reports and emits the NACKs
// afterwards, serially, on one goroutine.
//
// record is ForwarderOptions.OnObligationLost. It only appends: Resume runs
// before the bus serves and must not wait on a peer. The pending slice is
// bounded by the outbox's own pending quota, since each entry is one pending
// record Resume abandoned.
type obligationLostEmitter struct {
	busID string

	// recipients answers "who was this message addressed to", from the
	// retained message's routing metadata (store.RelayProvenanceByOriginMessageID
	// — body-free, invariant 6). ok=false means it is no longer retained.
	recipients func(correlationKey string) ([]string, bool)

	// settleLocal is ack.Store.Settle, for a key THIS bus minted. Nil when this
	// build keeps no lifecycle table.
	settleLocal func(correlationKey, recipient string, state ack.State, class ack.Class, by ack.Attestation) error

	// transit is (*ackTransit).TransitAck, for a key another bus minted. Nil
	// when this build carries no acknowledgement further back. Assigned after
	// construction (the adapter is built after the forwarder) and before Resume.
	transit func(ctx context.Context, frame relay.PeerAckRequest) error

	now    func() time.Time
	delays []time.Duration
	log    *logging.Logger

	mu      sync.Mutex
	pending []relay.ObligationLost

	cancel context.CancelFunc
	done   chan struct{}
}

func newObligationLostEmitter(busID string, recipients func(string) ([]string, bool), log *logging.Logger) *obligationLostEmitter {
	if log == nil {
		log = logging.New(discardWriter{}, logging.LevelError)
	}
	return &obligationLostEmitter{
		busID:      busID,
		recipients: recipients,
		now:        time.Now,
		delays:     obligationLostRetryDelays,
		log:        log,
	}
}

// record is the forwarder hook. It never blocks.
func (e *obligationLostEmitter) record(ev relay.ObligationLost) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pending = append(e.pending, ev)
}

func (e *obligationLostEmitter) take() []relay.ObligationLost {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.pending
	e.pending = nil
	return out
}

// start emits every recorded loss on one background goroutine. stop cancels it
// and waits, so no emission (and no WAL write through settleLocal) outlives the
// caller's shutdown ordering.
func (e *obligationLostEmitter) start(ctx context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	e.cancel = cancel
	e.done = make(chan struct{})
	go func() {
		defer close(e.done)
		e.emitAll(ctx)
	}()
}

func (e *obligationLostEmitter) stop() {
	if e.cancel == nil {
		return
	}
	e.cancel()
	<-e.done
}

// emitAll emits every loss recorded so far, in the order Resume reported them.
func (e *obligationLostEmitter) emitAll(ctx context.Context) {
	for _, ev := range e.take() {
		if ctx.Err() != nil {
			e.log.Warn("shutdown before an obligation_lost outcome was emitted; the SENDER is not told of this loss by this bus (the abandoned outbox tombstone is durable and is not re-detected at the next start)",
				"local_bus", e.busID, "peer_bus", ev.PeerBusID, "correlation_key", ev.OriginMessageID, "job_id", ev.JobID)
			continue
		}
		e.emit(ctx, ev)
	}
}

// emit turns one loss into one terminal per affected recipient.
func (e *obligationLostEmitter) emit(ctx context.Context, ev relay.ObligationLost) {
	originBus, _, err := ids.ParseMessageID(ev.OriginMessageID)
	if err != nil {
		// Unreachable: the outbox validates this field on write and on replay.
		e.log.Error("an abandoned relay job names a correlation key that does not parse; no obligation_lost outcome can be addressed for it",
			"local_bus", e.busID, "peer_bus", ev.PeerBusID, "job_id", ev.JobID, "err", err.Error())
		return
	}
	all, ok := e.recipients(ev.OriginMessageID)
	if !ok {
		e.log.Warn("the SENDER is NOT told of an abandoned onward obligation: the message is no longer retained on this bus, so neither its recipients nor the hop it arrived from can be resolved. The sender's row falls back to the ack retry engine's horizon_expired bounce if -ack-retry-horizon is set, and otherwise stays in_flight until retention and then reads unknown",
			"local_bus", e.busID, "peer_bus", ev.PeerBusID, "correlation_key", ev.OriginMessageID, "job_id", ev.JobID)
		return
	}
	var affected []string
	for _, r := range all {
		bus, _, _, perr := ids.ParseAgentID(r)
		if perr == nil && bus == ev.PeerBusID {
			affected = append(affected, r)
		}
	}
	if len(affected) == 0 {
		e.log.Info("an abandoned onward obligation has no per-recipient row to settle (a broadcast, or no recipient homed on that peer); nothing to emit",
			"local_bus", e.busID, "peer_bus", ev.PeerBusID, "correlation_key", ev.OriginMessageID, "job_id", ev.JobID)
		return
	}
	local := strings.EqualFold(originBus, e.busID)
	for _, r := range affected {
		if local {
			e.retry(ctx, ev, r, e.settleHere)
		} else {
			e.retry(ctx, ev, r, e.sendBack)
		}
	}
}

// attemptFunc makes one attempt and reports whether it is FINAL (success, or a
// failure no retry can change).
type attemptFunc func(ctx context.Context, ev relay.ObligationLost, recipient string) (final bool)

func (e *obligationLostEmitter) retry(ctx context.Context, ev relay.ObligationLost, recipient string, attempt attemptFunc) {
	for i := 0; ; i++ {
		if attempt(ctx, ev, recipient) {
			return
		}
		if i >= len(e.delays) {
			e.log.Warn("GAVE UP emitting an obligation_lost outcome after the bounded retry schedule; the SENDER is not told of this loss by this bus. Its row falls back to the ack retry engine's horizon_expired bounce if -ack-retry-horizon is set",
				"local_bus", e.busID, "peer_bus", ev.PeerBusID, "correlation_key", ev.OriginMessageID, "recipient", recipient, "attempts", i+1)
			return
		}
		t := time.NewTimer(e.delays[i])
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// settleHere records the terminal on THIS bus's own row (this bus minted the key).
func (e *obligationLostEmitter) settleHere(_ context.Context, ev relay.ObligationLost, recipient string) bool {
	if e.settleLocal == nil {
		e.log.Warn("an onward obligation this bus originated was abandoned at restart, and this build keeps no delivery lifecycle table, so there is no row to settle",
			"local_bus", e.busID, "peer_bus", ev.PeerBusID, "correlation_key", ev.OriginMessageID, "recipient", recipient)
		return true
	}
	err := e.settleLocal(ev.OriginMessageID, recipient, ack.StateUndeliverable, ack.ClassObligationLost, ack.AttestedByPeerBus)
	switch {
	case err == nil:
		e.log.Info("SENDER TOLD: an onward obligation was abandoned at restart, so the delivery state is now undeliverable / obligation_lost",
			"local_bus", e.busID, "peer_bus", ev.PeerBusID, "correlation_key", ev.OriginMessageID, "recipient", recipient)
		return true
	case errors.Is(err, ack.ErrTerminal):
		// Terminal is absorbing: a real outcome, or the retry engine's bounce,
		// already stands. Correct, and final.
		e.log.Info("obligation_lost NOT recorded: a different terminal outcome already stands for this row, and the first terminal wins",
			"local_bus", e.busID, "correlation_key", ev.OriginMessageID, "recipient", recipient)
		return true
	case errors.Is(err, ack.ErrNoRecord):
		e.log.Warn("obligation_lost NOT recorded: no delivery lifecycle row exists for this recipient (swept, or none was recorded at send time)",
			"local_bus", e.busID, "correlation_key", ev.OriginMessageID, "recipient", recipient)
		return true
	default:
		e.log.Warn("obligation_lost could not be recorded yet; retrying",
			"local_bus", e.busID, "correlation_key", ev.OriginMessageID, "recipient", recipient, "err", err.Error())
		return false
	}
}

// sendBack carries the terminal one hop back toward the bus that minted the key.
func (e *obligationLostEmitter) sendBack(ctx context.Context, ev relay.ObligationLost, recipient string) bool {
	if e.transit == nil {
		e.log.Warn("an onward obligation this bus relayed was abandoned at restart, and this build carries no acknowledgement back toward the origin, so the SENDER is not told",
			"local_bus", e.busID, "peer_bus", ev.PeerBusID, "correlation_key", ev.OriginMessageID, "recipient", recipient)
		return true
	}
	frame := relay.PeerAckRequest{
		ProtocolVersion:    relay.AckWireVersion,
		CorrelationKey:     ev.OriginMessageID,
		Recipient:          recipient,
		Outcome:            relay.AckUndeliverable.String(),
		Class:              string(relay.AckObligationLost),
		EmittedAtUnixMilli: e.now().UnixMilli(),
	}
	// The SAME validation a receiving bus applies, so this bus never emits a
	// frame its own peer surface would refuse.
	v, err := relay.ValidatePeerAckRequest(frame, relay.AckSurfacePeer)
	if err != nil {
		e.log.Error("REFUSING to emit an obligation_lost frame that fails this bus's own frame validation; this is a fault in this build",
			"local_bus", e.busID, "correlation_key", ev.OriginMessageID, "recipient", recipient, "err", err.Error())
		return true
	}
	err = e.transit(ctx, relay.AckFrameFrom(v))
	switch {
	case err == nil:
		e.log.Info("obligation_lost carried one hop back toward the origin bus: an onward obligation this bus relayed was abandoned at restart",
			"local_bus", e.busID, "peer_bus", ev.PeerBusID, "correlation_key", ev.OriginMessageID, "recipient", recipient)
		return true
	case relay.AckUpstreamFinallyRefused(err):
		// The upstream's uniform 409: no row, swept, or a different terminal
		// (for example horizon_expired) already stands. FINAL: stop.
		e.log.Info("obligation_lost FINALLY refused one hop back (409): the origin holds no row for it or a terminal outcome already stands; not retried",
			"local_bus", e.busID, "correlation_key", ev.OriginMessageID, "recipient", recipient)
		return true
	case errors.Is(err, errAckTransitUnresolved), errors.Is(err, errAckTransitAtOrigin),
		errors.Is(err, relay.ErrNoUpstreamHop), errors.Is(err, relay.ErrInvalidAckFrame):
		// Already logged by the adapter; no retry can change any of these.
		return true
	default:
		return false
	}
}
