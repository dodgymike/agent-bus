package ack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
)

// AckRetryEngine is the SENDER-SIDE retry-and-bounce mechanism for a message
// whose END-TO-END terminal ACK/NACK never came back (ACK-RETRY-ENGINE, ACK-14).
//
// It is a NEW mechanism at the ACK/NACK CORRELATION layer, distinct from the
// transport-hop outbox retry (relay/forward.go), which settles the moment a hop
// accepts custody and does NOT retry because a terminal ack never returned.
//
// # WHAT IT WATCHES, AND WHY THAT IS THE RIGHT DURABLE STATE
//
// The ORIGIN bus already holds a durable per-(correlation key, recipient) row in
// this package's Store: `accepted` until a terminal ACK/NACK back-propagates or
// the 24h retention sweep. That row is the correlation-layer fact "we are still
// awaiting a terminal ack", so the engine reads Store.NonTerminal each tick and
// acts on the rows that have not settled. It invents NO new durable structure
// and adds NO new field (the brief's Q1): AcceptedAt is both the retention
// anchor and the retry-horizon anchor, it is durable, and it is re-scanned after
// a restart — so the engine's exhaustion decision survives a crash without any
// state of its own.
//
// # WHAT "RETRY" MEANS HERE (Q2), GIVEN TWO ARCHITECTURAL CONSTRAINTS
//
//   - A second relay.Forwarder.Enqueue for an already-DELIVERED job id is
//     refused with ErrOutboxSettled (relay/outbox.go): the transport outbox
//     deliberately prevents resurrection (at-least-once, not at-least-twice).
//   - The relay idempotency key IS the origin message id, so a re-POST of the
//     identical message is a DUPLICATE at every hop and at the recipient
//     (invariant 10 case 1): the recipient returns the original result, does not
//     re-apply, does not re-deliver to the application and does not re-prompt an
//     ACK.
//
// So a literal message re-send is refused once a hop took custody and useless at
// the recipient. The engine's Resend hook is therefore a BEST-EFFORT re-drive
// through the existing egress path that treats ErrOutboxSettled as success; it
// is genuinely useful only when the durable outbox record has been lost/swept
// (then a fresh pending job is created, an idempotency-safe real re-drive) and a
// safe no-op otherwise. The operator-visible outcome is the BOUNCE.
//
// # INVARIANT 4 (Q3)
//
// The bounce is ack.Store.Settle, which commits and fsyncs the undeliverable
// terminal BEFORE it is visible. The EXHAUSTION decision is derived from the
// DURABLE AcceptedAt plus the horizon, never from the in-memory attempt counter
// (which only spaces re-sends). No local write stands in for the end-to-end
// fact.
//
// # INVARIANT 10 (Q4) AND NO NEW DISCONNECT
//
// A re-drive reuses the origin message id as the idempotency key; the three
// idempotency cases are absorbed by the UNCHANGED relay ingest path. The bounce
// (Settle) already enforces invariant 10: a byte-identical undeliverable bounce
// is a legitimate retry (nil), a DIFFERENT terminal is ErrTerminal (rejected and
// logged, no disconnect), and a REAL terminal (delivered/refused) that wins the
// race against the bounce returns ErrTerminal — which is the CORRECT outcome,
// because a message that actually settled must not be bounced. Nothing here
// disconnects anything.
type AckRetryEngine struct {
	store  retryStore
	resend ResendFunc
	cfg    RetryConfig

	// mu guards attempts and the started/closed flags.
	mu       sync.Mutex
	attempts map[key]attemptState
	started  bool
	closed   bool

	stop chan struct{}
	done chan struct{}
}

// retryStore is the subset of *Store the engine drives. It is an interface so
// the engine is testable without a durable log-backed table and so the two
// methods it depends on are visible in the type.
type retryStore interface {
	NonTerminal() []Record
	Settle(correlationKey, recipient string, state State, class Class, attestedBy Attestation) error
}

// ResendFunc best-effort re-drives delivery for one (correlation key,
// recipient). It MUST be idempotency-safe (the relay idempotency key is the
// origin message id) and MUST treat "a hop already took custody" as success
// rather than an error. A nil ResendFunc disables re-send: the engine then only
// bounces a row on horizon expiry, which is a legitimate configuration (the
// transport layer already retries the hop).
type ResendFunc func(correlationKey, recipient string) error

