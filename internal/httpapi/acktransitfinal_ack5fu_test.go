package httpapi_test

// ACK-5-FU-TRANSIT-503-IS-PERMANENT — THE AGENT SURFACE'S FINAL SIGNAL.
//
// ACK-5 answered EVERY transit failure 503 + Retry-After. That is right for a
// transient one and WRONG for a 409: a 409 means the hop above UNDERSTOOD the
// frame, consulted its own state and refused — no obligation binds that
// recipient, the row was swept, or a conflicting terminal already stands at the
// origin — and every one of those is PERMANENT. The recipient retried a
// condition that can never clear, for ever, and the only mitigation was a
// paragraph of documentation telling it to give up after "a handful" of
// attempts.
//
// The signal this file proves is §13.3's EXISTING uniform answer: 200,
// `accepted:false`, `state:"unknown"`, no Retry-After. It mints no vocabulary
// and needs no new exit code (§13.4 already maps `unknown` to ExitEmpty), and —
// the load-bearing part — it is BYTE-IDENTICAL to the four answers §13.3
// already collapses. A recipient learns "this will never succeed, stop" and
// never which of the three 409 causes applied, nor even that the failure came
// from upstream rather than from a swept row here.
//
// The peer surface's half, and the topology agreement that makes the two
// arrive at the same place, is main.TestAckTransitFinalSignalPeerSurface.

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/dodgymike/agent-bus/internal/ack"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/relay"
)

// atfAnswer is ONE client-visible answer, captured whole: the status line, the
// two headers that carry retry semantics, and the RAW body bytes.
//
// "Byte-identical" is the property under test, so the body is compared as BYTES
// and never field by field — a field-by-field comparison would miss a field
// somebody adds to one arm and not the other, which is exactly how a uniform
// answer acquires a distinguishing detail.
type atfAnswer struct {
	status      int
	contentType string
	retryAfter  string
	body        []byte
}

func (a atfAnswer) equal(b atfAnswer) bool {
	return a.status == b.status &&
		a.contentType == b.contentType &&
		a.retryAfter == b.retryAfter &&
		bytes.Equal(a.body, b.body)
}

func (a atfAnswer) String() string {
	return "status=" + itoaATF(a.status) + " content-type=" + a.contentType +
		" retry-after=" + a.retryAfter + " body=" + string(a.body)
}

