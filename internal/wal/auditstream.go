package wal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

// ---------------------------------------------------------------------------
// ADMIN-6 -- a bounded, tail-tolerant STREAMING reader for the message audit
// trail (bus.audit), safe to run WHILE A BUS IS APPENDING TO IT.
//
// ScanAll is the wrong tool for a live trail: it loads the whole file and treats
// any malformed frame as an error, and on a live trail the last frame is
// routinely an append still in flight. StreamAudit reads forward from an offset,
// hands each record to a callback, stops at a caller-supplied bound, and reports
// an incomplete tail as a distinct result instead of failing or hiding it.
//
// # IT TAKES NO LOCK AND WRITES NOTHING
//
// bus.lock is exclusive and is held by the running bus for its whole life, so a
// reader that took it could only run against a stopped bus. This one opens
// bus.audit O_RDONLY and reads wal-mac.key, and touches nothing else: it does not
// create the directory, the trail, the lock file or -- unlike resolveCodec, which
// may MINT a key -- the MAC key. A missing key is ErrMACKeyMissing and nothing
// is read (cmd/agent-bus/auditlog.go records why a reader that mints a key can
// turn "restore the key" into "move the WAL aside"). It never truncates or
// repairs; the bus's own recovery does that at its next start.
//
// # THE `peer list` OBJECTION, ANSWERED
//
// `agent-bus peer list` and `agent-bus log` take the exclusive lock even though
// they write nothing, because "a read racing an append can see a half-written
// tail record" and would then either report a record that is not yet durable or
// report a healthy bus as damaged. Each half is answered here explicitly:
//
//  1. A HALF-WRITTEN TAIL IS REPORTED AS A TORN TAIL, NOT AS DAMAGE. The file
//     size is taken ONCE, by fstat, before anything is read, and nothing past it
//     is read. The bus's writer (Writer.Append) writes a frame with one WriteAt
//     at the end of the file (one or more ascending pwrites, all at EOF). On a local Linux filesystem the page cache makes
//     the written bytes visible before the file size covers them, so every byte
//     below an observed size is a byte some write has already put there: a
//     concurrent reader sees a PREFIX of the file. Under that property a frame
//     cut by the snapshot boundary is an append in flight (or a tail torn by a
//     crash, which this reader cannot tell apart and does not try to), and it is
//     reported as AuditStopTornTail at that frame's offset. NextOffset stays at
//     the start of the incomplete frame, so the next call re-reads it whole.
//     A frame that is COMPLETE within the snapshot but fails its MAC is not a
//     partial write under that property, and is AuditStopDamaged.
//     WHERE THE PROPERTY DOES NOT HOLD (a network filesystem, O_DIRECT) an
//     in-flight append could be reported as AuditStopDamaged. That is a false
//     alarm, which is the loud direction.
//
//     THE CONVERSE IS NOT TRUE: A TORN TAIL MAY BE DAMAGE. A complete frame
//     whose length field is damaged upward (to at most MaxPayloadSize, but past
//     the end of the file) reads exactly like an append in flight, because the
//     length cannot be authenticated until the payload it names has been read.
//     It is still REPORTED -- as AuditStopTornTail, with nothing behind it
//     delivered -- but under the wrong cause. The distinguishing fact is time:
//     a healthy append is one WriteAt of at most about 1 MiB and completes in
//     well under a second, so a caller that sees AuditStopTornTail at the SAME
//     Tail.Offset across polls for more than a few seconds must report it as
//     damage or a poisoned writer, not as "in flight". The bus's next start
//     repairs it and logs the discard (recover.go).
//
//     A trail that SHRINKS during a call (the bus's startup repair truncating a
//     torn tail) ends the read before SnapshotSize; that is reported as
//     AuditStopTornTail too, never as AuditStopEnd.
//
//  2. A RECORD THAT IS NOT YET DURABLE MAY BE DELIVERED, AND THAT IS STATED
//     RATHER THAN PREVENTED. The audit append is fsynced before the WAL commit,
//     but a concurrent reader sees it through the page cache, so it can see a
//     record before that fsync returns, and it can see a record for a message
//     whose commit never happens (the crash window and the abort path that
//     audit.go describes: the trail is a SUPERSET of committed history). An
//     entry here therefore means "the bus wrote this audit record", never "the
//     bus acknowledged this message". PrepareIndex is what pairs it with the
//     WAL. This is the trail's own documented contract, not a new loosening.
//     One further consequence: a record delivered before its fsync completed
//     can VANISH in an OS crash or power loss (a process kill alone does not
//     lose it -- the page cache survives). The audit trail has no index floor,
//     so the restarted bus may write a DIFFERENT record at the same index and
//     offset. AuditStreamResult.File and AuditStreamOptions.SameFileAs detect
//     the rewrite or quarantine that follows a repair; a caller that resumes
//     across a bus restart should pass it.
//
// Damage is never skipped. The reader stops AT the first frame it cannot
// deliver and says where and why (AuditStreamResult.Tail). Skipping a frame is
// the caller's decision, made by resuming at Tail.FrameEnd -- which is only
// meaningful when Tail.FrameIntact, because a frame that failed its MAC has a
// length nobody vouched for.
//
// # BOUNDED
//
// One call delivers at most MaxRecords records and consumes at most MaxBytes of
// frames, both capped by package constants. The budget is checked before each
// frame after the first, so a call always makes progress when a whole frame is
// available and over-runs MaxBytes by at most one frame. Memory is one record at
// a time: a frame's length is checked against MaxPayloadSize before its payload
// is allocated (readFrame), and nothing is retained between callbacks.
//
// # WHAT IS NOT DETECTED
//
// A trail REPLACED between two calls (rewritten or quarantined at a restart,
// restored from backup) is a new inode, and is refused with
// ErrAuditStreamReplaced when the caller passes the previous call's File as
// SameFileAs. Without it, a replacement is caught only when the file is shorter
// than the offset (ErrAuditStreamOffset) or the frame at the old offset fails to
// verify or carries an index at or below AfterIndex (AuditStopDamaged). An
// in-place truncation that is later appended to again (the bus's startup tail
// repair) keeps the inode and is NOT detected by identity.
//
// Holes in the index sequence are not damage (recovery discards records without
// renumbering, reader.go), but they are losses, so they are COUNTED in
// AuditStreamResult.Gaps rather than passed over in silence.
// ---------------------------------------------------------------------------