// attemptState is the IN-MEMORY re-send schedule for one row. It is NOT durable:
// after a restart it is rebuilt as empty, so a crash can cost a few extra
// re-drives (all idempotency-safe) but never a missed bounce, because the bounce
// is driven by the durable AcceptedAt.
type attemptState struct {
	count int
}

// RetryConfig configures an AckRetryEngine. Horizon must be > 0 for the engine
// to do anything; Run returns immediately when it is not.
type RetryConfig struct {
	// BusID is THIS bus's id. A row whose recipient's home bus equals BusID is
	// LOCAL and is skipped entirely (there is no hop to re-drive, and a
	// delivered-but-unacked local message is not "undeliverable"). The engine's
	// scope is the operator's cross-bus case.
	BusID string

	// Horizon is the total wall-clock, measured from the row's durable
	// AcceptedAt, after which a still-non-terminal REMOTE row is bounced. It is a
	// DIFFERENT question from the transport retry horizon (which bounds
	// at-least-once vs duplicate delivery); this one is "how long does a sender
	// wait for a terminal ack before giving up". It MUST be strictly less than
	// Retention (24h) so the bounce lands while the row is still retained;
	// NewAckRetryEngine refuses a Horizon >= Retention.
	Horizon time.Duration

	// Interval is the base spacing for exponential re-send backoff: the k-th
	// re-send (0-indexed) is due at AcceptedAt + Interval*2^k.
	Interval time.Duration

	// MaxAttempts bounds the number of re-drives before the engine stops
	// re-sending and simply waits for the horizon to bounce. 0 means no re-send
	// at all (bounce-only).
	MaxAttempts int

	// Tick is the background loop period. 0 means DefaultRetryTick.
	Tick time.Duration

	// Now supplies the clock. nil means time.Now.
	Now func() time.Time

	// Logger receives every re-drive, every bounce and every dropped bounce. nil
	// discards.
	Logger *logging.Logger
}

// DefaultRetryTick is the background loop period when RetryConfig.Tick is 0.
const DefaultRetryTick = time.Minute

// ErrRetryConfig is returned by NewAckRetryEngine for a configuration that would
// make the engine unsound.
var ErrRetryConfig = errors.New("ack: invalid retry-engine configuration")

// NewAckRetryEngine validates cfg and returns an engine. It does NOT start the
// background loop; call Run for that.
//
// A nil store is refused: an engine with nothing to read would bounce nothing
// and re-drive nothing, which is indistinguishable from working.
func NewAckRetryEngine(store retryStore, resend ResendFunc, cfg RetryConfig) (*AckRetryEngine, error) {
	if store == nil {
		return nil, fmt.Errorf("%w: a store is required", ErrRetryConfig)
	}
	if err := ids.ValidateBusID(cfg.BusID); err != nil {
		return nil, fmt.Errorf("%w: bus id: %v", ErrRetryConfig, err)
	}
	if cfg.Horizon <= 0 {
		return nil, fmt.Errorf("%w: horizon must be > 0 (it is %s); a zero horizon would leave every awaiting-ack row non-terminal until the 24h retention sweep, which is the very behaviour this engine exists to replace", ErrRetryConfig, cfg.Horizon)
	}
	if cfg.Horizon >= Retention {
		return nil, fmt.Errorf("%w: horizon %s must be strictly less than the retention window %s, or the row would be swept to `unknown` before the bounce could be recorded", ErrRetryConfig, cfg.Horizon, Retention)
	}
	if cfg.MaxAttempts < 0 {
		return nil, fmt.Errorf("%w: max attempts must be >= 0 (it is %d)", ErrRetryConfig, cfg.MaxAttempts)
	}
	if cfg.MaxAttempts > 0 && cfg.Interval <= 0 {
		return nil, fmt.Errorf("%w: interval must be > 0 when max attempts is %d", ErrRetryConfig, cfg.MaxAttempts)
	}
	if cfg.Tick <= 0 {
		cfg.Tick = DefaultRetryTick
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = logging.New(io.Discard, logging.LevelError)
	}
	return &AckRetryEngine{
		store:    store,
		resend:   resend,
		cfg:      cfg,
		attempts: make(map[key]attemptState),
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}, nil
}

