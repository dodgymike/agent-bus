package httpapi_test

import (
	"bytes"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// The bus id and a well-formed peer-originated conversation id used across the
// tracked-send tests. The bus half is DELIBERATELY not msgTestBusID: a tracker
// refuses to track an id in this bus's own namespace (the collision guard,
// invariant 1), so a peer-originated conversation must carry the PEER's bus id.
const (
	trackedPeerBusID = "peerbus-1"
	trackedConvID    = trackedPeerBusID + ".11111111-1111-4111-8111-111111111111"
)

// newConversationSendServerWithTracking builds the same server
// newConversationSendServer does, PLUS a conversation tracking table wired as
// httpapi.Options.ConversationTracking — the shape a FEDERATED bus has. The
// returned tracker lets a test record a peer-originated conversation exactly as
// the relay ingress does (keyed on the authenticated peer bus id).
func newConversationSendServerWithTracking(t *testing.T) (*httpapi.Server, *store.ConversationTracker) {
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
		Identity:             testIdentity(msgTestBusID),
		Logger:               logger,
		Durable:              walLog,
		Auth:                 svc,
		Hub:                  h,
		Conversations:        conv,
		ConversationLookup:   conv,
		ConversationTracking: tracker,
	})
	return srv, tracker
}

// TestConversationSendIntoTrackedConversation is CONV-TRACK-WIRE-FU-SENDROUTING's
// proof for the local send-side: a send/mint into a conversation this bus TRACKS
// from a peer is answered with a distinct 501 (the conversation is real but not
// locally authoritative, and cross-bus conversation-send routing is not yet
// available), while a genuinely-unknown id and a non-member of a LOCAL
// conversation keep the byte-identical 404.
func TestConversationSendIntoTrackedConversation(t *testing.T) {
	// track records trackedConvID as originating from trackedPeerBusID, exactly as
	// the relay ingress does (keyed on the authenticated peer bus id).
	track := func(t *testing.T, tracker *store.ConversationTracker) {
		t.Helper()
		created, err := tracker.Track(trackedPeerBusID, trackedConvID)
		if err != nil {
			t.Fatalf("tracking %q from peer %q: %v", trackedConvID, trackedPeerBusID, err)
		}
		if !created {
			t.Fatalf("tracking %q did not create a new record", trackedConvID)
		}
		if peer, ok := tracker.TrackingPeer(trackedConvID); !ok || peer != trackedPeerBusID {
			t.Fatalf("TrackingPeer(%q) = (%q, %v), want (%q, true)", trackedConvID, peer, ok, trackedPeerBusID)
		}
	}

	t.Run("send into a tracked conversation is 501, not 404", func(t *testing.T) {
		srv, tracker := newConversationSendServerWithTracking(t)
		track(t, tracker)
		alice := enrolAndAuthenticate(t, srv, "alice")

		rec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationSend,
			convSendBody(trackedConvID, b64("into a tracked conv"), "tracked-send-1", alice.id, msgTestBusID+"-1", 1))
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("send into a tracked conversation = %d, want 501 (the conversation lives on a peer and cross-bus send is not yet available); body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("mint against a tracked conversation is 501, not 404", func(t *testing.T) {
		srv, tracker := newConversationSendServerWithTracking(t)
		track(t, tracker)
		alice := enrolAndAuthenticate(t, srv, "alice")

		rec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationMint,
			fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, trackedConvID, "tracked-mint-1"))
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("mint against a tracked conversation = %d, want 501; body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("an unknown (untracked) id stays a byte-identical 404 to a local non-member", func(t *testing.T) {
		srv, tracker := newConversationSendServerWithTracking(t)
		track(t, tracker)
		alice := enrolAndAuthenticate(t, srv, "alice")
		bob := enrolAndAuthenticate(t, srv, "bob")
		dave := enrolAndAuthenticate(t, srv, "dave") // not a member of the local conv

		// A local conversation dave is not a member of -> leak-less 404.
		localConv := createConversation(t, srv, alice, []string{bob.id}, "conv-create-tr")
		nonMember := authed(t, srv, dave, http.MethodPost, httpapi.RouteConversationMint,
			fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, localConv, "dave-key"))
		if nonMember.Code != http.StatusNotFound {
			t.Fatalf("local non-member mint = %d, want 404; body %s", nonMember.Code, nonMember.Body.String())
		}

		// A genuinely-unknown id (neither local nor tracked) -> 404.
		unknown := trackedPeerBusID + ".22222222-2222-4222-8222-222222222222"
		unknownRec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationMint,
			fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, unknown, "unknown-key"))
		if unknownRec.Code != http.StatusNotFound {
			t.Fatalf("unknown-id mint = %d, want 404; body %s", unknownRec.Code, unknownRec.Body.String())
		}

		// The two 404s must be BYTE-IDENTICAL: an unknown id must be
		// indistinguishable from a conversation the caller may not see (the
		// leak-less choice, preserved by this change).
		if !bytes.Equal(nonMember.Body.Bytes(), unknownRec.Body.Bytes()) {
			t.Fatalf("the unknown-id 404 body %q differs from the local non-member 404 body %q; they must be byte-identical", unknownRec.Body.String(), nonMember.Body.String())
		}
	})

	t.Run("the 501 for a tracked conversation is DISTINCT from the 404 for an unknown id", func(t *testing.T) {
		srv, tracker := newConversationSendServerWithTracking(t)
		track(t, tracker)
		alice := enrolAndAuthenticate(t, srv, "alice")

		trackedRec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationMint,
			fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, trackedConvID, "tracked-mint-2"))
		unknown := trackedPeerBusID + ".33333333-3333-4333-8333-333333333333"
		unknownRec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationMint,
			fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, unknown, "unknown-mint-2"))

		if trackedRec.Code == unknownRec.Code {
			t.Fatalf("tracked mint and unknown mint both returned %d; a tracked conversation must be distinguishable from an unknown id (501 vs 404)", trackedRec.Code)
		}
		if bytes.Equal(trackedRec.Body.Bytes(), unknownRec.Body.Bytes()) {
			t.Fatalf("tracked and unknown responses share a body %q; the tracked case must name its distinct situation", trackedRec.Body.String())
		}
	})

	t.Run("body.Sender does not change the tracked-path outcome (principal is the context identity, invariant 3)", func(t *testing.T) {
		srv, tracker := newConversationSendServerWithTracking(t)
		track(t, tracker)
		alice := enrolAndAuthenticate(t, srv, "alice")

		// A hostile body claiming a DIFFERENT sender must not steer the outcome:
		// the tracked-path decision is made on the AUTHENTICATED principal
		// (conversationSendPrincipal -> AgentIDFromContext), and body.Sender is
		// never consulted here. The send still resolves to 501.
		spoofed := convSendBody(trackedConvID, b64("spoof"), "tracked-send-spoof", "someone.else", msgTestBusID+"-2", 2)
		rec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationSend, spoofed)
		if rec.Code != http.StatusNotImplemented {
			t.Fatalf("send with a spoofed body.Sender into a tracked conversation = %d, want 501 (body.Sender must not steer the outcome); body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("a tracked-conversation refusal does not disconnect and the server keeps serving (invariant 10)", func(t *testing.T) {
		srv, tracker := newConversationSendServerWithTracking(t)
		track(t, tracker)
		alice := enrolAndAuthenticate(t, srv, "alice")

		// The refusal is an ordinary HTTP response, never a connection drop: a
		// merely-buggy or non-member client is refused-not-disconnected. A second
		// request on the same server still succeeds, which is what "did not
		// disconnect" means for the httptest handler.
		first := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationSend,
			convSendBody(trackedConvID, b64("first"), "tracked-nodrop-1", alice.id, msgTestBusID+"-3", 3))
		if first.Code != http.StatusNotImplemented {
			t.Fatalf("first tracked send = %d, want 501; body %s", first.Code, first.Body.String())
		}
		second := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationSend,
			convSendBody(trackedConvID, b64("second"), "tracked-nodrop-2", alice.id, msgTestBusID+"-4", 4))
		if second.Code != http.StatusNotImplemented {
			t.Fatalf("second tracked send = %d, want 501 (the server must keep serving after a refusal); body %s", second.Code, second.Body.String())
		}
	})
}
