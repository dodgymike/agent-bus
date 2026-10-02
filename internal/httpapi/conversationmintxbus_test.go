package httpapi_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/relay"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// newConversationMintXBusServer builds the same federated server
// newConversationSendServerWithTracking does, PLUS the OUTBOUND cross-bus
// membership query seam wired as httpapi.Options.ConversationMembersQuery — the
// shape a bus has once CONV-XBUS-MINT is live. query is the fake seam a test
// injects to stand in for relay.NewConversationMembersQuery without a real peer.
func newConversationMintXBusServer(t *testing.T, query httpapi.CrossBusConversationMembersQuery) (*httpapi.Server, *store.ConversationTracker) {
	t.Helper()

	dir := t.TempDir()
	logger := logging.New(&bytes.Buffer{}, logging.LevelDebug)

	walLog, err := wal.Open(wal.LogOptions{Dir: dir, Logger: logger})
	if err != nil {
		t.Fatalf("opening the write-ahead log in %q: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := walLog.Close(); err != nil {
			t.Errorf("closing the write-ahead log: %v", err)
		}
	})

	minter, err := ids.NewAgentIDMinter(msgTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	roster := auth.NewMemoryRoster()
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}

	h, err := hub.Open(hub.Options{
		BusID:   msgTestBusID,
		DataDir: filepath.Dir(walLog.Path()),
		Durable: walLog,
		Replay: func(fn func(wal.Committed) error) (wal.Recovered, error) {
			return wal.Replay(walLog.Path(), fn)
		},
		NextIndex: walLog.Recovered().NextIndex,
		Roster:    authRosterView{roster},
		Logger:    logger,
		// The peer's members must be ROUTABLE for the mint to hand them back to
		// sign: since CONV-DOCS-FU-DEPARTED-MEMBER the mint leaves out members no
		// authority can reach (they have left), exactly as the send skips them. A
		// federated bus has a router, and hub.Open requires its Egress beside it;
		// these mint-only tests never send, so the egress is a no-op.
		RemoteRouter: xbusRouter{homeBus: msgTestBusID},
		Egress:       mintOnlyEgress{},
	})
	if err != nil {
		t.Fatalf("opening the hub: %v", err)
	}

	conv, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: msgTestBusID, Logger: logger})
	if err != nil {
		t.Fatalf("building the conversation store: %v", err)
	}
	if err := conv.Attach(walLog); err != nil {
		t.Fatalf("attaching the conversation store: %v", err)
	}

	tracker, err := store.NewConversationTracker(store.ConversationTrackerOptions{LocalBusID: msgTestBusID, Logger: logger})
	if err != nil {
		t.Fatalf("building the conversation tracker: %v", err)
	}

	srv := httpapi.New(httpapi.Options{
		Identity:                 testIdentity(msgTestBusID),
		Logger:                   logger,
		Durable:                  walLog,
		Auth:                     svc,
		Hub:                      h,
		Conversations:            conv,
		ConversationLookup:       conv,
		ConversationTracking:     tracker,
		ConversationMembersQuery: query,
	})
	return srv, tracker
}

// trackFromPeer records convID as originating from trackedPeerBusID, exactly as
// the relay ingress does (keyed on the authenticated peer bus id).
func trackFromPeer(t *testing.T, tracker *store.ConversationTracker, convID string) {
	t.Helper()
	created, err := tracker.Track(trackedPeerBusID, convID)
	if err != nil {
		t.Fatalf("tracking %q from peer %q: %v", convID, trackedPeerBusID, err)
	}
	if !created {
		t.Fatalf("tracking %q did not create a new record", convID)
	}
}

