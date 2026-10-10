package httpapi

// ADMIN-7 gate fixes (reviewer, reliability-reviewer and security findings,
// 2026-10-10). Every test here is named TestOperatorAudit*.

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/wal"
)

// TestOperatorAuditTornTailStaleMtimeAlarmsOnFirstRead: a torn tail whose
// file was last modified longer ago than the alarm window raises the alarm on
// the first read, with no earlier poll.
func TestOperatorAuditTornTailStaleMtimeAlarmsOnFirstRead(t *testing.T) {
	dir, sizes := writeAuditTestTrail(t, 2)
	path := filepath.Join(dir, wal.AuditFileName)
	if err := os.Truncate(path, sizes[0]+9); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
	r := newAuditRig(t, dir)
	p := r.page("")
	if p.Stop != OperatorAuditStopTornTail || p.Tail == nil || !p.Tail.Alarm || p.Tail.PersistedSeconds < 59 {
		t.Fatalf("first read of a stale torn tail: stop %q tail %+v, want an alarm with ~60s persisted", p.Stop, p.Tail)
	}
	if c := strings.Count(r.logBuf.String(), "not an append in flight"); c != 1 {
		t.Fatalf("alarm logged %d times, want 1", c)
	}
}

// TestOperatorAuditCursorPastShrunkTrailIs409: a trail truncated in place below
// a cursor's offset -- including below its own file header -- is 409
// audit_stream_replaced, never a cursor the route would then refuse with 400.
func TestOperatorAuditCursorPastShrunkTrailIs409(t *testing.T) {
	dir, _ := writeAuditTestTrail(t, 2)
	path := filepath.Join(dir, wal.AuditFileName)
	r := newAuditRig(t, dir)
	cursor := r.page("").NextCursor
	if err := os.Truncate(path, 10); err != nil { // shorter than the header
		t.Fatal(err)
	}
	got := r.get(afterQuery(cursor, 0))
	if got.status != http.StatusConflict || !strings.Contains(got.body, CodeAuditStreamReplaced) {
		t.Fatalf("cursor past a trail shrunk below its header: %d %s, want 409 %s", got.status, got.body, CodeAuditStreamReplaced)
	}
}

// TestOperatorAuditForgedDamageDoesNotResetAlarm: a damaged stop at an offset
// past a remembered torn tail (reachable only with a forged cursor) does not
// reset the torn-tail window.
func TestOperatorAuditForgedDamageDoesNotResetAlarm(t *testing.T) {
	dir, sizes := writeAuditTestTrail(t, 3)
	path := filepath.Join(dir, wal.AuditFileName)
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Torn tail inside record 3's payload (its frame header is complete). A
	// forged cursor into that payload reads JSON text as a frame header: an
	// absurd length, which is DAMAGE, with NextOffset past the torn offset --
	// the case that used to reset the window.
	if err := os.WriteFile(path, full[:sizes[2]-10], 0o600); err != nil {
		t.Fatal(err)
	}
	// mtime in the future, so the window runs from the first sighting only
	// and the test fails if the forged read resets that sighting.
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
	r := newAuditRig(t, dir)
	p := r.page("")
	if p.Stop != OperatorAuditStopTornTail || p.Tail == nil || p.Tail.Offset != sizes[1] {
		t.Fatalf("stop %q tail %+v, want torn-tail at %d", p.Stop, p.Tail, sizes[1])
	}
	parts := strings.Split(p.NextCursor, ".")
	forged := fmt.Sprintf("a1.%d.%s.%s.%s", sizes[1]+int64(wal.FrameHeaderSize)+8, parts[2], parts[3], parts[4])
	q := r.page(afterQuery(forged, 0))
	if q.Stop != OperatorAuditStopDamaged {
		t.Fatalf("forged cursor stop %q (tail %+v), want damaged", q.Stop, q.Tail)
	}
	r.clock.advance(OperatorAuditTornTailAlarmAfter + time.Second)
	p = r.page(afterQuery(p.NextCursor, 0))
	if p.Tail == nil || !p.Tail.Alarm {
		t.Fatalf("after a forged-cursor read the torn-tail alarm was reset: %+v", p.Tail)
	}
}

// TestOperatorAuditSlotReleasedBeforeWrite: after a successful read, every
// slot is free again (the release runs before the body is written and the
// deferred release does not double-free).
func TestOperatorAuditSlotReleasedBeforeWrite(t *testing.T) {
	dir, _ := writeAuditTestTrail(t, 1)
	r := newAuditRig(t, dir)
	for i := 0; i < 3; i++ {
		r.page("")
	}
	if n := len(r.srv.auditSlots); n != 0 {
		t.Fatalf("%d audit slots still held after the reads returned", n)
	}
}
