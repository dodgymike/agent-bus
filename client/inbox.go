package client

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"time"
)

// Inbox: a NON-PARKING read of what is waiting, with the cursor advanced only
// past what the caller says it delivered (PLUGIN-1).
//
// # Why this is not Watch with a short timeout
//
// Watch long-polls GET /v1/wait, and the bus admits ONE parked poll per agent:
// a second one is refused (409 poll_active). A one-shot reader built on Watch
// therefore fails whenever a `watch` is already running on the same identity.
// Inbox reads GET /v1/messages (Read with Wait 0), which never parks and does
// not take that slot (internal/hub/wait.go: History versus Wait), so it runs
// beside a parked watch. It also returns at once on an empty inbox instead of
// waiting out a poll timeout.
//
// # The cursor rule is Watch's rule
//
// The cursor moves only AFTER Deliver has returned nil, and only past the
// messages the caller admitted. A Deliver error, a cursor-write error, a crash
// between the two: in every case the stored position is where it was and the
// same messages are read again next time. Delivery stays AT-LEAST-ONCE.
// Advancing first would make it at-most-once and lose messages on a crash.
//
// Inbox NEVER acks. Reading a message is not receipt (AGENT_PROTOCOL.md); an
// ack is a separate, explicit `agent-busctl ack`.
//
// # Committing a cursor for k of n messages
//
// The cursor is an OPAQUE server position (invariants 1 and 10). This client
// cannot compute "the position after message k" from a batch, and must not try
// by parsing the token or by ordering on Seq. When the caller admits fewer
// messages than were read, Inbox RE-READS from the start of the page that holds
// the first unadmitted message, with Limit set to the number of messages before
// it (counted as the BUS sent them, including any Read rejected or
// quarantined), and uses the cursor the bus returns for that read. It commits that cursor
// only if the re-read returned a prefix of the messages already delivered, in
// order, by MessageID. Anything else (retention evicted the head of the page, or
// the bus answered differently) falls back to the page start, which only ever
// redelivers.
//
// # No compare-and-set
//
// Store.SetCursor has no compare-and-set. A concurrent writer of the same
// (agent, bus) cursor — a `watch` that persists, or a second `inbox` — can
// move it backwards. That REDELIVERS; it never skips. The seen-set below
// suppresses most of those redeliveries.
//
// # Exclusive delivery
//
// With InboxOptions.Exclusive, Inbox holds the store's inbox delivery lock
// (inbox-deliver.lock) from before it reads the cursor until after the
// seen-set is saved. Two exclusive callers on one store therefore run one
// after the other: the second reads the cursor and the seen-set the first
// committed, so it does not deliver the first one's messages again. This is
// what keeps two Claude Code sessions on one identity from both receiving
// every message when their hooks overlap. A caller that cannot get the lock
// within lockAcquireTimeout gets an error wrapping ErrInboxBusy, and nothing
// was read or moved. The lock does not exclude a caller that does not ask for
// it (a plain `inbox`, a `watch` that persists its cursor); those can still
// move the cursor back, which redelivers and never skips.
//
// # The seen-set
//
// inbox-seen.json records, per (agent, bus) and bounded, the ids of the
// messages Inbox has delivered: each message's local MessageID and, for a
// RELAYED message, also its signed origin id (Message.DedupeKey). A message is
// counted in Duplicates and not shown again when EITHER of its two ids is in
// it. See "Deduplicating on the signed origin id" below. Ids are recorded only
// AFTER the cursor commit succeeds, so a failed commit redelivers rather than
// being suppressed. The one exception is
// InboxOptions.PeekSeen: under Peek, after Deliver returned nil, it records
// ids this call delivered with no cursor move (PLUGIN-75). The file fails OPEN like
// cursors.json: a damaged or unreadable one is treated as empty, with a store
// warning, and the only cost is a duplicate the caller already has to tolerate.
//
// # Release from quarantine (PLUGIN-58)
//
// With InboxOptions.ReleaseQuarantine, after the bus reads, Inbox looks at the
// quarantine (quarantine.go) for held messages whose sender NOW has a pinned
// key. Each is checked with verifyReceivedMessage, the check Read applies; no
// cryptography is added (invariant 9). A message that verifies is offered to
// Admit before the bus's messages and, if admitted, returned in Released; one
// that fails is in Rejected, its body discarded and a store warning written.
// A message held without its signature (format version 1) is reported in
// QuarantineUnreleasable and never delivered. A sender whose pin was removed
// (tombstoned) has no pinned key, so nothing of its is released.
//
// Released messages are delivered AT MOST ONCE by message id, which is the
// opposite of the cursor rule above. Before Deliver, each is marked released
// on disk (renamed and fsynced); after Deliver returns nil the mark is removed
// and the id is recorded in the seen-set. If Deliver returns an error the
// marks are undone and a later call delivers them. A process that dies after
// marking never delivers those messages again; the stale marks are removed and
// logged by a later call. A held message whose id is already in the seen-set
// is removed without delivery, and so is one whose signed origin id is
// (counted in Duplicates and logged).
//
// # Deduplicating on the signed origin id (SIGN-9-FU-ORIGIN-DEDUPE)
//
// A relayed message's signature covers its ORIGIN id (the correlation key,
// canonical.go signingMessage), not the local MessageID this bus minted. A bus
// that re-serves the same signed bytes under a fresh local MessageID therefore
// produces a message that verifies and that a MessageID-keyed seen-set has
// never seen. Inbox therefore treats Message.DedupeKey, the id the signature
// actually covers, as the message's identity. The same-bus form of this replay
// is refused by Read itself (verify.go); this covers the cross-bus form.
//
// A message is a duplicate when its MessageID OR its DedupeKey is in the
// seen-set or appeared earlier in this call. Both are recorded. Checking the
// MessageID keeps every entry written before this change effective (they are
// all MessageIDs), so the file needs no migration and keeps format version 1;
// an older build reading a file this build wrote finds extra ids that match
// nothing it reads. What an old file cannot provide is the origin id of a
// relayed message delivered before the upgrade: a re-serve of one of those
// under a new local id is still delivered once more.
//
// A duplicate found by its DedupeKey alone (same signed origin, a local id not
// seen before) is dropped quietly: counted in Duplicates and written as a store
// warning naming both ids. It is not a rejection, the cursor moves past it as
// for any duplicate, and nothing disconnects (invariant 10: this is client-side
// and the bus is not a principal this client can disconnect).
//
// Watch does not deduplicate (delivery is at-least-once); a caller of Watch or
// Read that deduplicates should key on Message.DedupeKey, not MessageID.

