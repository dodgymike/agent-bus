package client

// INVMINT-5: (*Operator).ListInvites and (*Operator).RevokeInvite against a
// pinned-TLS stub bus that runs the real operator session handshake
// (operator_test.go's operatorStubBus handlers) and answers the two invite
// routes from a per-test handler.
//
// Every test here is named TestInviteAdminRevokeAndList* (the task's proof
// pattern).

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// inviteAdminStub wraps an operatorStubBus with the invite list/revoke routes.
type inviteAdminStub struct {
	bus *operatorStubBus

	mu       sync.Mutex
	handler  func(w http.ResponseWriter, r *http.Request)
	invCalls int
	queries  []string
	bodies   []string
}

func newInviteAdminStub(t *testing.T) (*inviteAdminStub, *Operator) {
	t.Helper()
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := &operatorStubBus{
		pub:          priv.Public().(ed25519.PublicKey),
		operatorID:   testOperatorID,
		pending:      map[string]bool{},
		active:       map[string]bool{},
		lifetime:     3600,
		refreshAfter: 2700,
	}
	b.certFP = sha256.Sum256(certDER)
	s := &inviteAdminStub{bus: b}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/operator/session/begin", b.handleBegin)
	mux.HandleFunc("/v1/operator/session/complete", b.handleComplete)
	mux.HandleFunc("/v1/operator/whoami", b.handleWhoAmI)
	invite := func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		authed := b.active[tok] && b.certOK(r)
		b.mu.Unlock()
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		s.mu.Lock()
		s.invCalls++
		s.queries = append(s.queries, r.URL.RawQuery)
		s.bodies = append(s.bodies, string(raw))
		h := s.handler
		s.mu.Unlock()
		if !authed {
			stubWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "operator credential refused"})
			return
		}
		if h == nil {
			stubWriteJSON(w, http.StatusInternalServerError, map[string]string{"error": "no handler"})
			return
		}
		h(w, r)
	}
	mux.HandleFunc(routeOperatorInvites, invite)
	mux.HandleFunc(routeOperatorInviteRevoke, invite)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.requests++
		b.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	b.srv = srv
	return s, newTestOperator(t, b, dir)
}

func (s *inviteAdminStub) set(h func(w http.ResponseWriter, r *http.Request)) {
	s.mu.Lock()
	s.handler = h
	s.mu.Unlock()
}

func (s *inviteAdminStub) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.invCalls
}

func stubInvite(id, state string) map[string]interface{} {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	m := map[string]interface{}{
		"invite_id":  id,
		"bus_id":     "testbus",
		"created_at": now.Format(time.RFC3339Nano),
		"expires_at": now.Add(time.Hour).Format(time.RFC3339Nano),
		"state":      state,
	}
	if state == "revoked" {
		m["revoked_at"] = now.Add(time.Minute).Format(time.RFC3339Nano)
		m["revoked_reason"] = "leaked"
		m["minted_by"] = testOperatorID
	}
	return m
}

const (
	adminInvA = "inv-aaaaaaaaaaaaaaaa"
	adminInvB = "inv-bbbbbbbbbbbbbbbb"
	adminInvC = "inv-cccccccccccccccc"
)

