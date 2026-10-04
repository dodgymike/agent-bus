package invite_test

// INVMINT-5 crash injection: a REAL SIGKILL the instant an ONLINE revocation's
// record is fsynced, before RevokeOnline returns and before any HTTP response
// could be written. Reliability-reviewer finding F2 flagged that the online
// revoke route had no crash-injection coverage at all, unlike the online mint
// route (mintonline_crash_test.go) and redemption (crash_test.go).
//
// The fixture carries TWO invites into the crash: one minted OFFLINE (no
// attribution at all) as a bystander that the crash must leave untouched, and
// one minted ONLINE (carries minted_by) that the child revokes. Revoking the
// online-minted one is the harder case for the "no revoked_by key" assertion
// below: that invite DOES have an operator identity on it, so a durable
// revocation record that leaked a revoker would show up here first.
//
// What must hold after recovery:
//
//	(a) the revocation record, with its reason and revoked_at, is on disk;
//	(b) a FRESH store rebuilt from the log reports the invite revoked with the
//	    original reason;
//	(c) a RevokeOnline retry with a DIFFERENT reason returns alreadyRevoked and
//	    the ORIGINAL reason/time, and writes nothing (invariant 10);
//	(d) Begin and Redeem with the invite's original secret are both refused
//	    with ErrRevoked;
//	(e) the durable revocation entry's body contains no "revoked_by" key — that
//	    field does not exist, deliberately (DECISIONS.md 2026-10-04, INVMINT-5),
//	    so an older binary that cannot decode it does not discard the
//	    revocation and re-open a revoked invite on rollback;
//	(f) the bystander invite minted offline is still open: the crash and the
//	    recovery touched only the invite that was actually revoked.
//
// The pattern is crash_test.go's and mintonline_crash_test.go's: an
// env-selected child, a wrapper around the REAL *wal.Log that kills the
// process after the commit fsync, and a parent that asserts the child died on
// SIGKILL via syscall.WaitStatus.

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
	envRevokeOnlineCrashDir = "INVITE_REVOKEONLINE_CRASH_DIR"
	envRevokeOnlineCrashID  = "INVITE_REVOKEONLINE_CRASH_ID"

	revokeOnlineCrashKey    = "k-revoke-online-crash"
	revokeOnlineCrashLabel  = "minted online then revoked then killed"
	revokeOnlineCrashTTL    = int64(3600)
	revokeOnlineCrashReason = "leaked"
)

// TestInviteRevokeOnlineCrashChild is the child. It is named OUTSIDE the
// TestInviteAdminRevokeAndList prefix on purpose: in a normal run it skips,
// and a skip matched by the task's proof pattern would be counted against it.
func TestInviteRevokeOnlineCrashChild(t *testing.T) {
	dir := os.Getenv(envRevokeOnlineCrashDir)
	if dir == "" {
		t.Skip("not a crash child: " + envRevokeOnlineCrashDir + " is unset")
	}
	id := os.Getenv(envRevokeOnlineCrashID)
	if id == "" {
		t.Fatalf("child: %s is set but %s is empty", envRevokeOnlineCrashDir, envRevokeOnlineCrashID)
	}

	// NO deferred Close and NO t.Cleanup on the log: a Close that ran would be
	// exactly the graceful shutdown this test exists to rule out.
	lg, err := wal.Open(wal.LogOptions{Dir: dir})
	if err != nil {
		t.Fatalf("child: wal.Open(%s): %v", dir, err)
	}

	// The store writes through the killer and is rebuilt by a read-only replay
	// of the log's own path, so the two mints the parent committed are visible
	// before the crash point and nothing at all runs between the revocation's
	// commit fsync and the SIGKILL.
	st, err := invite.NewStore(invite.StoreOptions{BusID: testBusID, Durable: &killAfterRevokeOnlineCommit{l: lg}})
	if err != nil {
		t.Fatalf("child: invite.NewStore: %v", err)
	}
	if _, err := wal.Replay(lg.Path(), st.Apply); err != nil {
		t.Fatalf("child: replaying %s: %v", lg.Path(), err)
	}
	rec, ok := st.Lookup(id)
	if !ok {
		t.Fatalf("child: invite %s was not recovered from the log the parent wrote; there is nothing to revoke", id)
	}
	if rec.State != invite.StateOpen {
		t.Fatalf("child: invite %s recovered as %s, want open", id, rec.State)
	}

	got, already, err := st.RevokeOnline(id, revokeOnlineCrashReason)
	t.Fatalf("child: RevokeOnline returned (%+v, %v, %v) but the durable log kills this process the instant the commit is fsynced; the crash was never injected", got, already, err)
}