// DefaultInboxLimit is the number of messages Inbox delivers when the caller
// sets no Limit.
const DefaultInboxLimit = 64

// MaxInboxLimit is the largest Limit Inbox accepts. It equals MaxBatchLimit so
// every read Inbox makes, including the commit re-read, is a legal bus request.
const MaxInboxLimit = MaxBatchLimit

// maxInboxReads bounds the reads one Inbox call makes, so a bus that reports
// More for ever cannot keep it looping. 1 MiB batch bodies over 64 KiB maximum
// bodies is 16 messages per read at worst; 256 messages need at most 16 reads,
// and the margin covers pages that held only duplicates.
const maxInboxReads = 64

// InboxOptions configures Inbox.
type InboxOptions struct {
	// Limit is the most messages delivered by this call, 1..MaxInboxLimit.
	// 0 means DefaultInboxLimit.
	Limit int

	// Peek reads and moves NOTHING: the stored cursor is not written and the
	// seen-set is not updated (unless PeekSeen names ids to record). Deliver is still called, so a caller renders a
	// peek exactly like a read.
	Peek bool

	// Admit decides how many of the read messages the caller will take, given
	// them in delivery order. It returns k; the first k are passed to Deliver
	// and the cursor is committed for exactly those k. A value outside
	// [0, len(msgs)] is clamped. nil admits all of them.
	//
	// A caller whose Admit always returns 0 makes no progress: the first
	// message is read again on every call.
	Admit func(msgs []Message) int

	// Exclusive holds the store's inbox delivery lock across the whole call:
	// cursor read, bus reads, Deliver, cursor save and seen-set save. Another
	// exclusive call on the same store waits up to lockAcquireTimeout, then
	// fails with an error wrapping ErrInboxBusy having read and moved
	// nothing. See "Exclusive delivery" in the file comment.
	Exclusive bool

	// PeekSeen applies only with Peek, and is ignored without it. After
	// Deliver returns nil it is handed the result, and the MessageIDs it
	// returns that are among the result's Messages are recorded in the
	// seen-set. The cursor still does not move. It is how a caller delivers a
	// SUBSET of what was read (`inbox --wake-read`, PLUGIN-75): the cursor is
	// one position and cannot skip the messages it leaves out, so those stay
	// unread for a later call, and the ones it showed are not shown again.
	// Recording runs before the delivery lock is released when Exclusive is
	// set. A failure to record is a store warning, not an error: the only
	// cost is a later redelivery. nil records nothing.
	PeekSeen func(InboxResult) []string

	// Deliver is handed the result BEFORE the cursor moves. If it returns an
	// error, Inbox returns that error and moves nothing, so the same messages
	// are read again next time. It is where a caller writes its output. nil
	// means nothing is written before the commit.
	Deliver func(InboxResult) error

	// ReleaseQuarantine releases held messages from senders that now have a
	// pinned key (PLUGIN-58). Each is re-verified with the check Read uses;
	// one that verifies is put in InboxResult.Released and delivered AT MOST
	// ONCE; one that fails is reported in Rejected and its body discarded.
	// See "Release from quarantine" in the file comment. It cannot be
	// combined with Peek: a release moves a message out of the quarantine.
	//
	// When set, Admit is given the releasable messages FIRST, then the
	// messages read from the bus, and k counts across both.
	//
	// Set it only where bodies may be shown. A caller that shows metadata
	// only (a Stop hook, a metadata-only prompt, a wake read) leaves it
	// false, and nothing is released.
	ReleaseQuarantine bool
}

