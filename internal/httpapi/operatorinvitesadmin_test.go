package httpapi

// INVMINT-5: GET /v1/operator/invites and POST /v1/operator/invites/revoke
// over real mutual TLS, reusing the INVMINT-3 mint rig (operatorinvites_test.go)
// and the INVMINT-8 operator rig (operatorsession_invmint8_test.go).
//
// GUARD: TestInviteAdminRevokeAndListViewFieldSetIsPinned pins the list/revoke
// view's field set so a secret or digest field cannot be added to the wire by
// accident. Editing it is a guard change; the security gate is mandatory.
//
// Every test here is named TestInviteAdminRevokeAndList* (the task's proof
// pattern).

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/invite"
	"github.com/dodgymike/agent-bus/internal/logging"
)

func (r *mintRig) list(c *http.Client, token, query string) opResp {
	p := RouteOperatorInvites
	if query != "" {
		p += "?" + query
	}
	return r.do(c, http.MethodGet, p, token, nil)
}

func (r *mintRig) revoke(c *http.Client, token string, body interface{}) opResp {
	return r.do(c, http.MethodPost, RouteOperatorInviteRevoke, token, body)
}

func revokeBody(id, reason string) OperatorInviteRevokeRequest {
	return OperatorInviteRevokeRequest{InviteID: id, Reason: reason}
}

// adminMintOnline mints through the online route and returns the response.
func (r *mintRig) adminMintOnline(t *testing.T, op *opPrincipal, tok, label, key string) OperatorInviteMintResponse {
	t.Helper()
	got := r.mint(op.client, tok, mintBody(label, 3600, key))
	if got.status != http.StatusCreated {
		t.Fatalf("mint %s = %d; body %s", key, got.status, got.body)
	}
	var resp OperatorInviteMintResponse
	opDecode(t, got.body, &resp)
	return resp
}

// adminRedeem spends an invite through the store's standalone path.
func adminRedeem(t *testing.T, st *invite.Store, id, secret string) {
	t.Helper()
	_, err := st.Redeem(invite.RedeemRequest{
		InviteID:    id,
		Secret:      secret,
		Key:         "k-admin-redeem",
		Fingerprint: idem.ComputeFingerprint([]byte("payload")),
	}, invite.Result{
		AgentID:         opTestBusID + ".redeemer",
		Response:        json.RawMessage(`{"agent_id":"` + opTestBusID + `.redeemer","token":"tok-redeem-result-marker"}`),
		CertFingerprint: [invite.DigestSize]byte{0xab, 0xcd},
	})
	if err != nil {
		t.Fatalf("Redeem(%s): %v", id, err)
	}
}

// assertRevokeLogged requires the successful-revoke log line ("online invite
// revoke" with already_revoked) to name both the invite and the operator. That
// line is the only attribution of an online revocation: the durable record and
// the wire view carry no revoker.
func assertRevokeLogged(t *testing.T, logs, inviteID, operatorID string) {
	t.Helper()
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "online invite revoke") && strings.Contains(line, "already_revoked") &&
			strings.Contains(line, inviteID) && strings.Contains(line, operatorID) {
			return
		}
	}
	t.Fatalf("no \"online invite revoke\" log line attributes the revocation of %s to %s:\n%s", inviteID, operatorID, logs)
}

func wantCode(t *testing.T, got opResp, status int, code, what string) {
	t.Helper()
	if got.status != status {
		t.Fatalf("%s: status = %d, want %d; body %s", what, got.status, status, got.body)
	}
	var e ErrorResponse
	opDecode(t, got.body, &e)
	if e.Code != code {
		t.Fatalf("%s: code = %q, want %q; body %s", what, e.Code, code, got.body)
	}
	if got.header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%s: Cache-Control = %q, want no-store", what, got.header.Get("Cache-Control"))
	}
}

