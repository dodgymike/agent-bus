package store_test

// AUTH-16 — store-level proofs for the conversation-create admission re-check
// (conversationadmission.go): a stress run that checks the ORDER the WAL
// records, and a crash injected inside the re-check, after the prepare is
// fsynced and before the abort is written. The deterministic HTTP-level race
// test is internal/httpapi/convcreateleave_auth16_test.go.
//
// Every bus here is the production shape: ONE wal.Log whose applier routes the
// roster kind to a real auth.WALRoster and the conversation kinds to the
// ConversationStore, both attached to that log.

import (
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

var auth16Time = time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)

// auth16ParkLog parks ONE conversation-create Begin before delegating, so the
// parked goroutine does not hold the WAL's transaction lock and a leave can
// commit while it waits.
type auth16ParkLog struct {
	*wal.Log
	armed   atomic.Bool
	parked  chan struct{}
	release chan struct{}
}

func (p *auth16ParkLog) park(e wal.Entry) {
	if e.Kind == store.ConversationRecordKind && p.armed.CompareAndSwap(true, false) {
		close(p.parked)
		<-p.release
	}
}

func (p *auth16ParkLog) Write(e wal.Entry) (wal.Committed, error) {
	p.park(e)
	return p.Log.Write(e)
}

func (p *auth16ParkLog) Begin(e wal.Entry) (*wal.Txn, error) {
	p.park(e)
	return p.Log.Begin(e)
}

type auth16Bus struct {
	lg     *wal.Log
	roster *auth.WALRoster
	conv   *store.ConversationStore
	park   *auth16ParkLog
}

func auth16AgentID(name string) string { return convBusID + "." + name + "-1" }

// openAuth16Bus opens (or re-opens) the bus in dir and enrols each name not
// already on the recovered roster.
func openAuth16Bus(t *testing.T, dir string, names ...string) *auth16Bus {
	t.Helper()
	logger := logging.New(io.Discard, logging.LevelError)
	roster := auth.NewWALRoster(logger)
	conv, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: convBusID, Logger: logger})
	if err != nil {
		t.Fatalf("NewConversationStore: %v", err)
	}
	applier, err := auth.NewMultiplexApplier(logger, map[string]wal.Applier{
		auth.RecordKind:                    roster,
		store.ConversationRecordKind:       conv,
		store.ConversationMemberRecordKind: conv,
		store.ConversationEvictKind:        conv,
	})
	if err != nil {
		t.Fatalf("NewMultiplexApplier: %v", err)
	}
	lg, err := wal.Open(wal.LogOptions{Dir: dir, Logger: logger, Applier: applier})
	if err != nil {
		t.Fatalf("wal.Open(%s): %v", dir, err)
	}
	t.Cleanup(func() { _ = lg.Close() })
	if err := roster.Attach(lg); err != nil {
		t.Fatalf("attaching the roster: %v", err)
	}
	park := &auth16ParkLog{Log: lg, parked: make(chan struct{}), release: make(chan struct{})}
	if err := conv.Attach(park); err != nil {
		t.Fatalf("attaching the conversation store: %v", err)
	}
	for _, name := range names {
		id := auth16AgentID(name)
		if _, ok := roster.Get(id); ok {
			continue
		}
		sum := sha256.Sum256([]byte("auth16-" + name))
		if err := roster.Put(auth.RosterEntry{
			AgentID:       id,
			Name:          name,
			AuthPublicKey: ed25519.PublicKey(sum[:]),
			Epoch:         auth16Time,
			EnrolledAt:    auth16Time,
		}); err != nil {
			t.Fatalf("enrolling %s durably: %v", id, err)
		}
	}
	return &auth16Bus{lg: lg, roster: roster, conv: conv, park: park}
}

// enrolled is the roster view the HTTP handler passes (hub.Enrolled reads the
// same roster in production).
func (b *auth16Bus) enrolled(id string) bool {
	_, ok := b.roster.Get(id)
	return ok
}

// auth16Conversations replays the WAL and returns the commit index of every
// COMMITTED conversation record created by creator.
func auth16Conversations(t *testing.T, path, creator string) map[string]uint64 {
	t.Helper()
	out := map[string]uint64{}
	if _, err := wal.Replay(path, func(c wal.Committed) error {
		if c.Entry.Kind != store.ConversationRecordKind {
			return nil
		}
		r, err := store.DecodeConversationRecord(c.Entry.Body)
		if err != nil {
			return err
		}
		if r.Creator == creator {
			out[r.ID] = c.CommitIndex
		}
		return nil
	}); err != nil {
		t.Fatalf("wal.Replay(%s): %v", path, err)
	}
	return out
}

