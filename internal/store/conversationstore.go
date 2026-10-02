package store

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// MaxConversations is the hard cap on retained conversation records. It bounds
// the serving copy so a bus cannot be driven to unbounded memory by creating
// conversations without limit. It is enforced ONLY on the live Create path — a
// refused create never becomes durable, so the durable set never exceeds the cap
// and therefore neither does the replayed set. Replay itself never refuses a
// committed record for this cap: discarding durable history to satisfy an
// in-memory bound would violate invariant 5 (recover to a prefix of accepted
// history). Fail-closed, evicting nothing — the same posture ack.admitLocked and
// idem.ErrCapacity take.
const MaxConversations = 1 << 16

// MaxConversationIdle is the idle TTL: a conversation with no activity for longer
// than this is collected by the sweep (CONV-EXPIRY-SWEEP, ruling RULING_END:
// EXPIRING in docs/conv/LIFECYCLE-DECISION.md). "Idle" is measured from the
// conversation's last DURABLE activity — max(the create's CreatedAt, each
// membership change's ChangedAt, the SentAt of each committed message from a
// member carrying the conversation_id) (see lastActivity). Only "EXPIRING" is load-bearing in the ruling; this exact
// value is a named constant an operator can change, not a magic number. 720h = 30
// days, the value the ruling proposes.
//
// It is DELIBERATELY far larger than idem.RetentionWindow (~50h): by the time a
// conversation is idle-evicted here, its create idempotency key (retained for
// idem.RetentionWindow) has long since expired, so a retry of the original create
// after an eviction is treated as a fresh create and mints a new conversation
// rather than resolving to the collected id. That ordering is why EvictIdle does
// NOT need to remove the create's applied-key record — the two never overlap.
const MaxConversationIdle = 720 * time.Hour

// ErrConversationCapacity is the hard cap refusal. It is fail-closed and evicts
// nothing: dropping a live conversation would be silent loss, not a bound.
var ErrConversationCapacity = errors.New("store: the conversation table is at its hard entry cap")

// ErrConversationEvictNotDurable is returned by EvictIdle before Attach: the
// eviction is a durable write, and a table with no log cannot record one.
var ErrConversationEvictNotDurable = errors.New("store: the conversation table has no durable log attached; cannot evict")

// ErrConversationNotDurable is returned by Create before Attach. It is a REFUSAL,
// not a degraded in-memory mode: a conversation table with no durable log would
// mint ids and report conversations that no restart could reproduce, and
// invariant 4 has no best-effort setting.
var ErrConversationNotDurable = errors.New("store: the conversation table has no durable log attached")

// ConversationDurableLog is the two-phase write path a conversation record is
// recorded through. It is the same one-method seam ack.DurableLog and
// relay.OutboxDurableLog use, and it is an INTERFACE rather than a *wal.Log so
// this package can be tested against a log that kills the process mid-write (see
// conversation_crash_test.go).
type ConversationDurableLog interface {
	Write(e wal.Entry) (wal.Committed, error)
}