// killAfterRevokeOnlineCommit runs the REAL two-phase write and then SIGKILLs
// the process, so RevokeOnline never folds the revocation in and never
// returns.
type killAfterRevokeOnlineCommit struct{ l *wal.Log }

func (k *killAfterRevokeOnlineCommit) Write(e wal.Entry) (wal.Committed, error) {
	if e.Kind != invite.RecordKind {
		return wal.Committed{}, fmt.Errorf("child: the invite store handed the durable log an entry of kind %q, want %q", e.Kind, invite.RecordKind)
	}
	rec, err := invite.DecodeRecord(e.Body)
	if err != nil {
		return wal.Committed{}, fmt.Errorf("child: the entry does not decode as an invite record: %v", err)
	}
	if rec.State != invite.StateRevoked {
		return wal.Committed{}, fmt.Errorf("child: the entry carries a %s record; this crash point exists to prove an ONLINE REVOCATION record is durable", rec.State)
	}
	c, err := k.l.Write(e)
	if err != nil {
		return wal.Committed{}, err
	}
	killSelf()
	return c, nil
}

// runRevokeOnlineCrashChild re-execs this test binary as the crash child and
// asserts it really DIED ON SIGKILL rather than failing its own assertions —
// without that check a broken child would silently turn the parent into a test
// of a directory nothing new was ever written to.
func runRevokeOnlineCrashChild(t *testing.T, dir, id string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, self, "-test.run=^TestInviteRevokeOnlineCrashChild$", "-test.v")
	cmd.Env = append(os.Environ(),
		envRevokeOnlineCrashDir+"="+dir,
		envRevokeOnlineCrashID+"="+id,
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("crash child did not finish in time: %v\n--- child output ---\n%s", ctx.Err(), out.String())
	}
	// A child that failed its OWN assertions also exits non-zero, so
	// "err != nil" is not the assertion. The wait status is.
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("crash child: Run returned %v, want an *exec.ExitError from a signalled death\n--- child output ---\n%s", err, out.String())
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("crash child did not die on SIGKILL (status %v); the crash was never injected\n--- child output ---\n%s", ee.Sys(), out.String())
	}
}

// ---------------------------------------------------------------------------
// PINNED: the crash
// ---------------------------------------------------------------------------

