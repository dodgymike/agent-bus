package main

// ACK-8-FU-D2-OBLIGATIONLOST, end to end across one backward hop.
//
// Topology: ORIGIN (egOriginBus) -> INTERMEDIATE (egLocalBus) -> DESTINATION
// (egPeerBusID). The intermediate holds a pending onward job to the destination
// for a relayed message whose durable record carries NO origin attestation (the
// record shape §14 D2 names), so Resume cannot rebuild the envelope and settles
// the job abandoned.
//
// Everything that DECIDES is production code: relay.Forwarder.Resume, the real
// recoverRelayEnvelope over a real store.Store, the emitter, the real ackTransit
// adapter and relay.BackPropagator, a real relay.Client posting over TLS, the
// origin's real relay.AckHandler (obligation binding, indirect arm) and the real
// federation.settleAck over a real ack.Store. The doubles are the durable
// outbox/ack writers (in-memory) and the origin's peer principal, which is a Go
// parameter here exactly as RequirePeerPrincipal supplies it in production.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/ack"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/relay"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

type olNullDurable struct{}

func (olNullDurable) Write(e wal.Entry) (wal.Committed, error) {
	return wal.Committed{PrepareIndex: 1, CommitIndex: 2, Entry: e}, nil
}

type olRig struct {
	key       string
	recipient string

	originAcks *ack.Store
	origin     *httptest.Server
	posts      atomic.Int64
	statuses   chan int

	fwd     *relay.Forwarder
	outbox  *relay.Outbox
	emitter *obligationLostEmitter
	logs    *atSink
}

