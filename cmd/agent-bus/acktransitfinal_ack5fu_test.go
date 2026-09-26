package main

// ACK-5-FU-TRANSIT-503-IS-PERMANENT — THE PEER SURFACE'S FINAL SIGNAL, AND THE
// TOPOLOGY AGREEMENT THAT IS THE WHOLE POINT OF THE TASK.
//
// Before this task the SAME upstream verdict produced OPPOSITE client-visible
// answers, chosen by a hop count the client cannot see:
//
//	1 hop  (the recipient's bus peers directly with the origin)
//	       the origin's 409 -> an unclearable 503 + Retry-After, for ever;
//	2 hops (an intermediate sits in between)
//	       the origin's 409 -> the intermediate ABSORBED it and answered 200
//	       `accepted:true`, for an outcome the ORIGIN refused (§1.1's forbidden
//	       sentence).
//
// This file proves the fix at the peer surface, against the REAL
// relay.AckHandler over the REAL federation.settleAck: an intermediate whose
// upstream FINALLY refused now answers ITS OWN UNIFORM REFUSAL — byte-identical
// to the answer an ORIGIN bus gives for a pair it holds no row for. That is
// what makes the two topologies agree, and it is also what keeps the answer
// non-oracular: the collapse set that relay.ErrAckNotBound protects GROWS by
// three facts rather than splitting.
//
// The agent surface's half of the same signal is
// httpapi.TestAckTransitFinalSignalAgentSurface.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/relay"
	"github.com/dodgymike/agent-bus/internal/signing"
)

// atfObligations is §6.2's outbox binding, reduced to the one question
// relay.AckObligations asks. A job keyed DeriveJobID(peer, key) is a job THIS
// BUS DURABLY WROTE to that peer for that correlation key.
type atfObligations struct {
	jobs map[string]relay.OutboxRecord
}

func (o *atfObligations) Lookup(jobID string) (relay.OutboxRecord, bool) {
	r, ok := o.jobs[jobID]
	return r, ok
}

func (o *atfObligations) owe(peerBusID, correlationKey string) {
	id := relay.DeriveJobID(peerBusID, correlationKey)
	o.jobs[id] = relay.OutboxRecord{
		JobID:           id,
		PeerBusID:       peerBusID,
		OriginMessageID: correlationKey,
		State:           relay.OutboxPending,
	}
}

// atfRecipient lives on the ACKING PEER, which is what
// relay.AuthorizePeerAck's recipient binding requires: the outbox job is keyed
// on the recipient's HOME bus, so a frame naming a recipient whose home bus is
// not the authenticated peer is not covered by it
// (ACK-4-FU-RECIPIENT-BINDING). It is NOT ackFedRecipient, which lives on the
// local bus and would be refused by that binding before settleAck ever ran.
const atfRecipient = wiringPeerBus + ".bravo-1"

// atfMountPath is this fixture's OWN path for the peer ACK handler, and it is
// deliberately NOT relay.PeerAckPath. internal/relay's mount guard
// (TestRelayPeerRoutesAreMountedOnlyByTheGatedMountFile) fails any file outside
// internal/relay and internal/httpapi/peermount.go that so much as NAMES a peer
// route — a path can be registered from a file that never imports the package,
// so naming it is what the guard can see, and an anonymous mount would put an
// unauthenticated POST in front of the relay plane.
//
// Nothing is lost by using another path: ServeAuthenticated does not route on
// the path, and the peer principal is supplied here as a Go PARAMETER exactly as
// RequirePeerPrincipal supplies it in production. The real mount stays the one
// gated site's job.
const atfMountPath = "/acktransitfinal-peer-ack-under-test"

// atfWire is ONE client-visible answer, captured whole. Status, the stable
// error code and the RAW body bytes are all kept, because "byte-identical" is
// the property under test and a field-by-field comparison would miss a field
// somebody adds to one arm and not the other.
type atfWire struct {
	status      int
	contentType string
	retryAfter  string
	body        []byte
}

func (w atfWire) equal(other atfWire) bool {
	return w.status == other.status &&
		w.contentType == other.contentType &&
		w.retryAfter == other.retryAfter &&
		bytes.Equal(w.body, other.body)
}

