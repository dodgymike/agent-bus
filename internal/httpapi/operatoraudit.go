package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dodgymike/agent-bus/internal/wal"
)

// GET /v1/operator/audit (ADMIN-7): page through this bus's message audit trail
// (bus.audit) as an authenticated OPERATOR. ACTION class on the operator plane
// (operatormount.go): a bearer operator token AND the client certificate it is
// bound to. An agent credential never reaches it.
//
// # WHO MAY READ IT
//
// The audit trail is the bus's whole social graph: who sent to whom, when, and
// how much. DECISIONS.md D5 (2026-08-08) kept it a co-located filesystem read.
// The operator's 2026-10-10 Q1 ruling NARROWED D5 for the operator principal
// only: an operator may read it through this route; agents never get it. So
// the route is on the operator plane and nowhere else, and it is not in the
// discovery document.
//
// # WHAT IT RETURNS: METADATA ONLY (invariant 6)
//
// Each entry is exactly the fields the audit record holds -- message id,
// sequence, sender, broadcast flag, recipients, traversed bus path, the
// time the bus recorded it, body size and content hash -- plus the record's index
// in the file and the WAL prepare index it was written under. The trail holds
// no message body, and this route has no field that could carry one.
// TestOperatorAuditFieldSetIsExhaustive pins the key set of the page, the
// entry and the tail.
//
// # "AUDITED" IS NOT "ACCEPTED"
//
// The bus writes the audit record AFTER the WAL prepare and BEFORE the WAL
// commit (internal/wal/audit.go), so the trail is a superset of accepted
// history: a crash or an aborted transaction between the two leaves an audit
// record for a message that was never acknowledged. This route does NOT pair
// entries with WAL commits -- doing so would mean scanning bus.wal per request,
// which is unbounded. An entry here therefore means "the bus wrote this audit
// record". prepare_index is returned so an offline check can pair it with the
// WAL commit that references it; nothing on this route calls a message
// accepted.
//
// # READING WHILE THE BUS APPENDS
//
// It reads through wal.StreamAudit, which takes no lock, writes nothing, opens
// bus.audit read-only on its own descriptor, and reads nothing past one fstat
// snapshot of the file size. The bus's writer is never waited on, so a read
// cannot delay a send. A frame cut by the snapshot is reported as stop
// "torn-tail" with nothing past it returned; a complete frame that fails
// verification is stop "damaged". Neither is hidden.
//
// # BOUNDED WORK PER REQUEST
//
// One request reads at most `limit` records (1..OperatorAuditMaxLimit) and at
// most operatorAuditMaxFrameBytes of frames, and returns at most
// operatorAuditMaxEntryBytes of encoded entries (the first entry is always
// returned so a large record cannot block the stream). At most
// operatorAuditMaxConcurrent reads run at once; a request beyond that is 503
// with Retry-After and reads nothing. A slot is released before the 200 body
// is written. The cursor is opaque but not trusted: a
// forged offset can only make StreamAudit report damage at that offset.
//
// # THE CURSOR AND A REPLACED TRAIL
//
// next_cursor encodes the resume offset, the last delivered index, and the
// trail file's device and inode. On resume the route compares the file at the
// path with the cursor's identity and then passes it to StreamAudit as
// SameFileAs, so a trail rewritten or quarantined since the cursor was issued
// (a new inode) is 409 audit_stream_replaced rather than a read at a
// meaningless offset. A cursor past the end of the file (the same inode,
// truncated by the bus's startup repair) is the same 409. The remedy for both
// is to restart with no cursor and de-duplicate on message_id.
//
// # A TORN TAIL THAT DOES NOT GO AWAY
//
// A torn tail is usually an append in flight, which completes in well under a
// second. ADMIN-6 records that a complete frame whose length field is damaged
// upward reads the same way, and that the only test is persistence: the same
// offset in the same file, torn, across polls. The route remembers the one
// torn-tail position it last saw and reports first_seen and persisted_seconds
// for it (first_seen is the earlier of that and the file's mtime, so a tail
// that was already stale raises the alarm on the first read); at
// OperatorAuditTornTailAlarmAfter it sets tail.alarm and logs a WARN once. That memory is one position per process, not per caller.
const RouteOperatorAudit = "/v1/operator/audit"

