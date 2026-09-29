package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/ack"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// ACK-10: ACK/NACK compatibility, version negotiation and downgrade safety.
//
// TestAckVersionCompatibility is this task's proof. It covers BOTH halves of the
// versioned contract — the peer ACK frame (wire, relay-wire-version = 1) and the
// durable lifecycle record (on disk, ack-record-version = 1) — because the rule
// ACK-10 states is the same on both: an unknown version FAILS CLOSED and is
// logged, and a terminal record is never silently reinterpreted or discarded.
//
// It lives in internal/relay because the stored proof command runs this package;
// the on-disk cases drive internal/ack's exported surface, which relay already
// imports.
func TestAckVersionCompatibility(t *testing.T) {
	recipient := ackAgentID(t, ackPeerBus, "bravo")

	// -------------------------------------------------------------------
	// WIRE
	// -------------------------------------------------------------------

	wireCases := []struct {
		name string
		// body is the raw frame; build receives the key so each case has its own.
		build func(key string) string
		// wantStatus / wantCode are the answer; wantVersion is what the
		// settle seam must see when the frame is accepted.
		wantStatus  int
		wantCode    string
		wantVersion int
		// wantLog must appear in the operator log when the frame is refused.
		wantLog []string
	}{
		{
			name: "wire: the current version round-trips",
			build: func(key string) string {
				b, _ := json.Marshal(ackFrame(key, recipient))
				return string(b)
			},
			wantStatus:  http.StatusOK,
			wantVersion: AckWireVersion,
		},
		{
			name: "wire: an ABSENT version resolves to 1, as ACK-3 defines",
			build: func(key string) string {
				f := ackFrame(key, recipient)
				f.ProtocolVersion = 0
				b, _ := json.Marshal(f)
				return string(b)
			},
			wantStatus:  http.StatusOK,
			wantVersion: 1,
		},
		{
			name: "wire: an unknown FUTURE version fails closed and is logged",
			build: func(key string) string {
				f := ackFrame(key, recipient)
				f.ProtocolVersion = AckWireVersion + 1
				b, _ := json.Marshal(f)
				return string(b)
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeUnsupportedAckVersion,
			wantLog:    []string{"unsupported acknowledgement wire-protocol version", "version 2"},
		},
		{
			// RED BEFORE ACK-10: the strict decoder refused the new field first and
			// answered invalid_request, so the far-end operator was told the frame
			// was malformed rather than that a bus needs upgrading.
			name: "wire: a FUTURE version that ADDS a field still reaches its own code",
			build: func(key string) string {
				f := ackFrame(key, recipient)
				f.ProtocolVersion = AckWireVersion + 1
				b, _ := json.Marshal(f)
				return strings.Replace(string(b), `{`, `{"a_field_from_v2":{"x":1},`, 1)
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeUnsupportedAckVersion,
			wantLog:    []string{"unsupported acknowledgement wire-protocol version"},
		},
		{
			name: "wire: an unknown field at the CURRENT version is still invalid_request",
			build: func(key string) string {
				b, _ := json.Marshal(ackFrame(key, recipient))
				return strings.Replace(string(b), `{`, `{"surprise":1,`, 1)
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeInvalidRequest,
		},
		{
			name: "wire: a negative version is refused, never read as absent",
			build: func(key string) string {
				f := ackFrame(key, recipient)
				f.ProtocolVersion = -1
				b, _ := json.Marshal(f)
				return string(b)
			},
			wantStatus: http.StatusBadRequest,
			wantCode:   CodeUnsupportedAckVersion,
		},
	}
	for i, tc := range wireCases {
		tc := tc
		key := ackMessageID(t, uint64(1000+i))
		t.Run(tc.name, func(t *testing.T) {
			rig := newAckRig(t, nil)
			rig.table.owe(ackPeerBus, key)
			rec := rig.post(t, ackPeerBus, tc.build(key))
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d (%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus != http.StatusOK {
				if got := errorCodeOf(t, rec); got != tc.wantCode {
					t.Fatalf("code %q, want %q", got, tc.wantCode)
				}
				// FAIL CLOSED: nothing reached the settle seam — which is also where
				// a transit bus forwards — and no obligation was consulted, because
				// the version governs every field and is resolved first.
				if n := rig.settled.count(); n != 0 {
					t.Errorf("a refused frame reached the settle seam %d times", n)
				}
				if tc.wantCode == CodeUnsupportedAckVersion {
					if n := rig.table.lookups.Load(); n != 0 {
						t.Errorf("an unsupported version cost %d obligation lookups; it must be refused before any field is read", n)
					}
				}
				for _, want := range tc.wantLog {
					if !strings.Contains(rig.logs.String(), want) {
						t.Errorf("the refusal log does not mention %q:\n%s", want, rig.logs.String())
					}
				}
				return
			}
			got, ok := rig.settled.last()
			if !ok {
				t.Fatalf("an accepted frame never reached the settle seam")
			}
			if got.Ack.ProtocolVersion != tc.wantVersion {
				t.Errorf("resolved version %d, want %d", got.Ack.ProtocolVersion, tc.wantVersion)
			}
		})
	}

	t.Run("wire: a mixed-version chain defers; an upstream version refusal is NOT final", func(t *testing.T) {
		// Two hops: destination -> intermediate (new) -> origin (old). The old
		// origin answers the frame 400 unsupported_ack_version. The intermediate
		// must answer its downstream "not now" (503), not the FINAL 409: the
		// upstream decided nothing about the frame and an operator upgrade makes
		// a later identical offer succeed.
		upstream := &PeerRefusedError{Endpoint: "https://origin.invalid" + PeerAckPath, StatusCode: http.StatusBadRequest, Code: CodeUnsupportedAckVersion}
		if AckUpstreamFinallyRefused(upstream) {
			t.Fatalf("an upstream unsupported_ack_version refusal was classified FINAL; a mixed-version chain would permanently drop the outcome")
		}
	})

	// -------------------------------------------------------------------
	// ON DISK (ack.Record, record_version)
	// -------------------------------------------------------------------

	sender := ackAgentID(t, ackOriginBus, "alpha")
	now := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)

	encode := func(t *testing.T, r ack.Record) []byte {
		t.Helper()
		b, err := r.Encode()
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		return b
	}
	accepted := func(key string) ack.Record {
		return ack.Record{CorrelationKey: key, Recipient: recipient, Sender: sender, State: ack.StateAccepted, AcceptedAt: now}
	}
	// newer is what a binary one record_version ahead would leave behind: a
	// TERMINAL outcome, with a field this binary has never heard of.
	newer := func(key string, version int) []byte {
		return []byte(`{"record_version":` + itoa(version) + `,"correlation_key":"` + key + `","recipient":"` + recipient +
			`","sender":"` + sender + `","state":"delivered","attested_by":"peer_bus","accepted_at":"2026-09-26T12:00:00Z","settled_at":"2026-09-26T12:00:01Z","a_field_from_v2":"x"}`)
	}

	diskDecode := []struct {
		name    string
		body    func() []byte
		wantErr error // nil = decodes
		notErr  error // must NOT match
	}{
		{"disk: the current record_version round-trips", func() []byte { return encode(t, accepted(ackMessageID(t, 2001))) }, nil, nil},
		{"disk: an ABSENT record_version is damage, not version 1", func() []byte {
			return []byte(strings.Replace(string(encode(t, accepted(ackMessageID(t, 2002)))), `"record_version":1,`, ``, 1))
		}, ack.ErrInvalidRecord, ack.ErrUnsupportedRecordVersion},
		{"disk: record_version 0 is damage", func() []byte {
			return []byte(strings.Replace(string(encode(t, accepted(ackMessageID(t, 2003)))), `"record_version":1`, `"record_version":0`, 1))
		}, ack.ErrInvalidRecord, ack.ErrUnsupportedRecordVersion},
		// RED BEFORE ACK-10: the strict decoder failed on the new field first, so
		// the version was never read and the refusal was indistinguishable from
		// damage.
		{"disk: a FUTURE record_version that adds a field fails closed as a version refusal", func() []byte { return newer(ackMessageID(t, 2004), 2) }, ack.ErrUnsupportedRecordVersion, nil},
	}
	for _, tc := range diskDecode {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			body := tc.body()
			r, err := ack.DecodeRecord(body)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("DecodeRecord: %v", err)
				}
				if !strings.Contains(string(body), `"record_version":1`) {
					t.Errorf("the encoded record does not carry record_version 1: %s", body)
				}
				if again := encode(t, r); string(again) != string(body) {
					t.Errorf("round trip changed the bytes:\n got %s\nwant %s", again, body)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("DecodeRecord error = %v, want %v", err, tc.wantErr)
			}
			if tc.notErr != nil && errors.Is(err, tc.notErr) {
				t.Fatalf("DecodeRecord error = %v, must not be %v", err, tc.notErr)
			}
		})
	}

	t.Run("disk: a ROLLBACK holds a pair whose terminal was written by a newer binary", func(t *testing.T) {
		rig := newAckStoreRig(t, now)
		p := ackMessageID(t, 3001)
		q := ackMessageID(t, 3002)

		// Replay order: this binary accepted P and Q; the newer binary then
		// recorded P as DELIVERED in a record this binary cannot read.
		rig.apply(t, encode(t, accepted(p)))
		rig.apply(t, encode(t, accepted(q)))
		rig.apply(t, newer(p, 2))

		// Not reinterpreted: before ACK-10 P was still served as `accepted`.
		if r, ok := rig.st.Lookup(p, recipient); ok {
			t.Fatalf("the pair is served as %s after a newer-version terminal for it was replayed; a TERMINAL written by the newer binary has been reinterpreted as an open row", r.State)
		}
		// Never bounced: the retry engine drives from NonTerminal.
		for _, r := range rig.st.NonTerminal() {
			if r.CorrelationKey == p {
				t.Fatalf("the held pair is offered to the retry engine as non-terminal; it would be bounced horizon_expired")
			}
		}
		// Nothing written over it, and the refusal is retriable (not ErrNoRecord,
		// which a peer is answered as a FINAL 409).
		for name, err := range map[string]error{
			"Settle":       rig.st.Settle(p, recipient, ack.StateRefused, ack.ClassRecipientRefusedPolicy, ack.AttestedByPeerBus),
			"MarkInFlight": rig.st.MarkInFlight(p, recipient),
			"Accept":       rig.st.Accept(p, sender, recipient),
		} {
			if !errors.Is(err, ack.ErrHeldByNewerRecord) {
				t.Errorf("%s on a held pair = %v, want ErrHeldByNewerRecord", name, err)
			}
			if errors.Is(err, ack.ErrNoRecord) {
				t.Errorf("%s on a held pair answered ErrNoRecord, which a peer receives as a FINAL refusal", name)
			}
		}
		if n := rig.writes(); n != 0 {
			t.Fatalf("%d records were written for a held pair; nothing may sit on top of a record this binary cannot read", n)
		}
		// A later record this binary CAN read, for the held pair, is not applied.
		settled := accepted(p)
		settled.State, settled.Class, settled.AttestedBy, settled.SettledAt = ack.StateUndeliverable, ack.ClassHorizonExpired, ack.AttestedByPeerBus, now
		rig.apply(t, encode(t, settled))
		if r, ok := rig.st.Lookup(p, recipient); ok {
			t.Fatalf("a version-1 record applied on top of a held pair: %s", r.State)
		}
		// Loud and specific (invariant 6).
		for _, want := range []string{"ROLLBACK DETECTED", "record_version=2", "withdrawn_state=accepted", p} {
			if !strings.Contains(rig.logs.String(), want) {
				t.Errorf("the hold is not logged with %q:\n%s", want, rig.logs.String())
			}
		}
		// Every other pair is untouched.
		if r, ok := rig.st.Lookup(q, recipient); !ok || r.State != ack.StateAccepted {
			t.Errorf("an unrelated pair is (%v, %v), want accepted", r.State, ok)
		}

		// THE REAL RETRY ENGINE, past its horizon, does NOT bounce the held pair.
		// Q is the control: it is still open, so the same tick MUST bounce it,
		// which proves the engine ran rather than did nothing.
		eng, err := ack.NewAckRetryEngine(rig.st, nil, ack.RetryConfig{
			BusID: ackOriginBus, Horizon: time.Hour, Now: rig.now,
			Logger: logging.New(rig.logs, logging.LevelDebug),
		})
		if err != nil {
			t.Fatalf("NewAckRetryEngine: %v", err)
		}
		rig.advance(2 * time.Hour)
		eng.Tick(rig.now())
		if r, ok := rig.st.Lookup(q, recipient); !ok || r.State != ack.StateUndeliverable || r.Class != ack.ClassHorizonExpired {
			t.Fatalf("control pair after the horizon is (%v, %v); the engine did not run, so the held-pair assertion below proves nothing", r.State, ok)
		}
		if r, ok := rig.st.Lookup(p, recipient); ok {
			t.Fatalf("the retry engine re-created or bounced the held pair: %s", r.State)
		}
		writesAfterBounce := rig.writes()

		// A LATE PEER ACK for the held pair, through the real peer route with a
		// SettleAck that calls the real store the way federation.settleAck's
		// default arm does, is answered 503 not-now and re-settles nothing.
		peer := newAckRig(t, func(c *AckConfig) {
			c.SettleAck = func(_ context.Context, s SettledAck) (AckSettlement, error) {
				return AckSettlement{}, rig.st.Settle(s.Ack.CorrelationKey, s.Ack.Recipient, s.Ack.Outcome, s.Ack.Class, ack.AttestedByPeerBus)
			}
		})
		peer.table.owe(ackPeerBus, p)
		lateFrame := ackFrame(p, recipient)
		lateFrame.Outcome, lateFrame.Class, lateFrame.Attestation = AckUndeliverable.String(), AckNoRoute.String(), nil
		if rec := peer.post(t, ackPeerBus, lateFrame); rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("a late peer ack for a held pair got %d (%s), want 503 not-now: 409 would be FINAL and 200 would mean it was re-settled", rec.Code, rec.Body.String())
		}
		if n := rig.writes(); n != writesAfterBounce {
			t.Fatalf("a late peer ack for a held pair wrote %d record(s)", n-writesAfterBounce)
		}
		if r, ok := rig.st.Lookup(p, recipient); ok {
			t.Fatalf("a late peer ack re-settled the held pair as %s", r.State)
		}
		// The hold is bounded by one retention window.
		rig.advance(ack.Retention)
		if err := rig.st.Settle(p, recipient, ack.StateDelivered, "", ack.AttestedByPeerBus); !errors.Is(err, ack.ErrNoRecord) {
			t.Errorf("after one retention window the hold should lapse (ErrNoRecord), got %v", err)
		}
	})

	t.Run("disk: a DAMAGED record (no or zero record_version, or garbage) is discarded loudly and holds nothing", func(t *testing.T) {
		// Invariant 6: the damage path must stay LOUD. It is distinct from the
		// rollback path — damage is discarded, a newer version is held — and
		// neither may be silent.
		p := ackMessageID(t, 3201)
		good := string(encode(t, accepted(p)))
		for name, body := range map[string]string{
			"absent version": strings.Replace(good, `"record_version":1,`, ``, 1),
			"version 0":      strings.Replace(good, `"record_version":1`, `"record_version":0`, 1),
			"garbage":        `{"record_version":`,
		} {
			rig := newAckStoreRig(t, now)
			rig.apply(t, []byte(body)) // apply fails the test if Apply returns an error (log poisoned)
			if !strings.Contains(rig.logs.String(), "DISCARDING a delivery lifecycle record that could not be decoded") {
				t.Errorf("%s: the discard was not logged:\n%s", name, rig.logs.String())
			}
			if strings.Contains(rig.logs.String(), "ROLLBACK DETECTED") {
				t.Errorf("%s: damage was reported as a rollback", name)
			}
			if err := rig.st.Accept(p, sender, recipient); err != nil {
				t.Errorf("%s: damage held the pair or broke the table: %v", name, err)
			}
		}
	})

	t.Run("disk: a newer record with a malformed identity envelope is discarded loudly", func(t *testing.T) {
		rig := newAckStoreRig(t, now)
		p := ackMessageID(t, 3101)
		rig.apply(t, encode(t, accepted(p)))
		rig.apply(t, []byte(`{"record_version":2,"correlation_key":"not a key","recipient":"`+recipient+`"}`))
		if !strings.Contains(rig.logs.String(), "identity envelope") {
			t.Errorf("a newer record with no usable identity was not logged as such:\n%s", rig.logs.String())
		}
		if _, ok := rig.st.Lookup(p, recipient); !ok {
			t.Errorf("an unidentifiable record withdrew an unrelated pair")
		}
	})
}