// InboxResult is what one Inbox call read and delivered.
//
// The json tags are a contract surface (CONTRACTS-CLI.md, `inbox`).
type InboxResult struct {
	// Messages are the admitted messages, in delivery order, with duplicates
	// already removed.
	Messages []Message `json:"messages"`

	// Rejected are messages the client refused on read (Batch.Rejected). Their
	// bodies were discarded and the cursor moves past them, as it does for
	// Watch. They are reported so that a batch of rejections does not look like
	// an empty inbox. A rejection that lies after the committed position (the
	// caller admitted fewer than were read) is reported again by the next call.
	Rejected []RejectedMessage `json:"rejected"`

	// Quarantined are messages from senders with no pinned key
	// (Batch.Quarantined): metadata only, the bodies are in the quarantine
	// store. Like Rejected, the cursor moves past them, and one that lies after
	// the committed position is reported again by the next call.
	Quarantined []QuarantineNotice `json:"quarantined"`

	// QuarantinePruned lists held messages the quarantine discarded while
	// storing these (Batch.QuarantinePruned).
	QuarantinePruned []QuarantinePruned `json:"quarantine_pruned"`

	// Duplicates is how many messages were read and not shown because their
	// MessageID or DedupeKey is in the seen-set or appeared earlier in this
	// call. It also counts held messages removed from the quarantine without
	// release because their DedupeKey was already delivered.
	Duplicates int `json:"duplicates"`

	// Unread is how many messages were read but not admitted. They stay unread
	// and come back on the next call.
	Unread int `json:"unread"`

	// More reports that the bus has messages beyond the ones read. Unread > 0
	// or More means another call will return something.
	More bool `json:"more"`

	// Cursor is the position the store holds once this call succeeds: the new
	// one after a read, the unchanged one after a peek. "" means the start of
	// the retained window.
	Cursor string `json:"cursor"`

	// Peek echoes InboxOptions.Peek.
	Peek bool `json:"peek"`

	// Released are messages released from the quarantine by this call
	// (InboxOptions.ReleaseQuarantine): each was held because its sender had
	// no pinned key, and its signature has now verified against the key
	// pinned since. Each is delivered at most once.
	Released []Message `json:"released"`

	// QuarantineUnreleasable lists held messages from a sender that now has
	// a pinned key that can never be released, because they were held
	// without their signature. They are reported on every call until the
	// quarantine prunes them by age.
	QuarantineUnreleasable []QuarantineUnreleasable `json:"quarantine_unreleasable"`

	// ReleasePending is how many held messages from senders with a pinned
	// key were not released by this call because of the limit. A later call
	// releases them.
	ReleasePending int `json:"release_pending"`
}

// Trust labels (PLUGIN-64). `agent-busctl inbox --json` puts one on every
// entry of messages, released, quarantined and rejected, so a consumer that
// reads one entry without its list still knows how far it is proven. They
// describe what THIS client checked; none of them is supplied by the bus.
const (
	// TrustVerified: the signature verified against the key pinned for the
	// sender (InboxResult.Messages and Released). It proves the sender only
	// as far as the pin does (DECISIONS.md 2026-11-15, Residual risk).
	TrustVerified = "verified"
	// TrustNewSender: no key is pinned for the sender; the body is held in
	// the quarantine and not shown (InboxResult.Quarantined).
	TrustNewSender = "new_sender"
	// TrustKeyChanged: the sender is pinned, the message failed verification
	// and the bus attests a different key (RejectedKeyChanged). The body was
	// discarded.
	TrustKeyChanged = "key_changed"
	// TrustRejected: any other rejection. The body was discarded.
	TrustRejected = "rejected"
)

