package hub_test

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/hub"
)

// LIVE-2: the Phase-1 liveness tracker. Every threshold crossing below is made
// by MOVING an injected clock, never by sleeping.

const liveBus = "bus_live2"

var (
	liveA = liveBus + ".alice-01"
	liveB = liveBus + ".bob-01"
)

// liveClock is a settable clock. It starts at a fixed non-zero instant.
type liveClock struct {
	mu sync.Mutex
	t  time.Time
}

func newLiveClock() *liveClock {
	return &liveClock{t: time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)}
}

func (c *liveClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *liveClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newLive(t *testing.T, n time.Duration, clk *liveClock) *hub.Liveness {
	t.Helper()
	l, err := hub.NewLiveness(n, clk.now)
	if err != nil {
		t.Fatalf("NewLiveness(%s) = %v", n, err)
	}
	return l
}

func wantState(t *testing.T, l *hub.Liveness, id string, want hub.LivenessState, step string) hub.LivenessEntry {
	t.Helper()
	got := l.State(id)
	if got.State != want {
		t.Fatalf("%s: State(%s) = %q (age %s, in flight %d), want %q", step, id, got.State, got.Age, got.InFlight, want)
	}
	return got
}

// mutableRoster is a RosterSource an agent can be removed from, which is what
// leave and revocation do to the real roster.
type mutableRoster struct {
	mu     sync.Mutex
	agents map[string]hub.Agent
}

func newMutableRoster(ids ...string) *mutableRoster {
	r := &mutableRoster{agents: make(map[string]hub.Agent)}
	for _, id := range ids {
		r.agents[id] = hub.Agent{AgentID: id, Name: id, EnrolledAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)}
	}
	return r
}

func (r *mutableRoster) Lookup(id string) (hub.Agent, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.agents[id]
	return a, ok
}

func (r *mutableRoster) List() []hub.Agent {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]hub.Agent, 0, len(r.agents))
	for _, a := range r.agents {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out
}

func (r *mutableRoster) remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.agents, id)
}

func openLiveHub(t *testing.T, roster hub.RosterSource, clk *liveClock, n time.Duration) *hub.Hub {
	t.Helper()
	h, err := hub.Open(hub.Options{BusID: liveBus, Roster: roster, Now: clk.now, LivenessThreshold: n})
	if err != nil {
		t.Fatalf("hub.Open: %v", err)
	}
	return h
}