func (w atfWire) String() string {
	return "status=" + http.StatusText(w.status) + "(" + itoa(w.status) + ") content-type=" + w.contentType +
		" retry-after=" + w.retryAfter + " body=" + string(w.body)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// atfRig mounts the REAL peer ACK route over the REAL federation.settleAck.
// Only the thing that DIALS (atSender) and the provenance lookup are doubles —
// everything that DECIDES is production code.
type atfRig struct {
	fed   *atFed
	srv   *httptest.Server
	conns atomic.Int64
}

func newATFRig(t *testing.T) *atfRig {
	t.Helper()
	f := newATFed(t, true)
	obligations := &atfObligations{jobs: map[string]relay.OutboxRecord{}}
	// BOTH keys are owed to the same peer: the binding rule is not what this
	// file is about, and an unbound frame would be refused before settleAck ran.
	obligations.owe(wiringPeerBus, atOriginKey)
	obligations.owe(wiringPeerBus, atForeignKey)

	handler, err := relay.NewAckHandler(relay.AckConfig{
		BusID:       wiringLocalBus,
		Obligations: obligations,
		Admit:       func(string) (func(), error) { return func() {}, nil },
		SettleAck:   f.fed.settleAck,
		Logger:      logging.New(f.logs, logging.LevelDebug),
	})
	if err != nil {
		t.Fatalf("relay.NewAckHandler: %v", err)
	}

	rig := &atfRig{fed: f}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// THE AUTHENTICATED PEER IS A GO PARAMETER, exactly as
		// RequirePeerPrincipal supplies it in production. Nothing in the frame
		// could name it.
		handler.ServeAuthenticated(w, r, wiringPeerBus)
	}))
	// http.StateNew counts SOCKETS OPENED. "Nobody was disconnected" is a fact
	// about a connection, not about a status code: Go's transport transparently
	// redials, so a route that hung up would pass a status-only test perfectly.
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateNew {
			rig.conns.Add(1)
		}
	}
	srv.Start()
	t.Cleanup(srv.Close)
	rig.srv = srv
	return rig
}

