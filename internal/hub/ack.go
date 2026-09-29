package hub

// ACK-6 — THE RECIPIENT DELIVERY ACKNOWLEDGEMENT BOUNDARY (ACK-CONTRACT.md §4).
//
// # THE RULING THIS FILE IMPLEMENTS, AND THE THREE REASONS BEHIND IT
//
// DELIVERY TO AN INBOX OR A POLL IS NOT RECIPIENT RECEIPT. Plane C — "the
// addressed agent's application received and accepted it" — is reached ONLY by
// the recipient calling AcknowledgeDelivery, and is NEVER inferred from a cursor
// advancing. That is ACK-1's ruling and this package must not undo it:
//
//  1. THE BUS CANNOT KNOW WHAT THE RECIPIENT KNOWS. The bus carries the sender's
//     signature as opaque bytes and never verifies it — "the BUS enforces SHAPE
//     and the RECIPIENT enforces AUTHENTICITY" (internal/store/message.go:260-270).
//     A bus that auto-ACKed on poll would assert, on the recipient's behalf, a
//     fact only the recipient can establish.
//  2. THERE IS NO SERVER-SIDE PER-RECIPIENT DELIVERY STATE TO DERIVE IT FROM, and
//     adding one is strictly MORE state than an explicit ACK. The cursor is an
//     opaque, client-held delivery position (cursor.go; the store that persists it
//     is on the CLIENT, client/cursorstore.go).
//  3. A POLL IS REPLAYABLE. Delivery is at-least-once and an unrecognised cursor
//     version is accepted and remapped to position 0 — one full replay of the
//     retained window. One message would produce many "receipts".
//
// THE ENFORCEMENT OF ALL THREE IS THE ABSENCE OF A CALL. Nothing on the read path
// (Since, Wait, HasVisibleAfter, DecodeCursor) touches this file, and
// TestRecipientAcknowledgementBoundary's "delivery to a poll is NOT receipt"
// subtest is what keeps that true. There is deliberately NO `polled` state and
// one must not be added — it would require exactly the per-(agent, message)
// table reason 2 refuses.
//
// # WHAT AUTHORISES A RECIPIENT ACK: THE ROW ITSELF, AND NOTHING ELSE
//
// ack.Store.Settle's doc states the obligation it cannot discharge:
//
//	"ACK-6 (agent surface) MUST prove the authenticated principal EQUALS
//	 recipient before calling. Without that, agent B can mark agent A's message
//	 refused."
//
// This file discharges it STRUCTURALLY rather than with a comparison:
// RecipientAckRequest.Recipient IS the authenticated principal, and it is the
// SECOND HALF OF THE LOOKUP KEY. The lifecycle record is keyed on (correlation
// key, recipient) from day one (§3.2), so an agent can only ever reach the row
// that names it. There is no request field for a recipient, so there is nothing
// for a caller to put another agent's id into — the same shape /v1/send uses when
// it attributes a message to the context principal and discards body.Sender.
//
// A row exists for (key, principal) if and only if this bus committed a message
// addressed to that principal under that key. So "was I addressed?" and "am I
// entitled to settle this?" are ONE question with ONE answer, and it is answered
// by a map lookup that cannot be talked out of it.
//
// # THIS BOUNDARY CONSULTS THE MESSAGE STORE ON EXACTLY ONE ARM (ACK-5 NARROWED IT)
//
// AMENDED IN PLACE, 2026-08-21, BY ACK-5. This section was headed "THIS
// BOUNDARY NEVER CONSULTS THE MESSAGE STORE, AND THAT IS A DECISION" and the
// absolute is no longer true: transitAck asks store.Store one routing question.
// The original decision is reproduced FIRST and in full, because it still
// governs every arm but the new one and it is the reason the narrowing is one
// arm wide. A stale absolute is more dangerous here than no comment, because it
// reads as freshly checked.
//
// ## THE ORIGINAL DECISION (ACK-6), WHICH STILL GOVERNS EVERY ROW
//
// Wherever a lifecycle row exists, the row is the authority and store.Store is
// not consulted at all — no settle, no duplicate label and no refusal below is
// conditioned on whether the MESSAGE is still held. The two retention regimes
// are different and the difference matters:
//
//   - A MESSAGE is retained for 1 day OR 1 GiB, whichever bites first
//     (store.go's retention defaults; CONTRACTS-HTTP.md "Retention"), so a busy
//     bus prunes message bodies long before a day has passed.
//   - A LIFECYCLE ROW is retained for ack.Retention (24h) from accepted_at.
//
// Requiring the MESSAGE to still be held would therefore make an ACK fail for a
// message the recipient demonstrably received and is holding a copy of, and
// would strand its sender's row non-terminal for the rest of the window. It
// would also add a second, differently-expiring answer to "were you addressed?"
// — and §3's "two fields that must agree are two fields that can disagree"
// applies to two TABLES with far more force.
//
// So an EXPIRED MESSAGE has two distinct meanings and this boundary answers both
// without asking the message store anything:
//
//   - the message body was pruned but the row is retained -> the ACK is accepted
//     normally. The recipient may ACK at its leisure.
//   - the row itself was swept (§11) -> ErrAckNotRetained, the uniform answer,
//     and NO ROW IS CREATED. `unknown` is a REPORTING value and must never come
//     back to be written (§8.1); resurrecting a row here would also let any
//     authenticated agent mint durable rows for keys it invented, which is both
//     an unbounded write amplifier and the status oracle §13.3 exists to close.
//
// ## WHAT ACK-5 CHANGED, AND WHY NONE OF THE REASONS ABOVE REACH IT
//
// AMENDED AGAIN 2026-08-23 BY ACK-12-FU-DESTINATION-ROW. The paragraph this
// replaces stated that a RELAYED message "has NO lifecycle row here and never
// gets one" because a row on an intermediate or terminal bus is readable by
// nobody, costs an fsync per recipient, and would put several rows behind one
// correlation key before ACK-4-FU-RECIPIENT-BINDING landed. That premise is now
// FALSE and it is corrected rather than deleted: ACK-4-FU-RECIPIENT-BINDING HAS
// landed, and hub.recordAcceptance now writes ONE ROW PER RECIPIENT for a relayed
// ingest, keyed (origin message id, recipient) and charged to the origin sender.
// The original sender still cannot read this bus's row (§13.3), so it buys no
// sender-visible observation on an intermediate; what it buys is transit-ack
// authorisation bounded by ack.Retention (24h) rather than by the byte/age
// message retention that prunes the body first. The fsync cost is real and named
// at recordAcceptance's own cost note (up to store.MaxRecipients = 64 peer-driven
// fsyncs under the global write lock).
//
// So without a second authorization path a terminal outcome could never
// ORIGINATE at the far end of a multi-hop route: the recipient on bus C would
// otherwise be told the uniform `unknown`, and §8.4's rule — that a hop receipt
// never converts to delivery — would leave plane C unreachable beyond one hop.
// That is the defect ACK-5 exists to fix.
//
// THE TRANSIT DECISION IS NOW MADE UP FRONT, off the correlation key's bus half,
// BEFORE Settle (reordered by ACK-12-FU-DESTINATION-ROW). For a key whose bus
// half is NOT ours, transitAck AUTHORIZES the acknowledgement — primarily off the
// DESTINATION lifecycle row for (key, recipient), with retained relay provenance
// as a fallback — and reports it as TRANSIT (RecipientAckResult.Transit); the
// caller forwards it one hop back along the stored path and the ORIGIN makes it
// durable. NOTHING IS SETTLED HERE. Deciding this BEFORE Settle is what stops
// the new destination row from being settled locally — which would strand the
// origin's row non-terminal and break back-propagation.
//
// INVARIANT 4 IS SATISFIED END TO END BY THE CHAIN RATHER THAN BY A LOCAL
// WRITE. The recipient is not told "accepted" until the origin has fsynced,
// because the forward is SYNCHRONOUS and the origin answers only after its own
// commit. That is the whole reason this design needs no retry queue and no
// local spool — and why adding one here would be building ACK-7/ACK-14 inside
// ACK-5.
//
// THE ARM THAT USED TO FALSIFY THAT SENTENCE IS GONE (2026-09-22,
// ACK-5-FU-TRANSIT-503-IS-PERMANENT). Between 2026-08-21 and 2026-09-22 an
// INTERMEDIATE bus ABSORBED a 409 from the hop above it and answered its
// downstream 200 (cmd/agent-bus/relaywiring.go, disposeUnrecordedAck), so on a
// chain of two or more backward hops a recipient could be told `accepted` for an
// outcome the ORIGIN refused — in the "no obligation binds that recipient" case
// with nothing durable anywhere. The absorb was removed, so the sentence above
// holds again at every hop count.
//
// WHAT CHANGED ON THIS BUS'S OWN ANSWER, because the old text's second claim is
// also now false: it is NOT true that "every TransitAck error, 409 included, is
// answered 503 here". A 409 from the hop above is answered FINAL — §13.3's
// uniform `accepted:false, state:"unknown"`, no Retry-After — and everything
// else is still the retriable 503. A 409 is FINAL rather than absorbed because
// re-offering a frame the upstream has finally refused is the retry
// amplification §9.3 exists to stop, and because this bus CANNOT SEPARATE a
// 409's causes without becoming an oracle for whether the origin holds a row for
// a named recipient; every OTHER final status (404, 403, 400) means the upstream
// decided nothing about the frame and is still answered "not now". Recorded in
// DECISIONS.md, 2026-08-21 (ACK-5) and 2026-09-22.
//
// WHY THE ORIGINAL REASONS DO NOT APPLY TO THIS ARM:
//
//   - THE TWO-TABLES-CAN-DISAGREE HAZARD CANNOT ARISE, because the two PATHS are
//     DISJOINT BY CONSTRUCTION even though both a relayed and a local message now
//     have a row. A message is either relayed or locally originated, never both,
//     and the correlation key's bus half decides which path it takes: a RELAYED
//     key (bus half not ours) is handled up-front by transitAck and NEVER reaches
//     Settle; a LOCAL key reaches Settle and NEVER reaches transitAck (transitAck
//     refuses it outright — this bus IS its origin, so forwarding would send a
//     terminal outcome to a bus that never owed us one). No row is ever settled,
//     reopened or overridden on the strength of a message lookup, and no row is
//     both settled locally and forwarded.
//   - THE RETENTION OBJECTION IS NOW MOSTLY CLOSED, and the residue is accepted as
//     a cost rather than argued away. Since ACK-12-FU-DESTINATION-ROW the primary
//     authorisation is the DESTINATION lifecycle row, which lives for
//     ack.Retention (24h) INDEPENDENT of message-body pruning — so a transit
//     acknowledgement keeps working after the relayed message body is pruned (1
//     day or 1 GiB, whichever bites first). The message-provenance FALLBACK still
//     stops working once the body is pruned AND the row is also swept, after which
//     the recipient is told the uniform `unknown`, exactly as for a swept row.
//     That residual window is bounded by ack.Retention, not by body retention
//     (§6.2).
//
// # AN OFFLINE RECIPIENT IS A NO-OP, ON PURPOSE
//
// There is no timer, no delivery deadline and no path by which not-ACKing
// becomes an outcome. A recipient that is offline, or online and silent, leaves
// its sender's row in `accepted`/`in_flight` until §11's window sweeps it, after
// which the status API answers `unknown`. §4 states that cost rather than hiding
// it: the sender genuinely does not know, and `unknown` is a first-class answer
// rather than an error. An ACK is also NOT bound to the session or the poll that
// delivered the message — the recipient may ACK later, after a restart, over a
// different session and a different connection, because the only thing checked is
// that the principal is the one the row names.
//
// # NO NEW DISCONNECT (§12, invariant 10)
//
// Every refusal below is reject-and-log. Invariant 10's two questions were
// answered on the record by ACK-1: a merely BUGGY client reaches every one of
// these lines (an agent that mistypes a key, an agent that re-ACKs after its own
// restart), and dropping a socket punishes every other request that client had
// pipelined on it. Nothing in this file, and nothing in the route that calls it,
// may close a connection.

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dodgymike/agent-bus/internal/ack"
	"github.com/dodgymike/agent-bus/internal/ids"
)

