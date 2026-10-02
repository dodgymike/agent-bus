package hub

// AUTH-11 — the roster re-check that runs UNDER THE WAL'S TRANSACTION LOCK.
//
// # The defect this closes
//
// publish checks the roster (sender and recipients) before it takes writeMu,
// and a leave (auth.WALRoster.Remove, driven by POST /v1/leave) does not take
// writeMu at all. So a send could pass the roster check, the sender (or a
// local recipient) could then leave — tombstone prepared, committed, fsynced,
// applied, and POST /v1/leave answered 200 — and the send would then be written
// and acknowledged anyway: a message durably accepted from an agent that had
// already left. Re-checking under writeMu would only narrow that window, because
// the leave still does not take writeMu.
//
// # Why the WAL lock, and not a new lock
//
// The send and the leave write through ONE wal.Log, and its transaction lock
// (wal.Log.mu, held from Begin to Commit/Abort) is the only lock both of them
// take. A leave's tombstone is APPLIED — the agent removed from the in-memory
// roster — inside Txn.Commit, before that lock is released. So once Begin has
// returned and this goroutine holds the lock:
//
//   - every leave that has been acknowledged is already reflected in the
//     roster this re-check reads; and
//   - no leave can commit until this transaction is resolved.
//
// If the re-check passes, the message's commit record precedes any later
// tombstone in the log and the leave is acknowledged after the send: the send
// happened first. If it fails, the transaction is ABORTED and the send is
// refused. There is no third order. No new lock is introduced, and the lock is
// not held any longer than Write already held it.
//
// # What a refusal costs, on disk
//
// The prepare has already been fsynced when the re-check runs, so a refused
// send leaves a PREPARE followed by an ABORT record in the WAL — a resolved
// transaction that replay skips and counts as Recovered.Aborted. Nothing is
// COMMITTED: no message, no applied-key record (it rides in the same prepare),
// and no audit record (the audit append happens in Commit, never in Begin). A
// crash between the prepare and the abort leaves a dangling prepare, which
// recovery discards as uncommitted; TestSendAdmissionRefusalCrash kills the
// process at exactly that point. Only a send that RACED a leave pays this: the
// pre-check outside the lock still refuses every send from an agent that had
// already left, writing nothing.
//
// # Lock order
//
// wal.Log.mu -> the roster's own lock. That edge already existed — the roster's
// Apply runs inside Txn.Commit under wal.Log.mu — and it is safe for the same
// reason: the roster lock is a leaf. auth.WALRoster holds its map lock only
// across map operations and never calls into the wal or the hub while holding
// it; its writeMu (held across its own wal.Write) is NOT taken by Get, which is
// all a lookup reaches. A RosterSource implementation must keep Lookup a leaf:
// one that took a lock held across a wal write would deadlock here.
//
// # The refusal is the same refusal, and nobody is disconnected
//
// A racing sender gets ErrUnknownSender (HTTP 403 "sender is not enrolled on
// this bus") and a racing local recipient gets ErrUnknownRecipient (HTTP 404),
// with the same text the pre-check produces — the answer a send issued just
// after the leave gets. Neither path disconnects (invariant 10): a client whose
// send raced its own leave is buggy at worst, never hostile.

