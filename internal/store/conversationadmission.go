package store

// AUTH-16 — the creator enrolment re-check that runs UNDER THE WAL'S
// TRANSACTION LOCK on the conversation-create path.
//
// # The defect this closes
//
// POST /v1/leave commits the roster tombstone (auth.WALRoster.Remove) and only
// then drops the agent's sessions, and authMiddleware checks sessions, not the
// roster. A create authenticated before the drop, or already past the
// middleware, therefore reaches CreateIdempotent after the tombstone has
// committed. Before AUTH-16 nothing on this path checked enrolment, so the
// conversation and its applied-key record were committed and answered 201: a
// conversation durably created by an agent that had already left.
//
// # Why the WAL lock (the AUTH-11 argument, restated for this path)
//
// The create and the leave write through ONE wal.Log in production, and its
// transaction lock (held from Begin to Commit/Abort) is the only lock both take.
// The tombstone is APPLIED — the agent removed from the roster — inside
// Txn.Commit, before that lock is released. So once Begin has returned:
//
//   - every acknowledged leave is already visible to the re-check; and
//   - no leave can commit until this transaction is resolved.
//
// If the re-check passes, the conversation's commit precedes any later
// tombstone. If it fails, the transaction is ABORTED and the create refused.
// internal/hub/admission.go (AUTH-11) is the same construction for messages.
//
// # What a refusal costs on disk
//
// The prepare is fsynced before the re-check runs, so a refused create leaves a
// PREPARE followed by an ABORT: replay skips it and counts it as
// Recovered.Aborted. Nothing is committed: no conversation, no applied-key
// record (it rides in the same prepare). A crash between the prepare and the
// abort leaves a dangling prepare, which recovery discards as uncommitted. Only
// a create that RACED a leave pays this; the pre-check before createMu refuses
// every create from an agent that had already left and writes nothing.
//
// # Lock order
//
// createMu -> wal.Log.mu -> the roster's own lock. createMu -> wal.Log.mu
// already existed (Write held it). wal.Log.mu -> roster lock already existed
// (the roster's Apply runs inside Txn.Commit) and is safe because the roster
// lock is a leaf: the enrolled callback must not take a lock that is held
// across a wal write.

import (
	"errors"
	"fmt"

	"github.com/dodgymike/agent-bus/internal/wal"
)

// ErrConversationCreatorNotEnrolled reports that the authenticated creator is
// not on this bus's roster: it has left. The pre-check and the re-check under
// the WAL lock return it with the same text, so a create that raced the leave
// is indistinguishable from one issued after it. It does NOT disconnect
// (invariant 10): a client whose create raced its own leave is buggy at worst.
var ErrConversationCreatorNotEnrolled = errors.New("store: the conversation creator is not enrolled on this bus")

// conversationTxnLog is the two-phase seam of *wal.Log that writeAdmitted
// needs: Begin returns holding the log's transaction lock, and the returned Txn
// is resolved by exactly one Commit or Abort.
type conversationTxnLog interface {
	Begin(wal.Entry) (*wal.Txn, error)
}

// The production durable log must take the transactional path. If *wal.Log
// ever stops satisfying conversationTxnLog this fails to compile, rather than
// silently falling back to the narrowed check.
var _ conversationTxnLog = (*wal.Log)(nil)

// conversationAdmissionAbortReason is written into the WAL's abort record.
// Fixed text: no client-supplied value reaches the durable log through it.
const conversationAdmissionAbortReason = "store: admission re-check under the log lock refused the conversation create (the creator left the roster after the pre-check)"

// creatorAdmission returns the check both the pre-check and the re-check run,
// or nil when enrolled is nil (no roster to check against).
func creatorAdmission(creator string, enrolled func(string) bool) func() error {
	if enrolled == nil {
		return nil
	}
	return func() error {
		if !enrolled(creator) {
			return fmt.Errorf("%w: %q", ErrConversationCreatorNotEnrolled, creator)
		}
		return nil
	}
}

// writeAdmitted durably writes e the way durable.Write does, except that admit
// runs while the wal's transaction lock is held, after the prepare and before
// the commit. If admit refuses, the transaction is aborted and the refusal is
// returned as refused, with err nil. A nil admit is a plain Write.
//
// durable is GUARANTEED to implement conversationTxnLog here: Attach
// (conversationstore.go) refuses any ConversationDurableLog that lacks Begin,
// with NO exception (AUTH-17), and the durable argument comes only from
// s.durableLog(), which is set only from Attach. Reaching the type-assertion
// failure below is therefore a PROGRAMMING ERROR, not a legitimate
// narrower-but-safe path to run: it means Attach's guarantee was bypassed
// somehow. It panics rather than silently re-opening the create-vs-leave race
// AUTH-16 closed, which is what running the pre-AUTH-17 check-then-write
// fallback here would do.
func (s *ConversationStore) writeAdmitted(durable ConversationDurableLog, e wal.Entry, admit func() error) (c wal.Committed, refused error, err error) {
	if admit == nil {
		c, err = durable.Write(e)
		return c, nil, err
	}
	tl, ok := durable.(conversationTxnLog)
	if !ok {
		panic("store: internal: writeAdmitted called with a ConversationDurableLog that does not implement conversationTxnLog; Attach should have refused this at wiring time (AUTH-17) — s.durable must never be set to anything but a durable log with Begin")
	}

	txn, err := tl.Begin(e)
	if err != nil {
		return wal.Committed{}, nil, err
	}
	if refused := runConversationAdmit(admit); refused != nil {
		if abortErr := txn.Abort(conversationAdmissionAbortReason); abortErr != nil {
			// The prepare stays dangling; recovery discards it as uncommitted, so
			// the conversation is still not created. The refusal stands.
			s.log.Error("a conversation-create admission refusal could not write its WAL abort record; the prepare is left dangling and recovery will discard it",
				"prepare_index", txn.PrepareIndex(),
				"refusal", refused.Error(),
				"err", abortErr,
			)
		}
		return wal.Committed{}, refused, nil
	}
	c, err = txn.Commit()
	return c, nil, err
}

// runConversationAdmit runs admit and converts a panic into a refusal: admit
// runs while the wal's transaction lock is held, and a panic escaping here would
// leave that lock held and stop every durable write on the bus.
func runConversationAdmit(admit func() error) (refused error) {
	defer func() {
		if p := recover(); p != nil {
			refused = fmt.Errorf("store: internal: the conversation-create admission re-check panicked: %v", p)
		}
	}()
	return admit()
}
