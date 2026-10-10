package auth_test

// ADMIN-11: Service.RemoveAgent, an operator removing ANOTHER agent from the
// roster. Every test here is named TestOperatorRemoveAgent* (the task's proof
// pattern).
//
// Invariants exercised: 1 (the removed id is never reissued; the slot is
// freed, the suffix floor is not), 2 (only a fully-qualified id is accepted),
// 3 (the removed agent's sessions stop authenticating at once and it cannot
// handshake), 4/5 (a removal that returned is on disk; a crash between prepare
// and commit recovers to "enrolled", never torn), 6 (the removal is an
// appended tombstone), 10 (same key + same body replays; same key + different
// body is refused; nothing disconnects).

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	removeOpA = "op:" + testBusID + ".alice-aaaaaaaaaaaaaaaa"
	removeOpB = "op:" + testBusID + ".bob-bbbbbbbbbbbbbbbb"

	envRemoveCrashPoint = "AUTH_REMOVE_CRASH_POINT"
	envRemoveCrashDir   = "AUTH_REMOVE_CRASH_DIR"

	// removeCrashAfterPrepare: worker-1 is enrolled durably, then the
	// removal's tombstone PREPARE is fsynced and the process dies before the
	// commit. The removal was never acknowledged.
	removeCrashAfterPrepare = "after-prepare"

	// removeCrashAfterReturn: Service.RemoveAgent RETURNED (prepare fsync,
	// commit fsync, Apply, session sweep), then death with no Close.
	removeCrashAfterReturn = "after-return"
)

// removeTime is the instant the crash child stamps its removal with.
var removeTime = time.Date(2026, time.October, 10, 9, 0, 0, 0, time.UTC)

func removeReq(op, agentID, reason, key string) auth.RemoveAgentRequest {
	return auth.RemoveAgentRequest{OperatorID: op, AgentID: agentID, Reason: reason, IdempotencyKey: key}
}

func removeCrashAgent(t *testing.T) auth.RosterEntry {
	t.Helper()
	return auth.RosterEntry{
		AgentID:       mustAgentID(t, "worker", 1),
		Name:          "worker",
		AuthPublicKey: fixedKey(0x5a),
		Epoch:         removeTime.Add(-time.Hour),
		EnrolledAt:    removeTime.Add(-time.Hour),
	}
}

// TestRemoveAgentCrashChild is the child half of the crash test. In a
// normal run it SKIPS at once.
func TestRemoveAgentCrashChild(t *testing.T) {
	point := os.Getenv(envRemoveCrashPoint)
	if point == "" {
		t.Skip("not a remove crash child: " + envRemoveCrashPoint + " is unset")
	}
	dir := os.Getenv(envRemoveCrashDir)
	if dir == "" {
		t.Fatalf("child: %s is empty", envRemoveCrashDir)
	}
	r, l := openRoster(t, dir)
	if err := r.Put(removeCrashAgent(t)); err != nil {
		t.Fatalf("child: Put worker-1: %v", err)
	}
	id := mustAgentID(t, "worker", 1)

	switch point {
	case removeCrashAfterPrepare:
		tomb := removeCrashAgent(t)
		at := removeTime
		tomb.LeftAt = &at
		body, err := auth.Encode(tomb)
		if err != nil {
			t.Fatalf("child: Encode tombstone: %v", err)
		}
		if _, err := l.Begin(wal.Entry{Kind: auth.RecordKind, Body: body}); err != nil {
			t.Fatalf("child: Begin tombstone: %v", err)
		}
		// The prepare is fsynced; the commit never happens.
		authSuicide()
	case removeCrashAfterReturn:
		svc, _ := newService(t, auth.Options{Roster: r, Now: func() time.Time { return removeTime }})
		res, err := svc.RemoveAgent(removeReq(removeOpA, id, "crash test", "k-crash"))
		if err != nil {
			t.Fatalf("child: RemoveAgent: %v", err)
		}
		if res.AlreadyRemoved || res.Replayed {
			t.Fatalf("child: RemoveAgent = %+v, want a fresh removal", res)
		}
		// No Close, no Sync, no defer: the next statement is the kill.
		authSuicide()
	default:
		t.Fatalf("child: unknown crash point %q", point)
	}
	t.Fatalf("child: still running after SIGKILL")
}

