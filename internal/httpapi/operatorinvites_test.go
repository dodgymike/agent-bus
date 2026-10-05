package httpapi

// INVMINT-3: POST /v1/operator/invites/mint over real mutual TLS, reusing the
// INVMINT-8 operator rig (operatorsession_invmint8_test.go).
//
// GUARD: TestInviteMintRouteRequestFieldSetIsPinned pins the request body's
// field set (invariant 1: no id or secret field, no passthrough). Editing it is
// a guard change; the security gate is mandatory.

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/invite"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// mintRig is an opRig whose server also has an invite store and the bus
// certificate fingerprint, so the online mint route is mounted.
type mintRig struct {
	*opRig
	invites *invite.Store
	busFP   buscert.Fingerprint
}

// mintDurable adapts a function to invite.DurableLog.
type mintDurable func(wal.Entry) (wal.Committed, error)

func (f mintDurable) Write(e wal.Entry) (wal.Committed, error) { return f(e) }

// memInviteLog applies each entry to the store, without a data directory.
type memInviteLog struct {
	mu    sync.Mutex
	st    *invite.Store
	index uint64
	fail  error
	n     int
}

func (l *memInviteLog) Write(e wal.Entry) (wal.Committed, error) {
	l.mu.Lock()
	if l.fail != nil {
		err := l.fail
		l.mu.Unlock()
		return wal.Committed{}, err
	}
	l.index += 2
	l.n++
	c := wal.Committed{PrepareIndex: l.index - 1, CommitIndex: l.index, Entry: e}
	l.mu.Unlock()
	return c, nil
}

func (l *memInviteLog) writes() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n
}

// newMintRigWith builds a rig around a given invite store. base may be nil
// (fresh operator services) or a previous rig whose operator registry and
// service are reused, which is how a "restart" of the invite store keeps the
// same operator ids.
func newMintRigWith(t *testing.T, st *invite.Store, fp buscert.Fingerprint, base *opRig) *mintRig {
	t.Helper()
	var r *opRig
	if base == nil {
		r = newOpRig(t)
	} else {
		cp := *base
		r = &cp
	}
	srv := New(Options{
		Identity:           StaticIdentity(opTestBusID),
		Logger:             logging.New(r.logBuf, logging.LevelDebug),
		Auth:               r.agents,
		Operators:          r.ops,
		Invites:            st,
		BusCertFingerprint: fp,
	})
	hs := httptest.NewUnstartedServer(srv)
	hs.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	hs.StartTLS()
	t.Cleanup(hs.Close)
	r.srv, r.hs = srv, hs
	return &mintRig{opRig: r, invites: st, busFP: fp}
}

func testBusFP() buscert.Fingerprint {
	var fp buscert.Fingerprint
	for i := range fp {
		fp[i] = byte(i + 1)
	}
	return fp
}

// newMemMintRig: an invite store over an in-memory durable log.
func newMemMintRig(t *testing.T) (*mintRig, *memInviteLog) {
	t.Helper()
	ml := &memInviteLog{}
	st, err := invite.NewStore(invite.StoreOptions{BusID: opTestBusID, Durable: ml})
	if err != nil {
		t.Fatalf("invite.NewStore: %v", err)
	}
	ml.st = st
	return newMintRigWith(t, st, testBusFP(), nil), ml
}

// openWALInviteStore opens (and replays) a real WAL in dir as the store's
// durable log.
func openWALInviteStore(t *testing.T, dir string) (*invite.Store, *wal.Log) {
	t.Helper()
	var lg *wal.Log
	st, err := invite.NewStore(invite.StoreOptions{BusID: opTestBusID, Durable: mintDurable(func(e wal.Entry) (wal.Committed, error) { return lg.Write(e) })})
	if err != nil {
		t.Fatalf("invite.NewStore: %v", err)
	}
	lg, err = wal.Open(wal.LogOptions{Dir: dir, Applier: st})
	if err != nil {
		t.Fatalf("wal.Open(%s): %v", dir, err)
	}
	return st, lg
}