// TestConversationMintTrackedResolves is CONV-XBUS-MINT's proof for the resolve
// path: a mint into a conversation this bus only TRACKS from a peer no longer
// returns 501 — it calls the outbound query seam, and returns the origin's
// resolved membership together with a HOME-minted reservation. The invariant-1
// crux is asserted directly: the message id and sequence are minted by THIS bus,
// never echoed from the origin's answer (the origin supplies membership data only).
func TestConversationMintTrackedResolves(t *testing.T) {
	t.Run("tracked mint calls the resolver and returns the resolved membership + a HOME-minted reservation", func(t *testing.T) {
		var calls int32
		var gotPeer, gotConv string
		// The origin's answer is DATA only: a fully-qualified member set that
		// includes the local caller (alice) plus peer-side members. It carries NO
		// id or sequence — there is nothing here for the home bus to adopt.
		var aliceID string
		query := httpapi.CrossBusConversationMembersQuery(func(_ context.Context, peerBusID, conversationID string) ([]string, error) {
			atomic.AddInt32(&calls, 1)
			gotPeer, gotConv = peerBusID, conversationID
			return []string{trackedPeerBusID + ".creator-1", aliceID, trackedPeerBusID + ".other-1"}, nil
		})

		srv, tracker := newConversationMintXBusServer(t, query)
		trackFromPeer(t, tracker, trackedConvID)
		alice := enrolAndAuthenticate(t, srv, "alice")
		aliceID = alice.id

		rec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationMint,
			fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, trackedConvID, "xbus-mint-1"))
		if rec.Code != http.StatusCreated {
			t.Fatalf("tracked mint = %d, want 201 (cross-bus resolve, not 501); body %s", rec.Code, rec.Body.String())
		}
		if atomic.LoadInt32(&calls) != 1 {
			t.Fatalf("the outbound membership query was called %d times, want exactly 1", atomic.LoadInt32(&calls))
		}
		if gotPeer != trackedPeerBusID {
			t.Fatalf("query was asked peer %q, want the tracking peer %q", gotPeer, trackedPeerBusID)
		}
		if gotConv != trackedConvID {
			t.Fatalf("query was asked conversation %q, want %q", gotConv, trackedConvID)
		}

		body := decodeBody(t, rec)
		recipients := toStringSlice(body["recipients"])
		if len(recipients) != 3 || !containsID(recipients, aliceID) || !containsID(recipients, trackedPeerBusID+".creator-1") || !containsID(recipients, trackedPeerBusID+".other-1") {
			t.Fatalf("mint returned recipients %v, want the origin's resolved set {%s.creator, alice, %s.other}", recipients, trackedPeerBusID, trackedPeerBusID)
		}

		// INVARIANT-1 CRUX: the reservation is minted by THIS (the home) bus. The id
		// must carry the HOME bus id, and the origin's tracking-peer namespace must
		// NOT appear in it — nothing in the origin's answer may become an identity.
		messageID, _ := body["message_id"].(string)
		if !strings.HasPrefix(messageID, msgTestBusID) {
			t.Fatalf("message_id %q is not home-minted: it must carry the home bus id %q, never adopted from the origin", messageID, msgTestBusID)
		}
		if strings.HasPrefix(messageID, trackedPeerBusID) {
			t.Fatalf("message_id %q carries the ORIGIN/tracking-peer bus id %q; the home bus must mint its own id and never echo the origin's (invariant 1)", messageID, trackedPeerBusID)
		}
		rawSeq, _ := body["seq"].(float64)
		if rawSeq <= 0 {
			t.Fatalf("mint returned seq %v, want a positive home-minted sequence", body["seq"])
		}
	})

	t.Run("a local caller who is NOT in the resolved membership gets the leak-less 404", func(t *testing.T) {
		// The origin returns a membership that excludes the caller: a local
		// non-member must be refused with the same 404 a nonexistent conversation
		// gets — never handed a reservation or the membership list.
		query := httpapi.CrossBusConversationMembersQuery(func(_ context.Context, _, _ string) ([]string, error) {
			return []string{trackedPeerBusID + ".creator-1", trackedPeerBusID + ".other-1"}, nil
		})
		srv, tracker := newConversationMintXBusServer(t, query)
		trackFromPeer(t, tracker, trackedConvID)
		dave := enrolAndAuthenticate(t, srv, "dave")

		rec := authed(t, srv, dave, http.MethodPost, httpapi.RouteConversationMint,
			fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, trackedConvID, "xbus-mint-nonmember"))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("non-member tracked mint = %d, want 404 (leak-less); body %s", rec.Code, rec.Body.String())
		}
	})
}