// Run drives the engine until ctx is cancelled or Close is called. It ticks
// every cfg.Tick and runs one pass per tick. It is safe to call once; a second
// call is a no-op.
func (e *AckRetryEngine) Run(ctx context.Context) {
	e.mu.Lock()
	if e.started || e.closed {
		e.mu.Unlock()
		return
	}
	e.started = true
	e.mu.Unlock()

	defer close(e.done)
	t := time.NewTicker(e.cfg.Tick)
	defer t.Stop()
	e.cfg.Logger.Info("ACK RETRY ENGINE started: non-terminal delivery rows will be re-driven with bounded backoff and BOUNCED to the sender (undeliverable / horizon_expired) if no terminal ack returns within the horizon",
		"horizon", e.cfg.Horizon.String(),
		"interval", e.cfg.Interval.String(),
		"max_attempts", e.cfg.MaxAttempts,
		"tick", e.cfg.Tick.String(),
	)
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.stop:
			return
		case <-t.C:
			e.Tick(e.cfg.Now())
		}
	}
}

// Close stops the background loop and waits for it to exit. It is idempotent.
func (e *AckRetryEngine) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.closed = true
	started := e.started
	close(e.stop)
	e.mu.Unlock()
	if started {
		<-e.done
	}
}

// Tick runs one pass at the given clock reading. It is exported so a test can
// drive the engine deterministically without the background loop; production
// calls it from Run.
//
// The pass is sequential and holds no lock across a Settle or a Resend, so a
// concurrent terminal ACK (relay back-propagation, or a local recipient ACK)
// races the engine at the Store, which resolves it: the first terminal wins and
// the loser is told ErrTerminal, absorbed here without a disconnect.
func (e *AckRetryEngine) Tick(now time.Time) {
	rows := e.store.NonTerminal()

	seen := make(map[key]struct{}, len(rows))
	for _, r := range rows {
		k := r.key()
		seen[k] = struct{}{}

		// LOCAL recipients are out of scope: there is no hop to re-drive and a
		// delivered-but-unacked local message is not "undeliverable". Skipping
		// leaves the current accepted->unknown behaviour unchanged for them.
		if e.isLocal(r.Recipient) {
			continue
		}

		age := now.Sub(r.AcceptedAt)

		// EXHAUSTION IS THE DURABLE HORIZON. Decided from AcceptedAt (durable),
		// never from the in-memory counter, so a restart cannot forget it.
		if age >= e.cfg.Horizon {
			e.bounce(r, now)
			e.forget(k)
			continue
		}

		if e.resend == nil || e.cfg.MaxAttempts <= 0 {
			continue
		}
		st := e.attemptState(k)
		if st.count >= e.cfg.MaxAttempts {
			// Attempts spent; wait for the horizon to bounce.
			continue
		}
		if age < e.backoff(st.count) {
			continue
		}
		e.fireResend(r)
		st.count++
		e.setAttemptState(k, st)
	}

	// Forget schedules for rows that have settled or been swept since the last
	// tick, so the in-memory map stays bounded by the live non-terminal set.
	e.mu.Lock()
	for k := range e.attempts {
		if _, ok := seen[k]; !ok {
			delete(e.attempts, k)
		}
	}
	e.mu.Unlock()
}

// backoff returns the age at which re-send number `count` (0-indexed) becomes
// due: Interval*2^count. It is capped so it never overflows past the horizon —
// once it would exceed the horizon the row is bounced by the horizon check
// before this is consulted.
func (e *AckRetryEngine) backoff(count int) time.Duration {
	d := e.cfg.Interval
	for i := 0; i < count; i++ {
		d *= 2
		if d >= e.cfg.Horizon {
			return e.cfg.Horizon
		}
	}
	return d
}

