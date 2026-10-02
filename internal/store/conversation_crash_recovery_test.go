//go:build linux || darwin

// CONV-CRASH: the dedicated crash-injection PROOF that conversation-create AND
// the membership-change record recover to a PREFIX of accepted history.
//
// CLAUDE.md requires durability and recovery code to have crash-injection tests —
// "a test that writes, kills at a chosen point in the write path, and asserts what
// recovery yields" — because "the code looks right" is not evidence. Only a real
// SIGKILL leaves the file in the state a power cut would; a graceful Close proves
// only that the happy path tidies up.
//
// TestConversationCrashRecovery is that proof, in four sub-tests, each a kill at a
// chosen point in the two-phase write path followed by a real recovery:
//
//	prepare-not-committed  A conversation-create killed between its PREPARE fsync
//	                       and its COMMIT. Recovery yields NO half-created
//	                       conversation, and the index the discarded prepare burned
//	                       is never reissued (invariants 5 and 1).
//	commit-then-retry      A conversation-create killed after its COMMIT fsync,
//	                       before Create returned. The conversation is durable
//	                       (invariant 4), and a retry under the SAME idempotency key
//	                       returns the ORIGINAL rather than minting a second
//	                       (CONV-IDEM, durable across restart).
//	membership-atomicity   A membership CHANGE killed at PREPARE vs after COMMIT of
//	                       its convmember record. The JOIN POINT (the record's commit
//	                       index, derived BY LOCATION) and the applied membership are
//	                       ONE durable entry: recovery yields both or neither, never a
//	                       join point without its membership (CONV-JOINPOINT).
//	torn-tail-discarded    A torn conversation record on the tail. Recovery DISCARDS
//	                       it, the bus still starts, the intact record behind it
//	                       survives, and the discard is LOGGED loudly and specifically
//	                       (invariant 6).
//
// The conversation store and the membership record already exist
// (conversationstore.go, conversationcreate.go, conversationmember.go, wal-entry
// kind 4 = "convmember"); this file adds the crash proof and needs no injection
// hook in product code — the store writes through the ConversationDurableLog
// interface, so a test log that kills the process mid-write is enough.
//
// The natural home is internal/store: every conversation-create and
// membership-change code path (ConversationStore.Create / CreateIdempotent /
// ChangeMembership / Apply / applyMemberEntry) lives here, not in internal/hub or
// internal/wal.
package store_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	envCCPoint = "CONV_CRASH_RECOVERY_POINT"
	envCCDir   = "CONV_CRASH_RECOVERY_DIR"

	// The four crash points the child understands.
	ccCreatePrepare = "create-prepare"
	ccCreateCommit  = "create-commit"
	ccMemberPrepare = "member-prepare"
	ccMemberCommit  = "member-commit"

	// ccConvIDFile carries the durable (non-crashed) conversation's id from the
	// child to the parent, so a survival assertion names it by exact id rather than
	// by guessing.
	ccConvIDFile = "cc-conv-id"

	// The idempotency keys and payloads the child uses, shared with the parent so a
	// retry presents the SAME (key, payload) and is a legitimate retry rather than a
	// protocol violation.
	ccCreateKey1 = "cc-create-key-1"
	ccCreateKey2 = "cc-create-key-2"
	ccMemberKey  = "cc-member-key-1"
	ccName1      = "cc-first"
	ccName2      = "cc-second"
	ccMemberName = "cc-member-conv"
)

// The recipient lists the child uses. Package-level vars so child and parent (the
// same compiled binary, re-exec'd) agree byte-for-byte. convRecipient and convBob
// are defined in conversation_test.go / conversationmember_test.go.
var (
	ccRecipients1   = []string{convRecipient}
	ccRecipients2   = []string{convRecipient}
	ccMemberInitial = []string{convRecipient}
	ccMemberNew     = []string{convRecipient, convBob}
)