// TestInviteAdminRevokeAndListClientUsageNeverHitsNetwork: a malformed id or
// reason is KindUsage (exit 2) and no request is sent, not even a handshake.
func TestInviteAdminRevokeAndListClientUsageNeverHitsNetwork(t *testing.T) {
	s, op := newInviteAdminStub(t)
	for _, c := range []struct {
		name, id, reason string
	}{
		{"empty id", "", "x"},
		{"bad prefix", "invite-aaaaaaaaaaaaaaaa", "x"},
		{"too short", "inv-aaaa", "x"},
		{"uppercase", "inv-AAAAAAAAAAAAAAAA", "x"},
		{"bad base32 digit", "inv-aaaaaaaaaaaaaaa1", "x"},
		{"too long", "inv-" + strings.Repeat("a", 33), "x"},
		{"trailing newline", adminInvA + "\n", "x"},
		{"empty reason", adminInvA, ""},
		{"reason too long", adminInvA, strings.Repeat("r", MaxInviteRevokeReasonLen+1)},
		{"reason newline", adminInvA, "a\nb"},
		{"reason escape", adminInvA, "a\x1b[31m"},
		{"reason DEL", adminInvA, "a\x7f"},
		{"reason C1", adminInvA, "a\u0085b"},
		{"reason invalid UTF-8", adminInvA, "a\xffb"},
	} {
		_, err := op.RevokeInvite(context.Background(), c.id, c.reason)
		if KindOf(err) != KindUsage || ExitCode(err) != ExitUsage {
			t.Errorf("%s: err = %v (kind %q, exit %d), want KindUsage / exit %d", c.name, err, KindOf(err), ExitCode(err), ExitUsage)
		}
	}
	if _, _, _, n := s.bus.counts(); n != 0 {
		t.Fatalf("usage errors sent %d requests to the bus, want 0", n)
	}
	// Control: the boundary reason is accepted and DOES reach the bus.
	s.set(func(w http.ResponseWriter, r *http.Request) {
		stubWriteJSON(w, http.StatusOK, map[string]interface{}{"invite": stubInvite(adminInvA, "revoked"), "already_revoked": false})
	})
	if _, err := op.RevokeInvite(context.Background(), adminInvA, strings.Repeat("é", MaxInviteRevokeReasonLen/2)); err != nil {
		t.Fatalf("a %d-byte reason: %v", MaxInviteRevokeReasonLen, err)
	}
	if s.calls() != 1 {
		t.Fatalf("revoke calls = %d, want 1", s.calls())
	}
}

// TestInviteAdminRevokeAndListClientRevokeSuccess: the request body is exactly
// {invite_id, reason} and the response is decoded, including already_revoked.
func TestInviteAdminRevokeAndListClientRevokeSuccess(t *testing.T) {
	s, op := newInviteAdminStub(t)
	already := false
	s.set(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != routeOperatorInviteRevoke {
			stubWriteJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method"})
			return
		}
		stubWriteJSON(w, http.StatusOK, map[string]interface{}{"invite": stubInvite(adminInvA, "revoked"), "already_revoked": already})
	})
	for _, want := range []bool{false, true} {
		already = want
		got, err := op.RevokeInvite(context.Background(), adminInvA, "leaked in chat")
		if err != nil {
			t.Fatalf("RevokeInvite: %v", err)
		}
		if got.AlreadyRevoked != want || got.Invite.InviteID != adminInvA || got.Invite.State != "revoked" ||
			got.Invite.RevokedReason != "leaked" || got.Invite.RevokedAt.IsZero() {
			t.Fatalf("RevokeInvite = %+v, want the decoded revocation with already_revoked=%v", got, want)
		}
	}
	s.mu.Lock()
	body := s.bodies[0]
	s.mu.Unlock()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatalf("request body %q: %v", body, err)
	}
	if len(m) != 2 || m["invite_id"] != adminInvA || m["reason"] != "leaked in chat" {
		t.Fatalf("request body = %s, want exactly invite_id and reason", body)
	}
	s.bus.checkNoFailures(t)
}

// TestInviteAdminRevokeAndListClientRevokeRefusals: the route's coded
// refusals are KindRejected (exit 7); a 404 without the code is still
// KindVersionSkew (the route is missing).
func TestInviteAdminRevokeAndListClientRevokeRefusals(t *testing.T) {
	s, op := newInviteAdminStub(t)
	for _, c := range []struct {
		name   string
		status int
		body   map[string]string
		retry  string
		kind   Kind
		exit   int
		code   string
	}{
		{"404 invite_unknown", http.StatusNotFound, map[string]string{"error": "no such invite", "code": ErrorCodeInviteUnknown}, "", KindRejected, ExitRejected, ErrorCodeInviteUnknown},
		{"409 invite_already_redeemed", http.StatusConflict, map[string]string{"error": "redeemed", "code": ErrorCodeInviteAlreadyRedeemed}, "", KindRejected, ExitRejected, ErrorCodeInviteAlreadyRedeemed},
		{"409 invite_busy", http.StatusConflict, map[string]string{"error": "busy", "code": ErrorCodeInviteBusy}, "1", KindRejected, ExitRejected, ErrorCodeInviteBusy},
		{"404 with no code (route missing)", http.StatusNotFound, map[string]string{"error": "not found"}, "", KindVersionSkew, ExitVersionSkew, ""},
		{"404 with an unrelated code", http.StatusNotFound, map[string]string{"error": "not found", "code": "something_else"}, "", KindVersionSkew, ExitVersionSkew, "something_else"},
		{"400 bad request", http.StatusBadRequest, map[string]string{"error": "reason is required"}, "", KindRejected, ExitRejected, ""},
		{"500", http.StatusInternalServerError, map[string]string{"error": "internal error"}, "", KindServer, ExitServer, ""},
	} {
		c := c
		s.set(func(w http.ResponseWriter, r *http.Request) {
			if c.retry != "" {
				w.Header().Set("Retry-After", c.retry)
			}
			stubWriteJSON(w, c.status, c.body)
		})
		_, err := op.RevokeInvite(context.Background(), adminInvA, "x")
		if err == nil {
			t.Fatalf("%s: RevokeInvite succeeded", c.name)
		}
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("%s: err %T is not *Error", c.name, err)
		}
		if e.Kind != c.kind || ExitCode(err) != c.exit || e.Status != c.status || e.Code != c.code {
			t.Errorf("%s: kind %q exit %d status %d code %q; want kind %q exit %d status %d code %q (%v)",
				c.name, e.Kind, ExitCode(err), e.Status, e.Code, c.kind, c.exit, c.status, c.code, err)
		}
		if c.kind == KindRejected && c.code != "" && (strings.Contains(e.Message, "no route") || strings.Contains(e.Remedy, "upgrade the bus")) {
			t.Errorf("%s: a merits refusal is worded as a missing route: %q / %q", c.name, e.Message, e.Remedy)
		}
	}
	s.bus.checkNoFailures(t)
}

