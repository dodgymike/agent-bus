package store

import (
	"os"
	"sync"
	"time"

	"github.com/dodgymike/agent-bus/internal/logging"
)

// ConversationSweeper drives ConversationStore.EvictIdle on a fixed interval so a
// long-running server collects idle conversations without any client action
// (CONV-EXPIRY-SWEEP). It is the trigger half of the eviction; EvictIdle is the
// mechanism, and it is exported and separately testable so a test can evict
// deterministically with an injected clock and NEVER wait a real interval.
//
// # WHY A GOROUTINE AND NOT LAZY-ON-ACCESS
//
// Lazy eviction (collect on the next access to an id) would never collect a
// conversation nobody ever touches again — which is exactly the honest-use
// unbounded-state case the ruling exists to bound. A periodic pass collects the
// never-touched-again conversation too. The two are complementary; the periodic
// pass is the one that provides the bound, so it is what ships.
type ConversationSweeper struct {
	store    *ConversationStore
	interval time.Duration
	now      func() time.Time
	log      *logging.Logger

	mu        sync.Mutex
	isStarted bool
	stopOnce  sync.Once
	stop      chan struct{}
	done      chan struct{}
}

// ConversationSweeperOptions configures NewConversationSweeper.
type ConversationSweeperOptions struct {
	// Interval is how often a sweep pass runs. It MUST be > 0; a non-positive
	// interval disables sweeping (NewConversationSweeper returns nil), which is
	// the documented way an operator turns the collector off.
	Interval time.Duration

	// Now supplies the sweep clock, overridable for tests. nil means time.Now.
	Now func() time.Time

	// Logger receives sweep errors and the per-pass summary. It may be nil, in
	// which case a logger on os.Stderr at LevelWarn is used — a sweep write error
	// is durability-relevant and must not be silently swallowed.
	Logger *logging.Logger
}

// NewConversationSweeper builds a sweeper over store. It returns nil when
// interval <= 0 (sweeping disabled) so a caller can unconditionally
// `if sw := NewConversationSweeper(...); sw != nil { sw.Start(); ... }`.
func NewConversationSweeper(store *ConversationStore, o ConversationSweeperOptions) *ConversationSweeper {
	if store == nil || o.Interval <= 0 {
		return nil
	}
	w := &ConversationSweeper{
		store:    store,
		interval: o.Interval,
		now:      o.Now,
		log:      o.Logger,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}
	if w.now == nil {
		w.now = time.Now
	}
	if w.log == nil {
		w.log = logging.New(os.Stderr, logging.LevelWarn)
	}
	return w
}

// Start launches the sweep goroutine. It is safe to call more than once;
// subsequent calls are no-ops. The goroutine runs until Stop.
func (w *ConversationSweeper) Start() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.isStarted {
		return
	}
	w.isStarted = true
	go w.run()
}

// Stop signals the goroutine to exit and blocks until it has. It is idempotent
// and safe to call even if Start was never called (the goroutine never ran, so
// there is nothing to wait for). It does NOT run a final sweep: eviction is
// durable and the next start resumes collection, so there is nothing to flush.
func (w *ConversationSweeper) Stop() {
	w.stopOnce.Do(func() { close(w.stop) })
	w.mu.Lock()
	started := w.isStarted
	w.mu.Unlock()
	if started {
		<-w.done
	}
}

func (w *ConversationSweeper) run() {
	defer close(w.done)
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-t.C:
			w.sweepOnce()
		}
	}
}

// sweepOnce runs one EvictIdle pass and logs its outcome. An error is logged and
// swallowed rather than propagated: a background collector that stopped on the
// first transient log error would silently stop bounding state, which is worse
// than a logged failed pass that the next tick retries.
func (w *ConversationSweeper) sweepOnce() {
	evicted, err := w.store.EvictIdle(w.now())
	if err != nil {
		w.log.Error("a conversation eviction sweep pass failed part-way; some idle conversations were NOT collected this pass and will be retried on the next tick. Already-committed evictions in this pass are durable",
			"evicted_this_pass", len(evicted), "err", err)
		return
	}
	if len(evicted) > 0 {
		w.log.Info("conversation eviction sweep collected idle conversations", "evicted", len(evicted))
	}
}
