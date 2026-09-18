package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// ConversationMemberRecordKind is the wal.Entry.Kind discriminator for a durable
// conversation MEMBERSHIP-CHANGE record (CONV-MEMBER-CHANGE).
//
// It is the EXACT reserved string "convmember": the `wal-entry-kind` namespace
// holds value 4 = "convmember" (reserved 2026-08-15, spec-keeper), alongside
// 1 = "message", 2 = "seqfloor" and 3 = "conversation". Like ConversationRecordKind
// it is a FREE-FORM application discriminator riding inside the EXISTING
// TypePrepare/TypeCommit WAL frames, so no numeric `record-type` reservation is
// needed and internal/wal/format.go's Type enum is untouched (DECISIONS.md
// 2026-08-28, CONTRACTS-ONDISK.md).
const ConversationMemberRecordKind = "convmember"

// conversationMemberRecordVersion is the schema version of the durable
// membership-change record, checked on decode exactly as
// conversationRecordVersion is: a record from a future version is REFUSED rather
// than read with today's field meanings.
const conversationMemberRecordVersion = 1

// ErrConversationNotFound reports that a membership change named a conversation
// this bus does not hold. It is a single sentinel so the httpapi layer can map it
// — together with ErrConversationNotCreator — to the SAME leak-less 404 the send
// route uses, so a non-participant cannot tell "no such conversation" from "you
// may not touch it".
var ErrConversationNotFound = errors.New("store: no such conversation")

// ErrConversationNotCreator reports that the authenticated principal is not the
// conversation's creator (CONV-AUTHZ-CREATOR). Only the creator may change the
// recipient list; the ADMIN arm is BLOCKED (CONV-AUTHZ-ADMIN, INVMINT-2: this
// system has no non-agent operator principal yet), so this fails CLOSED. The
// error text names the not-yet-available admin path so "or an admin" does not
// become a silent divergence from what the operator asked for. The httpapi layer
// maps it to the SAME 404 as ErrConversationNotFound so authz does not leak the
// conversation's existence.
var ErrConversationNotCreator = errors.New("store: only the conversation creator may change its recipient list (the admin path is not yet available: CONV-AUTHZ-ADMIN is blocked on INVMINT-2, there being no operator principal in this system today)")

// ErrConversationChangeEventTooLarge reports that the UNION of the old and new
// membership — the recipient set the one-final-message change event must reach
// (CONV-MEMBER-CHANGE) — exceeds store.MaxRecipients and so cannot be delivered
// as a single durable message. The httpapi layer maps it to a 400, the same
// posture the send route takes when a conversation's membership exceeds the
// per-message recipient bound.
var ErrConversationChangeEventTooLarge = errors.New("store: the membership-change event's recipient set (old members plus new members) exceeds the per-message recipient bound")

// conversationMemberRecord is ONE durable membership change: it supersedes a
// conversation's recipient list. It carries METADATA AND ROUTING ONLY
// (invariant 6): the target conversation id, the creator who authorised the
// change (fully qualified, invariant 2), the new bounded recipient list, and a
// changed-at timestamp. It holds NO message content.
//
// # THERE IS DELIBERATELY NO join_pos FIELD, AND THE Seq/Pos/OriginMessageID
// # CONFLATION IS NAMED HERE SO THE NEXT READER DOES NOT RE-MAKE IT
//
// The JOIN POINT of the members this change adds is a delivery POSITION, and a
// position is store.Message.Pos — the wal.Committed.CommitIndex of the entry that
// made it durable (internal/store/message.go:143) — NEVER store.Message.Seq (the
// pre-assigned signed IDENTITY, not a position) and NEVER OriginMessageID (a
// correlation key, inert in every ordering/cursor/retention decision). Writing a
// join_pos INTO this record would be the exact mistake message.go:437 forbids for
// Message.Pos: "writing it INTO that entry would record a fact the entry's own
// location already states — and would create a second copy free to disagree with
// the first." The join point IS this record's commit index, derived by location
// on both the live and the recovery paths, surviving restart with no on-disk
// format field. And it needs no filtering machinery: a conversation send resolves
// CURRENT membership at send time and freezes a per-message recipient set, so a
// member added by this change is simply ABSENT from the recipient set of every
// message committed before it (no backfill), and a member removed by it is absent
// from every message committed after it. The one exception is the change event
// itself, which is delivered to the UNION of old and new membership so a removed
// member gets exactly one final message.
//
// # THE MEMBERSHIP ASYMMETRY, stated in code as CONV-JOINPOINT requires
//
// Joining is EXCLUSIVE of prior history (no backfill: an added member sees
// nothing committed before this record). Leaving is INCLUSIVE of exactly one
// subsequent message (the change event announcing the removal, and then nothing).
// Both are off-by-one hazards in OPPOSITE directions and a naive membership check
// gets each one wrong.
type conversationMemberRecord struct {
	ConversationID string
	Creator        string
	Recipients     []string
	ChangedAt      time.Time
}

