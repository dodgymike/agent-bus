package relay

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/idem"
)

// RELAY-22 / 48223968: the multi-principal relay abuse-control primitive.
//
// A relay link MULTIPLEXES AN ENTIRE PEER BUS'S ROSTER over one transport, so
// invariant 10's second disconnect question is answered NO for every relayed
// message. The primitive is per-ORIGIN-AGENT rate limiting keyed on the
// fully-qualified m.Sender: one abusive origin-agent is refused per-message
// (429, retriable, logged) while every OTHER agent behind the same peer keeps
// flowing and the shared transport stays up. This test proves all three, and is
// RED before the primitive exists (the "primitive disabled" arm is exactly the
// pre-fix behaviour: no per-origin rejection at all).

// originLimitHarness is a RelayHandler on a TLS test server backed by a REAL
// relay.Acceptor whose per-origin-agent limiter is configured by the caller, so
// the assertions exercise the shipped enforcement path end to end rather than a
// callback stub.
type originLimitHarness struct {
	remote *relayResponder
	local  *fakeLocalBus
}

// newOriginLimitHarness builds the harness with the given per-origin-agent
// limit. clock is fixed and never advances, so burst is exact and no refill
// muddies the count. localBus.alpha-1 is the enrolled recipient every fixture
// addresses, so a successful ingest is a durable write and a throttled one is
// not — the difference the test measures.
func newOriginLimitHarness(t *testing.T, limit OriginRateLimit) *originLimitHarness {
	t.Helper()
	clock := time.Unix(1_700_000_000, 0)
	local := &fakeLocalBus{
		rec:      &acceptRecorder{},
		enrolled: map[string]bool{localBus + ".alpha-1": true},
		acc:      LocalAcceptance{LocalMessageID: localBus + "-1", Outcome: idem.OutcomeNew},
	}
	acc, err := NewAcceptor(AcceptOptions{
		BusID:           localBus,
		Local:           local,
		OriginRateLimit: limit,
		Now:             func() time.Time { return clock },
	})
	if err != nil {
		t.Fatalf("NewAcceptor: %v", err)
	}
	remote := newRelayResponder(t, localBus, func(c *RelayConfig) {
		c.AcceptRelay = acc.Accept
	})
	return &originLimitHarness{remote: remote, local: local}
}

// relayFrom builds a signed relay envelope from sender with a distinct message
// id, addressed to the enrolled local recipient.
func relayFrom(sender string, seq int) RelayRequest {
	return relayFixture(func(r *RelayRequest) {
		r.Sender = sender
		r.MessageID = fmt.Sprintf("%s-%d", peerBus, seq)
	})
}