func runRemoveCrashChild(t *testing.T, point, dir string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	cmd := exec.Command(self, "-test.run=^TestRemoveAgentCrashChild$", "-test.v")
	cmd.Env = append(os.Environ(), envRemoveCrashPoint+"="+point, envRemoveCrashDir+"="+dir)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("remove crash child (%s): Run returned %v, want a signalled death\n%s", point, err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("remove crash child (%s) did not die on SIGKILL (%v); the crash was never injected\n%s", point, ee, out)
	}
}

// TestOperatorRemoveAgentCrashRecovery: a removal killed between PREPARE and
// COMMIT recovers to "enrolled" (it was never acknowledged); a removal killed
// after RemoveAgent returned recovers to "removed", with its departure
// instant, and a retry after the restart answers AlreadyRemoved rather than
// writing again. Neither recovers to a torn state, and neither reissues the id.
func TestOperatorRemoveAgentCrashRecovery(t *testing.T) {
	id := mustAgentID(t, "worker", 1)

	t.Run("killed after prepare, before commit: still enrolled", func(t *testing.T) {
		dir := t.TempDir()
		runRemoveCrashChild(t, removeCrashAfterPrepare, dir)

		r, l := openRoster(t, dir)
		got, ok := r.Get(id)
		if !ok {
			t.Fatalf("%s is absent after a crash BEFORE the removal's commit; an unacknowledged removal must not take effect (invariants 4, 5)", id)
		}
		if got.LeftAt != nil || got.Name != "worker" || !got.AuthPublicKey.Equal(fixedKey(0x5a)) {
			t.Fatalf("recovered entry = %+v, want the intact enrolment (no torn record)", got)
		}
		if _, gone := r.DepartedAt(id); gone {
			t.Fatal("DepartedAt reports a departure whose tombstone never committed")
		}

		// The operator's retry after the restart applies the removal now.
		svc, _ := newService(t, auth.Options{Roster: r, Now: func() time.Time { return removeTime.Add(time.Minute) }})
		res, err := svc.RemoveAgent(removeReq(removeOpA, id, "crash test", "k-crash"))
		if err != nil || res.AlreadyRemoved || res.Replayed {
			t.Fatalf("retry after restart = %+v, %v; want a fresh removal", res, err)
		}
		l.Close()

		r2, l2 := openRoster(t, dir)
		defer l2.Close()
		if _, ok := r2.Get(id); ok {
			t.Fatalf("%s is enrolled again after a committed removal and a restart", id)
		}
		if at, gone := r2.DepartedAt(id); !gone || !at.Equal(removeTime.Add(time.Minute)) {
			t.Fatalf("DepartedAt after restart = %v, %v; want %v", at, gone, removeTime.Add(time.Minute))
		}
	})

	t.Run("killed after RemoveAgent returned: removed, and stays removed", func(t *testing.T) {
		dir := t.TempDir()
		runRemoveCrashChild(t, removeCrashAfterReturn, dir)

		r, l := openRoster(t, dir)
		defer l.Close()
		if _, ok := r.Get(id); ok {
			t.Fatalf("%s is enrolled after a crash that followed an acknowledged removal (invariant 4)", id)
		}
		if r.Len() != 0 {
			t.Fatalf("roster holds %d agents, want 0", r.Len())
		}
		at, gone := r.DepartedAt(id)
		if !gone || !at.Equal(removeTime) {
			t.Fatalf("DepartedAt = %v, %v; want the acknowledged removal instant %v", at, gone, removeTime)
		}

		// The idempotency key table did not survive; the departure did. The
		// same request after the restart reports the ORIGINAL instant and
		// writes nothing.
		svc, _ := newService(t, auth.Options{Roster: r, Now: func() time.Time { return removeTime.Add(time.Hour) }})
		res, err := svc.RemoveAgent(removeReq(removeOpA, id, "crash test", "k-crash"))
		if err != nil {
			t.Fatalf("retry after restart: %v", err)
		}
		if !res.AlreadyRemoved || !res.RemovedAt.Equal(removeTime) || res.SessionsDropped != 0 {
			t.Fatalf("retry after restart = %+v, want AlreadyRemoved at %v", res, removeTime)
		}

		// The id is never reissued (invariant 1).
		floors, err := auth.EnrolmentSuffixesInWAL(l.Path(), testBusID)
		if err != nil {
			t.Fatalf("EnrolmentSuffixesInWAL: %v", err)
		}
		if got, want := mintOverFloors(t, floors, "worker"), mustAgentID(t, "worker", 2); got != want {
			t.Fatalf("next worker enrolment = %q, want %q", got, want)
		}
	})
}