type conversationMemberRecordJSON struct {
	Version        int      `json:"record_version"`
	ConversationID string   `json:"conversation_id"`
	Creator        string   `json:"creator"`
	Recipients     []string `json:"recipients"`
	ChangedAt      string   `json:"changed_at"`
}

// validate is the single definition of a well-formed membership-change record,
// called by Encode (construction) and DecodeConversationMemberRecord (disk), so
// the two paths cannot get inconsistent — the same dual enforcement the
// conversation record uses.
func (r conversationMemberRecord) validate() error {
	if err := validateConversationID(r.ConversationID); err != nil {
		return err
	}
	if err := validateConversationAgentID("creator", r.Creator); err != nil {
		return err
	}
	if len(r.Recipients) == 0 {
		return fmt.Errorf("%w: a conversation has at least one recipient", ErrInvalidConversation)
	}
	if len(r.Recipients) > MaxConversationRecipients {
		return fmt.Errorf("%w: %d recipients, the limit is %d", ErrInvalidConversation, len(r.Recipients), MaxConversationRecipients)
	}
	seen := make(map[string]struct{}, len(r.Recipients))
	for _, rcpt := range r.Recipients {
		if err := validateConversationAgentID("recipient", rcpt); err != nil {
			return err
		}
		if _, dup := seen[rcpt]; dup {
			return fmt.Errorf("%w: recipient %q appears more than once; a membership list names each agent at most once", ErrInvalidConversation, elideConv(rcpt))
		}
		seen[rcpt] = struct{}{}
	}
	if r.ChangedAt.IsZero() {
		return fmt.Errorf("%w: changed_at is required", ErrInvalidConversation)
	}
	return nil
}

// Encode produces the canonical durable bytes, validating FIRST so this package
// can never write a record it would refuse to replay.
func (r conversationMemberRecord) Encode() (json.RawMessage, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	j := conversationMemberRecordJSON{
		Version:        conversationMemberRecordVersion,
		ConversationID: r.ConversationID,
		Creator:        r.Creator,
		Recipients:     r.Recipients,
		ChangedAt:      r.ChangedAt.UTC().Format(time.RFC3339Nano),
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(j); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConversation, err)
	}
	return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// DecodeConversationMemberRecord parses a membership-change record read back off
// disk. It is STRICT exactly as DecodeConversationRecord is: unknown fields
// refused, trailing data refused, every field re-validated (invariant 1 — a
// decoded record is untrusted input).
func DecodeConversationMemberRecord(b []byte) (conversationMemberRecord, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var j conversationMemberRecordJSON
	if err := dec.Decode(&j); err != nil {
		return conversationMemberRecord{}, fmt.Errorf("%w: %s", ErrInvalidConversation, elideConv(err.Error()))
	}
	if dec.More() {
		return conversationMemberRecord{}, fmt.Errorf("%w: trailing data after the record", ErrInvalidConversation)
	}
	if j.Version != conversationMemberRecordVersion {
		return conversationMemberRecord{}, fmt.Errorf("%w: record_version %d is not %d; a record from another schema version is REFUSED rather than read with this version's field meanings", ErrInvalidConversation, j.Version, conversationMemberRecordVersion)
	}
	changedAt, err := parseConversationTime("changed_at", j.ChangedAt)
	if err != nil {
		return conversationMemberRecord{}, err
	}
	r := conversationMemberRecord{
		ConversationID: j.ConversationID,
		Creator:        j.Creator,
		Recipients:     j.Recipients,
		ChangedAt:      changedAt,
	}
	if err := r.validate(); err != nil {
		return conversationMemberRecord{}, err
	}
	return r, nil
}

