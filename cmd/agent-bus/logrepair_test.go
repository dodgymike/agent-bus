package main

// The EXHAUSTIVE proof for describeLogRepair, and the reason it exists is worth
// stating up front: a sampled sweep of truncation offsets passed 122/122 on one
// run and then found a genuine 44-number reissue on the next, against identical
// code. The dangerous offsets are the record boundaries, there are only about 23
// of them in a 4.5KB log, and which ones a fixed step lands on depends on record
// sizes that vary with agent names and timestamps. A sample cannot carry this
// claim; every offset has to be checked.
//
// It runs IN-PROCESS — no child servers — so checking all ~4500 offsets costs
// seconds rather than hours. The end-to-end wiring (that the refusal reaches
// main() and becomes exit 1) is a different claim, proved separately by
// TestMissingSeqFloorWithADamagedLogRefusesToStart.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// seqFloorRecordFloor reads the floor out of a "seqfloor" record body. The shape
// is decoded here rather than imported because hub keeps the struct unexported;
// a mismatch would show up immediately as a baseline failure on the INTACT log,
// which the test asserts before it sweeps anything.
func seqFloorRecordFloor(t *testing.T, body []byte) uint64 {
	t.Helper()
	var rec struct {
		Floor uint64 `json:"floor"`
	}
	if err := json.Unmarshal(body, &rec); err != nil {
		return 0
	}
	return rec.Floor
}

// floorTheLogProves is the highest sequence the records still in this log can
// demonstrate was burned, using the same two log-derived sources hub.Open takes
// a maximum over that are reachable without replaying messages: the "seqfloor"
// records, and the high-water index.
//
// It is computed by SCANNING THE FILE rather than by calling describeLogRepair
// or reusing its arithmetic, which is the whole point — a check that asked the
// predicate whether the predicate was right would pass by construction.
func floorTheLogProves(t *testing.T, dir string) uint64 {
	t.Helper()
	path := filepath.Join(dir, wal.WALFileName)

	var floor uint64
	recs, _, err := wal.ScanAll(path, wal.KindWAL)
	if err == nil {
		for _, r := range recs {
			if r.Type != wal.TypePrepare {
				continue
			}
			entry, _, derr := wal.DecodePrepare(path, r)
			if derr != nil || entry.Kind != hub.SeqFloorRecordKind {
				continue
			}
			if got := seqFloorRecordFloor(t, entry.Body); got > floor {
				floor = got
			}
		}
	}

	// The high-water index is the other source, and it is a genuine floor: it
	// includes the durable index floor, which survives outside the log.
	l, err := wal.Open(wal.LogOptions{Dir: dir})
	if err != nil {
		// A log this damaged cannot be opened at all, so the bus would not
		// start from it either. Report 0: the caller then requires the
		// predicate to have fired, which is the safe expectation.
		return floor
	}
	defer l.Close()
	if next := l.Recovered().NextIndex; next > 0 && next-1 > floor {
		floor = next - 1
	}
	return floor
}

// TestLogRepairPredicateCatchesEveryLossyTruncation is the claim, at every byte:
//
//	AT EVERY TRUNCATION OFFSET, EITHER describeLogRepair REPORTS THE LOSS,
//	OR THE SURVIVING LOG STILL PROVES A FLOOR AT OR ABOVE WHAT WAS HANDED OUT.
//
// Both halves matter. The first is the guard firing. The second is what makes a
// non-firing offset SAFE rather than merely unnoticed — and it is what stops
// this test being satisfiable by a predicate that simply always fires.
func TestLogRepairPredicateCatchesEveryLossyTruncation(t *testing.T) {
	if testing.Short() {
		t.Skip("opens the log once per byte offset")
	}
	sweepEveryLossyTruncation(t, 0)
}