// TestInviteAdminRevokeAndListRevokeSurvivesKill injects a real SIGKILL the
// instant an online revocation's commit record is fsynced, and proves the
// claims in the file comment above.
func TestInviteAdminRevokeAndListRevokeSurvivesKill(t *testing.T) {
	dir := t.TempDir()

	// --- Phase 1, in THIS process: mint both fixtures -----------------------
	//
	// The parent mints so that it holds the online invite's plaintext secret:
	// Mint/MintOnline return it exactly once and nothing stores it.
	st, lg := openStore(t, dir, nil)
	offline := mustMint(t, st, invite.MintRequest{Label: "bystander, never revoked", TTL: time.Hour})
	online, err := st.MintOnline(onlineReq(mintOpA, revokeOnlineCrashKey, revokeOnlineCrashLabel, revokeOnlineCrashTTL), 0)
	if err != nil {
		t.Fatalf("MintOnline: %v", err)
	}
	if err := lg.Close(); err != nil {
		t.Fatalf("closing the log before handing the directory to the child: %v", err)
	}

	// --- Phase 2: the child revokes the online invite and is SIGKILLed at the
	// commit fsync ------------------------------------------------------------
	runRevokeOnlineCrashChild(t, dir, online.ID)

	// --- (a) THE REVOCATION RECORD IS ON STABLE STORAGE ----------------------
	committed := replayCommitted(t, dir)
	if len(committed) != 3 {
		t.Fatalf("the crashed log holds %d committed entries, want exactly 3 (the two mints and the revocation): the child died before its revocation was durable, so there is no post-commit crash to recover from", len(committed))
	}
	recs := inviteRecordsIn(t, committed)
	if recs[0].State != invite.StateOpen || recs[0].ID != offline.ID {
		t.Fatalf("the first committed entry is %s for %s, want the parent's open offline mint of %s", recs[0].State, recs[0].ID, offline.ID)
	}
	if recs[1].State != invite.StateOpen || recs[1].ID != online.ID {
		t.Fatalf("the second committed entry is %s for %s, want the parent's open online mint of %s", recs[1].State, recs[1].ID, online.ID)
	}
	revokedEntry := recs[2]
	if revokedEntry.ID != online.ID {
		t.Fatalf("the revocation entry names invite %s, want %s", revokedEntry.ID, online.ID)
	}
	if revokedEntry.State != invite.StateRevoked {
		t.Fatalf("the third committed entry is %s, want revoked: the record that reached stable storage is not a revocation record", revokedEntry.State)
	}
	if revokedEntry.RevokedReason != revokeOnlineCrashReason {
		t.Fatalf("the durable revocation reason is %q, want %q", revokedEntry.RevokedReason, revokeOnlineCrashReason)
	}
	if revokedEntry.RevokedAt.IsZero() {
		t.Fatalf("the durable revocation record has no revoked_at")
	}

	// (e) the durable revocation entry carries no revoked_by key, even though
	// the invite it revokes DOES have an operator identity (minted_by).
	if body := committed[2].Entry.Body; bytes.Contains(body, []byte("revoked_by")) {
		t.Fatalf("the durable revocation entry contains a revoked_by key: %s", body)
	}

	// --- RECOVERY: a FRESH store, rebuilt only from the crashed log ---------
	st2, lg2 := openStore(t, dir, nil)
	defer func() { _ = lg2.Close() }()

	if got := lg2.Recovered().Applied; got != 3 {
		t.Fatalf("recovery applied %d committed entries, want 3", got)
	}

	// --- (b) RECOVERY REPORTS THE INVITE REVOKED, WITH THE ORIGINAL REASON --
	recovered := mustLookup(t, st2, online.ID, "after recovering from the crash")
	if recovered.State != invite.StateRevoked {
		t.Fatalf("after recovering from a SIGKILL the invite is %s, want revoked: the crash FORGOT the revocation, and a leaked credential is usable again", recovered.State)
	}
	if recovered.RevokedReason != revokeOnlineCrashReason || !recovered.RevokedAt.Equal(revokedEntry.RevokedAt) {
		t.Fatalf("the recovered invite carries reason %q at %s, want %q at %s", recovered.RevokedReason, recovered.RevokedAt, revokeOnlineCrashReason, revokedEntry.RevokedAt)
	}

	// --- (c) A RETRY WITH A DIFFERENT REASON IS alreadyRevoked, UNCHANGED ---
	again, already, err := st2.RevokeOnline(online.ID, "a different reason the retry must not record")
	if err != nil {
		t.Fatalf("RevokeOnline retry after the crash: err = %v, want nil", err)
	}
	if !already {
		t.Fatalf("RevokeOnline retry after the crash: alreadyRevoked = false, want true")
	}
	if again.RevokedReason != revokeOnlineCrashReason || !again.RevokedAt.Equal(recovered.RevokedAt) {
		t.Fatalf("the retry returned reason %q at %s, want the ORIGINAL %q at %s",
			again.RevokedReason, again.RevokedAt, revokeOnlineCrashReason, recovered.RevokedAt)
	}
	if n := len(replayCommitted(t, dir)); n != 3 {
		t.Fatalf("after the retry the log holds %d committed entries, want still 3: the retry with a different reason wrote a SECOND revocation", n)
	}

	// --- (d) THE ORIGINAL SECRET IS REFUSED, BOTH PATHS ----------------------
	if _, err := st2.Begin(invite.RedeemRequest{
		InviteID:    online.ID,
		Secret:      online.Secret,
		Key:         "k-after-revoke-begin",
		Fingerprint: fingerprintOf("a fresh enrolment payload"),
	}); !errors.Is(err, invite.ErrRevoked) {
		t.Fatalf("Begin against the revoked invite with the original secret, after the crash: err = %v, want ErrRevoked", err)
	}
	if _, err := st2.Redeem(invite.RedeemRequest{
		InviteID:    online.ID,
		Secret:      online.Secret,
		Key:         "k-after-revoke-redeem",
		Fingerprint: fingerprintOf("a fresh enrolment payload"),
	}, standardResult()); !errors.Is(err, invite.ErrRevoked) {
		t.Fatalf("Redeem against the revoked invite with the original secret, after the crash: err = %v, want ErrRevoked", err)
	}

	// --- (f) THE BYSTANDER INVITE IS UNTOUCHED --------------------------------
	if got := mustLookup(t, st2, offline.ID, "after the crash"); got.State != invite.StateOpen {
		t.Fatalf("the bystander invite minted offline is %s after the crash, want still open: the revocation touched the wrong record", got.State)
	}
}