// TestLivenessStateMachine walks every transition of the ruled state machine:
// unknown -> alive -> (in flight overrides age) -> alive after End -> stale at
// N -> alive again -> removed (terminal); plus restart -> unknown, the version
// counter, and roster-driven removal through the hub.
func TestLivenessStateMachine(t *testing.T) {
	const n = 90 * time.Second

	t.Run("transitions and version", func(t *testing.T) {
		clk := newLiveClock()
		l := newLive(t, n, clk)

		wantState(t, l, liveA, hub.LivenessUnknown, "never observed")
		if v := l.Version(); v != 0 {
			t.Fatalf("version before any observation = %d, want 0", v)
		}

		l.Begin(liveA)
		e := wantState(t, l, liveA, hub.LivenessAlive, "request in flight")
		if e.InFlight != 1 || l.Version() != 1 || e.Changed != 1 {
			t.Fatalf("after first Begin: in flight %d, version %d, changed %d; want 1,1,1", e.InFlight, l.Version(), e.Changed)
		}

		// A parked long-poll: in flight for far longer than N. Still alive,
		// and a sweep must not publish stale for it.
		clk.advance(10 * n)
		e = wantState(t, l, liveA, hub.LivenessAlive, "in flight for 10N")
		if e.Age != 10*n {
			t.Fatalf("age while parked = %s, want %s (measured from the request's start)", e.Age, 10*n)
		}
		if changed := l.Sweep(); changed != 0 {
			t.Fatalf("Sweep while in flight changed %d entries, want 0", changed)
		}

		// The finish counts as an observation: age resets to 0.
		l.End(liveA)
		e = wantState(t, l, liveA, hub.LivenessAlive, "just finished")
		if e.InFlight != 0 || e.Age != 0 {
			t.Fatalf("after End: in flight %d, age %s; want 0, 0", e.InFlight, e.Age)
		}

		clk.advance(n - time.Nanosecond)
		wantState(t, l, liveA, hub.LivenessAlive, "N-1ns after the last request")
		clk.advance(time.Nanosecond)
		wantState(t, l, liveA, hub.LivenessStale, "exactly N after the last request")

		// The read is exact; the published state (and version) catches up on
		// the sweep.
		if v := l.Version(); v != 1 {
			t.Fatalf("version before sweep = %d, want 1", v)
		}
		if changed := l.Sweep(); changed != 1 {
			t.Fatalf("Sweep changed %d entries, want 1 (alive->stale)", changed)
		}
		if changed := l.Sweep(); changed != 0 {
			t.Fatalf("second Sweep changed %d entries, want 0", changed)
		}
		if e := l.State(liveA); l.Version() != 2 || e.Changed != 2 {
			t.Fatalf("after sweep: version %d, changed %d; want 2, 2", l.Version(), e.Changed)
		}

		// stale -> alive on a point observation (session-complete shape).
		l.Observe(liveA)
		e = wantState(t, l, liveA, hub.LivenessAlive, "observed again")
		if l.Version() != 3 || e.Changed != 3 || e.InFlight != 0 {
			t.Fatalf("after Observe: version %d, changed %d, in flight %d; want 3, 3, 0", l.Version(), e.Changed, e.InFlight)
		}

		// An observation while already alive changes nothing published.
		l.Begin(liveA)
		if l.Version() != 3 {
			t.Fatalf("Begin while alive bumped the version to %d, want 3", l.Version())
		}

		// removed is terminal, even with a request in flight and even if that
		// request ends or a new one begins afterwards.
		l.Remove(liveA)
		wantState(t, l, liveA, hub.LivenessRemoved, "removed")
		if l.Version() != 4 {
			t.Fatalf("Remove: version %d, want 4", l.Version())
		}
		l.End(liveA)
		l.Begin(liveA)
		l.Observe(liveA)
		l.Remove(liveA)
		clk.advance(2 * n)
		l.Sweep()
		e = wantState(t, l, liveA, hub.LivenessRemoved, "activity after removal")
		if e.InFlight != 0 || l.Version() != 4 {
			t.Fatalf("after post-removal activity: in flight %d, version %d; want 0, 4", e.InFlight, l.Version())
		}

		// Removing an id never seen leaves a tombstone, so a request that
		// authenticated just before the removal cannot make it alive.
		l.Remove(liveB)
		l.Begin(liveB)
		wantState(t, l, liveB, hub.LivenessRemoved, "Begin after removing an unseen id")

		snap := l.Snapshot()
		if len(snap.Entries) != 2 || snap.Entries[0].AgentID != liveA || snap.Entries[1].AgentID != liveB {
			t.Fatalf("Snapshot entries = %+v, want %s then %s", snap.Entries, liveA, liveB)
		}
		if snap.Version != l.Version() || snap.BootID != l.BootID() {
			t.Fatalf("Snapshot version/boot = %d/%q, want %d/%q", snap.Version, snap.BootID, l.Version(), l.BootID())
		}
	})

	t.Run("restart makes every agent unknown", func(t *testing.T) {
		clk := newLiveClock()
		roster := newMutableRoster(liveA)
		before := openLiveHub(t, roster, clk, n)
		before.Liveness().Begin(liveA)
		before.Liveness().End(liveA)
		wantState(t, before.Liveness(), liveA, hub.LivenessAlive, "before restart")

		// A second Open stands in for the restarted process: nothing about
		// liveness is persisted, so nothing is recovered.
		after := openLiveHub(t, roster, clk, n)
		wantState(t, after.Liveness(), liveA, hub.LivenessUnknown, "after restart")
		if after.Liveness().Version() != 0 {
			t.Fatalf("version after restart = %d, want 0", after.Liveness().Version())
		}
		b1, b2 := before.Liveness().BootID(), after.Liveness().BootID()
		if len(b1) != 32 || len(b2) != 32 || b1 == b2 {
			t.Fatalf("boot ids %q and %q: want two different 32-hex-char values", b1, b2)
		}
	})

	t.Run("leaving the roster is removed, and the hub snapshot is the roster", func(t *testing.T) {
		clk := newLiveClock()
		roster := newMutableRoster(liveA, liveB)
		h := openLiveHub(t, roster, clk, n)
		lv := h.Liveness()

		const foreign = "bus_other.carol-01"
		lv.Begin(liveA)
		lv.Begin(foreign) // not on this roster

		snap := h.LivenessSnapshot()
		if len(snap.Entries) != 2 {
			t.Fatalf("hub snapshot = %+v, want exactly the 2 roster agents", snap.Entries)
		}
		if snap.Entries[0].AgentID != liveA || snap.Entries[0].State != hub.LivenessAlive ||
			snap.Entries[1].AgentID != liveB || snap.Entries[1].State != hub.LivenessUnknown {
			t.Fatalf("hub snapshot = %+v, want %s alive and %s unknown", snap.Entries, liveA, liveB)
		}

		roster.remove(liveA)
		h.SweepLiveness()
		wantState(t, lv, liveA, hub.LivenessRemoved, "after leaving the roster")
		wantState(t, lv, foreign, hub.LivenessRemoved, "an id never on the roster")
		// The in-flight request then finishing must not revive it.
		lv.End(liveA)
		wantState(t, lv, liveA, hub.LivenessRemoved, "End after removal")

		snap = h.LivenessSnapshot()
		if len(snap.Entries) != 1 || snap.Entries[0].AgentID != liveB {
			t.Fatalf("hub snapshot after leave = %+v, want only %s", snap.Entries, liveB)
		}
	})

	t.Run("RunLiveness stops on context cancel", func(t *testing.T) {
		h := openLiveHub(t, newMutableRoster(), newLiveClock(), n)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { h.RunLiveness(ctx); close(done) }()
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("RunLiveness did not return after its context was cancelled")
		}
	})

	t.Run("nil tracker is inert", func(t *testing.T) {
		var l *hub.Liveness
		l.Begin(liveA)
		l.End(liveA)
		l.Observe(liveA)
		l.Remove(liveA)
		l.Sweep()
		if s := l.State(liveA).State; s != hub.LivenessUnknown {
			t.Fatalf("nil tracker State = %q, want unknown", s)
		}
		var h *hub.Hub
		if h.Liveness() != nil {
			t.Fatal("nil hub returned a non-nil tracker")
		}
	})
}