// Ceilings on a single StreamAudit call.
const (
	// MaxAuditStreamRecords is the most records one call may deliver.
	MaxAuditStreamRecords = 10000
	// MaxAuditStreamBytes is the largest frame budget one call may be given.
	MaxAuditStreamBytes = 64 << 20
)

var (
	// ErrAuditStreamOptions reports AuditStreamOptions (or a callback) that
	// StreamAudit refuses before doing any I/O.
	ErrAuditStreamOptions = errors.New("wal: invalid audit stream options")

	// ErrAuditStreamOffset reports a resume offset beyond the end of the trail:
	// the file is shorter than the one the offset came from, so it is not the
	// same trail (it was quarantined, replaced or truncated since).
	ErrAuditStreamOffset = errors.New("wal: audit stream offset is past the end of the trail")

	// ErrAuditStreamReplaced reports that bus.audit is not the file named by
	// AuditStreamOptions.SameFileAs: the trail was rewritten, quarantined or
	// replaced since the previous call, so the caller's offset means nothing in
	// it. Restart from offset 0 and de-duplicate on MessageID.
	ErrAuditStreamReplaced = errors.New("wal: the audit trail was replaced since the previous read")
)

// AuditStreamOptions bounds and positions one StreamAudit call.
type AuditStreamOptions struct {
	// Offset is where to start: 0 for the first record, otherwise a NextOffset
	// a previous call returned (or a Tail.FrameEnd, to skip an intact frame on
	// purpose). Any other value lands mid-frame and reads as damage.
	Offset int64
	// AfterIndex is the LastIndex a previous call returned, 0 at the start. A
	// record whose index is not above it is reported as damage, so the
	// strictly-increasing check holds across calls as well as within one.
	AfterIndex uint64
	// MaxRecords bounds the records delivered: 1..MaxAuditStreamRecords.
	MaxRecords int
	// MaxBytes bounds the frame bytes consumed: 1..MaxAuditStreamBytes.
	MaxBytes int64
	// SameFileAs is the File a previous call returned, or nil. When set, a
	// trail that is not the same file (os.SameFile) is refused with
	// ErrAuditStreamReplaced before any record is read.
	SameFileAs os.FileInfo
}

