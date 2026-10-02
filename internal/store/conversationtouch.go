package store

import (
	"bytes"

	"github.com/dodgymike/agent-bus/internal/wal"
)

// conversationIDKey is the JSON key Record.ConversationID is encoded under
// (message.go, `json:"conversation_id,omitempty"`). applyMessageTouch uses it as
// a cheap prefilter before decoding a message record.
var conversationIDKey = []byte(`"conversation_id"`)

// applyMessageTouch raises a conversation's last-activity instant from one
// committed MESSAGE record (store.RecordKind) that carries its conversation_id
// (CONV-EXPIRY-SWEEP-FU-SEND-TOUCH).
//
// # NO NEW RECORD, NO NEW FSYNC
//
// The touch is folded into the EXISTING durable message record (operator ruling
// 2026-10-02). This store reads the "message" kind through the multiplexer as a
// SECONDARY reader; the hub owns the kind and replays it through its own pass.
// Because the touch is derived from the message record, it is durable exactly
// when the message is, and replay reconstructs it in commit order (invariant 5).
//
// # IT NEVER RETURNS AN ERROR
//
// For the same reason Apply does not: an error from an applier whose COMMIT
// record is already durable poisons the whole log with wal.ErrDiverged. Every
// "no touch" outcome returns nil.
//
// # IT RECOVERS NO APPLIED-KEY RECORD
//
// A message entry's Idem record belongs to the hub's applied-key table, not to
// this store's. It is deliberately ignored here.
func (s *ConversationStore) applyMessageTouch(c wal.Committed) error {
	// Cheap prefilter. Record.ConversationID is `omitempty`, so an ordinary send
	// never carries the key and is skipped without a decode. A false positive
	// (the bytes appear elsewhere in the record) only costs a full decode below.
	// The record is produced by this package's encoder under the log's MAC, so
	// the key is always spelled exactly this way when the field is set.
	if !bytes.Contains(c.Entry.Body, conversationIDKey) {
		return nil
	}
	// Decode is the ONE message decoder, so a touch happens only for a record the
	// hub would also accept as a message. A record that fails it is logged at
	// DEBUG only: the hub owns message-record discards and already logs each one
	// at ERROR on its replay pass (internal/hub/hub.go, Hub.Apply). Logging it
	// again here would report the same discard twice.
	m, err := Decode(c.Entry.Body)
	if err != nil {
		s.log.Debug("conversation idle clock: not touched by a message record that does not decode; the hub reports the discard",
			"prepare_index", c.PrepareIndex, "commit_index", c.CommitIndex, "err", err)
		return nil
	}
	if m.ConversationID == "" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[m.ConversationID]
	if !ok {
		// Unknown, already evicted, or a peer-tracked conversation this bus does
		// not hold. Nothing to keep alive.
		s.log.Debug("conversation idle clock: message names a conversation not in this bus's table; not touched",
			"conversation_id", m.ConversationID, "sender", m.Sender, "commit_index", c.CommitIndex)
		return nil
	}
	// MEMBERSHIP GATE. The conversation_id is ADVISORY and UNSIGNED, and a
	// relayed message from a non-member can carry it, so a non-member must not be
	// able to keep someone else's conversation alive. Membership is evaluated
	// against the serving copy at this point in commit order, which is the same
	// on the live path and on replay because both apply in commit order.
	if m.Sender != rec.Creator && !containsRecipient(rec.Recipients, m.Sender) {
		s.log.Debug("conversation idle clock: message sender is not a member of the conversation it names; not touched",
			"conversation_id", m.ConversationID, "sender", m.Sender, "commit_index", c.CommitIndex)
		return nil
	}
	// SentAt is this bus's acceptance clock: the hub stamps h.now() at publish,
	// for relayed messages too. touchActivityLocked keeps the max and never
	// lowers it, so a future-dated SentAt can only EXTEND retention (the
	// fail-safe direction); it cannot cause a premature eviction.
	s.touchActivityLocked(m.ConversationID, m.SentAt)
	return nil
}
