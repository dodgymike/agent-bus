package hub_test

// AUTH-11 — a send racing a self-leave must not be durably accepted after the
// leave.
//
// The leave (auth.WALRoster.Remove, driven by POST /v1/leave) and the send
// (hub.publish) write through ONE wal.Log, and the wal's transaction lock is
// the only lock both of them take. The hub therefore re-checks enrolment while
// it holds that lock (see admission.go). These tests build exactly that
// production shape — a real auth.WALRoster attached to the same log the hub
// writes through, read by the hub through a view equivalent to
// cmd/agent-bus's hubRoster — so the ordering they observe is the real one.
//
// No test here sleeps to synchronise. The race is made deterministic by
// parkingLog, a DurableLog that parks the message write AFTER publish's
// pre-check has passed and BEFORE the wal's transaction lock is taken: the
// exact window the old code left open.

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
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

var auth11Time = time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)

// parkingLog is a hub.DurableLog over a real *wal.Log that can park ONE
// message write. It implements both Write (the call the pre-AUTH-11 hub makes)
// and Begin (the call the fixed hub makes), and parks identically in each, so
// the same test drives the old and the new code through the same window and is
// RED on the old one.
//
// Parking happens BEFORE delegating, so the parked goroutine holds the hub's
// writeMu but NOT the wal's transaction lock — a leave can commit while it is
// parked, which is the race.
type parkingLog struct {
	*wal.Log
	armed   atomic.Bool
	parked  chan struct{}
	release chan struct{}
}

func newParkingLog(lg *wal.Log) *parkingLog {
	return &parkingLog{Log: lg, parked: make(chan struct{}), release: make(chan struct{})}
}

func (p *parkingLog) park(e wal.Entry) {
	if e.Kind == store.RecordKind && p.armed.CompareAndSwap(true, false) {
		close(p.parked)
		<-p.release
	}
}

func (p *parkingLog) Write(e wal.Entry) (wal.Committed, error) {
	p.park(e)
	return p.Log.Write(e)
}

func (p *parkingLog) Begin(e wal.Entry) (*wal.Txn, error) {
	p.park(e)
	return p.Log.Begin(e)
}

// leaveRosterView is cmd/agent-bus's hubRoster restated for this package (a
// test cannot import package main): a LIVE read-through to the durable auth
// roster. onLookup, when set, runs before every Lookup; the crash child uses it
// to die inside the admission re-check.
type leaveRosterView struct {
	r        *auth.WALRoster
	onLookup func(agentID string)
}

func (v leaveRosterView) Lookup(agentID string) (hub.Agent, bool) {
	if v.onLookup != nil {
		v.onLookup(agentID)
	}
	e, ok := v.r.Get(agentID)
	if !ok {
		return hub.Agent{}, false
	}
	return hub.Agent{AgentID: e.AgentID, Name: e.Name, EnrolledAt: e.EnrolledAt}, true
}

func (v leaveRosterView) List() []hub.Agent {
	entries := v.r.List()
	out := make([]hub.Agent, 0, len(entries))
	for _, e := range entries {
		out = append(out, hub.Agent{AgentID: e.AgentID, Name: e.Name, EnrolledAt: e.EnrolledAt})
	}
	return out
}

// auth11Bus is one bus in the production shape: one wal.Log, the durable auth
// roster as its applier, and a hub writing through a parkingLog over it.
type auth11Bus struct {
	dir    string
	lg     *wal.Log
	roster *auth.WALRoster
	park   *parkingLog
	h      *hub.Hub
}