// AuditStreamEntry is one verified, decoded audit record. It carries no body,
// because the trail holds none (invariant 6).
type AuditStreamEntry struct {
	// Index is the record's index in this file. It is NOT an identity across
	// the life of a data directory (audit.go): use Audit.MessageID or Audit.Seq.
	Index uint64
	// Offset is the byte offset of the record's frame header.
	Offset int64
	// Audit is the decoded metadata, validated exactly as the writer validated it.
	Audit AuditRecord
	// PrepareIndex is the WAL prepare index the message was written under. It is
	// what tells an audited message from an acknowledged one (see the file
	// comment): only a WAL commit referencing it makes the message accepted.
	PrepareIndex uint64
}

// AuditStreamStop says why a StreamAudit call stopped. The zero value is not a
// valid stop, so a result that was never filled in cannot read as "complete".
type AuditStreamStop int

const (
	auditStopUnset AuditStreamStop = iota
	// AuditStopEnd: every frame up to SnapshotSize was delivered and the file
	// ends exactly on a frame boundary. More may be appended later.
	AuditStopEnd
	// AuditStopBound: MaxRecords or MaxBytes was reached. Resume at NextOffset.
	AuditStopBound
	// AuditStopTornTail: the snapshot ends partway through a frame, or through
	// the file header, at Tail.Offset. It is an append in flight or a tail torn
	// by a crash; this reader cannot tell which. Nothing past it was delivered.
	AuditStopTornTail
	// AuditStopDamaged: the frame at Tail.Offset is complete but does not
	// verify, does not decode as an audit record, or is out of index order.
	// Nothing at or past it was delivered.
	AuditStopDamaged
)

func (s AuditStreamStop) String() string {
	switch s {
	case AuditStopEnd:
		return "end"
	case AuditStopBound:
		return "bound"
	case AuditStopTornTail:
		return "torn-tail"
	case AuditStopDamaged:
		return "damaged"
	default:
		return fmt.Sprintf("AuditStreamStop(%d)", int(s))
	}
}

// AuditStreamResult is what one StreamAudit call did.
type AuditStreamResult struct {
	// Stop is why the call stopped.
	Stop AuditStreamStop
	// NextOffset is just past the last record delivered (or the starting offset
	// when none was): the Offset for the next call.
	NextOffset int64
	// LastIndex is the index of the last record delivered, or the caller's
	// AfterIndex when none was: the AfterIndex for the next call.
	LastIndex uint64
	// Records is how many records were delivered.
	Records int
	// SnapshotSize is the file size observed at open. Nothing past it was read.
	SnapshotSize int64
	// File identifies the trail that was read (from fstat). Pass it as the next
	// call's SameFileAs to detect a replaced trail. Nil when the open or the
	// fstat failed.
	File os.FileInfo
	// Gaps counts holes in the index sequence among the records delivered by
	// this call, including one between AfterIndex (when non-zero) and the
	// first record. A hole is a record recovery discarded: a loss, not damage.
	Gaps int
	// Tail describes where and why the read stopped, for AuditStopTornTail and
	// AuditStopDamaged; nil otherwise. A torn tail matches io.ErrUnexpectedEOF.
	Tail *CorruptError
}