// TestOperatorRemoveAgentDropsSessions: the removed agent's active sessions
// and pending challenges are dropped at once, it cannot handshake again, the
// liveness hook fires once, a bystander is untouched, the roster slot is freed
// and a re-enrolment of the same name gets a new, higher id.
func TestOperatorRemoveAgentDropsSessions(t *testing.T) {
	t.Run("sessions, hook, slot, id", func(t *testing.T) {
		svc, clock := newService(t, auth.Options{Roster: auth.NewMemoryRoster()})
		var hooked []string
		svc.SetAgentRemovedHook(func(id string) { hooked = append(hooked, id) })

		victim, vPriv := enrolAgent(t, svc, "worker", "e-victim")
		other, oPriv := enrolAgent(t, svc, "bystander", "e-other")
		tok1, err := clearHandshake(t, svc, victim, vPriv)
		if err != nil {
			t.Fatal(err)
		}
		tok2, err := clearHandshake(t, svc, victim, vPriv)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.BeginSession(victim); err != nil { // one pending challenge
			t.Fatal(err)
		}
		otherTok, err := clearHandshake(t, svc, other, oPriv)
		if err != nil {
			t.Fatal(err)
		}

		clock.Advance(time.Second)
		res, err := svc.RemoveAgent(removeReq(removeOpA, victim, "compromised key", "k-1"))
		if err != nil {
			t.Fatalf("RemoveAgent: %v", err)
		}
		if res.AgentID != victim || res.SessionsDropped != 3 || res.AlreadyRemoved || res.Replayed || res.RemovedAt.IsZero() {
			t.Fatalf("RemoveAgent = %+v, want 3 sessions dropped (2 active + 1 pending), fresh", res)
		}
		for _, tok := range []string{tok1, tok2} {
			if _, err := svc.Authenticate(tok); !errors.Is(err, auth.ErrUnknownSession) {
				t.Fatalf("Authenticate(old token) = %v, want ErrUnknownSession (invariant 3)", err)
			}
		}
		if _, err := svc.BeginSession(victim); !errors.Is(err, auth.ErrUnknownAgent) {
			t.Fatalf("BeginSession after removal = %v, want ErrUnknownAgent", err)
		}
		if _, err := svc.Authenticate(otherTok); err != nil {
			t.Fatalf("bystander's session stopped working: %v", err)
		}
		if len(hooked) != 1 || hooked[0] != victim {
			t.Fatalf("agent-removed hook calls = %v, want exactly [%s] (LIVE-6-FU-REVOKE-TOMBSTONE)", hooked, victim)
		}

		again, _ := enrolAgent(t, svc, "worker", "e-again")
		if again == victim || again != mustAgentID(t, "worker", 2) {
			t.Fatalf("re-enrolment of worker = %q, want %q; a removed id is never reissued (invariant 1)", again, mustAgentID(t, "worker", 2))
		}
	})

	t.Run("a failed durable removal drops nothing and fires no hook", func(t *testing.T) {
		roster := failingRemoveRoster{auth.NewMemoryRoster()}
		svc, _ := newService(t, auth.Options{Roster: roster})
		fired := 0
		svc.SetAgentRemovedHook(func(string) { fired++ })
		victim, priv := enrolAgent(t, svc, "worker", "e-1")
		tok, err := clearHandshake(t, svc, victim, priv)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RemoveAgent(removeReq(removeOpA, victim, "r", "k-1")); !errors.Is(err, errRemoveFailed) {
			t.Fatalf("RemoveAgent = %v, want the roster's error", err)
		}
		if _, err := svc.Authenticate(tok); err != nil {
			t.Fatalf("a removal that did not commit dropped the session: %v", err)
		}
		if fired != 0 {
			t.Fatalf("the hook fired %d times for a removal that did not commit", fired)
		}
	})

	t.Run("a removal that committed but reported ErrDiverged still drops and hooks", func(t *testing.T) {
		roster := divergedRemoveRoster{auth.NewMemoryRoster()}
		svc, _ := newService(t, auth.Options{Roster: roster})
		fired := 0
		svc.SetAgentRemovedHook(func(string) { fired++ })
		victim, priv := enrolAgent(t, svc, "worker", "e-1")
		tok, err := clearHandshake(t, svc, victim, priv)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RemoveAgent(removeReq(removeOpA, victim, "r", "k-1")); !errors.Is(err, wal.ErrDiverged) {
			t.Fatalf("RemoveAgent = %v, want wal.ErrDiverged", err)
		}
		if _, err := svc.Authenticate(tok); !errors.Is(err, auth.ErrUnknownSession) {
			t.Fatalf("a durable removal left the session live: %v", err)
		}
		if fired != 1 {
			t.Fatalf("hook fired %d times, want 1", fired)
		}
	})
}