// Paging bounds for GET /v1/operator/audit.
const (
	// OperatorAuditDefaultLimit is the page size when limit is absent.
	OperatorAuditDefaultLimit = 100
	// OperatorAuditMaxLimit is the largest limit accepted.
	OperatorAuditMaxLimit = 1000
)

// OperatorAuditTornTailAlarmAfter is how long a torn tail may stay at the same
// offset of the same file before the route reports it as an alarm. A healthy
// append is one write of at most about 1 MiB (internal/wal/auditstream.go).
const OperatorAuditTornTailAlarmAfter = 5 * time.Second

const (
	// operatorAuditMaxFrameBytes is the StreamAudit frame budget per request.
	operatorAuditMaxFrameBytes = 1 << 20

	// operatorAuditMaxEntryBytes bounds the encoded entries in one response,
	// so the page stays under the client's 1 MiB response limit. Only the
	// FIRST entry may exceed it alone; the largest audit record the writer
	// accepts (128 KiB of variable fields, at most 6x after JSON escaping, plus
	// fixed structure) encodes well under 1 MiB.
	operatorAuditMaxEntryBytes = 768 << 10

	// operatorAuditMaxConcurrent is how many audit reads may run at once.
	operatorAuditMaxConcurrent = 4

	// operatorAuditMaxQueryBytes bounds the raw query string. A cursor is five
	// decimal numbers; limit is at most four digits.
	operatorAuditMaxQueryBytes = 256
)

// CodeAuditStreamReplaced is the stable ErrorResponse.Code for a cursor that
// no longer names a position in the trail (CONTRACTS-HTTP.md). Never renamed,
// never reused.
const CodeAuditStreamReplaced = "audit_stream_replaced"

// Stop values. They are wal.AuditStreamStop's String() values, pinned here as
// the wire contract so a rename there cannot silently change the wire.
const (
	OperatorAuditStopEnd      = "end"
	OperatorAuditStopBound    = "bound"
	OperatorAuditStopTornTail = "torn-tail"
	OperatorAuditStopDamaged  = "damaged"
)

// OperatorAuditResponse is GET /v1/operator/audit's body. Every key is always
// present. TestOperatorAuditFieldSetIsExhaustive pins the set.
type OperatorAuditResponse struct {
	// Entries are the audit records read, in file order. Never null.
	Entries []json.RawMessage `json:"entries"`
	// Stop is why the read stopped: end, bound, torn-tail or damaged.
	Stop string `json:"stop"`
	// NextCursor resumes after the last entry returned. Always set; opaque.
	NextCursor string `json:"next_cursor"`
	// Gaps counts holes in the index sequence among the entries returned,
	// including one between the cursor's index and the first entry. A hole is
	// a record the bus's recovery discarded: a loss.
	Gaps int `json:"gaps"`
	// SnapshotSize is the trail's size in bytes when this read opened it.
	SnapshotSize int64 `json:"snapshot_size"`
	// Tail is set for stop torn-tail and damaged, null otherwise.
	Tail *OperatorAuditTail `json:"tail"`
}

// OperatorAuditEntry is one audit record. THERE IS NO BODY FIELD AND THERE
// MUST NEVER BE ONE (invariant 6).
type OperatorAuditEntry struct {
	MessageID     string   `json:"message_id"`
	Seq           uint64   `json:"seq"`
	Sender        string   `json:"sender"`
	Broadcast     bool     `json:"broadcast"`
	Recipients    []string `json:"recipients"`
	BusPath       []string `json:"bus_path"`
	SentAt        string   `json:"sent_at"`
	Size          int64    `json:"size"`
	ContentSHA256 string   `json:"content_sha256"`
	// Index is the record's position in this trail file. It is not unique
	// across the life of a data directory; use message_id or seq.
	Index uint64 `json:"index"`
	// PrepareIndex is the WAL prepare index the message was written under.
	// Only a WAL commit referencing it makes the message accepted.
	PrepareIndex uint64 `json:"prepare_index"`
}