// TestInviteAdminRevokeAndListViewFieldSetIsPinned: OperatorInviteView has
// exactly these fields, all scalars, and none can carry a secret or digest.
func TestInviteAdminRevokeAndListViewFieldSetIsPinned(t *testing.T) {
	t.Parallel()
	str, boolean := reflect.TypeOf(""), reflect.TypeOf(false)
	want := map[string]struct {
		typ reflect.Type
		tag string
	}{
		"InviteID":      {str, "invite_id"},
		"BusID":         {str, "bus_id"},
		"Label":         {str, "label,omitempty"},
		"CreatedAt":     {str, "created_at"},
		"ExpiresAt":     {str, "expires_at"},
		"State":         {str, "state"},
		"Expired":       {boolean, "expired,omitempty"},
		"MintedBy":      {str, "minted_by,omitempty"},
		"RedeemedAt":    {str, "redeemed_at,omitempty"},
		"RedeemedBy":    {str, "redeemed_by,omitempty"},
		"RevokedAt":     {str, "revoked_at,omitempty"},
		"RevokedReason": {str, "revoked_reason,omitempty"},
	}
	rt := reflect.TypeOf(OperatorInviteView{})
	if rt.NumField() != len(want) {
		t.Errorf("OperatorInviteView has %d fields, want exactly %d", rt.NumField(), len(want))
	}
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		w, ok := want[f.Name]
		if !ok {
			t.Errorf("OperatorInviteView has an unexpected field %q (%s).\n"+
				"This view goes to an operator over the wire. It must never carry the invite secret, its\n"+
				"digest, the mint/redeem idempotency digests, the redeem key, the stored redemption result\n"+
				"or the bound certificate digest. If the field is genuinely safe, add it here DELIBERATELY;\n"+
				"this is a GUARD change and needs the security gate.", f.Name, f.Type)
			continue
		}
		if f.Type != w.typ {
			t.Errorf("OperatorInviteView.%s is %s, want %s", f.Name, f.Type, w.typ)
		}
		if got := f.Tag.Get("json"); got != w.tag {
			t.Errorf("OperatorInviteView.%s json tag = %q, want %q", f.Name, got, w.tag)
		}
		lower := strings.ToLower(f.Name + " " + f.Tag.Get("json"))
		for _, bad := range []string{"secret", "sha256", "digest", "key", "result", "cert", "fingerprint"} {
			if strings.Contains(lower, bad) {
				t.Errorf("OperatorInviteView.%s (%s) names %q", f.Name, f.Tag.Get("json"), bad)
			}
		}
	}
	// The envelopes carry the view and nothing else of substance.
	for _, c := range []struct {
		v    interface{}
		want string
	}{
		{OperatorInviteListResponse{}, "Invites:invites,NextCursor:next_cursor,omitempty"},
		{OperatorInviteRevokeResponse{}, "AlreadyRevoked:already_revoked,Invite:invite"},
		{OperatorInviteRevokeRequest{}, "InviteID:invite_id,Reason:reason"},
	} {
		rt := reflect.TypeOf(c.v)
		var got []string
		for i := 0; i < rt.NumField(); i++ {
			got = append(got, rt.Field(i).Name+":"+rt.Field(i).Tag.Get("json"))
		}
		sort.Strings(got)
		if strings.Join(got, ",") != c.want {
			t.Errorf("%s fields = %s, want %s", rt.Name(), strings.Join(got, ","), c.want)
		}
	}
}

// TestInviteAdminRevokeAndListRoutesMounted: both routes need an operator
// service and an invite store, NOT the bus fingerprint, and neither is on the
// unauthenticated allow-list.
func TestInviteAdminRevokeAndListRoutesMounted(t *testing.T) {
	t.Parallel()
	st, err := invite.NewStore(invite.StoreOptions{BusID: opTestBusID, Durable: &memInviteLog{}})
	if err != nil {
		t.Fatalf("invite.NewStore: %v", err)
	}
	r := newOpRig(t)
	routes := func(s *Server) map[string]bool {
		m := map[string]bool{}
		for _, p := range s.OperatorRoutes() {
			m[p] = true
		}
		return m
	}
	lg := func() *logging.Logger { return logging.New(&opLockedBuffer{}, logging.LevelDebug) }

	noFP := routes(New(Options{Identity: StaticIdentity(opTestBusID), Logger: lg(), Operators: r.ops, Invites: st}))
	if !noFP[RouteOperatorInvites] || !noFP[RouteOperatorInviteRevoke] {
		t.Fatalf("without a bus fingerprint the list/revoke routes are not mounted: %v", noFP)
	}
	if noFP[RouteOperatorInviteMint] {
		t.Fatal("control: the mint route is mounted without a fingerprint")
	}
	noInv := routes(New(Options{Identity: StaticIdentity(opTestBusID), Logger: lg(), Operators: r.ops, BusCertFingerprint: testBusFP()}))
	if noInv[RouteOperatorInvites] || noInv[RouteOperatorInviteRevoke] {
		t.Fatalf("without an invite store the list/revoke routes are mounted: %v", noInv)
	}
	noOps := routes(New(Options{Identity: StaticIdentity(opTestBusID), Logger: lg(), Invites: st, BusCertFingerprint: testBusFP()}))
	if len(noOps) != 0 {
		t.Fatalf("without an operator service operator routes are mounted: %v", noOps)
	}
	for _, p := range []string{RouteOperatorInvites, RouteOperatorInviteRevoke} {
		if IsUnauthenticatedRoute(p) {
			t.Errorf("%s is on the unauthenticated allow-list", p)
		}
		for _, a := range UnauthenticatedRoutes() {
			if a == p {
				t.Errorf("UnauthenticatedRoutes() contains %s", p)
			}
		}
		if !strings.HasPrefix(p, "/v1/operator/") {
			t.Errorf("%s is outside /v1/operator/", p)
		}
		if typ, ok := (New(Options{Identity: StaticIdentity(opTestBusID), Logger: lg(), Operators: r.ops, Invites: st})).operatorRoute(p); !ok || typ != operatorRouteAction {
			t.Errorf("%s: operator route class = (%v, %v), want ACTION", p, typ, ok)
		}
	}
}

