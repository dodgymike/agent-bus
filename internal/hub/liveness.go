package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"
	"time"
)

// Liveness: the Phase-1 observation tracker (LIVE-2, ruled by LIVE-1 on
// 2026-10-02; DECISIONS.md "LIVE-1: liveness from authenticated activity, in
// memory, single bus first", docs/live/LIVE-1-DECISION.md).
//
// # What it records
//
// One entry per fully-qualified agent id (invariant 2): how many authenticated
// requests from that agent are in progress, and when the last one started or
// finished. The auth middleware calls Begin after a request has passed the
// session-token check AND the invariant-11 certificate cross-check, and End when
// the handler returns. A request that fails authentication records nothing, so
// an unauthenticated caller cannot move any agent's state.
//
// # The state rule, computed at READ time
//
//	unknown  never observed by this process
//	alive    in-flight > 0, OR now - last < threshold (STRICT: at exactly the
//	         threshold the agent is NOT alive; the same boundary rule as
//	         auth.Service.Authenticate's !now.Before(deadline))
//	stale    observed earlier in this process lifetime, nothing in flight,
//	         now - last >= threshold
//	removed  terminal; the agent left or was revoked. A removed entry is never
//	         revived: a request that authenticated just before the removal and
//	         calls Begin afterwards is ignored.
//
// A parked long-poll (/v1/wait) is in flight for its whole duration, so an agent
// holding one is alive however long the poll lasts.
//
// # NOTHING HERE IS DURABLE, AND NOTHING HERE MAY FEED ANYTHING DURABLE
//
// Liveness is DERIVED from activity the bus already authenticates for other
// reasons (invariant 3). It is not accepted data, nothing is acknowledged on the
// strength of it, and it has no disk copy: no WAL record kind, no file. That is
// why invariants 4 and 5 do not apply to it (DECISIONS.md, LIVE-1, Q3). After a
// restart every agent is unknown until it authenticates again. Do not write a
// liveness value into the WAL, the audit log, an ack row or any other durable
// structure, and do not use it to decide whether to accept a durable write:
// either would make an in-memory, clock-derived value part of the recovered
// state, which this ruling forbids without a new dated decision.
//
// # Clock
//
// Every time comes from the injected now, which defaults to time.Now. time.Now
// carries Go's monotonic reading and Time.Sub uses it, so a wall-clock step does
// not move an age. No wall-clock timestamp leaves this type: an entry carries an
// Age (a duration), never a time.
//
// # Version and boot id
//
// version is a per-process counter, incremented each time an entry's PUBLISHED
// state changes (Begin/Observe moving it to alive, Sweep moving it to stale,
// Remove). boot_id is 16 bytes from crypto/rand chosen at construction. The pair
// (boot_id, version) is the cursor the LIVE-6 watch will hand out; the version
// restarts at 0 on each boot but the pair never repeats, so no cursor value is
// reused (invariant 1 is not narrowed: neither value identifies a durable
// object). boot_id is an identifier, not a cryptographic construction
// (invariant 9 is not engaged).
//
// The read (State, Snapshot) is always exact against the clock. The published
// state, and so the version, lags a time-driven alive->stale transition until the
// next Sweep; Hub.RunLiveness sweeps every LivenessSweepInterval, which bounds
// how late a watcher hears about it. Two transitions between sweeps may be
// coalesced into one: that is the ruled guarantee (latest state, not an event
// log), not a defect.
//
// # Hot path
//
// Begin and End take one mutex for one map lookup and a few field writes. They
// do no I/O, never block on anything but that mutex, and allocate only the first
// time an agent is seen. Nothing is called while the mutex is held.

// LivenessState is one agent's derived liveness.
type LivenessState string

// The four states. See the type comment above for the rule.
const (
	LivenessUnknown LivenessState = "unknown"
	LivenessAlive   LivenessState = "alive"
	LivenessStale   LivenessState = "stale"
	LivenessRemoved LivenessState = "removed"
)

