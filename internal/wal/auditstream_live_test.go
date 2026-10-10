package wal

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// ADMIN-6 gate findings, each pinned by a test (reviewer, reliability-reviewer,
// security, 2026-10-09). The callback runs while the call is in progress, so it
// is the deterministic point at which to change the file under the reader.
// ---------------------------------------------------------------------------

// TestStreamAuditStopsAtSnapshot: a frame appended DURING the call, at the old
// end of file, is not read. The call ends at SnapshotSize; the next call
// delivers it.
func TestStreamAuditStopsAtSnapshot(t *testing.T) {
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
	frame := codec{version: FormatVersion, key: key}.encodeFrame(3, TypeAuditMessage, recs[1].Payload)

	n := 0
	res, err := StreamAudit(dir, wideOpen(), func(AuditStreamEntry) error {
		n++
		if n == 2 {
			f, err := os.OpenFile(path, os.O_WRONLY, 0)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := f.WriteAt(frame, end); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || res.Records != 2 || res.Stop != AuditStopEnd || res.NextOffset != res.SnapshotSize || res.SnapshotSize != end {
		t.Fatalf("read past the snapshot: %+v err %v; want 2 records, end, NextOffset = SnapshotSize = %d", res, err, end)
	}
	got, res2, err := streamAll(t, dir, AuditStreamOptions{Offset: res.NextOffset, AfterIndex: res.LastIndex,
		MaxRecords: 10, MaxBytes: 1 << 20, SameFileAs: res.File})
	if err != nil || res2.Stop != AuditStopEnd || len(got) != 1 || got[0].Index != 3 {
		t.Fatalf("next call: %d records Stop %v err %v, want the appended record", len(got), res2.Stop, err)
	}
}

// TestStreamAuditShrinkDuringReadIsNotEnd: the bus's startup repair truncating
// the trail mid-call must not be reported as a clean end.
func TestStreamAuditShrinkDuringReadIsNotEnd(t *testing.T) {
	const n = 40 // enough frames that the truncation lands beyond bufio's first fill
	dir, offs := writeAuditTrail(t, n)
	path := filepath.Join(dir, AuditFileName)
	seen := 0
	res, err := StreamAudit(dir, wideOpen(), func(AuditStreamEntry) error {
		seen++
		if seen == 1 {
			return os.Truncate(path, offs[n-5]) // a frame boundary
		}
		return nil
	})
	if err != nil {
		t.Fatalf("StreamAudit: %v", err)
	}
	if res.Stop != AuditStopTornTail || res.Tail == nil || !errors.Is(res.Tail, io.ErrUnexpectedEOF) {
		t.Fatalf("Stop %v Tail %v after a mid-read truncation, want torn-tail", res.Stop, res.Tail)
	}
	if res.NextOffset == res.SnapshotSize {
		t.Fatalf("NextOffset %d equals the pre-truncation size", res.NextOffset)
	}
}

// TestStreamAuditInflatedLengthReadsAsTornTail pins the documented limit: a
// mid-file frame whose length was damaged upward past EOF is reported as a
// torn tail (still reported, nothing behind it delivered), and stays at the
// same offset across calls -- the stall a caller must treat as damage.
func TestStreamAuditInflatedLengthReadsAsTornTail(t *testing.T) {
	dir, offs := writeAuditTrail(t, 5)
	path := filepath.Join(dir, AuditFileName)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// payloadLen of record 3 -> 900000: under MaxPayloadSize, past EOF.
	b[offs[2]], b[offs[2]+1], b[offs[2]+2], b[offs[2]+3] = 0x00, 0x0d, 0xbb, 0xa0
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	for call := 0; call < 2; call++ {
		got, res, err := streamAll(t, dir, wideOpen())
		if err != nil || res.Stop != AuditStopTornTail || res.Tail == nil || res.Tail.Offset != offs[2] || len(got) != 2 {
			t.Fatalf("call %d: %d records Stop %v Tail %v err %v, want 2 then torn-tail at %d",
				call, len(got), res.Stop, res.Tail, err, offs[2])
		}
	}
}

// TestStreamAuditDetectsReplacedTrail: a trail rewritten through a rename (as
// recovery's rewrite and quarantine do) is refused when SameFileAs is passed.
func TestStreamAuditDetectsReplacedTrail(t *testing.T) {
	dir, _ := writeAuditTrail(t, 3)
	path := filepath.Join(dir, AuditFileName)
	_, res, err := streamAll(t, dir, wideOpen())
	if err != nil || res.File == nil {
		t.Fatalf("first read: File %v err %v", res.File, err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	opts := wideOpen()
	opts.Offset, opts.AfterIndex, opts.SameFileAs = res.NextOffset, res.LastIndex, res.File
	calls := 0
	_, err = StreamAudit(dir, opts, func(AuditStreamEntry) error { calls++; return nil })
	if !errors.Is(err, ErrAuditStreamReplaced) || calls != 0 {
		t.Fatalf("replaced trail: err %v calls %d, want ErrAuditStreamReplaced and nothing delivered", err, calls)
	}
}

// TestStreamAuditCountsIndexGaps: a hole left by recovery is counted, not
// passed over.
func TestStreamAuditCountsIndexGaps(t *testing.T) {
	dir, offs := writeAuditTrail(t, 4)
	path := filepath.Join(dir, AuditFileName)
	key, err := loadMACKey(macKeyPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	recs, _, err := ScanAll(path, KindAudit)
	if err != nil {
		t.Fatal(err)
	}
	c := codec{version: FormatVersion, key: key}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := append([]byte(nil), b[:offs[0]]...)
	for i, idx := range []uint64{1, 2, 5, 9} { // two holes
		out = append(out, c.encodeFrame(idx, TypeAuditMessage, recs[i].Payload)...)
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	got, res, err := streamAll(t, dir, wideOpen())
	if err != nil || res.Stop != AuditStopEnd || len(got) != 4 || res.Gaps != 2 {
		t.Fatalf("%d records Stop %v Gaps %d err %v, want 4 end 2 nil", len(got), res.Stop, res.Gaps, err)
	}
	// A resume carries the count across the boundary via AfterIndex.
	opts := wideOpen()
	opts.Offset, opts.AfterIndex = got[2].Offset, 3
	_, res, err = streamAll(t, dir, opts)
	if err != nil || res.Gaps != 2 {
		t.Fatalf("resume after index 3: Gaps %d err %v, want 2 (3->5, 5->9)", res.Gaps, err)
	}
}

// TestStreamAuditRefusesFIFOAndSymlink: a FIFO at the path is refused without
// blocking, and a symlink is refused rather than followed.
func TestStreamAuditRefusesFIFOAndSymlink(t *testing.T) {
	t.Run("fifo", func(t *testing.T) {
		dir, _ := writeAuditTrail(t, 1)
		path := filepath.Join(dir, AuditFileName)
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Skipf("mkfifo unsupported here: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, _, err := streamAll(t, dir, wideOpen())
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("a FIFO was read as a trail")
			}
		case <-time.After(5 * time.Second):
			// Unblock the open so the goroutine can finish, then fail.
			if w, err := os.OpenFile(path, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
				w.Close()
			}
			t.Fatal("StreamAudit blocked opening a FIFO")
		}
	})
	t.Run("symlink", func(t *testing.T) {
		dir, _ := writeAuditTrail(t, 2)
		path := filepath.Join(dir, AuditFileName)
		real := filepath.Join(dir, "elsewhere.audit")
		if err := os.Rename(path, real); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(real, path); err != nil {
			t.Fatal(err)
		}
		got, _, err := streamAll(t, dir, wideOpen())
		if err == nil || len(got) != 0 {
			t.Fatalf("a symlinked trail was followed: %d records err %v", len(got), err)
		}
	})
}
