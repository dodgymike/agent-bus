package relay

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/logging"
)

// CONV-XBUS-CHAINFWD. Intermediate-chain forwarding of the membership query with a
// hop bound. These build REAL chains of TLS buses, each mounting the actual
// ConversationMembersHandler wired with the actual NewConversationMembersForwarder,
// so the frame's hop_budget field, the budget decrement, the exhausted-budget
// terminal and the outbound egress taxonomy are all exercised over the wire —
// exactly as the composition root assembles them. httptest.NewTLSServer shares one
// built-in certificate across every server, so any server's .Client() transport
// trusts every bus in the chain, which is what lets a bus dial its neighbour.
//
// The load-bearing property is (c): a cyclic tracking topology TERMINATES. The hop
// budget is the query plane's loop prevention (the frame carries no traversed-bus
// path, so path.go does not cover it); without the per-hop decrement the cycle
// would circulate forever and this test would HANG.

const (
	cfOriginBus = "bus-cf-origin"
	cfMidBus    = "bus-cf-mid"
	cfHomeBus   = "bus-cf-home"
	cfAskerBus  = "bus-cf-asker"
	cfConvID    = cfOriginBus + ".55555555-5555-5555-5555-555555555555"
)

// cfMembers is the origin's authoritative set: fully-qualified ids (invariant 2)
// so they also pass the forwarder's FQ-id validation on the way back.
var cfMembers = []string{cfOriginBus + ".alice-1", cfOriginBus + ".bob-2", cfHomeBus + ".carol-3"}

// syncBuf is a mutex-guarded bytes.Buffer: handlers run in httptest goroutines, so
// their log writes race a test-goroutine read without this guard (-race is on).
type syncBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// addrBook is the shared, race-safe bus-id -> base-URL registry a chain's
// forwarders resolve through. It stands in for the composition root's
// registry.PeerBaseURL and, crucially, lets a CYCLE be wired after both servers
// exist (each bus's URL is unknown until its server is created).
type addrBook struct {
	mu sync.RWMutex
	m  map[string]string
}

func newAddrBook() *addrBook { return &addrBook{m: map[string]string{}} }

func (a *addrBook) set(busID, url string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.m[busID] = url
}

func (a *addrBook) resolve(busID string) (string, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	u, ok := a.m[busID]
	return u, ok
}

// busHolder carries the handler the server dispatches to. The handler is built
// AFTER the server (so the outbound client can trust the shared httptest cert and
// the addrBook can be filled first); the mutex is what gives the handler goroutine
// a happens-before edge to that late assignment under -race.
type busHolder struct {
	mu sync.RWMutex
	h  *ConversationMembersHandler
}

func (b *busHolder) set(h *ConversationMembersHandler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.h = h
}

func (b *busHolder) serve(w http.ResponseWriter, r *http.Request) {
	b.mu.RLock()
	h := b.h
	b.mu.RUnlock()
	// peerBusID is the CERT-resolved caller, supplied the way peermount.go does —
	// a Go parameter, never read from the frame (invariant 3).
	h.ServeAuthenticated(w, r, cfAskerBus)
}

// chainBus is one bus in a test chain.
type chainBus struct {
	id  string
	srv *httptest.Server
	log *syncBuf
}

// newChainBus builds a TLS bus mounting the real query handler.
//
//   - authoritativeFor is the conversation id this bus is the ORIGIN of (answers
//     locally), or "" for a bus that holds no local record.
//   - trackVia names the adjacent peer bus id this bus TRACKS cfConvID through, or
//     "" for a bus that does not track it (a dead end). When set, the bus is wired
//     with a real forwarder over book, so it forwards one hop toward trackVia.
func newChainBus(t *testing.T, book *addrBook, id, authoritativeFor, trackVia string) *chainBus {
	t.Helper()
	cb := &chainBus{id: id, log: &syncBuf{}}
	holder := &busHolder{}

	mux := http.NewServeMux()
	mux.HandleFunc(PeerConversationMembersPath, holder.serve)
	cb.srv = httptest.NewTLSServer(mux)
	t.Cleanup(cb.srv.Close)
	book.set(id, cb.srv.URL)

	lg := logging.New(cb.log, logging.LevelInfo)

	cfg := ConvQueryConfig{
		Resolve: func(convID string) ([]string, bool, error) {
			if authoritativeFor != "" && convID == authoritativeFor {
				return append([]string(nil), cfMembers...), true, nil
			}
			return nil, false, nil
		},
		Admit:  func(string) (func(), error) { return func() {}, nil },
		Logger: lg,
	}
	if trackVia != "" {
		client, err := NewClient(ClientConfig{
			BusID:       id,
			LocalRoster: func() []string { return nil },
			HTTPClient:  cb.srv.Client(), // shared httptest cert => trusts every bus
		})
		if err != nil {
			t.Fatalf("NewClient(%s): %v", id, err)
		}
		fwd, err := NewConversationMembersForwarder(client, book.resolve, 0)
		if err != nil {
			t.Fatalf("NewConversationMembersForwarder(%s): %v", id, err)
		}
		cfg.TrackingPeer = func(convID string) (string, bool) {
			if convID == cfConvID {
				return trackVia, true
			}
			return "", false
		}
		cfg.Forward = fwd
	}

	h, err := NewConversationMembersHandler(cfg)
	if err != nil {
		t.Fatalf("NewConversationMembersHandler(%s): %v", id, err)
	}
	holder.set(h)
	return cb
}