// Threshold bounds (LIVE-1 RULING_THRESHOLD).
const (
	// DefaultLivenessThreshold is N when the operator does not set one.
	DefaultLivenessThreshold = 90 * time.Second
	// MinLivenessThreshold keeps N well above the sweep resolution and timer
	// jitter.
	MinLivenessThreshold = 10 * time.Second
	// MaxLivenessThreshold is auth.SessionLifetime (one hour): an agent silent
	// for longer holds no valid session and cannot act, so a longer N would
	// report alive for an agent that cannot do anything. It is a literal here
	// rather than an import because internal/hub does not depend on
	// internal/auth; a test pins the two equal.
	MaxLivenessThreshold = time.Hour

	// LivenessSweepInterval is how often Hub.RunLiveness republishes
	// time-driven transitions.
	LivenessSweepInterval = time.Second
)

// ValidateLivenessThreshold reports whether d is an allowed threshold. The
// server refuses to start on an error; it never clamps.
func ValidateLivenessThreshold(d time.Duration) error {
	if d < MinLivenessThreshold || d > MaxLivenessThreshold {
		return fmt.Errorf("liveness threshold %s is outside the allowed range %s to %s", d, MinLivenessThreshold, MaxLivenessThreshold)
	}
	return nil
}

// LivenessEntry is one agent's state at the moment of a read.
type LivenessEntry struct {
	// AgentID is the fully-qualified agent id (invariant 2).
	AgentID string
	// State is computed from the clock at the read.
	State LivenessState
	// Age is the time since the last request from this agent started or
	// finished. It is meaningful only for alive and stale; zero otherwise.
	Age time.Duration
	// InFlight is the number of authenticated requests from this agent in
	// progress at the read.
	InFlight int
	// Changed is the version at which this entry's published state last
	// changed; zero for an agent never observed.
	Changed uint64
}

// AgeSeconds is Age in whole seconds, floored (RULING_CLOCK).
func (e LivenessEntry) AgeSeconds() int64 {
	return int64(e.Age / time.Second)
}

// LivenessSnapshot is a consistent read of the tracker: every entry and the
// version were read under one lock acquisition.
type LivenessSnapshot struct {
	BootID  string
	Version uint64
	Entries []LivenessEntry
}

type livenessEntry struct {
	inFlight  int
	last      time.Time
	removed   bool
	published LivenessState
	changed   uint64
	// first is the version of this entry's FIRST publication: the tracker's
	// first observation of the agent (or its tombstone, for an id removed
	// before it was ever observed). Set once, never changed. It is read only by
	// FirstObserved; nothing in the state rule uses it.
	first uint64
}

// Liveness is the in-memory tracker. It is safe for concurrent use. All methods
// are no-ops (or return unknown/empty) on a nil *Liveness, so a Server or test
// that wires no hub needs no special case.
type Liveness struct {
	threshold time.Duration
	now       func() time.Time
	bootID    string

	mu      sync.Mutex
	version uint64
	agents  map[string]*livenessEntry

	// watchers and watchersByAgent are the parked liveness long polls (LIVE-6,
	// liveness_wait.go). They are guarded by mu, like version, so a watcher
	// registered under mu is guaranteed to be signalled by any publish that
	// follows. Both maps are allocated on first use.
	watchers        map[*LivenessWatcher]struct{}
	watchersByAgent map[string]int
}

// NewLiveness builds a tracker. threshold 0 means DefaultLivenessThreshold; any
// other value outside [MinLivenessThreshold, MaxLivenessThreshold] is an error.
// now nil means time.Now. A crypto/rand failure is an error, never a fallback.
func NewLiveness(threshold time.Duration, now func() time.Time) (*Liveness, error) {
	if threshold == 0 {
		threshold = DefaultLivenessThreshold
	}
	if err := ValidateLivenessThreshold(threshold); err != nil {
		return nil, err
	}
	if now == nil {
		now = time.Now
	}
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return nil, fmt.Errorf("liveness: reading the boot id from crypto/rand: %w", err)
	}
	return &Liveness{
		threshold: threshold,
		now:       now,
		bootID:    hex.EncodeToString(b[:]),
		agents:    make(map[string]*livenessEntry),
	}, nil
}

// Threshold returns N.
func (l *Liveness) Threshold() time.Duration {
	if l == nil {
		return 0
	}
	return l.threshold
}

// BootID returns this process's boot id, 32 lowercase hex characters.
func (l *Liveness) BootID() string {
	if l == nil {
		return ""
	}
	return l.bootID
}