func (r *mintRig) mint(c *http.Client, token string, body interface{}) opResp {
	return r.do(c, http.MethodPost, RouteOperatorInviteMint, token, body)
}

func mintBody(label string, ttl int64, key string) map[string]interface{} {
	return map[string]interface{}{"label": label, "ttl_seconds": ttl, "idempotency_key": key}
}

// TestInviteMintRouteRequestFieldSetIsPinned is the structural half of
// invariant 1 for this route: the request struct has exactly these fields, of
// these types, with these JSON names, and nothing that could carry an id or a
// secret.
func TestInviteMintRouteRequestFieldSetIsPinned(t *testing.T) {
	t.Parallel()
	want := map[string]struct {
		typ reflect.Type
		tag string
	}{
		"Label":          {reflect.TypeOf(""), "label"},
		"TTLSeconds":     {reflect.TypeOf(int64(0)), "ttl_seconds"},
		"IdempotencyKey": {reflect.TypeOf(""), "idempotency_key"},
	}
	rt := reflect.TypeOf(OperatorInviteMintRequest{})
	if rt.NumField() != len(want) {
		t.Errorf("OperatorInviteMintRequest has %d fields, want exactly %d", rt.NumField(), len(want))
	}
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		w, ok := want[f.Name]
		if !ok {
			t.Errorf("OperatorInviteMintRequest has an unexpected field %q (%s).\n"+
				"INVARIANT 1: the server mints the invite id and the invite secret. A request field that\n"+
				"can carry, seed or influence either turns a structural guarantee into a validation rule.\n"+
				"If the field is genuinely unrelated, add it here DELIBERATELY; this is a GUARD change and\n"+
				"needs the security gate.", f.Name, f.Type)
			continue
		}
		if f.Type != w.typ {
			t.Errorf("OperatorInviteMintRequest.%s is %s, want %s", f.Name, f.Type, w.typ)
		}
		if got := f.Tag.Get("json"); got != w.tag {
			t.Errorf("OperatorInviteMintRequest.%s json tag = %q, want %q", f.Name, got, w.tag)
		}
		switch f.Type.Kind() {
		case reflect.Map, reflect.Interface, reflect.Slice, reflect.Struct, reflect.Ptr:
			t.Errorf("OperatorInviteMintRequest.%s is a %s; no container or passthrough field is allowed", f.Name, f.Type.Kind())
		}
	}
}

// TestInviteMintRouteMaxMintedByMatchesOperatorID cross-checks the restated
// bound in internal/invite against the operator id format it restates.
func TestInviteMintRouteMaxMintedByMatchesOperatorID(t *testing.T) {
	t.Parallel()
	if invite.MaxMintedByLen != auth.MaxOperatorIDLen {
		t.Fatalf("invite.MaxMintedByLen = %d, auth.MaxOperatorIDLen = %d; they must match or a valid operator's online mint is refused", invite.MaxMintedByLen, auth.MaxOperatorIDLen)
	}
}