// TestInviteAdminRevokeAndListRefusesNonOperators: no token, an agent token
// (over either certificate) and another operator's token are refused with the
// one fixed body, on both routes, and nothing is written.
func TestInviteAdminRevokeAndListRefusesNonOperators(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("owner")
	other := r.addOperator("other")
	agent, agentTok := r.addAgent("worker")
	opTok := r.handshake(op)
	m, err := r.invites.Mint(invite.MintRequest{})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	writes := ml.writes()
	body := revokeBody(m.ID, "auth test")

	for _, c := range []struct {
		what   string
		client *http.Client
		tok    string
		status int
	}{
		{"no bearer", op.client, "", http.StatusUnauthorized},
		{"agent token over the agent's certificate", agent.client, agentTok, http.StatusUnauthorized},
		{"agent token over an operator's certificate", op.client, agentTok, http.StatusUnauthorized},
		{"operator token over another operator's certificate", other.client, opTok, http.StatusForbidden},
		{"no client certificate", r.clientFor(nil), opTok, http.StatusUnauthorized},
	} {
		opWantRefused(t, r.list(c.client, c.tok, ""), c.status, "list: "+c.what)
		opWantRefused(t, r.revoke(c.client, c.tok, body), c.status, "revoke: "+c.what)
	}
	if ml.writes() != writes {
		t.Fatalf("refused requests wrote %d records", ml.writes()-writes)
	}
	if rec, _ := r.invites.Lookup(m.ID); rec.State != invite.StateOpen {
		t.Fatalf("after refused revokes the invite is %s, want open", rec.State)
	}
	// Control: the operator itself is served.
	if got := r.list(op.client, opTok, ""); got.status != http.StatusOK {
		t.Fatalf("control list = %d; body %s", got.status, got.body)
	}
	if got := r.revoke(op.client, opTok, body); got.status != http.StatusOK {
		t.Fatalf("control revoke = %d; body %s", got.status, got.body)
	}
	r.tokens = append(r.tokens, opTok)
	r.assertNoTokenLogged()
}

// TestInviteAdminRevokeAndListMethods: GET on revoke and POST on list are 405.
func TestInviteAdminRevokeAndListMethods(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("methods")
	tok := r.handshake(op)
	if got := r.do(op.client, http.MethodGet, RouteOperatorInviteRevoke, tok, nil); got.status != http.StatusMethodNotAllowed {
		t.Errorf("GET revoke = %d, want 405; body %s", got.status, got.body)
	}
	if got := r.do(op.client, http.MethodPost, RouteOperatorInvites, tok, map[string]string{}); got.status != http.StatusMethodNotAllowed {
		t.Errorf("POST list = %d, want 405; body %s", got.status, got.body)
	}
	if got := r.do(op.client, http.MethodDelete, RouteOperatorInvites, tok, nil); got.status != http.StatusMethodNotAllowed {
		t.Errorf("DELETE list = %d, want 405; body %s", got.status, got.body)
	}
	if ml.writes() != 0 {
		t.Fatalf("wrong-method requests wrote %d records", ml.writes())
	}
}