// StreamAudit reads the message audit trail in dataDir from opts.Offset,
// calling fn once per record in file order, and stops at the first of: the end
// of the file as it was when opened, the bound in opts, an incomplete frame, or
// a frame it cannot deliver. See the file comment for the guarantees.
//
// The returned error is for conditions under which nothing can be vouched for
// -- bad options, a missing or unreadable trail or key, a file header that is
// not a version 2 audit header verifying under the key, an offset past the end
// -- or an I/O error, or fn's own error (returned unchanged). A torn tail and
// damage are NOT errors: they are AuditStopTornTail and AuditStopDamaged, with
// every record before them already delivered.
//
// When fn returns an error the record it was given is NOT counted: NextOffset
// and LastIndex stay before it.
func StreamAudit(dataDir string, opts AuditStreamOptions, fn func(AuditStreamEntry) error) (AuditStreamResult, error) {
	res := AuditStreamResult{NextOffset: opts.Offset, LastIndex: opts.AfterIndex}
	if err := opts.validate(); err != nil {
		return res, err
	}
	if fn == nil {
		return res, fmt.Errorf("%w: the callback is nil", ErrAuditStreamOptions)
	}
	path := filepath.Join(dataDir, AuditFileName)

	// O_NONBLOCK so a FIFO planted at the path cannot hang the call before the
	// regular-file check below refuses it (it changes nothing for a regular
	// file); O_NOFOLLOW so a symlink at the path is refused rather than read.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return res, fmt.Errorf("wal: open the audit trail %s: %w", path, err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return res, fmt.Errorf("wal: stat the audit trail %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() {
		return res, fmt.Errorf("wal: the audit trail %s is not a regular file", path)
	}
	size := fi.Size()
	res.SnapshotSize = size
	res.File = fi
	if opts.SameFileAs != nil && !os.SameFile(opts.SameFileAs, fi) {
		return res, fmt.Errorf("%w: %s is a different file from the one the offset was taken from", ErrAuditStreamReplaced, path)
	}

	// loadMACKey, never macKeyFor: a reader must not create a key.
	key, err := loadMACKey(macKeyPath(dataDir))
	if err != nil {
		return res, err
	}
	c := codec{version: FormatVersion, key: key}

	// THE FILE HEADER, verified on every call -- including a resume -- so a
	// wrong key or a non-trail file is refused before any record is delivered.
	if size < FileHeaderSize {
		if err := checkAuditHeaderPrefix(f, path, size); err != nil {
			return res, err
		}
		res.Stop = AuditStopTornTail
		res.NextOffset = 0
		res.Tail = &CorruptError{Path: path, Offset: 0,
			Reason: fmt.Sprintf("incomplete file header: have %d of %d bytes (the trail is being created, or its creation was interrupted)", size, FileHeaderSize),
			Err:    io.ErrUnexpectedEOF}
		return res, nil
	}
	hdr := make([]byte, FileHeaderSize)
	if _, err := f.ReadAt(hdr, 0); err != nil {
		return res, fmt.Errorf("wal: read the file header of %s: %w", path, err)
	}
	if err := c.parseFileHeader(hdr, path, KindAudit); err != nil {
		return res, err
	}

	start := opts.Offset
	if start == 0 {
		start = FileHeaderSize
	}
	if start > size {
		return res, fmt.Errorf("%w: offset %d, but %s is %d bytes; it is not the trail the offset was taken from",
			ErrAuditStreamOffset, start, path, size)
	}
	res.NextOffset = start

	br := bufio.NewReader(io.NewSectionReader(f, start, size-start))
	off := start
	var consumed int64
	for {
		if res.Records >= opts.MaxRecords {
			res.Stop = AuditStopBound
			return res, nil
		}
		// The byte budget needs the frame's length before its payload is read.
		// Peek does not consume, so readFrame still parses the same bytes and
		// remains the single framing path. A short peek, and a declared length
		// over MaxPayloadSize, are left to readFrame to classify: an absurd
		// length is damage, and stopping on the budget instead would report it
		// as an ordinary bound.
		if res.Records > 0 {
			if p, _ := br.Peek(4); len(p) == 4 && binary.BigEndian.Uint32(p) <= MaxPayloadSize {
				frame := FrameHeaderSize + int64(binary.BigEndian.Uint32(p))
				if consumed+frame > opts.MaxBytes {
					res.Stop = AuditStopBound
					return res, nil
				}
			}
		}

		rec, err := readFrame(c, br, path, off)
		if err == io.EOF {
			if off != size {
				// The file got shorter during the call: the bus's startup
				// repair truncated a torn or damaged tail. What was there is
				// not "the end"; say so.
				res.Stop = AuditStopTornTail
				res.Tail = &CorruptError{Path: path, Offset: off,
					Reason: fmt.Sprintf("the trail shrank during the read: it ended at offset %d, but was %d bytes when opened (a tail repair truncated it)", off, size),
					Err:    io.ErrUnexpectedEOF}
				return res, nil
			}
			res.Stop = AuditStopEnd
			return res, nil
		}
		if err != nil {
			var ce *CorruptError
			if !errors.As(err, &ce) {
				return res, err // an I/O error: no judgement about the bytes
			}
			if errors.Is(ce, io.ErrUnexpectedEOF) {
				res.Stop = AuditStopTornTail
			} else {
				res.Stop = AuditStopDamaged
			}
			res.Tail = ce
			return res, nil
		}
		if rec.Index <= res.LastIndex {
			ce := frameCorruptf(path, rec, "record index %d does not follow the previous record (index %d): a record was resurrected in place or written twice, or the trail was replaced",
				rec.Index, res.LastIndex)
			res.Stop = AuditStopDamaged
			res.Tail = ce
			return res, nil
		}
		a, prepareIndex, err := DecodeAudit(path, rec)
		if err != nil {
			var ce *CorruptError
			if !errors.As(err, &ce) {
				return res, err
			}
			res.Stop = AuditStopDamaged
			res.Tail = ce
			return res, nil
		}
		if err := fn(AuditStreamEntry{Index: rec.Index, Offset: rec.Offset, Audit: a, PrepareIndex: prepareIndex}); err != nil {
			return res, err
		}
		if res.LastIndex != 0 && rec.Index != res.LastIndex+1 {
			res.Gaps++
		}
		res.Records++
		res.LastIndex = rec.Index
		consumed += rec.frameSize()
		off += rec.frameSize()
		res.NextOffset = off
	}
}