// post sends one valid, recipient-sourced ACK frame and captures the whole
// client-visible answer.
func (r *atfRig) post(t *testing.T, client *http.Client, key string) atfWire {
	t.Helper()
	frame := relay.PeerAckRequest{
		ProtocolVersion:    relay.AckWireVersion,
		CorrelationKey:     key,
		Recipient:          atfRecipient,
		Outcome:            relay.AckDelivered.String(),
		EmittedAtUnixMilli: 1_700_000_000_000,
		Attestation:        &relay.AckAttestationEnvelope{Signature: make([]byte, signing.SignatureSize)},
	}
	body, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("encoding the ack frame: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, r.srv.URL+atfMountPath, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("building the request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", atfMountPath, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, relay.MaxAckBytes+1))
	if err != nil {
		t.Fatalf("reading the response body: %v", err)
	}
	return atfWire{
		status:      resp.StatusCode,
		contentType: resp.Header.Get("Content-Type"),
		retryAfter:  resp.Header.Get("Retry-After"),
		body:        raw,
	}
}

// TestAckTransitFinalSignalPeerSurface is the peer half of
// ACK-5-FU-TRANSIT-503-IS-PERMANENT.
func TestAckTransitFinalSignalPeerSurface(t *testing.T) {
	// The three 409 CAUSES, as they ARRIVE at an intermediate: one status, and
	// three DIFFERENT upstream-chosen decorations around it. The decorations are
	// varied ON PURPOSE — if this bus ever echoed the upstream's endpoint or its
	// error code, these three would stop being byte-identical downstream and
	// this table would catch it. In production all three really do arrive as a
	// 409 CodeIdempotencyViolation, which is exactly why the test must not rely
	// on that to pass.
	causes := []struct {
		name string
		err  error
	}{
		{
			// §8.2's "(none)" row at the ORIGIN: no obligation binds that
			// recipient there, because the sender never named it.
			name: "no obligation binds that recipient at the origin",
			err:  &relay.PeerRefusedError{Endpoint: "https://origin-a.invalid/v1/peer/ack", StatusCode: http.StatusConflict, Code: relay.CodeIdempotencyViolation},
		},
		{
			// The row was swept by the 24h retention window at the origin.
			name: "the origin's row was swept by retention",
			err:  &relay.PeerRefusedError{Endpoint: "https://origin-b.invalid/v1/peer/ack", StatusCode: http.StatusConflict, Code: ""},
		},
		{
			// Invariant 10's SECOND case at the origin: a DIFFERENT terminal
			// already stands there and terminal is absorbing.
			name: "a conflicting terminal already stands at the origin",
			err:  &relay.PeerRefusedError{Endpoint: "https://origin-c.invalid/v1/peer/ack", StatusCode: http.StatusConflict, Code: "some-other-code"},
		},
	}

	// -----------------------------------------------------------------------
	t.Run("TOPOLOGY AGREEMENT: an intermediate answers what the ORIGIN answers", func(t *testing.T) {
		// THE BASELINE IS THE 1-HOP ANSWER. A bus that IS the origin of the key
		// and holds no row for the pair answers relay.ErrAckNotBound -> 409. In
		// a 1-hop chain that is literally the answer the recipient's bus gets
		// from its upstream.
		base := newATFRig(t)
		baseline := base.post(t, base.srv.Client(), atOriginKey)
		if baseline.status != http.StatusConflict {
			t.Fatalf("the ORIGIN's uniform refusal is %s, want 409. The rest of this test compares against it", baseline)
		}
		if base.fed.sender.count() != 0 {
			t.Errorf("the origin arm dialled %d times; it must refuse without contacting anybody", base.fed.sender.count())
		}

		// AND NOW THE 2-HOP ANSWER, for each of the three causes. Before this
		// task every one of these was 200 {"accepted":true,"duplicate":false} —
		// the intermediate ABSORBED the origin's 409 and told its downstream
		// peer `accepted` for an outcome the origin refused.
		for _, c := range causes {
			c := c
			t.Run(c.name, func(t *testing.T) {
				rig := newATFRig(t)
				rig.fed.sender.err = c.err
				got := rig.post(t, rig.srv.Client(), atForeignKey)
				if got.status == http.StatusOK {
					t.Fatalf("the intermediate answered 200 for an outcome the ORIGIN finally refused: %s. Telling a party `accepted` for an outcome nobody recorded is the one sentence this contract exists to prevent (§1.1)", got)
				}
				if !got.equal(baseline) {
					t.Errorf("the 2-hop answer is\n  %s\nand the 1-hop (origin) answer is\n  %s\nThe same upstream verdict must produce the SAME client-visible answer whatever the hop count — that asymmetry is what this task fixed, and it is also what keeps the answer non-oracular",
						got, baseline)
				}
				if got.retryAfter != "" {
					t.Errorf("a FINAL refusal carried Retry-After %q; it is not transient and no retry can clear it", got.retryAfter)
				}
				// THE HOP WAS ACTUALLY TAKEN. Without this the test would pass
				// against an implementation that refused before dialling, which
				// is a different (and wrong) bus.
				if rig.fed.sender.count() != 1 {
					t.Errorf("the upstream was dialled %d times, want 1", rig.fed.sender.count())
				}
			})
		}
	})

	// -----------------------------------------------------------------------
	t.Run("NON-ORACULAR: the three 409 causes are BYTE-IDENTICAL downstream", func(t *testing.T) {
		// This is the load-bearing proof of ruling 1. The three causes differ in
		// the endpoint that refused and in the error code that came back, and
		// the downstream peer must not be able to tell any of that — nor that an
		// upstream was involved at all, since the answer is this bus's own
		// no-row refusal.
		var answers []atfWire
		for _, c := range causes {
			rig := newATFRig(t)
			rig.fed.sender.err = c.err
			answers = append(answers, rig.post(t, rig.srv.Client(), atForeignKey))
		}
		for i := 1; i < len(answers); i++ {
			if !answers[i].equal(answers[0]) {
				t.Errorf("cause %q answered\n  %s\nand cause %q answered\n  %s\nDistinguishing them would let any bound peer probe whether the ORIGIN holds a row for a recipient it names — the uniform-answer property relay.ErrAckNotBound exists to protect",
					causes[i].name, answers[i], causes[0].name, answers[0])
			}
		}
		// AND THE OPERATOR CAN STILL TELL THEM APART (invariant 6). The hiding
		// is client-facing ONLY: the log names the settlement, the peer and the
		// upstream status, so a drop nobody can diagnose — the actual defect —
		// does not happen.
		rig := newATFRig(t)
		rig.fed.sender.err = causes[0].err
		rig.post(t, rig.srv.Client(), atForeignKey)
		logs := rig.fed.logs.String()
		if !strings.Contains(logs, "FINALLY REFUSED") {
			t.Errorf("the dropped settlement was not logged loudly:\n%s", logs)
		}
		if !strings.Contains(logs, atForeignKey) {
			t.Errorf("the log does not name WHICH settlement stopped:\n%s", logs)
		}
		if !strings.Contains(logs, "upstream_status") {
			t.Errorf("the log does not name the upstream status, so an operator cannot separate the causes:\n%s", logs)
		}
	})

	// -----------------------------------------------------------------------
	t.Run("a TRANSIENT failure is still 503 and still retriable", func(t *testing.T) {
		// THE REGRESSION GUARD. A genuinely transient failure, and every final
		// status that decided NOTHING about the frame (404 the upstream does not
		// serve the route, 403 the peering was removed, 400 the encoding
		// drifted), must stay "not now": all four are recoverable and a later
		// identical offer can succeed. Turning any of them FINAL would lose a
		// real terminal outcome outright rather than delaying it.
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"the upstream is down", errors.New("dial tcp: connect: connection refused")},
			{"the upstream is busy (503)", &relay.PeerRefusedError{Endpoint: "https://up.invalid", StatusCode: http.StatusServiceUnavailable, Code: relay.CodeUnavailable}},
			{"the upstream does not serve the route yet (404)", &relay.PeerRefusedError{Endpoint: "https://up.invalid", StatusCode: http.StatusNotFound}},
			{"the peering was removed at the upstream (403)", &relay.PeerRefusedError{Endpoint: "https://up.invalid", StatusCode: http.StatusForbidden}},
			{"the frame encoding has drifted (400)", &relay.PeerRefusedError{Endpoint: "https://up.invalid", StatusCode: http.StatusBadRequest}},
		} {
			rig := newATFRig(t)
			rig.fed.sender.err = tc.err
			got := rig.post(t, rig.srv.Client(), atForeignKey)
			if got.status != http.StatusServiceUnavailable {
				t.Errorf("%s: answered %s, want 503 CodeUnavailable — it is 'not now' and the downstream peer must re-offer the identical terminal outcome later", tc.name, got)
			}
			var body relay.ErrorBody
			if err := json.Unmarshal(got.body, &body); err != nil {
				t.Fatalf("%s: decoding %q: %v", tc.name, got.body, err)
			}
			if body.Error != relay.CodeUnavailable {
				t.Errorf("%s: code %q, want %q", tc.name, body.Error, relay.CodeUnavailable)
			}
			if (&relay.PeerRefusedError{StatusCode: got.status}).Retriable() != true {
				t.Errorf("%s: the answer is not retriable; the terminal outcome would be abandoned", tc.name)
			}
		}
	})

	// -----------------------------------------------------------------------
	t.Run("repeated retries of the FINAL answer do not disconnect (invariant 10)", func(t *testing.T) {
		// A downstream peer that keeps re-offering a finally-refused frame is
		// BUGGY, not hostile — and that link carries its entire roster's
		// traffic, so dropping it would punish every agent behind it. The
		// answer is refuse-and-log, every time, on the same socket.
		rig := newATFRig(t)
		rig.fed.sender.err = causes[0].err
		client := rig.srv.Client()
		first := rig.post(t, client, atForeignKey)
		for i := 0; i < 5; i++ {
			again := rig.post(t, client, atForeignKey)
			if !again.equal(first) {
				t.Fatalf("retry %d answered\n  %s\nand the first answered\n  %s\nA final answer must be stable", i+1, again, first)
			}
		}
		if got := rig.conns.Load(); got != 1 {
			t.Errorf("%d connections were opened for 6 requests, want 1. A new socket means the route hung up on a peer it merely refused, and Go's transport redials transparently so nothing else would show it", got)
		}
	})
}