// ---------------------------------------------------------------------------
// The kill wrapper and the child
// ---------------------------------------------------------------------------

// convKindKill sits between the store and the real *wal.Log and kills the process
// at a chosen point in the write path, on the nth write of a chosen wal.Entry
// kind. Counting by kind matters: a conversation-create is a ConversationRecordKind
// write and a membership change is a ConversationMemberRecordKind write, and a
// membership scenario must let the create's write through and crash only the
// change's. Every other write passes through untouched. It reuses convKillSelf /
// convKillBeforeWrite / convKillAtPrepare from conversation_crash_test.go.
type convKindKill struct {
	l    *wal.Log
	kind string
	nth  int
	at   string
	n    int
}

func (k *convKindKill) Write(e wal.Entry) (wal.Committed, error) {
	if e.Kind != k.kind {
		return k.l.Write(e)
	}
	k.n++
	if k.n != k.nth {
		return k.l.Write(e)
	}
	switch k.at {
	case convKillBeforeWrite:
		convKillSelf()
	case convKillAtPrepare:
		// Begin returns only once the PREPARE record is FSYNCED. The Txn is never
		// resolved and nothing runs after the kill, so recovery sees a complete,
		// durable prepare with no commit — a dangling transaction.
		if _, err := k.l.Begin(e); err != nil {
			return wal.Committed{}, err
		}
		convKillSelf()
	}
	// Full two-phase write: Write returns only once the COMMIT record is fsynced,
	// so the entry is accepted history. The caller is about to not be told.
	c, err := k.l.Write(e)
	if err != nil {
		return wal.Committed{}, err
	}
	convKillSelf()
	return c, nil
}

// Begin forwards to the real log (AUTH-17): Attach now refuses any
// ConversationDurableLog that lacks Begin, unconditionally. convKindKill is
// only ever exercised through CreateIdempotent / Create / ChangeMembership,
// none of which pass a non-nil enrolled, so writeAdmitted's admit==nil branch
// never calls this — it exists solely to satisfy Attach's gate.
func (k *convKindKill) Begin(e wal.Entry) (*wal.Txn, error) { return k.l.Begin(e) }

// TestConversationCrashRecoveryChild is the child half of every crash sub-test.
// Without envCCPoint it skips, so a normal run pays only a skip. It creates one
// durable conversation for real, then crashes a second create OR a membership
// change at the chosen point.
func TestConversationCrashRecoveryChild(t *testing.T) {
	point := os.Getenv(envCCPoint)
	if point == "" {
		t.Skip("not a crash child: " + envCCPoint + " is unset")
	}
	dir := os.Getenv(envCCDir)
	if dir == "" {
		t.Fatalf("child: %s=%q but %s is empty", envCCPoint, point, envCCDir)
	}

	// NO defer Close: a Close that ran would be the graceful shutdown this file
	// exists to rule out.
	st, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: convBusID})
	if err != nil {
		t.Fatalf("child: NewConversationStore: %v", err)
	}
	l, err := wal.Open(wal.LogOptions{Dir: dir, Applier: st})
	if err != nil {
		t.Fatalf("child: wal.Open: %v", err)
	}

	switch point {
	case ccCreatePrepare, ccCreateCommit:
		at := convKillAtPrepare
		if point == ccCreateCommit {
			at = convKillAtCommit
		}
		killer := &convKindKill{l: l, kind: store.ConversationRecordKind, nth: 2, at: at}
		if err := st.Attach(killer); err != nil {
			t.Fatalf("child: Attach: %v", err)
		}
		// The FIRST create must complete for real: it is the prefix recovery must
		// preserve, and the second is the one cut into.
		first, _, err := st.CreateIdempotent(convCreator, ccName1, ccRecipients1, ccCreateKey1)
		if err != nil {
			t.Fatalf("child: first CreateIdempotent must succeed before the second can be crashed: %v", err)
		}
		writeConvID(t, dir, first.ID)
		_, _, err = st.CreateIdempotent(convCreator, ccName2, ccRecipients2, ccCreateKey2)
		t.Fatalf("child: second CreateIdempotent returned %v but the durable log kills this process at %q; THE CRASH WAS NEVER INJECTED and any parent assertion built on it is meaningless", err, point)

	case ccMemberPrepare, ccMemberCommit:
		at := convKillAtPrepare
		if point == ccMemberCommit {
			at = convKillAtCommit
		}
		killer := &convKindKill{l: l, kind: store.ConversationMemberRecordKind, nth: 1, at: at}
		if err := st.Attach(killer); err != nil {
			t.Fatalf("child: Attach: %v", err)
		}
		conv, err := st.Create(convCreator, ccMemberName, ccMemberInitial)
		if err != nil {
			t.Fatalf("child: Create must succeed before the membership change can be crashed: %v", err)
		}
		writeConvID(t, dir, conv.ID)
		// The publisher does nothing: the change event's delivery is exercised by
		// the non-crash tests; this scenario proves the JOIN POINT / membership
		// atomicity, and the publisher runs BEFORE the durable write regardless.
		_, _, err = st.ChangeMembership(convCreator, conv.ID, ccMemberNew, ccMemberKey, func([]string) error { return nil })
		t.Fatalf("child: ChangeMembership returned %v but the durable log kills this process at %q; THE CRASH WAS NEVER INJECTED", err, point)

	default:
		t.Fatalf("child: unknown crash point %q", point)
	}
}