// Version returns the current version counter.
func (l *Liveness) Version() uint64 {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.version
}

// Begin records the start of an authenticated request from agentID. Every Begin
// must be paired with exactly one End for the same id.
func (l *Liveness) Begin(agentID string) {
	if l == nil {
		return
	}
	now := l.now()
	l.mu.Lock()
	e := l.touchLocked(agentID, now)
	if e != nil {
		e.inFlight++
	}
	l.mu.Unlock()
}

// End records the end of a request that Begin recorded. The finish time counts
// as an observation, so the agent stays alive for the threshold after its last
// request ends.
func (l *Liveness) End(agentID string) {
	if l == nil {
		return
	}
	now := l.now()
	l.mu.Lock()
	e := l.agents[agentID]
	if e != nil && !e.removed {
		if e.inFlight > 0 {
			e.inFlight--
		}
		if now.After(e.last) {
			e.last = now
		}
	}
	l.mu.Unlock()
}

// Observe records a point observation with nothing left in flight, e.g. a
// successful session-complete.
func (l *Liveness) Observe(agentID string) {
	if l == nil {
		return
	}
	now := l.now()
	l.mu.Lock()
	l.touchLocked(agentID, now)
	l.mu.Unlock()
}

// touchLocked records an observation at now and publishes alive if that is a
// change. It returns nil for a removed agent. l.mu must be held.
func (l *Liveness) touchLocked(agentID string, now time.Time) *livenessEntry {
	e := l.agents[agentID]
	if e == nil {
		e = &livenessEntry{published: LivenessUnknown}
		l.agents[agentID] = e
	}
	if e.removed {
		return nil
	}
	// Max, not assignment: two concurrent requests can read the clock in one
	// order and take the lock in the other, and last must never move backwards.
	if now.After(e.last) {
		e.last = now
	}
	if e.published != LivenessAlive {
		l.publishLocked(e, LivenessAlive)
	}
	return e
}

func (l *Liveness) publishLocked(e *livenessEntry, s LivenessState) {
	l.version++
	e.published = s
	e.changed = l.version
	if e.first == 0 {
		e.first = l.version
	}
	l.signalWatchersLocked()
}