// Sentinel errors for the recipient boundary. As with errors.go's set, the HTTP
// layer maps these BY SENTINEL and never by matching error text.
var (
	// ErrAckNotRetained is THE UNIFORM ANSWER (§13.3) and it deliberately
	// collapses four different facts into one:
	//
	//   - no such correlation key was ever accepted here;
	//   - the key exists but names a message this agent was not addressed in;
	//   - the row was swept by §11's retention;
	//   - the key is malformed enough that no row could match it.
	//
	// They MUST stay indistinguishable. A distinct answer for "that key exists
	// but is not yours" is a message-existence oracle: an authenticated agent
	// could enumerate keys and learn which ones this bus is carrying, and for
	// whom. handleBroadcast already applies the same reasoning to a 501, and
	// ack.Store.Lookup applies it to a malformed key by returning a MISS rather
	// than an error. The caller renders this as `unknown`.
	ErrAckNotRetained = errors.New("hub: no retained delivery lifecycle row for this (correlation key, recipient)")

	// ErrAckTerminalConflict reports invariant 10's SECOND case on this plane: a
	// DIFFERENT terminal outcome was offered for a pair that is already terminal.
	// The FIRST terminal stands, nothing is written, it is logged by ack.Store at
	// ERROR, and NOBODY IS DISCONNECTED. Terminal is absorbing (§8.1): a terminal
	// state is never revisited, never reopened and never downgraded.
	ErrAckTerminalConflict = errors.New("hub: this delivery outcome is already terminal with a different outcome")

	// ErrInvalidAck reports a recipient acknowledgement whose SHAPE this bus will
	// not record: an outcome outside {delivered, refused}, a class that does not
	// pair with the outcome, a class from the BUS-EMITTED half of the set, or an
	// attestation label a recipient cannot produce. Every one of them is refused
	// BEFORE the lifecycle table is touched, so a malformed acknowledgement costs
	// this bus nothing durable.
	ErrInvalidAck = errors.New("hub: invalid recipient acknowledgement")

	// ErrAckInFlight reports that another durable transition for the SAME
	// (correlation key, recipient) is being fsynced right now
	// (ack.ErrConcurrentTransition). It is TRANSIENT and the retry genuinely
	// succeeds — it lands on the row the in-flight transition wrote and is
	// absorbed as a duplicate.
	//
	// SECURITY FINDING, 2026-08-16 (ACK-6 security gate, MEDIUM): it had no arm
	// and fell through to the catch-all, so four concurrent BYTE-IDENTICAL
	// acknowledgements answered one 500 and one ERROR log line. Invariant 10's
	// first case says a same-key/same-payload retry returns the original result
	// and DOES NOT ERROR; a 500 is the loudest possible way to break that, and it
	// is reachable by a client doing nothing worse than retrying eagerly.
	ErrAckInFlight = errors.New("hub: another delivery outcome for this pair is being made durable; retry")

	// ErrNoAckTable reports a bus built without a delivery lifecycle table (or
	// with a recorder that records acceptance but cannot settle). The route
	// answers 501 — not 503, which would promise a retry that can never help,
	// and not 404, which would tell a caller the protocol lacks a route it has.
	// The capability is absent from this BUILD; see writeAckError in
	// internal/httpapi/ack.go, which is the authority on the code.
	ErrNoAckTable = errors.New("hub: no delivery lifecycle table is wired on this bus")
)