// OperatorAuditTail says where and why a read stopped short.
type OperatorAuditTail struct {
	// Offset is the byte offset of the frame that was not delivered.
	Offset int64 `json:"offset"`
	// Reason is the reader's description. It names no file path.
	Reason string `json:"reason"`
	// FrameIntact is true when the frame's length was verified, so it can be
	// skipped deliberately with SkipCursor. Only for stop damaged.
	FrameIntact bool `json:"frame_intact"`
	// SkipCursor resumes AFTER the damaged frame. Empty unless FrameIntact.
	// Using it is the operator's decision; the route never skips by itself.
	SkipCursor string `json:"skip_cursor"`
	// FirstSeen and PersistedSeconds describe how long this route has seen a
	// torn tail at this offset of this file. Empty and 0 for stop damaged.
	FirstSeen        string  `json:"first_seen"`
	PersistedSeconds float64 `json:"persisted_seconds"`
	// Alarm is true when a torn tail has persisted for at least
	// OperatorAuditTornTailAlarmAfter: damage or a stuck writer, not an
	// append in flight.
	Alarm bool `json:"alarm"`
}

// Fixed refusal bodies. None quotes the request.
const (
	operatorAuditBadQuery = "the only query parameters are limit (1-1000) and after (a next_cursor or skip_cursor from a previous page), each at most once"
	operatorAuditReplaced = "the audit trail was replaced or truncated since this cursor was issued; restart with no cursor and de-duplicate on message_id"
	operatorAuditBusy     = "too many audit reads are in progress; retry"
	operatorAuditFailed   = "the audit trail could not be read; see the bus log"
)

// errAuditPageFull stops StreamAudit when the encoded entries would exceed
// operatorAuditMaxEntryBytes. StreamAudit returns it unchanged and does not
// count the record it was refused for.
var errAuditPageFull = errors.New("operator audit page is full")

// auditCursor is the decoded form of next_cursor.
type auditCursor struct {
	offset     int64
	afterIndex uint64
	dev, ino   uint64
}

const auditCursorPrefix = "a1"

func (c auditCursor) String() string {
	return auditCursorPrefix + "." + strconv.FormatInt(c.offset, 10) + "." +
		strconv.FormatUint(c.afterIndex, 10) + "." +
		strconv.FormatUint(c.dev, 10) + "." + strconv.FormatUint(c.ino, 10)
}

// parseAuditCursor accepts exactly the form String writes: five dot-separated
// fields, decimal digits without a sign or a leading zero.
func parseAuditCursor(s string) (auditCursor, bool) {
	parts := strings.Split(s, ".")
	if len(parts) != 5 || parts[0] != auditCursorPrefix {
		return auditCursor{}, false
	}
	var nums [4]uint64
	for i, p := range parts[1:] {
		if p == "" || len(p) > 20 || (len(p) > 1 && p[0] == '0') {
			return auditCursor{}, false
		}
		for _, ch := range p {
			if ch < '0' || ch > '9' {
				return auditCursor{}, false
			}
		}
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return auditCursor{}, false
		}
		nums[i] = n
	}
	if nums[0] > uint64(1<<63-1) {
		return auditCursor{}, false
	}
	c := auditCursor{offset: int64(nums[0]), afterIndex: nums[1], dev: nums[2], ino: nums[3]}
	// Offset 0 is the start of the file, where no index has been passed.
	if c.offset == 0 && c.afterIndex != 0 {
		return auditCursor{}, false
	}
	if c.offset != 0 && c.offset < wal.FileHeaderSize {
		return auditCursor{}, false
	}
	return c, true
}

// auditFileID returns the device and inode of a FileInfo from os.Stat,
// os.Lstat or (*os.File).Stat.
func auditFileID(fi os.FileInfo) (dev, ino uint64, ok bool) {
	if fi == nil {
		return 0, 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, 0, false
	}
	return uint64(st.Dev), uint64(st.Ino), true //nolint:unconvert // Dev is int32 on some platforms
}

// auditTailWatch remembers the last torn-tail position seen, for the alarm.
type auditTailWatch struct {
	mu        sync.Mutex
	set       bool
	dev, ino  uint64
	offset    int64
	firstSeen time.Time
	alarmed   bool
	// damaged remembers the last damaged position logged, so a poll loop
	// does not log the same damage on every request.
	damagedSet bool
	dDev, dIno uint64
	dOffset    int64
}

