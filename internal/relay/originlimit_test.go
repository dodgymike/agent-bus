package relay

import (
	"testing"
	"time"
)

// RELAY-22 / 48223968: the per-ORIGIN-AGENT token bucket that is the
// multi-principal abuse-control primitive. These tests pin the bucket mechanics
// in isolation; TestMultiPrincipalAbusePrimitiveEnforced pins the behaviour once
// it is wired into Acceptor.Accept and the HTTP handler.

func TestOriginRateLimitEnabled(t *testing.T) {
	cases := []struct {
		name string
		cfg  OriginRateLimit
		want bool
	}{
		{"zero value is disabled", OriginRateLimit{}, false},
		{"burst without rate is disabled", OriginRateLimit{Burst: 10}, false},
		{"rate without burst is disabled", OriginRateLimit{PerSecond: 10}, false},
		{"negative burst is disabled", OriginRateLimit{PerSecond: 10, Burst: -1}, false},
		{"both positive is enabled", OriginRateLimit{PerSecond: 10, Burst: 10}, true},
	}
	for _, tc := range cases {
		if got := tc.cfg.enabled(); got != tc.want {
			t.Errorf("%s: enabled() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestOriginRateLimiterBucketIsPerKey is the property the whole primitive rests
// on: two DIFFERENT origin-agents have INDEPENDENT buckets, so exhausting one
// never throttles the other. That is what isolates a single abusive origin-agent
// from its bus-mates behind the same peer (invariant 10).
func TestOriginRateLimiterBucketIsPerKey(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	rl := newOriginRateLimiter(OriginRateLimit{PerSecond: 1, Burst: 2})

	const abuser = "bus-peer.beta-1"
	const busmate = "bus-peer.gamma-1"

	// Drain the abuser's bucket: burst=2 admits two, the third is refused.
	if ok, _ := rl.allow(abuser, now); !ok {
		t.Fatal("abuser message 1 should be admitted from a full bucket")
	}
	if ok, _ := rl.allow(abuser, now); !ok {
		t.Fatal("abuser message 2 should be admitted from a full bucket")
	}
	ok, wait := rl.allow(abuser, now)
	if ok {
		t.Fatal("abuser message 3 should be REFUSED: the bucket is empty")
	}
	if wait <= 0 {
		t.Fatalf("a refusal must report a positive wait, got %v", wait)
	}

	// The bus-mate, keyed separately, is untouched: its own bucket is full.
	if ok, _ := rl.allow(busmate, now); !ok {
		t.Fatal("bus-mate must be admitted: its bucket is independent of the abuser's")
	}
	if ok, _ := rl.allow(busmate, now); !ok {
		t.Fatal("bus-mate message 2 must be admitted from its own full bucket")
	}
}

// TestOriginRateLimiterRefills proves a throttled origin-agent recovers as time
// passes, so 429 is a "not now" rather than a permanent verdict.
func TestOriginRateLimiterRefills(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	rl := newOriginRateLimiter(OriginRateLimit{PerSecond: 4, Burst: 1})
	const key = "bus-peer.beta-1"

	if ok, _ := rl.allow(key, now); !ok {
		t.Fatal("first message should be admitted from a full bucket")
	}
	if ok, _ := rl.allow(key, now); ok {
		t.Fatal("second immediate message should be refused: burst is 1")
	}
	// 4 tokens/s means a whole token is back in 250ms.
	if ok, _ := rl.allow(key, now.Add(260*time.Millisecond)); !ok {
		t.Fatal("after a refill interval the origin-agent must be admitted again")
	}
}

// TestOriginRateLimiterGCDropsFullBuckets pins the memory bound: an origin-agent
// whose bucket has refilled to capacity is dropped on the next sweep, so a peer
// asserting many transient sender labels cannot grow the map without bound.
func TestOriginRateLimiterGCDropsFullBuckets(t *testing.T) {
	now := time.Unix(3_000_000, 0)
	rl := newOriginRateLimiter(OriginRateLimit{PerSecond: 1000, Burst: 1})
	rl.gcInterval = time.Second

	// Seed the first sweep timestamp.
	rl.allow("bus-peer.a-1", now)
	// A second key one full bucket-refill later; the first key has long since
	// refilled to capacity by the time the sweep runs.
	later := now.Add(2 * time.Second)
	rl.allow("bus-peer.b-1", later)

	rl.mu.Lock()
	n := len(rl.buckets)
	rl.mu.Unlock()
	// The first key was fully refilled and swept; only the just-charged second
	// key survives.
	if n != 1 {
		t.Fatalf("after GC the map should hold only the still-active bucket, got %d entries", n)
	}
}

// TestOriginRateLimiterBackwardsClockMakesNoTokens guards the refill arithmetic:
// a clock that goes backwards must not manufacture tokens.
func TestOriginRateLimiterBackwardsClockMakesNoTokens(t *testing.T) {
	now := time.Unix(4_000_000, 0)
	rl := newOriginRateLimiter(OriginRateLimit{PerSecond: 100, Burst: 1})
	const key = "bus-peer.beta-1"

	if ok, _ := rl.allow(key, now); !ok {
		t.Fatal("first message should be admitted")
	}
	// Time jumps backwards: still refused, no tokens conjured.
	if ok, _ := rl.allow(key, now.Add(-time.Hour)); ok {
		t.Fatal("a backwards clock must not refill the bucket")
	}
}