// AckSettler is the RECIPIENT-SIDE half of the delivery lifecycle seam: the
// durable transition from a non-terminal row to a terminal one.
//
// # WHY IT IS A SEPARATE INTERFACE FROM AckRecorder, RATHER THAN A METHOD ON IT
//
// AckRecorder is documented, at length, as the SEND-PATH seam whose defining
// property is that IT MUST NEVER FAIL A SEND: its errors — including the
// deliberate capacity refusals — degrade an observation and are swallowed, by
// design (§11.3). Settling is the opposite kind of operation. It is a REQUEST in
// its own right, made by the recipient, and its failure IS the answer the
// recipient gets. Hanging it off the same interface would put two contradictory
// error contracts on one seam, and the next reader would have to know which
// method they were looking at to know whether an error mattered.
//
// Keeping them apart also means a build may wire an acceptance recorder without
// a settle path and still be coherent — the send path records, /v1/ack answers
// ErrNoAckTable, and nothing pretends otherwise.
//
// The production implementation is *ack.Store and the assertion below is a
// COMPILE-TIME one, so the optional type assertion in ackSettler can never
// silently stop matching after a signature change in internal/ack.
type AckSettler interface {
	// Settle durably moves (correlationKey, recipient) to a terminal state.
	//
	// It must return ack.ErrNoRecord when no row exists, ack.ErrTerminal when a
	// DIFFERENT terminal is already recorded, and nil both for a fresh
	// transition and for a byte-identical retry (invariant 10's first case).
	Settle(correlationKey, recipient string, state ack.State, class ack.Class, attestedBy ack.Attestation) error

	// Lookup returns the retained row for a pair, false meaning NOT RETAINED.
	//
	// It is here for ONE reason: labelling RecipientAckResult.Duplicate, which
	// Settle cannot report because it answers nil for both a fresh transition
	// and a byte-identical retry. It is NOT the authorization check and must
	// never become one — see AcknowledgeDelivery. It is part of the interface
	// rather than an optional type assertion at the call site because a seam
	// that silently loses a capability is a seam whose absence nothing goes red
	// for.
	Lookup(correlationKey, recipient string) (ack.Record, bool)
}

// The production settler. This is a compile-time assertion and not a runtime
// one: ackSettler's type assertion is what makes the seam optional, and a type
// assertion that quietly began failing — because internal/ack changed a
// parameter — would turn every /v1/ack into a 503 with nothing red anywhere.
var _ AckSettler = (*ack.Store)(nil)

// RecipientAckRequest is one recipient declaring the fate of one message
// (ACK-CONTRACT.md §9.2, agent surface).
//
// EVERY FIELD IS EITHER THE AUTHENTICATED PRINCIPAL, A SERVER-MINTED ID, OR A
// MEMBER OF A CLOSED ENUM. There is no free-text field and one must not be added
// — invariant 6: a recipient-supplied reason string is a body by another name,
// and this record is written to an append-only trail nobody can rewrite. The
// recipient and the sender already have an end-to-end message channel for prose
// and it is the right place for it (§5.2).
type RecipientAckRequest struct {
	// Recipient is THE AUTHENTICATED PRINCIPAL, fully qualified (invariant 2).
	//
	// IT IS NEVER A BODY FIELD. The route takes it from the request context —
	// the same context principal /v1/send attributes a message to — and there is
	// no wire field it can be sourced from. It is also the second half of the
	// lookup key, which is what makes authorization structural: see the file
	// header.
	Recipient string

	// CorrelationKey is the ORIGIN bus's server-minted message id (§3), read on
	// the sending side through store.Message.OriginID(). For a message that
	// originated here it IS the message's own id.
	//
	// It is CLIENT-SUPPLIED and is therefore INPUT TO BE VALIDATED, NEVER AN
	// IDENTITY TO BE TRUSTED (invariant 1). It identifies nobody by itself; the
	// row it selects does.
	CorrelationKey string

	// Outcome is the terminal state the recipient is declaring: exactly
	// ack.StateDelivered or ack.StateRefused.
	//
	// ack.StateUndeliverable is NOT reachable from here and must never be. It is
	// a claim about the FEDERATION'S ROUTING, asserted by a bus about its own
	// failure to deliver; a recipient application has no standing to make it, and
	// accepting one would durably record a bus-emitted class as though a bus had
	// said it. The non-terminal states are not carriable either: a settle moves a
	// row OUT of them.
	Outcome ack.State

	// Class is the closed NACK class, set IFF Outcome is ack.StateRefused and
	// forbidden otherwise — validated in both directions.
	//
	// It must come from the RECIPIENT-EMITTED half of the set (exactly three
	// members). The half-set rule is anti-forgery and not tidiness: without it a
	// recipient sends outcome=refused with class=horizon_expired and this bus
	// records ITS OWN routing failure as THE RECIPIENT'S DECISION — a different
	// claim about a different party, in a durable trail a sender reads.
	Class ack.Class

	// AttestedBy is the label §6.3 requires the record to carry, and on this
	// surface there is exactly ONE legal value:
	// ack.AttestedByRecipientSignatureUnverified.
	//
	// It is a PARAMETER rather than a constant because the label is a fact about
	// WHICH GATE AUTHENTICATED THE FRAME, and only the mount site knows that
	// (relay.AckSurface says the same thing on the peer side). Defaulting it here
	// would let a future second call site record `peer_bus` — this bus telling a
	// sender, durably, that an adjacent BUS vouched for something an agent said.
	// ack.AttestedByPeerBus is refused below.
	AttestedBy ack.Attestation
}