import (
	"fmt"
	"strings"

	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// txnLog is the two-phase seam of *wal.Log that writeAdmitted needs: Begin
// returns holding the log's transaction lock, and the returned Txn is resolved
// by exactly one Commit or Abort.
type txnLog interface {
	Begin(wal.Entry) (*wal.Txn, error)
}

// The production DurableLog must take the transactional path. If *wal.Log ever
// stops satisfying txnLog this fails to compile, rather than silently falling
// back to the narrowed check below.
var _ txnLog = (*wal.Log)(nil)

// admissionAbortReason is written into the WAL's abort record. Fixed text: no
// client-supplied value reaches the durable log through it.
const admissionAbortReason = "hub: admission re-check under the log lock refused the message (sender or a local recipient left the roster after the pre-check)"

// writeAdmitted durably writes e the way h.durable.Write does, except that
// admit runs while the wal's transaction lock is held, after the prepare and
// before the commit. If admit refuses, the transaction is aborted and the
// refusal is returned as refused; err is then nil. Neither is acknowledged as
// accepted.
//
// Caller must hold writeMu.
//
// h.durable is GUARANTEED to implement txnLog here: Open (hub.go) refuses any
// non-nil Durable that lacks Begin, with NO exception (AUTH-14), and a nil
// h.durable never reaches this method — publish and IngestRelayed both refuse
// with ErrNotDurable first. Reaching the type-assertion failure below is
// therefore a PROGRAMMING ERROR, not a legitimate narrower-but-safe path to
// run: it means Open's guarantee was bypassed somehow (h.durable is set only
// from Options.Durable, once, at Open). It panics rather than silently
// re-opening the send-vs-leave race AUTH-11 closed, which is what running the
// pre-AUTH-14 check-then-write fallback here would do.
func (h *Hub) writeAdmitted(e wal.Entry, admit func() error) (c wal.Committed, refused error, err error) {
	tl, ok := h.durable.(txnLog)
	if !ok {
		panic("hub: internal: writeAdmitted called with a Durable that does not implement txnLog; Open should have refused this at startup (AUTH-14) — h.durable must never be set to anything but a Durable with Begin")
	}

	txn, err := tl.Begin(e)
	if err != nil {
		return wal.Committed{}, nil, err
	}
	if refused := runAdmit(admit); refused != nil {
		if abortErr := txn.Abort(admissionAbortReason); abortErr != nil {
			// The prepare stays dangling; recovery discards it as uncommitted, so
			// the message is still not accepted. The refusal stands, and the abort
			// failure is reported where an operator will see it.
			h.log.Error("an admission refusal could not write its WAL abort record; the prepare is left dangling and recovery will discard it",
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

// runAdmit runs admit and converts a panic into a refusal. It exists because
// admit runs while the wal's transaction lock is held: a panic escaping here
// would leave that lock held for ever and stop every durable write on the bus.
func runAdmit(admit func() error) (refused error) {
	defer func() {
		if p := recover(); p != nil {
			refused = fmt.Errorf("hub: internal: the admission re-check panicked: %v", p)
		}
	}()
	return admit()
}

// recheckAdmission repeats publish's roster checks for the parties a LEAVE can
// remove: a local sender, and every recipient in this bus's own namespace
// (local or relayed). It must produce the same sentinel and the same text as
// the pre-check, so a send that raced a leave is indistinguishable from one
// issued after it.
//
// A recipient in another bus's namespace is not re-checked: no local leave can
// change whether it is routable, and relay routing is not this task's window.
func (h *Hub) recheckAdmission(req publishRequest) error {
	if !req.relayed && !h.Enrolled(req.sender) {
		return fmt.Errorf("%w: %q", ErrUnknownSender, req.sender)
	}
	for _, r := range req.recipients {
		bus, _, _, err := ids.ParseAgentID(r)
		if err != nil || !strings.EqualFold(bus, h.busID) {
			// Malformed ids were refused by the pre-check; a foreign id is not ours
			// to re-check.
			continue
		}
		if h.Enrolled(r) {
			continue
		}
		switch {
		case req.relayed:
			return fmt.Errorf("%w: %q claims this bus's namespace but this bus's roster does not hold it; nothing was committed", ErrUnknownRecipient, r)
		case h.router == nil:
			return fmt.Errorf("%w: %q is not enrolled on this bus", ErrUnknownRecipient, r)
		default:
			return fmt.Errorf("%w: %q is not enrolled on this bus and no peer bus advertises it", ErrUnknownRecipient, r)
		}
	}
	return nil
}