// observeTorn records a torn tail at (dev, ino, offset) and reports since when
// it has stood, whether that is an alarm, and whether this call is the one
// that raised it.
//
// "Since when" is the earlier of the first time this process saw it and the
// file's modification time. The bytes of the incomplete frame were written at
// or before mtime and nothing has been written since, so an old mtime raises
// the alarm on the FIRST read, without waiting for a second poll.
func (w *auditTailWatch) observeTorn(dev, ino uint64, offset int64, now, mtime time.Time) (first time.Time, alarm, raised bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.set || w.dev != dev || w.ino != ino || w.offset != offset {
		w.set, w.dev, w.ino, w.offset, w.firstSeen, w.alarmed = true, dev, ino, offset, now, false
	}
	first = w.firstSeen
	if !mtime.IsZero() && mtime.Before(first) {
		first = mtime
	}
	alarm = now.Sub(first) >= OperatorAuditTornTailAlarmAfter
	if alarm && !w.alarmed {
		w.alarmed = true
		raised = true
	}
	return first, alarm, raised
}

// observeProgress forgets a remembered torn tail once a read of the same file
// has passed it (stop end or bound only), or once the file is a different one.
func (w *auditTailWatch) observeProgress(dev, ino uint64, next int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.set && (w.dev != dev || w.ino != ino || next > w.offset) {
		w.set = false
	}
}

// observeDamaged reports whether damage at (dev, ino, offset) is new.
func (w *auditTailWatch) observeDamaged(dev, ino uint64, offset int64) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.damagedSet && w.dDev == dev && w.dIno == ino && w.dOffset == offset {
		return false
	}
	w.damagedSet, w.dDev, w.dIno, w.dOffset = true, dev, ino, offset
	return true
}

// mountOperatorAudit registers the audit route when the server has an
// operator service AND a data directory to read.
func (s *Server) mountOperatorAudit(mux *http.ServeMux) {
	if s.operators == nil || s.auditDataDir == "" {
		return
	}
	s.auditSlots = make(chan struct{}, operatorAuditMaxConcurrent)
	s.mountOperatorRoute(mux, RouteOperatorAudit, operatorRouteAction, s.handleOperatorAudit)
}

