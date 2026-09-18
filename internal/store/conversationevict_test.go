package store_test

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// mutableClock is a race-safe settable clock for the injected-time eviction tests.
type mutableClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *mutableClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *mutableClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// openConvStoreClock opens a store over dir with an INJECTED clock (so created-at
// times are deterministic) wired as the wal applier the production three-step way,
// so eviction tombstones are applied on both the live and replay paths.
func openConvStoreClock(t *testing.T, dir string, now func() time.Time) (*store.ConversationStore, *wal.Log) {
	t.Helper()
	lg := logging.New(&convCapLog{}, logging.LevelDebug)
	st, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: convBusID, Logger: lg, Now: now})
	if err != nil {
		t.Fatalf("NewConversationStore: %v", err)
	}
	l, err := wal.Open(wal.LogOptions{Dir: dir, Logger: lg, Applier: st})
	if err != nil {
		t.Fatalf("wal.Open(%s): %v", dir, err)
	}
	if err := st.Attach(l); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	return st, l
}

// CONV-EXPIRY-SWEEP functional evidence: an idle conversation past the TTL is
// durably evicted; activity within the TTL retains it; a send to an evicted id is
// an ordinary unknown-id miss (byte-identical to a never-created id at the store
// boundary that drives the 404); the eviction survives a restart (replay removes
// it); and it is idempotent and refuses before the store is durable.
//
// The clock is INJECTED via EvictIdle's now parameter — no test ever waits a real
// 30 days. A conversation is created at real now and evicted by asking EvictIdle
// what the world looks like now+721h.

// afterTTL returns an instant strictly past the idle TTL measured from base.
func afterTTL(base time.Time) time.Time {
	return base.Add(store.MaxConversationIdle + time.Hour)
}

// withinTTL returns an instant still inside the idle TTL measured from base.
func withinTTL(base time.Time) time.Time {
	return base.Add(store.MaxConversationIdle - time.Hour)
}

func TestConversationEvictIdlePastTTLIsCollected(t *testing.T) {
	dir := t.TempDir()
	st, l, _ := openConvStore(t, dir)
	defer l.Close()

	rec, err := st.Create(convCreator, "idle", []string{convRecipient})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, ok := st.Get(rec.ID); !ok {
		t.Fatalf("the conversation is missing immediately after Create")
	}

	evicted, err := st.EvictIdle(afterTTL(rec.CreatedAt))
	if err != nil {
		t.Fatalf("EvictIdle: %v", err)
	}
	if len(evicted) != 1 || evicted[0] != rec.ID {
		t.Fatalf("EvictIdle returned %v, want exactly [%s]: a conversation idle past the TTL must be collected", evicted, rec.ID)
	}
	if _, ok := st.Get(rec.ID); ok {
		t.Errorf("the conversation is still present after eviction; EvictIdle must remove the record")
	}
	if n := st.Len(); n != 0 {
		t.Errorf("Len = %d, want 0 after the only conversation was evicted", n)
	}
}

// TestConversationEvictionIsDurableAcrossRestart is the crux durability check
// WITHOUT a crash: the eviction is a committed WAL record, so a fresh store
// replaying the same directory must NOT resurrect the collected conversation, and
// a conversation NOT idle at eviction time must survive as the prefix's live tail.
// This is the assertion that goes RED if applyEvict is not wired into replay.
//
// The store clock is INJECTED so the two conversations have DETERMINISTICALLY
// different created-at times — created microseconds apart under the real clock,
// they would both fall inside the same TTL window and the retained-tail half of
// this test would be vacuous.
func TestConversationEvictionIsDurableAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := &mutableClock{t: base}

	var evictedID, keptID string
	func() {
		st, l := openConvStoreClock(t, dir, clock.now)
		defer l.Close()
		idle, err := st.Create(convCreator, "idle", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create idle: %v", err)
		}
		// The retained conversation is created 2h "later" and is NOT idle at
		// eviction time (its idle age will be 719h < 720h).
		clock.set(base.Add(2 * time.Hour))
		kept, err := st.Create(convCreator, "kept", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create kept: %v", err)
		}
		evictedID, keptID = idle.ID, kept.ID

		// now = idle.CreatedAt + 721h. idle idle-age 721h > 720h (evict); kept
		// idle-age 719h < 720h (retain).
		evicted, err := st.EvictIdle(base.Add(store.MaxConversationIdle + time.Hour))
		if err != nil {
			t.Fatalf("EvictIdle: %v", err)
		}
		if len(evicted) != 1 || evicted[0] != evictedID {
			t.Fatalf("EvictIdle returned %v, want exactly [%s]: only the idle conversation is past its TTL", evicted, evictedID)
		}
	}()

	// Reopen the SAME directory with a fresh store. Replay must reflect the
	// eviction: the collected conversation is gone, the retained one is present.
	st2, l2, _ := openConvStore(t, dir)
	defer l2.Close()
	if _, ok := st2.Get(evictedID); ok {
		t.Errorf("after restart the EVICTED conversation is back; replay must apply the eviction tombstone (invariant 5: recover to a prefix, and invariant 1: an evicted id is not resurrected)")
	}
	if _, ok := st2.Get(keptID); !ok {
		t.Errorf("after restart the RETAINED conversation is missing; only the idle one was evicted")
	}
	if n := st2.Len(); n != 1 {
		t.Errorf("Len = %d after restart, want 1 (the retained conversation only)", n)
	}
}