// TestConversationMintOriginUnreachable is CONV-XBUS-MINT's reliability proof: an
// unreachable origin yields the CLEAN RETRYABLE error — a 503 WITH Retry-After,
// which the CLI maps to "retry shortly" — DISTINCT from the permanent 501
// (do-not-retry) and from a BARE 503 (a durability fault, invariant 4). Because
// the query runs BEFORE hub.Mint and every failure returns before it, NO sequence
// is burned and NO message id is minted on the failure path (invariants 1, 4).
func TestConversationMintOriginUnreachable(t *testing.T) {
	// The seam collapses unreachable/refused/timeout onto ErrConvQueryUnavailable,
	// the ONE retryable sentinel (relay). It NEVER hangs — the real seam bounds
	// every call with a timeout; the fake returns immediately.
	query := httpapi.CrossBusConversationMembersQuery(func(_ context.Context, _, _ string) ([]string, error) {
		return nil, fmt.Errorf("dialling peer: connection refused: %w", relay.ErrConvQueryUnavailable)
	})
	srv, tracker := newConversationMintXBusServer(t, query)
	trackFromPeer(t, tracker, trackedConvID)
	alice := enrolAndAuthenticate(t, srv, "alice")
	bob := enrolAndAuthenticate(t, srv, "bob")

	// A LOCAL conversation whose mints let us observe the home sequence counter on
	// either side of the failed cross-bus attempt.
	localConv := createConversation(t, srv, alice, []string{bob.id}, "xbus-local-create")

	// Sequence BEFORE the failed cross-bus attempt.
	_, seqA, _ := convMint(t, srv, alice, localConv, "xbus-seq-a")

	// The unreachable-origin mint: retryable 503 + Retry-After, not 501, not a bare
	// 503, and it returns promptly (no hang).
	rec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationMint,
		fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, trackedConvID, "xbus-unreachable"))
	if rec.Code == http.StatusNotImplemented {
		t.Fatalf("unreachable-origin mint = 501; a transient cross-bus failure must NOT be the permanent do-not-retry refusal; body %s", rec.Body.String())
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("unreachable-origin mint = %d, want 503 (retryable); body %s", rec.Code, rec.Body.String())
	}
	if ra := rec.Header().Get("Retry-After"); ra == "" {
		t.Fatalf("unreachable-origin mint 503 carried NO Retry-After; a bare 503 is the fatal durability verdict (invariant 4), not this retryable case; headers %v", rec.Header())
	}

	// NO-BURNED-SEQUENCE (invariant 4): the failed cross-bus attempt allocated no
	// sequence, so the very next local mint is exactly seqA+1 — no gap the failure
	// would have opened by minting before it errored.
	_, seqB, _ := convMint(t, srv, alice, localConv, "xbus-seq-b")
	if seqB != seqA+1 {
		t.Fatalf("local seq went %d -> %d across a FAILED cross-bus mint; the failure burned %d sequence(s) — it must burn none (invariant 4)", seqA, seqB, seqB-seqA-1)
	}
}

// TestConversationMintTrackedNoQuerySeamStays501 keeps the pre-CONV-XBUS-MINT
// behaviour honest for a build with no query egress: with ConversationMembersQuery
// nil, a mint into a tracked conversation still returns the honest 501 rather than
// pretending cross-bus resolution is available.
func TestConversationMintTrackedNoQuerySeamStays501(t *testing.T) {
	srv, tracker := newConversationMintXBusServer(t, nil)
	trackFromPeer(t, tracker, trackedConvID)
	alice := enrolAndAuthenticate(t, srv, "alice")

	rec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationMint,
		fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, trackedConvID, "xbus-noseam"))
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("tracked mint with no query seam = %d, want 501; body %s", rec.Code, rec.Body.String())
	}
}

// mintOnlyEgress satisfies hub.Open's router-needs-egress rule for the
// mint-only tests above, which never commit a message and so never forward one.
type mintOnlyEgress struct{}

func (mintOnlyEgress) Forward(store.Message) {}