// openAuth11Bus opens (or re-opens) the bus in dir and enrols one agent per
// name that is not already on the recovered roster. onLookup is passed to the
// roster view; it may be nil.
func openAuth11Bus(t *testing.T, dir string, onLookup func(string), names ...string) *auth11Bus {
	t.Helper()
	roster := auth.NewWALRoster(nil)
	lg, err := wal.Open(wal.LogOptions{Dir: dir, Applier: roster, Logger: logging.New(io.Discard, logging.LevelError)})
	if err != nil {
		t.Fatalf("wal.Open(%s): %v", dir, err)
	}
	t.Cleanup(func() { _ = lg.Close() })
	if err := roster.Attach(lg); err != nil {
		t.Fatalf("attaching the durable roster: %v", err)
	}
	for _, name := range names {
		id := agentID(t, testBusID, name)
		if _, ok := roster.Get(id); ok {
			continue
		}
		if err := roster.Put(auth11Entry(t, name)); err != nil {
			t.Fatalf("enrolling %s durably: %v", id, err)
		}
	}
	park := newParkingLog(lg)
	path := lg.Path()
	h, err := hub.Open(hub.Options{
		BusID:     testBusID,
		DataDir:   filepath.Dir(path),
		Durable:   park,
		Replay:    func(fn func(wal.Committed) error) (wal.Recovered, error) { return wal.Replay(path, fn) },
		NextIndex: lg.Recovered().NextIndex,
		Roster:    leaveRosterView{r: roster, onLookup: onLookup},
		Logger:    logging.New(io.Discard, logging.LevelError),
	})
	if err != nil {
		t.Fatalf("hub.Open: %v", err)
	}
	return &auth11Bus{dir: dir, lg: lg, roster: roster, park: park, h: h}
}

// auth11Entry is the minimal storable roster entry for name-1 on testBusID,
// with an auth key derived from the name so two agents never share one.
func auth11Entry(t *testing.T, name string) auth.RosterEntry {
	t.Helper()
	sum := sha256.Sum256([]byte("auth11-" + name))
	return auth.RosterEntry{
		AgentID:       agentID(t, testBusID, name),
		Name:          name,
		AuthPublicKey: ed25519.PublicKey(sum[:]),
		Epoch:         auth11Time,
		EnrolledAt:    auth11Time,
	}
}

// committedMessagesFrom replays the WAL and returns every COMMITTED message
// record whose sender is agent, with the commit index of each.
func committedMessagesFrom(t *testing.T, path, agent string) map[string]uint64 {
	t.Helper()
	out := map[string]uint64{}
	if _, err := wal.Replay(path, func(c wal.Committed) error {
		if c.Entry.Kind != store.RecordKind {
			return nil
		}
		m, err := store.Decode(c.Entry.Body)
		if err != nil {
			return fmt.Errorf("decoding a committed message record: %w", err)
		}
		if m.Sender == agent {
			out[m.ID] = c.CommitIndex
		}
		return nil
	}); err != nil {
		t.Fatalf("wal.Replay(%s): %v", path, err)
	}
	return out
}