// RecipientAckResult is what the recipient is told. It reports the outcome that
// now STANDS, which on a duplicate is the ORIGINAL one.
//
// It carries no sender, no bus path, no peer identity and no timestamps beyond
// what the recipient already supplied: this is the recipient's side of the
// exchange, and everything about the message's routing belongs to §13's
// sender-visible status route (ACK-9) behind ITS OWN authorization.
type RecipientAckResult struct {
	// State is the terminal state now recorded for the pair.
	State ack.State

	// Class is the class now recorded, empty for a positive terminal.
	Class ack.Class

	// Duplicate reports invariant 10's FIRST case: this pair was ALREADY
	// terminal with exactly this outcome, so the original result stands and
	// nothing was re-applied. It is not an error and nobody is disconnected.
	//
	// # THE ONE CASE IT CAN MISLABEL, STATED RATHER THAN HIDDEN
	//
	// It is derived from a lookup taken BEFORE the settle, so two IDENTICAL
	// acknowledgements racing each other can both observe a non-terminal row and
	// both report Duplicate=false. Exactly one of them writes; the other is
	// absorbed by ack.Store under its own lock. The STATE reported is correct in
	// both, and the mislabelled field is the one describing a retry — the only
	// case where either label is defensible. Closing it properly means ack.Store
	// reporting which branch it took, which is a change to ACK-2's tested API and
	// belongs to the task that also needs it on the peer surface. relay's
	// AckSettlement.Duplicate is the SAME shape and IS wired
	// (cmd/agent-bus/relaywiring.go, SettleAck), so the two call sites share the
	// gap and a fix should close both — ACK-3-FU-SETTLEACK-RACE-ARM is the task
	// that owns it.
	Duplicate bool

	// Transit reports that this bus did NOT record the outcome because the
	// message was RELAYED here and the durable lifecycle row lives on the ORIGIN
	// bus (§13.3: the row is read by the original sender and by nobody else).
	// This bus AUTHORIZED the acknowledgement — the principal is a named
	// recipient of a relayed copy it holds — and wrote nothing.
	//
	// # WHAT THE CALLER OWES, AND IT IS NOT OPTIONAL
	//
	// The caller MUST propagate the outcome ONE HOP BACK along the stored bus
	// path (relay.DisposeAck / relay.UpstreamHop decide where; §9.4 forbids
	// contacting any bus this one is not peered with, and forbids skipping to
	// the origin) and MUST NOT answer the recipient "accepted" until that
	// forward succeeds. THAT SYNCHRONOUS ORDERING IS THE WHOLE OF INVARIANT 4 ON
	// THIS PATH: nothing durable happens on this bus, so the only thing standing
	// between the recipient and a lost terminal outcome is that it is not told
	// otherwise until the origin has fsynced. A caller that answers 200 and
	// forwards afterwards has silently converted the acknowledgement plane to
	// best-effort, and no test on this bus would notice.
	//
	// # "UNTIL THE ORIGIN HAS FSYNCED" NO LONGER HAS AN EXCEPTION
	//
	// The obligation above is unconditional for THIS caller, and it is kept: a
	// successful forward is the only thing that lets it answer 200. Until
	// 2026-09-22 the sentence could not promise what happened FURTHER back,
	// because an INTERMEDIATE bus ABSORBED a 409 from the hop above it and
	// answered its downstream 200 — so a "successful forward" could end at an
	// intermediate whose own upstream had refused, and the recipient was then told
	// `accepted` for an outcome the ORIGIN refused, with nothing durable anywhere
	// in the "no obligation binds that recipient" case.
	//
	// ACK-5-FU-TRANSIT-503-IS-PERMANENT removed the absorb
	// (cmd/agent-bus/relaywiring.go, disposeUnrecordedAck): an intermediate
	// answers its OWN uniform 409, which is FINAL, and that 409 is in turn a 409
	// to the hop below it. So a nil error from the forward now means the chain
	// reached the origin and the origin committed it, at one hop and at five.
	//
	// A 409 is answered FINAL rather than absorbed for two reasons (DECISIONS.md,
	// 2026-08-21 ACK-5 and 2026-09-22): re-offering a frame the upstream has
	// finally refused is the retry amplification §9.3 exists to stop, and no bus
	// can separate a 409's causes without becoming an oracle for whether the
	// origin holds a row for a named recipient — so each hop answers the refusal
	// IT already gives for a pair it holds no row for, and forwards no verdict.
	// Every OTHER final status (404, 403, 400) means the upstream decided nothing
	// about the frame and is still answered "not now".
	//
	// # State AND Class ARE STILL SET; Duplicate IS ALWAYS FALSE
	//
	// State and Class are the recipient's OWN declaration echoed back, not
	// anything this bus looked up — an intermediate re-classifies nothing and
	// re-attests nothing (§9.4, forwarded verbatim).
	//
	// Duplicate is always false on this path and that is HONEST rather than a
	// bug: this bus keeps no record for a relayed message, so there is nothing
	// here for a retry to be a duplicate OF. The duplicate is absorbed WHERE THE
	// RECORD IS — at the origin, under §8.2 note 2, which returns the original
	// result and re-applies nothing. The recipient's own retry is invariant 10's
	// first case and is likewise handled there: it must not error and it must
	// not disconnect. Labelling it here would mean this bus asserting something
	// about a table it does not hold.
	Transit bool
}

// ackSettler resolves the optional settle seam, or explains its absence.
func (h *Hub) ackSettler() (AckSettler, error) {
	if h.acks == nil {
		return nil, ErrNoAckTable
	}
	s, ok := h.acks.(AckSettler)
	if !ok {
		// A recorder that records acceptance but cannot settle. Legal, and it
		// must be LOUD rather than a mysterious 503: an operator seeing /v1/ack
		// fail needs to know it is a wiring fact about this build and not a
		// transient one.
		h.log.Error("a recipient acknowledgement arrived but the wired delivery lifecycle table cannot SETTLE, only ACCEPT; POST /v1/ack cannot work on this build and every sender-visible row will stay non-terminal until it is swept",
			"recorder_type", fmt.Sprintf("%T", h.acks))
		return nil, ErrNoAckTable
	}
	return s, nil
}