// TestInviteAdminRevokeAndListClientRevokeRefusesWrongAnswer: a 200 naming a
// different invite or a non-revoked state is KindServer, not success.
func TestInviteAdminRevokeAndListClientRevokeRefusesWrongAnswer(t *testing.T) {
	s, op := newInviteAdminStub(t)
	for name, inv := range map[string]map[string]interface{}{
		"other invite":  stubInvite(adminInvB, "revoked"),
		"still open":    stubInvite(adminInvA, "open"),
		"unknown state": func() map[string]interface{} { m := stubInvite(adminInvA, "revoked"); m["state"] = "deleted"; return m }(),
		"bad time": func() map[string]interface{} {
			m := stubInvite(adminInvA, "revoked")
			m["revoked_at"] = "yesterday"
			return m
		}(),
	} {
		inv := inv
		s.set(func(w http.ResponseWriter, r *http.Request) {
			stubWriteJSON(w, http.StatusOK, map[string]interface{}{"invite": inv, "already_revoked": false})
		})
		if _, err := op.RevokeInvite(context.Background(), adminInvA, "x"); KindOf(err) != KindServer {
			t.Errorf("%s: err = %v (kind %q), want KindServer", name, err, KindOf(err))
		}
	}
}

// TestInviteAdminRevokeAndListClientListFollowsCursors: ListInvites asks for
// limit=200, passes each next_cursor back as after, and concatenates pages.
func TestInviteAdminRevokeAndListClientListFollowsCursors(t *testing.T) {
	s, op := newInviteAdminStub(t)
	pages := map[string]map[string]interface{}{
		"":   {"invites": []interface{}{stubInvite(adminInvA, "open")}, "next_cursor": "c1"},
		"c1": {"invites": []interface{}{stubInvite(adminInvB, "revoked")}, "next_cursor": "c2"},
		"c2": {"invites": []interface{}{stubInvite(adminInvC, "redeemed")}},
	}
	s.set(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			stubWriteJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method"})
			return
		}
		q := r.URL.Query()
		if q.Get("limit") != "200" {
			stubWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "limit"})
			return
		}
		p, ok := pages[q.Get("after")]
		if !ok {
			stubWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "cursor"})
			return
		}
		stubWriteJSON(w, http.StatusOK, p)
	})
	got, err := op.ListInvites(context.Background())
	if err != nil {
		t.Fatalf("ListInvites: %v", err)
	}
	var ids []string
	for _, inv := range got {
		ids = append(ids, inv.InviteID+":"+inv.State)
	}
	if want := adminInvA + ":open," + adminInvB + ":revoked," + adminInvC + ":redeemed"; strings.Join(ids, ",") != want {
		t.Fatalf("ListInvites = %s, want %s", strings.Join(ids, ","), want)
	}
	s.mu.Lock()
	queries := append([]string(nil), s.queries...)
	s.mu.Unlock()
	if len(queries) != 3 || strings.Contains(queries[0], "after") {
		t.Fatalf("queries = %q, want three pages, the first without after", queries)
	}
	if got[1].RevokedReason != "leaked" || got[1].MintedBy != testOperatorID || got[1].RevokedAt.IsZero() || !got[0].RevokedAt.IsZero() {
		t.Fatalf("decoded views: %+v", got)
	}

	// Empty table: an empty (non-error) result.
	s.set(func(w http.ResponseWriter, r *http.Request) {
		stubWriteJSON(w, http.StatusOK, map[string]interface{}{"invites": []interface{}{}})
	})
	if got, err := op.ListInvites(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("empty list = (%d, %v), want (0, nil)", len(got), err)
	}
	s.bus.checkNoFailures(t)
}

