package relay

import (
	"math"
	"sync"
	"time"
)

// OriginRateLimit configures the per-ORIGIN-AGENT token bucket that fronts the
// relay ingest path (RELAY-22 / 48223968). It is a VALUE, not a pointer, so
// there is no typed-nil trap: the zero value (Burst <= 0) simply disables the
// limiter and preserves the historical unlimited behaviour.
//
// # WHY THIS IS THE MULTI-PRINCIPAL PRIMITIVE, AND WHY IT IS KEYED HERE
//
// A relay link MULTIPLEXES AN ENTIRE PEER BUS'S ROSTER over one transport, so
// invariant 10's second disconnect question ("does this connection carry only
// ONE principal's traffic?") is answered NO for every relayed message. Any
// remedy that acts on the CONNECTION or the PEER therefore punishes every
// principal behind that peer for one agent's abuse — a per-socket disconnect
// drops the whole roster, and per-peer rate limiting throttles the honest
// bus-mates alongside the abuser. This limiter is keyed on the FULLY-QUALIFIED
// origin-agent id (m.Sender, "<bus-id>.<agent-id>", invariant 2), so an abusive
// origin-agent empties only ITS OWN bucket: its message is refused with a clean
// retriable 429 (reject-and-log, invariant 6), while every other origin-agent
// behind the same peer keeps flowing and the transport stays up. It is the
// minimum-blast-radius mechanism, which is exactly what invariant 10 requires of
// an abuse defence — it must land on the abusing party, not on the connection.
//
// It is a COMPLEMENT to, not a substitute for, the per-authenticated-peer
// admission control (peerAdmission in the wiring layer: in-flight concurrency
// cap + applied-key quota) and operator de-peering. The peer bound caps the
// aggregate work one peer can drive; this one isolates a single origin-agent
// within an otherwise-honest peer's roster. See DECISIONS.md 2026-09-05.
type OriginRateLimit struct {
	// PerSecond is the sustained refill rate of each origin-agent's bucket, in
	// tokens per second. One token is spent per relayed message accepted for a
	// durable-write attempt. It must be > 0 for the limiter to be enabled.
	PerSecond float64

	// Burst is the bucket capacity: the largest instantaneous run of relayed
	// messages a single origin-agent may make before it is throttled to
	// PerSecond. It must be > 0 for the limiter to be enabled; a zero or negative
	// Burst DISABLES the limiter entirely, which is the zero-value default.
	Burst int
}

// enabled reports whether this configuration turns the limiter on. Both fields
// must be positive: a bucket that can never hold a token, or that never refills,
// would refuse every message forever, which is a worse failure than no limiter
// at all — and on a relay link that failure would be indistinguishable from a
// dead federation.
func (o OriginRateLimit) enabled() bool { return o.Burst > 0 && o.PerSecond > 0 }

// originBucket is one origin-agent's bucket. It is guarded by
// originRateLimiter.mu and holds no lock of its own.
type originBucket struct {
	tokens float64   // available tokens, in [0, burst]
	last   time.Time // when tokens was last refilled
}

// originRateLimiter is a per-origin-agent token-bucket limiter, stdlib only
// (invariant 8 — no golang.org/x/time/rate). One bucket per fully-qualified
// origin-agent id; each relayed message spends one token, and an origin-agent
// with an empty bucket is refused (the caller answers 429, retriable) rather
// than disconnected — a relay link is multi-principal, so the socket carries
// other agents' traffic that must not be dropped (invariant 10).
//
// It deliberately mirrors internal/httpapi.rateLimiter rather than inventing a
// second shape: the two guard different keys (per source IP there, per
// origin-agent here) but the token-bucket-plus-GC mechanics are identical, so a
// reader who has understood one has understood both.
type originRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*originBucket
	rate    float64 // tokens per second
	burst   float64 // bucket capacity

	// lastGC and gcInterval bound the memory the map can hold. An origin-agent
	// that has refilled to full capacity is indistinguishable from one never
	// seen, so its bucket is dropped on the next sweep. A peer asserting many
	// distinct sender labels cannot grow this map without bound past the
	// origin-agents STILL being throttled within one gcInterval — and the
	// wiring-layer per-peer concurrency cap (maxConcurrentRelayIngestsPerPeer)
	// already bounds the rate at which new buckets can be created.
	lastGC     time.Time
	gcInterval time.Duration
}