func newOLRig(t *testing.T) *olRig {
	t.Helper()
	r := &olRig{
		key:       r48OriginMessageID(t),
		recipient: egAgentID(t, egPeerBusID, "gamma"),
		logs:      &atSink{},
		statuses:  make(chan int, 16),
	}
	log := logging.New(r.logs, logging.LevelDebug)
	sender := r48Sender(t)

	// ---- THE ORIGIN: the sender's row, in_flight, and the real peer route.
	r.originAcks = ack.NewStore(ack.Options{})
	if err := r.originAcks.Attach(ackNullDurable{}); err != nil {
		t.Fatalf("origin ack.Store.Attach: %v", err)
	}
	if err := r.originAcks.Accept(r.key, sender, r.recipient); err != nil {
		t.Fatalf("origin Accept: %v", err)
	}
	if err := r.originAcks.MarkInFlight(r.key, r.recipient); err != nil {
		t.Fatalf("origin MarkInFlight: %v", err)
	}
	originFed := &federation{busID: egOriginBus, acks: r.originAcks, log: log}
	// The origin's durable obligation: it wrote a job keyed on the RECIPIENT'S
	// home bus (Forwarder.targets / Registry.Route), and routes that bus via the
	// intermediate — so the acknowledgement arriving from the intermediate binds
	// through AuthorizePeerAckVia's INDIRECT arm, unchanged.
	obligations := &atfObligations{jobs: map[string]relay.OutboxRecord{}}
	obligations.owe(egPeerBusID, r.key)
	handler, err := relay.NewAckHandler(relay.AckConfig{
		BusID:       egOriginBus,
		Obligations: obligations,
		NextHopAddress: func(busID string) (string, bool) {
			if busID == egPeerBusID || busID == egLocalBus {
				return "https://intermediate.invalid", true
			}
			return "", false
		},
		Admit:     func(string) (func(), error) { return func() {}, nil },
		SettleAck: originFed.settleAck,
		Logger:    log,
	})
	if err != nil {
		t.Fatalf("relay.NewAckHandler: %v", err)
	}
	r.origin = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.posts.Add(1)
		rec := &statusRecorder{ResponseWriter: w}
		// The authenticated peer is the INTERMEDIATE, as a Go parameter.
		handler.ServeAuthenticated(rec, req, egLocalBus)
		r.statuses <- rec.status
	}))
	t.Cleanup(r.origin.Close)

	// ---- THE INTERMEDIATE: a retained relayed message with no attestation.
	st := store.New(store.Options{Logger: log})
	m, err := store.NewMessageWithBusPath(
		egLocalBus, sender, false, []string{r.recipient},
		3, time.Now().UTC(), r48Body, "ol-no-attestation", egTimestampMs, egSignature(),
		[]string{egOriginBus, egLocalBus},
	)
	if err != nil {
		t.Fatalf("store.NewMessageWithBusPath: %v", err)
	}
	if m, err = m.WithOriginMessageID(r.key); err != nil {
		t.Fatalf("WithOriginMessageID: %v", err)
	}
	m.Pos = 1
	if err := st.Append(m); err != nil {
		t.Fatalf("store.Append: %v", err)
	}

	r.outbox, err = relay.NewOutbox(relay.OutboxOptions{BusID: egLocalBus, Durable: olNullDurable{}, Logger: log})
	if err != nil {
		t.Fatalf("relay.NewOutbox: %v", err)
	}
	sum := sha256.Sum256(r48Body)
	if _, err := r.outbox.Enqueue(relay.OutboxJob{
		PeerBusID:       egPeerBusID,
		OriginMessageID: r.key,
		Size:            len(r48Body),
		ContentSHA256:   hex.EncodeToString(sum[:]),
	}); err != nil {
		t.Fatalf("seeding the pending onward job: %v", err)
	}

	cli, err := relay.NewClient(relay.ClientConfig{BusID: egLocalBus, LocalRoster: func() []string { return nil }, HTTPClient: r.origin.Client(), Logger: log})
	if err != nil {
		t.Fatalf("relay.NewClient: %v", err)
	}
	peerURL := func(busID string) (string, bool) {
		switch busID {
		case egOriginBus:
			return r.origin.URL, true
		case egPeerBusID:
			return "https://destination.invalid", true
		}
		return "", false
	}
	prop, err := relay.NewBackPropagator(relay.BackPropagatorConfig{BusID: egLocalBus, Sender: cli, PeerBaseURL: peerURL, Logger: log})
	if err != nil {
		t.Fatalf("relay.NewBackPropagator: %v", err)
	}
	at, err := newAckTransit(egLocalBus, func(k string) ([]string, bool) {
		p, ok := st.RelayProvenanceByOriginMessageID(k)
		return p.BusPath, ok
	}, prop, log)
	if err != nil {
		t.Fatalf("newAckTransit: %v", err)
	}

	r.emitter = newObligationLostEmitter(egLocalBus, func(k string) ([]string, bool) {
		p, ok := st.RelayProvenanceByOriginMessageID(k)
		return p.Recipients, ok
	}, log)
	r.emitter.transit = at.TransitAck
	r.emitter.delays = []time.Duration{0, 0}

	reg, err := relay.NewRegistry(relay.RegistryOptions{BusID: egLocalBus})
	if err != nil {
		t.Fatalf("relay.NewRegistry: %v", err)
	}
	r.fwd, err = relay.NewForwarder(relay.ForwarderOptions{
		BusID:       egLocalBus,
		Registry:    reg,
		Client:      cli,
		PeerBaseURL: peerURL,
		Outbox:      r.outbox,
		RecoverMessage: func(k string) (relay.RelayedMessage, bool, error) {
			return recoverRelayEnvelope(egLocalBus, st, nil, k)
		},
		OnObligationLost: r.emitter.record,
		Logger:           log,
	})
	if err != nil {
		t.Fatalf("relay.NewForwarder: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.fwd.Close(ctx)
	})
	return r
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func (r *olRig) originRow(t *testing.T) ack.Record {
	t.Helper()
	rec, ok := r.originAcks.Lookup(r.key, r.recipient)
	if !ok {
		t.Fatalf("the origin holds no row for (%s, %s)", r.key, r.recipient)
	}
	return rec
}

