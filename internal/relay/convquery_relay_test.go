package relay

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// CONV-XBUS-QUERYROUTE. These exercise the conversation-membership query handler
// (ServeAuthenticated) directly, without the mount: the mount's job of resolving
// the peer principal from the TLS certificate is proven in
// internal/httpapi/peerconvquery_test.go. Here the peer bus id is supplied as the
// Go parameter it must always be, exactly as the mount would.

const (
	cqLocalBus  = "bus-cq-local"
	cqRemoteBus = "bus-cq-remote"
	cqConvID    = cqLocalBus + ".33333333-3333-3333-3333-333333333333"
)

var cqMembers = []string{cqLocalBus + ".alice", cqLocalBus + ".bob", cqRemoteBus + ".carol"}

// cqHandler builds a handler whose resolver answers cqConvID authoritatively with
// cqMembers, is not-authoritative for anything else, and records how it was
// called. admitCalls counts meter admissions.
func cqHandler(t *testing.T) (*ConversationMembersHandler, *cqReached) {
	t.Helper()
	r := &cqReached{}
	h, err := NewConversationMembersHandler(ConvQueryConfig{
		Resolve: func(id string) ([]string, bool, error) {
			r.resolveCalls++
			r.lastID = id
			if id == cqConvID {
				return append([]string(nil), cqMembers...), true, nil
			}
			return nil, false, nil
		},
		Admit: func(peer string) (func(), error) {
			r.admitCalls++
			r.admitPeer = peer
			return func() {}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewConversationMembersHandler: %v", err)
	}
	return h, r
}

type cqReached struct {
	resolveCalls int
	lastID       string
	admitCalls   int
	admitPeer    string
}

// cqPost drives one ServeAuthenticated call and returns the recorder.
func cqPost(t *testing.T, h *ConversationMembersHandler, peerBusID, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, PeerConversationMembersPath, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeAuthenticated(rec, req, peerBusID)
	return rec
}

func cqDecodeErr(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("response body %q is not an ErrorBody: %v", rec.Body.String(), err)
	}
	return body.Error
}

// TestPeerConversationMembersBoundPeerGetsFullMembership is case (a): an
// authenticated peer querying a conversation this bus is the origin of receives
// the FULL member set — CONV-XBUS-POLICY answers any bound peer with no membership
// gate on the asker.
func TestPeerConversationMembersBoundPeerGetsFullMembership(t *testing.T) {
	h, reached := cqHandler(t)
	body, _ := json.Marshal(PeerConversationMembersRequest{ConversationID: cqConvID})
	rec := cqPost(t, h, cqRemoteBus, "application/json", string(body))

	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	var resp PeerConversationMembersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v; body %s", err, rec.Body.String())
	}
	if resp.ProtocolVersion != ConvQueryWireVersion {
		t.Errorf("response protocol_version = %d, want %d", resp.ProtocolVersion, ConvQueryWireVersion)
	}
	if strings.Join(resp.Recipients, ",") != strings.Join(cqMembers, ",") {
		t.Errorf("recipients = %v, want the full member set %v", resp.Recipients, cqMembers)
	}
	if reached.admitCalls != 1 || reached.admitPeer != cqRemoteBus {
		t.Errorf("admit calls=%d peer=%q, want 1 admission for the authenticated peer %q", reached.admitCalls, reached.admitPeer, cqRemoteBus)
	}
}

// TestPeerConversationMembersNotOriginIsNotAuthoritative is case (b): a bus that
// holds no local record answers the DISTINCT not-authoritative code, not a 200
// with an empty set and not a generic error.
func TestPeerConversationMembersNotOriginIsNotAuthoritative(t *testing.T) {
	h, _ := cqHandler(t)
	body, _ := json.Marshal(PeerConversationMembersRequest{ConversationID: cqLocalBus + ".99999999-9999-9999-9999-999999999999"})
	rec := cqPost(t, h, cqRemoteBus, "application/json", string(body))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST = %d, want 404 for a conversation this bus is not the origin of; body %s", rec.Code, rec.Body.String())
	}
	if code := cqDecodeErr(t, rec); code != CodeNotAuthoritative {
		t.Errorf("error code = %q, want %q (a distinct signal the caller forwards on toward the origin)", code, CodeNotAuthoritative)
	}
}

// TestPeerConversationMembersEmptyPeerIsRefused is case (c) at the relay layer:
// ServeAuthenticated with no peer bus id is the mount-forgot-the-principal case,
// answered as OUR fault (500) and NEVER treated as an anonymous-but-allowed query.
// The end-to-end "an unbound certificate is refused by RequirePeerPrincipal" is
// proven in the httpapi package, where that gate lives.
func TestPeerConversationMembersEmptyPeerIsRefused(t *testing.T) {
	h, reached := cqHandler(t)
	body, _ := json.Marshal(PeerConversationMembersRequest{ConversationID: cqConvID})
	rec := cqPost(t, h, "", "application/json", string(body))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("POST with empty peer bus id = %d, want 500; body %s", rec.Code, rec.Body.String())
	}
	if reached.resolveCalls != 0 {
		t.Errorf("the resolver ran %d times for a request with no authenticated peer; it must never run", reached.resolveCalls)
	}
}