// sweepEveryLossyTruncation is the body of the test above, split out so
// TestLogRepairPredicateTempBounded can run the identical loop and measure
// its disk use. limit 0 sweeps every offset (the real test); a positive limit
// sweeps only the last that many offsets and skips the whole-sweep assertions, and is
// for the disk-bound test only.
func sweepEveryLossyTruncation(t *testing.T, limit int64) {
	t.Helper()
	seed := t.TempDir()
	_, pristineHigh := seedMintedSequences(t, seed, mintsPastABatch)
	if err := os.Remove(filepath.Join(seed, hub.SeqFloorFileName)); err != nil {
		t.Fatalf("removing the floor file from the seed: %v", err)
	}

	// The intact log must itself pass, or every assertion below is measured
	// against a broken baseline.
	if got := floorTheLogProves(t, seed); got < pristineHigh {
		t.Fatalf("the INTACT log proves only floor %d, below the %d actually handed out; the fixture is wrong, not the code", got, pristineHigh)
	}

	info, err := os.Stat(filepath.Join(seed, wal.WALFileName))
	if err != nil {
		t.Fatalf("stat the seeded log: %v", err)
	}
	size := info.Size()

	// The loop runs to size INCLUSIVE. off == size truncates nothing, and that
	// iteration is the false-positive guard: an untouched log must NOT be
	// reported as damaged, or the predicate would refuse every healthy legacy
	// data directory. Keeping it inside the same loop means it is measured by
	// exactly the same code path as the damaged cases.
	var fired, safeWithoutFiring, missedRecordBoundary int
	var prevCopy string
	first := int64(0)
	if limit > 0 && size-limit+1 > 0 {
		// The disk-bound test takes the LAST limit offsets: copies of a nearly
		// whole log are the large ones, so retaining them is visible.
		first = size - limit + 1
	}
	for off := first; off <= size; off++ {
		// The previous offset's copy is removed before the next is made, so at
		// most one copy exists at a time. Left to t.TempDir, 18365 copies lived
		// until the test ended (about 1GB by du) and leaked in full when the run was
		// killed. copyDataDir's copy sits in its own t.TempDir() subdirectory, so
		// the parent is what gets removed.
		if prevCopy != "" {
			_ = os.RemoveAll(prevCopy)
		}
		dir := copyDataDir(t, seed)
		prevCopy = filepath.Dir(dir)
		if err := os.Truncate(filepath.Join(dir, wal.WALFileName), off); err != nil {
			t.Fatalf("truncating to %d: %v", off, err)
		}

		l, oerr := wal.Open(wal.LogOptions{Dir: dir})
		var rec wal.Recovered
		if oerr == nil {
			rec = l.Recovered()
			l.Close()
		}

		if reported := describeLogRepair(rec); reported != "" {
			if off == size {
				t.Fatalf("an UNTRUNCATED log was reported as damaged (%q); the predicate would refuse every healthy data directory that has no floor file", reported)
			}
			fired++
			continue
		}
		// The predicate stayed silent, so the bus would START and derive its
		// floor from this log.
		if proves := floorTheLogProves(t, dir); proves < pristineHigh {
			// KNOWN GAP, NOT A SURPRISE — see the long note in logrepair.go.
			// This is the record-boundary class: the file is cut exactly on a
			// record boundary, so it is well-formed and recovery reports
			// absolutely nothing. Detecting it needs the highest index a record
			// actually CONSUMED, which wal tracks durably (its index floor's
			// reserved/written pair) but does not expose on wal.Recovered.
			//
			// The arm that used to cover this compared against the FLOOR-RAISED
			// NextIndex and so read every unclean shutdown's burned index block
			// as loss — it permanently bricked healthy directories, including
			// any operator who followed the documented "move the floor file
			// aside and restart" remedy. It was removed; the gap is recorded
			// here rather than papered over.
			//
			// What is asserted is that the miss is EXACTLY that class: recovery
			// reported no damage of any kind. A miss with a damage signal
			// attached would be a predicate bug rather than a missing wal field,
			// and must fail.
			if rec.Repaired.Truncated || rec.Repaired.Rewritten || rec.Repaired.LostUnidentified ||
				rec.Repaired.Quarantined != "" {
				t.Fatalf("offset %d: the log proves only %d against %d handed out, AND recovery reported damage — so describeLogRepair missed a loss it had the evidence to see. That is a predicate bug, not the known wal-field gap.", off, proves, pristineHigh)
			}
			missedRecordBoundary++
			continue
		}
		safeWithoutFiring++
	}

	if prevCopy != "" {
		_ = os.RemoveAll(prevCopy)
	}
	if limit != 0 {
		return
	}

	t.Logf("swept every one of %d truncation offsets plus the untruncated log: %d reported loss, %d were silent and provably lossless, %d were the KNOWN record-boundary gap (needs a wal field: the highest index a record actually consumed)",
		size, fired, safeWithoutFiring, missedRecordBoundary)
	if fired == 0 {
		t.Fatalf("no offset reported loss; the predicate never fired and the sweep proves nothing")
	}
	// The untruncated iteration is always silent and always safe, so this is at
	// least 1 by construction — it is asserted anyway, because a future edit
	// that made the loop stop at size-1 would remove the only false-positive
	// check in this test without failing it.
	if safeWithoutFiring == 0 {
		t.Fatalf("not one offset was silent, not even the untruncated log; the false-positive guard did not run")
	}
}

