package invite_test

// INVMINT-3 crash injection: a REAL SIGKILL the instant an online mint's
// record is fsynced, before MintOnline returns and before any HTTP response
// could be written. The operator never received the secret, so its client
// retries with the same idempotency key. What must hold after recovery:
//
//	(a) the mint record, with its attribution and both digests, is on disk;
//	(b) a FRESH store rebuilt from the log answers the retry with the ORIGINAL
//	    invite, Replayed and with no secret, and writes nothing (no second
//	    invite for one request across a crash -- invariant 10);
//	(c) the same key with a different payload is ErrKeyReuse across the crash.
//
// The pattern is crash_test.go's: an env-selected child, a wrapper around the
// REAL *wal.Log that kills the process after the commit fsync, and a parent
// that asserts the child died on SIGKILL.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/invite"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	envMintOnlineCrashDir = "INVITE_MINTONLINE_CRASH_DIR"
	mintOnlineCrashKey    = "k-mint-online-crash"
	mintOnlineCrashLabel  = "minted then killed"
	mintOnlineCrashTTL    = int64(3600)
)

// TestInviteMintOnlineCrashChild is the child. It is named OUTSIDE the
// TestInviteMintRoute prefix on purpose: in a normal run it skips, and a skip
// matched by the task's proof pattern would be counted against it.
func TestInviteMintOnlineCrashChild(t *testing.T) {
	dir := os.Getenv(envMintOnlineCrashDir)
	if dir == "" {
		t.Skip("not a crash child: " + envMintOnlineCrashDir + " is unset")
	}
	lg, err := wal.Open(wal.LogOptions{Dir: dir})
	if err != nil {
		t.Fatalf("child: wal.Open(%s): %v", dir, err)
	}
	st, err := invite.NewStore(invite.StoreOptions{BusID: testBusID, Durable: &killAfterMintCommit{l: lg}})
	if err != nil {
		t.Fatalf("child: invite.NewStore: %v", err)
	}
	m, err := st.MintOnline(onlineReq(mintOpA, mintOnlineCrashKey, mintOnlineCrashLabel, mintOnlineCrashTTL), 0)
	t.Fatalf("child: MintOnline returned (%s, %v) but the durable log kills this process the instant the commit is fsynced; the crash was never injected", m.ID, err)
}

// killAfterMintCommit runs the REAL two-phase write and then SIGKILLs the
// process, so MintOnline never folds the record in and never returns.
type killAfterMintCommit struct{ l *wal.Log }

func (k *killAfterMintCommit) Write(e wal.Entry) (wal.Committed, error) {
	rec, err := invite.DecodeRecord(e.Body)
	if err != nil {
		return wal.Committed{}, fmt.Errorf("child: the mint entry does not decode: %v", err)
	}
	if rec.State != invite.StateOpen || rec.MintedBy == "" {
		return wal.Committed{}, fmt.Errorf("child: the entry is a %s record with minted_by %q; this crash point exists to prove an ONLINE mint record is durable", rec.State, rec.MintedBy)
	}
	c, err := k.l.Write(e)
	if err != nil {
		return wal.Committed{}, err
	}
	killSelf()
	return c, nil
}

func runMintOnlineCrashChild(t *testing.T, dir string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestInviteMintOnlineCrashChild$", "-test.v")
	cmd.Env = append(os.Environ(), envMintOnlineCrashDir+"="+dir)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("crash child did not finish in time: %v\n--- child output ---\n%s", ctx.Err(), out.String())
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("crash child: Run returned %v, want an *exec.ExitError from a signalled death\n--- child output ---\n%s", err, out.String())
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("crash child did not die on SIGKILL (status %v); the crash was never injected\n--- child output ---\n%s", ee.Sys(), out.String())
	}
}

func TestInviteMintRouteKeyedMintSurvivesKill(t *testing.T) {
	dir := t.TempDir()
	runMintOnlineCrashChild(t, dir)

	// (a) the record is on stable storage, complete.
	committed := replayCommitted(t, dir)
	if len(committed) != 1 {
		t.Fatalf("the crashed log holds %d committed entries, want exactly 1 (the online mint)", len(committed))
	}
	rec := inviteRecordsIn(t, committed)[0]
	if rec.State != invite.StateOpen || rec.MintedBy != mintOpA ||
		rec.MintKey != invite.MintKeyDigest(mintOpA, mintOnlineCrashKey) ||
		rec.MintPayload != invite.MintPayloadDigest(mintOnlineCrashLabel, mintOnlineCrashTTL) {
		t.Fatalf("the durable mint record is %+v; want an open record carrying minted_by and both digests", rec)
	}

	// (b) recovery answers the retry with the ORIGINAL invite.
	st, lg := openStore(t, dir, nil)
	defer func() { _ = lg.Close() }()
	again, err := st.MintOnline(onlineReq(mintOpA, mintOnlineCrashKey, mintOnlineCrashLabel, mintOnlineCrashTTL), 0)
	if err != nil {
		t.Fatalf("the retry after the crash: %v, want the original invite", err)
	}
	if !again.Replayed || again.ID != rec.ID || again.Secret != "" || !again.ExpiresAt.Equal(rec.ExpiresAt) {
		t.Fatalf("the retry after the crash = (%s replayed=%v secret set=%v expires %s), want the original %s replayed with no secret, expiring %s",
			again.ID, again.Replayed, again.Secret != "", again.ExpiresAt, rec.ID, rec.ExpiresAt)
	}

	// (c) key reuse with a different payload, across the crash.
	if _, err := st.MintOnline(onlineReq(mintOpA, mintOnlineCrashKey, "a different label", mintOnlineCrashTTL), 0); !errors.Is(err, invite.ErrKeyReuse) {
		t.Fatalf("key reuse after the crash: err = %v, want ErrKeyReuse", err)
	}
	if n := len(replayCommitted(t, dir)); n != 1 {
		t.Fatalf("after the retry and the refused reuse the log holds %d entries, want still 1: a second invite was minted for one request", n)
	}
}
