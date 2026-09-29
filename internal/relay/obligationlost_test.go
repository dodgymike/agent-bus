package relay

// ACK-8-FU-D2-OBLIGATIONLOST: Resume's abandon arm reports each durably
// abandoned onward obligation through ForwarderOptions.OnObligationLost, so the
// wiring can tell the SENDER undeliverable/obligation_lost.
//
// What is asserted here is the relay half only: WHEN the hook fires (after the
// abandoned tombstone is durable, never before, never on an arm that leaves the
// job owed) and HOW OFTEN (once per loss, including across a restart). What the
// wiring does with the event is asserted in cmd/agent-bus.

import (
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/dodgymike/agent-bus/internal/logging"
)

// olRecorder collects hook calls and, at the moment of each call, what the
// outbox durably says about that job — so "fired after the tombstone" is
// observed rather than inferred.
type olRecorder struct {
	ob *Outbox

	mu          sync.Mutex
	events      []ObligationLost
	stateAtCall []OutboxState
}

func (r *olRecorder) hook(ev ObligationLost) {
	st := OutboxState(0)
	if r.ob != nil {
		if rec, ok := r.ob.Lookup(ev.JobID); ok {
			st = rec.State
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	r.stateAtCall = append(r.stateAtCall, st)
}

func (r *olRecorder) snapshot() ([]ObligationLost, []OutboxState) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]ObligationLost(nil), r.events...), append([]OutboxState(nil), r.stateAtCall...)
}

