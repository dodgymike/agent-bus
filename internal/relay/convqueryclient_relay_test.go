package relay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// CONV-XBUS-QUERYCLIENT. These exercise the OUTBOUND half — Client.PeerConversationMembers
// and the NewConversationMembersQuery seam — over a REAL TLS transport against a
// test ORIGIN bus that mounts the CONV-XBUS-QUERYROUTE handler. They mirror
// TestPeerEnrollment's round-trip discipline (a httptest.NewTLSServer plus the
// server's own trusting *http.Client), which is the closest the test harness gets
// to the pinned peer transport the composition root builds in relaydial.go.
//
// The handler side is proven in convquery_relay_test.go against ServeAuthenticated
// directly; here the point is the wire round-trip and the egress error taxonomy.

const (
	qcOriginBus = "bus-qc-origin"
	qcAskerBus  = "bus-qc-asker"
	qcConvID    = qcOriginBus + ".44444444-4444-4444-4444-444444444444"
)

// qcMembers is the origin's authoritative set: fully-qualified "<bus>.<name>-<n>"
// ids (invariant 2), so it also passes the seam's FQ-id validation.
var qcMembers = []string{qcOriginBus + ".alice-1", qcOriginBus + ".bob-2", qcAskerBus + ".carol-3"}

// qcOrigin is a test origin bus: a TLS server mounting the real
// ConversationMembersHandler at PeerConversationMembersPath. peerBusID is supplied
// the way peermount.go supplies it (a Go parameter from the client certificate),
// NEVER read from the frame.
type qcOrigin struct {
	srv        *httptest.Server
	memberFn   func(id string) ([]string, bool, error)
	beforeResp func(r *http.Request) // optional: block/observe before answering
}

func newQCOrigin(t *testing.T, o *qcOrigin) *qcOrigin {
	t.Helper()
	if o == nil {
		o = &qcOrigin{}
	}
	if o.memberFn == nil {
		o.memberFn = func(id string) ([]string, bool, error) {
			if id == qcConvID {
				return append([]string(nil), qcMembers...), true, nil
			}
			return nil, false, nil
		}
	}
	h, err := NewConversationMembersHandler(ConvQueryConfig{
		Resolve: o.memberFn,
		Admit:   func(string) (func(), error) { return func() {}, nil },
	})
	if err != nil {
		t.Fatalf("NewConversationMembersHandler: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(PeerConversationMembersPath, func(w http.ResponseWriter, r *http.Request) {
		if o.beforeResp != nil {
			o.beforeResp(r)
		}
		h.ServeAuthenticated(w, r, qcAskerBus)
	})
	o.srv = httptest.NewTLSServer(mux)
	t.Cleanup(o.srv.Close)
	return o
}