// RejectionTrust is the trust label of a rejected message: TrustKeyChanged
// for reason key_changed, TrustRejected for every other reason.
func RejectionTrust(rj RejectedMessage) string {
	if rj.Reason == RejectedKeyChanged {
		return TrustKeyChanged
	}
	return TrustRejected
}

// inboxPage is one Read, with the position it started from.
type inboxPage struct {
	start string
	batch Batch
}

// inboxSlot locates one visible message: page index and raw index in that
// page's Messages.
type inboxSlot struct {
	page, raw int
}

// Inbox reads what is waiting from the stored cursor without parking, hands it
// to opts.Deliver, and then commits the cursor for the admitted messages. See
// the file comment for the full contract.
func (c *Client) Inbox(ctx context.Context, opts InboxOptions) (InboxResult, error) {
	const op = "inbox"
	res := InboxResult{Messages: []Message{}, Rejected: []RejectedMessage{}, Quarantined: []QuarantineNotice{}, QuarantinePruned: []QuarantinePruned{}, Peek: opts.Peek,
		Released: []Message{}, QuarantineUnreleasable: []QuarantineUnreleasable{}}

	limit := opts.Limit
	switch {
	case limit == 0:
		limit = DefaultInboxLimit
	case limit < 0 || limit > MaxInboxLimit:
		return res, usagef(op, "use a limit between 1 and "+strconv.Itoa(MaxInboxLimit)+", or 0 for the default of "+strconv.Itoa(DefaultInboxLimit),
			"limit %d is not between 1 and %d", limit, MaxInboxLimit)
	}
	if opts.ReleaseQuarantine && opts.Peek {
		return res, usagef(op, "read without --peek to release held messages", "a peek cannot release held messages from the quarantine")
	}
	if ctx == nil {
		ctx = context.Background()
	}

	if opts.Exclusive {
		release, lerr := c.store.lockInboxDelivery()
		if lerr != nil {
			return res, lerr
		}
		defer release()
	}

	cred, err := c.credential()
	if err != nil {
		return res, err
	}
	agentID := cred.AgentID
	busID, err := cursorBusID(cred)
	if err != nil {
		return res, err
	}
	start, err := c.store.Cursor(agentID, busID)
	if err != nil {
		return res, err
	}
	res.Cursor = start

	seen := c.store.inboxSeen(agentID, busID)
	var seenBefore map[string]bool
	if opts.ReleaseQuarantine {
		seenBefore = make(map[string]bool, len(seen))
		for id := range seen {
			seenBefore[id] = true
		}
	}

	// Every Read below, the commit re-read included, draws on ONE
	// sender-key-check budget started here, so the bundle fetches of up to
	// maxInboxReads pages together stay within the bounds verify.go states
	// for one Read (PLUGIN-60-FU-INBOX-BUDGET).
	ctx = c.withSharedSenderKeyChecks(ctx)

	// Drain: read pages until the limit is met, the bus says there is no more,
	// or a page makes no progress.
	var (
		pages   []inboxPage
		visible []Message
		slots   []inboxSlot
	)
	cursor := start
	for reads := 0; ; reads++ {
		if reads == maxInboxReads {
			res.More = true
			break
		}
		b, rerr := c.Read(ctx, ReadOptions{Cursor: cursor, Limit: limit - len(visible)})
		if rerr != nil {
			return res, rerr
		}
		p := len(pages)
		pages = append(pages, inboxPage{start: cursor, batch: b})
		res.Rejected = append(res.Rejected, b.Rejected...)
		res.Quarantined = append(res.Quarantined, b.Quarantined...)
		res.QuarantinePruned = append(res.QuarantinePruned, b.QuarantinePruned...)
		for j, m := range b.Messages {
			key := m.DedupeKey()
			if seen[m.MessageID] || seen[key] {
				res.Duplicates++
				if !seen[m.MessageID] {
					c.store.warnf("dropped message %s from %s as a duplicate: it carries the signed origin id %s of a message already delivered under another local id",
						safeText(m.MessageID, 90), safeText(m.From, 90), safeText(key, 90))
				}
				continue
			}
			seen[m.MessageID] = true
			seen[key] = true
			visible = append(visible, m)
			slots = append(slots, inboxSlot{page: p, raw: j})
		}
		res.More = b.More
		progressed := b.Cursor != "" && b.Cursor != cursor
		if progressed {
			cursor = b.Cursor
		}
		if !b.More || !progressed || len(visible) >= limit {
			break
		}
	}

	var released []Message
	if opts.ReleaseQuarantine {
		released = c.inboxCollectRelease(cred, pages, seenBefore, seen, limit-len(visible), &res)
	}

	// Admit sees the releasable messages first, then the bus's.
	offered := append(append([]Message(nil), released...), visible...)
	n := len(offered)
	if opts.Admit != nil {
		n = opts.Admit(append([]Message(nil), offered...))
		if n < 0 {
			n = 0
		}
		if n > len(offered) {
			n = len(offered)
		}
	}
	kr := n
	if kr > len(released) {
		kr = len(released)
	}
	k := n - kr
	res.Released = append(res.Released, released[:kr]...)
	res.ReleasePending += len(released) - kr
	res.Messages = append(res.Messages, visible[:k]...)
	res.Unread = len(visible) - k

	commit := cursor
	if k < len(visible) && !opts.Peek {
		commit, err = c.inboxCommitCursor(ctx, pages, slots[k])
		if err != nil {
			return res, err
		}
	}
	if opts.Peek {
		commit = start
	}
	res.Cursor = commit

	// Release step 2: the durable released marker, BEFORE the hand-off, so a
	// crash after it never delivers these again (at most once).
	if len(res.Released) > 0 {
		if merr := c.quarantineStore().releaseMark(res.Released); merr != nil {
			res.Cursor = start
			res.Released = []Message{}
			return res, merr
		}
		if err := inboxReleaseCrash("marked"); err != nil {
			return res, err
		}
	}

	if opts.Deliver != nil {
		if derr := opts.Deliver(res); derr != nil {
			// The hand-off failed, so the released messages go back to the
			// quarantine and a later call delivers them.
			if len(res.Released) > 0 {
				c.quarantineStore().releaseUndo(res.Released)
			}
			res.Cursor = start
			return res, derr
		}
	}

	if len(res.Released) > 0 {
		if err := inboxReleaseCrash("delivered"); err != nil {
			return res, err
		}
		c.quarantineStore().releaseFinish(res.Released)
		ids := make([]string, 0, 2*len(res.Released))
		for _, m := range res.Released {
			ids = appendSeenIDs(ids, m)
		}
		// Recorded now, not after the cursor commit: these did not come from
		// the cursor, and a copy the bus serves later must count as a
		// duplicate even if the cursor save below fails.
		if serr := c.store.recordInboxSeen(agentID, busID, ids); serr != nil {
			c.store.warnf("could not record released message ids in %s (%s); a later copy of them from the bus will not be suppressed",
				inboxSeenFileName, causeText(serr))
		}
	}
	if opts.Peek {
		if opts.PeekSeen != nil {
			c.inboxRecordPeekSeen(agentID, busID, res, opts.PeekSeen(res))
		}
		return res, nil
	}

	if commit != start {
		if serr := c.store.SetCursor(agentID, busID, commit); serr != nil {
			res.Cursor = start
			return res, serr
		}
	}

	if len(res.Messages) > 0 {
		ids := make([]string, 0, 2*len(res.Messages))
		for _, m := range res.Messages {
			ids = appendSeenIDs(ids, m)
		}
		if serr := c.store.recordInboxSeen(agentID, busID, ids); serr != nil {
			// The cursor is already past these messages, so nothing is lost:
			// the seen-set only suppresses redeliveries. Warn and succeed.
			c.store.warnf("could not record delivered message ids in %s (%s); a later redelivery of them will not be suppressed",
				inboxSeenFileName, causeText(serr))
		}
	}
	return res, nil
}