// TestConversationMembershipChangeResetsIdleClock proves the ruling's "any
// membership change RESETS the idle clock" for the DURABLE membership-change record
// (CONV-MEMBER-CHANGE). A conversation whose create is past the TTL but whose last
// membership change is within it is RETAINED; once the change itself falls outside
// the TTL it is collected. The clock is injected so the change lands at a
// deterministic instant.
func TestConversationMembershipChangeResetsIdleClock(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := &mutableClock{t: base}
	st, l := openConvStoreClock(t, dir, clock.now)
	defer l.Close()

	rec, err := st.Create(convCreator, "chatty", []string{convRecipient})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// A membership change 700h later (still within the TTL) raises last-activity.
	clock.set(base.Add(700 * time.Hour))
	if _, _, err := st.ChangeMembership(convCreator, rec.ID, []string{convRecipient, convBob}, "mc-key", func([]string) error { return nil }); err != nil {
		t.Fatalf("ChangeMembership: %v", err)
	}

	// At base+721h the CREATE is 721h ago (past TTL) but the last CHANGE is 21h ago.
	evicted, err := st.EvictIdle(base.Add(store.MaxConversationIdle + time.Hour))
	if err != nil {
		t.Fatalf("EvictIdle: %v", err)
	}
	if len(evicted) != 0 {
		t.Fatalf("a conversation whose membership changed within the TTL was evicted; a membership change must reset the idle clock: %v", evicted)
	}
	if _, ok := st.Get(rec.ID); !ok {
		t.Errorf("the conversation was evicted despite a membership change within the TTL")
	}

	// Once the CHANGE itself is past the TTL, the conversation is collected.
	evicted2, err := st.EvictIdle(base.Add(700*time.Hour + store.MaxConversationIdle + time.Hour))
	if err != nil {
		t.Fatalf("second EvictIdle: %v", err)
	}
	if len(evicted2) != 1 || evicted2[0] != rec.ID {
		t.Errorf("once the last membership change is past the TTL the conversation must be collected; got %v", evicted2)
	}
}

// TestConversationMembershipResetSurvivesRestart proves the reset is DURABLE: the
// last-activity projection is rebuilt from the replayed membership-change record,
// so after a restart the conversation is still measured from its CHANGE time, not
// its create time. This is the assertion that goes RED if applyMemberChange does
// not raise last-activity, or if the projection is not rebuilt on replay.
func TestConversationMembershipResetSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	clock := &mutableClock{t: base}

	var convID string
	func() {
		st, l := openConvStoreClock(t, dir, clock.now)
		defer l.Close()
		rec, err := st.Create(convCreator, "chatty", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		convID = rec.ID
		clock.set(base.Add(700 * time.Hour))
		if _, _, err := st.ChangeMembership(convCreator, rec.ID, []string{convRecipient, convBob}, "mc-key", func([]string) error { return nil }); err != nil {
			t.Fatalf("ChangeMembership: %v", err)
		}
	}()

	// Reopen: replay re-applies the create and the membership change, so
	// last-activity is rebuilt to base+700h. At base+721h the create is past the
	// TTL but the replayed change is not, so the conversation must be RETAINED.
	st2, l2, _ := openConvStore(t, dir)
	defer l2.Close()
	evicted, err := st2.EvictIdle(base.Add(store.MaxConversationIdle + time.Hour))
	if err != nil {
		t.Fatalf("EvictIdle after restart: %v", err)
	}
	if len(evicted) != 0 {
		t.Errorf("after restart the conversation was evicted on its CREATE time; the membership-change reset was lost — the last-activity projection must be rebuilt from the replayed change record: %v", evicted)
	}
	if _, ok := st2.Get(convID); !ok {
		t.Errorf("the conversation was evicted after restart despite a membership change that should have reset its clock")
	}
}

func TestConversationEvictWithinTTLRetained(t *testing.T) {
	dir := t.TempDir()
	st, l, _ := openConvStore(t, dir)
	defer l.Close()

	rec, err := st.Create(convCreator, "active", []string{convRecipient})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	evicted, err := st.EvictIdle(withinTTL(rec.CreatedAt))
	if err != nil {
		t.Fatalf("EvictIdle: %v", err)
	}
	if len(evicted) != 0 {
		t.Fatalf("EvictIdle returned %v, want none: a conversation within its idle TTL must be retained", evicted)
	}
	if _, ok := st.Get(rec.ID); !ok {
		t.Errorf("the conversation within its TTL was evicted; it must be retained")
	}
}