// handleOperatorAudit serves GET /v1/operator/audit.
func (s *Server) handleOperatorAudit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireGET(w, r) {
		return
	}
	reqID := RequestIDFromContext(r.Context())
	p, ok := OperatorPrincipalFromContext(r.Context())
	if !ok {
		// Unreachable: the operator arm attaches a principal or refuses.
		s.log.Error("operator audit reached its handler without an operator principal", "request_id", reqID)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	var releaseSlot func()
	limit, cur, haveCur, ok := parseOperatorAuditQuery(r.URL.RawQuery)
	if !ok {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: operatorAuditBadQuery})
		return
	}

	select {
	case s.auditSlots <- struct{}{}:
		// Released before the 200 body is written (the page is in memory by
		// then), so a client that stops reading cannot hold a slot.
		held := true
		release := func() {
			if held {
				held = false
				<-s.auditSlots
			}
		}
		defer release()
		releaseSlot = release
	default:
		w.Header().Set("Retry-After", capacityRetryAfterSeconds)
		s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: operatorAuditBusy})
		return
	}

	opts := wal.AuditStreamOptions{MaxRecords: limit, MaxBytes: operatorAuditMaxFrameBytes}
	if haveCur {
		// Compare the file at the path with the cursor's identity, then hand
		// that FileInfo to StreamAudit, which compares it again with the
		// descriptor it opens: a replacement between the two is caught there.
		fi, err := os.Lstat(filepath.Join(s.auditDataDir, wal.AuditFileName))
		if err != nil {
			s.auditReadFailed(w, r, p.OperatorID, err)
			return
		}
		dev, ino, idOK := auditFileID(fi)
		if !idOK {
			s.auditReadFailed(w, r, p.OperatorID, errors.New("the audit trail's file identity is not available on this platform"))
			return
		}
		if dev != cur.dev || ino != cur.ino {
			s.auditReplaced(w, r, p.OperatorID, "a different file is at the trail's path")
			return
		}
		opts.Offset, opts.AfterIndex, opts.SameFileAs = cur.offset, cur.afterIndex, fi
	}

	entries := make([]json.RawMessage, 0, 16)
	var entryBytes int
	var lastIndex uint64 = opts.AfterIndex
	res, err := wal.StreamAudit(s.auditDataDir, opts, func(e wal.AuditStreamEntry) error {
		b, err := json.Marshal(auditEntryView(e))
		if err != nil {
			return err
		}
		if len(entries) > 0 && entryBytes+len(b) > operatorAuditMaxEntryBytes {
			return errAuditPageFull
		}
		entries = append(entries, b)
		entryBytes += len(b)
		lastIndex = e.Index
		return nil
	})
	stop := ""
	switch {
	case errors.Is(err, errAuditPageFull):
		stop = OperatorAuditStopBound
	case errors.Is(err, wal.ErrAuditStreamReplaced):
		s.auditReplaced(w, r, p.OperatorID, "the file changed between the identity check and the read")
		return
	case errors.Is(err, wal.ErrAuditStreamOffset):
		s.auditReplaced(w, r, p.OperatorID, "the cursor's offset is past the end of the trail")
		return
	case err != nil:
		s.auditReadFailed(w, r, p.OperatorID, err)
		return
	default:
		switch res.Stop {
		case wal.AuditStopEnd:
			stop = OperatorAuditStopEnd
		case wal.AuditStopBound:
			stop = OperatorAuditStopBound
		case wal.AuditStopTornTail:
			stop = OperatorAuditStopTornTail
		case wal.AuditStopDamaged:
			stop = OperatorAuditStopDamaged
		default:
			s.auditReadFailed(w, r, p.OperatorID, errors.New("the audit reader returned no stop reason"))
			return
		}
	}
	if haveCur && cur.offset > 0 && res.SnapshotSize < cur.offset {
		// The trail is now shorter than the cursor's position (truncated in
		// place, possibly below its own header). StreamAudit reports a file
		// shorter than its header as a torn tail at 0 before it compares the
		// offset, so this is checked here.
		s.auditReplaced(w, r, p.OperatorID, "the trail is shorter than the cursor's offset")
		return
	}
	if res.LastIndex != lastIndex {
		// StreamAudit and the callback disagree about what was delivered.
		s.auditReadFailed(w, r, p.OperatorID, errors.New("the audit reader's last index does not match the entries it delivered"))
		return
	}
	dev, ino, idOK := auditFileID(res.File)
	if !idOK {
		s.auditReadFailed(w, r, p.OperatorID, errors.New("the audit trail's file identity is not available on this platform"))
		return
	}

	out := OperatorAuditResponse{
		Entries:      entries,
		Stop:         stop,
		NextCursor:   auditCursor{offset: res.NextOffset, afterIndex: res.LastIndex, dev: dev, ino: ino}.String(),
		Gaps:         res.Gaps,
		SnapshotSize: res.SnapshotSize,
	}
	now := s.now()
	switch stop {
	case OperatorAuditStopTornTail:
		t := res.Tail
		if t == nil {
			s.auditReadFailed(w, r, p.OperatorID, errors.New("the audit reader reported a torn tail without a position"))
			return
		}
		first, alarm, raised := s.auditWatch.observeTorn(dev, ino, t.Offset, now, res.File.ModTime())
		out.Tail = &OperatorAuditTail{
			Offset:           t.Offset,
			Reason:           t.Reason,
			FirstSeen:        formatInstant(first),
			PersistedSeconds: now.Sub(first).Seconds(),
			Alarm:            alarm,
		}
		if raised {
			s.log.Warn("the audit trail has ended in an incomplete frame at the same offset for longer than an append takes: it is damage or a stuck writer, not an append in flight",
				"request_id", reqID,
				"operator_id", p.OperatorID,
				"offset", t.Offset,
				"first_seen", formatInstant(first),
				"reason", t.Reason,
				"remedy", "the bus's next start repairs a torn tail and logs the discard; check the bus log for audit write errors",
			)
		}
	case OperatorAuditStopDamaged:
		t := res.Tail
		if t == nil {
			s.auditReadFailed(w, r, p.OperatorID, errors.New("the audit reader reported damage without a position"))
			return
		}
		// No observeProgress here: a damaged stop at an offset past a
		// remembered torn tail can come from a forged cursor, and must not
		// reset the alarm.
		tail := &OperatorAuditTail{Offset: t.Offset, Reason: t.Reason}
		if t.FrameIntact && t.FrameEnd > t.Offset {
			tail.FrameIntact = true
			tail.SkipCursor = auditCursor{offset: t.FrameEnd, afterIndex: res.LastIndex, dev: dev, ino: ino}.String()
		}
		out.Tail = tail
		if s.auditWatch.observeDamaged(dev, ino, t.Offset) {
			s.log.Error("an operator read of the audit trail stopped at a damaged record",
				"request_id", reqID,
				"operator_id", p.OperatorID,
				"offset", t.Offset,
				"frame_intact", t.FrameIntact,
				"reason", t.Reason,
			)
		}
	default:
		s.auditWatch.observeProgress(dev, ino, res.NextOffset)
	}

	if len(entries) > 0 || stop == OperatorAuditStopTornTail || stop == OperatorAuditStopDamaged || res.Gaps > 0 {
		s.log.Info("operator read the audit trail",
			"request_id", reqID,
			"operator_id", p.OperatorID,
			"records", len(entries),
			"stop", stop,
			"gaps", res.Gaps,
		)
	} else {
		s.log.Debug("operator read the audit trail", "request_id", reqID, "operator_id", p.OperatorID, "records", 0, "stop", stop)
	}
	releaseSlot()
	s.writeJSON(w, r, http.StatusOK, out)
}