// DedupeKey is the id to deduplicate m on: the id its signature covers. For a
// RELAYED message (CorrelationKey set and different from MessageID) that is
// the ORIGIN bus's id, CorrelationKey; otherwise it is MessageID. A bus can
// re-serve a relayed message's signed bytes under a fresh local MessageID and
// the copy still verifies, so a deduplicating caller keys on this, not on
// MessageID (SIGN-9-FU-ORIGIN-DEDUPE).
//
// The branch is the same one signingMessage (canonical.go) uses to choose the
// signed id, and a test asserts the two agree. It reads the bus's answer
// (CorrelationKey) and does not re-derive it. It is meaningful for a message
// that Read delivered, i.e. one that verified.
func (m Message) DedupeKey() string {
	if m.CorrelationKey != "" && m.CorrelationKey != m.MessageID {
		return m.CorrelationKey
	}
	return m.MessageID
}

// appendSeenIDs appends the ids the seen-set records for m: its MessageID and,
// when different, its DedupeKey.
func appendSeenIDs(ids []string, m Message) []string {
	ids = append(ids, m.MessageID)
	if k := m.DedupeKey(); k != m.MessageID {
		ids = append(ids, k)
	}
	return ids
}

// inboxReleaseCrash is a test seam for the crash-injection tests of the
// release path (inbox_release_test.go). A non-nil error from it makes Inbox
// return at once at that stage, with no further step, as a killed process
// would. Production never sets it.
var inboxReleaseCrash = func(stage string) error { return nil }

