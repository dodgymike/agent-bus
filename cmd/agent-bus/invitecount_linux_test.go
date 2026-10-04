//go:build linux

package main

// The REAL-WAL-FAILURE half of INVMINT-6's partial-failure contract.
//
// TestInviteMintCountFaults injects its failure ABOVE the WAL, so the WAL
// writer is never poisoned and Close succeeds. A real write or fsync failure
// takes a different path: wal.Writer latches a poison, and Log.Close then
// returns that same poison. Before this test existed that path reported
// NOTHING (exit 1) and orphaned every invite already fsynced — found by
// reliability review, 2026-10-04. This test makes the WAL itself fail, with a
// real EFBIG from RLIMIT_FSIZE, on invite 3 of 5.
//
// The rlimit is per PROCESS, so it is lowered only around the one failing
// write and restored immediately. The test is not parallel, and Go runs no
// parallel test until every sequential top-level test has returned.

import (
	"os/signal"
	"strings"
	"syscall"
	"testing"

	"github.com/dodgymike/agent-bus/internal/invite"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// fsizeFaultLog lowers RLIMIT_FSIZE to 1 byte for the failAt-th write, so the
// WAL's own append fails with EFBIG and the writer poisons itself.
type fsizeFaultLog struct {
	t      *testing.T
	inner  invite.DurableLog
	failAt int
	n      int
}

func (f *fsizeFaultLog) Write(e wal.Entry) (wal.Committed, error) {
	f.n++
	if f.n != f.failAt {
		return f.inner.Write(e)
	}
	var orig syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_FSIZE, &orig); err != nil {
		f.t.Fatalf("getrlimit: %v", err)
	}
	low := orig
	low.Cur = 1
	if err := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &low); err != nil {
		f.t.Fatalf("setrlimit: %v", err)
	}
	c, err := f.inner.Write(e)
	if rerr := syscall.Setrlimit(syscall.RLIMIT_FSIZE, &orig); rerr != nil {
		f.t.Fatalf("restoring RLIMIT_FSIZE: %v", rerr)
	}
	return c, err
}

func TestInviteMintCountRealWALFault(t *testing.T) {
	// Without this, exceeding RLIMIT_FSIZE delivers SIGXFSZ and kills the
	// test binary instead of returning EFBIG.
	signal.Ignore(syscall.SIGXFSZ)
	defer signal.Reset(syscall.SIGXFSZ)

	dir, busID, _ := initDataDir(t)
	inviteMintDurableWrap = func(d invite.DurableLog) invite.DurableLog {
		return &fsizeFaultLog{t: t, inner: d, failAt: 3}
	}
	t.Cleanup(func() { inviteMintDurableWrap = nil })

	code, stdout, stderr := runMint(t, "-data-dir", dir, "-bus-address", "https://127.0.0.1:8443", "-count", "5", "-json")
	if code != exitInvitePartial {
		t.Fatalf("exit = %d, want %d (partial): a real WAL failure on invite 3 must still report invites 1 and 2\nstdout: %s\nstderr: %s",
			code, exitInvitePartial, stdout, stderr)
	}
	lines := countJSONLines(t, stdout)
	if len(lines) != 3 {
		t.Fatalf("got %d lines, want 2 invites + 1 failure object:\n%s", len(lines), stdout)
	}
	blobs := []inviteBlob{decodeBlobLine(t, lines[0]), decodeBlobLine(t, lines[1])}
	last := lines[2]
	if last["exit_code"] != float64(exitInvitePartial) || last["requested"] != float64(5) || last["minted"] != float64(2) {
		t.Errorf("failure object must carry exit_code=%d requested=5 minted=2: %v", exitInvitePartial, last)
	}
	// WHY it failed, not just that it did: the cause must be the WAL's own
	// latched failure, or this test has stopped exercising the poison path.
	if msg, _ := last["error"].(string); !strings.Contains(msg, "poisoned") {
		t.Errorf("the failure is not the WAL writer's poison, so this test no longer covers the real-I/O path: %v", last["error"])
	}
	assertReportedAreDurableAndRedeemable(t, dir, busID, blobs)
	if got := walInviteIDs(t, dir); len(got) != 2 {
		t.Errorf("log holds %d invites after replay, want exactly the 2 reported: %v", len(got), got)
	}
}