// TestLivenessStrictThresholdAndMonotonicClock pins the boundary (alive iff
// age < N, strictly), the allowed range of N, the floored age, and that the
// tracker's notion of the last observation never moves backwards.
func TestLivenessStrictThresholdAndMonotonicClock(t *testing.T) {
	t.Run("strict boundary at every N", func(t *testing.T) {
		for _, n := range []time.Duration{hub.MinLivenessThreshold, hub.DefaultLivenessThreshold, hub.MaxLivenessThreshold} {
			n := n
			t.Run(n.String(), func(t *testing.T) {
				for _, c := range []struct {
					age  time.Duration
					want hub.LivenessState
				}{
					{0, hub.LivenessAlive},
					{n - time.Nanosecond, hub.LivenessAlive},
					{n, hub.LivenessStale},
					{n + time.Nanosecond, hub.LivenessStale},
				} {
					clk := newLiveClock()
					l := newLive(t, n, clk)
					l.Observe(liveA)
					clk.advance(c.age)
					e := wantState(t, l, liveA, c.want, fmt.Sprintf("age %s with N %s", c.age, n))
					if e.Age != c.age {
						t.Fatalf("age = %s, want %s", e.Age, c.age)
					}
				}
			})
		}
	})

	t.Run("allowed range of N", func(t *testing.T) {
		for _, c := range []struct {
			n  time.Duration
			ok bool
		}{
			{hub.MinLivenessThreshold - time.Nanosecond, false},
			{hub.MinLivenessThreshold, true},
			{hub.DefaultLivenessThreshold, true},
			{hub.MaxLivenessThreshold, true},
			{hub.MaxLivenessThreshold + time.Nanosecond, false},
			{-time.Second, false},
		} {
			if err := hub.ValidateLivenessThreshold(c.n); (err == nil) != c.ok {
				t.Fatalf("ValidateLivenessThreshold(%s) = %v, want ok=%v", c.n, err, c.ok)
			}
			_, err := hub.Open(hub.Options{BusID: liveBus, Roster: newMutableRoster(), LivenessThreshold: c.n})
			if (err == nil) != c.ok {
				t.Fatalf("hub.Open with LivenessThreshold %s = %v, want ok=%v (refuse, never clamp)", c.n, err, c.ok)
			}
		}
		if hub.DefaultLivenessThreshold != 90*time.Second || hub.MinLivenessThreshold != 10*time.Second {
			t.Fatalf("default/min = %s/%s, want 90s/10s (LIVE-1 RULING_THRESHOLD)", hub.DefaultLivenessThreshold, hub.MinLivenessThreshold)
		}
		if hub.MaxLivenessThreshold != auth.SessionLifetime {
			t.Fatalf("MaxLivenessThreshold = %s, want auth.SessionLifetime %s", hub.MaxLivenessThreshold, auth.SessionLifetime)
		}
		l, err := hub.NewLiveness(0, nil)
		if err != nil || l.Threshold() != hub.DefaultLivenessThreshold {
			t.Fatalf("NewLiveness(0) = threshold %s, err %v; want the default", l.Threshold(), err)
		}
	})

	t.Run("age is floored to whole seconds", func(t *testing.T) {
		clk := newLiveClock()
		l := newLive(t, hub.DefaultLivenessThreshold, clk)
		l.Observe(liveA)
		clk.advance(1999 * time.Millisecond)
		if s := l.State(liveA).AgeSeconds(); s != 1 {
			t.Fatalf("AgeSeconds at 1.999s = %d, want 1", s)
		}
	})

	t.Run("a backwards clock never rewinds the last observation", func(t *testing.T) {
		clk := newLiveClock()
		n := hub.MinLivenessThreshold
		l := newLive(t, n, clk)
		l.Observe(liveA)
		clk.advance(-time.Hour)
		e := wantState(t, l, liveA, hub.LivenessAlive, "clock behind the observation")
		if e.Age != 0 {
			t.Fatalf("age with the clock behind = %s, want 0 (never negative)", e.Age)
		}
		// An observation stamped an hour earlier must not move last backwards.
		// Measured from the ORIGINAL observation, N-1ns later is still alive; had
		// last been rewound by the hour, the age would be 1h+N-1ns and stale.
		l.Observe(liveA)
		clk.advance(time.Hour + n - time.Nanosecond)
		wantState(t, l, liveA, hub.LivenessAlive, "N-1ns after the latest (not the rewound) observation")
		clk.advance(time.Nanosecond)
		wantState(t, l, liveA, hub.LivenessStale, "N after the latest observation")
	})

	t.Run("real monotonic readings are used", func(t *testing.T) {
		// time.Now carries a monotonic reading; Round(0) strips it. Both the
		// tracker's default clock and the times it compares come from time.Now,
		// so an age is a monotonic difference. This pins that the default clock
		// is time.Now (with a monotonic reading), not a wall-only source.
		l, err := hub.NewLiveness(hub.MinLivenessThreshold, nil)
		if err != nil {
			t.Fatal(err)
		}
		l.Observe(liveA)
		e := l.State(liveA)
		if e.State != hub.LivenessAlive || e.Age < 0 || e.Age >= hub.MinLivenessThreshold {
			t.Fatalf("immediately after Observe on the real clock: %+v, want alive with a small non-negative age", e)
		}
	})
}