func TestMultiPrincipalAbusePrimitiveEnforced(t *testing.T) {
	const abuser = peerBus + ".beta-1"
	const busmate = peerBus + ".gamma-1"

	// RED-BEFORE: with the primitive DISABLED (the pre-fix state), an origin-agent
	// can drive an unbounded number of relayed messages through ingest — there is
	// no per-origin rejection, so every message is durably written. This arm is
	// the behaviour the primitive replaces; if it ever fails, the primitive has
	// been left on when it should be off, not the reverse.
	t.Run("primitive disabled: no per-origin rejection (pre-fix behaviour)", func(t *testing.T) {
		h := newOriginLimitHarness(t, OriginRateLimit{}) // zero value = disabled

		const flood = 6
		for i := 1; i <= flood; i++ {
			status, code, body := h.remote.postRelay(t, relayFrom(abuser, i))
			if status != http.StatusOK {
				t.Fatalf("message %d: status = %d code = %q, want 200 (no limiter is configured)", i, status, code)
			}
			if !body.Accepted {
				t.Fatalf("message %d: accepted = false, want true", i)
			}
		}
		if got := h.local.writes(); got != flood {
			t.Fatalf("durable writes = %d, want %d: with no limiter every message is written", got, flood)
		}
	})

	// GREEN-AFTER: with the primitive ENABLED, the abuser is throttled after its
	// burst, its bus-mate keeps flowing, and the transport is never dropped.
	t.Run("primitive enabled: one abuser throttled, bus-mate flows, transport up", func(t *testing.T) {
		const burst = 3
		h := newOriginLimitHarness(t, OriginRateLimit{PerSecond: 1, Burst: burst})

		// The abuser exhausts its burst: the first `burst` messages are accepted.
		for i := 1; i <= burst; i++ {
			status, code, body := h.remote.postRelay(t, relayFrom(abuser, i))
			if status != http.StatusOK || !body.Accepted {
				t.Fatalf("abuser message %d within burst: status = %d code = %q accepted = %v, want 200 accepted", i, status, code, body.Accepted)
			}
		}

		// The next abuser message is REJECTED per-message with 429 + the stable
		// code, and NOTHING was written for it. A 429 is a normal HTTP response,
		// not a dropped connection — the client read a full JSON body, which is
		// the transport-level evidence that the link was not torn down.
		status, code, _ := h.remote.postRelay(t, relayFrom(abuser, burst+1))
		if status != http.StatusTooManyRequests {
			t.Fatalf("abuser over-burst message: status = %d, want 429 (per-message reject, no disconnect)", status)
		}
		if code != CodeOriginRateLimited {
			t.Fatalf("abuser over-burst message: code = %q, want %q", code, CodeOriginRateLimited)
		}
		if got := h.local.writes(); got != burst {
			t.Fatalf("durable writes = %d, want %d: the throttled message must NOT be written", got, burst)
		}

		// 429 is RETRIABLE: the sending bus backs off and re-offers rather than
		// dropping the message or the link. This is the property that makes a
		// per-message refusal safe on a multi-principal transport.
		if !(&PeerRefusedError{StatusCode: http.StatusTooManyRequests}).Retriable() {
			t.Fatal("a 429 must be Retriable, or the sending bus would drop a merely-throttled message")
		}

		// COLLATERAL ISOLATION: a DIFFERENT origin-agent behind the SAME peer, over
		// the SAME transport, is unaffected — its own bucket is full. This is the
		// whole point of keying per origin-agent rather than per peer or per socket.
		status, code, body := h.remote.postRelay(t, relayFrom(busmate, burst+2))
		if status != http.StatusOK || !body.Accepted {
			t.Fatalf("bus-mate behind the same peer: status = %d code = %q accepted = %v, want 200 accepted — it must not be collateral to the abuser's throttle", status, code, body.Accepted)
		}
		if got := h.local.writes(); got != burst+1 {
			t.Fatalf("durable writes = %d, want %d: the bus-mate's message must be written", got, burst+1)
		}

		// And the transport keeps serving the abuser too: the handler answered a
		// status, it did not disconnect, so a later abuser request is served (and
		// still throttled) rather than failing at the connection.
		status, code, _ = h.remote.postRelay(t, relayFrom(abuser, burst+3))
		if status != http.StatusTooManyRequests || code != CodeOriginRateLimited {
			t.Fatalf("abuser after bus-mate: status = %d code = %q, want a served 429 — the link is up, the abuser is simply still throttled", status, code)
		}
	})
}

// TestOriginRateLimitAcceptStat pins that the acceptor counts per-origin
// refusals separately, so an operator can see one origin-agent flooding.
func TestOriginRateLimitAcceptStat(t *testing.T) {
	local := &fakeLocalBus{
		rec:      &acceptRecorder{},
		enrolled: map[string]bool{localBus + ".alpha-1": true},
		acc:      LocalAcceptance{LocalMessageID: localBus + "-1", Outcome: idem.OutcomeNew},
	}
	clock := time.Unix(1_700_000_000, 0)
	acc, err := NewAcceptor(AcceptOptions{
		BusID:           localBus,
		Local:           local,
		OriginRateLimit: OriginRateLimit{PerSecond: 1, Burst: 1},
		Now:             func() time.Time { return clock },
	})
	if err != nil {
		t.Fatalf("NewAcceptor: %v", err)
	}

	m := ingestForTest(t, func(r *RelayRequest) { r.Sender = peerBus + ".beta-1" })
	if _, err := acc.Accept(context.Background(), m); err != nil {
		t.Fatalf("first message: %v", err)
	}
	// Second immediate message from the same origin-agent is throttled.
	if _, err := acc.Accept(context.Background(), m); err == nil {
		t.Fatal("second message should be refused: burst is 1 and the clock is fixed")
	}
	if got := acc.Stats().OriginRateLimited; got != 1 {
		t.Fatalf("Stats().OriginRateLimited = %d, want 1", got)
	}
	if got := acc.Stats().Applied; got != 1 {
		t.Fatalf("Stats().Applied = %d, want 1", got)
	}
}
