package main

// RELAY-56 — the relayed-recipient leave race must earn the SAME final 404 a
// relayed message to an already-departed recipient gets, not the generic
// retriable 503 default.
//
// relay.Acceptor.Accept's own roster pre-check (step 1) runs BEFORE the durable
// write and OUTSIDE the WAL's transaction lock, so it can pass and then lose a
// race: a local recipient can leave (POST /v1/leave) after that check and
// before the durable write commits. AUTH-11 (internal/hub/admission.go,
// recheckAdmission, commit 892e0c3) closes the durability hole by re-checking
// the roster a SECOND time, UNDER the WAL's transaction lock, inside
// hub.publish — but that re-check speaks the hub's own vocabulary and returns
// hub.ErrUnknownRecipient, not relay.ErrUnknownLocalRecipient.
// relay.Acceptor.Accept returns it VERBATIM, and relayhttp.go's post-callback
// switch tests ONLY the relay sentinel, so an unwrapped hub.ErrUnknownRecipient
// fell through to the generic retriable 503 default — telling the sending bus
// to retry a message that can NEVER be accepted, for its whole retry horizon,
// which is the exact amplification the final-404 design (RELAY-21) exists to
// prevent.
//
// The harness below reproduces AUTH-11's own park-and-release technique
// (internal/hub/sendleave_auth11_test.go) over the RELAY ingest path instead of
// the local send path: a real wal.Log, a real auth.WALRoster attached to it,
// and a hub writing through a parkingLog that parks ONE message write between
// the pre-check and the WAL's transaction lock. It drives the race through
// federation.acceptRelayFrom — the relay ingest's composition-root entry point,
// and the function this task's fix lives in — rather than through hub.Send.

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/relay"
	"github.com/dodgymike/agent-bus/internal/signing"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

var relay56Time = time.Date(2026, 10, 2, 9, 0, 0, 0, time.UTC)

// relay56ParkingLog parks ONE message write between publish's pre-check and
// the WAL's transaction lock — the identical technique and the identical
// window internal/hub/sendleave_auth11_test.go uses for the LOCAL send path,
// applied here to the RELAY ingest path. Parking happens BEFORE delegating, so
// the parked goroutine holds the hub's writeMu but NOT the WAL's transaction
// lock — a leave can commit while it is parked, which is the race.
type relay56ParkingLog struct {
	*wal.Log
	armed   atomic.Bool
	parked  chan struct{}
	release chan struct{}
}

func newRelay56ParkingLog(lg *wal.Log) *relay56ParkingLog {
	return &relay56ParkingLog{Log: lg, parked: make(chan struct{}), release: make(chan struct{})}
}

func (p *relay56ParkingLog) park(e wal.Entry) {
	if e.Kind == store.RecordKind && p.armed.CompareAndSwap(true, false) {
		close(p.parked)
		<-p.release
	}
}

// Write is the call the pre-AUTH-11 hub makes; Begin is the call the
// AUTH-11-fixed hub makes. Both park identically so the same harness drives
// either shape through the same window.
func (p *relay56ParkingLog) Write(e wal.Entry) (wal.Committed, error) {
	p.park(e)
	return p.Log.Write(e)
}

func (p *relay56ParkingLog) Begin(e wal.Entry) (*wal.Txn, error) {
	p.park(e)
	return p.Log.Begin(e)
}

// relay56RosterView is a LIVE read-through hub.RosterSource over a durable
// auth.WALRoster — cmd/agent-bus's own hubRoster, restated here because this
// test needs its own roster instance wired to its own parkingLog.
type relay56RosterView struct{ r *auth.WALRoster }

func (v relay56RosterView) Lookup(agentID string) (hub.Agent, bool) {
	e, ok := v.r.Get(agentID)
	if !ok {
		return hub.Agent{}, false
	}
	return hub.Agent{AgentID: e.AgentID, Name: e.Name, EnrolledAt: e.EnrolledAt}, true
}

func (v relay56RosterView) List() []hub.Agent {
	entries := v.r.List()
	out := make([]hub.Agent, 0, len(entries))
	for _, e := range entries {
		out = append(out, hub.Agent{AgentID: e.AgentID, Name: e.Name, EnrolledAt: e.EnrolledAt})
	}
	return out
}

// relay56Entry is the minimal storable roster entry for name on wiringLocalBus,
// with an auth key derived from the name so two agents never share one.
func relay56Entry(t *testing.T, name string) auth.RosterEntry {
	t.Helper()
	sum := sha256.Sum256([]byte("relay56-" + name))
	return auth.RosterEntry{
		AgentID:       localAgent(t, name),
		Name:          name,
		AuthPublicKey: ed25519.PublicKey(sum[:]),
		Epoch:         relay56Time,
		EnrolledAt:    relay56Time,
	}
}