// TestPeerConversationMembersMalformedInput is case (d): every malformed or absent
// input is a clean 4xx and never a panic.
func TestPeerConversationMembersMalformedInput(t *testing.T) {
	cases := []struct {
		name        string
		contentType string
		body        string
		wantStatus  int
		wantCode    string
		wantResolve bool // did the resolver run
	}{
		{
			name:        "empty conversation_id",
			contentType: "application/json",
			body:        `{"conversation_id":""}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "absent conversation_id",
			contentType: "application/json",
			body:        `{}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "oversized conversation_id",
			contentType: "application/json",
			body:        `{"conversation_id":"` + strings.Repeat("z", 200) + `"}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "unparseable JSON",
			contentType: "application/json",
			body:        `{not json`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "unknown field (strict decode)",
			contentType: "application/json",
			body:        `{"conversation_id":"` + cqConvID + `","peer_bus":"bus-evil"}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeInvalidRequest,
		},
		{
			name:        "unsupported wire version",
			contentType: "application/json",
			body:        `{"protocol_version":999,"conversation_id":"` + cqConvID + `"}`,
			wantStatus:  http.StatusBadRequest,
			wantCode:    CodeUnsupportedConvQueryVersion,
		},
		{
			name:        "wrong content type",
			contentType: "text/plain",
			body:        `{"conversation_id":"` + cqConvID + `"}`,
			wantStatus:  http.StatusUnsupportedMediaType,
			wantCode:    CodeUnsupportedMediaType,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			h, reached := cqHandler(t)
			rec := cqPost(t, h, cqRemoteBus, tc.contentType, tc.body)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if code := cqDecodeErr(t, rec); code != tc.wantCode {
				t.Errorf("error code = %q, want %q", code, tc.wantCode)
			}
			if reached.resolveCalls != 0 && !tc.wantResolve {
				t.Errorf("the resolver ran on a malformed request that should have been refused before it")
			}
		})
	}
}

// TestPeerConversationMembersAbsentVersionReadsAsV1 pins the backward-compatible
// read: a frame that omits protocol_version is a v1 frame and is answered, not
// refused.
func TestPeerConversationMembersAbsentVersionReadsAsV1(t *testing.T) {
	h, _ := cqHandler(t)
	// No protocol_version field at all.
	rec := cqPost(t, h, cqRemoteBus, "application/json", `{"conversation_id":"`+cqConvID+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("a versionless frame gave %d, want 200 (absent reads as v1); body %s", rec.Code, rec.Body.String())
	}
}

// TestPeerConversationMembersMethodNotAllowed proves a non-POST is 405 before any
// resolution.
func TestPeerConversationMembersMethodNotAllowed(t *testing.T) {
	h, reached := cqHandler(t)
	req := httptest.NewRequest(http.MethodGet, PeerConversationMembersPath, nil)
	rec := httptest.NewRecorder()
	h.ServeAuthenticated(rec, req, cqRemoteBus)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d, want 405; body %s", rec.Code, rec.Body.String())
	}
	if reached.resolveCalls != 0 {
		t.Errorf("the resolver ran on a non-POST")
	}
}

// TestPeerConversationMembersConstructorRejectsMissingCallbacks proves the two
// required callbacks are enforced at construction, so a route that could answer
// nothing or run unmetered cannot be built.
func TestPeerConversationMembersConstructorRejectsMissingCallbacks(t *testing.T) {
	admit := func(string) (func(), error) { return func() {}, nil }
	resolve := func(string) ([]string, bool, error) { return nil, false, nil }

	if _, err := NewConversationMembersHandler(ConvQueryConfig{Admit: admit}); err == nil {
		t.Error("built a handler with a nil Resolve; it must fail at construction")
	}
	if _, err := NewConversationMembersHandler(ConvQueryConfig{Resolve: resolve}); err == nil {
		t.Error("built a handler with a nil Admit; it must fail at construction")
	}
	if _, err := NewConversationMembersHandler(ConvQueryConfig{Resolve: resolve, Admit: admit, MaxRequestBytes: -1}); err == nil {
		t.Error("built a handler with a negative MaxRequestBytes; it must fail at construction")
	}
	// The positive control: an otherwise-valid config succeeds.
	if _, err := NewConversationMembersHandler(ConvQueryConfig{Resolve: resolve, Admit: admit}); err != nil {
		t.Errorf("a valid config was refused: %v", err)
	}
}