// TestInviteAdminRevokeAndListRevokeOutcomes drives every revoke status.
func TestInviteAdminRevokeAndListRevokeOutcomes(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("revoker")
	op2 := r.addOperator("second")
	tok := r.handshake(op)
	tok2 := r.handshake(op2)

	online := r.adminMintOnline(t, op, tok, "online one", "k-online")
	offline, err := r.invites.Mint(invite.MintRequest{Label: "offline one"})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	redeemed, err := r.invites.Mint(invite.MintRequest{Label: "redeemed one"})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	adminRedeem(t, r.invites, redeemed.ID, redeemed.Secret)

	t.Run("200 online-minted: no revoked_by on the wire, revoker is in the log", func(t *testing.T) {
		got := r.revoke(op.client, tok, revokeBody(online.InviteID, "leaked in chat"))
		if got.status != http.StatusOK {
			t.Fatalf("revoke = %d; body %s", got.status, got.body)
		}
		if got.header.Get("Cache-Control") != "no-store" {
			t.Fatal("revoke response is cacheable")
		}
		if strings.Contains(got.body, "revoked_by") {
			t.Fatalf("the revocation response carries revoked_by: %s", got.body)
		}
		var resp OperatorInviteRevokeResponse
		opDecode(t, got.body, &resp)
		v := resp.Invite
		if resp.AlreadyRevoked || v.InviteID != online.InviteID || v.State != "revoked" ||
			v.RevokedReason != "leaked in chat" || v.MintedBy != op.id || v.RevokedAt == "" || v.Label != "online one" {
			t.Fatalf("revoke body %+v, want a fresh revocation of %s by %s", resp, online.InviteID, op.id)
		}
		if _, err := time.Parse(time.RFC3339Nano, v.RevokedAt); err != nil {
			t.Fatalf("revoked_at %q is not RFC3339Nano", v.RevokedAt)
		}
		if rec, _ := r.invites.Lookup(online.InviteID); rec.State != invite.StateRevoked {
			t.Fatalf("store after revoke = %s, want revoked", rec.State)
		}
		assertRevokeLogged(t, r.logBuf.String(), online.InviteID, op.id)
	})

	t.Run("200 retry returns the original, writes nothing", func(t *testing.T) {
		writes := ml.writes()
		// A different operator, a different reason: still the ORIGINAL answer.
		got := r.revoke(op2.client, tok2, revokeBody(online.InviteID, "another reason"))
		if got.status != http.StatusOK {
			t.Fatalf("re-revoke = %d; body %s", got.status, got.body)
		}
		var resp OperatorInviteRevokeResponse
		opDecode(t, got.body, &resp)
		if !resp.AlreadyRevoked || resp.Invite.RevokedReason != "leaked in chat" || strings.Contains(got.body, "revoked_by") {
			t.Fatalf("re-revoke body %s, want already_revoked with the original reason and no revoked_by", got.body)
		}
		if strings.EqualFold(got.header.Get("Connection"), "close") {
			t.Fatal("a retry set Connection: close; invariant 10 forbids it")
		}
		if ml.writes() != writes {
			t.Fatalf("a re-revoke wrote %d records, want 0", ml.writes()-writes)
		}
	})

	t.Run("200 offline-minted has no revoked_by on the wire, revoker is in the log", func(t *testing.T) {
		got := r.revoke(op2.client, tok2, revokeBody(offline.ID, "unused"))
		if got.status != http.StatusOK {
			t.Fatalf("revoke = %d; body %s", got.status, got.body)
		}
		if strings.Contains(got.body, "revoked_by") || strings.Contains(got.body, "minted_by") {
			t.Fatalf("an offline-minted invite's revocation carries revoked_by/minted_by: %s", got.body)
		}
		var resp OperatorInviteRevokeResponse
		opDecode(t, got.body, &resp)
		if resp.AlreadyRevoked || resp.Invite.State != "revoked" || resp.Invite.RevokedReason != "unused" {
			t.Fatalf("revoke body %+v", resp)
		}
		assertRevokeLogged(t, r.logBuf.String(), offline.ID, op2.id)
	})

	t.Run("404 invite_unknown", func(t *testing.T) {
		writes := ml.writes()
		wantCode(t, r.revoke(op.client, tok, revokeBody("inv-zzzzzzzzzzzzzzzz", "x")), http.StatusNotFound, CodeInviteUnknown, "unknown invite")
		if ml.writes() != writes {
			t.Fatal("an unknown-invite revoke wrote a record")
		}
	})

	t.Run("409 invite_already_redeemed writes nothing", func(t *testing.T) {
		writes := ml.writes()
		got := r.revoke(op.client, tok, revokeBody(redeemed.ID, "too late"))
		wantCode(t, got, http.StatusConflict, CodeInviteAlreadyRedeemed, "redeemed invite")
		if strings.EqualFold(got.header.Get("Connection"), "close") {
			t.Fatal("the refusal set Connection: close")
		}
		if ml.writes() != writes {
			t.Fatal("revoking a redeemed invite wrote a record")
		}
		if rec, _ := r.invites.Lookup(redeemed.ID); rec.State != invite.StateRedeemed {
			t.Fatalf("the redeemed invite is now %s", rec.State)
		}
	})

	t.Run("409 invite_busy with Retry-After while a redemption is in flight", func(t *testing.T) {
		busy, err := r.invites.Mint(invite.MintRequest{})
		if err != nil {
			t.Fatalf("Mint: %v", err)
		}
		red, err := r.invites.Begin(invite.RedeemRequest{InviteID: busy.ID, Secret: busy.Secret, Key: "k-busy", Fingerprint: idem.ComputeFingerprint([]byte("p"))})
		if err != nil {
			t.Fatalf("Begin: %v", err)
		}
		writes := ml.writes()
		got := r.revoke(op.client, tok, revokeBody(busy.ID, "busy"))
		wantCode(t, got, http.StatusConflict, CodeInviteBusy, "busy invite")
		if got.header.Get("Retry-After") == "" {
			t.Fatal("invite_busy without Retry-After")
		}
		if ml.writes() != writes {
			t.Fatal("a busy revoke wrote a record")
		}
		red.Abort()
		if got := r.revoke(op.client, tok, revokeBody(busy.ID, "after abort")); got.status != http.StatusOK {
			t.Fatalf("revoke after Abort = %d; body %s", got.status, got.body)
		}
	})

	t.Run("400 validation writes nothing", func(t *testing.T) {
		open, err := r.invites.Mint(invite.MintRequest{})
		if err != nil {
			t.Fatalf("Mint: %v", err)
		}
		writes := ml.writes()
		cases := []struct {
			name   string
			body   interface{}
			status int
		}{
			{"malformed id", revokeBody("not-an-invite", "x"), http.StatusBadRequest},
			{"empty id", revokeBody("", "x"), http.StatusBadRequest},
			{"uppercase id", revokeBody(strings.ToUpper(open.ID), "x"), http.StatusBadRequest},
			{"missing reason", `{"invite_id":"` + open.ID + `"}`, http.StatusBadRequest},
			{"empty reason", revokeBody(open.ID, ""), http.StatusBadRequest},
			{"reason too long", revokeBody(open.ID, strings.Repeat("r", invite.MaxReasonLen+1)), http.StatusBadRequest},
			{"reason newline", revokeBody(open.ID, "a\nb"), http.StatusBadRequest},
			{"reason escape", revokeBody(open.ID, "a\x1b[31mb"), http.StatusBadRequest},
			{"reason DEL", `{"invite_id":"` + open.ID + `","reason":"a\u007fb"}`, http.StatusBadRequest},
			{"reason C1", `{"invite_id":"` + open.ID + `","reason":"a\u0085b"}`, http.StatusBadRequest},
			{"client-supplied revoked_by", `{"invite_id":"` + open.ID + `","reason":"x","revoked_by":"op:x"}`, http.StatusBadRequest},
			{"trailing object", `{"invite_id":"` + open.ID + `","reason":"x"}{}`, http.StatusBadRequest},
			{"not json", `nope`, http.StatusBadRequest},
			{"oversized body", `{"invite_id":"` + open.ID + `","reason":"` + strings.Repeat("a", MaxOperatorInviteRevokeRequestBytes) + `"}`, http.StatusRequestEntityTooLarge},
		}
		for _, c := range cases {
			got := r.revoke(op.client, tok, c.body)
			if got.status != c.status {
				t.Errorf("%s: status = %d, want %d; body %s", c.name, got.status, c.status, got.body)
			}
			if got.header.Get("Cache-Control") != "no-store" {
				t.Errorf("%s: refusal is cacheable", c.name)
			}
			if strings.Contains(got.body, "op:x") || strings.Contains(got.body, "\x1b") {
				t.Errorf("%s: the refusal quotes the request: %s", c.name, got.body)
			}
		}
		if ml.writes() != writes {
			t.Fatalf("invalid revokes wrote %d records", ml.writes()-writes)
		}
		if rec, _ := r.invites.Lookup(open.ID); rec.State != invite.StateOpen {
			t.Fatalf("after invalid revokes the invite is %s", rec.State)
		}
		// Boundary: a reason of exactly MaxReasonLen, with non-ASCII text, is accepted.
		edge := strings.Repeat("é", invite.MaxReasonLen/2)
		if got := r.revoke(op.client, tok, revokeBody(open.ID, edge)); got.status != http.StatusOK {
			t.Fatalf("a %d-byte reason = %d; body %s", len(edge), got.status, got.body)
		}
	})

	r.tokens = append(r.tokens, tok, tok2)
	r.assertNoTokenLogged()
}