// TestLivenessConcurrent drives every method from many goroutines under -race
// and checks the in-flight count balances.
func TestLivenessConcurrent(t *testing.T) {
	clk := newLiveClock()
	roster := newMutableRoster(liveA, liveB)
	h := openLiveHub(t, roster, clk, hub.MinLivenessThreshold)
	l := h.Liveness()

	const workers, iters = 16, 500
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		w := w
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := liveA
			if w%2 == 1 {
				id = liveB
			}
			for i := 0; i < iters; i++ {
				l.Begin(id)
				_ = l.State(id)
				if i%50 == 0 {
					clk.advance(time.Second)
					h.SweepLiveness()
					_ = h.LivenessSnapshot()
					_ = l.Snapshot()
				}
				l.Observe(id)
				l.End(id)
			}
		}()
	}
	wg.Wait()

	// Other workers keep advancing the shared clock after an id's last
	// observation, so by now an id may legitimately have aged past N. What is
	// invariant: nothing is left in flight, and both ids were observed and are
	// still on the roster, so neither is unknown or removed.
	for _, id := range []string{liveA, liveB} {
		e := l.State(id)
		if e.InFlight != 0 || (e.State != hub.LivenessAlive && e.State != hub.LivenessStale) {
			t.Fatalf("after balanced Begin/End: %+v, want 0 in flight and alive or stale", e)
		}
	}
	// With the clock now still, one more observation per id makes the final
	// state deterministic.
	for _, id := range []string{liveA, liveB} {
		l.Observe(id)
		if e := l.State(id); e.InFlight != 0 || e.State != hub.LivenessAlive {
			t.Fatalf("after a final Observe: %+v, want alive with 0 in flight", e)
		}
	}
}