// relay56Bus is the DESTINATION bus: one wal.Log, a durable auth roster as its
// applier, and a hub writing through a parkingLog over it.
type relay56Bus struct {
	lg     *wal.Log
	roster *auth.WALRoster
	park   *relay56ParkingLog
	h      *hub.Hub
}

func openRelay56Bus(t *testing.T, names ...string) *relay56Bus {
	t.Helper()
	dir := t.TempDir()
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
		if err := roster.Put(relay56Entry(t, name)); err != nil {
			t.Fatalf("enrolling %s durably: %v", name, err)
		}
	}
	park := newRelay56ParkingLog(lg)
	path := lg.Path()
	h, err := hub.Open(hub.Options{
		BusID:     wiringLocalBus,
		DataDir:   filepath.Dir(path),
		Durable:   park,
		Replay:    func(fn func(wal.Committed) error) (wal.Recovered, error) { return wal.Replay(path, fn) },
		NextIndex: lg.Recovered().NextIndex,
		Roster:    relay56RosterView{r: roster},
		Logger:    logging.New(io.Discard, logging.LevelError),
	})
	if err != nil {
		t.Fatalf("hub.Open: %v", err)
	}
	return &relay56Bus{lg: lg, roster: roster, park: park, h: h}
}

// relay56AcceptOutcome is the pair raceRelayIngestAgainstLeave hands back over
// its done channel.
type relay56AcceptOutcome struct {
	acc relay.RelayAcceptance
	err error
}

// raceRelayIngestAgainstLeave parks a relayed message naming `recipient` as its
// only recipient between relay.Acceptor.Accept's step-1 roster pre-check and
// the WAL's transaction lock, makes `leaver` leave DURABLY while it is parked
// (or does nothing if leaver is ""), releases it and returns
// acceptRelayFrom's outcome.
func raceRelayIngestAgainstLeave(t *testing.T, b *relay56Bus, fed *federation, recipient, leaver string) (relay.RelayAcceptance, error) {
	t.Helper()
	m := relayedTo(t, recipient, wiringPeerBus)
	// The hub checks the signature's LENGTH and the timestamp's POSITIVITY and
	// never verifies either — verification happens in internal/relay, before
	// the hub is reached (TestHubIngestReportsRetryOnASecondArrival takes the
	// same shortcut) — so a correctly sized, non-zero pair is all this seam
	// needs.
	m.TimestampUnixMilli = relay56Time.UnixMilli()
	m.Signature = make([]byte, signing.SignatureSize)
	b.park.armed.Store(true)

	done := make(chan relay56AcceptOutcome, 1)
	go func() {
		acc, err := fed.acceptRelayFrom(context.Background(), wiringPeerBus, m)
		done <- relay56AcceptOutcome{acc, err}
	}()

	select {
	case <-b.park.parked:
	case o := <-done:
		t.Fatalf("acceptRelayFrom returned (%+v, %v) without reaching the durable write; the race was never set up", o.acc, o.err)
	}

	if leaver != "" {
		// The leave runs to completion while the ingest is parked: its
		// tombstone is prepared, committed, fsynced and applied. When Remove
		// returns, the leave is acknowledged history — the instant
		// POST /v1/leave would answer 200.
		removed, err := b.roster.Remove(leaver, relay56Time.Add(time.Minute))
		if err != nil || !removed {
			t.Fatalf("Remove(%s) = (%v, %v), want (true, nil)", leaver, removed, err)
		}
	}
	close(b.park.release)
	o := <-done
	return o.acc, o.err
}