// canonicalConversationMember returns the record as it will be read back off
// disk together with those bytes, so a live apply and a replayed apply are
// byte-for-byte identical — the same anti-drift discipline canonicalConversation
// uses.
func canonicalConversationMember(r conversationMemberRecord) (conversationMemberRecord, json.RawMessage, error) {
	body, err := r.Encode()
	if err != nil {
		return conversationMemberRecord{}, nil, err
	}
	back, err := DecodeConversationMemberRecord(body)
	if err != nil {
		return conversationMemberRecord{}, nil, err
	}
	return back, body, nil
}

// ConversationEventPublisher publishes the one-final-message change event to a
// resolved recipient set and returns nil once it is DURABLE. It is supplied by
// the httpapi layer (which owns the hub); ChangeMembership invokes it, under
// createMu, BEFORE the convmember record is made durable.
//
// # WHY PUBLISH BEFORE THE STATE CHANGE, NOT AFTER
//
// The membership change's idempotency key is remembered ONLY in the convmember
// wal.Entry, which is written AFTER this callback returns. So the key becomes
// durable only once the change event is already durable — closing the gap where a
// crash between the two writes would leave a retry seeing OutcomeRetry (key
// remembered) yet the event never delivered. And on the OutcomeNew path the
// membership has NOT changed yet, so the union this callback is handed
// (old members ∪ new members) is reproducible on a retry: the hub's own
// idempotency then replays the ORIGINAL change event rather than delivering a
// second (CONV-IDEM case 3). A full-success retry never reaches this callback at
// all — it short-circuits on OutcomeRetry.
type ConversationEventPublisher func(union []string) error

// conversationMemberChangeFingerprint is the payload fingerprint CONV-IDEM turns
// on: two membership changes with the SAME key are a legitimate retry when their
// fingerprints match and a protocol violation when they do not. The payload is
// the target conversation id then each new recipient in the ORDER SUPPLIED, every
// field length-prefixed by ComputeFingerprint so field boundaries are
// unambiguous.
func conversationMemberChangeFingerprint(conversationID string, recipients []string) idem.Fingerprint {
	fields := make([][]byte, 0, 1+len(recipients))
	fields = append(fields, []byte(conversationID))
	for _, r := range recipients {
		fields = append(fields, []byte(r))
	}
	return idem.ComputeFingerprint(fields...)
}

