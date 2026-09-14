package httpapi

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/relay"
	"github.com/dodgymike/agent-bus/internal/store"
)

// CONV-XBUS-QUERYROUTE. End-to-end through the mount and RequirePeerPrincipal: the
// half the relay-package tests cannot cover is that the peer bus id reaching the
// handler is the one RESOLVED FROM THE TLS CLIENT CERTIFICATE, and that an unbound
// certificate is refused by the gate before the handler runs.

// cqQueryRequest builds a POST to the conversation-membership query route carrying
// the given client certificates, exactly as the peer gate would see them.
func cqQueryRequest(t *testing.T, conversationID string, certs []*x509.Certificate) *http.Request {
	t.Helper()
	body, err := json.Marshal(relay.PeerConversationMembersRequest{ConversationID: conversationID})
	if err != nil {
		t.Fatalf("marshal query: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, relay.PeerConversationMembersPath, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if certs != nil {
		req.TLS = &tls.ConnectionState{PeerCertificates: certs}
	}
	return req
}

// TestPeerConversationMembersBoundPeerReceivesMembership is case (a) end-to-end: a
// certificate bound to pmRemoteBus reaches the handler AS pmRemoteBus (cert-
// resolved, never a body field), and the origin returns the full member set —
// CONV-XBUS-POLICY answers any bound peer with no membership gate on the asker.
func TestPeerConversationMembersBoundPeerReceivesMembership(t *testing.T) {
	bound := pmCert(t, pmRemoteBus)
	res := &pmResolver{bound: map[buscert.Fingerprint]string{buscert.FingerprintOf(bound): pmRemoteBus}}
	var reached pmReached
	srv, _ := pmServer(t, pmSurface(t, &reached), res, nil)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, cqQueryRequest(t, pmConvID, []*x509.Certificate{bound}))

	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d, want 200; body %s", rec.Code, rec.Body.String())
	}
	var resp relay.PeerConversationMembersResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding response: %v; body %s", err, rec.Body.String())
	}
	if strings.Join(resp.Recipients, ",") != strings.Join(pmConvMembers, ",") {
		t.Errorf("recipients = %v, want the full member set %v", resp.Recipients, pmConvMembers)
	}
	// THE LOAD-BEARING ASSERTION: the id the handler was told is the CERT-RESOLVED
	// one, not anything the body could carry.
	if reached.convPeerBusID != pmRemoteBus {
		t.Errorf("the handler was told peer bus %q, want the certificate-resolved %q; a peer id must come from the TLS certificate, never the frame", reached.convPeerBusID, pmRemoteBus)
	}
	if reached.convCalls != 1 {
		t.Errorf("resolver ran %d times, want exactly 1", reached.convCalls)
	}
}

// TestPeerConversationMembersUnknownConversationIsNotAuthoritative is case (b):
// the origin bus answers the distinct not-authoritative code for a conversation it
// holds no local record for.
func TestPeerConversationMembersUnknownConversationIsNotAuthoritative(t *testing.T) {
	bound := pmCert(t, pmRemoteBus)
	res := &pmResolver{bound: map[buscert.Fingerprint]string{buscert.FingerprintOf(bound): pmRemoteBus}}
	var reached pmReached
	srv, _ := pmServer(t, pmSurface(t, &reached), res, nil)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, cqQueryRequest(t, pmConvUnknownID, []*x509.Certificate{bound}))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("POST = %d, want 404 not-authoritative; body %s", rec.Code, rec.Body.String())
	}
	var body relay.ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding error body: %v; %s", err, rec.Body.String())
	}
	if body.Error != relay.CodeNotAuthoritative {
		t.Errorf("error code = %q, want %q", body.Error, relay.CodeNotAuthoritative)
	}
}