// AcknowledgeDelivery is THE recipient delivery acknowledgement boundary: the
// one and only way a message becomes `delivered` or `refused` on this bus.
//
// req.Recipient MUST already be the authenticated principal — the caller is the
// route, and there is no field a client can put it in. See the file header for
// why that makes the authorization structural rather than a comparison, and read
// it before adding any parameter to this method.
//
// # THE ORDER OF THE CHECKS IS THE DESIGN
//
//  1. The SEAM, because a bus with no lifecycle table cannot answer at all and
//     saying so is more honest than validating input it will then discard.
//  2. The SHAPE — outcome, class, attestation — before the table is touched, so
//     a malformed acknowledgement writes nothing, logs no attacker-chosen
//     string, and cannot be used to probe which rows exist by timing.
//  3. THE TRANSIT DECISION (ACK-5, REORDERED BY ACK-12-FU-DESTINATION-ROW) — made
//     UP FRONT for a RELAYED correlation key, i.e. one whose bus half is not
//     ours. Such a message must be FORWARDED one hop back toward its origin
//     (transit), never settled here, because the origin owns the row a terminal
//     outcome makes durable. transitAck authorizes this off the DESTINATION
//     lifecycle row (bounded by ack.Retention, independent of body pruning), with
//     retained relay provenance as a fallback; it never settles anything and
//     reports Transit so the caller propagates it. "Toward", not "to": the hop
//     this bus makes is to its own upstream neighbour, and
//     RecipientAckResult.Transit names the one case (an intermediate absorbing
//     a 409 from the hop above) in which a successful hop does NOT mean the
//     origin recorded anything. Every relayed-key miss answers ErrAckNotRetained
//     byte-identically, so the uniform answer (§13.3) is unchanged.
//  4. The LOOKUP (LOCAL keys only), whose miss IS the authorization refusal and
//     the retention refusal and the never-addressed refusal, all wearing the
//     same face.
//  5. The SETTLE (LOCAL keys only), which is durable (invariant 4: the transition
//     is committed and fsynced before this method returns, and therefore before
//     the recipient is told anything). Its ack.ErrNoRecord arm no longer consults
//     transitAck — a relayed key was already decided at step 3.
//
// WHY THE REORDER IS SAFE, AND IS A FAITHFUL PRESERVATION. Before
// ACK-12-FU-DESTINATION-ROW a relayed message had NO row, so it fell through
// Settle to ack.ErrNoRecord and only then to transitAck; the transit decision
// was made LATE because there was nothing on this bus to decide it earlier.
// Relayed ingest now writes a DESTINATION row (hub.recordAcceptance), so Settle
// would FIND that row and settle it LOCALLY — stranding the origin's row
// non-terminal and breaking back-propagation. Deciding the transit case on the
// correlation key's bus half BEFORE Settle keeps the exact prior semantic — "a
// relayed message's ack is forwarded, never settled locally" — now that relayed
// messages have a row. A LOCAL key still takes steps 4 and 5 unchanged.
//
// Nothing here disconnects anybody (§12).
func (h *Hub) AcknowledgeDelivery(req RecipientAckRequest) (RecipientAckResult, error) {
	settler, err := h.ackSettler()
	if err != nil {
		return RecipientAckResult{}, err
	}
	if err := validateRecipientAck(req); err != nil {
		return RecipientAckResult{}, err
	}

	// A RELAYED CORRELATION KEY IS DECIDED UP FRONT, OFF THE DESTINATION ROW, AND
	// IS NEVER SETTLED LOCALLY. The key is the ORIGIN bus's server-minted message
	// id (§3, invariant 1); if its bus half is NOT ours, the message was RELAYED
	// to this bus and its outcome must be FORWARDED one hop back toward the origin
	// (transit) rather than settled here — the origin owns the row a terminal
	// outcome makes durable (§8.4).
	//
	// This PRESERVES the prior behaviour rather than weakening it. Before
	// ACK-12-FU-DESTINATION-ROW a relayed message had NO row, so it fell through
	// Settle to ack.ErrNoRecord and only then to transitAck. Now that relayed
	// ingest writes a DESTINATION row (hub.recordAcceptance), Settle would FIND
	// that row and settle it locally — which would strand the origin's row
	// non-terminal and break back-propagation. Discriminating on the bus half
	// BEFORE Settle keeps "a relayed message's ack is forwarded, never settled
	// locally" exactly true. Folded comparison (strings.EqualFold), matching
	// transitAck's own rule so two spellings of one bus id are not two buses.
	if originBus, _, perr := ids.ParseMessageID(req.CorrelationKey); perr == nil && !strings.EqualFold(originBus, h.busID) {
		if h.transitAck(req) {
			h.log.Debug("recipient acknowledgement is a TRANSIT acknowledgement: the message was RELAYED to this bus, so its outcome is forwarded one hop back along the stored path and NOTHING WAS SETTLED HERE. The caller must not answer the recipient until the origin has made it durable",
				"correlation_key", elideAckField(req.CorrelationKey),
				"recipient", req.Recipient,
				"state", req.Outcome.String(),
				"class", string(req.Class),
			)
			// The bus path is DELIBERATELY NOT LOGGED (§13.3).
			return RecipientAckResult{State: req.Outcome, Class: req.Class, Transit: true}, nil
		}
		// A relayed key this bus can authorise off NEITHER a destination row NOR
		// retained relay provenance: never accepted here, swept, or not addressed
		// to this principal. The uniform refusal (§13.3), byte-identical to every
		// other miss, and NOBODY IS DISCONNECTED (§12).
		h.log.Debug("recipient acknowledgement refused: relayed correlation key with no destination lifecycle row and no retained relay provenance for this (correlation key, recipient). The causes are deliberately indistinguishable (§13.3), and NOBODY IS DISCONNECTED",
			"correlation_key", elideAckField(req.CorrelationKey),
			"recipient", req.Recipient,
		)
		return RecipientAckResult{}, ErrAckNotRetained
	}

	// The pre-lookup serves ONE purpose: labelling a duplicate. It is NOT the
	// authorization check and must not be turned into one — ack.Store.Settle
	// re-reads the row under its own lock and is the only authority on whether
	// the transition may happen. A check here that gated the call would be
	// advisory by construction, which is the defect Settle's own reservation
	// comment describes.
	duplicate := false
	if r, found := settler.Lookup(req.CorrelationKey, req.Recipient); found {
		duplicate = r.State.Terminal() && r.State == req.Outcome && r.Class == req.Class
	}

	err = settler.Settle(req.CorrelationKey, req.Recipient, req.Outcome, req.Class, req.AttestedBy)
	switch {
	case err == nil:
		h.log.Debug("recipient acknowledgement recorded",
			"correlation_key", elideAckField(req.CorrelationKey),
			"recipient", req.Recipient,
			"state", req.Outcome.String(),
			"class", string(req.Class),
			"attested_by", string(req.AttestedBy),
			"duplicate", duplicate,
		)
		return RecipientAckResult{State: req.Outcome, Class: req.Class, Duplicate: duplicate}, nil

	case errors.Is(err, ack.ErrNoRecord):
		// A LOCAL correlation key with no row: never accepted here, swept by
		// §11's retention, not addressed to this principal, or malformed.
		// transitAck is NOT consulted here anymore — a RELAYED key is
		// discriminated on its bus half and handled BEFORE Settle (see the top of
		// this method and the file header's amendment), so by construction only a
		// LOCAL key reaches Settle. A local key never forwards a transit outcome:
		// this bus IS its origin, and forwarding one would send a terminal outcome
		// to a bus that never owed us one. The uniform refusal (§13.3).
		//
		// DEBUG, not WARN, and the four causes are NOT distinguished in the log
		// either — an operator hunting a probe wants the request id and the
		// principal, both of which the route's own line carries, and this bus
		// genuinely cannot tell "swept" from "never yours" without the extra
		// state §4 refuses to keep. It is routine: an agent that ACKs after the
		// window, or after its own restart, lands here honestly.
		h.log.Debug("recipient acknowledgement refused: no retained lifecycle row for this (correlation key, recipient). The four causes -- never accepted, not addressed to this agent, swept by retention, or malformed -- are deliberately indistinguishable (§13.3), and NOBODY IS DISCONNECTED",
			"correlation_key", elideAckField(req.CorrelationKey),
			"recipient", req.Recipient,
			"state", req.Outcome.String(),
			"class", string(req.Class),
			"attested_by", string(req.AttestedBy),
		)
		return RecipientAckResult{}, ErrAckNotRetained

	case errors.Is(err, ack.ErrTerminal):
		// ack.Store already logged this at ERROR with both outcomes named, so it
		// is NOT logged a second time here — the same rule recordAcceptance
		// applies to the capacity refusals, and for the same reason: a second
		// unthrottled copy on a route an authenticated agent can drive is how an
		// observability table becomes a disk outage.
		return RecipientAckResult{}, ErrAckTerminalConflict

	case errors.Is(err, ack.ErrInvalidRecord):
		// DEFENCE IN DEPTH for the HIGH finding validateRecipientAck now closes at
		// the top of this method. ack.Store's own validatePair is the second place
		// a malformed correlation key or recipient can be caught, and it must
		// answer the SAME uniform refusal rather than the catch-all's 500 — the
		// four facts §13.3 collapses do not become five because the check that
		// caught it was the inner one. Kept as a mapping and not deleted as
		// unreachable: "unreachable" here depends on two packages agreeing, and
		// the day they stop agreeing this arm is the difference between a uniform
		// answer and a remotely-drivable 5xx.
		h.log.Debug("recipient acknowledgement refused by the lifecycle table's own id validation; answering the uniform refusal",
			"recipient", req.Recipient, "err", err)
		return RecipientAckResult{}, ErrAckNotRetained

	case errors.Is(err, ack.ErrConcurrentTransition):
		// TRANSIENT, and DEBUG rather than ERROR: two acknowledgements of one pair
		// racing is ordinary client behaviour, not a fault, and it is exactly the
		// shape an eager retry produces. The caller answers 503 with a
		// Retry-After; the retry lands on the row the winner wrote and is absorbed
		// as a duplicate.
		h.log.Debug("recipient acknowledgement deferred: another transition for this pair is being made durable",
			"correlation_key", elideAckField(req.CorrelationKey),
			"recipient", req.Recipient,
		)
		return RecipientAckResult{}, ErrAckInFlight

	case errors.Is(err, ack.ErrHeldByNewerRecord):
		// ACK-10: the log holds a record for this pair from a NEWER binary (a
		// rollback), so nothing was written. Answered as the same retriable 503
		// as the arm above rather than the catch-all's 500: the outcome is not
		// lost, it is deferred until the bus is rolled forward. DEBUG, like the
		// arm above: a client honouring Retry-After: 1 re-offers every second,
		// and ack.Store already logged the hold itself at ERROR during replay.
		h.log.Debug("recipient acknowledgement deferred: this pair is held by a delivery lifecycle record from a newer binary; roll the bus forward",
			"correlation_key", elideAckField(req.CorrelationKey),
			"recipient", req.Recipient,
		)
		return RecipientAckResult{}, ErrAckInFlight

	case errors.Is(err, ack.ErrNotDurable):
		// Invariant 4 has no best-effort setting: a bus that cannot write cannot
		// acknowledge. Mapped to the hub's own sentinel so the HTTP layer's
		// existing 503 arm answers it.
		return RecipientAckResult{}, ErrNotDurable

	default:
		// Everything left is a validation refusal from ack.Store (a malformed
		// correlation key or recipient) or a durable-write failure. Both are
		// rare by construction and neither may be quiet.
		h.log.Error("recipient acknowledgement failed",
			"correlation_key", elideAckField(req.CorrelationKey),
			"recipient", req.Recipient,
			"err", err,
		)
		return RecipientAckResult{}, fmt.Errorf("hub: recording the recipient acknowledgement: %w", err)
	}
}