// divergedRemoveRoster removes for real and then reports wal.ErrDiverged, as
// WALRoster does when the commit fsynced but a neighbouring applier failed.
type divergedRemoveRoster struct {
	*auth.MemoryRoster
}

func (d divergedRemoveRoster) Remove(id string, at time.Time) (bool, error) {
	removed, _ := d.MemoryRoster.Remove(id, at)
	return removed, fmt.Errorf("test: %w", wal.ErrDiverged)
}

// TestOperatorRemoveAgentRetryIsIdempotent: invariant 10's three cases on this
// path, plus the already-removed outcome, key scoping per operator, key
// retention and the fail-closed key table.
func TestOperatorRemoveAgentRetryIsIdempotent(t *testing.T) {
	svc, clock := newService(t, auth.Options{Roster: auth.NewMemoryRoster()})
	hooks := 0
	svc.SetAgentRemovedHook(func(string) { hooks++ })
	a, _ := enrolAgent(t, svc, "worker", "e-a")
	b, _ := enrolAgent(t, svc, "helper", "e-b")

	first, err := svc.RemoveAgent(removeReq(removeOpA, a, "decommissioned", "k1"))
	if err != nil || first.AlreadyRemoved || first.Replayed {
		t.Fatalf("first = %+v, %v", first, err)
	}
	firstAt := first.RemovedAt

	clock.Advance(time.Minute)
	again, err := svc.RemoveAgent(removeReq(removeOpA, a, "decommissioned", "k1"))
	if err != nil {
		t.Fatalf("same key + same body: %v; a retry is not an error (invariant 10)", err)
	}
	if !again.Replayed || !again.RemovedAt.Equal(firstAt) || again.SessionsDropped != first.SessionsDropped || again.AlreadyRemoved {
		t.Fatalf("replay = %+v, want the original %+v with Replayed", again, first)
	}
	if hooks != 1 {
		t.Fatalf("a replay re-ran the removal side effects (hook calls %d, want 1)", hooks)
	}

	for _, c := range []struct {
		what string
		req  auth.RemoveAgentRequest
	}{
		{"different reason", removeReq(removeOpA, a, "another reason", "k1")},
		{"different agent", removeReq(removeOpA, b, "decommissioned", "k1")},
	} {
		if _, err := svc.RemoveAgent(c.req); !errors.Is(err, auth.ErrIdempotencyKeyReused) {
			t.Fatalf("same key + %s = %v, want ErrIdempotencyKeyReused", c.what, err)
		}
	}
	if _, err := svc.BeginSession(b); err != nil {
		t.Fatalf("a refused key reuse removed the other agent: %v", err)
	}

	// A different key on an agent that is already gone: AlreadyRemoved with
	// the ORIGINAL instant, not this call's clock.
	gone, err := svc.RemoveAgent(removeReq(removeOpA, a, "decommissioned", "k2"))
	if err != nil || !gone.AlreadyRemoved || gone.Replayed || !gone.RemovedAt.Equal(firstAt) {
		t.Fatalf("new key on a removed agent = %+v, %v; want AlreadyRemoved at %v", gone, err, firstAt)
	}
	// Keys are scoped per operator: operator B's k1 is not operator A's.
	other, err := svc.RemoveAgent(removeReq(removeOpB, a, "something else", "k1"))
	if err != nil || !other.AlreadyRemoved {
		t.Fatalf("operator B, key k1 = %+v, %v; want AlreadyRemoved (separate key space)", other, err)
	}
	// An agent that self-left is "already removed" too.
	c, _ := enrolAgent(t, svc, "leaver", "e-c")
	if _, err := svc.Leave(c); err != nil {
		t.Fatal(err)
	}
	if res, err := svc.RemoveAgent(removeReq(removeOpA, c, "cleanup", "k3")); err != nil || !res.AlreadyRemoved {
		t.Fatalf("remove after self-leave = %+v, %v; want AlreadyRemoved", res, err)
	}

	// An agent never enrolled here: refused, and the key is NOT consumed.
	ghost := mustAgentID(t, "ghost", 9)
	if _, err := svc.RemoveAgent(removeReq(removeOpA, ghost, "r", "k4")); !errors.Is(err, auth.ErrUnknownAgent) {
		t.Fatalf("unknown agent = %v, want ErrUnknownAgent", err)
	}
	if res, err := svc.RemoveAgent(removeReq(removeOpA, b, "r", "k4")); err != nil || res.Replayed || res.AlreadyRemoved {
		t.Fatalf("k4 after an unknown-agent refusal = %+v, %v; the refusal must not consume the key", res, err)
	}

	// After the retention window the key is forgotten; the retry cannot
	// re-apply anything because the agent is gone.
	clock.Advance(auth.SessionLifetime + time.Second)
	late, err := svc.RemoveAgent(removeReq(removeOpA, a, "decommissioned", "k1"))
	if err != nil || late.Replayed || !late.AlreadyRemoved || !late.RemovedAt.Equal(firstAt) {
		t.Fatalf("retry after retention = %+v, %v; want AlreadyRemoved at the original instant", late, err)
	}
}