func (r *olRig) resumeAndEmit(t *testing.T) {
	t.Helper()
	if n, err := r.fwd.Resume(); err != nil || n != 0 {
		t.Fatalf("Resume = (%d, %v), want (0, nil): the only job cannot be rebuilt", n, err)
	}
	job := relay.DeriveJobID(egPeerBusID, r.key)
	if rec, ok := r.outbox.Lookup(job); !ok || rec.State != relay.OutboxAbandoned {
		t.Fatalf("the intermediate's job is %+v (present=%v), want ABANDONED", rec, ok)
	}
	r.emitter.emitAll(context.Background())
}

// TestObligationLostAtAnIntermediateSettlesTheOriginRow is (a): the sender's row
// at the origin becomes undeliverable / obligation_lost, attested peer_bus.
func TestObligationLostAtAnIntermediateSettlesTheOriginRow(t *testing.T) {
	r := newOLRig(t)
	if got := r.originRow(t).State; got != ack.StateInFlight {
		t.Fatalf("precondition: origin row is %s, want in_flight", got)
	}
	r.resumeAndEmit(t)

	got := r.originRow(t)
	if got.State != ack.StateUndeliverable || got.Class != ack.ClassObligationLost {
		t.Fatalf("origin row after the intermediate abandoned its onward hop at restart = %s/%s, want undeliverable/obligation_lost. Without D2 the sender reads in_flight until the 24h sweep and then unknown.\nlogs:\n%s", got.State, got.Class, r.logs.String())
	}
	if got.AttestedBy != ack.AttestedByPeerBus {
		t.Fatalf("origin row attested_by = %q, want %q: a bus-emitted outcome carries no recipient signature", got.AttestedBy, ack.AttestedByPeerBus)
	}
	if n := r.posts.Load(); n != 1 {
		t.Fatalf("the intermediate posted %d frames to the origin, want exactly 1", n)
	}
}

// TestObligationLostReEmissionIsAReplayNotAConflict is (b) at the wire: the same
// loss offered twice is invariant 10's first case — 200 both times, the row
// unchanged, nothing disconnected.
func TestObligationLostReEmissionIsAReplayNotAConflict(t *testing.T) {
	r := newOLRig(t)
	r.resumeAndEmit(t)
	first := r.originRow(t)

	r.emitter.record(relay.ObligationLost{PeerBusID: egPeerBusID, OriginMessageID: r.key, JobID: relay.DeriveJobID(egPeerBusID, r.key)})
	r.emitter.emitAll(context.Background())

	if n := r.posts.Load(); n != 2 {
		t.Fatalf("posts = %d, want 2", n)
	}
	for i := 0; i < 2; i++ {
		if s := <-r.statuses; s != http.StatusOK {
			t.Fatalf("emission %d answered %d, want 200: a byte-identical terminal is a legitimate retry", i+1, s)
		}
	}
	if again := r.originRow(t); again != first {
		t.Fatalf("the replay changed the origin row: %+v -> %+v", first, again)
	}
}

// TestObligationLostLosesToAnEarlierHorizonBounce is (c) at the wire: the origin's
// retry engine bounced the row horizon_expired first. The later obligation_lost
// is a different terminal: the origin answers its uniform 409, the intermediate
// treats that as FINAL (one post, no retry), and horizon_expired stands.
func TestObligationLostLosesToAnEarlierHorizonBounce(t *testing.T) {
	r := newOLRig(t)
	if err := r.originAcks.Settle(r.key, r.recipient, ack.StateUndeliverable, ack.ClassHorizonExpired, ack.AttestedByPeerBus); err != nil {
		t.Fatalf("the engine's bounce: %v", err)
	}
	r.resumeAndEmit(t)

	if n := r.posts.Load(); n != 1 {
		t.Fatalf("posts = %d, want exactly 1: a 409 is FINAL and must not be retried", n)
	}
	if s := <-r.statuses; s != http.StatusConflict {
		t.Fatalf("the origin answered %d, want 409 (reject and log, no disconnect)", s)
	}
	if got := r.originRow(t); got.Class != ack.ClassHorizonExpired {
		t.Fatalf("origin row class = %s, want horizon_expired: terminal is absorbing and the first terminal wins", got.Class)
	}
}

