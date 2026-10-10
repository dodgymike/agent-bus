package wal

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/dirlock"
)

// ---------------------------------------------------------------------------
// ADMIN-6 -- the bounded, tail-tolerant STREAMING audit reader (auditstream.go).
//
// Every test here is named TestStreamAudit... because the task's proof command
// is `go test -race -count=1 -run "^TestStreamAudit" ./internal/wal`.
//
// The properties under test:
//
//	1. a complete trail streams in order and ends with AuditStopEnd
//	2. a tail cut ANYWHERE inside its last frame (or its file header) is
//	   reported as AuditStopTornTail at that frame's offset -- never a short
//	   list that looks complete
//	3. damage with records after it is AuditStopDamaged, not a torn tail
//	4. a wrong or missing MAC key is an error, no record is delivered, and no
//	   key is ever created
//	5. it takes no dirlock and writes nothing at all
//	6. every call is bounded by records and bytes, and resuming from
//	   NextOffset delivers each record exactly once
//	7. a reader racing a live appender sees only whole verified records, a
//	   torn tail, or the end -- never damage, never a duplicate
// ---------------------------------------------------------------------------

// writeAuditTrail opens a Log in a fresh data directory, writes n audited
// messages and closes it. It returns the data directory and the offset of
// every audit frame, in file order.
func writeAuditTrail(t *testing.T, n int) (string, []int64) {
	t.Helper()
	dir := t.TempDir()
	l, err := Open(LogOptions{Dir: dir, Now: func() time.Time { return auditTestTime }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for i := 1; i <= n; i++ {
		if _, err := l.Write(auditEntry(uint64(i), `{"to":"bus-alpha.worker-2"}`)); err != nil {
			t.Fatalf("Write(%d): %v", i, err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	recs, _, err := ScanAll(filepath.Join(dir, AuditFileName), KindAudit)
	if err != nil {
		t.Fatalf("ScanAll: %v", err)
	}
	if len(recs) != n {
		t.Fatalf("fixture holds %d audit records, want %d", len(recs), n)
	}
	offs := make([]int64, n)
	for i, r := range recs {
		offs[i] = r.Offset
	}
	return dir, offs
}

// streamAll calls StreamAudit once and collects what it delivered.
func streamAll(t *testing.T, dir string, opts AuditStreamOptions) ([]AuditStreamEntry, AuditStreamResult, error) {
	t.Helper()
	var got []AuditStreamEntry
	res, err := StreamAudit(dir, opts, func(e AuditStreamEntry) error {
		got = append(got, e)
		return nil
	})
	return got, res, err
}

// wideOpen is a bound that never stops a fixture-sized trail.
func wideOpen() AuditStreamOptions {
	return AuditStreamOptions{MaxRecords: MaxAuditStreamRecords, MaxBytes: MaxAuditStreamBytes}
}

func seqsOf(es []AuditStreamEntry) []uint64 {
	s := make([]uint64, len(es))
	for i, e := range es {
		s[i] = e.Audit.Seq
	}
	return s
}

func wantSeqs(n int) []uint64 {
	s := make([]uint64, n)
	for i := range s {
		s[i] = uint64(i + 1)
	}
	return s
}

func sameSeqs(a, b []uint64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// dirSnapshot records every entry in dir with its size, mode, mtime and a
// hash-free copy of its bytes, so a test can prove a read wrote nothing.
func dirSnapshot(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	var lines []string
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			t.Fatalf("Info(%s): %v", e.Name(), err)
		}
		line := fmt.Sprintf("%s %d %v %d", e.Name(), fi.Size(), fi.Mode(), fi.ModTime().UnixNano())
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(filepath.Join(dir, e.Name()))
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", e.Name(), err)
			}
			line += " " + hex.EncodeToString(b)
		}
		lines = append(lines, line)
	}
	sort.Strings(lines)
	return fmt.Sprint(lines)
}

// TestStreamAuditReadsACompleteTrail is the baseline: every record, in order,
// decoded, ending in AuditStopEnd with NextOffset at the end of the file.
func TestStreamAuditReadsACompleteTrail(t *testing.T) {
	const n = 5
	dir, offs := writeAuditTrail(t, n)
	path := filepath.Join(dir, AuditFileName)
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	got, res, err := streamAll(t, dir, wideOpen())
	if err != nil {
		t.Fatalf("StreamAudit: %v", err)
	}
	if res.Stop != AuditStopEnd {
		t.Fatalf("Stop = %v, want %v", res.Stop, AuditStopEnd)
	}
	if res.Tail != nil {
		t.Fatalf("Tail = %v on a complete trail, want nil", res.Tail)
	}
	if !sameSeqs(seqsOf(got), wantSeqs(n)) {
		t.Fatalf("delivered seqs %v, want %v", seqsOf(got), wantSeqs(n))
	}
	for i, e := range got {
		if e.Offset != offs[i] || e.Index != uint64(i+1) {
			t.Fatalf("entry %d at offset %d index %d, want offset %d index %d", i, e.Offset, e.Index, offs[i], i+1)
		}
		if e.PrepareIndex == 0 {
			t.Fatalf("entry %d has PrepareIndex 0", i)
		}
		if e.Audit.MessageID != sampleAudit(uint64(i+1)).MessageID {
			t.Fatalf("entry %d message id %q", i, e.Audit.MessageID)
		}
	}
	if res.NextOffset != fi.Size() || res.SnapshotSize != fi.Size() {
		t.Fatalf("NextOffset %d SnapshotSize %d, want both = file size %d", res.NextOffset, res.SnapshotSize, fi.Size())
	}
	if res.Records != n || res.LastIndex != n {
		t.Fatalf("Records %d LastIndex %d, want %d and %d", res.Records, res.LastIndex, n, n)
	}

	// Polling at the end is a clean, empty AuditStopEnd -- not an error and not
	// a torn tail.
	got, res, err = streamAll(t, dir, AuditStreamOptions{Offset: res.NextOffset, AfterIndex: res.LastIndex,
		MaxRecords: 10, MaxBytes: 1 << 20})
	if err != nil || res.Stop != AuditStopEnd || len(got) != 0 || res.NextOffset != fi.Size() {
		t.Fatalf("poll at end: got %d entries, Stop %v, NextOffset %d, err %v; want 0, end, %d, nil",
			len(got), res.Stop, res.NextOffset, err, fi.Size())
	}
}

// TestStreamAuditSurfacesTornTail cuts the trail at EVERY byte inside its last
// frame, and at every byte of the file header, and requires each cut to be
// reported as a torn tail at the right offset with every whole record before it
// still delivered. A reader that returned the short list with AuditStopEnd
// would be the silent discard invariant 6 forbids.
func TestStreamAuditSurfacesTornTail(t *testing.T) {
	const n = 3
	dir, offs := writeAuditTrail(t, n)
	path := filepath.Join(dir, AuditFileName)
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	last := offs[n-1]

	check := func(t *testing.T, cut int64, wantRecords int, wantTail int64) {
		t.Helper()
		if err := os.WriteFile(path, full[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		got, res, err := streamAll(t, dir, wideOpen())
		if err != nil {
			t.Fatalf("cut at %d: StreamAudit error %v, want a torn-tail result", cut, err)
		}
		if res.Stop != AuditStopTornTail {
			t.Fatalf("cut at %d: Stop = %v, want %v (records %d)", cut, res.Stop, AuditStopTornTail, len(got))
		}
		if res.Tail == nil || res.Tail.Offset != wantTail {
			t.Fatalf("cut at %d: Tail = %v, want a CorruptError at offset %d", cut, res.Tail, wantTail)
		}
		if !errors.Is(res.Tail, ErrCorrupt) || !errors.Is(res.Tail, io.ErrUnexpectedEOF) {
			t.Fatalf("cut at %d: Tail %v does not match ErrCorrupt and io.ErrUnexpectedEOF", cut, res.Tail)
		}
		if len(got) != wantRecords || !sameSeqs(seqsOf(got), wantSeqs(wantRecords)) {
			t.Fatalf("cut at %d: delivered %v, want %v", cut, seqsOf(got), wantSeqs(wantRecords))
		}
		if res.NextOffset != wantTail {
			t.Fatalf("cut at %d: NextOffset %d, want %d (the start of the incomplete frame, so a resume re-reads it)", cut, res.NextOffset, wantTail)
		}
		if res.SnapshotSize != cut {
			t.Fatalf("cut at %d: SnapshotSize %d", cut, res.SnapshotSize)
		}
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, full[:cut]) {
			t.Fatalf("cut at %d: the reader changed the file (err %v)", cut, err)
		}
	}

	for cut := last + 1; cut < int64(len(full)); cut++ {
		cut := cut
		t.Run(fmt.Sprintf("frame-cut-%d", cut-last), func(t *testing.T) { check(t, cut, n-1, last) })
	}
	// The window between O_CREATE and the header write: a file shorter than
	// its own header is a torn tail at offset 0, not a refusal and not "empty
	// and complete".
	for cut := int64(0); cut < FileHeaderSize; cut++ {
		cut := cut
		t.Run(fmt.Sprintf("header-cut-%d", cut), func(t *testing.T) { check(t, cut, 0, 0) })
	}
}

// TestStreamAuditReportsDamageMidLog flips one payload byte in a record that has
// records after it. That is not a torn tail and must not be reported as one.
func TestStreamAuditReportsDamageMidLog(t *testing.T) {
	const n = 5
	dir, offs := writeAuditTrail(t, n)
	path := filepath.Join(dir, AuditFileName)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[offs[2]+FrameHeaderSize+3] ^= 0x01 // record 3's payload
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}

	got, res, err := streamAll(t, dir, wideOpen())
	if err != nil {
		t.Fatalf("StreamAudit: %v", err)
	}
	if res.Stop != AuditStopDamaged {
		t.Fatalf("Stop = %v, want %v", res.Stop, AuditStopDamaged)
	}
	if res.Tail == nil || res.Tail.Offset != offs[2] || !errors.Is(res.Tail, ErrCorrupt) {
		t.Fatalf("Tail = %v, want a CorruptError at offset %d", res.Tail, offs[2])
	}
	if errors.Is(res.Tail, io.ErrUnexpectedEOF) {
		t.Fatalf("Tail %v claims a short read, but the frame is complete", res.Tail)
	}
	if !sameSeqs(seqsOf(got), []uint64{1, 2}) || res.NextOffset != offs[2] {
		t.Fatalf("delivered %v NextOffset %d, want [1 2] and %d", seqsOf(got), res.NextOffset, offs[2])
	}

	// A frame that verifies but is not an audit record (here a PREPARE signed
	// under the real key) is damage with FrameIntact set, and resuming at its
	// FrameEnd is the caller's explicit, visible skip.
	dir2, offs2 := writeAuditTrail(t, 3)
	path2 := filepath.Join(dir2, AuditFileName)
	key, err := loadMACKey(macKeyPath(dir2))
	if err != nil {
		t.Fatal(err)
	}
	c := codec{version: FormatVersion, key: key}
	b2, err := os.ReadFile(path2)
	if err != nil {
		t.Fatal(err)
	}
	// Records 1, then a verified foreign frame at index 2, then records 2 and 3
	// renumbered 3 and 4 so the index sequence stays strictly increasing.
	var out []byte
	out = append(out, b2[:offs2[1]]...)
	foreignOff := int64(len(out))
	out = append(out, c.encodeFrame(2, TypePrepare, []byte(`{"kind":"x"}`))...)
	recs, _, err := ScanAll(path2, KindAudit)
	if err != nil {
		t.Fatal(err)
	}
	for i, r := range recs[1:] {
		out = append(out, c.encodeFrame(uint64(i+3), TypeAuditMessage, r.Payload)...)
	}
	if err := os.WriteFile(path2, out, 0o600); err != nil {
		t.Fatal(err)
	}
	got, res, err = streamAll(t, dir2, wideOpen())
	if err != nil {
		t.Fatalf("StreamAudit: %v", err)
	}
	if res.Stop != AuditStopDamaged || res.Tail == nil || res.Tail.Offset != foreignOff || !res.Tail.FrameIntact {
		t.Fatalf("Stop %v Tail %+v, want damaged, FrameIntact, at %d", res.Stop, res.Tail, foreignOff)
	}
	if !sameSeqs(seqsOf(got), []uint64{1}) {
		t.Fatalf("delivered %v before the foreign frame, want [1]", seqsOf(got))
	}
	opts := wideOpen()
	opts.Offset, opts.AfterIndex = res.Tail.FrameEnd, 2
	got, res, err = streamAll(t, dir2, opts)
	if err != nil || res.Stop != AuditStopEnd || !sameSeqs(seqsOf(got), []uint64{2, 3}) {
		t.Fatalf("resume past the foreign frame: %v %v %v, want [2 3] end nil", seqsOf(got), res.Stop, err)
	}

	// An index that does not increase is damage too, even across a resume:
	// AfterIndex carries the previous call's last index.
	opts = wideOpen()
	opts.Offset, opts.AfterIndex = res.NextOffset-int64(len(recs[2].Payload)+FrameHeaderSize), 99
	_, res, err = streamAll(t, dir2, opts)
	if err != nil || res.Stop != AuditStopDamaged || res.Tail == nil || !res.Tail.FrameIntact {
		t.Fatalf("index below AfterIndex: Stop %v Tail %v err %v, want damaged FrameIntact", res.Stop, res.Tail, err)
	}
}

// TestStreamAuditDecodeFailureUnderValidMAC covers the DecodeAudit failure
// path distinct from the wrong-type frame above: a frame of the right type
// (TypeAuditMessage), whose MAC verifies, whose payload is not valid JSON at
// all. That is damage found ABOVE the framing layer -- the checksum already
// vouches for the bytes, so it must be FrameIntact, not a torn tail -- and
// still the caller's explicit, visible choice to skip by resuming at FrameEnd.
func TestStreamAuditDecodeFailureUnderValidMAC(t *testing.T) {
	dir, offs := writeAuditTrail(t, 3)
	path := filepath.Join(dir, AuditFileName)
	key, err := loadMACKey(macKeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	c := codec{version: FormatVersion, key: key}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// Record 1 kept whole; record 2 replaced by a verified TypeAuditMessage
	// frame whose payload is not JSON at all (not even a JSON scalar); record
	// 3's bytes follow unchanged.
	var out []byte
	out = append(out, b[:offs[1]]...)
	badOff := int64(len(out))
	out = append(out, c.encodeFrame(2, TypeAuditMessage, []byte("not json"))...)
	out = append(out, b[offs[2]:]...)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}

	got, res, err := streamAll(t, dir, wideOpen())
	if err != nil {
		t.Fatalf("StreamAudit: %v", err)
	}
	if res.Stop != AuditStopDamaged {
		t.Fatalf("Stop = %v, want %v", res.Stop, AuditStopDamaged)
	}
	if res.Tail == nil || res.Tail.Offset != badOff || !res.Tail.FrameIntact {
		t.Fatalf("Tail = %+v, want a CorruptError at offset %d with FrameIntact", res.Tail, badOff)
	}
	if !errors.Is(res.Tail, ErrCorrupt) {
		t.Fatalf("Tail %v does not match ErrCorrupt", res.Tail)
	}
	if errors.Is(res.Tail, io.ErrUnexpectedEOF) {
		t.Fatalf("Tail %v claims a short read, but the frame verified and is structurally complete", res.Tail)
	}
	if !sameSeqs(seqsOf(got), []uint64{1}) {
		t.Fatalf("delivered %v, want [1]", seqsOf(got))
	}
}

// TestStreamAuditMACMismatch: a frame whose tag fails is damage even when it is
// the very last thing in the file, a wrong key is a refusal with nothing
// delivered, and a missing key is a refusal that creates no key.
func TestStreamAuditMACMismatch(t *testing.T) {
	t.Run("last-frame-tag", func(t *testing.T) {
		const n = 3
		dir, offs := writeAuditTrail(t, n)
		path := filepath.Join(dir, AuditFileName)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		b[offs[n-1]+frameCoveredBytes] ^= 0xff // the stored MAC of the last frame
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		got, res, err := streamAll(t, dir, wideOpen())
		if err != nil {
			t.Fatalf("StreamAudit: %v", err)
		}
		// A complete-length frame is not a partial write (see auditstream.go,
		// "prefix visibility"), so this is DAMAGE, not a torn tail.
		if res.Stop != AuditStopDamaged || res.Tail == nil || res.Tail.Offset != offs[n-1] {
			t.Fatalf("Stop %v Tail %v, want damaged at %d", res.Stop, res.Tail, offs[n-1])
		}
		if !sameSeqs(seqsOf(got), []uint64{1, 2}) {
			t.Fatalf("delivered %v, want [1 2]", seqsOf(got))
		}
	})

	t.Run("wrong-key", func(t *testing.T) {
		dir, _ := writeAuditTrail(t, 3)
		other := bytes.Repeat([]byte("7"), 64)
		if err := os.WriteFile(macKeyPath(dir), append(other, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		got, res, err := streamAll(t, dir, wideOpen())
		if err == nil || !errors.Is(err, ErrCorrupt) {
			t.Fatalf("StreamAudit under the wrong key: err %v, want one matching ErrCorrupt", err)
		}
		if len(got) != 0 || res.Records != 0 {
			t.Fatalf("delivered %d records under the wrong key", len(got))
		}
	})

	t.Run("missing-key-is-not-created", func(t *testing.T) {
		dir, _ := writeAuditTrail(t, 2)
		if err := os.Remove(macKeyPath(dir)); err != nil {
			t.Fatal(err)
		}
		before := dirSnapshot(t, dir)
		got, _, err := streamAll(t, dir, wideOpen())
		if !errors.Is(err, ErrMACKeyMissing) {
			t.Fatalf("err %v, want ErrMACKeyMissing", err)
		}
		if len(got) != 0 {
			t.Fatalf("delivered %d records with no key", len(got))
		}
		if _, err := os.Stat(macKeyPath(dir)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a read created %s (stat err %v): a reader must never mint a key", MACKeyFileName, err)
		}
		if after := dirSnapshot(t, dir); after != before {
			t.Fatalf("the data directory changed:\nbefore %s\nafter  %s", before, after)
		}
	})

	// A trail that holds its header and NO records is the one case where
	// macKeyFor (unlike loadMACKey) would be willing to mint a key: size ==
	// fileHeaderSize, not >, so macKeyMayBeCreated's "already has records"
	// guard does not fire. A reader built on resolveCodec/macKeyFor instead of
	// loadMACKey would synthesize a fresh key here and then fail the header
	// check under it, instead of refusing cleanly with no key ever created.
	t.Run("missing-key-is-not-created-on-an-empty-trail", func(t *testing.T) {
		dir, _ := writeAuditTrail(t, 0)
		if err := os.Remove(macKeyPath(dir)); err != nil {
			t.Fatal(err)
		}
		before := dirSnapshot(t, dir)
		got, _, err := streamAll(t, dir, wideOpen())
		if !errors.Is(err, ErrMACKeyMissing) {
			t.Fatalf("err %v, want ErrMACKeyMissing", err)
		}
		if len(got) != 0 {
			t.Fatalf("delivered %d records with no key", len(got))
		}
		if _, statErr := os.Stat(macKeyPath(dir)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("a read created %s (stat err %v, StreamAudit err %v): a reader must never mint a key",
				MACKeyFileName, statErr, err)
		}
		if after := dirSnapshot(t, dir); after != before {
			t.Fatalf("the data directory changed:\nbefore %s\nafter  %s", before, after)
		}
	})

	t.Run("not-an-audit-v2-file", func(t *testing.T) {
		dir, _ := writeAuditTrail(t, 1)
		wal, err := os.ReadFile(filepath.Join(dir, WALFileName))
		if err != nil {
			t.Fatal(err)
		}
		// The WAL where the trail should be: refused, not read.
		if err := os.WriteFile(filepath.Join(dir, AuditFileName), wal, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := streamAll(t, dir, wideOpen()); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("a WAL in place of the trail: err %v, want ErrCorrupt", err)
		}
		// A version 1 header (unkeyed CRC32C) is refused even when shorter than
		// a version 2 header, rather than reported as an innocent torn tail.
		v1 := codec{version: formatVersionV1}.makeFileHeader(KindAudit)
		if err := os.WriteFile(filepath.Join(dir, AuditFileName), v1, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := streamAll(t, dir, wideOpen()); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("a version 1 trail: err %v, want ErrCorrupt", err)
		}
	})
}

// TestStreamAuditTakesNoDirLock reads while the data directory's EXCLUSIVE lock
// is held, as it is by a running bus, and requires the read to succeed and to
// write nothing -- not even a bus.lock in a directory that had none.
func TestStreamAuditTakesNoDirLock(t *testing.T) {
	dir, _ := writeAuditTrail(t, 3)

	// No lock file yet: a read must not create one.
	before := dirSnapshot(t, dir)
	if _, res, err := streamAll(t, dir, wideOpen()); err != nil || res.Stop != AuditStopEnd {
		t.Fatalf("StreamAudit: %v %v", res.Stop, err)
	}
	if after := dirSnapshot(t, dir); after != before {
		t.Fatalf("a read changed the data directory:\nbefore %s\nafter  %s", before, after)
	}

	lock, err := dirlock.Acquire(dir)
	if err != nil {
		t.Fatalf("dirlock.Acquire: %v", err)
	}
	defer lock.Release()
	got, res, err := streamAll(t, dir, wideOpen())
	if err != nil {
		t.Fatalf("StreamAudit with the dirlock held by another holder: %v", err)
	}
	if res.Stop != AuditStopEnd || !sameSeqs(seqsOf(got), wantSeqs(3)) {
		t.Fatalf("with the lock held: Stop %v delivered %v", res.Stop, seqsOf(got))
	}
	// And the lock is still ours: the reader neither took nor broke it.
	if _, err := dirlock.Acquire(dir); !errors.Is(err, dirlock.ErrLocked) {
		t.Fatalf("second Acquire after the read: %v, want ErrLocked", err)
	}
}

// TestStreamAuditIsBounded: the record and byte budgets stop a call, the
// resume chain delivers every record exactly once, and out-of-range options are
// refused before any I/O.
func TestStreamAuditIsBounded(t *testing.T) {
	const n = 7
	dir, offs := writeAuditTrail(t, n)
	frame := offs[1] - offs[0]

	for _, tc := range []struct {
		name       string
		maxRecords int
		maxBytes   int64
		perCall    int
	}{
		{"records-2", 2, MaxAuditStreamBytes, 2},
		{"records-1", 1, MaxAuditStreamBytes, 1},
		{"bytes-1-frame", MaxAuditStreamRecords, frame, 1},
		{"bytes-3-frames", MaxAuditStreamRecords, 3*frame + frame/2, 3},
		// A budget smaller than one frame still makes progress: one frame per
		// call, so the worst case over-runs MaxBytes by at most one frame.
		{"bytes-tiny", MaxAuditStreamRecords, 1, 1},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var all []AuditStreamEntry
			opts := AuditStreamOptions{MaxRecords: tc.maxRecords, MaxBytes: tc.maxBytes}
			for calls := 0; ; calls++ {
				if calls > n+2 {
					t.Fatalf("no end after %d calls", calls)
				}
				got, res, err := streamAll(t, dir, opts)
				if err != nil {
					t.Fatalf("call %d: %v", calls, err)
				}
				if len(got) > tc.perCall {
					t.Fatalf("call %d delivered %d records, bound allows %d", calls, len(got), tc.perCall)
				}
				all = append(all, got...)
				if res.Stop == AuditStopEnd {
					break
				}
				if res.Stop != AuditStopBound {
					t.Fatalf("call %d: Stop %v, want bound or end", calls, res.Stop)
				}
				if len(got) != tc.perCall {
					t.Fatalf("call %d stopped on the bound after %d records, want %d", calls, len(got), tc.perCall)
				}
				opts.Offset, opts.AfterIndex = res.NextOffset, res.LastIndex
			}
			if !sameSeqs(seqsOf(all), wantSeqs(n)) {
				t.Fatalf("resume chain delivered %v, want %v", seqsOf(all), wantSeqs(n))
			}
		})
	}

	t.Run("options-refused", func(t *testing.T) {
		for _, o := range []AuditStreamOptions{
			{MaxRecords: 0, MaxBytes: 1},
			{MaxRecords: 1, MaxBytes: 0},
			{MaxRecords: -1, MaxBytes: 1},
			{MaxRecords: 1, MaxBytes: -1},
			{MaxRecords: MaxAuditStreamRecords + 1, MaxBytes: 1},
			{MaxRecords: 1, MaxBytes: MaxAuditStreamBytes + 1},
			{MaxRecords: 1, MaxBytes: 1, Offset: -1},
			{MaxRecords: 1, MaxBytes: 1, Offset: FileHeaderSize - 1},
		} {
			calls := 0
			_, err := StreamAudit(dir, o, func(AuditStreamEntry) error { calls++; return nil })
			if !errors.Is(err, ErrAuditStreamOptions) || calls != 0 {
				t.Fatalf("options %+v: err %v calls %d, want ErrAuditStreamOptions and no record", o, err, calls)
			}
		}
		if _, err := StreamAudit(dir, wideOpen(), nil); !errors.Is(err, ErrAuditStreamOptions) {
			t.Fatalf("nil callback: err %v, want ErrAuditStreamOptions", err)
		}
	})

	// An offset past the end of the file means the trail is not the file the
	// caller was reading (quarantined and restarted, or replaced): an error,
	// never an empty "end".
	t.Run("offset-past-end", func(t *testing.T) {
		fi, err := os.Stat(filepath.Join(dir, AuditFileName))
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = streamAll(t, dir, AuditStreamOptions{Offset: fi.Size() + 1, MaxRecords: 1, MaxBytes: 1})
		if !errors.Is(err, ErrAuditStreamOffset) {
			t.Fatalf("offset past end: err %v, want ErrAuditStreamOffset", err)
		}
	})

	// A frame header that declares an absurd payload length is refused
	// WITHOUT allocating it: the bound on memory is MaxPayloadSize per record.
	t.Run("absurd-length", func(t *testing.T) {
		dir, offs := writeAuditTrail(t, 2)
		path := filepath.Join(dir, AuditFileName)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		b[offs[1]] = 0xff // payloadLen's top byte: ~4 GiB
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		got, res, err := streamAll(t, dir, wideOpen())
		if err != nil || res.Stop != AuditStopDamaged || len(got) != 1 {
			t.Fatalf("absurd length: delivered %d Stop %v err %v, want 1 damaged nil", len(got), res.Stop, err)
		}
	})

	// The callback's error ends the call, is returned unchanged, and the
	// rejected record is NOT counted as consumed.
	t.Run("callback-error", func(t *testing.T) {
		stop := errors.New("caller stop")
		seen := 0
		res, err := StreamAudit(dir, wideOpen(), func(AuditStreamEntry) error {
			seen++
			if seen == 3 {
				return stop
			}
			return nil
		})
		if !errors.Is(err, stop) || res.Records != 2 || res.NextOffset != offs[2] {
			t.Fatalf("err %v Records %d NextOffset %d, want caller stop, 2, %d", err, res.Records, res.NextOffset, offs[2])
		}
	})
}

// TestStreamAuditConcurrentAppend answers the `peer list` objection directly:
// a read racing an append CAN see a half-written tail record. Two halves.
//
// Deterministic: a valid frame is appended a few bytes at a time, and after
// every write the reader must say "torn tail at this frame's offset" -- until
// the last byte lands, when it must deliver the record and say "end".
//
// Live: a real Log appends messages while a reader polls from NextOffset with
// small bounds. Every delivered record is whole and verified, nothing is
// delivered twice or out of order, AuditStopDamaged never appears, and once the
// writer is done the reader reaches AuditStopEnd holding every message.
func TestStreamAuditConcurrentAppend(t *testing.T) {
	t.Run("byte-by-byte", func(t *testing.T) {
		dir, _ := writeAuditTrail(t, 2)
		path := filepath.Join(dir, AuditFileName)
		key, err := loadMACKey(macKeyPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		recs, end, err := ScanAll(path, KindAudit)
		if err != nil {
			t.Fatal(err)
		}
		c := codec{version: FormatVersion, key: key}
		frame := c.encodeFrame(3, TypeAuditMessage, recs[1].Payload)
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()

		opts := wideOpen()
		for written := 0; written < len(frame); {
			step := 7
			if written+step > len(frame) {
				step = len(frame) - written
			}
			if _, err := f.WriteAt(frame[written:written+step], end+int64(written)); err != nil {
				t.Fatal(err)
			}
			written += step
			got, res, err := streamAll(t, dir, opts)
			if err != nil {
				t.Fatalf("after %d of %d bytes: %v", written, len(frame), err)
			}
			if written < len(frame) {
				if res.Stop != AuditStopTornTail || res.Tail == nil || res.Tail.Offset != end || len(got) != 2 {
					t.Fatalf("after %d of %d bytes: Stop %v Tail %v delivered %d, want torn tail at %d with 2 records",
						written, len(frame), res.Stop, res.Tail, len(got), end)
				}
				continue
			}
			if res.Stop != AuditStopEnd || len(got) != 3 || got[2].Index != 3 {
				t.Fatalf("frame complete: Stop %v delivered %d, want end with 3", res.Stop, len(got))
			}
		}
	})

	t.Run("live-log", func(t *testing.T) {
		const m = 60
		dir := t.TempDir()
		l, err := Open(LogOptions{Dir: dir, Now: func() time.Time { return auditTestTime }})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer l.Close()

		var wg sync.WaitGroup
		done := make(chan struct{})
		var writeErr error
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(done)
			for i := 1; i <= m; i++ {
				if _, err := l.Write(auditEntry(uint64(i), `{"to":"bus-alpha.worker-2"}`)); err != nil {
					writeErr = err
					return
				}
			}
		}()

		var seqs []uint64
		opts := AuditStreamOptions{MaxRecords: 4, MaxBytes: 1 << 16}
		finished := false
		tornTails := 0
		polls := 0
		for ; ; polls++ {
			if polls > 100000 {
				t.Fatalf("reader made no progress: %d of %d after %d polls", len(seqs), m, polls)
			}
			select {
			case <-done:
				finished = true
			default:
			}
			got, res, err := streamAll(t, dir, opts)
			if err != nil {
				t.Fatalf("poll %d: %v", polls, err)
			}
			if res.Stop == AuditStopDamaged {
				t.Fatalf("poll %d: a live append was reported as damage: %v", polls, res.Tail)
			}
			if res.Stop == AuditStopTornTail {
				tornTails++
			}
			seqs = append(seqs, seqsOf(got)...)
			opts.Offset, opts.AfterIndex = res.NextOffset, res.LastIndex
			if finished && res.Stop == AuditStopEnd {
				break
			}
		}
		wg.Wait()
		if writeErr != nil {
			t.Fatalf("writer: %v", writeErr)
		}
		if !sameSeqs(seqs, wantSeqs(m)) {
			t.Fatalf("reader saw %v, want 1..%d exactly once in order", seqs, m)
		}
		// Observational only, never asserted on: whether this run actually hit
		// the torn-tail path depends on OS scheduling and page-cache timing
		// between the writer's pwrite and this goroutine's read, so 0 here does
		// not mean the path is untested -- TestStreamAuditConcurrentAppend's
		// byte-by-byte subtest is the deterministic proof of AuditStopTornTail.
		// This count just records whether the live race happened to produce one
		// on this run.
		t.Logf("live-log: %d of %d polls reported AuditStopTornTail", tornTails, polls)
	})
}