// fireResend runs the Resend hook and logs the outcome. A re-drive failure is
// NOT fatal: the horizon will still bounce the row, so the failure is logged and
// the pass continues.
func (e *AckRetryEngine) fireResend(r Record) {
	if err := e.resend(r.CorrelationKey, r.Recipient); err != nil {
		e.cfg.Logger.Warn("a delivery RE-DRIVE for a message still awaiting a terminal ack could not be issued; the message's durable state is unchanged and the retry horizon will still bounce it if no terminal ack returns",
			"correlation_key", r.CorrelationKey,
			"recipient", r.Recipient,
			"err", err.Error(),
		)
		return
	}
	e.cfg.Logger.Debug("re-drove delivery for a message still awaiting a terminal ack (idempotency-safe: the relay idempotency key is the origin message id)",
		"correlation_key", r.CorrelationKey,
		"recipient", r.Recipient,
	)
}

// bounce is the ACK-14 bounce: the sender-visible face of a terminal negative.
// It is EXACTLY the undeliverable/horizon_expired terminal, reusing the closed
// 12-class enum (§5.2) — never a synonym. The sender observes it through the
// existing GET /v1/ack route (ACK-9). One notion of "exhausted", one call.
//
// A bounce that CANNOT be recorded is logged loudly (invariant 6) and DROPPED —
// never retried into a loop; a bounce must never generate a bounce. The three
// non-nil outcomes:
//
//   - ErrTerminal: a REAL terminal (delivered/refused) already stands, or won the
//     race. This is the CORRECT outcome — a message that actually settled must
//     not be bounced — so it is logged at debug, not as a fault.
//   - ErrNoRecord: the row was swept between NonTerminal and here. The bounce has
//     nothing to attach to; logged at warn and dropped.
//   - anything else (fsync failure, ErrConcurrentTransition): logged at warn and
//     dropped. The next tick re-reads the durable state and tries again if the
//     row is still non-terminal, which is retrying the OBSERVATION, not looping a
//     bounce.
func (e *AckRetryEngine) bounce(r Record, now time.Time) {
	err := e.store.Settle(r.CorrelationKey, r.Recipient, StateUndeliverable, ClassHorizonExpired, AttestedByPeerBus)
	switch {
	case err == nil:
		e.cfg.Logger.Info("BOUNCED to sender: no terminal delivery ack returned within the retry horizon, so the sender-visible delivery state is now undeliverable / horizon_expired. The sender observes this via GET /v1/ack; the message body is not returned (invariant 6)",
			"correlation_key", r.CorrelationKey,
			"recipient", r.Recipient,
			"sender", r.Sender,
			"class", string(ClassHorizonExpired),
			"age", now.Sub(r.AcceptedAt).String(),
		)
	case errors.Is(err, ErrTerminal):
		e.cfg.Logger.Debug("a bounce was not applied because a real terminal outcome already stands for this pair; terminal is absorbing and a delivered/refused message must not be bounced",
			"correlation_key", r.CorrelationKey,
			"recipient", r.Recipient,
		)
	case errors.Is(err, ErrNoRecord):
		e.cfg.Logger.Warn("a bounce could NOT be delivered because the delivery lifecycle row was swept before it could be recorded; the bounce is DROPPED and NOT retried into a loop (a bounce must never generate a bounce). The sender reads `unknown` for this key, which is the honest answer once the row is gone",
			"correlation_key", r.CorrelationKey,
			"recipient", r.Recipient,
		)
	default:
		e.cfg.Logger.Warn("a bounce could NOT be recorded; it is DROPPED, not looped. The row is still non-terminal, so the next tick will re-read the durable state and try once more — that is retrying the observation, not looping a bounce",
			"correlation_key", r.CorrelationKey,
			"recipient", r.Recipient,
			"err", err.Error(),
		)
	}
}

// isLocal reports whether recipient's home bus is THIS bus. A recipient that
// fails to parse is treated as non-local: it should never appear (Accept
// validates it), and treating it as remote at worst issues a re-drive that
// errors harmlessly.
func (e *AckRetryEngine) isLocal(recipient string) bool {
	busID, _, _, err := ids.ParseAgentID(recipient)
	if err != nil {
		return false
	}
	return strings.EqualFold(busID, e.cfg.BusID)
}

func (e *AckRetryEngine) attemptState(k key) attemptState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.attempts[k]
}

func (e *AckRetryEngine) setAttemptState(k key, st attemptState) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.attempts[k] = st
}

func (e *AckRetryEngine) forget(k key) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.attempts, k)
}