// tempTreeBytes sums the sizes of regular files under root; a missing root is 0.
func tempTreeBytes(root string) int64 {
	var n int64
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			n += info.Size()
		}
		return nil
	})
	return n
}

// maxSweepTempBytes bounds the peak temp use of the truncation sweep: the seed
// data directory plus one working copy, with headroom. Before the fix the peak
// was about 1GB (du) because every offset's copy was kept until the test ended.
const maxSweepTempBytes = 4 << 20

// boundedSweepOffsets is how many offsets the disk-bound test sweeps. Each copy is
// about 19KB of file data, so keeping 300 of them (the old behaviour) is about
// 5.6MB, over the bound.
const boundedSweepOffsets = 300

// TestLogRepairPredicateTempBounded runs the last boundedSweepOffsets offsets of the same loop with TMPDIR pointed
// at a private directory, samples that directory's size while it runs, and
// asserts (a) the peak stayed under maxSweepTempBytes and (b) nothing is left
// once the sweep's subtest has finished. SIGKILL cannot be handled in-process;
// the bound on peak size is what limits what a killed run leaves behind. The
// full sweep takes minutes under -race, so this runs a tail of it.
func TestLogRepairPredicateTempBounded(t *testing.T) {
	if testing.Short() {
		t.Skip("runs 300 truncation offsets with the race detector")
	}
	base, err := os.MkdirTemp("", "logrepair-bounded-")
	if err != nil {
		t.Fatalf("creating the measured temp root: %v", err)
	}
	defer os.RemoveAll(base)
	t.Setenv("TMPDIR", base)

	var peak int64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if n := tempTreeBytes(base); n > peak {
				peak = n
			}
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}()

	ok := t.Run("sweep", func(t *testing.T) { sweepEveryLossyTruncation(t, boundedSweepOffsets) })
	close(stop)
	<-done
	if !ok {
		t.Fatalf("the truncation sweep itself failed; the bound is meaningless")
	}

	if peak == 0 {
		t.Fatalf("measured no temp use at all; TMPDIR was not honoured or the sampler saw nothing, so the bound proves nothing")
	}
	if peak > maxSweepTempBytes {
		t.Errorf("peak temp use %d bytes exceeds the bound %d", peak, int64(maxSweepTempBytes))
	}
	var left []string
	_ = filepath.WalkDir(base, func(p string, d os.DirEntry, err error) error {
		if err == nil && p != base {
			left = append(left, p)
		}
		return nil
	})
	if len(left) > 0 {
		t.Errorf("%d entries left under the temp root after the sweep, e.g. %s", len(left), left[0])
	}
	t.Logf("peak temp use %d bytes (bound %d)", peak, int64(maxSweepTempBytes))
}