func TestInviteMintRouteMintsDurably(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("minter")
	tok := r.handshake(op)

	got := r.mint(op.client, tok, mintBody("for the ci runner", 7200, "k-first"))
	if got.status != http.StatusCreated {
		t.Fatalf("mint = %d, want 201; body %s", got.status, got.body)
	}
	if cc := got.header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store on a secret-bearing response", cc)
	}
	// The field names are those of `agent-bus invite mint --json` minus the
	// fields the CLI fills itself (ok, bus_address, transport_insecure, label).
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(got.body), &keys); err != nil {
		t.Fatalf("decoding %s: %v", got.body, err)
	}
	var names []string
	for k := range keys {
		names = append(names, k)
	}
	sort.Strings(names)
	if want := "bus_cert_fingerprint,bus_id,created_at,expires_at,invite_id,invite_secret"; strings.Join(names, ",") != want {
		t.Fatalf("response fields = %s, want %s", strings.Join(names, ","), want)
	}
	var resp OperatorInviteMintResponse
	opDecode(t, got.body, &resp)
	if resp.BusID != opTestBusID || resp.BusCertFingerprint != r.busFP.String() || resp.InviteSecret == "" || resp.SecretUnavailable {
		t.Fatalf("response %+v: want this bus, its fingerprint and a secret", resp)
	}
	if err := invite.ValidateInviteID(resp.InviteID); err != nil {
		t.Fatalf("invite_id %q: %v", resp.InviteID, err)
	}
	created, err1 := time.Parse(time.RFC3339Nano, resp.CreatedAt)
	expires, err2 := time.Parse(time.RFC3339Nano, resp.ExpiresAt)
	if err1 != nil || err2 != nil || expires.Sub(created) != 2*time.Hour {
		t.Fatalf("created_at %q / expires_at %q: want RFC3339Nano two hours apart (%v, %v)", resp.CreatedAt, resp.ExpiresAt, err1, err2)
	}

	// Durable before the response: the write happened, and the store holds it.
	if ml.writes() != 1 {
		t.Fatalf("durable writes = %d, want 1", ml.writes())
	}
	rec, ok := r.invites.Lookup(resp.InviteID)
	if !ok {
		t.Fatalf("the minted invite %s is not in the store", resp.InviteID)
	}
	if rec.MintedBy != op.id {
		t.Fatalf("MintedBy = %q, want the authenticated operator %q", rec.MintedBy, op.id)
	}
	if rec.Label != "for the ci runner" {
		t.Fatalf("Label = %q", rec.Label)
	}
	if !invite.VerifySecret(resp.InviteSecret, rec.SecretDigest) {
		t.Fatal("the returned secret does not verify against the stored digest")
	}

	// The secret and the idempotency key are never logged.
	logs := r.logBuf.String()
	if strings.Contains(logs, resp.InviteSecret) {
		t.Fatal("the invite secret appears in the server log")
	}
	if strings.Contains(logs, "k-first") {
		t.Fatal("the idempotency key appears in the server log")
	}
	if !strings.Contains(logs, resp.InviteID) {
		t.Fatal("the mint was not logged by invite id; the secret check above would pass on an empty log")
	}
	r.tokens = append(r.tokens, tok)
	r.assertNoTokenLogged()
}

func TestInviteMintRouteRetryAndKeyReuse(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("retrier")
	tok := r.handshake(op)

	first := r.mint(op.client, tok, mintBody("x", 600, "k-retry"))
	if first.status != http.StatusCreated {
		t.Fatalf("first mint = %d; body %s", first.status, first.body)
	}
	var orig OperatorInviteMintResponse
	opDecode(t, first.body, &orig)

	// Same key + same payload: 200, ORIGINAL invite, NO secret.
	again := r.mint(op.client, tok, mintBody("x", 600, "k-retry"))
	if again.status != http.StatusOK {
		t.Fatalf("retry = %d, want 200; body %s", again.status, again.body)
	}
	if strings.Contains(again.body, "invite_secret") || strings.Contains(again.body, orig.InviteSecret) {
		t.Fatalf("the retry response carries a secret: %s", again.body)
	}
	var rep OperatorInviteMintResponse
	opDecode(t, again.body, &rep)
	if !rep.SecretUnavailable || rep.InviteID != orig.InviteID || rep.ExpiresAt != orig.ExpiresAt || rep.CreatedAt != orig.CreatedAt {
		t.Fatalf("retry body %+v, want the original %s/%s with secret_unavailable", rep, orig.InviteID, orig.ExpiresAt)
	}
	if again.header.Get("Cache-Control") != "no-store" {
		t.Fatal("the retry response is cacheable")
	}

	// Same key + different payload: 409, logged, no disconnect.
	reuse := r.mint(op.client, tok, mintBody("y", 600, "k-retry"))
	if reuse.status != http.StatusConflict {
		t.Fatalf("key reuse = %d, want 409; body %s", reuse.status, reuse.body)
	}
	if reuse.body != `{"error":"`+inviteMintKeyReuse+`"}`+"\n" {
		t.Fatalf("key reuse body = %q", reuse.body)
	}
	if strings.EqualFold(reuse.header.Get("Connection"), "close") {
		t.Fatal("key reuse set Connection: close; invariant 10 forbids disconnecting here")
	}
	if !strings.Contains(r.logBuf.String(), "idempotency key reused with a different payload") {
		t.Fatal("key reuse was not logged")
	}
	// The connection is still usable.
	if w := r.whoami(op.client, tok); w.status != http.StatusOK {
		t.Fatalf("whoami after key reuse = %d", w.status)
	}
	if ml.writes() != 1 {
		t.Fatalf("durable writes = %d, want 1: a retry or a reuse minted a second invite", ml.writes())
	}
}