// inboxCollectRelease is release step 1 for Inbox: it collects, verifies and
// reports held messages of senders that now have a pinned key, and returns at
// most room verified ones. A quarantine failure is a store warning, not an
// error: the bus read still delivers, and the next call tries again.
//
// seenBefore is the seen-set as it was before this call; seenNow also holds
// the ids of the bus messages this call read. releaseCollect matches held
// messages by their LOCAL id only; the signed origin id (DedupeKey) of what it
// returns is checked here. A verified held message whose DedupeKey was already
// delivered before this call is removed from the quarantine without delivery,
// counted in Duplicates and logged. One whose DedupeKey was read from the bus
// in this call, or is shared with another held message released by this call,
// stays held: the next call's seen-set decides.
func (c *Client) inboxCollectRelease(cred Credential, pages []inboxPage, seenBefore, seenNow map[string]bool, room int, res *InboxResult) []Message {
	if room < 0 {
		room = 0
	}
	ownBus, _ := qualifyingBusID(cred.AgentID)
	// A held id that the bus served again in this read, whatever Read did
	// with it, is left for a later call: this call already reports the bus
	// copy (delivered, rejected or quarantined), and reporting the held copy
	// too would show one message twice. Next time the seen-set decides.
	skip := map[string]bool{}
	for _, p := range pages {
		for _, m := range p.batch.Messages {
			skip[m.MessageID] = true
		}
		for _, rj := range p.batch.Rejected {
			skip[rj.MessageID] = true
		}
		for _, qn := range p.batch.Quarantined {
			skip[qn.MessageID] = true
		}
	}
	rs, err := c.quarantineStore().releaseCollect(c.keyRing(), cred.AgentID, ownBus, seenBefore, skip, room)
	if err != nil {
		c.store.warnf("could not release held messages from the quarantine (%s); they stay held and the next read tries again", causeText(err))
	}
	res.Rejected = append(res.Rejected, rs.Rejected...)
	res.QuarantineUnreleasable = append(res.QuarantineUnreleasable, rs.Unreleasable...)
	res.ReleasePending += rs.Pending

	out := make([]Message, 0, len(rs.Verified))
	var dups []Message
	taken := map[string]bool{}
	for _, m := range rs.Verified {
		key := m.DedupeKey()
		switch {
		case seenBefore[key]:
			dups = append(dups, m)
		case seenNow[key] || taken[key]:
			// Left held for a later call.
		default:
			taken[key] = true
			out = append(out, m)
		}
	}
	if len(dups) > 0 {
		// Remove the held copies through the release marker, as for a
		// delivery, but deliver nothing: their signed origin id was delivered
		// already. If the mark fails they stay held and the next call retries.
		q := c.quarantineStore()
		if merr := q.releaseMark(dups); merr != nil {
			c.store.warnf("could not remove %d held duplicate message(s) from the quarantine (%s); they stay held and are not delivered", len(dups), causeText(merr))
		} else {
			q.releaseFinish(dups)
			for _, m := range dups {
				res.Duplicates++
				c.store.warnf("removed held message %s from %s without delivering it: its signed origin id %s was already delivered under another local id",
					safeText(m.MessageID, 90), safeText(m.From, 90), safeText(m.DedupeKey(), 90))
			}
		}
	}
	return out
}

// inboxRecordPeekSeen records the ids in want that name one of res.Messages.
// An id the caller returns that was not delivered by this call is ignored, so
// a caller cannot suppress a message it never showed.
func (c *Client) inboxRecordPeekSeen(agentID, busID string, res InboxResult, want []string) {
	delivered := make(map[string]*Message, len(res.Messages))
	for i := range res.Messages {
		delivered[res.Messages[i].MessageID] = &res.Messages[i]
	}
	ids := make([]string, 0, 2*len(want))
	for _, id := range want {
		if m := delivered[id]; m != nil {
			ids = appendSeenIDs(ids, *m)
			delivered[id] = nil
		}
	}
	if len(ids) == 0 {
		return
	}
	if err := c.store.recordInboxSeen(agentID, busID, ids); err != nil {
		c.store.warnf("could not record delivered message ids in %s (%s); a later read may show them again",
			inboxSeenFileName, causeText(err))
	}
}

