package store

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"
)

// ConversationEvictKind is the wal.Entry.Kind discriminator for a durable
// conversation EVICTION record (CONV-EXPIRY-SWEEP).
//
// It is the EXACT reserved string "convevict": the `wal-entry-kind` namespace
// holds value 5 = "convevict" (reserved 2026-09-16, feature-runner), alongside
// 1 = "message", 2 = "seqfloor", 3 = "conversation" and 4 = "convmember"
// (reserved, unspent). Entry.Kind is a FREE-FORM application discriminator that
// sits INSIDE the prepare payload, above the framing layer — it is not a
// numbered frame type — so NO `record-type` reservation is needed for it and
// internal/wal/format.go's Type enum is untouched. The eviction record rides
// inside the EXISTING TypePrepare/TypeCommit WAL frames exactly as the
// conversation record does.
//
// # WHY EVICTION IS A DURABLE RECORD RATHER THAN AN IN-PLACE DELETE
//
// The log is append-only (invariant 5/6): there is no in-place edit and no
// truncation of committed history. To remove a conversation DURABLY the store
// appends a tombstone naming the id; on recovery, replaying the create and then
// the eviction in commit order yields a serving copy with the id ABSENT — a
// prefix of accepted history (invariant 5). A crash between the create and the
// eviction commit yields the id still PRESENT (retained, not half-evicted); a
// crash after the eviction commit yields it absent. There is no torn state
// either way. The evicted id is a random UUID and is NEVER reissued (invariant
// 1); the WAL index the tombstone consumes advances the sequence and never
// rewinds it.
const ConversationEvictKind = "convevict"

// conversationEvictRecordVersion is the schema version of the durable eviction
// record. It is written and CHECKED on decode: a record from a future version is
// REFUSED rather than read with today's field meanings, the same posture the
// conversation record and every other durable record in this package take.
const conversationEvictRecordVersion = 1

// ConversationEvictReasonIdle is the only eviction reason today: the conversation
// was idle (no send, no membership change) longer than MaxConversationIdle. It is
// a bounded, single-token string so an operator reading the log can see WHY a
// conversation was collected. It is validated on decode so a tampered record
// cannot carry an unbounded or control-bearing reason into a log line.
const ConversationEvictReasonIdle = "idle-ttl"

// maxConversationEvictReasonBytes bounds the reason token on the disk-decode
// path. It is small — the reason is a fixed vocabulary, not free text — so a
// record read back off a tampered log cannot choose how much text it injects.
const maxConversationEvictReasonBytes = 32

// ConversationEvictRecord is ONE durable eviction: the id collected, when this
// bus collected it, and why. It carries METADATA AND ROUTING ONLY (invariant 6)
// — an id, a timestamp and a bounded reason token — no message content.
type ConversationEvictRecord struct {
	// ID is the server-minted conversation id being evicted, "<bus-id>.<uuid-v4>"
	// (ruling 2, invariant 1). It is validated on both the construction and the
	// disk-decode paths, exactly as the conversation record's id is.
	ID string

	// EvictedAt is when this bus collected the conversation, by this bus's clock,
	// stored and read back in RFC3339Nano UTC.
	EvictedAt time.Time

	// Reason is the bounded single-token collection reason (ConversationEvictReasonIdle
	// today).
	Reason string
}

// conversationEvictRecordJSON is the durable shape: compact, no HTML escaping,
// the timestamp RFC3339Nano in UTC — so an operator can read a tombstone straight
// out of the WAL with `head -c` and a JSON pretty-printer.
type conversationEvictRecordJSON struct {
	Version   int    `json:"record_version"`
	ID        string `json:"conversation_id"`
	EvictedAt string `json:"evicted_at"`
	Reason    string `json:"reason"`
}

// validate is the single definition of a well-formed eviction record, called by
// Encode (construction) and DecodeConversationEvictRecord (disk). It reuses the
// conversation id validator so a tombstone can never name an id the conversation
// record itself would refuse.
func (r ConversationEvictRecord) validate() error {
	if err := validateConversationID(r.ID); err != nil {
		return err
	}
	if r.EvictedAt.IsZero() {
		return fmt.Errorf("%w: evicted_at is required (retention and audit are computed from it)", ErrInvalidConversation)
	}
	if err := validateConversationEvictReason(r.Reason); err != nil {
		return err
	}
	return nil
}