func itoaATF(n int) string {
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

func atfRecord(rec *httptest.ResponseRecorder) atfAnswer {
	return atfAnswer{
		status:      rec.Code,
		contentType: rec.Header().Get("Content-Type"),
		retryAfter:  rec.Header().Get("Retry-After"),
		body:        append([]byte(nil), rec.Body.Bytes()...),
	}
}

// atfFinal409 is the three CAUSES as they arrive at the recipient's bus: one
// status, three DIFFERENT upstream-chosen decorations around it.
//
// The decorations are varied ON PURPOSE. In production all three really do
// arrive as a 409 carrying CodeIdempotencyViolation, so a test built from three
// identical errors would be byte-identical no matter what this route did with
// them — it would prove nothing. Varying the endpoint and the code makes the
// assertion bite: if this route ever echoed either, these three would stop
// matching.
var atfFinal409 = []struct {
	name string
	err  error
}{
	{
		// §8.2's "(none)" row at the ORIGIN: the sender never named that
		// recipient, so no obligation binds it there.
		name: "no obligation binds that recipient at the origin",
		err:  &relay.PeerRefusedError{Endpoint: "https://origin-a.invalid/v1/peer/ack", StatusCode: http.StatusConflict, Code: relay.CodeIdempotencyViolation},
	},
	{
		// The origin's row was swept by the 24h retention window.
		name: "the origin's row was swept by retention",
		err:  &relay.PeerRefusedError{Endpoint: "https://origin-b.invalid/v1/peer/ack", StatusCode: http.StatusConflict, Code: ""},
	},
	{
		// Invariant 10's SECOND case at the origin: a DIFFERENT terminal already
		// stands there, and terminal is absorbing.
		name: "a conflicting terminal already stands at the origin",
		err:  &relay.PeerRefusedError{Endpoint: "https://origin-c.invalid/v1/peer/ack", StatusCode: http.StatusConflict, Code: atUpstreamSecret},
	},
}

// TestAckTransitFinalSignalAgentSurface is the agent half of
// ACK-5-FU-TRANSIT-503-IS-PERMANENT.
func TestAckTransitFinalSignalAgentSurface(t *testing.T) {
	// -----------------------------------------------------------------------
	t.Run("a PERMANENT upstream 409 is FINAL, not a retriable 503", func(t *testing.T) {
		for _, c := range atfFinal409 {
			c := c
			t.Run(c.name, func(t *testing.T) {
				transit := &atFakeTransit{}
				transit.setErr(c.err)
				r := newATRig(t, transit)
				beta := enrolAndAuthenticate(t, r.srv, "beta")
				key := atIngestRelayed(t, r, 41, beta.id)

				rec := authed(t, r.srv, beta, http.MethodPost, httpapi.RouteAck, deliveredFrame(key, beta.id))
				got := atfRecord(rec)

				// BEFORE THIS TASK THIS WAS A 503 + Retry-After: 1, for a
				// condition no retry can ever clear.
				if got.status != http.StatusOK {
					t.Fatalf("a FINAL upstream refusal answered %s. It must not be a retriable 503: every retry fails identically, for ever, and the recipient has no way to learn that from the wire", got)
				}
				if got.retryAfter != "" {
					t.Errorf("the FINAL answer carried Retry-After %q. Dressing a permanent refusal as transient is how a client ends up in a retry loop that cannot end", got.retryAfter)
				}

				var body httpapi.AckResponseBody
				if err := json.Unmarshal(got.body, &body); err != nil {
					t.Fatalf("decoding %q: %v", got.body, err)
				}
				if body.Accepted {
					t.Errorf("the answer says accepted:true for an outcome NOBODY recorded. That is the one sentence this contract exists to prevent (§1.1)")
				}
				if body.State != httpapi.AckStateUnknown {
					t.Errorf("state = %q, want %q — §13.3's uniform answer, which the CLI already renders as \"the bus has nothing to record\" and exits 8 on", body.State, httpapi.AckStateUnknown)
				}

				// THE HOP WAS ACTUALLY TAKEN. Without this the subtest would
				// pass against a route that refused before forwarding, which is
				// a different and wrong bus.
				if transit.count() != 1 {
					t.Errorf("the transit seam was called %d times, want 1", transit.count())
				}
				// AND NOTHING WAS SETTLED LOCALLY. The destination row the
				// relayed ingest wrote is untouched: this bus never held the
				// settleable row and still does not.
				if row, ok := r.acks.Lookup(key, beta.id); !ok || row.State != ack.StateAccepted {
					t.Errorf("the FINAL answer changed the destination row to (%+v,%v), want STILL accepted", row, ok)
				}
				// THE UPSTREAM'S VERDICT IS NOT ECHOED (§13.3).
				if bytes.Contains(got.body, []byte(atUpstreamSecret)) {
					t.Errorf("the body echoed the upstream's own error code: %s", got.body)
				}
			})
		}
	})

	// -----------------------------------------------------------------------
	t.Run("NON-ORACULAR: the three causes, and a swept row, are BYTE-IDENTICAL", func(t *testing.T) {
		// THE LOAD-BEARING PROOF OF RULING 1. A recipient must learn "final,
		// stop" and nothing else — not which of the three 409 causes applied,
		// and not even that an upstream was involved, because the answer is the
		// SAME one this route gives for a pair it simply retains nothing for.
		var answers []atfAnswer
		for _, c := range atfFinal409 {
			transit := &atFakeTransit{}
			transit.setErr(c.err)
			r := newATRig(t, transit)
			beta := enrolAndAuthenticate(t, r.srv, "beta")
			key := atIngestRelayed(t, r, 51, beta.id)
			answers = append(answers, atfRecord(authed(t, r.srv, beta, http.MethodPost, httpapi.RouteAck, deliveredFrame(key, beta.id))))
		}
		for i := 1; i < len(answers); i++ {
			if !answers[i].equal(answers[0]) {
				t.Errorf("cause %q answered\n  %s\nand cause %q answered\n  %s\nTelling them apart would tell a recipient whether the ORIGIN holds a row for it — the uniform-answer property relay.ErrAckNotBound exists to protect, leaked to an agent",
					atfFinal409[i].name, answers[i], atfFinal409[0].name, answers[0])
			}
		}

		// AND IT IS THE SAME ANSWER AS §13.3's EXISTING FOUR. This is what makes
		// the collapse set GROW rather than split: a recipient cannot tell a
		// finally-refused relayed ack from an ack for a key that never existed.
		// Uniformity is a property of how many facts map to one answer, so a
		// larger set cannot weaken it.
		plain := &atFakeTransit{}
		r := newATRig(t, plain)
		beta := enrolAndAuthenticate(t, r.srv, "beta")
		unknown := atfRecord(authed(t, r.srv, beta, http.MethodPost, httpapi.RouteAck, deliveredFrame(msgTestBusID+"-999999", beta.id)))
		if !unknown.equal(answers[0]) {
			t.Errorf("the FINAL transit answer is\n  %s\nand §13.3's existing `unknown` answer is\n  %s\nThey must be byte-identical: a distinct answer for the transit case would split the recipient's view of the other four apart and re-open the message-existence oracle §13.3 closes",
				answers[0], unknown)
		}
		if plain.count() != 0 {
			t.Errorf("a key that names no message reached the transit seam %d times, want 0", plain.count())
		}
	})

	// -----------------------------------------------------------------------
	t.Run("a TRANSIENT failure is still 503 with Retry-After", func(t *testing.T) {
		// THE REGRESSION GUARD FOR RULING 1's OTHER HALF. A 4xx on any of these
		// would make the recipient ABANDON an acknowledgement that nothing
		// recorded — lost outright rather than delayed. 404, 403 and 400 are
		// FINAL statuses but the upstream decided NOTHING about the frame with
		// them (it does not serve the route, will not talk to us, could not
		// parse us), and all three are OPERATOR-recoverable, so a later
		// identical offer can genuinely succeed.
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"the upstream is down", errATUpstreamDown},
			{"the upstream is busy (503)", &relay.PeerRefusedError{Endpoint: "https://up.invalid", StatusCode: http.StatusServiceUnavailable, Code: relay.CodeUnavailable}},
			{"the upstream does not serve the route yet (404)", &relay.PeerRefusedError{Endpoint: "https://up.invalid", StatusCode: http.StatusNotFound}},
			{"the peering was removed at the upstream (403)", &relay.PeerRefusedError{Endpoint: "https://up.invalid", StatusCode: http.StatusForbidden}},
			{"the frame encoding has drifted (400)", &relay.PeerRefusedError{Endpoint: "https://up.invalid", StatusCode: http.StatusBadRequest}},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				transit := &atFakeTransit{}
				transit.setErr(tc.err)
				r := newATRig(t, transit)
				beta := enrolAndAuthenticate(t, r.srv, "beta")
				key := atIngestRelayed(t, r, 61, beta.id)

				got := atfRecord(authed(t, r.srv, beta, http.MethodPost, httpapi.RouteAck, deliveredFrame(key, beta.id)))
				if got.status != http.StatusServiceUnavailable {
					t.Fatalf("%s answered %s, want 503. It is 'not now' and the recipient must re-offer the identical outcome later", tc.name, got)
				}
				if got.retryAfter != "1" {
					t.Errorf("Retry-After = %q, want \"1\"", got.retryAfter)
				}
				if bytes.Contains(got.body, []byte(atUpstreamSecret)) {
					t.Errorf("the 503 body echoed the upstream's own error: %s", got.body)
				}
			})
		}
	})

	// -----------------------------------------------------------------------
	t.Run("repeated retries of the FINAL answer do NOT disconnect (invariant 10)", func(t *testing.T) {
		// A recipient that keeps retrying a final answer is BUGGY, not hostile:
		// it has a stale binary, or it is not reading the body. Dropping the
		// socket would destroy every other request it had pipelined there,
		// including its parked long-poll, and that connection does not carry one
		// principal's traffic. So: refuse, log, and keep the connection.
		//
		// A REAL SERVER, because "nobody was disconnected" is a fact about a
		// SOCKET and an httptest.ResponseRecorder has none. Go's transport
		// redials transparently, so a status-only test would pass against a
		// route that hung up every time.
		transit := &atFakeTransit{}
		transit.setErr(atfFinal409[0].err)
		r := newATRig(t, transit)
		beta := enrolAndAuthenticate(t, r.srv, "beta")
		key := atIngestRelayed(t, r, 71, beta.id)

		var mu sync.Mutex
		var newConns int
		hs := httptest.NewUnstartedServer(r.srv)
		hs.Config.ConnState = func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				mu.Lock()
				newConns++
				mu.Unlock()
			}
		}
		hs.Start()
		defer hs.Close()
		client := hs.Client()

		post := func() atfAnswer {
			t.Helper()
			req, err := http.NewRequest(http.MethodPost, hs.URL+httpapi.RouteAck, bytes.NewReader([]byte(deliveredFrame(key, beta.id))))
			if err != nil {
				t.Fatalf("building the request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+beta.token)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("the request failed at the transport: %v — NO ACK-plane refusal may disconnect (§12, invariant 10)", err)
			}
			defer func() { _ = resp.Body.Close() }()
			raw, _ := io.ReadAll(resp.Body)
			return atfAnswer{
				status:      resp.StatusCode,
				contentType: resp.Header.Get("Content-Type"),
				retryAfter:  resp.Header.Get("Retry-After"),
				body:        raw,
			}
		}

		first := post()
		if first.status != http.StatusOK {
			t.Fatalf("the FINAL answer over a real server is %s, want 200 with accepted:false", first)
		}
		mu.Lock()
		before := newConns
		mu.Unlock()
		if before < 1 {
			t.Fatal("no connection was observed; the reuse assertion below would be vacuous")
		}
		for i := 0; i < 5; i++ {
			again := post()
			if !again.equal(first) {
				t.Fatalf("retry %d answered\n  %s\nand the first answered\n  %s\nA final answer must be stable", i+1, again, first)
			}
		}
		mu.Lock()
		after := newConns
		mu.Unlock()
		if after != before {
			t.Errorf("a NEW connection was opened (%d -> %d): the route dropped the socket over a refusal. A merely BUGGY client reaches this line, and that connection does not carry one principal's traffic",
				before, after)
		}
	})
}