// FirstObserved returns the version at which the tracker first published an
// entry for agentID in this process, and false if it never has. The value never
// changes once set. Every authenticated request records its principal (Begin)
// before the handler runs, so for an authenticated caller it is at or below the
// version of every cursor the caller has been handed in this process; GET
// /v1/liveness/wait uses that to answer an older cursor with a reset
// (LIVE-6-FU-REMOVED-SCOPE). Versions are per-process: compare it only with a
// cursor whose boot id is this tracker's.
func (l *Liveness) FirstObserved(agentID string) (uint64, bool) {
	if l == nil {
		return 0, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.agents[agentID]
	if e == nil || e.first == 0 {
		return 0, false
	}
	return e.first, true
}

// Remove marks agentID removed (left or revoked). It is terminal: later Begin,
// End and Observe calls for the id are ignored. Ids are never reused
// (invariant 1), so a tombstone can never shadow a different agent. Removing an
// id never observed still records the tombstone, so a request that authenticated
// before the removal cannot create a live entry afterwards.
func (l *Liveness) Remove(agentID string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	e := l.agents[agentID]
	if e == nil {
		e = &livenessEntry{published: LivenessUnknown}
		l.agents[agentID] = e
	}
	if !e.removed {
		e.removed = true
		e.inFlight = 0
		l.publishLocked(e, LivenessRemoved)
	}
	l.mu.Unlock()
}

// stateLocked computes an entry's state at now. l.mu must be held.
func (l *Liveness) stateLocked(e *livenessEntry, now time.Time) (LivenessState, time.Duration) {
	switch {
	case e.removed:
		return LivenessRemoved, 0
	case e.last.IsZero() && e.inFlight == 0:
		return LivenessUnknown, 0
	}
	age := now.Sub(e.last)
	if age < 0 {
		age = 0
	}
	if e.inFlight > 0 || age < l.threshold {
		return LivenessAlive, age
	}
	return LivenessStale, age
}

func (l *Liveness) entryLocked(agentID string, now time.Time) LivenessEntry {
	e := l.agents[agentID]
	if e == nil {
		return LivenessEntry{AgentID: agentID, State: LivenessUnknown}
	}
	s, age := l.stateLocked(e, now)
	return LivenessEntry{AgentID: agentID, State: s, Age: age, InFlight: e.inFlight, Changed: e.changed}
}

// State returns agentID's state now. An id never observed is unknown.
func (l *Liveness) State(agentID string) LivenessEntry {
	if l == nil {
		return LivenessEntry{AgentID: agentID, State: LivenessUnknown}
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.entryLocked(agentID, now)
}

// Snapshot returns every tracked entry, removed ones included, sorted by agent
// id. It does not filter by roster; Hub.LivenessSnapshot does.
func (l *Liveness) Snapshot() LivenessSnapshot {
	if l == nil {
		return LivenessSnapshot{}
	}
	now := l.now()
	l.mu.Lock()
	out := LivenessSnapshot{BootID: l.bootID, Version: l.version, Entries: make([]LivenessEntry, 0, len(l.agents))}
	for id := range l.agents {
		out.Entries = append(out.Entries, l.entryLocked(id, now))
	}
	l.mu.Unlock()
	sort.Slice(out.Entries, func(i, j int) bool { return out.Entries[i].AgentID < out.Entries[j].AgentID })
	return out
}

// SnapshotFor returns one entry per id in ids, in the given order: unknown for
// an id never observed. Entries and version are read under one lock.
func (l *Liveness) SnapshotFor(ids []string) LivenessSnapshot {
	out := LivenessSnapshot{Entries: make([]LivenessEntry, 0, len(ids))}
	if l == nil {
		for _, id := range ids {
			out.Entries = append(out.Entries, LivenessEntry{AgentID: id, State: LivenessUnknown})
		}
		return out
	}
	now := l.now()
	l.mu.Lock()
	out.BootID, out.Version = l.bootID, l.version
	for _, id := range ids {
		out.Entries = append(out.Entries, l.entryLocked(id, now))
	}
	l.mu.Unlock()
	return out
}

// Sweep republishes every entry whose computed state differs from its published
// one (in practice alive->stale, which no request triggers), bumping the version
// once per changed entry. It reports how many entries changed.
func (l *Liveness) Sweep() int {
	if l == nil {
		return 0
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.agents {
		if e.removed {
			continue
		}
		if s, _ := l.stateLocked(e, now); s != e.published {
			l.publishLocked(e, s)
			n++
		}
	}
	return n
}

// trackedIDs returns the ids of every non-removed entry.
func (l *Liveness) trackedIDs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.agents))
	for id, e := range l.agents {
		if !e.removed {
			out = append(out, id)
		}
	}
	return out
}

// Liveness returns the hub's liveness tracker. It is never nil on a hub built
// by Open.
func (h *Hub) Liveness() *Liveness {
	if h == nil {
		return nil
	}
	return h.liveness
}

// SweepLiveness marks removed every tracked agent that is no longer on the
// roster (it left, or was revoked), then republishes time-driven transitions.
//
// The roster is read with the liveness lock NOT held, so there is no lock-order
// edge between the two.
func (h *Hub) SweepLiveness() {
	l := h.Liveness()
	if l == nil {
		return
	}
	for _, id := range l.trackedIDs() {
		if !h.Enrolled(id) {
			l.Remove(id)
		}
	}
	l.Sweep()
}

// LivenessSnapshot returns the state of every agent on THIS bus's roster, in
// roster order (sorted by agent id), unknown for one never observed. An id not
// on the roster is absent, never reported as removed or refused (LIVE-1
// RULING_VISIBILITY).
func (h *Hub) LivenessSnapshot() LivenessSnapshot {
	agents := h.Agents()
	ids := make([]string, len(agents))
	for i, a := range agents {
		ids[i] = a.AgentID
	}
	return h.Liveness().SnapshotFor(ids)
}

// RunLiveness calls SweepLiveness every LivenessSweepInterval until ctx is done.
// The composition root starts it once, on the server's root context.
func (h *Hub) RunLiveness(ctx context.Context) {
	t := time.NewTicker(LivenessSweepInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			h.SweepLiveness()
		}
	}
}