// TestPeerConversationMembersUnboundCertRefused is case (c): a certificate bound
// to nobody (and no certificate at all) is refused by RequirePeerPrincipal with
// the one fixed reason, and the handler NEVER runs.
func TestPeerConversationMembersUnboundCertRefused(t *testing.T) {
	bound := pmCert(t, pmRemoteBus)
	stranger := pmCert(t, "bus-cq-stranger")
	res := &pmResolver{bound: map[buscert.Fingerprint]string{buscert.FingerprintOf(bound): pmRemoteBus}}

	cases := []struct {
		name  string
		certs []*x509.Certificate
	}{
		{name: "no TLS at all", certs: nil},
		{name: "TLS but no client certificate", certs: []*x509.Certificate{}},
		{name: "a certificate bound to nobody", certs: []*x509.Certificate{stranger}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var reached pmReached
			srv, _ := pmServer(t, pmSurface(t, &reached), res, nil)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, cqQueryRequest(t, pmConvID, tc.certs))

			if rec.Code != http.StatusForbidden {
				t.Fatalf("POST = %d, want 403 from the peer gate; body %s", rec.Code, rec.Body.String())
			}
			var body ErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("refusal body is not the standard envelope: %v (%s)", err, rec.Body.String())
			}
			if body.Error != peerPrincipalRefusal {
				t.Errorf("refusal reason = %q, want the one fixed string %q", body.Error, peerPrincipalRefusal)
			}
			// The whole point of case (c): the handler must not have run.
			if reached.convCalls != 0 {
				t.Errorf("the resolver ran %d time(s) for an unbound caller; RequirePeerPrincipal must refuse before the handler", reached.convCalls)
			}
		})
	}
}

// TestPeerConversationMembersMalformedBodyIsCleanBadRequest is case (d): a bound
// peer sending an empty conversation_id gets a clean 400, not a panic and not a
// not-authoritative answer.
func TestPeerConversationMembersMalformedBodyIsCleanBadRequest(t *testing.T) {
	bound := pmCert(t, pmRemoteBus)
	res := &pmResolver{bound: map[buscert.Fingerprint]string{buscert.FingerprintOf(bound): pmRemoteBus}}
	var reached pmReached
	srv, _ := pmServer(t, pmSurface(t, &reached), res, nil)

	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, cqQueryRequest(t, "", []*x509.Certificate{bound}))

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty conversation_id = %d, want 400; body %s", rec.Code, rec.Body.String())
	}
	var body relay.ErrorBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding error body: %v; %s", err, rec.Body.String())
	}
	if body.Error != relay.CodeInvalidRequest {
		t.Errorf("error code = %q, want %q", body.Error, relay.CodeInvalidRequest)
	}
	if reached.convCalls != 0 {
		t.Errorf("resolver ran on an empty conversation_id; it must be refused before resolution")
	}
}

// cqFakeLookup is a ConversationLookup returning one fixed record.
type cqFakeLookup struct {
	rec   store.ConversationRecord
	found bool
}

func (l cqFakeLookup) Get(string) (store.ConversationRecord, bool) { return l.rec, l.found }

// TestPeerConversationMembersResolverReusesLocalLogic proves the composition-root
// resolver returns the SAME creator-first, de-duplicated member set the local send
// route resolves (conversationMembers), and reports not-authoritative for an id
// with no local record — so a peer and a local sender can never disagree about a
// conversation's membership (invariant 1).
func TestPeerConversationMembersResolverReusesLocalLogic(t *testing.T) {
	rec := store.ConversationRecord{
		ID:         pmConvID,
		Creator:    pmLocalBus + ".alice",
		Recipients: []string{pmLocalBus + ".bob", pmLocalBus + ".alice", pmRemoteBus + ".carol"}, // creator repeated on purpose
	}
	resolve := PeerConversationMembersResolver(cqFakeLookup{rec: rec, found: true})
	members, authoritative, err := resolve(pmConvID)
	if err != nil {
		t.Fatalf("resolve returned error: %v", err)
	}
	if !authoritative {
		t.Fatal("a found record must be authoritative")
	}
	want := conversationMembers(rec) // the SAME helper the local routes use
	if strings.Join(members, ",") != strings.Join(want, ",") {
		t.Errorf("members = %v, want the local membership %v (creator first, de-duplicated)", members, want)
	}

	// Not the origin: no local record -> not authoritative, no error.
	resolveMiss := PeerConversationMembersResolver(cqFakeLookup{found: false})
	_, authoritative, err = resolveMiss(pmConvUnknownID)
	if err != nil {
		t.Fatalf("a missing record must not be an error: %v", err)
	}
	if authoritative {
		t.Error("a conversation with no local record must be reported not-authoritative")
	}
}
