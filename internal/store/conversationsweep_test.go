package store_test

import (
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/store"
)

// CONV-EXPIRY-SWEEP sweeper evidence: the background collector drives EvictIdle on
// its interval and collects an idle conversation without any client action. The
// clock is INJECTED (Now returns a far-future instant so the FIRST tick sees the
// conversation as past its TTL) and the interval is milliseconds, so the test
// never waits a real 30 days and finishes in well under a second.

func TestConversationSweeperCollectsIdle(t *testing.T) {
	dir := t.TempDir()
	st, l, _ := openConvStore(t, dir)
	defer l.Close()

	rec, err := st.Create(convCreator, "idle", []string{convRecipient})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// The sweeper's clock is fixed at now+721h, so the very first tick treats the
	// conversation as idle past the TTL and collects it.
	future := rec.CreatedAt.Add(store.MaxConversationIdle + time.Hour)
	sw := store.NewConversationSweeper(st, store.ConversationSweeperOptions{
		Interval: 2 * time.Millisecond,
		Now:      func() time.Time { return future },
	})
	if sw == nil {
		t.Fatalf("NewConversationSweeper returned nil for a positive interval")
	}
	sw.Start()
	defer sw.Stop()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if st.Len() == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the sweeper did not collect the idle conversation within 5s; Len still %d", st.Len())
		}
		time.Sleep(2 * time.Millisecond)
	}
	if _, ok := st.Get(rec.ID); ok {
		t.Errorf("the idle conversation is still present after the sweep collected it")
	}
}

// TestConversationSweeperRetainsActive is the negative control: with the clock
// held INSIDE the TTL, repeated sweep passes never collect the conversation.
func TestConversationSweeperRetainsActive(t *testing.T) {
	dir := t.TempDir()
	st, l, _ := openConvStore(t, dir)
	defer l.Close()

	rec, err := st.Create(convCreator, "active", []string{convRecipient})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	within := rec.CreatedAt.Add(store.MaxConversationIdle - time.Hour)
	sw := store.NewConversationSweeper(st, store.ConversationSweeperOptions{
		Interval: 1 * time.Millisecond,
		Now:      func() time.Time { return within },
	})
	sw.Start()
	// Let several passes run.
	time.Sleep(50 * time.Millisecond)
	sw.Stop()
	if _, ok := st.Get(rec.ID); !ok {
		t.Errorf("a conversation within its TTL was collected by the sweeper; it must be retained")
	}
}

// TestConversationSweeperDisabled asserts the documented off switch: a
// non-positive interval yields a nil sweeper, and Stop on a never-started sweeper
// does not block.
func TestConversationSweeperDisabled(t *testing.T) {
	dir := t.TempDir()
	st, l, _ := openConvStore(t, dir)
	defer l.Close()

	if sw := store.NewConversationSweeper(st, store.ConversationSweeperOptions{Interval: 0}); sw != nil {
		t.Errorf("NewConversationSweeper(interval=0) returned non-nil; a non-positive interval disables the collector")
	}
	if sw := store.NewConversationSweeper(st, store.ConversationSweeperOptions{Interval: -time.Second}); sw != nil {
		t.Errorf("NewConversationSweeper(interval<0) returned non-nil")
	}
	// Stop before Start must not block.
	sw := store.NewConversationSweeper(st, store.ConversationSweeperOptions{Interval: time.Hour})
	if sw == nil {
		t.Fatalf("NewConversationSweeper returned nil for a positive interval")
	}
	done := make(chan struct{})
	go func() { sw.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Stop on a never-started sweeper blocked")
	}
}