// queryWithBudget POSTs a membership query to bus at the given hop budget, using
// the private budget-carrying client method (the public one always sends 0). It is
// how the test injects the initial budget the mint will eventually supply.
func queryWithBudget(t *testing.T, from *chainBus, target *chainBus, convID string, budget int) (PeerConversationMembersResponse, error) {
	t.Helper()
	c, err := NewClient(ClientConfig{
		BusID:       from.id,
		LocalRoster: func() []string { return nil },
		HTTPClient:  target.srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient(asker): %v", err)
	}
	return c.peerConversationMembers(context.Background(), target.srv.URL, convID, budget)
}

// TestConversationMembersChainForward is the CONV-XBUS-CHAINFWD proof.
func TestConversationMembersChainForward(t *testing.T) {
	// (a) 3-bus chain origin <- mid <- home: a query at home with a sufficient hop
	// budget forwards through mid to origin and the membership returns.
	t.Run("three_bus_chain_resolves_through_to_origin", func(t *testing.T) {
		book := newAddrBook()
		origin := newChainBus(t, book, cfOriginBus, cfConvID, "") // origin: authoritative, no forward
		mid := newChainBus(t, book, cfMidBus, "", cfOriginBus)    // mid: tracks via origin
		home := newChainBus(t, book, cfHomeBus, "", cfMidBus)     // home: tracks via mid
		_ = origin

		resp, err := queryWithBudget(t, &chainBus{id: cfAskerBus}, home, cfConvID, 3)
		if err != nil {
			t.Fatalf("query at home should resolve through the chain, got: %v", err)
		}
		if strings.Join(resp.Recipients, ",") != strings.Join(cfMembers, ",") {
			t.Errorf("recipients = %v, want the origin's set %v", resp.Recipients, cfMembers)
		}
		if !strings.Contains(home.log.String(), "forwarded one hop toward the origin") {
			t.Errorf("home did not log a forward; log:\n%s", home.log.String())
		}
		if !strings.Contains(mid.log.String(), "forwarded one hop toward the origin") {
			t.Errorf("mid did not log a forward; log:\n%s", mid.log.String())
		}
		if !strings.Contains(origin.log.String(), "answered from the local (origin) record") {
			t.Errorf("origin did not answer locally; log:\n%s", origin.log.String())
		}
	})

	// (b) Exhausted hop budget FAILS CLOSED with the distinct terminal code AND is
	// logged loudly at the bus that spends it (invariant 6). home budget 1 permits
	// exactly one forward (home->mid); mid then has budget 0 and origin is one more
	// hop away, so mid is the terminal.
	t.Run("exhausted_budget_fails_closed_and_logs", func(t *testing.T) {
		book := newAddrBook()
		origin := newChainBus(t, book, cfOriginBus, cfConvID, "")
		mid := newChainBus(t, book, cfMidBus, "", cfOriginBus)
		home := newChainBus(t, book, cfHomeBus, "", cfMidBus)
		_ = origin

		_, err := queryWithBudget(t, &chainBus{id: cfAskerBus}, home, cfConvID, 1)
		if !errors.Is(err, ErrConvQueryHopBudgetExhausted) {
			t.Fatalf("err = %v, want ErrConvQueryHopBudgetExhausted (the distinct terminal)", err)
		}
		// It must be the honest terminal, not conflated with either other outcome.
		if errors.Is(err, ErrConvQueryNotAuthoritative) {
			t.Errorf("a spent budget must NOT read as not-authoritative: %v", err)
		}
		if errors.Is(err, ErrConvQueryUnavailable) {
			t.Errorf("a spent budget is FINAL, not the retryable sentinel: %v", err)
		}
		// LOUD + SPECIFIC at the bus that spent it (mid): the drop is logged, not
		// silent (invariant 6). Assert on WHY it stopped, not merely that it did.
		midLog := mid.log.String()
		if !strings.Contains(midLog, "FAILED CLOSED") || !strings.Contains(midLog, "hop budget exhausted") {
			t.Errorf("mid did not log the exhausted-budget drop loudly and specifically; log:\n%s", midLog)
		}
		if !strings.Contains(midLog, "would_forward_to") || !strings.Contains(midLog, cfOriginBus) {
			t.Errorf("mid's exhausted-budget log did not name the peer it would have forwarded to; log:\n%s", midLog)
		}
	})

	// (c) A CYCLIC tracking topology TERMINATES (does not hang or loop). A and B
	// each track cfConvID via the other, neither is the origin. This is the
	// anti-amplification proof: the per-hop budget decrement is the ONLY thing that
	// stops the query circulating forever, so removing that decrement makes this
	// test hang (RED-before).
	t.Run("cyclic_topology_terminates", func(t *testing.T) {
		const (
			cycA = "bus-cf-cyc-a"
			cycB = "bus-cf-cyc-b"
		)
		book := newAddrBook()
		// Neither is authoritative; each tracks the conversation via the other.
		busA := newChainBus(t, book, cycA, "", cycB)
		busB := newChainBus(t, book, cycB, "", cycA)
		_ = busB

		done := make(chan error, 1)
		go func() {
			_, qerr := queryWithBudget(t, &chainBus{id: cfAskerBus}, busA, cfConvID, 5)
			done <- qerr
		}()

		select {
		case qerr := <-done:
			// It terminated. It must terminate with the honest terminal, not a hang,
			// not a not-authoritative (a cycle is not a dead end), not a crash.
			if !errors.Is(qerr, ErrConvQueryHopBudgetExhausted) {
				t.Fatalf("cyclic query terminated with %v, want ErrConvQueryHopBudgetExhausted", qerr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("cyclic query HUNG: the hop budget did not bound the cycle (the per-hop decrement is missing or wrong)")
		}
	})
}