// olForwarder builds a durable forwarder over ob whose RecoverMessage is the
// supplied function and whose peer resolves to srvURL (or to nothing).
func olForwarder(t *testing.T, ob *Outbox, recover func(string) (RelayedMessage, bool, error), routable bool, rec *olRecorder) *Forwarder {
	t.Helper()
	srv, _ := fwdCountingPeer(t, http.StatusOK)
	reg, err := NewRegistry(RegistryOptions{BusID: fwdCrashLocalBus})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	cli, err := NewClient(ClientConfig{BusID: fwdCrashLocalBus, LocalRoster: func() []string { return nil }, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	fwd, err := NewForwarder(ForwarderOptions{
		BusID:    fwdCrashLocalBus,
		Registry: reg,
		Client:   cli,
		PeerBaseURL: func(busID string) (string, bool) {
			if !routable || busID != fwdCrashPeerBus {
				return "", false
			}
			return srv.URL, true
		},
		Outbox:           ob,
		RecoverMessage:   recover,
		OnObligationLost: rec.hook,
		Logger:           logging.New(&obLogSink{}, logging.LevelDebug),
	})
	if err != nil {
		t.Fatalf("NewForwarder: %v", err)
	}
	return fwd
}

func olSeed(t *testing.T, ob *Outbox, msg RelayedMessage) string {
	t.Helper()
	if _, err := ob.Enqueue(OutboxJob{
		PeerBusID:       fwdCrashPeerBus,
		OriginMessageID: msg.OriginMessageID,
		Size:            len(msg.Body),
		ContentSHA256:   msg.ContentSHA256,
	}); err != nil {
		t.Fatalf("seeding the pending job: %v", err)
	}
	return DeriveJobID(fwdCrashPeerBus, msg.OriginMessageID)
}

// errNoAttestation stands in for recoverRelayEnvelope's refusal of a relayed
// message whose durable record carries no origin attestation (the pre-RELAY-48
// record, the case §14 D2 was written about).
var errNoAttestation = errors.New("the durable record carries NO origin attestation, so no envelope the next hop could verify can be rebuilt")

// TestObligationLostResumeReportsADurablyAbandonedJobOnceAcrossRestart covers
// (a)'s relay half and (b): a job Resume abandons is reported exactly once,
// only after its tombstone is durable, and a restart over the same data
// directory reports nothing — the tombstone retires the job from Pending.
func TestObligationLostResumeReportsADurablyAbandonedJobOnceAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	msg := fwdCrashMessage()

	ob, lg := fwdOpenOutbox(t, dir)
	wantJob := olSeed(t, ob, msg)

	rec := &olRecorder{ob: ob}
	fwd := olForwarder(t, ob, func(string) (RelayedMessage, bool, error) {
		return RelayedMessage{}, false, errNoAttestation
	}, true, rec)

	n, err := fwd.Resume()
	if err != nil || n != 0 {
		t.Fatalf("Resume = (%d, %v), want (0, nil): the only job cannot be rebuilt", n, err)
	}
	events, states := rec.snapshot()
	if len(events) != 1 {
		t.Fatalf("OnObligationLost fired %d times, want exactly 1 for one abandoned job: %+v", len(events), events)
	}
	want := ObligationLost{PeerBusID: fwdCrashPeerBus, OriginMessageID: msg.OriginMessageID, JobID: wantJob}
	if events[0] != want {
		t.Fatalf("OnObligationLost reported %+v, want %+v", events[0], want)
	}
	if states[0] != OutboxAbandoned {
		t.Fatalf("at the moment OnObligationLost fired the outbox record was %v, want abandoned: the loss must be durable before anyone is told (invariant 4)", states[0])
	}
	closeForwarder(t, fwd)
	if err := lg.Close(); err != nil {
		t.Fatalf("closing the log: %v", err)
	}

	// THE RESTART. Replay the same directory; the tombstone must retire the job.
	again, lg2 := fwdOpenOutbox(t, dir)
	defer func() { _ = lg2.Close() }()
	if got := obPendingIDs(again); len(got) != 0 {
		t.Fatalf("after a restart the pending set is %v, want empty: the abandoned tombstone must retire the job", got)
	}
	if r, ok := again.Lookup(wantJob); !ok || r.State != OutboxAbandoned {
		t.Fatalf("after a restart job %s is %+v (present=%v), want an ABANDONED tombstone", wantJob, r, ok)
	}
	rec2 := &olRecorder{ob: again}
	fwd2 := olForwarder(t, again, func(string) (RelayedMessage, bool, error) {
		return RelayedMessage{}, false, errNoAttestation
	}, true, rec2)
	defer closeForwarder(t, fwd2)
	if _, err := fwd2.Resume(); err != nil {
		t.Fatalf("second-start Resume: %v", err)
	}
	if ev, _ := rec2.snapshot(); len(ev) != 0 {
		t.Fatalf("the second start re-reported %+v; one loss must be reported once, or the origin sees a second NACK for it", ev)
	}
}

// TestObligationLostEveryResumeAbandonArmReports enumerates Resume's abandon
// arms: each is "a durably-accepted onward obligation abandoned at restart"
// (§5.2's definition of obligation_lost) and each must report.
func TestObligationLostEveryResumeAbandonArmReports(t *testing.T) {
	msg := fwdCrashMessage()
	looped := msg
	looped.BusPath = append([]string(nil), msg.BusPath...)
	looped.BusPath = append(looped.BusPath, fwdCrashPeerBus)
	mismatched := msg
	mismatched.ContentSHA256 = strings.Repeat("0", 64)

	cases := []struct {
		name    string
		recover func(string) (RelayedMessage, bool, error)
	}{
		{"message no longer retained", func(string) (RelayedMessage, bool, error) { return RelayedMessage{}, false, nil }},
		{"message unreadable or envelope unbuildable", func(string) (RelayedMessage, bool, error) { return RelayedMessage{}, false, errNoAttestation }},
		{"recovered content does not match the job", func(string) (RelayedMessage, bool, error) { return mismatched, true, nil }},
		{"the peer is now on the traversed path", func(string) (RelayedMessage, bool, error) { return looped, true, nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ob, err := NewOutbox(OutboxOptions{BusID: fwdCrashLocalBus, Durable: &obNullDurable{}, Logger: logging.New(&obLogSink{}, logging.LevelDebug)})
			if err != nil {
				t.Fatalf("NewOutbox: %v", err)
			}
			wantJob := olSeed(t, ob, msg)
			rec := &olRecorder{ob: ob}
			fwd := olForwarder(t, ob, tc.recover, true, rec)
			defer closeForwarder(t, fwd)
			if _, err := fwd.Resume(); err != nil {
				t.Fatalf("Resume: %v", err)
			}
			events, states := rec.snapshot()
			if len(events) != 1 || events[0].JobID != wantJob || states[0] != OutboxAbandoned {
				t.Fatalf("OnObligationLost = %+v (states %v), want exactly one report for %s after its abandoned tombstone", events, states, wantJob)
			}
		})
	}
}

// TestObligationLostNotReportedWhenNothingWasLost: the arms that leave a job
// OWED must not report, and neither may an abandon whose durable write failed
// (the record is still pending and the next start re-detects it).
func TestObligationLostNotReportedWhenNothingWasLost(t *testing.T) {
	msg := fwdCrashMessage()

	t.Run("no route: the job stays owed", func(t *testing.T) {
		ob, err := NewOutbox(OutboxOptions{BusID: fwdCrashLocalBus, Durable: &obNullDurable{}, Logger: logging.New(&obLogSink{}, logging.LevelDebug)})
		if err != nil {
			t.Fatalf("NewOutbox: %v", err)
		}
		wantJob := olSeed(t, ob, msg)
		rec := &olRecorder{ob: ob}
		fwd := olForwarder(t, ob, func(string) (RelayedMessage, bool, error) { return msg, true, nil }, false, rec)
		defer closeForwarder(t, fwd)
		if _, err := fwd.Resume(); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if ev, _ := rec.snapshot(); len(ev) != 0 {
			t.Fatalf("OnObligationLost fired %+v for a job that is still owed", ev)
		}
		if r, ok := ob.Lookup(wantJob); !ok || r.State != OutboxPending {
			t.Fatalf("job %s is %+v, want still pending", wantJob, r)
		}
	})

	t.Run("the abandon could not be written durably", func(t *testing.T) {
		d := &obNullDurable{}
		ob, err := NewOutbox(OutboxOptions{BusID: fwdCrashLocalBus, Durable: d, Logger: logging.New(&obLogSink{}, logging.LevelDebug)})
		if err != nil {
			t.Fatalf("NewOutbox: %v", err)
		}
		wantJob := olSeed(t, ob, msg)
		d.mu.Lock()
		d.err = errors.New("injected: the disk refused the abandoned tombstone")
		d.mu.Unlock()
		rec := &olRecorder{ob: ob}
		fwd := olForwarder(t, ob, func(string) (RelayedMessage, bool, error) {
			return RelayedMessage{}, false, errNoAttestation
		}, true, rec)
		defer closeForwarder(t, fwd)
		if _, err := fwd.Resume(); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		if ev, _ := rec.snapshot(); len(ev) != 0 {
			t.Fatalf("OnObligationLost fired %+v although the abandoned tombstone was never written; the record is still pending, the next start re-detects it, and reporting now would report one loss twice", ev)
		}
		if r, ok := ob.Lookup(wantJob); !ok || r.State != OutboxPending {
			t.Fatalf("job %s is %+v, want still pending after a failed durable settle", wantJob, r)
		}
	})
}