// TestOperatorRemoveAgentRetryIsIdempotentKeyTableFailsClosed: the key table
// refuses at MaxRemoveKeyEntries rather than evicting a live key.
func TestOperatorRemoveAgentRetryIsIdempotentKeyTableFailsClosed(t *testing.T) {
	svc, clock := newService(t, auth.Options{Roster: auth.NewMemoryRoster()})
	a, _ := enrolAgent(t, svc, "worker", "e-a")
	b, _ := enrolAgent(t, svc, "helper", "e-b")
	if _, err := svc.RemoveAgent(removeReq(removeOpA, a, "r", "k-0")); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < auth.MaxRemoveKeyEntries; i++ {
		if _, err := svc.RemoveAgent(removeReq(removeOpA, a, "r", fmt.Sprintf("k-%d", i))); err != nil {
			t.Fatalf("key %d: %v", i, err)
		}
	}
	if _, err := svc.RemoveAgent(removeReq(removeOpA, b, "r", "k-over")); !errors.Is(err, auth.ErrCapacity) {
		t.Fatalf("key over the limit = %v, want ErrCapacity", err)
	}
	if _, err := svc.BeginSession(b); err != nil {
		t.Fatalf("a removal refused at capacity removed the agent: %v", err)
	}
	// A remembered key still replays at the limit.
	if res, err := svc.RemoveAgent(removeReq(removeOpA, a, "r", "k-0")); err != nil || !res.Replayed {
		t.Fatalf("replay at the limit = %+v, %v", res, err)
	}
	clock.Advance(auth.SessionLifetime + time.Second)
	if _, err := svc.RemoveAgent(removeReq(removeOpA, b, "r", "k-over")); err != nil {
		t.Fatalf("after the keys aged out: %v", err)
	}
}