// TestInviteAdminRevokeAndListFailedWriteNotAcknowledged: a failed durable
// write is a 500 with no detail, and the invite stays open (invariant 4).
func TestInviteAdminRevokeAndListFailedWriteNotAcknowledged(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("unlucky")
	tok := r.handshake(op)
	m, err := r.invites.Mint(invite.MintRequest{})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	ml.mu.Lock()
	ml.fail = errors.New("injected fsync failure")
	ml.mu.Unlock()

	got := r.revoke(op.client, tok, revokeBody(m.ID, "will fail"))
	if got.status != http.StatusInternalServerError {
		t.Fatalf("revoke over a failing log = %d, want 500; body %s", got.status, got.body)
	}
	if strings.Contains(got.body, "fsync") || strings.Contains(got.body, "revoked") || strings.Contains(got.body, m.ID) {
		t.Fatalf("500 body leaks detail: %s", got.body)
	}
	if rec, _ := r.invites.Lookup(m.ID); rec.State != invite.StateOpen {
		t.Fatalf("after a failed durable write the invite is %s, want open", rec.State)
	}
	ml.mu.Lock()
	ml.fail = nil
	ml.mu.Unlock()
	again := r.revoke(op.client, tok, revokeBody(m.ID, "after recovery"))
	if again.status != http.StatusOK {
		t.Fatalf("revoke after the log recovered = %d; body %s", again.status, again.body)
	}
	var resp OperatorInviteRevokeResponse
	opDecode(t, again.body, &resp)
	if resp.AlreadyRevoked {
		t.Fatal("the revoke after a failed write reported already_revoked; the failed attempt was acknowledged in memory")
	}
}

