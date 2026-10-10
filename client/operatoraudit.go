package client

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// GET /v1/operator/audit (ADMIN-7): page through the bus's message audit
// trail as an authenticated operator. The client half of
// internal/httpapi/operatoraudit.go.
//
// An entry is METADATA ONLY: the trail holds no message body (invariant 6) and
// this decoder refuses a body with any key it does not model.
//
// An entry means "the bus wrote this audit record", NOT "the bus accepted this
// message": the bus writes the audit record between the WAL prepare and the
// WAL commit, so a crash or an aborted write can leave a record for a message
// that was never acknowledged. PrepareIndex is what an offline check pairs
// with the WAL commit; nothing here calls a message accepted.

const routeOperatorAudit = "/v1/operator/audit"

// operatorAuditOp names this operation in *Error.Op.
const operatorAuditOp = "operator audit"

// ErrorCodeAuditStreamReplaced is the bus's code for a cursor that no longer
// names a position in the trail: the trail was replaced, quarantined or
// truncated since the cursor was issued. HTTP 409. Restart with no cursor and
// de-duplicate on MessageID (AuditFollower does both).
const ErrorCodeAuditStreamReplaced = "audit_stream_replaced"

// Paging bounds, mirroring internal/httpapi (OperatorAuditDefaultLimit,
// OperatorAuditMaxLimit).
const (
	AuditDefaultLimit = 100
	AuditMaxLimit     = 1000
)

// Stop values: why one page ended.
const (
	// AuditStopEnd: every record in the trail was read. More may be appended.
	AuditStopEnd = "end"
	// AuditStopBound: the page filled. Resume at NextCursor.
	AuditStopBound = "bound"
	// AuditStopTornTail: the trail ends partway through a record (Tail). It is
	// usually an append in flight; Tail.Alarm says it has persisted.
	AuditStopTornTail = "torn-tail"
	// AuditStopDamaged: the record at Tail.Offset does not verify. Nothing at
	// or past it was returned.
	AuditStopDamaged = "damaged"
)

// Field bounds the bus's audit writer enforces (internal/wal/audit.go), used
// here to refuse a body no bus could have produced.
const (
	auditMaxIDBytes     = 512
	auditMaxRecipients  = 1024
	auditMaxBusPath     = 256
	auditMaxReasonBytes = 4096
)

// auditCursorShape is what this client accepts as a cursor. Cursors are
// opaque; this only bounds the characters a hostile bus can make us send back.
var auditCursorShape = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// AuditOptions positions and bounds one Audit call.
type AuditOptions struct {
	// After is a NextCursor (or a Tail.SkipCursor) from a previous page; ""
	// starts at the beginning of the trail.
	After string
	// Limit is the most entries to return, 1..AuditMaxLimit; 0 uses the bus
	// default (AuditDefaultLimit). The bus may return fewer to keep a page
	// under its byte bound.
	Limit int
}

// AuditEntry is one audit record. There is no body field.
//
// MessageID, Sender, Recipients and BusPath are ids the bus recorded; the
// trail accepts any bytes there, so pass them through TerminalSafe before
// printing them to a terminal.
type AuditEntry struct {
	MessageID     string    `json:"message_id"`
	Seq           uint64    `json:"seq"`
	Sender        string    `json:"sender"`
	Broadcast     bool      `json:"broadcast"`
	Recipients    []string  `json:"recipients"`
	BusPath       []string  `json:"bus_path"`
	SentAt        time.Time `json:"sent_at"`
	Size          int64     `json:"size"`
	ContentSHA256 string    `json:"content_sha256"`
	// Index is the record's position in the trail FILE; it restarts when the
	// trail is replaced. Use MessageID or Seq for identity.
	Index uint64 `json:"index"`
	// PrepareIndex is the WAL prepare index the message was written under.
	PrepareIndex uint64 `json:"prepare_index"`
}