func TestInviteMintRouteRefusesNonOperators(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("owner")
	other := r.addOperator("other")
	agent, agentTok := r.addAgent("worker")
	opTok := r.handshake(op)
	body := mintBody("", 0, "k-auth")

	opWantRefused(t, r.mint(op.client, "", body), http.StatusUnauthorized, "no bearer")
	opWantRefused(t, r.mint(agent.client, agentTok, body), http.StatusUnauthorized, "agent token over the agent's certificate")
	opWantRefused(t, r.mint(op.client, agentTok, body), http.StatusUnauthorized, "agent token over an operator's certificate")
	opWantRefused(t, r.mint(other.client, opTok, body), http.StatusForbidden, "operator token over another operator's certificate")
	if ml.writes() != 0 {
		t.Fatalf("refused requests wrote %d invites", ml.writes())
	}
	if IsUnauthenticatedRoute(RouteOperatorInviteMint) {
		t.Fatal("the mint route is on the unauthenticated allow-list")
	}
	if RouteOperatorInviteMint == RouteMint {
		t.Fatal("the invite mint route is /v1/mint, which is message-id minting")
	}
	// Control: the operator itself succeeds.
	if got := r.mint(op.client, opTok, body); got.status != http.StatusCreated {
		t.Fatalf("control mint = %d; body %s", got.status, got.body)
	}
}