// ackStoreRig is an ack.Store with a counting durable log and a movable clock.
type ackStoreRig struct {
	st   *ack.Store
	logs *ackSink

	mu    sync.Mutex
	clock time.Time
	n     int
	index uint64
}

func newAckStoreRig(t *testing.T, start time.Time) *ackStoreRig {
	t.Helper()
	rig := &ackStoreRig{logs: &ackSink{}, clock: start}
	rig.st = ack.NewStore(ack.Options{
		Logger: logging.New(rig.logs, logging.LevelDebug),
		Now:    rig.now,
	})
	if err := rig.st.Attach(rig); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	return rig
}

func (r *ackStoreRig) now() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clock
}

func (r *ackStoreRig) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clock = r.clock.Add(d)
}

// Write is the DurableLog seam. It counts, and applies the entry the way
// wal.Log.Write does (synchronously, through the applier).
func (r *ackStoreRig) Write(e wal.Entry) (wal.Committed, error) {
	r.mu.Lock()
	r.n++
	r.index += 2
	c := wal.Committed{PrepareIndex: r.index - 1, CommitIndex: r.index, Entry: e}
	r.mu.Unlock()
	if err := r.st.Apply(c); err != nil {
		return wal.Committed{}, err
	}
	return c, nil
}

func (r *ackStoreRig) writes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// apply replays one committed record, as wal replay does.
func (r *ackStoreRig) apply(t *testing.T, body []byte) {
	t.Helper()
	r.mu.Lock()
	r.index += 2
	c := wal.Committed{PrepareIndex: r.index - 1, CommitIndex: r.index, Entry: wal.Entry{Kind: ack.RecordKind, Body: body}}
	r.mu.Unlock()
	if err := r.st.Apply(c); err != nil {
		t.Fatalf("Apply returned %v; an applier error poisons the log", err)
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}