// qcClient returns a Client whose HTTPClient trusts the origin's test certificate.
// LocalRoster is present because NewClient requires it, though PeerConversationMembers
// never consults it.
func qcClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := NewClient(ClientConfig{
		BusID:       qcAskerBus,
		LocalRoster: func() []string { return nil },
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

// TestQueryConversationMembersRoundTrip is the core proof: the client POSTs a
// membership query to a real origin bus over TLS and gets the full member set back.
func TestQueryConversationMembersRoundTrip(t *testing.T) {
	origin := newQCOrigin(t, nil)
	c := qcClient(t, origin.srv)

	resp, err := c.PeerConversationMembers(context.Background(), origin.srv.URL, qcConvID)
	if err != nil {
		t.Fatalf("PeerConversationMembers: %v", err)
	}
	if resp.ProtocolVersion != ConvQueryWireVersion {
		t.Errorf("protocol_version = %d, want %d", resp.ProtocolVersion, ConvQueryWireVersion)
	}
	if strings.Join(resp.Recipients, ",") != strings.Join(qcMembers, ",") {
		t.Errorf("recipients = %v, want %v", resp.Recipients, qcMembers)
	}
}

// TestQueryConversationMembersNotAuthoritative pins that a 404 CodeNotAuthoritative
// from a non-origin peer surfaces as the DISTINCT sentinel ErrConvQueryNotAuthoritative
// and is NOT collapsed into the retryable one.
func TestQueryConversationMembersNotAuthoritative(t *testing.T) {
	origin := newQCOrigin(t, nil)
	c := qcClient(t, origin.srv)

	_, err := c.PeerConversationMembers(context.Background(), origin.srv.URL, qcOriginBus+".99999999-9999-9999-9999-999999999999")
	if !errors.Is(err, ErrConvQueryNotAuthoritative) {
		t.Fatalf("err = %v, want ErrConvQueryNotAuthoritative", err)
	}
	if errors.Is(err, ErrConvQueryUnavailable) {
		t.Errorf("a not-authoritative answer must NOT also be the retryable sentinel: %v", err)
	}
}

// TestQueryConversationMembersRetriablePeerError pins that a 503 from the peer
// collapses to the retryable sentinel.
func TestQueryConversationMembersRetriablePeerError(t *testing.T) {
	origin := newQCOrigin(t, &qcOrigin{
		memberFn: func(string) ([]string, bool, error) {
			return nil, false, errors.New("resolver is temporarily down")
		},
	})
	c := qcClient(t, origin.srv)

	_, err := c.PeerConversationMembers(context.Background(), origin.srv.URL, qcConvID)
	if !errors.Is(err, ErrConvQueryUnavailable) {
		t.Fatalf("err = %v, want ErrConvQueryUnavailable for a 503", err)
	}
	if errors.Is(err, ErrConvQueryNotAuthoritative) {
		t.Errorf("a transient 503 must not read as not-authoritative: %v", err)
	}
}

// TestQueryConversationMembersPermanentPeerError pins that a permanent 4xx (a
// malformed-request 400) is neither sentinel — it is a *PeerRefusedError the caller
// treats as final.
func TestQueryConversationMembersPermanentPeerError(t *testing.T) {
	origin := newQCOrigin(t, nil)
	c := qcClient(t, origin.srv)

	// An oversized conversation_id is a decidable 400 at the handler.
	_, err := c.PeerConversationMembers(context.Background(), origin.srv.URL, strings.Repeat("z", 4096))
	if err == nil {
		t.Fatal("expected an error for an oversized conversation_id")
	}
	if errors.Is(err, ErrConvQueryUnavailable) || errors.Is(err, ErrConvQueryNotAuthoritative) {
		t.Errorf("a permanent 4xx must be neither sentinel: %v", err)
	}
	var refused *PeerRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a *PeerRefusedError", err)
	}
	if refused.Retriable() {
		t.Errorf("a 400 must not be retriable")
	}
}

// TestQueryConversationMembersUnreachableIsRetryable pins that an unreachable /
// refused origin collapses to the retryable sentinel rather than an opaque error.
func TestQueryConversationMembersUnreachableIsRetryable(t *testing.T) {
	origin := newQCOrigin(t, nil)
	c := qcClient(t, origin.srv)
	// Take the URL, then close the server so the connection is refused.
	url := origin.srv.URL
	origin.srv.Close()

	_, err := c.PeerConversationMembers(context.Background(), url, qcConvID)
	if !errors.Is(err, ErrConvQueryUnavailable) {
		t.Fatalf("err = %v, want ErrConvQueryUnavailable for a refused connection", err)
	}
}

// TestQueryConversationMembersSeamRoundTrip proves the composition-root seam:
// NewConversationMembersQuery resolves a tracking-peer bus id to its address and
// returns the validated member set.
func TestQueryConversationMembersSeamRoundTrip(t *testing.T) {
	origin := newQCOrigin(t, nil)
	c := qcClient(t, origin.srv)

	query, err := NewConversationMembersQuery(c, func(peerBusID string) (string, bool) {
		if peerBusID == qcOriginBus {
			return origin.srv.URL, true
		}
		return "", false
	}, 0) // 0 => DefaultConvQueryTimeout
	if err != nil {
		t.Fatalf("NewConversationMembersQuery: %v", err)
	}

	members, err := query(context.Background(), qcOriginBus, qcConvID)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if strings.Join(members, ",") != strings.Join(qcMembers, ",") {
		t.Errorf("members = %v, want %v", members, qcMembers)
	}
}

// TestQueryConversationMembersSeamNoRoute pins that an unknown tracking peer (no
// address) collapses to the retryable sentinel, never a not-authoritative answer:
// no origin was reached.
func TestQueryConversationMembersSeamNoRoute(t *testing.T) {
	origin := newQCOrigin(t, nil)
	c := qcClient(t, origin.srv)

	query, err := NewConversationMembersQuery(c, func(string) (string, bool) { return "", false }, 0)
	if err != nil {
		t.Fatalf("NewConversationMembersQuery: %v", err)
	}
	_, err = query(context.Background(), "bus-unknown", qcConvID)
	if !errors.Is(err, ErrConvQueryUnavailable) {
		t.Fatalf("err = %v, want ErrConvQueryUnavailable for an unroutable peer", err)
	}
	if errors.Is(err, ErrConvQueryNotAuthoritative) {
		t.Errorf("no origin was reached, so this must not read as not-authoritative: %v", err)
	}
}

// TestQueryConversationMembersSeamValidatesFQIDs pins that a member id the origin
// returns that is NOT a well-formed fully-qualified agent id (invariant 2) is
// rejected by the seam as a permanent error — never routed on, never the retryable
// sentinel.
func TestQueryConversationMembersSeamValidatesFQIDs(t *testing.T) {
	origin := newQCOrigin(t, &qcOrigin{
		memberFn: func(id string) ([]string, bool, error) {
			// "bob" has no server-minted "-<n>" suffix: not a valid agent id.
			return []string{qcOriginBus + ".alice-1", "bob"}, true, nil
		},
	})
	c := qcClient(t, origin.srv)
	query, err := NewConversationMembersQuery(c, func(string) (string, bool) { return origin.srv.URL, true }, 0)
	if err != nil {
		t.Fatalf("NewConversationMembersQuery: %v", err)
	}
	_, err = query(context.Background(), qcOriginBus, qcConvID)
	if err == nil {
		t.Fatal("expected a malformed member id to be rejected")
	}
	if errors.Is(err, ErrConvQueryUnavailable) || errors.Is(err, ErrConvQueryNotAuthoritative) {
		t.Errorf("a malformed member set is a permanent, non-retryable answer: %v", err)
	}
}

// TestQueryConversationMembersSeamTimeoutNeverHangs is the timeout proof: a slow
// origin that never answers within the bound returns the retryable sentinel WELL
// before it would answer, so the call is provably bounded and never hangs.
func TestQueryConversationMembersSeamTimeoutNeverHangs(t *testing.T) {
	// The origin blocks until the request context is cancelled (which the client's
	// deadline does), or the test releases it, or a safety ceiling elapses —
	// whichever first. release is closed in a cleanup registered BELOW so it runs
	// before srv.Close (cleanups are LIFO), which keeps srv.Close from waiting on a
	// still-sleeping handler and keeps this test fast.
	release := make(chan struct{})
	origin := newQCOrigin(t, &qcOrigin{
		beforeResp: func(r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-release:
			case <-time.After(10 * time.Second):
			}
		},
	})
	t.Cleanup(func() { close(release) })
	c := qcClient(t, origin.srv)

	// A short seam timeout: the query must return around this, not after the 10s.
	query, err := NewConversationMembersQuery(c, func(string) (string, bool) { return origin.srv.URL, true }, 150*time.Millisecond)
	if err != nil {
		t.Fatalf("NewConversationMembersQuery: %v", err)
	}

	done := make(chan error, 1)
	start := time.Now()
	go func() {
		_, qerr := query(context.Background(), qcOriginBus, qcConvID)
		done <- qerr
	}()

	select {
	case qerr := <-done:
		elapsed := time.Since(start)
		if !errors.Is(qerr, ErrConvQueryUnavailable) {
			t.Fatalf("err = %v, want ErrConvQueryUnavailable when the deadline elapses", qerr)
		}
		if elapsed > 3*time.Second {
			t.Errorf("query took %s; the %s timeout was not honoured", elapsed, 150*time.Millisecond)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("query HUNG: it did not return within 5s despite a 150ms timeout")
	}
}