// ConversationStore is the durable, bounded serving copy of this bus's
// conversation records (CONV-RECORD).
//
// It follows the build-before-Open / Attach-after three-step ack.Store,
// invite.Store and relay.Outbox use: it is a wal.Applier, so it must exist BEFORE
// wal.Open in order to be in the applier map that replay feeds, and it gets its
// durable log only afterwards through Attach. Replay therefore always finishes
// before the first live write, structurally rather than by remembering to.
//
// # THE LOCK IS NEVER HELD ACROSS A DURABLE WRITE
//
// wal.Log.Write calls Applier.Apply synchronously and this Store IS that applier,
// so holding mu across the write would self-deadlock. Create decides under the
// lock, releases it, writes, and folds the canonical record in — the same shape
// ack.Store's mutating methods use.
type ConversationStore struct {
	// mu guards records and durable. It is NEVER held across a durable write —
	// wal.Log.Write calls this Store's Apply synchronously, so holding mu across
	// the write would self-deadlock (see the type doc above).
	mu sync.Mutex

	// createMu serialises the WHOLE of CreateIdempotent — the applied-key
	// lookup, the durable write and the remember — so two concurrent creates
	// under the same idempotency key cannot both pass the lookup and both write
	// a conversation. It is this plane's equivalent of hub.writeMu, and it is a
	// DIFFERENT lock from mu: createMu is held ACROSS the durable write (mu must
	// not be), and it is taken FIRST. Lock order: createMu -> mu. Nothing takes
	// createMu while holding mu.
	createMu sync.Mutex

	log   *logging.Logger
	now   func() time.Time
	busID string

	durable ConversationDurableLog

	// records maps a conversation id to its record. Keys are unique by invariant 1
	// — ids are server-minted and never reused — so an insert is unconditional.
	records map[string]ConversationRecord

	// lastActivityAt maps a conversation id to the instant of its last DURABLE
	// activity — the create's CreatedAt, then raised to each membership change's
	// ChangedAt (CONV-EXPIRY-SWEEP) and to the SentAt of each committed message
	// from a member carrying the conversation_id (CONV-EXPIRY-SWEEP-FU-SEND-TOUCH,
	// applyMessageTouch). The idle sweep measures idle time from it.
	//
	// It is an in-memory PROJECTION rebuilt from the durable log, exactly like the
	// recipient list itself: replay re-applies every create, every membership
	// change and every message record in commit order, so after a restart this map
	// holds the same max(CreatedAt, ChangedAt, member SentAt) it held before — it
	// is derived from durable records, NOT a separate in-memory clock that a
	// restart loses. It carries one entry per live conversation (bounded by
	// MaxConversations) and is deleted with the conversation on eviction. A send
	// touches it through the message record itself; there is no separate touch
	// record and no extra fsync.
	lastActivityAt map[string]time.Time

	// idem is this plane's OWN durable applied-key table (invariant 10). It is
	// NOT the hub's: each plane owns its applied-key table (the auth plane owns
	// enrol's, the hub owns send's), so a conversation create is metered and
	// deduplicated without coupling to the messaging surface. A create's
	// applied-key record rides in the SAME wal.Entry as the conversation record
	// (wal.Entry.Idem), so the key becomes durable when — and only when — the
	// conversation does, in one fsync; Apply recovers it on replay, which is what
	// makes a retry after a restart return the ORIGINAL conversation rather than
	// minting a second (invariant 10, durable across restart).
	idem *idem.Store
}

// ConversationStoreOptions configures NewConversationStore.
type ConversationStoreOptions struct {
	// BusID is this bus's own server-minted id, used to mint conversation ids
	// (ruling 2). It is validated at construction.
	BusID string

	// Logger receives every discard. It may be nil, in which case a logger on
	// os.Stderr at LevelWarn is used rather than a discarding one: invariant 6
	// makes SILENT loss the defect, so a discard must never go unlogged because
	// the default logger threw it away.
	Logger *logging.Logger

	// Now supplies the created-at clock, overridable for tests. nil means
	// time.Now.
	Now func() time.Time
}

// NewConversationStore builds an unattached conversation table. Create refuses
// with ErrConversationNotDurable until Attach.
func NewConversationStore(o ConversationStoreOptions) (*ConversationStore, error) {
	if err := ids.ValidateBusID(o.BusID); err != nil {
		return nil, fmt.Errorf("store: conversation table bus id: %w", err)
	}
	s := &ConversationStore{
		log:            o.Logger,
		now:            o.Now,
		busID:          o.BusID,
		records:        make(map[string]ConversationRecord),
		lastActivityAt: make(map[string]time.Time),
	}
	if s.log == nil {
		// os.Stderr, NOT io.Discard — see ConversationStoreOptions.Logger. A
		// discard on the replay path is invariant-6-relevant and must be visible.
		s.log = logging.New(os.Stderr, logging.LevelWarn)
	}
	if s.now == nil {
		s.now = time.Now
	}
	// The applied-key table shares s.now, so a test's injected clock expires
	// conversation records and their idempotency keys against the SAME "now" —
	// two clocks would let one expire while the other did not. NewStoreForBus
	// (not NewStore) so fair-share metering is peer-safe and fails closed on a
	// bad bus id; the create path is local-only today, but the safe constructor
	// costs nothing and matches how the hub builds its own table.
	idemStore, err := idem.NewStoreForBus(o.BusID, idem.StoreOptions{Now: s.now})
	if err != nil {
		return nil, fmt.Errorf("store: conversation applied-key table: %w", err)
	}
	s.idem = idemStore
	return s, nil
}