// TestInviteAdminRevokeAndListNoSecretsOnWire: the list carries each invite's
// state and the operator's notes, and never the secret, its digest, the
// idempotency key or digests, the redemption result or the certificate digest.
func TestInviteAdminRevokeAndListNoSecretsOnWire(t *testing.T) {
	r, _ := newMemMintRig(t)
	op := r.addOperator("lister")
	tok := r.handshake(op)

	online := r.adminMintOnline(t, op, tok, "online label", "k-list-secret")
	offline, err := r.invites.Mint(invite.MintRequest{Label: "offline label"})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	spent, err := r.invites.Mint(invite.MintRequest{Label: "spent"})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	adminRedeem(t, r.invites, spent.ID, spent.Secret)
	if got := r.revoke(op.client, tok, revokeBody(offline.ID, "gone")); got.status != http.StatusOK {
		t.Fatalf("revoke = %d", got.status)
	}

	got := r.list(op.client, tok, "")
	if got.status != http.StatusOK {
		t.Fatalf("list = %d; body %s", got.status, got.body)
	}
	if got.header.Get("Cache-Control") != "no-store" {
		t.Fatal("the list response is cacheable")
	}

	var forbidden []string
	for _, id := range []string{online.InviteID, offline.ID, spent.ID} {
		rec, ok := r.invites.Lookup(id)
		if !ok {
			t.Fatalf("Lookup(%s) failed", id)
		}
		forbidden = append(forbidden, hex.EncodeToString(rec.SecretDigest[:]))
		if rec.MintedBy != "" {
			forbidden = append(forbidden, hex.EncodeToString(rec.MintKey[:]), hex.EncodeToString(rec.MintPayload[:]))
		}
		if rec.State == invite.StateRedeemed {
			forbidden = append(forbidden, hex.EncodeToString(rec.RedeemFingerprint[:]), hex.EncodeToString(rec.CertFingerprint[:]))
		}
	}
	forbidden = append(forbidden, online.InviteSecret, offline.Secret, spent.Secret,
		"k-list-secret", "k-admin-redeem", "tok-redeem-result-marker",
		"secret", "sha256", "digest", "fingerprint", "result", "redeem_key", "cert")
	for _, f := range forbidden {
		if f == "" {
			t.Fatal("a forbidden value is empty; the check would match everything")
		}
		if strings.Contains(got.body, f) {
			t.Errorf("the list body contains %q: %s", f, got.body)
		}
	}

	var resp OperatorInviteListResponse
	opDecode(t, got.body, &resp)
	if len(resp.Invites) != 3 || resp.NextCursor != "" {
		t.Fatalf("list = %d invites, cursor %q; want 3 and no cursor", len(resp.Invites), resp.NextCursor)
	}
	byID := map[string]OperatorInviteView{}
	for _, v := range resp.Invites {
		byID[v.InviteID] = v
		if v.BusID != opTestBusID {
			t.Errorf("%s: bus_id %q", v.InviteID, v.BusID)
		}
		for _, ts := range []string{v.CreatedAt, v.ExpiresAt} {
			if _, err := time.Parse(time.RFC3339Nano, ts); err != nil {
				t.Errorf("%s: timestamp %q is not RFC3339Nano", v.InviteID, ts)
			}
		}
	}
	if v := byID[online.InviteID]; v.State != "open" || v.MintedBy != op.id || v.Label != "online label" || v.Expired || v.RevokedAt != "" || v.RedeemedAt != "" {
		t.Errorf("online invite view = %+v", v)
	}
	if v := byID[offline.ID]; v.State != "revoked" || v.MintedBy != "" || v.RevokedReason != "gone" || v.RevokedAt == "" {
		t.Errorf("revoked offline invite view = %+v", v)
	}
	if v := byID[spent.ID]; v.State != "redeemed" || v.RedeemedBy != opTestBusID+".redeemer" || v.RedeemedAt == "" || v.RevokedAt != "" {
		t.Errorf("redeemed invite view = %+v", v)
	}
	r.tokens = append(r.tokens, tok)
	r.assertNoTokenLogged()
}

// TestInviteAdminRevokeAndListExpiredFlag: an open invite past its expiry is
// listed as open with expired set.
func TestInviteAdminRevokeAndListExpiredFlag(t *testing.T) {
	past := time.Now().Add(-2 * time.Hour)
	ml := &memInviteLog{}
	st, err := invite.NewStore(invite.StoreOptions{BusID: opTestBusID, Durable: ml, Now: func() time.Time { return past }})
	if err != nil {
		t.Fatalf("invite.NewStore: %v", err)
	}
	r := newMintRigWith(t, st, testBusFP(), nil)
	op := r.addOperator("expiry")
	tok := r.handshake(op)
	m, err := st.Mint(invite.MintRequest{TTL: time.Hour})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	got := r.list(op.client, tok, "")
	var resp OperatorInviteListResponse
	opDecode(t, got.body, &resp)
	if len(resp.Invites) != 1 || resp.Invites[0].InviteID != m.ID || resp.Invites[0].State != "open" || !resp.Invites[0].Expired {
		t.Fatalf("list = %s, want the invite open and expired", got.body)
	}
}