// tombstoneIndex returns the commit index of agent's leave tombstone, or 0.
func tombstoneIndex(t *testing.T, path, agent string) uint64 {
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

// raceSendAgainstLeave parks a send from sender to recipient between publish's
// pre-check and the durable write, makes leaver leave DURABLY while it is
// parked, then releases it and returns the send's outcome.
func raceSendAgainstLeave(t *testing.T, b *auth11Bus, sender, recipient, leaver, key string) (hub.Result, error) {
	t.Helper()
	mint := mintFor(t, b.h, sender, "send", key)
	if mint.MessageID == "" {
		t.Fatalf("minting for %s failed before the race began", sender)
	}
	b.park.armed.Store(true)

	type outcome struct {
		res hub.Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := b.h.Send(hub.SendRequest{Sender: sender, To: recipient, Body: []byte("racing a leave"), IdempotencyKey: key, SignedMint: mint})
		done <- outcome{res, err}
	}()

	select {
	case <-b.park.parked:
	case o := <-done:
		t.Fatalf("the send returned (%+v, %v) without reaching the durable write; the race was never set up", o.res, o.err)
	}

	if leaver != "" {
		// The leave runs to completion while the send is parked: its tombstone is
		// prepared, committed, fsynced and applied. When Remove returns, the leave
		// is acknowledged history — this is the instant POST /v1/leave answers 200.
		removed, err := b.roster.Remove(leaver, auth11Time.Add(time.Minute))
		if err != nil || !removed {
			t.Fatalf("Remove(%s) = (%v, %v), want (true, nil)", leaver, removed, err)
		}
	}
	close(b.park.release)
	o := <-done
	return o.res, o.err
}

// TestSendAdmissionRaceAgainstSelfLeave is AUTH-11's proof.
func TestSendAdmissionRaceAgainstSelfLeave(t *testing.T) {
	t.Run("sender_leaves_while_send_is_parked", func(t *testing.T) {
		b := openAuth11Bus(t, t.TempDir(), nil, "alpha", "beta")
		alpha, beta := agentID(t, testBusID, "alpha"), agentID(t, testBusID, "beta")
		auditBefore := auditRecordCount(t, b.lg)

		_, err := raceSendAgainstLeave(t, b, alpha, beta, alpha, "auth11-sender")
		if !errors.Is(err, hub.ErrUnknownSender) {
			t.Fatalf("a send whose sender left (durably, acknowledged) before the send was written returned %v, want hub.ErrUnknownSender — the same refusal a send after the leave gets. A nil error here is AUTH-11: a message durably accepted from an agent that had already left", err)
		}

		if got := committedMessagesFrom(t, b.lg.Path(), alpha); len(got) != 0 {
			t.Fatalf("the WAL holds %d committed message(s) from %s after its leave: %v", len(got), alpha, got)
		}
		if tombstoneIndex(t, b.lg.Path(), alpha) == 0 {
			t.Fatalf("no leave tombstone for %s in the WAL; the leave never happened, so nothing was tested", alpha)
		}
		if got := auditRecordCount(t, b.lg); got != auditBefore {
			t.Fatalf("the audit log grew from %d to %d records for a refused send; the audit record is written only on the commit path", auditBefore, got)
		}
		// The refusal is a PREPARE resolved by an ABORT: nothing committed, and
		// the transaction is closed in the file rather than left dangling.
		rec, err := wal.Replay(b.lg.Path(), func(wal.Committed) error { return nil })
		if err != nil {
			t.Fatalf("wal.Replay: %v", err)
		}
		if rec.Aborted != 1 || len(rec.Dangling) != 0 {
			t.Fatalf("the WAL records %d aborted and %d dangling transactions, want exactly 1 aborted (the refused send's prepare) and 0 dangling", rec.Aborted, len(rec.Dangling))
		}
		if ids := historyIDs(t, b.h, beta); len(ids) != 0 {
			t.Fatalf("the recipient can read %v from a sender that left before the message was written", ids)
		}

		// Nothing was remembered for the key: a retry is refused the same way,
		// not answered as a replay of a message that was never accepted.
		if res, err := b.h.Send(hub.SendRequest{Sender: alpha, To: beta, Body: []byte("racing a leave"), IdempotencyKey: "auth11-sender"}); !errors.Is(err, hub.ErrUnknownSender) {
			t.Fatalf("a retry after the leave returned (%+v, %v), want hub.ErrUnknownSender", res, err)
		}
	})

	t.Run("recipient_leaves_while_send_is_parked", func(t *testing.T) {
		b := openAuth11Bus(t, t.TempDir(), nil, "alpha", "beta")
		alpha, beta := agentID(t, testBusID, "alpha"), agentID(t, testBusID, "beta")

		_, err := raceSendAgainstLeave(t, b, alpha, beta, beta, "auth11-recipient")
		if !errors.Is(err, hub.ErrUnknownRecipient) {
			t.Fatalf("a send whose only recipient left before the send was written returned %v, want hub.ErrUnknownRecipient — the same refusal a send to a departed agent gets", err)
		}
		if got := committedMessagesFrom(t, b.lg.Path(), alpha); len(got) != 0 {
			t.Fatalf("the WAL holds %d committed message(s) addressed to an agent that left first: %v", len(got), got)
		}
	})

	t.Run("control_no_leave_parked_send_is_admitted", func(t *testing.T) {
		// Without this, the two refusals above could pass because parking itself
		// broke the send. The same park-and-release with no leave must succeed.
		b := openAuth11Bus(t, t.TempDir(), nil, "alpha", "beta")
		alpha, beta := agentID(t, testBusID, "alpha"), agentID(t, testBusID, "beta")

		res, err := raceSendAgainstLeave(t, b, alpha, beta, "", "auth11-control")
		if err != nil {
			t.Fatalf("a parked send with no leave returned %v, want success", err)
		}
		if got := committedMessagesFrom(t, b.lg.Path(), alpha); got[res.MessageID] == 0 {
			t.Fatalf("message %s was acknowledged but is not committed in the WAL", res.MessageID)
		}
	})
}

// TestSendAdmissionLeaveStress drives several senders per agent concurrently
// with that agent's leave, under -race, and checks the ORDER the WAL records:
// no message from an agent may be committed after that agent's tombstone, and
// every acknowledged message must be committed.
func TestSendAdmissionLeaveStress(t *testing.T) {
	const (
		agents     = 12
		sendersPer = 4
		maxSends   = 40
	)
	names := []string{"sink"}
	for i := 0; i < agents; i++ {
		names = append(names, fmt.Sprintf("src%d", i))
	}
	b := openAuth11Bus(t, t.TempDir(), nil, names...)
	sink := agentID(t, testBusID, "sink")

	var (
		mu       sync.Mutex
		accepted = map[string]string{} // message id -> sender
		failures []string
	)
	fail := func(format string, args ...any) {
		mu.Lock()
		failures = append(failures, fmt.Sprintf(format, args...))
		mu.Unlock()
	}

	var wg sync.WaitGroup
	for a := 1; a <= agents; a++ {
		sender := agentID(t, testBusID, names[a])
		firstOK := make(chan struct{})
		var once sync.Once

		wg.Add(1)
		go func() {
			defer wg.Done()
			<-firstOK
			if _, err := b.roster.Remove(sender, auth11Time.Add(time.Minute)); err != nil {
				fail("Remove(%s): %v", sender, err)
			}
		}()

		for g := 0; g < sendersPer; g++ {
			wg.Add(1)
			go func(a, g int) {
				defer wg.Done()
				defer once.Do(func() { close(firstOK) }) // never strand the leaver
				for i := 0; i < maxSends; i++ {
					key := fmt.Sprintf("stress-%d-%d-%d", a, g, i)
					var sm hub.SignedMint
					if m, err := b.h.Mint(hub.MintRequest{Sender: sender, Op: "send", IdempotencyKey: key}); err == nil {
						sm = hub.SignedMint{MessageID: m.MessageID, Seq: m.Seq, TimestampUnixMilli: fixtureTimestampMs, Signature: fixtureSignature()}
					}
					res, err := b.h.Send(hub.SendRequest{Sender: sender, To: sink, Body: []byte("stress"), IdempotencyKey: key, SignedMint: sm})
					if err != nil {
						if !errors.Is(err, hub.ErrUnknownSender) {
							fail("send %s from %s: unexpected error %v", key, sender, err)
						}
						return
					}
					mu.Lock()
					accepted[res.MessageID] = sender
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

	for a := 1; a <= agents; a++ {
		sender := agentID(t, testBusID, names[a])
		tomb := tombstoneIndex(t, b.lg.Path(), sender)
		if tomb == 0 {
			t.Errorf("%s never left; the stress run tested nothing for it", sender)
			continue
		}
		for id, at := range committedMessagesFrom(t, b.lg.Path(), sender) {
			if at > tomb {
				t.Errorf("message %s from %s is committed at WAL index %d, AFTER that agent's leave tombstone at %d (AUTH-11)", id, sender, at, tomb)
			}
		}
	}
	all := map[string]bool{}
	for a := 1; a <= agents; a++ {
		for id := range committedMessagesFrom(t, b.lg.Path(), agentID(t, testBusID, names[a])) {
			all[id] = true
		}
	}
	for id, sender := range accepted {
		if !all[id] {
			t.Errorf("message %s from %s was acknowledged but is not committed (invariant 4)", id, sender)
		}
	}
	if len(accepted) == 0 {
		t.Fatal("no send was accepted; the stress run tested nothing")
	}
}

// ---------------------------------------------------------------------------
// Crash injection: the refusal path writes a PREPARE and then an ABORT. A kill
// between the two leaves a dangling prepare, and recovery must discard it — the
// refused message must never be recovered as accepted.
// ---------------------------------------------------------------------------

const envAuth11CrashDir = "AGENT_BUS_AUTH11_CRASH_DIR"

// TestSendAdmissionRefusalCrashChild is the child half. It SKIPS in a normal
// run. It runs the sender-leaves race and SIGKILLs itself inside the admission
// re-check — i.e. with the send's prepare already fsynced and before the abort
// is written.
func TestSendAdmissionRefusalCrashChild(t *testing.T) {
	dir := os.Getenv(envAuth11CrashDir)
	if dir == "" {
		t.Skip("not an AUTH-11 crash child: " + envAuth11CrashDir + " is unset")
	}
	alpha := agentID(t, testBusID, "alpha")
	var armed atomic.Bool
	b := openAuth11Bus(t, dir, func(id string) {
		if id == alpha && armed.Load() {
			_ = syscall.Kill(syscall.Getpid(), syscall.SIGKILL)
			select {} // never returns; the signal is fatal
		}
	}, "alpha", "beta")
	beta := agentID(t, testBusID, "beta")

	mint := mintFor(t, b.h, alpha, "send", "auth11-crash")
	b.park.armed.Store(true)
	done := make(chan error, 1)
	go func() {
		_, err := b.h.Send(hub.SendRequest{Sender: alpha, To: beta, Body: []byte("racing a leave"), IdempotencyKey: "auth11-crash", SignedMint: mint})
		done <- err
	}()
	<-b.park.parked
	if removed, err := b.roster.Remove(alpha, auth11Time.Add(time.Minute)); err != nil || !removed {
		t.Fatalf("child: Remove = (%v, %v)", removed, err)
	}
	armed.Store(true)
	close(b.park.release)
	err := <-done
	// Reaching here means no admission re-check read the roster after the leave:
	// the pre-AUTH-11 code. Exit normally so the parent reports it.
	t.Logf("child: the send returned %v without re-checking the roster under the log lock", err)
}

func TestSendAdmissionRefusalCrash(t *testing.T) {
	dir := t.TempDir()

	self, err := os.Executable()
	if err != nil {
		self = os.Args[0]
	}
	cmd := exec.Command(self, "-test.run=^TestSendAdmissionRefusalCrashChild$", "-test.v")
	cmd.Env = append(os.Environ(), envAuth11CrashDir+"="+dir)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("crash child: Run returned %v, want a SIGKILLed child; the admission re-check never ran under the log lock\n--- child output ---\n%s", err, out)
	}
	ws, ok := ee.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
		t.Fatalf("crash child did not die on SIGKILL (status %v); the crash was never injected\n--- child output ---\n%s", ee, out)
	}

	alpha := agentID(t, testBusID, "alpha")
	beta := agentID(t, testBusID, "beta")

	// Recovery: the prepare is dangling (no commit, no abort) and is discarded.
	rec, err := wal.Replay(filepath.Join(dir, wal.WALFileName), func(wal.Committed) error { return nil })
	if err != nil {
		t.Fatalf("wal.Replay: %v", err)
	}
	if len(rec.Dangling) != 1 {
		t.Fatalf("recovery found %d dangling prepares, want exactly 1 (the refused send's, killed before its abort)", len(rec.Dangling))
	}

	b := openAuth11Bus(t, dir, nil, "gamma")
	if got := committedMessagesFrom(t, b.lg.Path(), alpha); len(got) != 0 {
		t.Fatalf("after the crash, the WAL holds committed message(s) from %s, which left before the send was admitted: %v", alpha, got)
	}
	if _, ok := b.roster.Get(alpha); ok {
		t.Fatalf("%s is back on the roster after recovery; its leave was acknowledged before the crash", alpha)
	}
	if ids := historyIDs(t, b.h, beta); len(ids) != 0 {
		t.Fatalf("after recovery the recipient can read %v from the refused send", ids)
	}
	// The bus still writes: a send from the remaining agent is accepted.
	if _, err := mintedSend(t, b.h, hub.SendRequest{Sender: beta, To: agentID(t, testBusID, "gamma"), Body: []byte("after recovery"), IdempotencyKey: "auth11-after"}); err != nil {
		t.Fatalf("a send after recovery returned %v, want success", err)
	}
}