func TestInviteMintRouteValidation(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("validator")
	tok := r.handshake(op)
	r.tokens = append(r.tokens, tok)

	maxTTL := int64(invite.MaxTTL / time.Second)
	cases := []struct {
		name   string
		body   interface{}
		status int
	}{
		{"client-supplied invite_id", `{"idempotency_key":"k","invite_id":"inv-aaaaaaaaaaaaaaaa"}`, http.StatusBadRequest},
		{"client-supplied invite_secret", `{"idempotency_key":"k","invite_secret":"chosen"}`, http.StatusBadRequest},
		{"client-supplied minted_by", `{"idempotency_key":"k","minted_by":"op:x"}`, http.StatusBadRequest},
		{"trailing object", `{"idempotency_key":"k"}{}`, http.StatusBadRequest},
		{"missing key", `{"label":"x"}`, http.StatusBadRequest},
		{"bad key", mintBody("", 0, "has space"), http.StatusBadRequest},
		{"negative ttl", mintBody("", -1, "k"), http.StatusBadRequest},
		{"ttl over max", mintBody("", maxTTL+1, "k"), http.StatusBadRequest},
		{"ttl overflow", `{"idempotency_key":"k","ttl_seconds":9223372036854775807}`, http.StatusBadRequest},
		{"label too long", mintBody(strings.Repeat("l", invite.MaxLabelLen+1), 0, "k"), http.StatusBadRequest},
		{"label control char", mintBody("a\x1bb", 0, "k"), http.StatusBadRequest},
		// encoding/json replaces invalid UTF-8 with U+FFFD on decode, so a raw
		// 0xff byte cannot reach validInviteLabel; a C1 control escape can.
		{"label C1 control char", `{"idempotency_key":"k","label":"a\u0085b"}`, http.StatusBadRequest},
		{"label DEL", `{"idempotency_key":"k","label":"a\u007fb"}`, http.StatusBadRequest},
		{"oversized body", `{"idempotency_key":"k","label":"` + strings.Repeat("a", MaxOperatorInviteMintRequestBytes) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, c := range cases {
		got := r.mint(op.client, tok, c.body)
		if got.status != c.status {
			t.Errorf("%s: status = %d, want %d; body %s", c.name, got.status, c.status, got.body)
		}
		if got.header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: refusal is cacheable", c.name)
		}
	}
	if got := r.do(op.client, http.MethodGet, RouteOperatorInviteMint, tok, nil); got.status != http.StatusMethodNotAllowed {
		t.Errorf("GET = %d, want 405", got.status)
	}
	if ml.writes() != 0 {
		t.Fatalf("invalid requests wrote %d invites", ml.writes())
	}
	// The boundary values are accepted.
	if got := r.mint(op.client, tok, mintBody(strings.Repeat("l", invite.MaxLabelLen), maxTTL, "k-edge")); got.status != http.StatusCreated {
		t.Fatalf("max label and max ttl = %d; body %s", got.status, got.body)
	}
}

func TestInviteMintRouteOpenCap(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("capper")
	tok := r.handshake(op)

	first := r.mint(op.client, tok, mintBody("", 0, "k-cap-0"))
	if first.status != http.StatusCreated {
		t.Fatalf("first mint = %d", first.status)
	}
	for i := 1; i < invite.MaxOpenInvites; i++ {
		if _, err := r.invites.Mint(invite.MintRequest{}); err != nil {
			t.Fatalf("offline fill %d: %v", i, err)
		}
	}
	before := ml.writes()
	over := r.mint(op.client, tok, mintBody("", 0, "k-cap-over"))
	if over.status != http.StatusTooManyRequests {
		t.Fatalf("mint over the open cap = %d, want 429; body %s", over.status, over.body)
	}
	if over.body != `{"error":"`+inviteMintOpenCapacity+`"}`+"\n" {
		t.Fatalf("429 body = %q, want the fixed body", over.body)
	}
	if ml.writes() != before {
		t.Fatal("the refused mint wrote a record")
	}
	// A retry of the first mint is still answered at the cap.
	if again := r.mint(op.client, tok, mintBody("", 0, "k-cap-0")); again.status != http.StatusOK {
		t.Fatalf("retry at the cap = %d, want 200; body %s", again.status, again.body)
	}
}

func TestInviteMintRouteNotDurableNotAcknowledged(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("unlucky")
	tok := r.handshake(op)
	ml.mu.Lock()
	ml.fail = errors.New("injected fsync failure")
	ml.mu.Unlock()

	got := r.mint(op.client, tok, mintBody("", 0, "k-fail"))
	if got.status != http.StatusInternalServerError {
		t.Fatalf("mint with a failing durable log = %d, want 500; body %s", got.status, got.body)
	}
	if strings.Contains(got.body, "invite") || strings.Contains(got.body, "fsync") {
		t.Fatalf("500 body leaks detail: %s", got.body)
	}
	if n := r.invites.Len(); n != 0 {
		t.Fatalf("the store holds %d invites after a failed durable write, want 0", n)
	}
	// The key was not consumed: once the log recovers, the retry mints.
	ml.mu.Lock()
	ml.fail = nil
	ml.mu.Unlock()
	if again := r.mint(op.client, tok, mintBody("", 0, "k-fail")); again.status != http.StatusCreated {
		t.Fatalf("retry after the log recovered = %d, want 201; body %s", again.status, again.body)
	}
}

// TestInviteMintRouteIdempotencyAcrossRestart: a retry after the invite store
// is rebuilt from the WAL gets the original invite (invariant 10, durable).
func TestInviteMintRouteIdempotencyAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	st, lg := openWALInviteStore(t, dir)
	r := newMintRigWith(t, st, testBusFP(), nil)
	op := r.addOperator("restarter")
	tok := r.handshake(op)
	first := r.mint(op.client, tok, mintBody("before restart", 900, "k-restart"))
	if first.status != http.StatusCreated {
		t.Fatalf("mint = %d; body %s", first.status, first.body)
	}
	var orig OperatorInviteMintResponse
	opDecode(t, first.body, &orig)
	r.hs.Close()
	if err := lg.Close(); err != nil {
		t.Fatalf("closing the WAL: %v", err)
	}

	st2, lg2 := openWALInviteStore(t, dir)
	t.Cleanup(func() { _ = lg2.Close() })
	r2 := newMintRigWith(t, st2, testBusFP(), r.opRig)
	op.client = r2.clientFor(op.cert)
	tok2 := r2.handshake(op)

	again := r2.mint(op.client, tok2, mintBody("before restart", 900, "k-restart"))
	if again.status != http.StatusOK {
		t.Fatalf("retry after restart = %d, want 200; body %s", again.status, again.body)
	}
	var rep OperatorInviteMintResponse
	opDecode(t, again.body, &rep)
	if rep.InviteID != orig.InviteID || rep.ExpiresAt != orig.ExpiresAt || !rep.SecretUnavailable || rep.InviteSecret != "" {
		t.Fatalf("retry after restart = %+v, want the original %s with no secret", rep, orig.InviteID)
	}
	if reuse := r2.mint(op.client, tok2, mintBody("after restart", 900, "k-restart")); reuse.status != http.StatusConflict {
		t.Fatalf("key reuse after restart = %d, want 409", reuse.status)
	}
	if n := st2.Len(); n != 1 {
		t.Fatalf("the store holds %d invites after restart and retries, want 1", n)
	}
}