// Name and Kinds make this a wal.Applier for a kind-dispatching multiplexer. It
// owns BOTH the conversation record kind (create) AND the convmember kind
// (membership change), so replay routes an ordered [create, change, change, …]
// run to this one applier and the recipient list ends where the last change left
// it (CONV-MEMBER-CHANGE, CONV-JOINPOINT).
func (s *ConversationStore) Name() string { return "conversation" }
func (s *ConversationStore) Kinds() []string {
	// store.RecordKind ("message") is deliberately NOT listed. Kinds declares
	// OWNERSHIP for a checkpoint dispatcher (internal/wal/checkpoint.go), and the
	// hub owns "message". This store is only a SECONDARY reader of that kind,
	// routed to it by the multiplexer in cmd/agent-bus/main.go, and only to raise
	// lastActivityAt (applyMessageTouch).
	//
	// The EVICTION tombstone (CONV-EXPIRY-SWEEP) is owned by this same store: it
	// removes on replay what the create+change records added, so a replay that
	// skipped it would RESURRECT a conversation this bus durably collected — the
	// silent discard invariant 6 rates as the defect.
	return []string{ConversationRecordKind, ConversationMemberRecordKind, ConversationEvictKind}
}

// Attach binds the durable log, after wal.Open has replayed it.
//
// AUTH-17: d must implement conversationTxnLog (Begin), UNCONDITIONALLY — not
// only on the calls that happen to carry an enrolment check. writeAdmitted
// (conversationadmission.go) re-checks the creator UNDER THE WAL'S TRANSACTION
// LOCK (AUTH-16) by calling Begin on the attached log; a Durable that does not
// expose Begin made writeAdmitted fall back to running the re-check before
// Write, with no lock held across it — the exact create-vs-leave race AUTH-16
// closed, reopened quietly for any caller that attaches a log missing one
// method. *wal.Log always has Begin (the var _ conversationTxnLog assertion in
// conversationadmission.go pins that at compile time), so this refuses only a
// wiring mistake: a hand-rolled or test Durable that forwards Write but not
// Begin. This mirrors AUTH-14's refusal at hub.Open for the send path
// (internal/hub/hub.go, internal/hub/admission.go's txnLog) — NO EXCEPTIONS,
// for the same reason: a double that cannot add Begin should hook
// wal.LogOptions.Applier instead of wrapping the Durable.
func (s *ConversationStore) Attach(d ConversationDurableLog) error {
	if d == nil {
		return fmt.Errorf("store: attaching the conversation durable log: it must not be nil (%w)", ErrConversationNotDurable)
	}
	if _, ok := d.(conversationTxnLog); !ok {
		return errors.New("store: attaching the conversation durable log: it does not implement the two-phase Begin seam (conversationadmission.go's conversationTxnLog); writeAdmitted's AUTH-16 admission re-check can only run under the WAL's transaction lock when Begin is present, and without it the re-check would silently fall back to a narrower check-then-write window — reopening the create-vs-leave race AUTH-16 closed (AUTH-17). Wire *wal.Log (which always has Begin) or add a Begin method to the wrapper")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.durable != nil {
		return errors.New("store: attaching the conversation durable log: already attached; one in-memory table must not have two durable histories")
	}
	s.durable = d
	return nil
}

// durableLog reads the attached log under the lock. A method rather than a bare
// field read because Attach WRITES s.durable after construction: an
// unsynchronised read from Create would be a data race with it, and a race here
// is a P0.
func (s *ConversationStore) durableLog() ConversationDurableLog {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.durable
}

// Create mints a server-authoritative id, builds the conversation record,
// records it durably through the two-phase log, and returns the durable record.
//
// It returns only once the record is on stable storage (invariant 4): the write
// is wal.Log.Write's Begin(fsync) -> Commit(fsync), and a nil error means the
// record is durable AND visible in memory. Nothing is acknowledged before it is
// durable.
//
// creator and recipients are validated BEFORE anything is written, so a malformed
// request leaves the log byte-for-byte unchanged. There is deliberately NO
// idempotency here: create-idempotency is CONV-CREATE-CLI's, layered on top of
// this write path, and adding it now would pre-empt that task's ruling.
func (s *ConversationStore) Create(creator, name string, recipients []string) (ConversationRecord, error) {
	durable := s.durableLog()
	if durable == nil {
		return ConversationRecord{}, ErrConversationNotDurable
	}
	id, err := NewConversationID(s.busID)
	if err != nil {
		return ConversationRecord{}, err
	}
	// A defensive copy: the caller keeps ownership of its slice, and the record we
	// validate, encode and retain must not alias a slice the caller can mutate
	// after the durable write.
	rcpts := append([]string(nil), recipients...)
	rec := ConversationRecord{
		ID:         id,
		Creator:    creator,
		Name:       name,
		Recipients: rcpts,
		CreatedAt:  s.now().UTC(),
	}
	// Canonicalised (encoded then decoded) BEFORE the table is touched, so the
	// record folded into memory is byte-identical to the one replay will read
	// back, and so a malformed creator/name/recipient is refused here rather than
	// after a durable write.
	canon, body, err := canonicalConversation(rec)
	if err != nil {
		return ConversationRecord{}, err
	}

	s.mu.Lock()
	if len(s.records) >= MaxConversations {
		held := len(s.records)
		s.mu.Unlock()
		s.log.Error("REFUSING to create a conversation: the conversation table is at its hard entry cap and nothing is evicted to make room. Evicting a live conversation would be silent loss, not a bound",
			"held", held, "limit", MaxConversations, "creator", creator)
		return ConversationRecord{}, fmt.Errorf("%w: %d conversations retained against a limit of %d; the conversation is NOT created and nothing is evicted", ErrConversationCapacity, held, MaxConversations)
	}
	s.mu.Unlock()

	if _, err := durable.Write(wal.Entry{Kind: ConversationRecordKind, Body: body}); err != nil {
		// NOTHING was acknowledged and nothing is in memory.
		return ConversationRecord{}, fmt.Errorf("store: writing the conversation record %s: %w", id, err)
	}
	s.foldIn(canon)
	return canon, nil
}

// Apply folds one committed conversation record into the serving copy.
//
// It is the REPLAY path and it NEVER returns an error, because an error from an
// applier whose COMMIT record is already durable poisons the whole log with
// wal.ErrDiverged. A record this table cannot use is DISCARDED — and every
// discard is logged at ERROR, loudly and specifically, because invariant 6 rates
// the SILENT discard as the defect rather than the discard.
//
// It is also called for a LIVE write, since a kind-dispatching multiplexer routes
// this kind here; Create folds the identical canonical record in again
// afterwards, which is idempotent.
func (s *ConversationStore) Apply(c wal.Committed) error {
	if c.Entry.Kind == RecordKind {
		// A committed MESSAGE record: read only to reset the idle clock of the
		// conversation it names (CONV-EXPIRY-SWEEP-FU-SEND-TOUCH). Never errors.
		return s.applyMessageTouch(c)
	}
	if c.Entry.Kind == ConversationEvictKind {
		return s.applyEvict(c)
	}
	if c.Entry.Kind == ConversationMemberRecordKind {
		return s.applyMemberEntry(c)
	}
	if c.Entry.Kind != ConversationRecordKind {
		return nil
	}
	r, err := DecodeConversationRecord(c.Entry.Body)
	if err != nil {
		// The conversation record is DISCARDED. Its applied-key record (if any)
		// is discarded WITH it, deliberately: remembering the key for a
		// conversation that will not be served would let a retry return
		// OutcomeRetry and then fail to find the conversation. Discarding both
		// together lets the retry mint a fresh conversation instead. Either way
		// the discard is logged loudly and specifically (invariant 6).
		s.log.Error("DISCARDING a conversation record that could not be decoded off the log; the conversation will not be served, and its applied-key record is discarded with it. A record that fails the bounds Encode enforced was written by another version or the log was tampered with — either way it is refused, not trusted (invariant 6)",
			"prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex, "err", err)
		return nil
	}
	s.mu.Lock()
	if prev, ok := s.records[r.ID]; ok && !conversationsEqual(prev, r) {
		// Two DIFFERENT records under one id. Ids are server-minted and never
		// reused (invariant 1), so this cannot happen without a server bug or a
		// tampered log. Last-writer-wins in the map and it is logged loudly rather
		// than silently overwritten.
		s.log.Error("two DIFFERENT conversation records carry the same id; ids are server-minted and never reused (invariant 1), so this is a server bug or a tampered log. The later record replaces the earlier in the serving copy",
			"conversation_id", r.ID, "prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex)
	}
	s.records[r.ID] = r
	s.touchActivityLocked(r.ID, r.CreatedAt)
	s.mu.Unlock()

	// RECOVER THE APPLIED-KEY RECORD, if this entry carried one. It rides in the
	// same wal.Entry as the conversation (CreateIdempotent writes both), so
	// replaying it here is what makes a retry after a restart return the ORIGINAL
	// conversation rather than minting a second (invariant 10, durable across
	// restart). It is done OUTSIDE s.mu — s.idem has its own lock and is a leaf
	// with respect to mu, so nothing takes mu while holding it.
	//
	// Recover, not Remember: a record on disk proves admission already succeeded,
	// so the per-agent fair share is not re-adjudicated at replay (idem.Store's
	// contract). A record that will not decode is DISCARDED and logged, exactly
	// as a message's applied-key record is on the hub's replay path.
	if len(c.Entry.Idem) > 0 {
		rec, derr := idem.DecodeRecord(c.Entry.Idem)
		if derr != nil {
			s.log.Error("DISCARDING a conversation applied-key record that could not be decoded off the log; a retry of its idempotency key after this start will mint a NEW conversation rather than replaying the original. The conversation record itself was applied. Written by another version or a tampered log — refused, not trusted (invariant 6)",
				"conversation_id", r.ID, "prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex, "err", derr)
			return nil
		}
		if rerr := s.idem.Recover(rec); rerr != nil {
			s.log.Error("DISCARDING a conversation applied-key record refused by the applied-key table on replay; a retry of its idempotency key after this start will mint a NEW conversation. The conversation record itself was applied (invariant 6)",
				"conversation_id", r.ID, "prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex, "err", rerr)
		}
	}
	return nil
}

// applyMemberEntry folds one committed membership-change (convmember) record into
// the serving copy: it replaces the target conversation's recipient list and
// recovers the change's applied-key record. Like Apply it NEVER returns an error
// — an error from an applier whose COMMIT record is already durable poisons the
// whole log — so a record it cannot use is DISCARDED and logged loudly and
// specifically (invariant 6). It is called on both the REPLAY path and, because a
// kind-dispatching multiplexer routes this kind here, on the LIVE write;
// ChangeMembership folds the identical canonical record in again afterwards, which
// is idempotent.
//
// The join point of the members this change adds is this entry's commit index
// (c.CommitIndex), derived BY LOCATION exactly as store.Message.Pos is
// (message.go:625): it is not stored, and it is identical on the live and the
// recovery paths, surviving restart with no on-disk format field (CONV-JOINPOINT).
func (s *ConversationStore) applyMemberEntry(c wal.Committed) error {
	r, err := DecodeConversationMemberRecord(c.Entry.Body)
	if err != nil {
		s.log.Error("DISCARDING a conversation membership-change record that could not be decoded off the log; the conversation's recipient list will NOT reflect this change, and its applied-key record is discarded with it. A record that fails the bounds Encode enforced was written by another version or the log was tampered with (invariant 6)",
			"prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex, "err", err)
		return nil
	}
	s.applyMemberChange(r)

	// Recover the applied-key record, if this entry carried one, so a retry of the
	// change's idempotency key after a restart returns the ORIGINAL outcome rather
	// than re-publishing the change event and re-applying the change (invariant 10,
	// durable across restart). Recover, not Remember: a record on disk proves
	// admission already succeeded.
	if len(c.Entry.Idem) > 0 {
		rec, derr := idem.DecodeRecord(c.Entry.Idem)
		if derr != nil {
			s.log.Error("DISCARDING a membership-change applied-key record that could not be decoded off the log; a retry of its idempotency key after this start will re-publish the change event and re-apply the change. The recipient-list change itself was applied (invariant 6)",
				"conversation_id", r.ConversationID, "prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex, "err", derr)
			return nil
		}
		if rerr := s.idem.Recover(rec); rerr != nil {
			s.log.Error("DISCARDING a membership-change applied-key record refused by the applied-key table on replay; a retry of its idempotency key after this start will re-publish the change event and re-apply the change. The recipient-list change itself was applied (invariant 6)",
				"conversation_id", r.ConversationID, "prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex, "err", rerr)
		}
	}
	return nil
}

// foldIn applies a record produced by a LIVE, already-durable Create. A capacity
// refusal cannot occur here — Create checked the cap before the write — so this
// is an unconditional insert under the lock.
func (s *ConversationStore) foldIn(r ConversationRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[r.ID] = r
	s.touchActivityLocked(r.ID, r.CreatedAt)
}

// touchActivityLocked raises the conversation's last-activity instant to t if t is
// later (create sets the floor; each membership change and each member's message
// raises it). The caller MUST
// hold s.mu. It never lowers the value, so out-of-order or duplicate applies are
// harmless.
func (s *ConversationStore) touchActivityLocked(id string, t time.Time) {
	if prev, ok := s.lastActivityAt[id]; !ok || t.After(prev) {
		s.lastActivityAt[id] = t.UTC()
	}
}

// applyEvict folds one committed EVICTION record out of the serving copy. It is
// the replay-and-live path for a tombstone, the mirror of Apply/applyMemberEntry:
// during recovery it removes a conversation the bus durably collected, so replay
// reaches a PREFIX in which the eviction is reflected (invariant 5); during a live
// EvictIdle write the multiplexer routes the tombstone here and the removal
// happens inside durable.Write, before EvictIdle's own foldOut runs (which is then
// idempotent, exactly as Create's foldIn is after Apply).
//
// It NEVER returns an error, for the same reason Apply does not: an error from an
// applier whose COMMIT record is already durable poisons the whole log. A tombstone
// that cannot be decoded is DISCARDED and logged loudly and specifically (invariant
// 6) — discarding it leaves the named conversation in the serving copy, which is
// the FAIL-SAFE direction (a conversation retained a while longer, not one lost).
func (s *ConversationStore) applyEvict(c wal.Committed) error {
	r, err := DecodeConversationEvictRecord(c.Entry.Body)
	if err != nil {
		s.log.Error("DISCARDING a conversation eviction record that could not be decoded off the log; the conversation it named is NOT removed from the serving copy and will be re-collected on the next sweep. A record that fails the bounds Encode enforced was written by another version or the log was tampered with — refused, not trusted (invariant 6)",
			"prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex, "err", err)
		return nil
	}
	s.mu.Lock()
	_, present := s.records[r.ID]
	delete(s.records, r.ID)
	delete(s.lastActivityAt, r.ID)
	s.mu.Unlock()
	if !present {
		// A tombstone for an id not in the serving copy. On an append-only log a
		// create always precedes its eviction, so this means the create was itself
		// discarded (a damaged record), or a second eviction of an
		// already-collected id (a re-sweep after a crash between two evictions in
		// one pass). Neither loses data; it is logged so a genuinely surprising
		// case is visible rather than silent (invariant 6).
		s.log.Info("applied a conversation eviction record for an id not in the serving copy; nothing to remove. Expected after a crash mid-sweep (the id was already collected) or if the create record was itself discarded",
			"conversation_id", r.ID, "prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex)
	}
	return nil
}

// lastActivity reports the instant a conversation was last active, from which idle
// time is measured — its last DURABLE activity: max(the create's CreatedAt, each
// membership change's ChangedAt, the SentAt of each committed message from a member
// carrying the conversation_id), tracked in lastActivityAt, an in-memory projection
// rebuilt from the durable log on replay. The caller MUST hold s.mu.
//
// A send resets the idle clock through the message record itself
// (applyMessageTouch, CONV-EXPIRY-SWEEP-FU-SEND-TOUCH): no separate touch record is
// written, so the touch is durable exactly when the message is. A message from a
// non-member, or one naming no conversation, does not touch it. Basing idle purely
// on durable records is what makes the measurement identical before and after a
// restart — there is no in-memory-only activity clock to lose.
//
// The map entry is authoritative when present; the CreatedAt fallback covers only
// the impossible case of a record in s.records with no activity entry (they are
// written together under the lock).
func (s *ConversationStore) lastActivity(rec ConversationRecord) time.Time {
	if t, ok := s.lastActivityAt[rec.ID]; ok {
		return t
	}
	return rec.CreatedAt
}

// foldOut removes a conversation from the serving copy after its eviction is
// already durable. Like foldIn it is idempotent: if this Store is ALSO the wal
// applier, durable.Write already routed the tombstone through applyEvict and the id
// is gone, so this is a no-op; if it is not (a unit test with a bare durable log
// that does not call Apply), this does the removal.
func (s *ConversationStore) foldOut(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, id)
	delete(s.lastActivityAt, id)
}

// EvictIdle runs ONE bounded sweep pass: it collects every conversation whose idle
// time (now - lastActivity) exceeds MaxConversationIdle, recording each eviction
// durably, and returns the ids it collected. now is injected so a test can drive
// the TTL without waiting (never a real 30-day sleep); the server passes s.now().
//
// # DURABILITY AND CRASH-CONSISTENCY (invariants 4, 5)
//
// Each eviction is a two-phase prepare->commit fsync of a ConversationEvictKind
// record, the same write path Create uses, and the lock is NEVER held across it
// (wal.Log.Write calls this Store's Apply synchronously; holding mu would
// self-deadlock). The candidate set is snapshotted under the lock, the lock is
// released, and each tombstone is written independently. A crash part-way through a
// multi-eviction pass leaves the already-committed evictions durable and the rest
// un-evicted — every state recovery can reach is a PREFIX, never a half-evicted
// conversation, and the un-evicted ones are simply collected on the next pass
// (idempotent). An evicted id is a random UUID and is never reissued (invariant 1).
//
// # BOUNDED WORK
//
// One pass writes at most len(records) tombstones and evictions only SHRINK the
// table, so the sweep introduces no unbounded state and cannot be made to do
// unbounded work by any peer or client — it acts only on this bus's own durable
// records on the server's own clock, and a client cannot force another agent's
// conversation to be idle.
func (s *ConversationStore) EvictIdle(now time.Time) ([]string, error) {
	durable := s.durableLog()
	if durable == nil {
		return nil, ErrConversationEvictNotDurable
	}
	now = now.UTC()

	// Snapshot the candidates under the lock, then release it before any write.
	s.mu.Lock()
	var candidates []string
	for id, rec := range s.records {
		if now.Sub(s.lastActivity(rec)) > MaxConversationIdle {
			candidates = append(candidates, id)
		}
	}
	s.mu.Unlock()

	var evicted []string
	for _, id := range candidates {
		rec := ConversationEvictRecord{ID: id, EvictedAt: now, Reason: ConversationEvictReasonIdle}
		canon, body, err := canonicalConversationEvict(rec)
		if err != nil {
			// A candidate id that cannot form a valid tombstone is a server bug or
			// a corrupt id in the serving copy. Skip it, loudly (invariant 6), and
			// continue the pass rather than aborting every other eviction.
			s.log.Error("SKIPPING a conversation eviction: the tombstone for this id could not be encoded, so it is NOT collected this pass and remains in the serving copy",
				"conversation_id", id, "err", err)
			continue
		}
		if _, err := durable.Write(wal.Entry{Kind: ConversationEvictKind, Body: body}); err != nil {
			// NOTHING was acknowledged for this id and it is still in memory. The
			// pass stops: a write error is a durability fault, and continuing to
			// hammer a failing log would only multiply it. Already-evicted ids stay
			// evicted (their tombstones committed).
			return evicted, fmt.Errorf("store: writing the eviction record for conversation %s: %w", id, err)
		}
		s.foldOut(canon.ID)
		// Logged loudly and specifically: the deliberate collection is visible in
		// the operator's log, naming the id, when it was collected and why
		// (invariant 6, "every discard logged").
		s.log.Info("EVICTED an idle conversation and its membership: no activity for longer than the idle TTL, so it was durably collected. A subsequent send to this id is an ordinary unknown-id 404",
			"conversation_id", canon.ID, "evicted_at", canon.EvictedAt.Format(time.RFC3339Nano), "reason", canon.Reason, "idle_ttl", MaxConversationIdle.String())
		evicted = append(evicted, canon.ID)
	}
	return evicted, nil
}

// Get returns the retained conversation record for id, and whether it exists.
// The returned record is a deep copy of the recipient slice, so a caller cannot
// reach into the serving copy.
func (s *ConversationStore) Get(id string) (ConversationRecord, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return ConversationRecord{}, false
	}
	return copyConversation(r), true
}

// ListForParticipant returns the retained conversations the given principal
// participates in — those where principal is the Creator OR one of the current
// Recipients (CONV-LIST-CLI). It is PARTICIPANT-SCOPED: a conversation the
// principal is not in is never returned, counted or otherwise revealed, so this
// is not a roster or existence oracle over other agents' conversations
// (invariant 3 — the caller only ever learns about its own membership).
//
// Each returned record is a deep copy of its recipient slice (copyConversation),
// so a caller cannot reach into the serving copy. principal is compared verbatim
// against the fully-qualified ids the records hold (invariant 2); an empty
// principal matches nothing, because a valid conversation carries no empty member.
//
// The result order is UNSPECIFIED (Go map iteration order) and the caller must
// not depend on it; the CLI sorts for a stable human table.
func (s *ConversationStore) ListForParticipant(principal string) []ConversationRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []ConversationRecord
	for _, rec := range s.records {
		if principal == "" {
			continue
		}
		if rec.Creator == principal || containsRecipient(rec.Recipients, principal) {
			out = append(out, copyConversation(rec))
		}
	}
	return out
}

// containsRecipient reports whether want is in the recipient slice. A tiny local
// helper so ListForParticipant does not depend on a slices package the pinned Go
// version may predate (invariant 8, stdlib-first).
func containsRecipient(recipients []string, want string) bool {
	for _, r := range recipients {
		if r == want {
			return true
		}
	}
	return false
}

// Len reports the number of retained conversations.
func (s *ConversationStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.records)
}

// copyConversation deep-copies the one slice a record carries out of the store,
// so a caller cannot mutate a slice the store still believes it holds.
func copyConversation(r ConversationRecord) ConversationRecord {
	out := r
	out.Recipients = append([]string(nil), r.Recipients...)
	return out
}

// conversationsEqual reports whether two records are field-for-field identical,
// used only to decide whether an id collision on replay is a benign duplicate or
// a genuine divergence worth logging.
func conversationsEqual(a, b ConversationRecord) bool {
	if a.ID != b.ID || a.Creator != b.Creator || a.Name != b.Name || !a.CreatedAt.Equal(b.CreatedAt) {
		return false
	}
	if len(a.Recipients) != len(b.Recipients) {
		return false
	}
	for i := range a.Recipients {
		if a.Recipients[i] != b.Recipients[i] {
			return false
		}
	}
	return true
}