// BenchmarkLivenessBeginEnd measures the observation hook's per-request cost
// (one Begin + one End for an agent already seen). Compare with an fsync on any
// write path, which is milliseconds.
func BenchmarkLivenessBeginEnd(b *testing.B) {
	l, err := hub.NewLiveness(0, nil)
	if err != nil {
		b.Fatal(err)
	}
	l.Begin(liveA)
	l.End(liveA)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			l.Begin(liveA)
			l.End(liveA)
		}
	})
}

// TestLivenessFirstObserved: FirstObserved is the version of an entry's first
// publication and never moves after it (LIVE-6-FU-REMOVED-SCOPE). Later
// transitions (alive->stale->alive, removal) change Changed, never First.
func TestLivenessFirstObserved(t *testing.T) {
	clk := newLiveClock()
	l := newLive(t, hub.MinLivenessThreshold, clk)

	if v, ok := l.FirstObserved(liveA); ok || v != 0 {
		t.Fatalf("FirstObserved(never observed) = %d, %v; want 0, false", v, ok)
	}

	l.Observe(liveA)
	first, ok := l.FirstObserved(liveA)
	if !ok || first != l.Version() || first == 0 {
		t.Fatalf("FirstObserved after the first Observe = %d, %v; want %d, true", first, ok, l.Version())
	}

	clk.advance(hub.MinLivenessThreshold)
	if n := l.Sweep(); n != 1 {
		t.Fatalf("Sweep = %d, want 1 (alive->stale)", n)
	}
	l.Observe(liveA) // stale->alive
	l.Remove(liveA)  // alive->removed
	if got := l.State(liveA).Changed; got <= first {
		t.Fatalf("Changed = %d after three more transitions, want > %d", got, first)
	}
	if v, _ := l.FirstObserved(liveA); v != first {
		t.Fatalf("FirstObserved moved from %d to %d after later transitions", first, v)
	}

	// An id removed before it was ever observed: its first publication is the
	// tombstone.
	l.Remove(liveB)
	if v, ok := l.FirstObserved(liveB); !ok || v != l.Version() {
		t.Fatalf("FirstObserved(tombstone only) = %d, %v; want %d, true", v, ok, l.Version())
	}

	var nilL *hub.Liveness
	if v, ok := nilL.FirstObserved(liveA); ok || v != 0 {
		t.Fatalf("nil tracker FirstObserved = %d, %v; want 0, false", v, ok)
	}
}