// auth16Tombstone returns the commit index of agent's leave tombstone, or 0.
func auth16Tombstone(t *testing.T, path, agent string) uint64 {
	t.Helper()
	var at uint64
	if _, err := wal.Replay(path, func(c wal.Committed) error {
		if c.Entry.Kind != auth.RecordKind {
			return nil
		}
		e, err := auth.Decode(c.Entry.Body)
		if err != nil {
			return nil
		}
		if e.AgentID == agent && e.LeftAt != nil {
			at = c.CommitIndex
		}
		return nil
	}); err != nil {
		t.Fatalf("wal.Replay(%s): %v", path, err)
	}
	return at
}

// TestConversationCreateAdmissionLeaveStress runs several creators per agent
// concurrently with that agent's leave, under -race, and checks the ORDER the
// WAL records: no conversation from an agent may be committed after that
// agent's tombstone, and every acknowledged create must be committed.
func TestConversationCreateAdmissionLeaveStress(t *testing.T) {
	const (
		agents        = 8
		creatorsPer   = 3
		maxCreatesPer = 8
	)
	var names []string
	for i := 0; i < agents; i++ {
		names = append(names, fmt.Sprintf("src%d", i))
	}
	b := openAuth16Bus(t, t.TempDir(), names...)

	var (
		mu       sync.Mutex
		accepted = map[string]string{} // conversation id -> creator
		failures []string
	)
	fail := func(format string, args ...interface{}) {
		mu.Lock()
		failures = append(failures, fmt.Sprintf(format, args...))
		mu.Unlock()
	}

	var wg sync.WaitGroup
	for a := 0; a < agents; a++ {
		creator := auth16AgentID(names[a])
		firstOK := make(chan struct{})
		var once sync.Once

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-firstOK
			if _, err := b.roster.Remove(creator, auth16Time.Add(time.Minute)); err != nil {
				fail("Remove(%s): %v", creator, err)
			}
		}()

		for g := 0; g < creatorsPer; g++ {
			wg.Add(1)
			go func(a, g int) {
				defer wg.Done()
				defer once.Do(func() { close(firstOK) }) // never strand the leaver
				for i := 0; i < maxCreatesPer; i++ {
					key := fmt.Sprintf("stress-%d-%d-%d", a, g, i)
					rec, _, err := b.conv.CreateIdempotentAdmitted(creator, "", []string{convRecipient}, key, b.enrolled)
					if err != nil {
						if !errors.Is(err, store.ErrConversationCreatorNotEnrolled) {
							fail("create %s by %s: unexpected error %v", key, creator, err)
						}
						return
					}
					mu.Lock()
					accepted[rec.ID] = creator
					mu.Unlock()
					once.Do(func() { close(firstOK) })
				}
			}(a, g)
		}
	}
	wg.Wait()
	for _, f := range failures {
		t.Error(f)
	}

	all := map[string]bool{}
	for a := 0; a < agents; a++ {
		creator := auth16AgentID(names[a])
		tomb := auth16Tombstone(t, b.lg.Path(), creator)
		if tomb == 0 {
			t.Errorf("%s never left; the stress run tested nothing for it", creator)
			continue
		}
		for id, at := range auth16Conversations(t, b.lg.Path(), creator) {
			all[id] = true
			if at > tomb {
				t.Errorf("conversation %s by %s is committed at WAL index %d, AFTER that agent's leave tombstone at %d (AUTH-16)", id, creator, at, tomb)
			}
		}
	}
	for id, creator := range accepted {
		if !all[id] {
			t.Errorf("conversation %s by %s was acknowledged but is not committed (invariant 4)", id, creator)
		}
	}
	if len(accepted) == 0 {
		t.Fatal("no create was accepted; the stress run tested nothing")
	}
}

// ---------------------------------------------------------------------------
// Crash injection: the refusal path writes a PREPARE and then an ABORT. A kill
// between the two leaves a dangling prepare, and recovery must discard it — the
// refused conversation must never be recovered as created.
// ---------------------------------------------------------------------------