// TestOperatorRemoveAgentRequiresFullyQualifiedID: an unqualified, padded or
// suffix-less id is refused before anything is written (invariant 2), as are a
// bad reason, a bad key and a missing operator id.
func TestOperatorRemoveAgentRequiresFullyQualifiedID(t *testing.T) {
	svc, _ := newService(t, auth.Options{Roster: auth.NewMemoryRoster()})
	fired := 0
	svc.SetAgentRemovedHook(func(string) { fired++ })
	a, _ := enrolAgent(t, svc, "worker", "e-a")
	name := strings.TrimPrefix(a, testBusID+".")

	for _, c := range []struct {
		what string
		req  auth.RemoveAgentRequest
		want error
	}{
		{"bare name", removeReq(removeOpA, name, "r", "k"), auth.ErrUnknownAgent},
		{"no suffix", removeReq(removeOpA, testBusID+".worker", "r", "k"), auth.ErrUnknownAgent},
		{"leading space", removeReq(removeOpA, " "+a, "r", "k"), auth.ErrUnknownAgent},
		{"trailing space", removeReq(removeOpA, a+" ", "r", "k"), auth.ErrUnknownAgent},
		{"empty", removeReq(removeOpA, "", "r", "k"), auth.ErrUnknownAgent},
		{"another bus", removeReq(removeOpA, "bus-elsewhere."+name, "r", "k"), auth.ErrUnknownAgent},
		{"empty reason", removeReq(removeOpA, a, "", "k"), auth.ErrInvalidRemoveReason},
		{"control char in reason", removeReq(removeOpA, a, "bad\nreason", "k"), auth.ErrInvalidRemoveReason},
		{"C1 control in reason", removeReq(removeOpA, a, "bad\u0085reason", "k"), auth.ErrInvalidRemoveReason},
		{"reason too long", removeReq(removeOpA, a, strings.Repeat("x", auth.MaxRemoveReasonLen+1), "k"), auth.ErrInvalidRemoveReason},
		{"invalid UTF-8 reason", removeReq(removeOpA, a, "bad\xffreason", "k"), auth.ErrInvalidRemoveReason},
		{"missing key", removeReq(removeOpA, a, "r", ""), auth.ErrInvalidIdempotencyKey},
		{"bad key", removeReq(removeOpA, a, "r", "a b"), auth.ErrInvalidIdempotencyKey},
		{"no operator", removeReq("", a, "r", "k"), auth.ErrInvalidIdempotencyKey},
	} {
		if _, err := svc.RemoveAgent(c.req); !errors.Is(err, c.want) {
			t.Fatalf("%s: err = %v, want %v", c.what, err, c.want)
		}
	}
	if _, err := svc.BeginSession(a); err != nil {
		t.Fatalf("a refused request removed the agent: %v", err)
	}
	if fired != 0 {
		t.Fatalf("a refused request fired the removed hook %d times", fired)
	}
	// The longest legal reason is accepted.
	if _, err := svc.RemoveAgent(removeReq(removeOpA, a, strings.Repeat("x", auth.MaxRemoveReasonLen), "k")); err != nil {
		t.Fatalf("a %d-byte reason was refused: %v", auth.MaxRemoveReasonLen, err)
	}
}

// divergingApplier wraps a WALRoster on a shared log. It fails a "poison"
// entry (a neighbouring applier failing, which poisons the log), and when
// failTombstones is set it applies a tombstone to the roster and THEN fails:
// the "this write committed, a neighbour failed" case.
type divergingApplier struct {
	r              *auth.WALRoster
	failTombstones bool
}