// ChangeMembership changes a conversation's recipient list (CONV-MEMBER-CHANGE),
// creator-only (CONV-AUTHZ-CREATOR), idempotently (CONV-IDEM), delivering exactly
// one final change event to every current recipient AND to each removed one, then
// nothing more to the removed.
//
// creator is the fully-qualified AUTHENTICATED principal (invariant 2), derived
// by the caller from the session and never from a request field (invariant 1). It
// is compared FULLY QUALIFIED against the durably-recorded creator: a bare or
// unqualified name, or "<bus>.planner-4" where "<bus>.planner-3" created it, is
// refused.
//
// publish delivers the change event to the UNION of old and new membership. It is
// called under createMu, BEFORE the convmember record is made durable — see
// ConversationEventPublisher for the ordering argument.
//
// The three cases of invariant 10, NOT collapsed:
//   - same key + SAME payload -> LEGITIMATE RETRY: returns the current record and
//     replayed=true; changes nothing, delivers nothing again. Does NOT disconnect.
//   - same key + DIFFERENT payload -> PROTOCOL VIOLATION: ErrConversationKeyReused;
//     changes nothing. Does NOT disconnect (the key is the caller's own).
//   - never seen -> a fresh change: publish the event, then durably apply.
//
// No disconnect is added here, per invariant 10's two questions: a merely buggy
// client can reach the key-reuse path, and a change RPC carries one principal's
// traffic (the authenticated creator).
//
// It returns only once the membership change is on stable storage (invariant 4).
// createMu serialises the whole orchestration — lookup, authz, publish, write,
// remember — so two concurrent changes under one key cannot both publish.
func (s *ConversationStore) ChangeMembership(creator, conversationID string, newRecipients []string, idemKey string, publish ConversationEventPublisher) (ConversationRecord, bool, error) {
	sc, err := idem.NewAgentScope(creator, idem.OpConversationMemberChange, idemKey)
	if err != nil {
		return ConversationRecord{}, false, err
	}
	fp := conversationMemberChangeFingerprint(conversationID, newRecipients)

	s.createMu.Lock()
	defer s.createMu.Unlock()

	durable := s.durableLog()
	if durable == nil {
		return ConversationRecord{}, false, ErrConversationNotDurable
	}

	cur, ok := s.Get(conversationID)
	if !ok {
		return ConversationRecord{}, false, fmt.Errorf("%w: %s", ErrConversationNotFound, conversationID)
	}
	// Creator-only, FULLY QUALIFIED (invariant 2). The recorded creator is the
	// server-authoritative one; the authenticated principal must equal it exactly.
	if cur.Creator != creator {
		return ConversationRecord{}, false, ErrConversationNotCreator
	}

	prev, outcome := s.idem.Lookup(sc, fp)
	switch outcome {
	case idem.OutcomeViolation:
		return ConversationRecord{}, false, fmt.Errorf("%w: key %q was already applied to a different membership change on this conversation", ErrConversationKeyReused, idemKey)
	case idem.OutcomeRetry:
		// A legitimate retry: return the CURRENT record, deliver nothing again. The
		// change event was made durable before this key was remembered, so a
		// remembered key proves the event is durable.
		id, derr := decodeConversationResult(prev.Result)
		if derr != nil {
			return ConversationRecord{}, false, fmt.Errorf("store: replaying the original membership change for idempotency key %q: %w", idemKey, derr)
		}
		rec, ok := s.Get(id)
		if !ok {
			return ConversationRecord{}, false, fmt.Errorf("store: the applied-key table names conversation %s for key %q but the conversation is not in the serving copy", id, idemKey)
		}
		return rec, true, nil
	}

	// OutcomeNew. Admit against the applied-key bounds before anything is published
	// or written.
	if err := s.idem.Admit(sc); err != nil {
		return ConversationRecord{}, false, err
	}

	// Build and validate the new membership record. Canonicalisation refuses a
	// malformed or duplicate recipient here, with nothing published or written.
	memberRec := conversationMemberRecord{
		ConversationID: conversationID,
		Creator:        creator,
		Recipients:     append([]string(nil), newRecipients...),
		ChangedAt:      s.now().UTC(),
	}
	canonMember, memberBody, err := canonicalConversationMember(memberRec)
	if err != nil {
		return ConversationRecord{}, false, err
	}

	// The change-event recipient set: the UNION of old and new membership so a
	// REMOVED participant (in old, not new) still gets exactly one final message.
	// The obvious ordering — apply the change, then look up current members, then
	// deliver — would deliver to everyone EXCEPT the removed; delivering to the
	// union is what avoids that (CONV-MEMBER-CHANGE).
	union := unionMembers(conversationMembersOf(cur.Creator, cur.Recipients), conversationMembersOf(canonMember.Creator, canonMember.Recipients))
	if len(union) > MaxRecipients {
		return ConversationRecord{}, false, fmt.Errorf("%w: %d recipients (old members plus new members), the limit is %d", ErrConversationChangeEventTooLarge, len(union), MaxRecipients)
	}

	// PUBLISH THE CHANGE EVENT FIRST, durable, then apply the membership change.
	// See ConversationEventPublisher for why this ordering is what makes a retry
	// idempotent in EFFECT.
	if err := publish(union); err != nil {
		// Nothing applied, nothing remembered — retryable.
		return ConversationRecord{}, false, err
	}

	// THE DURABLE STATE CHANGE. Body and Idem ride in ONE two-phase transaction so
	// the applied key becomes durable when — and only when — the membership change
	// does, in one fsync, and the join point (this entry's commit index) is
	// established atomically with the change (CONV-JOINPOINT).
	result, err := encodeConversationResult(conversationID)
	if err != nil {
		return ConversationRecord{}, false, fmt.Errorf("store: encoding the applied-key result for membership change on %s: %w", conversationID, err)
	}
	idemRecord := idem.Record{
		Agent:       creator,
		Op:          idem.OpConversationMemberChange,
		Key:         idemKey,
		Fingerprint: fp,
		Result:      result,
		CommittedAt: canonMember.ChangedAt,
	}
	encodedIdem, err := idemRecord.Encode()
	if err != nil {
		return ConversationRecord{}, false, fmt.Errorf("store: encoding the applied-key record for membership change on %s: %w", conversationID, err)
	}

	if _, err := durable.Write(wal.Entry{Kind: ConversationMemberRecordKind, Body: memberBody, Idem: encodedIdem}); err != nil {
		return ConversationRecord{}, false, fmt.Errorf("store: writing the membership-change record for %s: %w", conversationID, err)
	}

	// Reflect the already-durable state into memory. applyMemberChange and Remember
	// are idempotent on an already-present entry, so if this Store is ALSO the wal
	// applier (Write called Apply above), these are no-ops rather than double
	// applies.
	s.applyMemberChange(canonMember)
	if err := s.idem.Remember(idemRecord); err != nil {
		s.log.Error("a committed membership change's applied-key record could not be remembered, so a retry of its key would re-publish the change event and re-apply the change",
			"conversation_id", conversationID, "creator", creator, "err", err)
		return ConversationRecord{}, false, fmt.Errorf("store: remembering the applied-key record for membership change on %s: %w", conversationID, err)
	}

	updated, _ := s.Get(conversationID)
	return updated, false, nil
}