// TestInviteAdminRevokeAndListPaging: limit=1 walks every invite via
// next_cursor in (created_at, id) order; the last page has no cursor.
func TestInviteAdminRevokeAndListPaging(t *testing.T) {
	r, _ := newMemMintRig(t)
	op := r.addOperator("pager")
	tok := r.handshake(op)
	const n = 5
	for i := 0; i < n; i++ {
		if _, err := r.invites.Mint(invite.MintRequest{}); err != nil {
			t.Fatalf("Mint %d: %v", i, err)
		}
	}
	var want []string
	for _, rec := range r.invites.List() {
		want = append(want, rec.ID)
	}

	walk := func(limit int) []string {
		var ids []string
		cursor := ""
		for page := 0; ; page++ {
			if page > n+1 {
				t.Fatalf("limit=%d: more than %d pages; the cursor does not advance", limit, n+1)
			}
			q := url.Values{"limit": {itoa(limit)}}
			if cursor != "" {
				q.Set("after", cursor)
			}
			got := r.list(op.client, tok, q.Encode())
			if got.status != http.StatusOK {
				t.Fatalf("limit=%d page %d = %d; body %s", limit, page, got.status, got.body)
			}
			var resp OperatorInviteListResponse
			opDecode(t, got.body, &resp)
			if len(resp.Invites) > limit {
				t.Fatalf("limit=%d page %d returned %d invites", limit, page, len(resp.Invites))
			}
			for _, v := range resp.Invites {
				ids = append(ids, v.InviteID)
			}
			if resp.NextCursor == "" {
				return ids
			}
			if resp.NextCursor == cursor {
				t.Fatalf("limit=%d: the cursor did not advance", limit)
			}
			cursor = resp.NextCursor
		}
	}
	for _, limit := range []int{1, 2, 5, OperatorInviteListMaxLimit} {
		got := walk(limit)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("limit=%d walk = %v, want %v", limit, got, want)
		}
	}

	// A page that reaches exactly the end carries no cursor.
	got := r.list(op.client, tok, "limit=5")
	var resp OperatorInviteListResponse
	opDecode(t, got.body, &resp)
	if len(resp.Invites) != n || resp.NextCursor != "" {
		t.Fatalf("limit=5 over 5 invites = %d, cursor %q; want 5 and none", len(resp.Invites), resp.NextCursor)
	}
	// A cursor past the end yields an empty page with no cursor.
	first := r.list(op.client, tok, "limit=4")
	opDecode(t, first.body, &resp)
	if resp.NextCursor == "" {
		t.Fatal("limit=4 over 5 invites has no cursor")
	}
	last := r.list(op.client, tok, "limit=4&after="+url.QueryEscape(resp.NextCursor))
	var lastResp OperatorInviteListResponse
	opDecode(t, last.body, &lastResp)
	if len(lastResp.Invites) != 1 || lastResp.NextCursor != "" {
		t.Fatalf("last page = %d invites, cursor %q; want 1 and none", len(lastResp.Invites), lastResp.NextCursor)
	}
	// A revoked invite between pages does not move the cursor (position is by key).
	if _, _, err := r.invites.RevokeOnline(want[0], "x"); err != nil {
		t.Fatalf("RevokeOnline: %v", err)
	}
	if got := walk(2); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("walk after a revoke = %v, want %v", got, want)
	}
	// Empty list: 200, an empty array (not null), no cursor.
	r2, _ := newMemMintRig(t)
	op2 := r2.addOperator("empty")
	tok2 := r2.handshake(op2)
	empty := r2.list(op2.client, tok2, "")
	if empty.status != http.StatusOK || !strings.Contains(empty.body, `"invites":[]`) || strings.Contains(empty.body, "next_cursor") {
		t.Fatalf("empty list = %d %s, want 200 with an empty array and no cursor", empty.status, empty.body)
	}
}

func itoa(i int) string {
	b, _ := json.Marshal(i)
	return string(b)
}