// validateConversationEvictReason bounds the reason token. Empty is refused (an
// eviction without a stated reason is not auditable); the value must be
// <= maxConversationEvictReasonBytes bytes and single-line printable, reusing the
// name charset rule so a control character cannot ride into an operator's log.
func validateConversationEvictReason(reason string) error {
	if reason == "" {
		return fmt.Errorf("%w: eviction reason is required", ErrInvalidConversation)
	}
	if len(reason) > maxConversationEvictReasonBytes {
		return fmt.Errorf("%w: eviction reason is %d bytes, over the %d-byte limit; it is refused, not truncated", ErrInvalidConversation, len(reason), maxConversationEvictReasonBytes)
	}
	for _, ru := range reason {
		if isDisallowedNameRune(ru) {
			return fmt.Errorf("%w: eviction reason carries a disallowed codepoint U+%04X; the reason must be a single-line printable token", ErrInvalidConversation, ru)
		}
	}
	return nil
}

// Encode produces the canonical durable bytes. It validates FIRST, so this
// package can never write a tombstone it would refuse to replay.
func (r ConversationEvictRecord) Encode() (json.RawMessage, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	j := conversationEvictRecordJSON{
		Version:   conversationEvictRecordVersion,
		ID:        r.ID,
		EvictedAt: r.EvictedAt.UTC().Format(time.RFC3339Nano),
		Reason:    r.Reason,
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(j); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConversation, err)
	}
	// Encoder.Encode terminates with a newline; the WAL carrier is
	// length-delimited and needs no terminator.
	return json.RawMessage(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))), nil
}

// DecodeConversationEvictRecord parses an eviction record read back off disk. It
// is STRICT in exactly the way DecodeConversationRecord is: unknown fields
// refused, trailing data refused, every field RE-VALIDATED. A tombstone read back
// from a tampered log with a malformed id, an unbounded reason or a future
// version is REFUSED here, not trusted.
func DecodeConversationEvictRecord(b []byte) (ConversationEvictRecord, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var j conversationEvictRecordJSON
	if err := dec.Decode(&j); err != nil {
		// ELIDED, not %v: encoding/json quotes the offending field name back
		// verbatim, so a damaged record with a huge unknown field would otherwise
		// produce a huge error string.
		return ConversationEvictRecord{}, fmt.Errorf("%w: %s", ErrInvalidConversation, elideConv(err.Error()))
	}
	if dec.More() {
		return ConversationEvictRecord{}, fmt.Errorf("%w: trailing data after the eviction record", ErrInvalidConversation)
	}
	if j.Version != conversationEvictRecordVersion {
		return ConversationEvictRecord{}, fmt.Errorf("%w: record_version %d is not %d; an eviction record from another schema version is REFUSED rather than read with this version's field meanings", ErrInvalidConversation, j.Version, conversationEvictRecordVersion)
	}
	evictedAt, err := parseConversationTime("evicted_at", j.EvictedAt)
	if err != nil {
		return ConversationEvictRecord{}, err
	}
	r := ConversationEvictRecord{
		ID:        j.ID,
		EvictedAt: evictedAt,
		Reason:    j.Reason,
	}
	if err := r.validate(); err != nil {
		return ConversationEvictRecord{}, err
	}
	return r, nil
}

// canonicalConversationEvict returns the eviction record as it will be read back
// off disk, together with those bytes. The write path folds out on THIS value's
// id, so a live apply and a replayed apply act on a byte-identical record — the
// same anti-drift discipline canonicalConversation uses.
func canonicalConversationEvict(r ConversationEvictRecord) (ConversationEvictRecord, json.RawMessage, error) {
	body, err := r.Encode()
	if err != nil {
		return ConversationEvictRecord{}, nil, err
	}
	back, err := DecodeConversationEvictRecord(body)
	if err != nil {
		return ConversationEvictRecord{}, nil, err
	}
	return back, body, nil
}