// transitAck reports whether this acknowledgement is for a message that was
// RELAYED to this bus and names the authenticated principal as a recipient —
// ACK-5's second authorization path (ACK-CONTRACT.md §9.4).
//
// It is consulted from ONE place, the up-front relayed-key branch of
// AcknowledgeDelivery (reached only when the correlation key's bus half is NOT
// ours), and it authorizes only. It writes nothing, settles nothing, sends
// nothing and never touches the lifecycle table as a settle target.
//
// # AUTHORISATION IS NOW PRIMARILY THE DESTINATION LIFECYCLE ROW (ACK-12-FU-DESTINATION-ROW)
//
// hub.recordAcceptance now writes one row per recipient for a RELAYED ingest,
// keyed (origin message id, recipient) — the same pair this function is asked
// about. So the FIRST authorisation is a Lookup of that row: a row existing for
// (foreign-bus key, this recipient) means THIS bus accepted this relayed message
// for this recipient, which IS the membership authorisation, and it lives for
// ack.Retention (24h) INDEPENDENT of message-body pruning.
//
// The message-provenance path (RelayProvenanceByOriginMessageID) is kept as a
// FALLBACK, for messages accepted before this change or whose row has been
// swept while the relayed message body is still retained. It authorises the same
// membership question off store.Store instead of the ack table.
//
// THREE CONDITIONS, ALL REQUIRED, AND EACH ONE REFUSES INTO THE SAME UNIFORM
// ANSWER (§13.3): the correlation key names ANOTHER bus, then EITHER a
// destination row exists for (key, recipient) OR the message it names is a
// RELAYED copy this bus still retains that names the principal as a recipient.
// The bus-half check is the one that looks redundant and is not — it is the
// difference between the uniform `unknown` and a 503 no client can ever clear;
// the block at the check itself has the whole argument. A Lookup miss and a
// non-member remain indistinguishable (Lookup returns (Record{}, false) for a
// swept, absent or malformed pair), so this adds no status oracle.
//
// # THE MEMBERSHIP TEST IS THE ENTIRE AUTHORIZATION, AND IT IS STRUCTURAL
//
// The same argument the file header makes for the row lookup applies here
// unchanged: req.Recipient IS the authenticated principal, taken from the
// request context, and there is NO request field a caller could put another
// agent's id into. So an agent can only ever ask whether IT is a recipient, and
// a hit means this bus is holding a message it handed — or would hand — to that
// agent. There is nothing to compare against a claim, because no claim is made.
//
// A NON-MEMBER AND A MISS ARE INDISTINGUISHABLE. Both return false and both
// land on the uniform refusal (§13.3), so this adds no message-existence oracle:
// the only new fact an agent can obtain is about mail addressed to itself.
//
// # IDS ARE COMPARED EXACTLY, NOT FOLDED — AND THAT IS THE MATCHING RULE
//
// The comparison below is `==`, which is the rule store.Message.VisibleTo uses
// for recipient membership — and VisibleTo is what decided whether this agent
// could ever have been HANDED this message. Matching more loosely here than the
// delivery path matched would authorize an agent to acknowledge a message it was
// never shown. hub.checkRelayedRecipient folds only the BUS HALF, and only to
// catch a CONFUSABLE claim on this bus's own namespace, after which it too
// requires an exact match plus a roster hit; so exact comparison is the rule at
// both ends and folding here would be the odd one out. Both ids are
// fully-qualified `<bus-id>.<agent-id>` (invariant 2) and req.Recipient has
// already passed ids.ParseAgentID in validateRecipientAck.
//
// # THE RELAYED TEST IS A POST-CONDITION, NOT THE DISCRIMINATOR — AMENDED 2026-08-21
//
// WHAT IT IS FOR. A LOCALLY-ORIGINATED message must never take the transit path,
// because that would make this bus forward a terminal outcome for a message it is
// the ORIGIN of, to a bus that never owed it one, turning an expired row into an
// unsolicited network contact. A local key is kept off this path up-front by the
// bus-half check (its bus half is OURS); this post-condition is the defence in
// depth for the fallback provenance path, where a local id nonetheless resolves.
//
// WHAT ACTUALLY ENFORCES IT IS THE BUS-HALF CHECK ABOVE, AND THIS COMMENT SAID
// OTHERWISE UNTIL A MUTATION PROVED IT. Deleting `!prov.Relayed` leaves the
// WHOLE internal/hub package green, because the two checks are not independent:
// store.ByOriginMessageID resolves through byOrigin — every entry of which is a
// relayed copy — or else falls back to treating the key as a LOCAL id, and a
// local id's bus half is OURS, which the bus-half check has already refused. So
// by the time control reaches here, the message came from byOrigin and Relayed
// is true by construction.
//
// IT IS KEPT, AND KEPT HONESTLY LABELLED. It is a stated post-condition of the
// same kind relay.UpstreamHop's final self-hop check openly claims for itself:
// it costs one branch, it is the one line that says "a locally-originated
// message must never reach the transit path" at the place that would forward
// one, and it is what catches a future edit that relaxes the bus-half check —
// which is otherwise the single point of failure for that rule. What it is NOT
// is a second, independent discriminator, and a reader who believed this
// paragraph's earlier claim would have concluded the rule was doubly enforced
// when it is enforced once.
func (h *Hub) transitAck(req RecipientAckRequest) bool {
	if h.store == nil {
		// A hub with no message store cannot answer the routing question at
		// all, and "cannot answer" is not "yes". Fail closed to the uniform
		// refusal; Open always wires one, so this is a guard rather than an
		// expectation.
		return false
	}

	// THE CORRELATION KEY MUST NAME ANOTHER BUS (§3), AND CHECKING IT HERE IS
	// NOT BELT-AND-BRACES — WITHOUT IT THIS ROUTE ANSWERS 503 FOREVER TO A
	// PLAUSIBLE MISTAKE.
	//
	// §3 rules that the correlation key is the ORIGIN bus's server-minted
	// message id. For a message this bus RELAYED, the origin is by construction
	// some OTHER bus, so a key whose bus half is ours can never be the key of a
	// transit acknowledgement. It is a LOCAL id.
	//
	// The trap is that a local id nevertheless RESOLVES. store.ByOriginMessageID
	// falls back to treating an unmatched key as a local id — a documented and
	// correct property of that method — so the id THIS bus minted and served to
	// the recipient resolves to the very same relayed message. Relayed is true,
	// the recipient is a member, and without this check the answer below would
	// be "yes, transit". The caller would then ask relay.DisposeAck where to
	// send it, be told AckStopAtOrigin (the bus half is ours), and answer a
	// RETRIABLE 503 to an acknowledgement that can never succeed at any point in
	// the future — the shape ACK-CONTRACT.md §9.3 names as the worst kind of
	// wrong status, because a client can do nothing with it but retry.
	//
	// IT IS REACHED BY DOING THE OBVIOUS THING. `agent-busctl watch` prints the
	// LOCAL message id and does not expose the origin id at all, so the id a
	// recipient has in its hand is precisely the one that must be refused here.
	// (That gap is its own task; this function's job is to answer it correctly,
	// not to make it look like it worked.)
	//
	// The answer is the UNIFORM refusal (§13.3) — identical to a key that was
	// never accepted, a key that was swept, and a key naming somebody else's
	// mail — which is what a key this bus holds no row for has always meant.
	// Folded comparison, matching hub.relayedBusPath's rule for the same reason
	// it uses one: two spellings of one bus id must not be two different buses.
	originBus, _, err := ids.ParseMessageID(req.CorrelationKey)
	if err != nil || strings.EqualFold(originBus, h.busID) {
		return false
	}

	// AUTHORISE OFF THE DESTINATION LIFECYCLE ROW FIRST (ACK-12-FU-DESTINATION-ROW).
	// A row for (foreign-bus key, this recipient) exists iff this bus accepted
	// this relayed message for this recipient at ingest — that IS the membership
	// authorisation, and it is bounded by ack.Retention rather than by the
	// byte/age message retention that prunes the body first. ack.Store.Lookup
	// already validates the pair and returns (Record{}, false) on any miss, so no
	// second validation is added here and a miss is indistinguishable from a
	// non-member (§13.3). h.ackSettler() cannot error on this path — the caller
	// obtained it successfully before reaching here — but is failed-closed anyway.
	if settler, serr := h.ackSettler(); serr == nil {
		if _, ok := settler.Lookup(req.CorrelationKey, req.Recipient); ok {
			return true
		}
	}

	prov, ok := h.store.RelayProvenanceByOriginMessageID(req.CorrelationKey)
	if !ok {
		// FALLBACK, for a message accepted before destination rows existed or
		// whose row was swept while the message is still retained. Never accepted
		// here, or the MESSAGE has been pruned by retention: once BOTH the row and
		// the message body are gone the transit acknowledgement stops working and
		// the recipient is told `unknown`, the same uniform answer as a swept row.
		return false
	}
	if !prov.Relayed {
		return false
	}

	for _, r := range prov.Recipients {
		if r == req.Recipient {
			return true
		}
	}
	// A broadcast reaches here with an empty recipient list and is therefore
	// refused, which is the right answer: a broadcast has no canonical audience
	// under signing format v1, so there is no (message, recipient) pair for any
	// party to acknowledge.
	return false
}