// validate refuses options before any I/O.
func (o AuditStreamOptions) validate() error {
	if o.MaxRecords < 1 || o.MaxRecords > MaxAuditStreamRecords {
		return fmt.Errorf("%w: MaxRecords is %d, want 1..%d", ErrAuditStreamOptions, o.MaxRecords, MaxAuditStreamRecords)
	}
	if o.MaxBytes < 1 || o.MaxBytes > MaxAuditStreamBytes {
		return fmt.Errorf("%w: MaxBytes is %d, want 1..%d", ErrAuditStreamOptions, o.MaxBytes, MaxAuditStreamBytes)
	}
	if o.Offset != 0 && o.Offset < FileHeaderSize {
		return fmt.Errorf("%w: Offset is %d, want 0 or at least %d (the file header)", ErrAuditStreamOptions, o.Offset, FileHeaderSize)
	}
	return nil
}

// checkAuditHeaderPrefix refuses a file shorter than a version 2 header whose
// bytes are not a prefix of one, so that a version 1 trail (unkeyed CRC32C) or
// another kind of file is a refusal rather than an innocent-looking torn tail.
// Only the magic and version -- the first 12 bytes -- are constant and can be
// compared; the header MAC cannot be checked until it is all there.
func checkAuditHeaderPrefix(f *os.File, path string, size int64) error {
	want := make([]byte, 12)
	copy(want, KindAudit.magic())
	binary.BigEndian.PutUint32(want[8:12], FormatVersion)
	n := size
	if n > int64(len(want)) {
		n = int64(len(want))
	}
	got := make([]byte, n)
	if _, err := f.ReadAt(got, 0); err != nil {
		return fmt.Errorf("wal: read the file header of %s: %w", path, err)
	}
	for i := range got {
		if got[i] != want[i] {
			return corruptf(path, 0, "the first %d bytes are not the start of a format version %d audit trail header", n, FormatVersion)
		}
	}
	return nil
}