// AuditTail is where and why a page stopped short (stop torn-tail or damaged).
type AuditTail struct {
	Offset int64  `json:"offset"`
	Reason string `json:"reason"`
	// FrameIntact and SkipCursor: only for a damaged record whose length was
	// verified. Passing SkipCursor as After skips that record; doing so is the
	// caller's decision and the loss is then counted in the next page's Gaps.
	FrameIntact bool   `json:"frame_intact"`
	SkipCursor  string `json:"skip_cursor,omitempty"`
	// FirstSeen and PersistedSeconds: how long the bus has seen a torn tail at
	// this offset. Zero for damage.
	FirstSeen        time.Time `json:"first_seen"`
	PersistedSeconds float64   `json:"persisted_seconds"`
	// Alarm: a torn tail has stayed at this offset longer than an append
	// takes. Report it as damage or a stuck writer, not as an append in
	// flight.
	Alarm bool `json:"alarm"`
}

// AuditPage is one Audit call's answer.
type AuditPage struct {
	Entries []AuditEntry `json:"entries"`
	// Stop is AuditStopEnd, AuditStopBound, AuditStopTornTail or
	// AuditStopDamaged.
	Stop string `json:"stop"`
	// NextCursor resumes after the last entry. Always set.
	NextCursor string `json:"next_cursor"`
	// Gaps counts holes in the trail's index sequence among these entries (and
	// between the cursor and the first): records the bus's recovery
	// discarded. They are LOSSES; show them.
	Gaps int `json:"gaps"`
	// SnapshotSize is the trail's size in bytes when the bus read it.
	SnapshotSize int64 `json:"snapshot_size"`
	// Tail is set for AuditStopTornTail and AuditStopDamaged, nil otherwise.
	Tail *AuditTail `json:"tail"`
}

// Wire shapes. Each implements strictEnvelope, so decodeStrict refuses a
// missing key as well as an unknown one.
type auditPageWire struct {
	Entries      []json.RawMessage `json:"entries"`
	Stop         string            `json:"stop"`
	NextCursor   string            `json:"next_cursor"`
	Gaps         int               `json:"gaps"`
	SnapshotSize int64             `json:"snapshot_size"`
	Tail         json.RawMessage   `json:"tail"`
}

func (*auditPageWire) requiredResponseFields() []string {
	return []string{"entries", "stop", "next_cursor", "gaps", "snapshot_size", "tail"}
}

type auditEntryWire struct {
	MessageID     string   `json:"message_id"`
	Seq           uint64   `json:"seq"`
	Sender        string   `json:"sender"`
	Broadcast     bool     `json:"broadcast"`
	Recipients    []string `json:"recipients"`
	BusPath       []string `json:"bus_path"`
	SentAt        string   `json:"sent_at"`
	Size          int64    `json:"size"`
	ContentSHA256 string   `json:"content_sha256"`
	Index         uint64   `json:"index"`
	PrepareIndex  uint64   `json:"prepare_index"`
}

func (*auditEntryWire) requiredResponseFields() []string {
	return []string{"message_id", "seq", "sender", "broadcast", "recipients", "bus_path", "sent_at", "size", "content_sha256", "index", "prepare_index"}
}

type auditTailWire struct {
	Offset           int64   `json:"offset"`
	Reason           string  `json:"reason"`
	FrameIntact      bool    `json:"frame_intact"`
	SkipCursor       string  `json:"skip_cursor"`
	FirstSeen        string  `json:"first_seen"`
	PersistedSeconds float64 `json:"persisted_seconds"`
	Alarm            bool    `json:"alarm"`
}

func (*auditTailWire) requiredResponseFields() []string {
	return []string{"offset", "reason", "frame_intact", "skip_cursor", "first_seen", "persisted_seconds", "alarm"}
}