func TestInviteMintRouteMountRequiresFingerprintAndStore(t *testing.T) {
	t.Parallel()
	ml := &memInviteLog{}
	st, err := invite.NewStore(invite.StoreOptions{BusID: opTestBusID, Durable: ml})
	if err != nil {
		t.Fatalf("invite.NewStore: %v", err)
	}
	r := newOpRig(t)
	has := func(s *Server) bool {
		for _, p := range s.OperatorRoutes() {
			if p == RouteOperatorInviteMint {
				return true
			}
		}
		return false
	}
	buf := &opLockedBuffer{}
	noFP := New(Options{Identity: StaticIdentity(opTestBusID), Logger: logging.New(buf, logging.LevelDebug), Operators: r.ops, Invites: st})
	if has(noFP) {
		t.Fatal("the mint route is mounted without a bus certificate fingerprint")
	}
	if !strings.Contains(buf.String(), "NOT mounting the online invite-mint route") {
		t.Fatal("the unmounted route was not logged")
	}
	if has(New(Options{Identity: StaticIdentity(opTestBusID), Operators: r.ops, BusCertFingerprint: testBusFP()})) {
		t.Fatal("the mint route is mounted without an invite store")
	}
	if has(New(Options{Identity: StaticIdentity(opTestBusID), Invites: st, BusCertFingerprint: testBusFP()})) {
		t.Fatal("the mint route is mounted without an operator service")
	}
	full := New(Options{Identity: StaticIdentity(opTestBusID), Operators: r.ops, Invites: st, BusCertFingerprint: testBusFP()})
	if !has(full) {
		t.Fatal("the mint route is not mounted on a fully configured server")
	}
}