// TestObligationLostEmitterBranches covers the emitter's own decisions: the
// origin-local branch settles THIS bus's row directly, only recipients homed on
// the job's peer are touched, a retriable failure is retried a bounded number
// of times, and a 409 stops at once.
func TestObligationLostEmitterBranches(t *testing.T) {
	onPeer := egAgentID(t, egPeerBusID, "gamma")
	elsewhere := egAgentID(t, egOriginBus, "delta")
	localKey := egLocalBus + "-12"
	foreignKey := r48OriginMessageID(t)
	ev := func(key string) relay.ObligationLost {
		return relay.ObligationLost{PeerBusID: egPeerBusID, OriginMessageID: key, JobID: relay.DeriveJobID(egPeerBusID, key)}
	}
	recipients := func(string) ([]string, bool) { return []string{onPeer, elsewhere}, true }

	t.Run("this bus minted the key: its own row is settled, other recipients untouched", func(t *testing.T) {
		acks := ack.NewStore(ack.Options{})
		if err := acks.Attach(ackNullDurable{}); err != nil {
			t.Fatal(err)
		}
		sender := egAgentID(t, egLocalBus, "alpha")
		for _, r := range []string{onPeer, elsewhere} {
			if err := acks.Accept(localKey, sender, r); err != nil {
				t.Fatalf("Accept %s: %v", r, err)
			}
		}
		e := newObligationLostEmitter(egLocalBus, recipients, nil)
		e.settleLocal = acks.Settle
		e.transit = func(context.Context, relay.PeerAckRequest) error {
			t.Fatal("a key this bus minted must never be sent back to a peer")
			return nil
		}
		e.record(ev(localKey))
		e.emitAll(context.Background())

		if r, _ := acks.Lookup(localKey, onPeer); r.State != ack.StateUndeliverable || r.Class != ack.ClassObligationLost || r.AttestedBy != ack.AttestedByPeerBus {
			t.Fatalf("row for the recipient on the lost hop = %s/%s/%s, want undeliverable/obligation_lost/peer_bus", r.State, r.Class, r.AttestedBy)
		}
		if r, _ := acks.Lookup(localKey, elsewhere); r.State != ack.StateAccepted {
			t.Fatalf("row for a recipient NOT served by the lost job = %s, want accepted (untouched)", r.State)
		}
	})

	t.Run("a retriable failure is retried a bounded number of times", func(t *testing.T) {
		var calls int
		e := newObligationLostEmitter(egLocalBus, recipients, nil)
		e.delays = []time.Duration{0, 0, 0}
		e.transit = func(_ context.Context, f relay.PeerAckRequest) error {
			calls++
			if f.Outcome != "undeliverable" || f.Class != "obligation_lost" || f.Attestation != nil || f.Recipient != onPeer {
				t.Fatalf("frame = %+v, want undeliverable/obligation_lost for %s with no attestation", f, onPeer)
			}
			return &relay.PeerRefusedError{StatusCode: http.StatusServiceUnavailable}
		}
		e.record(ev(foreignKey))
		e.emitAll(context.Background())
		if calls != 4 {
			t.Fatalf("attempts = %d, want 4 (1 + 3 bounded retries)", calls)
		}
	})

	t.Run("a 409 is final", func(t *testing.T) {
		var calls int
		e := newObligationLostEmitter(egLocalBus, recipients, nil)
		e.delays = []time.Duration{0, 0, 0}
		e.transit = func(context.Context, relay.PeerAckRequest) error {
			calls++
			return &relay.PeerRefusedError{StatusCode: http.StatusConflict}
		}
		e.record(ev(foreignKey))
		e.emitAll(context.Background())
		if calls != 1 {
			t.Fatalf("attempts = %d, want 1: a 409 is FINAL", calls)
		}
	})

	t.Run("a message no longer retained emits nothing", func(t *testing.T) {
		e := newObligationLostEmitter(egLocalBus, func(string) ([]string, bool) { return nil, false }, nil)
		e.transit = func(context.Context, relay.PeerAckRequest) error {
			t.Fatal("nothing can be addressed for a message that is no longer retained")
			return nil
		}
		e.record(ev(foreignKey))
		e.emitAll(context.Background())
	})
}