// Audit reads one page of the bus's audit trail as the operator. It writes
// nothing on the bus.
//
// Errors: a bad After or Limit is KindUsage before any I/O. A replaced or
// truncated trail is an *Error with Code ErrorCodeAuditStreamReplaced (HTTP
// 409): restart with After "" and de-duplicate on MessageID. A 404 is
// KindVersionSkew (the bus predates ADMIN-7). A body that is not exactly the
// documented shape is KindServer.
func (o *Operator) Audit(ctx context.Context, opts AuditOptions) (AuditPage, error) {
	const op = operatorAuditOp
	if opts.Limit < 0 || opts.Limit > AuditMaxLimit {
		return AuditPage{}, newError(KindUsage, op, "limit must be 1-"+strconv.Itoa(AuditMaxLimit)+" (or 0 for the bus default)", "")
	}
	if opts.After != "" && !auditCursorShape.MatchString(opts.After) {
		return AuditPage{}, newError(KindUsage, op, "the cursor is not one the bus issued", "pass a next_cursor or skip_cursor from a previous page, or no cursor to start at the beginning")
	}
	q := url.Values{}
	if opts.After != "" {
		q.Set("after", opts.After)
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	path := routeOperatorAudit
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	ctx, cancel := o.withTimeout(ctx)
	defer cancel()
	var raw json.RawMessage
	if err := o.authed(ctx, op, http.MethodGet, path, nil, &raw); err != nil {
		var e *Error
		if errors.As(err, &e) {
			switch {
			case e.Status == http.StatusNotFound:
				e.Message = "the bus does not serve the operator audit route (" + routeOperatorAudit + ")"
				e.Remedy = "the bus predates ADMIN-7; upgrade the bus"
			case e.Status == http.StatusConflict && e.Code == ErrorCodeAuditStreamReplaced:
				e.Message = "the audit trail was replaced or truncated since this cursor was issued"
				e.Remedy = "restart with no cursor and skip entries whose message_id was already seen"
			}
		}
		return AuditPage{}, err
	}
	limit := opts.Limit
	if limit == 0 {
		limit = AuditMaxLimit
	}
	return decodeAuditPage(raw, limit)
}

// decodeAuditPage is Audit's body check, separate so a test can feed it bodies
// directly.
func decodeAuditPage(raw []byte, limit int) (AuditPage, error) {
	const op = operatorAuditOp
	bad := func(what string, cause error) (AuditPage, error) {
		return AuditPage{}, wrapError(KindServer, op,
			"the bus answered operator audit with "+what,
			"check the bus URL and fingerprint point at an agent-bus server built with ADMIN-7", cause)
	}
	var w auditPageWire
	if err := decodeStrict(raw, &w); err != nil {
		return bad("a body that is not the expected JSON", err)
	}
	if err := refuseNullFields(raw, "entries", "stop", "next_cursor", "gaps", "snapshot_size"); err != nil {
		return bad("a body that is not the expected JSON", err)
	}
	switch w.Stop {
	case AuditStopEnd, AuditStopBound, AuditStopTornTail, AuditStopDamaged:
	default:
		return bad("an unknown stop reason", nil)
	}
	if !auditCursorShape.MatchString(w.NextCursor) {
		return bad("an empty or malformed next_cursor", nil)
	}
	if w.Gaps < 0 || w.SnapshotSize < 0 {
		return bad("a negative gaps or snapshot_size", nil)
	}
	if len(w.Entries) > limit {
		return bad("more entries than the limit asked for", nil)
	}
	out := AuditPage{
		Entries:      make([]AuditEntry, 0, len(w.Entries)),
		Stop:         w.Stop,
		NextCursor:   w.NextCursor,
		Gaps:         w.Gaps,
		SnapshotSize: w.SnapshotSize,
	}
	var lastIndex uint64
	for _, re := range w.Entries {
		e, why := decodeAuditEntry(re)
		if why != "" {
			return bad("a malformed entry: "+why, nil)
		}
		if e.Index <= lastIndex {
			return bad("entries out of index order", nil)
		}
		lastIndex = e.Index
		out.Entries = append(out.Entries, e)
	}

	wantTail := w.Stop == AuditStopTornTail || w.Stop == AuditStopDamaged
	if isJSONNull(w.Tail) {
		if wantTail {
			return bad("stop "+w.Stop+" without a tail", nil)
		}
		return out, nil
	}
	if !wantTail {
		return bad("a tail for stop "+w.Stop, nil)
	}
	var tw auditTailWire
	if err := decodeStrict(w.Tail, &tw); err != nil {
		return bad("a malformed tail", err)
	}
	if err := refuseNullFields(w.Tail, tw.requiredResponseFields()...); err != nil {
		return bad("a malformed tail", err)
	}
	if tw.Offset < 0 || tw.Reason == "" || len(tw.Reason) > auditMaxReasonBytes {
		return bad("a tail with a negative offset or an empty or oversized reason", nil)
	}
	if math.IsNaN(tw.PersistedSeconds) || math.IsInf(tw.PersistedSeconds, 0) || tw.PersistedSeconds < 0 {
		return bad("a tail with a negative or non-finite persisted_seconds", nil)
	}
	if tw.SkipCursor != "" && (!tw.FrameIntact || w.Stop != AuditStopDamaged || !auditCursorShape.MatchString(tw.SkipCursor)) {
		return bad("a skip_cursor for a record that cannot be skipped, or a malformed one", nil)
	}
	tail := &AuditTail{
		Offset:           tw.Offset,
		Reason:           tw.Reason,
		FrameIntact:      tw.FrameIntact,
		SkipCursor:       tw.SkipCursor,
		PersistedSeconds: tw.PersistedSeconds,
		Alarm:            tw.Alarm,
	}
	if tw.FirstSeen != "" {
		t, err := time.Parse(time.RFC3339Nano, tw.FirstSeen)
		if err != nil {
			return bad("a tail with a malformed first_seen", err)
		}
		tail.FirstSeen = t
	}
	if w.Stop == AuditStopDamaged && (tw.Alarm || tw.FirstSeen != "") {
		return bad("a torn-tail alarm on a damaged record", nil)
	}
	out.Tail = tail
	return out, nil
}

// decodeAuditEntry checks one entry against the audit writer's own rules. It
// returns a reason, or "" when the entry is well formed.
func decodeAuditEntry(raw json.RawMessage) (AuditEntry, string) {
	var w auditEntryWire
	if err := decodeStrict(raw, &w); err != nil {
		return AuditEntry{}, "not the expected JSON"
	}
	if err := refuseNullFields(raw, w.requiredResponseFields()...); err != nil {
		return AuditEntry{}, "a null field"
	}
	idOK := func(s string) bool { return s != "" && len(s) <= auditMaxIDBytes }
	if !idOK(w.MessageID) || !idOK(w.Sender) {
		return AuditEntry{}, "an empty or oversized message_id or sender"
	}
	if w.Seq == 0 || w.Index == 0 || w.PrepareIndex == 0 || w.Size < 0 {
		return AuditEntry{}, "a zero seq, index or prepare_index, or a negative size"
	}
	if w.Broadcast != (len(w.Recipients) == 0) || len(w.Recipients) > auditMaxRecipients {
		return AuditEntry{}, "recipients that do not match the broadcast flag"
	}
	for _, r := range w.Recipients {
		if !idOK(r) {
			return AuditEntry{}, "an empty or oversized recipient"
		}
	}
	if len(w.BusPath) == 0 || len(w.BusPath) > auditMaxBusPath {
		return AuditEntry{}, "an empty or oversized bus_path"
	}
	for _, b := range w.BusPath {
		if !idOK(b) {
			return AuditEntry{}, "an empty or oversized bus id in bus_path"
		}
	}
	if !isLowerHex64(w.ContentSHA256) {
		return AuditEntry{}, "a content_sha256 that is not 64 lowercase hex characters"
	}
	sentAt, err := time.Parse(time.RFC3339Nano, w.SentAt)
	if err != nil {
		return AuditEntry{}, "a malformed sent_at"
	}
	return AuditEntry{
		MessageID:     w.MessageID,
		Seq:           w.Seq,
		Sender:        w.Sender,
		Broadcast:     w.Broadcast,
		Recipients:    w.Recipients,
		BusPath:       w.BusPath,
		SentAt:        sentAt,
		Size:          w.Size,
		ContentSHA256: w.ContentSHA256,
		Index:         w.Index,
		PrepareIndex:  w.PrepareIndex,
	}, ""
}

func isLowerHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// AuditFollower: the resume, restart and de-duplicate rules in one place, for
// `agent-bus operator audit -follow` and the TUI audit pane.
// ---------------------------------------------------------------------------

// MaxAuditFollowerSeen is how many message ids an AuditFollower remembers for
// de-duplication.
//
// After a restart the follower is CATCHING UP: it re-reads the new trail from
// its start and drops every id it remembers. While catching up, ids it has not
// seen are delivered but not yet remembered, so they cannot evict remembered
// ids the re-read has not reached yet (doing so made de-duplication fail for
// the whole trail once it held more than this many records). They are
// remembered when the re-read reaches the end of the trail (a page whose stop
// is not "bound"). So: of a trail of N records, every id among the last
// MaxAuditFollowerSeen delivered before the restart is suppressed; an id older
// than that can be delivered again. At most MaxAuditFollowerSeen ids are held
// pending; past that, the newest pending ids are not remembered. If the trail
// is replaced AGAIN while catching up, the pending ids are remembered at that
// point, before the new re-read starts.
const MaxAuditFollowerSeen = 1 << 16

// AuditFollowPage is one AuditFollower.Next result.
type AuditFollowPage struct {
	AuditPage
	// Restarted is true when the trail was replaced or truncated and this
	// page was read from the beginning of the new trail.
	Restarted bool
	// Duplicates counts entries dropped because their message id had already
	// been delivered. It is normally non-zero only after a restart.
	Duplicates int
}

// AuditFollower pages through the trail across calls. It is not safe for
// concurrent use.
type AuditFollower struct {
	op     *Operator
	cursor string
	limit  int
	seen   map[string]struct{}
	order  []string
	next   int

	// catchingUp is set by a restart and cleared when the re-read reaches the
	// end of the trail; pending holds the ids delivered meanwhile.
	catchingUp bool
	pending    []string
}

// NewAuditFollower starts at after ("" for the beginning) with page size limit
// (0 for the bus default).
func (o *Operator) NewAuditFollower(after string, limit int) *AuditFollower {
	return &AuditFollower{op: o, cursor: after, limit: limit, seen: make(map[string]struct{})}
}

// Cursor is the position the next call reads from.
func (f *AuditFollower) Cursor() string { return f.cursor }

// Next reads one page from the current position and advances it. On
// ErrorCodeAuditStreamReplaced it restarts from the beginning ONCE within the
// call and drops entries already delivered. A torn tail or damage is returned
// as a page (Stop, Tail), never as an error; the position stays before it, so
// polling Next again re-reads it, and the bus's Tail.Alarm reports a torn tail
// that persists. Next never follows a SkipCursor by itself.
func (f *AuditFollower) Next(ctx context.Context) (AuditFollowPage, error) {
	page, err := f.op.Audit(ctx, AuditOptions{After: f.cursor, Limit: f.limit})
	restarted := false
	if err != nil {
		var e *Error
		if !errors.As(err, &e) || e.Code != ErrorCodeAuditStreamReplaced || f.cursor == "" {
			return AuditFollowPage{}, err
		}
		restarted = true
		page, err = f.op.Audit(ctx, AuditOptions{Limit: f.limit})
		if err != nil {
			return AuditFollowPage{}, err
		}
	}
	if restarted {
		// A second restart while still catching up: the ids delivered since
		// the first are not yet remembered. Remember them now, or the new
		// re-read would deliver them again.
		for _, id := range f.pending {
			f.remember(id)
		}
		f.pending = nil
		f.catchingUp = true
	}
	out := AuditFollowPage{AuditPage: page, Restarted: restarted}
	kept := page.Entries[:0:0]
	for _, e := range page.Entries {
		if _, dup := f.seen[e.MessageID]; dup {
			out.Duplicates++
			continue
		}
		if f.catchingUp {
			if len(f.pending) < MaxAuditFollowerSeen {
				f.pending = append(f.pending, e.MessageID)
			}
		} else {
			f.remember(e.MessageID)
		}
		kept = append(kept, e)
	}
	out.Entries = kept
	f.cursor = page.NextCursor
	if f.catchingUp && page.Stop != AuditStopBound {
		f.catchingUp = false
		for _, id := range f.pending {
			f.remember(id)
		}
		f.pending = nil
	}
	return out, nil
}

// remember records id, evicting the oldest once MaxAuditFollowerSeen is held.
func (f *AuditFollower) remember(id string) {
	if len(f.order) < MaxAuditFollowerSeen {
		f.order = append(f.order, id)
	} else {
		delete(f.seen, f.order[f.next])
		f.order[f.next] = id
		f.next = (f.next + 1) % MaxAuditFollowerSeen
	}
	f.seen[id] = struct{}{}
}