func (d divergingApplier) Apply(c wal.Committed) error {
	if c.Entry.Kind == "poison" {
		return errors.New("test: neighbour applier failed")
	}
	if err := d.r.Apply(c); err != nil {
		return err
	}
	if d.failTombstones && c.Entry.Kind == auth.RecordKind && strings.Contains(string(c.Entry.Body), "left_at") {
		return errors.New("test: neighbour applier failed after the tombstone committed")
	}
	return nil
}

// TestOperatorRemoveAgentDivergedLog (ADMIN-11 reliability gate, F1): on a log
// ALREADY poisoned by an earlier write, wal.Begin returns ErrDiverged with
// nothing written. RemoveAgent must then drop nothing, fire no hook and report
// TombstoneDurable=false, and the agent must still be enrolled after a
// restart. When the tombstone write ITSELF committed and only a neighbour
// failed, the removal is durable: sessions dropped, hook fired,
// TombstoneDurable=true, and the agent is gone after a restart.
func TestOperatorRemoveAgentDivergedLog(t *testing.T) {
	setup := func(t *testing.T, failTombstones bool) (string, *auth.Service, *wal.Log, string, string, *int) {
		t.Helper()
		dir := t.TempDir()
		r := auth.NewWALRoster(nil)
		l, err := wal.Open(wal.LogOptions{Dir: dir, Applier: divergingApplier{r: r, failTombstones: failTombstones}})
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Attach(l); err != nil {
			t.Fatal(err)
		}
		svc, _ := newService(t, auth.Options{Roster: r})
		hooks := 0
		svc.SetAgentRemovedHook(func(string) { hooks++ })
		victim, priv := enrolAgent(t, svc, "worker", "e-1")
		tok, err := clearHandshake(t, svc, victim, priv)
		if err != nil {
			t.Fatal(err)
		}
		return dir, svc, l, victim, tok, &hooks
	}

	t.Run("already poisoned: nothing written, nothing dropped", func(t *testing.T) {
		dir, svc, l, victim, tok, hooks := setup(t, false)
		if _, err := l.Write(wal.Entry{Kind: "poison", Body: []byte(`{}`)}); !errors.Is(err, wal.ErrDiverged) {
			t.Fatalf("poison write = %v, want ErrDiverged", err)
		}
		res, err := svc.RemoveAgent(removeReq(removeOpA, victim, "r", "k1"))
		if !errors.Is(err, wal.ErrDiverged) {
			t.Fatalf("RemoveAgent = %v, want ErrDiverged", err)
		}
		if res.TombstoneDurable {
			t.Fatal("TombstoneDurable=true for a removal that wrote nothing")
		}
		if _, err := svc.Authenticate(tok); err != nil {
			t.Fatalf("a removal that wrote nothing dropped the session: %v", err)
		}
		if *hooks != 0 {
			t.Fatalf("liveness hook fired %d times for a removal that wrote nothing", *hooks)
		}
		l.Close()
		r2, l2 := openRoster(t, dir)
		defer l2.Close()
		if _, ok := r2.Get(victim); !ok {
			t.Fatal("the agent is gone after restart, but no tombstone was written")
		}
	})

	t.Run("tombstone committed, neighbour failed: durable removal", func(t *testing.T) {
		dir, svc, l, victim, tok, hooks := setup(t, true)
		res, err := svc.RemoveAgent(removeReq(removeOpA, victim, "r", "k1"))
		if !errors.Is(err, wal.ErrDiverged) {
			t.Fatalf("RemoveAgent = %v, want ErrDiverged", err)
		}
		if !res.TombstoneDurable || res.SessionsDropped != 1 {
			t.Fatalf("result = %+v, want TombstoneDurable with 1 session dropped", res)
		}
		if _, err := svc.Authenticate(tok); !errors.Is(err, auth.ErrUnknownSession) {
			t.Fatalf("a durable removal left the session live: %v", err)
		}
		if *hooks != 1 {
			t.Fatalf("hook fired %d times, want 1", *hooks)
		}
		l.Close()
		r2, l2 := openRoster(t, dir)
		defer l2.Close()
		if _, ok := r2.Get(victim); ok {
			t.Fatal("the agent is enrolled after restart, but its tombstone committed")
		}
	})
}