// TestInviteAdminRevokeAndListBadQuery: anything but limit (1-200) and a
// server-issued after, each at most once, is a 400.
func TestInviteAdminRevokeAndListBadQuery(t *testing.T) {
	r, _ := newMemMintRig(t)
	op := r.addOperator("query")
	tok := r.handshake(op)
	if _, err := r.invites.Mint(invite.MintRequest{}); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	for _, q := range []string{
		"limit=0",
		"limit=-1",
		"limit=201",
		"limit=abc",
		"limit=",
		"limit=1.5",
		"limit=1&limit=1",
		"after=",
		"after=garbage",
		"after=123",
		"after=.inv-aaaaaaaaaaaaaaaa",
		"after=-5.inv-aaaaaaaaaaaaaaaa",
		"after=123.not-an-id",
		"after=x.inv-aaaaaaaaaaaaaaaa",
		"after=1.inv-aaaaaaaaaaaaaaaa&after=1.inv-aaaaaaaaaaaaaaaa",
		"x=1",
		"limit=1&x=1",
		"state=open",
	} {
		got := r.list(op.client, tok, q)
		if got.status != http.StatusBadRequest {
			t.Errorf("?%s = %d, want 400; body %s", q, got.status, got.body)
			continue
		}
		var e ErrorResponse
		opDecode(t, got.body, &e)
		if e.Error != inviteListBadQuery {
			t.Errorf("?%s body = %q, want the fixed refusal", q, got.body)
		}
	}
	// Controls: the boundaries and a well-formed cursor are accepted.
	for _, q := range []string{"limit=1", "limit=200", "after=0.inv-aaaaaaaaaaaaaaaa", "limit=3&after=0.inv-aaaaaaaaaaaaaaaa"} {
		if got := r.list(op.client, tok, q); got.status != http.StatusOK {
			t.Errorf("?%s = %d, want 200; body %s", q, got.status, got.body)
		}
	}
}

// TestInviteAdminRevokeAndListSurvivesRestart (invariants 4/5): a revocation
// made through the route is durable; after the store is rebuilt from the WAL
// the list shows it revoked with its reason, a retry is the original, and no
// durable record or list body carries revoked_by.
func TestInviteAdminRevokeAndListSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	st, lg := openWALInviteStore(t, dir)
	r := newMintRigWith(t, st, testBusFP(), nil)
	op := r.addOperator("restarter")
	tok := r.handshake(op)

	online := r.adminMintOnline(t, op, tok, "online", "k-restart-revoke")
	offline, err := st.Mint(invite.MintRequest{Label: "offline"})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	for _, id := range []string{online.InviteID, offline.ID} {
		if got := r.revoke(op.client, tok, revokeBody(id, "before restart")); got.status != http.StatusOK {
			t.Fatalf("revoke %s = %d; body %s", id, got.status, got.body)
		}
	}
	r.hs.Close()
	if err := lg.Close(); err != nil {
		t.Fatalf("closing the WAL: %v", err)
	}

	st2, lg2 := openWALInviteStore(t, dir)
	t.Cleanup(func() { _ = lg2.Close() })
	r2 := newMintRigWith(t, st2, testBusFP(), r.opRig)
	op.client = r2.clientFor(op.cert)
	tok2 := r2.handshake(op)

	got := r2.list(op.client, tok2, "")
	if got.status != http.StatusOK {
		t.Fatalf("list after restart = %d; body %s", got.status, got.body)
	}
	var resp OperatorInviteListResponse
	opDecode(t, got.body, &resp)
	byID := map[string]OperatorInviteView{}
	for _, v := range resp.Invites {
		byID[v.InviteID] = v
	}
	if v := byID[online.InviteID]; v.State != "revoked" || v.RevokedReason != "before restart" || v.MintedBy != op.id {
		t.Fatalf("online-minted invite after restart = %+v, want revoked, minted by %s", v, op.id)
	}
	if v := byID[offline.ID]; v.State != "revoked" || v.RevokedReason != "before restart" {
		t.Fatalf("offline-minted invite after restart = %+v, want revoked", v)
	}
	if strings.Contains(got.body, "revoked_by") {
		t.Fatalf("the list after restart carries revoked_by: %s", got.body)
	}
	// No durable record carries revoked_by: a binary that predates the key
	// would discard such a revocation on replay and re-open the invite.
	var walBytes []byte
	if err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		walBytes = append(walBytes, b...)
		return err
	}); err != nil {
		t.Fatalf("reading the WAL dir: %v", err)
	}
	if !bytes.Contains(walBytes, []byte("revoked_reason")) {
		t.Fatal("control: the WAL holds no revoked_reason, so the revoked_by check below reads nothing")
	}
	if bytes.Contains(walBytes, []byte("revoked_by")) {
		t.Fatal("the WAL holds a revoked_by key; an older binary discards that revocation on replay and re-opens the invite")
	}

	again := r2.revoke(op.client, tok2, revokeBody(online.InviteID, "after restart"))
	var rev OperatorInviteRevokeResponse
	opDecode(t, again.body, &rev)
	if again.status != http.StatusOK || !rev.AlreadyRevoked || rev.Invite.RevokedReason != "before restart" {
		t.Fatalf("re-revoke after restart = %d %+v, want already_revoked with the original reason", again.status, rev)
	}
}