// applyMemberChange folds a membership change into the serving copy: it replaces
// the target conversation's recipient list. It is idempotent — re-applying the
// same change yields the same recipients — so a live apply after the durable
// write and a replay apply converge. A change for an unknown conversation is
// logged loudly and dropped (invariant 6): the create record precedes its
// membership changes in the append-only log, so on ordered replay the
// conversation is always present; its absence is a server bug or a tampered log.
func (s *ConversationStore) applyMemberChange(r conversationMemberRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[r.ConversationID]
	if !ok {
		s.log.Error("DISCARDING a conversation membership change for an id the serving copy does not hold; the create record precedes its changes in the append-only log, so this is a server bug or a tampered log (invariant 6)",
			"conversation_id", r.ConversationID)
		return
	}
	rec.Recipients = append([]string(nil), r.Recipients...)
	s.records[r.ConversationID] = rec
	// A membership change is DURABLE activity: it RESETS the idle clock
	// (CONV-EXPIRY-SWEEP). Re-applied in commit order on replay, so the
	// last-activity projection is rebuilt to the same max after a restart.
	s.touchActivityLocked(r.ConversationID, r.ChangedAt)
}

// conversationMembersOf is the membership set of a (creator, recipients) pair:
// the creator plus the recipients, de-duplicated, creator first. It is the store
// mirror of httpapi.conversationMembers, kept here so ChangeMembership can compute
// the change-event union without importing the httpapi layer.
func conversationMembersOf(creator string, recipients []string) []string {
	out := make([]string, 0, len(recipients)+1)
	seen := make(map[string]struct{}, len(recipients)+1)
	add := func(id string) {
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	add(creator)
	for _, r := range recipients {
		add(r)
	}
	return out
}

// unionMembers returns the de-duplicated union of two membership sets, preserving
// first-seen order with the first set's order taking precedence. It is the
// change-event recipient set: old members ∪ new members, so a removed member (in
// old, not new) and an added member (in new, not old) both receive the event.
func unionMembers(oldMembers, newMembers []string) []string {
	out := make([]string, 0, len(oldMembers)+len(newMembers))
	seen := make(map[string]struct{}, len(oldMembers)+len(newMembers))
	add := func(id string) {
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	for _, id := range oldMembers {
		add(id)
	}
	for _, id := range newMembers {
		add(id)
	}
	return out
}