// defaultOriginRateLimitGCInterval is how often the limiter sweeps out
// fully-refilled buckets. It is a memory-hygiene knob, not a security parameter:
// removing a full bucket loses no throttling state because a full bucket admits
// exactly what a fresh one would.
const defaultOriginRateLimitGCInterval = time.Minute

// newOriginRateLimiter builds a limiter from a validated OriginRateLimit. The
// caller must have checked cfg.enabled(); this does not, and a disabled cfg
// would build a limiter that refuses everything.
func newOriginRateLimiter(cfg OriginRateLimit) *originRateLimiter {
	return &originRateLimiter{
		buckets:    make(map[string]*originBucket),
		rate:       cfg.PerSecond,
		burst:      float64(cfg.Burst),
		gcInterval: defaultOriginRateLimitGCInterval,
	}
}

// allow spends one token for key at time now. It returns whether the message is
// admitted and, when it is not, how long the caller should wait before the
// bucket holds a whole token again.
//
// The refusal is a REFUSAL, never a disconnect: allow returns false and the
// caller answers the ONE message 429. That is invariant 10's rule applied to a
// multi-principal link — an origin-agent that has done nothing worse than send
// too fast, and every bus-mate sharing its transport, keeps the connection.
func (rl *originRateLimiter) allow(key string, now time.Time) (bool, time.Duration) {
	rl.mu.Lock()
	defer rl.mu.Unlock()

	rl.maybeGCLocked(now)

	b := rl.buckets[key]
	if b == nil {
		// A never-seen origin-agent starts with a full bucket, so a legitimate
		// first message is never throttled.
		b = &originBucket{tokens: rl.burst, last: now}
		rl.buckets[key] = b
	} else {
		// Refill for the elapsed time, capped at burst. A clock that went
		// backwards (now < last) must not MANUFACTURE tokens, so a negative
		// elapsed adds nothing.
		if elapsed := now.Sub(b.last); elapsed > 0 {
			b.tokens = math.Min(rl.burst, b.tokens+elapsed.Seconds()*rl.rate)
		}
		b.last = now
	}

	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}

	// Not enough for a whole token. Tell the caller how long until one refills;
	// never less than the time for a single token.
	need := 1 - b.tokens
	wait := time.Duration(need / rl.rate * float64(time.Second))
	if wait <= 0 {
		wait = time.Second
	}
	return false, wait
}

// maybeGCLocked drops fully-refilled buckets when at least gcInterval has passed
// since the last sweep. Caller holds rl.mu.
//
// A bucket at capacity holds no throttling state — it would admit the next
// message exactly as a fresh bucket would — so deleting it is free and keeps the
// map proportional to the number of origin-agents CURRENTLY being throttled plus
// whatever arrived since the last sweep, rather than to every origin-agent label
// a peer ever asserted.
func (rl *originRateLimiter) maybeGCLocked(now time.Time) {
	if rl.lastGC.IsZero() {
		rl.lastGC = now
		return
	}
	if now.Sub(rl.lastGC) < rl.gcInterval {
		return
	}
	rl.lastGC = now
	for key, b := range rl.buckets {
		refilled := b.tokens
		if elapsed := now.Sub(b.last); elapsed > 0 {
			refilled = math.Min(rl.burst, b.tokens+elapsed.Seconds()*rl.rate)
		}
		if refilled >= rl.burst {
			delete(rl.buckets, key)
		}
	}
}