// TestInviteAdminRevokeAndListClientListRefusesBadPaging: a cursor that does
// not advance, a cursor on an empty page, an endless series of cursors, and a
// malformed invite are KindServer; the loop is bounded.
func TestInviteAdminRevokeAndListClientListRefusesBadPaging(t *testing.T) {
	s, op := newInviteAdminStub(t)

	t.Run("cursor repeats", func(t *testing.T) {
		s.set(func(w http.ResponseWriter, r *http.Request) {
			stubWriteJSON(w, http.StatusOK, map[string]interface{}{"invites": []interface{}{stubInvite(adminInvA, "open")}, "next_cursor": "same"})
		})
		before := s.calls()
		if _, err := op.ListInvites(context.Background()); KindOf(err) != KindServer || !strings.Contains(err.Error(), "does not advance") {
			t.Fatalf("a repeating cursor: err = %v, want KindServer 'does not advance'", err)
		}
		if n := s.calls() - before; n != 2 {
			t.Fatalf("a repeating cursor took %d requests, want 2", n)
		}
	})

	t.Run("cursor on an empty page", func(t *testing.T) {
		s.set(func(w http.ResponseWriter, r *http.Request) {
			stubWriteJSON(w, http.StatusOK, map[string]interface{}{"invites": []interface{}{}, "next_cursor": "c-" + r.URL.Query().Get("after")})
		})
		before := s.calls()
		if _, err := op.ListInvites(context.Background()); KindOf(err) != KindServer {
			t.Fatalf("a cursor on an empty page: err = %v, want KindServer", err)
		}
		if n := s.calls() - before; n != 1 {
			t.Fatalf("a cursor on an empty page took %d requests, want 1", n)
		}
	})

	t.Run("cursors never end", func(t *testing.T) {
		s.set(func(w http.ResponseWriter, r *http.Request) {
			stubWriteJSON(w, http.StatusOK, map[string]interface{}{"invites": []interface{}{stubInvite(adminInvA, "open")}, "next_cursor": "c-" + r.URL.Query().Get("after")})
		})
		before := s.calls()
		if _, err := op.ListInvites(context.Background()); KindOf(err) != KindServer {
			t.Fatalf("an endless series of cursors: err = %v, want KindServer", err)
		}
		if n := s.calls() - before; n != maxInviteListPages {
			t.Fatalf("an endless series of cursors took %d requests, want the bound %d", n, maxInviteListPages)
		}
	})

	t.Run("malformed invite", func(t *testing.T) {
		for name, inv := range map[string]map[string]interface{}{
			"bad id":    stubInvite("inv-BAD", "open"),
			"bad state": func() map[string]interface{} { m := stubInvite(adminInvA, "open"); m["state"] = "x"; return m }(),
			"bad time":  func() map[string]interface{} { m := stubInvite(adminInvA, "open"); m["created_at"] = "now"; return m }(),
		} {
			inv := inv
			s.set(func(w http.ResponseWriter, r *http.Request) {
				stubWriteJSON(w, http.StatusOK, map[string]interface{}{"invites": []interface{}{inv}})
			})
			if _, err := op.ListInvites(context.Background()); KindOf(err) != KindServer {
				t.Errorf("%s: err = %v, want KindServer", name, err)
			}
		}
	})

	t.Run("404 is version skew", func(t *testing.T) {
		s.set(func(w http.ResponseWriter, r *http.Request) {
			stubWriteJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		})
		if _, err := op.ListInvites(context.Background()); KindOf(err) != KindVersionSkew {
			t.Fatalf("a 404 on list: err = %v, want KindVersionSkew", err)
		}
	})
}