const envAuth16CrashDir = "AGENT_BUS_AUTH16_CRASH_DIR"

// TestConversationCreateAdmissionRefusalCrashChild is the child half. It SKIPS
// in a normal run. It races a create against its creator's leave and SIGKILLs
// itself inside the admission re-check, with the create's prepare already
// fsynced and before the abort is written.
func TestConversationCreateAdmissionRefusalCrashChild(t *testing.T) {
	dir := os.Getenv(envAuth16CrashDir)
	if dir == "" {
		t.Skip("not an AUTH-16 crash child: " + envAuth16CrashDir + " is unset")
	}
	b := openAuth16Bus(t, dir, "alpha", "beta")
	alpha := auth16AgentID("alpha")

	var armed atomic.Bool
	enrolled := func(id string) bool {
		if id == alpha && armed.Load() {
			_ = syscall.Kill(syscall.Getpid(), syscall.SIGKILL)
			select {} // never returns; the signal is fatal
		}
		return b.enrolled(id)
	}

	b.park.armed.Store(true)
	done := make(chan error, 1)
	go func() {
		_, _, err := b.conv.CreateIdempotentAdmitted(alpha, "crash", []string{convRecipient}, "auth16-crash", enrolled)
		done <- err
	}()
	<-b.park.parked
	if removed, err := b.roster.Remove(alpha, auth16Time.Add(time.Minute)); err != nil || !removed {
		t.Fatalf("child: Remove = (%v, %v)", removed, err)
	}
	armed.Store(true)
	close(b.park.release)
	err := <-done
	// Reaching here means no re-check read the roster after the leave: the
	// pre-AUTH-16 shape. Exit normally so the parent reports it.
	t.Logf("child: the create returned %v without re-checking the roster under the log lock", err)
}

func TestConversationCreateAdmissionRefusalCrash(t *testing.T) {
	dir := t.TempDir()

	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	cmd := exec.Command(self, "-test.run=^TestConversationCreateAdmissionRefusalCrashChild$", "-test.v")
	cmd.Env = append(os.Environ(), envAuth16CrashDir+"="+dir)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("crash child: Run returned %v, want a SIGKILLed child; the admission re-check never ran under the log lock\n--- child output ---\n%s", err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("crash child did not die on SIGKILL (status %v); the crash was never injected\n--- child output ---\n%s", ee, out)
	}

	alpha := auth16AgentID("alpha")
	beta := auth16AgentID("beta")

	// Recovery: the prepare is dangling (no commit, no abort) and is discarded.
	rec, err := wal.Replay(filepath.Join(dir, wal.WALFileName), func(wal.Committed) error { return nil })
	if err != nil {
		t.Fatalf("wal.Replay: %v", err)
	}
	if len(rec.Dangling) != 1 {
		t.Fatalf("recovery found %d dangling prepares, want exactly 1 (the refused create's, killed before its abort)", len(rec.Dangling))
	}

	b := openAuth16Bus(t, dir)
	if got := auth16Conversations(t, b.lg.Path(), alpha); len(got) != 0 {
		t.Fatalf("after the crash, the WAL holds committed conversation(s) by %s, which left before the create was admitted: %v", alpha, got)
	}
	if b.conv.Len() != 0 {
		t.Fatalf("after recovery the serving copy holds %d conversation(s), want 0", b.conv.Len())
	}
	if _, ok := b.roster.Get(alpha); ok {
		t.Fatalf("%s is back on the roster after recovery; its leave was acknowledged before the crash", alpha)
	}
	// The bus still writes: a create by the remaining agent is accepted.
	if _, _, err := b.conv.CreateIdempotentAdmitted(beta, "after", []string{convRecipient}, "auth16-after", b.enrolled); err != nil {
		t.Fatalf("a create by %s after recovery failed: %v", beta, err)
	}
	// A retry of the refused key by the departed creator is refused, not
	// answered as a replay of a conversation that was never created.
	if _, _, err := b.conv.CreateIdempotentAdmitted(alpha, "crash", []string{convRecipient}, "auth16-crash", b.enrolled); !errors.Is(err, store.ErrConversationCreatorNotEnrolled) {
		t.Fatalf("a retry by the departed creator returned %v, want ErrConversationCreatorNotEnrolled", err)
	}
}