// inboxCommitCursor returns the position just before the first unadmitted
// message, which lives at slot. See the file comment.
func (c *Client) inboxCommitCursor(ctx context.Context, pages []inboxPage, slot inboxSlot) (string, error) {
	pg := pages[slot.page]
	// slot.raw indexes the VERIFIED messages. The re-read's Limit counts what
	// the BUS sends, which includes messages Read rejected or quarantined
	// (SIGN-9), so it is the bus's own position of the first unadmitted
	// message (Batch.rawPos). Using the filtered index would stop the re-read
	// early, which only redelivers; using a larger one would skip.
	limit := slot.raw
	if slot.raw < len(pg.batch.rawPos) {
		limit = pg.batch.rawPos[slot.raw]
	}
	if slot.raw == 0 || limit == 0 {
		return pg.start, nil
	}
	b, err := c.Read(ctx, ReadOptions{Cursor: pg.start, Limit: limit})
	if err != nil {
		return "", err
	}
	want := pg.batch.Messages[:slot.raw]
	if len(b.Messages) == 0 || len(b.Messages) > len(want) || b.Cursor == "" {
		return pg.start, nil
	}
	for i, m := range b.Messages {
		if m.MessageID != want[i].MessageID {
			return pg.start, nil
		}
	}
	return b.Cursor, nil
}

// ErrInboxBusy is wrapped by the error an exclusive Inbox returns when another
// process held the inbox delivery lock for the whole wait. Nothing was read and
// nothing moved; the messages are delivered by a later call.
var ErrInboxBusy = errors.New("another inbox delivery on this credential store is in progress")

// inboxDeliverFile is the inbox delivery lock. It guards no document: name is
// set only so the descriptor is distinct from every other one, and no file of
// that name is ever written.
var inboxDeliverFile = storeFile{
	op:       "inbox",
	name:     "inbox-deliver",
	lockName: "inbox-deliver.lock",
	what:     "the inbox delivery",
	lockWhat: "the inbox delivery lock",
	busyWhat: "the inbox for this identity",
}

// lockInboxDelivery takes the inbox delivery lock. The error wraps
// ErrInboxBusy only when the wait timed out (lockFile's timeout error has no
// cause) AND the lock file is still there AND its age is between 0 and
// lockStaleAfter, which is what a live holder looks like. A lock with a future
// mtime, or a stale one lockFile could not break (another owner, unreadable),
// would time out on every call; it is returned as lockFile reported it, so the
// caller treats it as a failure rather than as contention. Any other failure
// (an unwritable store) is returned unchanged too.
func (s *Store) lockInboxDelivery() (func(), error) {
	release, err := s.lockFile(inboxDeliverFile)
	if err == nil {
		return release, nil
	}
	var ce *Error
	if !errors.As(err, &ce) || ce.Err != nil {
		return nil, err
	}
	fi, serr := os.Lstat(filepath.Join(s.dir, inboxDeliverFile.lockName))
	if serr != nil {
		return nil, err
	}
	if age := time.Since(fi.ModTime()); age < 0 || age > lockStaleAfter {
		return nil, err
	}
	return nil, wrapError(KindConfig, inboxDeliverFile.op, ce.Message, ce.Remedy, ErrInboxBusy)
}

// The seen-set file. Same atomic save and ownership-token lock as
// cursors.json, with its own file and lock (store.go, storeFile).
const (
	inboxSeenFileName     = "inbox-seen.json"
	inboxSeenLockFileName = "inbox-seen.lock"

	// inboxSeenFormatVersion is this file's own schema version. A file with
	// any other version is ignored with a warning, like cursors.json.
	inboxSeenFormatVersion = 1

	// maxInboxSeenIDs bounds the ids kept per (agent, bus). The oldest are
	// dropped first. It is four times MaxInboxLimit, so the ids of the last
	// few full reads survive.
	maxInboxSeenIDs = 1024

	// maxInboxSeenKeys bounds the (agent, bus) records in the file; the
	// least recently updated is evicted.
	maxInboxSeenKeys = 64

	// maxInboxSeenIDLen bounds one stored id. A server-minted message id is
	// far shorter; a longer value is not one the bus issued.
	maxInboxSeenIDLen = 256
)

var inboxSeenFile = storeFile{
	op:       "inbox seen-set",
	name:     inboxSeenFileName,
	lockName: inboxSeenLockFileName,
	what:     "the inbox seen-set file",
	lockWhat: "the inbox seen-set lock",
	busyWhat: "the inbox seen-set file",
}

type inboxSeenRecord struct {
	AgentID   string   `json:"agent_id"`
	BusID     string   `json:"bus_id"`
	IDs       []string `json:"message_ids"`
	UpdatedAt string   `json:"updated_at"`
}

type inboxSeenData struct {
	Version int               `json:"version"`
	Records []inboxSeenRecord `json:"records"`
}