// validateRecipientAck applies every rule decidable without the table.
//
// It duplicates checks relay.ValidatePeerAckRequest already makes on the wire
// frame, DELIBERATELY. This is the last gate before a durable write and the hub
// is reachable by an embedder that never went through an HTTP frame at all; the
// same reasoning ErrUnknownSender records ("checked anyway, fail-closed: this is
// the last gate before a durable write"). The costs are three map lookups and
// the failure mode of NOT doing it is a forged claim in an append-only trail.
func validateRecipientAck(req RecipientAckRequest) error {
	switch req.Outcome {
	case ack.StateDelivered:
		if req.Class != "" {
			// §5.4: a positive terminal has nothing to explain, and an optional
			// class on it would create a channel where none is needed.
			return fmt.Errorf("%w: %s carries no class, and %q was supplied", ErrInvalidAck, req.Outcome, elideAckField(string(req.Class)))
		}
	case ack.StateRefused:
		if !req.Class.RecipientEmitted() {
			// Covers three refusals at once, and all three matter: an empty class
			// (a NACK that explains nothing), a class outside the closed set (a
			// future or corrupt spelling, REJECTED rather than defaulted), and a
			// BUS-EMITTED class (the forgery — a recipient asserting a routing
			// failure it has no standing to assert).
			return fmt.Errorf("%w: %s requires one of the three recipient-emitted classes (%s, %s, %s); %q is not one of them",
				ErrInvalidAck, req.Outcome,
				ack.ClassRecipientRefusedPolicy, ack.ClassRecipientRefusedUndecodable, ack.ClassRecipientRefusedNotAddressed,
				elideAckField(string(req.Class)))
		}
	default:
		// ack.StateUndeliverable lands here with everything else: a recipient may
		// not assert a routing outcome, and the non-terminal states are not
		// declarable at all.
		return fmt.Errorf("%w: a recipient may declare only %s or %s; %s is not a recipient outcome",
			ErrInvalidAck, ack.StateDelivered, ack.StateRefused, req.Outcome)
	}

	// THE IDS ARE VALIDATED HERE, AND A FAILURE IS THE UNIFORM ANSWER, NOT A 400.
	//
	// SECURITY FINDING, 2026-08-16 (ACK-6 security gate, HIGH): without this the
	// malformed case fell through to ack.Store's own validatePair, whose
	// ErrInvalidRecord landed in AcknowledgeDelivery's default arm — so a
	// malformed or ABSENT correlation key answered 500 with two unthrottled ERROR
	// log lines, while a well-formed unknown key answered the uniform `unknown`.
	// That is the FOURTH of the four facts this file promises are
	// indistinguishable, reachable by a merely buggy client that omits the field,
	// and it handed any authenticated agent a zero-prerequisite remote 5xx and
	// ERROR-log driver.
	//
	// The frame validator does NOT cover it and must not be blamed for that:
	// relay.ValidatePeerAckRequest deliberately validates no ids, because the PEER
	// route validates them inside AuthorizePeerAck, in the same call that binds
	// them. This route has no AuthorizePeerAck, so the substitute belongs here.
	//
	// ErrAckNotRetained rather than ErrInvalidAck is deliberate and copies
	// ack.Store.Lookup's posture exactly: a malformed key is a MISS, not a fourth
	// distinguishable case, because a caller that could tell "malformed" from
	// "unknown" would learn which of its guesses were even well-formed. It costs
	// nothing to the honest client — a malformed key names no row on any bus.
	if err := ack.ValidateCorrelationKey(req.CorrelationKey); err != nil {
		return fmt.Errorf("%w: the correlation key is not one this bus could have minted: %v", ErrAckNotRetained, err)
	}
	if _, _, _, err := ids.ParseAgentID(req.Recipient); err != nil {
		// The principal is server-minted, so this is a should-not-happen — and it
		// is checked anyway, fail-closed, for the reason ErrUnknownSender records:
		// this is the last gate before a durable write. It answers the SAME
		// uniform refusal rather than a distinct error, so an embedder passing a
		// malformed principal learns nothing a caller could not already deduce.
		return fmt.Errorf("%w: the recipient is not a well-formed fully-qualified agent id: %v", ErrAckNotRetained, err)
	}

	if req.AttestedBy != ack.AttestedByRecipientSignatureUnverified {
		// The only label a recipient's own acknowledgement can carry. `peer_bus`
		// means RequirePeerPrincipal's certificate check ran, which it did not,
		// and there is deliberately no value meaning "verified" because nothing
		// in this system can produce one (§6.3, §16 Q1).
		return fmt.Errorf("%w: a recipient acknowledgement is attested %s and nothing else; %q was offered",
			ErrInvalidAck, ack.AttestedByRecipientSignatureUnverified, elideAckField(string(req.AttestedBy)))
	}
	return nil
}

// maxAckFieldChars bounds what an error string and an operator log line may
// carry back from a caller-chosen value. It matches internal/ack's own elide
// bound; the two are the same rule applied at two layers.
const maxAckFieldChars = 64

// elideAckField bounds an untrusted value on its way into an error message.
// Nothing here is persisted, but an error string reaches a log line and a
// response body, and an unbounded echo of attacker-chosen input into either is
// the expansion internal/ack's elide exists to prevent.
func elideAckField(s string) string {
	if len(s) <= maxAckFieldChars {
		return s
	}
	return s[:maxAckFieldChars] + "...(elided)"
}