// TestConversationEvictedIdIsIndistinguishableFromUnknown pins the CONV-SEND-BY-ID
// requirement at the store boundary: after eviction, a lookup of the evicted id
// and a lookup of an id that never existed give the IDENTICAL not-found signal.
// The httpapi layer turns that identical miss into the byte-identical unknown-id
// 404; if the store distinguished them, the 404 could not be identical.
func TestConversationEvictedIdIsIndistinguishableFromUnknown(t *testing.T) {
	dir := t.TempDir()
	st, l, _ := openConvStore(t, dir)
	defer l.Close()

	rec, err := st.Create(convCreator, "idle", []string{convRecipient})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := st.EvictIdle(afterTTL(rec.CreatedAt)); err != nil {
		t.Fatalf("EvictIdle: %v", err)
	}

	neverExisted, err := store.NewConversationID(convBusID)
	if err != nil {
		t.Fatalf("NewConversationID: %v", err)
	}
	gotEvicted, okEvicted := st.Get(rec.ID)
	gotUnknown, okUnknown := st.Get(neverExisted)
	if okEvicted || okUnknown {
		t.Fatalf("Get returned ok for evicted=%v or unknown=%v; both must be a miss", okEvicted, okUnknown)
	}
	if !reflect.DeepEqual(gotEvicted, gotUnknown) {
		t.Errorf("the record returned for an evicted id differs from an unknown id; the miss must be indistinguishable: evicted=%+v unknown=%+v", gotEvicted, gotUnknown)
	}
	if !reflect.DeepEqual(gotEvicted, store.ConversationRecord{}) {
		t.Errorf("a miss must return the zero ConversationRecord, got %+v", gotEvicted)
	}
}

func TestConversationEvictIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	st, l, _ := openConvStore(t, dir)
	defer l.Close()

	rec, err := st.Create(convCreator, "idle", []string{convRecipient})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	now := afterTTL(rec.CreatedAt)
	if _, err := st.EvictIdle(now); err != nil {
		t.Fatalf("first EvictIdle: %v", err)
	}
	evicted, err := st.EvictIdle(now)
	if err != nil {
		t.Fatalf("second EvictIdle: %v", err)
	}
	if len(evicted) != 0 {
		t.Errorf("second EvictIdle collected %v, want none: an already-evicted conversation is no longer a candidate", evicted)
	}
}

func TestConversationEvictRefusesWithoutDurableLog(t *testing.T) {
	st, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: convBusID})
	if err != nil {
		t.Fatalf("NewConversationStore: %v", err)
	}
	// No Attach: the store has no durable log.
	_, err = st.EvictIdle(time.Now())
	if !errors.Is(err, store.ErrConversationEvictNotDurable) {
		t.Errorf("EvictIdle without a durable log returned %v, want ErrConversationEvictNotDurable", err)
	}
}

// TestConversationEvictRecordRoundTrip exercises the tombstone codec directly:
// a well-formed record round-trips, and a tampered one is REFUSED on decode
// (unknown field, trailing data, wrong version, bad id, bad reason). These are
// the disk-decode-strictness assertions; they go RED if the decoder is lenient.
func TestConversationEvictRecordRoundTrip(t *testing.T) {
	id, err := store.NewConversationID(convBusID)
	if err != nil {
		t.Fatalf("NewConversationID: %v", err)
	}
	good := store.ConversationEvictRecord{ID: id, EvictedAt: time.Now().UTC(), Reason: store.ConversationEvictReasonIdle}
	body, err := good.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	back, err := store.DecodeConversationEvictRecord(body)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if back.ID != good.ID || back.Reason != good.Reason || !back.EvictedAt.Equal(good.EvictedAt) {
		t.Fatalf("round-trip mismatch: got %+v, want %+v", back, good)
	}

	bad := []struct {
		name string
		body string
	}{
		{"unknown field", `{"record_version":1,"conversation_id":"` + id + `","evicted_at":"2026-01-01T00:00:00Z","reason":"idle-ttl","x":1}`},
		{"trailing data", `{"record_version":1,"conversation_id":"` + id + `","evicted_at":"2026-01-01T00:00:00Z","reason":"idle-ttl"}{}`},
		{"wrong version", `{"record_version":2,"conversation_id":"` + id + `","evicted_at":"2026-01-01T00:00:00Z","reason":"idle-ttl"}`},
		{"missing reason", `{"record_version":1,"conversation_id":"` + id + `","evicted_at":"2026-01-01T00:00:00Z","reason":""}`},
		{"bad id", `{"record_version":1,"conversation_id":"not-qualified","evicted_at":"2026-01-01T00:00:00Z","reason":"idle-ttl"}`},
	}
	for _, tc := range bad {
		if _, err := store.DecodeConversationEvictRecord([]byte(tc.body)); !errors.Is(err, store.ErrInvalidConversation) {
			t.Errorf("Decode(%s) = %v, want ErrInvalidConversation: a tampered tombstone must be refused, not trusted", tc.name, err)
		}
	}
}
