package httpapi

// CONV-TRACK-WIRE — the tracked-conversation lookup route.
//
// This is an INTERNAL test so it can inject an authenticated principal into the
// request context directly (the context key is unexported) and drive the handler
// without standing up the session middleware. The route's AUTHENTICATION is proved
// elsewhere: it is registered through s.route behind the default-deny
// authMiddleware and is not on unauthenticatedRoutes, exactly like every other
// messaging route.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
)

// fakeTracking is a ConversationTracking stub: it reports one known tracked
// conversation and its peer, and "not tracked" for everything else.
type fakeTracking struct {
	id   string
	peer string
}

func (f fakeTracking) IsTracked(id string) bool { return id == f.id }

func (f fakeTracking) TrackingPeer(id string) (string, bool) {
	if id == f.id {
		return f.peer, true
	}
	return "", false
}

// trackedServer builds a minimal server carrying only what handleConversationTracked
// reads: a logger and the tracking seam.
func trackedServer(tracking ConversationTracking) *Server {
	return &Server{
		log:                  logging.New(io.Discard, logging.LevelError),
		conversationTracking: tracking,
	}
}

// trackedRequest builds a GET request with an authenticated principal in context,
// so the handler's default-deny fail-closed check passes.
func trackedRequest(convID string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, RouteConversationTracked+"?conversation_id="+convID, nil)
	ctx := context.WithValue(r.Context(), ctxKeyPrincipal, auth.Principal{AgentID: "wirebus.alpha-1"})
	return r.WithContext(ctx)
}

func TestConversationTrackedRouteReportsTrackedAndPeer(t *testing.T) {
	conv, err := store.NewConversationID("peerbus")
	if err != nil {
		t.Fatalf("NewConversationID: %v", err)
	}
	s := trackedServer(fakeTracking{id: conv, peer: "peerbus"})

	rec := httptest.NewRecorder()
	s.handleConversationTracked(rec, trackedRequest(conv))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var body ConversationTrackedResponseBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding body %q: %v", rec.Body.String(), err)
	}
	if !body.Tracked {
		t.Fatalf("tracked = false, want true for a tracked conversation")
	}
	if body.TrackingPeer != "peerbus" {
		t.Fatalf("tracking_peer = %q, want %q", body.TrackingPeer, "peerbus")
	}
	if body.ConversationID != conv {
		t.Fatalf("conversation_id = %q, want %q", body.ConversationID, conv)
	}
}

func TestConversationTrackedRouteReportsUntracked(t *testing.T) {
	conv, err := store.NewConversationID("peerbus")
	if err != nil {
		t.Fatalf("NewConversationID: %v", err)
	}
	// The tracker knows a DIFFERENT conversation, so this one is a genuine miss.
	other, err := store.NewConversationID("peerbus")
	if err != nil {
		t.Fatalf("NewConversationID: %v", err)
	}
	s := trackedServer(fakeTracking{id: other, peer: "peerbus"})

	rec := httptest.NewRecorder()
	s.handleConversationTracked(rec, trackedRequest(conv))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 for an untracked conversation; body=%s", rec.Code, rec.Body.String())
	}
	var body ConversationTrackedResponseBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding body: %v", err)
	}
	if body.Tracked {
		t.Fatalf("tracked = true, want false for a conversation this bus does not track")
	}
	if body.TrackingPeer != "" {
		t.Fatalf("tracking_peer = %q, want empty for an untracked conversation", body.TrackingPeer)
	}
}

func TestConversationTrackedRouteRejectsMalformedID(t *testing.T) {
	s := trackedServer(fakeTracking{id: "peerbus.does-not-matter", peer: "peerbus"})

	rec := httptest.NewRecorder()
	s.handleConversationTracked(rec, trackedRequest("not-a-valid-conversation-id"))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a malformed conversation_id; body=%s", rec.Code, rec.Body.String())
	}
}