// parseOperatorAuditQuery accepts limit and after, each at most once, and
// nothing else.
func parseOperatorAuditQuery(raw string) (limit int, cur auditCursor, haveCur, ok bool) {
	limit = OperatorAuditDefaultLimit
	if raw == "" {
		return limit, cur, false, true
	}
	if len(raw) > operatorAuditMaxQueryBytes {
		return 0, cur, false, false
	}
	q, err := url.ParseQuery(raw)
	if err != nil {
		return 0, cur, false, false
	}
	for k, vs := range q {
		if len(vs) != 1 {
			return 0, cur, false, false
		}
		switch k {
		case "limit":
			v := vs[0]
			if v == "" || len(v) > 4 || (len(v) > 1 && v[0] == '0') {
				return 0, cur, false, false
			}
			n, err := strconv.Atoi(v)
			if err != nil || n < 1 || n > OperatorAuditMaxLimit || strconv.Itoa(n) != v {
				return 0, cur, false, false
			}
			limit = n
		case "after":
			c, cOK := parseAuditCursor(vs[0])
			if !cOK {
				return 0, cur, false, false
			}
			cur, haveCur = c, true
		default:
			return 0, cur, false, false
		}
	}
	return limit, cur, haveCur, true
}

// auditEntryView copies named fields only, so a field added to
// wal.AuditRecord does not reach the wire by default.
func auditEntryView(e wal.AuditStreamEntry) OperatorAuditEntry {
	a := e.Audit
	recips := a.Recipients
	if recips == nil {
		recips = []string{}
	}
	path := a.BusPath
	if path == nil {
		path = []string{}
	}
	return OperatorAuditEntry{
		MessageID:     a.MessageID,
		Seq:           a.Seq,
		Sender:        a.Sender,
		Broadcast:     a.Broadcast,
		Recipients:    recips,
		BusPath:       path,
		SentAt:        formatInstant(a.SentAt),
		Size:          a.Size,
		ContentSHA256: a.ContentSHA256,
		Index:         e.Index,
		PrepareIndex:  e.PrepareIndex,
	}
}

// auditReplaced answers 409 audit_stream_replaced.
func (s *Server) auditReplaced(w http.ResponseWriter, r *http.Request, operatorID, why string) {
	s.log.Info("operator audit cursor refused: the trail is not the one the cursor was issued for",
		"request_id", RequestIDFromContext(r.Context()),
		"operator_id", operatorID,
		"why", why,
	)
	s.writeJSON(w, r, http.StatusConflict, ErrorResponse{Error: operatorAuditReplaced, Code: CodeAuditStreamReplaced})
}

// auditReadFailed answers 500 and logs the cause, which may name a path; the
// response does not.
func (s *Server) auditReadFailed(w http.ResponseWriter, r *http.Request, operatorID string, err error) {
	s.log.Error("operator audit read failed",
		"request_id", RequestIDFromContext(r.Context()),
		"operator_id", operatorID,
		"err", err,
	)
	s.writeJSON(w, r, http.StatusInternalServerError, ErrorResponse{Error: operatorAuditFailed})
}