func (s *Store) inboxSeenPath() string { return filepath.Join(s.dir, inboxSeenFileName) }

// inboxSeen returns the recorded ids for (agentID, busID) as a set. It never
// fails: a missing file is empty, and a damaged one is empty with a warning.
func (s *Store) inboxSeen(agentID, busID string) map[string]bool {
	set := map[string]bool{}
	d, ok := s.loadInboxSeen()
	if !ok {
		return set
	}
	for _, rec := range d.Records {
		if rec.AgentID != agentID || rec.BusID != busID {
			continue
		}
		for _, id := range rec.IDs {
			set[id] = true
		}
	}
	return set
}

// recordInboxSeen appends ids to the (agentID, busID) record under the lock,
// keeping the newest maxInboxSeenIDs.
func (s *Store) recordInboxSeen(agentID, busID string, ids []string) error {
	release, err := s.lockFile(inboxSeenFile)
	if err != nil {
		return err
	}
	defer release()
	s.sweepTempFiles(inboxSeenFile)

	d, ok := s.loadInboxSeen()
	if !ok {
		d = inboxSeenData{}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	i := -1
	for j := range d.Records {
		if d.Records[j].AgentID == agentID && d.Records[j].BusID == busID {
			i = j
			break
		}
	}
	if i < 0 {
		d.Records = append(d.Records, inboxSeenRecord{AgentID: agentID, BusID: busID})
		i = len(d.Records) - 1
	}
	rec := &d.Records[i]
	have := make(map[string]bool, len(rec.IDs))
	for _, id := range rec.IDs {
		have[id] = true
	}
	for _, id := range ids {
		if id == "" || len(id) > maxInboxSeenIDLen || have[id] {
			continue
		}
		have[id] = true
		rec.IDs = append(rec.IDs, id)
	}
	if len(rec.IDs) > maxInboxSeenIDs {
		rec.IDs = append([]string(nil), rec.IDs[len(rec.IDs)-maxInboxSeenIDs:]...)
	}
	rec.UpdatedAt = now

	if len(d.Records) > maxInboxSeenKeys {
		sort.SliceStable(d.Records, func(a, b int) bool {
			return seenUpdatedAt(d.Records[a]).Before(seenUpdatedAt(d.Records[b]))
		})
		d.Records = append([]inboxSeenRecord(nil), d.Records[len(d.Records)-maxInboxSeenKeys:]...)
	}
	d.Version = inboxSeenFormatVersion
	return s.saveJSON(inboxSeenFile, d)
}

func seenUpdatedAt(rec inboxSeenRecord) time.Time {
	t, err := time.Parse(time.RFC3339Nano, rec.UpdatedAt)
	if err != nil {
		return time.Time{}
	}
	return t
}

// loadInboxSeen reads the seen-set file. ok is false when nothing usable is
// there, which is not an error. Oversized or empty ids and over-long records
// are dropped on load, so a hand-edited file cannot grow memory without bound.
func (s *Store) loadInboxSeen() (inboxSeenData, bool) {
	b, err := os.ReadFile(s.inboxSeenPath())
	if errors.Is(err, fs.ErrNotExist) {
		return inboxSeenData{Version: inboxSeenFormatVersion}, true
	}
	if err != nil {
		s.warnf("cannot read the inbox seen-set file %s (%s); duplicates already delivered by `inbox` may be shown again", inboxSeenFileName, causeText(err))
		return inboxSeenData{}, false
	}
	var d inboxSeenData
	if err := json.Unmarshal(b, &d); err != nil {
		s.warnf("the inbox seen-set file %s is not valid JSON; ignoring it, so duplicates already delivered by `inbox` may be shown again", inboxSeenFileName)
		return inboxSeenData{}, false
	}
	if d.Version != inboxSeenFormatVersion {
		s.warnf("the inbox seen-set file %s is format version %d and this build understands version %d; ignoring it",
			inboxSeenFileName, d.Version, inboxSeenFormatVersion)
		return inboxSeenData{}, false
	}
	if len(d.Records) > maxInboxSeenKeys {
		d.Records = d.Records[len(d.Records)-maxInboxSeenKeys:]
	}
	for i := range d.Records {
		ids := d.Records[i].IDs[:0]
		for _, id := range d.Records[i].IDs {
			if id != "" && len(id) <= maxInboxSeenIDLen {
				ids = append(ids, id)
			}
		}
		if len(ids) > maxInboxSeenIDs {
			ids = ids[len(ids)-maxInboxSeenIDs:]
		}
		d.Records[i].IDs = ids
	}
	return d, true
}