// TestInviteMintRouteRetryBeforeValidate: a request this route's limits now
// reject is still answered as a RETRY when its key already minted an invite
// with the same payload (INVMINT-3-FU-RETRY-BEFORE-VALIDATE, invariant 10).
// The original is seeded through Apply as a record minted by an earlier binary
// whose maximum lifetime was longer than invite.MaxTTL.
func TestInviteMintRouteRetryBeforeValidate(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("oldretrier")
	tok := r.handshake(op)

	overTTL := int64(invite.MaxTTL/time.Second) + 3600
	now := time.Now().UTC().Truncate(time.Second)
	seed := invite.Record{
		ID:           "inv-oooooooooooooooo",
		BusID:        opTestBusID,
		SecretDigest: invite.HashSecret("the earlier binary's secret"),
		Label:        "old",
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Duration(overTTL) * time.Second),
		State:        invite.StateOpen,
		MintedBy:     op.id,
		MintKey:      invite.MintKeyDigest(op.id, "k-old"),
		MintPayload:  invite.MintPayloadDigest("old", overTTL),
	}
	body, err := seed.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if err := r.invites.Apply(wal.Committed{PrepareIndex: 1, CommitIndex: 2, Entry: wal.Entry{Kind: invite.RecordKind, Body: body}}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	// Same key, same over-limit payload: 200 with the ORIGINAL invite.
	again := r.mint(op.client, tok, mintBody("old", overTTL, "k-old"))
	if again.status != http.StatusOK {
		t.Fatalf("retry of an over-limit original = %d, want 200; body %s", again.status, again.body)
	}
	var rep OperatorInviteMintResponse
	opDecode(t, again.body, &rep)
	if !rep.SecretUnavailable || rep.InviteID != seed.ID || rep.InviteSecret != "" {
		t.Fatalf("retry body %+v, want the original %s with secret_unavailable and no secret", rep, seed.ID)
	}

	// Same key, different over-limit payload: 409 key reuse, not 400.
	if got := r.mint(op.client, tok, mintBody("other", overTTL, "k-old")); got.status != http.StatusConflict || got.body != `{"error":"`+inviteMintKeyReuse+`"}`+"\n" {
		t.Fatalf("key reuse with an over-limit payload = %d %s, want 409 key reuse", got.status, got.body)
	}
	// Same key, invalid label: 409 key reuse as well.
	if got := r.mint(op.client, tok, mintBody("a\x1bb", 60, "k-old")); got.status != http.StatusConflict {
		t.Fatalf("key reuse with an invalid label = %d %s, want 409", got.status, got.body)
	}
	// A fresh key with the same over-limit lifetime, or an invalid label: 400.
	if got := r.mint(op.client, tok, mintBody("old", overTTL, "k-fresh")); got.status != http.StatusBadRequest || !strings.Contains(got.body, inviteMintBadTTL) {
		t.Fatalf("fresh over-limit mint = %d %s, want 400 bad ttl", got.status, got.body)
	}
	if got := r.mint(op.client, tok, mintBody("a\x1bb", 60, "k-fresh2")); got.status != http.StatusBadRequest || !strings.Contains(got.body, inviteMintBadLabel) {
		t.Fatalf("fresh invalid-label mint = %d %s, want 400 bad label", got.status, got.body)
	}
	// Operator B's identical key text is a different key: 400.
	opB := r.addOperator("otherop")
	tokB := r.handshake(opB)
	if got := r.mint(opB.client, tokB, mintBody("old", overTTL, "k-old")); got.status != http.StatusBadRequest {
		t.Fatalf("another operator's over-limit mint with the same key text = %d %s, want 400", got.status, got.body)
	}
	if ml.writes() != 0 {
		t.Fatalf("durable writes = %d, want 0: a retry or a refusal wrote an invite", ml.writes())
	}
}