func writeConvID(t *testing.T, dir, id string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, ccConvIDFile), []byte(id), 0o600); err != nil {
		t.Fatalf("child: recording the durable conversation id: %v", err)
	}
}

func readConvID(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, ccConvIDFile))
	if err != nil {
		t.Fatalf("reading the durable conversation id the child recorded: %v", err)
	}
	return string(b)
}

// runCCChild re-execs this test binary at the given crash point and proves the
// child really died on SIGKILL rather than exiting cleanly or failing its own
// assertions — without that proof the parent would be a test of nothing.
func runCCChild(t *testing.T, dir, point string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConversationCrashRecoveryChild$", "-test.v")
	cmd.Env = append(os.Environ(), envCCPoint+"="+point, envCCDir+"="+dir)
	out, err := cmd.CombinedOutput()

	if ctx.Err() != nil {
		t.Fatalf("crash child at %q did not finish in time: %v\nchild output:\n%s", point, ctx.Err(), out)
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("crash child at %q returned err=%v, want an ExitError from SIGKILL.\nIf it exited cleanly the crash was never injected and nothing below is evidence.\nchild output:\n%s", point, err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("crash child at %q did not die of SIGKILL (waitstatus %v).\nchild output:\n%s", point, ee.Sys(), out)
	}
	if strings.Contains(string(out), "--- SKIP") {
		t.Fatalf("crash child at %q SKIPPED; the crash window was never entered.\nchild output:\n%s", point, out)
	}
}

// ---------------------------------------------------------------------------
// TestConversationCrashRecovery — the four cases
// ---------------------------------------------------------------------------

func TestConversationCrashRecovery(t *testing.T) {
	// CASE 1 — kill between PREPARE and COMMIT of a conversation-create. Recovery
	// must NOT present a half-created conversation, and the burned index must never
	// be reissued (invariants 5 and 1).
	t.Run("create killed between prepare and commit is not recovered", func(t *testing.T) {
		dir := t.TempDir()
		runCCChild(t, dir, ccCreatePrepare)
		firstID := readConvID(t, dir)

		st, l, spy := openConvStoreSpy(t, dir)
		defer l.Close()

		if _, ok := st.Get(firstID); !ok {
			t.Fatalf("the first conversation is missing; its create completed before the crash window, so losing it is a record acknowledged then lost (invariant 4)")
		}
		if n := st.Len(); n != 1 {
			t.Fatalf("Len = %d, want 1: the second create reached PREPARE and never COMMIT, so it is not accepted history and must not be served (invariant 5)", n)
		}

		rec := l.Recovered()
		if len(rec.Dangling) == 0 {
			t.Fatalf("recovery reports NO dangling prepare, but the child was killed between the prepare fsync and the commit. Either the crash was not where this test believes, or the discarded prepare left no trace")
		}
		burned := rec.Dangling[len(rec.Dangling)-1]
		if rec.NextIndex <= burned {
			t.Fatalf("Recovered().NextIndex = %d but index %d was burned by the discarded prepare. Invariant 1: on discard the sequence ADVANCES PAST THE HOLE; it never rewinds", rec.NextIndex, burned)
		}

		// Prove it with a real append, not only with the reported number.
		if _, _, err := st.CreateIdempotent(convCreator, "cc-after-recovery", []string{convRecipient}, "cc-after-key"); err != nil {
			t.Fatalf("creating a conversation after recovery: %v", err)
		}
		if got := spy.lastCommitted().PrepareIndex; got <= burned {
			t.Fatalf("the first write after recovery took prepare index %d, but the discarded prepare had already burned %d. A salvage path that reuses a discarded index is a DEFECT, not a licence to narrow invariant 1", got, burned)
		}
	})

	// CASE 2 — kill after COMMIT, before the client ack. The conversation MUST exist
	// on recovery (invariant 4), and a retry under the SAME idempotency key returns
	// the ORIGINAL rather than minting a second (CONV-IDEM, durable across restart).
	t.Run("create killed after commit is recovered and a keyed retry replays the original", func(t *testing.T) {
		dir := t.TempDir()
		runCCChild(t, dir, ccCreateCommit)
		firstID := readConvID(t, dir)

		st, l, _ := openConvStoreSpy(t, dir)
		defer l.Close()

		if _, ok := st.Get(firstID); !ok {
			t.Fatalf("the first conversation is missing (invariant 4)")
		}
		if n := st.Len(); n != 2 {
			t.Fatalf("Len = %d, want 2: the second create's COMMIT was fsynced before the kill, so it is accepted history and recovering fewer than 2 loses a durable record (invariant 4)", n)
		}

		// Retry the crashed create under the SAME key + SAME payload. It must be a
		// replay of the ORIGINAL second conversation — not the first, and not a
		// freshly minted third — proving the applied-key record (which rode in the
		// SAME wal.Entry as the conversation) was recovered on restart.
		rec, replayed, err := st.CreateIdempotent(convCreator, ccName2, ccRecipients2, ccCreateKey2)
		if err != nil {
			t.Fatalf("retry of the crashed create under its idempotency key: %v", err)
		}
		if !replayed {
			t.Fatalf("the retry was not a replay; CONV-IDEM durability across restart is broken — a lost applied-key record would mint a SECOND conversation")
		}
		if rec.ID == firstID {
			t.Fatalf("the retry returned the FIRST conversation (%s), not the crashed create's original", firstID)
		}
		if rec.Name != ccName2 || !sameSet(rec.Recipients, ccRecipients2) {
			t.Fatalf("the replayed conversation is name=%q recipients=%v, want name=%q recipients=%v", rec.Name, rec.Recipients, ccName2, ccRecipients2)
		}
		if n := st.Len(); n != 2 {
			t.Fatalf("Len = %d after the keyed retry, want 2: a retry under a recovered key must mint nothing", n)
		}
	})

	// CASE 3 — the membership change and its JOIN POINT are ONE durable entry.
	// Killed at PREPARE: recovery yields the OLD membership and no join point.
	// Killed after COMMIT: recovery yields the NEW membership and the join point,
	// and its applied key (same entry) replays without re-delivering (CONV-JOINPOINT).
	t.Run("membership change and join point recover atomically", func(t *testing.T) {
		t.Run("killed after commit: new membership and join point both present", func(t *testing.T) {
			dir := t.TempDir()
			runCCChild(t, dir, ccMemberCommit)
			convID := readConvID(t, dir)

			st, l, _ := openConvStoreSpy(t, dir)
			defer l.Close()

			got, ok := st.Get(convID)
			if !ok {
				t.Fatalf("the conversation is missing after recovery")
			}
			if !sameSet(got.Recipients, ccMemberNew) {
				t.Fatalf("post-recovery recipients = %v, want the NEW set %v: the membership change's COMMIT was fsynced before the kill, so it is accepted history (invariant 4)", got.Recipients, ccMemberNew)
			}

			// The join point IS the convmember record's commit index, durable BY
			// LOCATION. Its frames are present: create prepare/commit + convmember
			// prepare/commit = four records.
			recs, _, err := wal.ScanAll(filepath.Join(dir, wal.WALFileName), wal.KindWAL)
			if err != nil {
				t.Fatalf("scanning the recovered log: %v", err)
			}
			if len(recs) != 4 {
				t.Fatalf("the log holds %d records, want 4 (create prepare/commit + convmember prepare/commit): the join-point record must be durable", len(recs))
			}

			// The change's applied key rode in the SAME entry as the membership
			// record and its join point, so a retry under the same key replays and
			// re-delivers NOTHING. That is the atomicity: recovering the key proves
			// the whole entry — membership AND join point — is durable.
			var pub recordUnion
			_, replayed, err := st.ChangeMembership(convCreator, convID, ccMemberNew, ccMemberKey, pub.publish)
			if err != nil {
				t.Fatalf("retry of the committed membership change: %v", err)
			}
			if !replayed {
				t.Fatalf("the retry was not a replay; the committed change's applied key (same entry as the membership record and its join point) was not recovered")
			}
			if pub.calls != 0 {
				t.Fatalf("the retry re-published the change event %d times, want 0: a durable change must not deliver twice", pub.calls)
			}
		})

		t.Run("killed at prepare: neither membership nor join point applied", func(t *testing.T) {
			dir := t.TempDir()
			runCCChild(t, dir, ccMemberPrepare)
			convID := readConvID(t, dir)

			st, l, _ := openConvStoreSpy(t, dir)
			defer l.Close()

			got, ok := st.Get(convID)
			if !ok {
				t.Fatalf("the conversation is missing after recovery")
			}
			if !sameSet(got.Recipients, ccMemberInitial) {
				t.Fatalf("post-recovery recipients = %v, want the OLD set %v: a change that reached PREPARE and never COMMIT is not accepted history — there is no join point without its membership (invariant 5)", got.Recipients, ccMemberInitial)
			}

			rec := l.Recovered()
			if len(rec.Dangling) == 0 {
				t.Fatalf("recovery reports no dangling prepare, but the convmember prepare was fsynced before the kill")
			}
			burned := rec.Dangling[len(rec.Dangling)-1]
			if rec.NextIndex <= burned {
				t.Fatalf("Recovered().NextIndex = %d but index %d was burned by the discarded convmember prepare (invariant 1)", rec.NextIndex, burned)
			}

			recs, _, err := wal.ScanAll(filepath.Join(dir, wal.WALFileName), wal.KindWAL)
			if err != nil {
				t.Fatalf("scanning the recovered log: %v", err)
			}
			if len(recs) != 3 {
				t.Fatalf("the log holds %d records, want 3 (create prepare/commit + convmember prepare, NO commit): a join point must not exist without its membership", len(recs))
			}

			// The change's applied key never committed, so a retry is a FRESH change
			// (OutcomeNew): it re-publishes and applies. This proves the pre-crash
			// change was NOT durable — the opposite of the committed arm above.
			var pub recordUnion
			_, replayed, err := st.ChangeMembership(convCreator, convID, ccMemberNew, ccMemberKey, pub.publish)
			if err != nil {
				t.Fatalf("retry of the un-committed membership change: %v", err)
			}
			if replayed {
				t.Fatalf("the retry was a replay, but the change's COMMIT was never written; its applied key must not have been recovered")
			}
			if pub.calls != 1 {
				t.Fatalf("a fresh change published %d times, want exactly 1", pub.calls)
			}
			after, _ := st.Get(convID)
			if !sameSet(after.Recipients, ccMemberNew) {
				t.Fatalf("after the fresh change recipients = %v, want the NEW set %v", after.Recipients, ccMemberNew)
			}
		})
	})

	// CASE 4 — a torn conversation record on the tail. Recovery DISCARDS it, the bus
	// still starts, the intact record behind it survives, and the discard is LOGGED
	// loudly and specifically (invariant 6). No SIGKILL is needed: a graceful write
	// then a deliberate tail truncation reproduces exactly the bytes a torn commit
	// leaves, and the assertion is about RECOVERY, not about how the tear happened.
	t.Run("a torn conversation record on the tail is discarded and logged", func(t *testing.T) {
		dir := t.TempDir()

		st, l, _ := openConvStore(t, dir)
		keep, err := st.Create(convCreator, "cc-keep-me", []string{convRecipient})
		if err != nil {
			t.Fatalf("Create keep-me: %v", err)
		}
		if _, err := st.Create(convCreator, "cc-torn-me", []string{convRecipient}); err != nil {
			t.Fatalf("Create torn-me: %v", err)
		}
		if err := l.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		path := filepath.Join(dir, wal.WALFileName)
		recs, _, err := wal.ScanAll(path, wal.KindWAL)
		if err != nil {
			t.Fatalf("scanning the pristine log: %v", err)
		}
		if len(recs) != 4 {
			t.Fatalf("the fixture holds %d records, want 4 (two conversations, each prepare/commit)", len(recs))
		}
		// Tear the LAST frame — the second conversation's COMMIT — inside its
		// payload, the shape a machine death mid-commit leaves.
		last := recs[len(recs)-1]
		if len(last.Payload) < 2 {
			t.Fatalf("the last commit payload is %d bytes, too short to tear inside", len(last.Payload))
		}
		cut := last.Offset + wal.FrameHeaderSize + int64(len(last.Payload))/2
		originCrashTruncate(t, path, cut)

		// The tail really is torn. Without this the rest would pass just as happily
		// against a healthy file and would prove nothing.
		if _, err := wal.Replay(path, nil); !errors.Is(err, wal.ErrCorrupt) {
			t.Fatalf("Replay of the truncated log = %v, want ErrCorrupt: the fixture is not actually torn", err)
		}

		st2, l2, cap := openConvStore(t, dir)
		defer l2.Close()

		if _, ok := st2.Get(keep.ID); !ok {
			t.Fatalf("the intact conversation was lost to a torn tail behind it: damage must not cascade (invariant 4)")
		}
		if n := st2.Len(); n != 1 {
			t.Fatalf("Len = %d, want 1: the torn second conversation must be discarded and the first kept", n)
		}

		rec := l2.Recovered()
		if !rec.Repaired.Truncated {
			t.Fatalf("Recovered().Repaired.Truncated = false; a torn tail must be repaired into a running server (invariant 6)")
		}
		if rec.Repaired.Removed <= 0 {
			t.Fatalf("Recovered().Repaired.Removed = %d, want > 0: the torn commit frame was removed", rec.Repaired.Removed)
		}

		out := cap.String()
		if !strings.Contains(out, "wal discarded a damaged record") {
			t.Fatalf("the discard was not logged loudly and specifically (invariant 6): no \"wal discarded a damaged record\" line.\noperator log:\n%s", out)
		}
		if !strings.Contains(out, "wal truncated damage at the end of the log") {
			t.Fatalf("the tail truncation was not logged (invariant 6).\noperator log:\n%s", out)
		}
	})
}