// relay56CommittedRecipients replays the WAL and returns the id of every
// COMMITTED message record naming `recipient` among its recipients.
func relay56CommittedRecipients(t *testing.T, path, recipient string) []string {
	t.Helper()
	var out []string
	if _, err := wal.Replay(path, func(c wal.Committed) error {
		if c.Entry.Kind != store.RecordKind {
			return nil
		}
		msg, err := store.Decode(c.Entry.Body)
		if err != nil {
			return nil
		}
		for _, r := range msg.Recipients {
			if r == recipient {
				out = append(out, msg.ID)
				break
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("wal.Replay(%s): %v", path, err)
	}
	return out
}

// TestRelayIngestRecipientLeaveRaceAnswersTheSameFinal404 is RELAY-56's proof.
//
// It builds the identical production shape AUTH-11 proved for the local send
// path — a hub writing through a parkingLog over a real WAL, with a durable
// auth.WALRoster as its roster source — but drives it through
// federation.acceptRelayFrom, the relay ingest's composition-root entry point,
// instead of hub.Send. A recipient leaving in the parked window must earn the
// SAME refusal a relayed message to an already-departed recipient gets:
// relay.ErrUnknownLocalRecipient, which relayhttp.go's (unchanged)
// post-callback switch answers with a FINAL 404 CodeUnknownRecipient rather
// than the retriable 503 default every other unclassified callback failure
// gets (see internal/relay/accept_relay21_test.go,
// TestAcceptRelayRefusesAnUnknownLocalRecipientThroughTheRealIngress, for that
// mapping proven over the real HTTP ingress). relay.Forwarder.retriable then
// reads that 404 as FINAL (internal/relay/client.go,
// (*PeerRefusedError).Retriable), which is what makes the SENDING bus's outbox
// job settle OutboxAbandoned — a terminal outcome — instead of being retried
// for the rest of its retry horizon (internal/relay/forward.go:1230).
func TestRelayIngestRecipientLeaveRaceAnswersTheSameFinal404(t *testing.T) {
	b := openRelay56Bus(t, "bravo")
	to := localAgent(t, "bravo")
	fed := newWiringFederation(t, hubIngest{h: b.h}, 0, 0)

	acc, err := raceRelayIngestAgainstLeave(t, b, fed, to, to)

	if err == nil {
		t.Fatalf("acceptRelayFrom = (%+v, nil), want a refusal: the recipient left before the durable write committed", acc)
	}
	// raceRelayIngestAgainstLeave already proves the race reached the DURABLE
	// WRITE (it t.Fatalf's otherwise, inside the select above): step 1's
	// pre-check passed and the parked write is what the leave raced. This text
	// check additionally pins WHICH refusal fired — admission.go's
	// recheckAdmission, under the WAL's transaction lock — rather than some
	// other failure. It is NOT `errors.Is(err, hub.ErrUnknownRecipient)`: the
	// FIX wraps the hub's sentinel in relay.ErrUnknownLocalRecipient with a
	// single %w (go.mod pins go1.19, which has no multi-%w Errorf), the same
	// trade-off relay.ErrPeerRejected's own wrapping already makes a few lines
	// above acceptRelayFrom — so once the fix is in place errors.Is against the
	// hub sentinel is no longer true BY DESIGN, and asserting it here would
	// make this test fail the moment the bug it exists to catch is fixed.
	if !strings.Contains(err.Error(), "nothing was committed") {
		t.Fatalf("acceptRelayFrom err = %v, want admission.go's recheckAdmission refusal (\"...nothing was committed\"); if this fails the race above refused for a different reason", err)
	}
	if !errors.Is(err, relay.ErrUnknownLocalRecipient) {
		t.Fatalf("acceptRelayFrom err = %v does NOT wrap relay.ErrUnknownLocalRecipient — relayhttp.go's post-callback switch tests only that sentinel, so this falls through to the generic retriable 503 default. The sending bus would retry a message that can NEVER be accepted, which is the exact amplification the final-404 design (RELAY-21) exists to prevent (RELAY-56)", err)
	}

	// Nothing was committed: the WAL-locked re-check's refusal is a PREPARE
	// resolved by an ABORT (admission.go), never a commit.
	if got := relay56CommittedRecipients(t, b.lg.Path(), to); len(got) != 0 {
		t.Fatalf("the WAL holds %d committed message(s) addressed to %s, who left before the ingest was admitted: %v", len(got), to, got)
	}

	t.Run("control_no_leave_parked_ingest_is_admitted", func(t *testing.T) {
		// Without this, the refusal above could pass because PARKING ITSELF
		// broke the ingest. The same park-and-release with no leave must
		// succeed.
		b2 := openRelay56Bus(t, "charlie")
		to2 := localAgent(t, "charlie")
		fed2 := newWiringFederation(t, hubIngest{h: b2.h}, 0, 0)

		acc2, err2 := raceRelayIngestAgainstLeave(t, b2, fed2, to2, "")
		if err2 != nil {
			t.Fatalf("a parked relay ingest with no leave returned %v, want success", err2)
		}
		if got := relay56CommittedRecipients(t, b2.lg.Path(), to2); len(got) != 1 || got[0] != acc2.LocalMessageID {
			t.Fatalf("committed recipients = %v, want exactly [%s]", got, acc2.LocalMessageID)
		}
	})
}
