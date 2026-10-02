package hub

import (
	"errors"
	"fmt"
)

// Parked liveness long polls (LIVE-6; LIVE-1 RULING_WATCH and RULING_CAPS,
// docs/live/LIVE-1-DECISION.md §D4-§D6).
//
// This is a WAKE SOURCE, not a delivery queue. A watcher holds a capacity-1
// channel that every published change signals with a non-blocking send, the
// same shape as the /v1/wait waiter (wait.go): no goroutine per watcher, a burst
// of changes coalesces into one wake, and the woken request re-reads the
// tracker, which is the truth. Nothing is queued per watcher, so a slow or
// vanished reader costs nothing but its map entry, which Close removes.
//
// It is a SEPARATE registry from the /v1/wait waiters on purpose: /v1/wait is
// single-active per agent for the message inbox (MaxWaitersPerAgent), and an
// agent that holds its inbox poll must still be able to watch liveness.
//
// Nothing here changes the tracker's state rule, its version counter or its
// published states. publishLocked calls signalWatchersLocked after it has
// bumped the version; that is the only coupling.

// MaxLivenessWatchersPerAgent bounds how many liveness long polls ONE agent may
// have parked at once (LIVE-1 RULING_CAPS). It is 1, which bounds the total by
// the roster size. A second concurrent poll is refused with
// ErrLivenessPollActive, never parked and never a disconnect (invariant 10: a
// buggy client running two watchers can reach it).
const MaxLivenessWatchersPerAgent = 1

// ErrLivenessPollActive reports that the agent already has a liveness long poll
// parked.
var ErrLivenessPollActive = errors.New("hub: another liveness long poll is already active for this agent")

// LivenessWatcher is one registered liveness long poll. Obtain it from
// Liveness.Watch and release it with Close on every exit path.
type LivenessWatcher struct {
	l       *Liveness
	agentID string
	ch      chan struct{}
	closed  bool // guarded by l.mu
}

// Watch registers a liveness watcher for agentID, the AUTHENTICATED principal
// (never a client-supplied id). From the moment Watch returns, every published
// change signals C(), so a caller that reads the tracker AFTER Watch cannot miss
// a change made after that read: either the read saw it or the signal is
// pending on C().
//
// It returns ErrLivenessPollActive if agentID already holds
// MaxLivenessWatchersPerAgent watchers.
func (l *Liveness) Watch(agentID string) (*LivenessWatcher, error) {
	if l == nil {
		return nil, errors.New("hub: no liveness tracker")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.watchersByAgent[agentID] >= MaxLivenessWatchersPerAgent {
		return nil, fmt.Errorf("%w: agent %q already has an active liveness long poll; only one may be active at a time", ErrLivenessPollActive, agentID)
	}
	if l.watchers == nil {
		l.watchers = make(map[*LivenessWatcher]struct{})
		l.watchersByAgent = make(map[string]int)
	}
	w := &LivenessWatcher{l: l, agentID: agentID, ch: make(chan struct{}, 1)}
	l.watchers[w] = struct{}{}
	l.watchersByAgent[agentID]++
	return w, nil
}

// C is signalled (coalescing) after any published change following Watch. A
// receive means "re-read the tracker", nothing more.
func (w *LivenessWatcher) C() <-chan struct{} { return w.ch }

// Close deregisters the watcher. It is idempotent, so it can be deferred
// unconditionally.
func (w *LivenessWatcher) Close() {
	if w == nil || w.l == nil {
		return
	}
	l := w.l
	l.mu.Lock()
	defer l.mu.Unlock()
	if w.closed {
		return
	}
	w.closed = true
	delete(l.watchers, w)
	// Decremented in the same critical section as the delete, and removed at
	// zero so the map does not keep one entry per agent that ever watched.
	if n := l.watchersByAgent[w.agentID] - 1; n > 0 {
		l.watchersByAgent[w.agentID] = n
	} else {
		delete(l.watchersByAgent, w.agentID)
	}
}

// WatcherCount reports how many liveness watchers are registered. It exists for
// tests and operators; nothing on the request path reads it.
func (l *Liveness) WatcherCount() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.watchers)
}

// signalWatchersLocked wakes every registered watcher with a non-blocking send.
// l.mu must be held. The cost is O(parked liveness watchers), bounded by the
// roster size, and it never blocks.
func (l *Liveness) signalWatchersLocked() {
	for w := range l.watchers {
		select {
		case w.ch <- struct{}{}:
		default:
			// Already signalled and not yet drained; the re-read covers this
			// change too.
		}
	}
}