// TestInviteMintRouteConcurrentIdenticalRequestsMintOnce sends the SAME body
// over several concurrent HTTP requests, so they all carry the same
// idempotency key and the same payload. Run under -race: exactly one request
// must mint (201), every other must be answered either with the original
// invite (200, the legitimate retry) or ErrMintInFlight (409, a retry caught
// between the key lookup and the durable write) -- and never a second durable
// write (invariant 10, INVMINT-3-FU-RETRY-BEFORE-VALIDATE's ReplayMint lookup
// and MintOnline's own race-closing lock are exercised together here, through
// the handler rather than directly against the store).
func TestInviteMintRouteConcurrentIdenticalRequestsMintOnce(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("httpracer")
	tok := r.handshake(op)
	body := mintBody("race", 600, "k-http-race")

	const n = 12
	var wg sync.WaitGroup
	var mu sync.Mutex
	ids := map[string]bool{}
	created := 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got := r.mint(op.client, tok, body)
			mu.Lock()
			defer mu.Unlock()
			switch got.status {
			case http.StatusCreated:
				created++
				var rep OperatorInviteMintResponse
				opDecode(t, got.body, &rep)
				ids[rep.InviteID] = true
			case http.StatusOK:
				var rep OperatorInviteMintResponse
				opDecode(t, got.body, &rep)
				ids[rep.InviteID] = true
			case http.StatusConflict:
				// ErrMintInFlight: legitimate, nothing minted by this request.
			default:
				t.Errorf("concurrent identical mint = %d, want 201, 200 or 409; body %s", got.status, got.body)
			}
		}()
	}
	wg.Wait()

	if created != 1 {
		t.Fatalf("%d of %d concurrent identical requests returned 201, want exactly 1", created, n)
	}
	if len(ids) != 1 {
		t.Fatalf("%d distinct invite ids returned across %d concurrent requests, want 1", len(ids), n)
	}
	if ml.writes() != 1 {
		t.Fatalf("durable writes = %d, want 1: a concurrent retry or in-flight refusal minted a second invite", ml.writes())
	}
}

// TestInviteMintRouteRetryBeforeValidateWithdrawnKey: when replay withdrew the
// invite an idempotency key minted (a later record for it could not be
// decoded), a retry with that key is 409, not a second invite.
func TestInviteMintRouteRetryBeforeValidateWithdrawnKey(t *testing.T) {
	r, ml := newMemMintRig(t)
	op := r.addOperator("withdrawnkey")
	tok := r.handshake(op)

	now := time.Now().UTC().Truncate(time.Second)
	seed := invite.Record{
		ID:           "inv-wwwwwwwwwwwwwwww",
		BusID:        opTestBusID,
		SecretDigest: invite.HashSecret("withdrawn secret"),
		Label:        "w",
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
		State:        invite.StateOpen,
		MintedBy:     op.id,
		MintKey:      invite.MintKeyDigest(op.id, "k-withdrawn"),
		MintPayload:  invite.MintPayloadDigest("w", 3600),
	}
	body, err := seed.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if err := r.invites.Apply(wal.Committed{PrepareIndex: 1, CommitIndex: 2, Entry: wal.Entry{Kind: invite.RecordKind, Body: body}}); err != nil {
		t.Fatalf("Apply: %v", err)
	}
	undecodable := []byte(`{"id":"` + seed.ID + `","state":"revoked","revoked_by":"op:newer-binary"}`)
	if err := r.invites.Apply(wal.Committed{PrepareIndex: 3, CommitIndex: 4, Entry: wal.Entry{Kind: invite.RecordKind, Body: undecodable}}); err != nil {
		t.Fatalf("Apply: %v", err)
	}

	for _, b := range []map[string]interface{}{mintBody("w", 3600, "k-withdrawn"), mintBody("w", int64(invite.MaxTTL/time.Second)+1, "k-withdrawn")} {
		got := r.mint(op.client, tok, b)
		if got.status != http.StatusConflict || got.body != `{"error":"`+inviteMintWithdrawn+`"}`+"\n" {
			t.Fatalf("retry with a withdrawn invite's key = %d %s, want 409 %q", got.status, got.body, inviteMintWithdrawn)
		}
		if strings.EqualFold(got.header.Get("Connection"), "close") {
			t.Fatal("the refusal set Connection: close; invariant 10 forbids disconnecting here")
		}
	}
	if ml.writes() != 0 {
		t.Fatalf("durable writes = %d, want 0: a second invite was minted under a withdrawn key", ml.writes())
	}
	if got := r.mint(op.client, tok, mintBody("w", 3600, "k-new")); got.status != http.StatusCreated {
		t.Fatalf("a new key = %d %s, want 201", got.status, got.body)
	}
}
