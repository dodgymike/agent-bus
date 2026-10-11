package httpapi

// INVMINT-8: the operator session plane on the wire.
//
// GUARD FILE. TestOperatorAuthPlanesDisjoint is an invariant-3 / invariant-11
// guard: removing or weakening it disables the check that an agent credential
// never satisfies an operator route, that an operator credential never
// satisfies an agent route, and that no operator path is on
// unauthenticatedRoutes. Security review is mandatory for any change to this
// file.
//
// Everything runs over REAL TLS (httptest.NewUnstartedServer + StartTLS with
// tls.RequestClientCert, the production listener's mode), with REAL
// certificates minted by buscert.LoadOrCreate, so every fingerprint the server
// reads comes from a handshake, never from a hand-set r.TLS.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const opTestBusID = "bus-opplane-test"

// opWantRefusalBody is the ONE body every operator-plane auth refusal carries.
const opWantRefusalBody = `{"error":"operator credential refused"}` + "\n"

// opLockedBuffer is a log sink safe to read while server goroutines write.
type opLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *opLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *opLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// opApplyLog is an auth.DurableWriter that applies each entry to the registry
// as wal.Txn.Commit does, without a data directory.
type opApplyLog struct {
	mu      sync.Mutex
	applier wal.Applier
	index   uint64
}

func (l *opApplyLog) Write(e wal.Entry) (wal.Committed, error) {
	l.mu.Lock()
	l.index += 2
	c := wal.Committed{PrepareIndex: l.index - 1, CommitIndex: l.index, Entry: e}
	l.mu.Unlock()
	if err := l.applier.Apply(c); err != nil {
		return wal.Committed{}, err
	}
	return c, nil
}

// opPrincipal is one certificate holder: an operator or an agent.
type opPrincipal struct {
	id     string
	cert   *buscert.Material
	priv   ed25519.PrivateKey
	client *http.Client
}

// opRig is a Server with BOTH an agent auth.Service and an
// auth.OperatorService, served over real mutual TLS.
type opRig struct {
	t      *testing.T
	srv    *Server
	hs     *httptest.Server
	agents *auth.Service
	reg    *auth.OperatorRegistry
	ops    *auth.OperatorService
	logBuf *opLockedBuffer

	// tokens is every token this test obtained, operator and agent alike, so
	// the log can be checked for all of them.
	tokens []string
}

func newOpRig(t *testing.T) *opRig {
	t.Helper()
	minter, err := ids.NewAgentIDMinter(opTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	roster := auth.NewMemoryRoster()
	agents, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatalf("building the agent auth service: %v", err)
	}
	// An enrolment-only hub reading the SAME roster, as cmd/agent-bus wires it
	// (hubRoster). It mounts GET /v1/operator/agents (TUI-36) so (e) pins it,
	// and lets that route's tests list the agents this rig enrols.
	h, err := hub.Open(hub.Options{BusID: opTestBusID, Roster: opRosterView{roster}})
	if err != nil {
		t.Fatalf("opening the enrolment-only hub: %v", err)
	}
	logBuf := &opLockedBuffer{}
	lg := logging.New(logBuf, logging.LevelDebug)
	reg := auth.NewOperatorRegistry(lg)
	if err := reg.Attach(&opApplyLog{applier: reg}); err != nil {
		t.Fatalf("attaching the operator registry: %v", err)
	}
	ops, err := auth.NewOperatorService(reg, auth.OperatorOptions{})
	if err != nil {
		t.Fatalf("building the operator service: %v", err)
	}
	srv := New(Options{
		Identity:  StaticIdentity(opTestBusID),
		Logger:    lg,
		Auth:      agents,
		Operators: ops,
		Hub:       h,
		// Mounts GET /v1/operator/audit (ADMIN-7) so (e) pins it. Nothing in
		// this rig reads the directory; it holds no trail.
		AuditDataDir: t.TempDir(),
	})
	hs := httptest.NewUnstartedServer(srv)
	hs.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	hs.StartTLS()
	t.Cleanup(hs.Close)
	return &opRig{t: t, srv: srv, hs: hs, agents: agents, reg: reg, ops: ops, logBuf: logBuf}
}

// clientFor returns an HTTPS client trusting the test server and presenting
// cert (nil: no client certificate).
func (r *opRig) clientFor(cert *buscert.Material) *http.Client {
	r.t.Helper()
	base, ok := r.hs.Client().Transport.(*http.Transport)
	if !ok {
		r.t.Fatalf("httptest client transport is %T, want *http.Transport", r.hs.Client().Transport)
	}
	tr := base.Clone()
	tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	if cert != nil {
		tr.TLSClientConfig.Certificates = []tls.Certificate{cert.TLSCertificate()}
	}
	r.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func opNewCert(t *testing.T, id string) *buscert.Material {
	t.Helper()
	m, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{BusID: id})
	if err != nil {
		t.Fatalf("buscert.LoadOrCreate(%s): %v", id, err)
	}
	return m
}

// addOperator registers a live operator bound to a fresh certificate.
func (r *opRig) addOperator(name string) *opPrincipal {
	r.t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		r.t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	id, err := auth.MintOperatorID(opTestBusID, name)
	if err != nil {
		r.t.Fatalf("MintOperatorID(%s): %v", name, err)
	}
	cert := opNewCert(r.t, "op-"+name)
	if err := r.reg.Add(auth.Operator{
		OperatorID:      id,
		Name:            name,
		AuthPublicKey:   pub,
		CertFingerprint: [32]byte(cert.Fingerprint()),
		CreatedAt:       time.Now(),
	}); err != nil {
		r.t.Fatalf("adding operator %s: %v", name, err)
	}
	return &opPrincipal{id: id, cert: cert, priv: priv, client: r.clientFor(cert)}
}

// addAgent enrols an agent bound to its own certificate and returns it with a
// LIVE agent token (obtained through the service, so this setup does not depend
// on the gates under test).
func (r *opRig) addAgent(name string) (*opPrincipal, string) {
	r.t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		r.t.Fatalf("ed25519.GenerateKey: %v", err)
	}
	cert := opNewCert(r.t, "agent-"+name)
	fp := [32]byte(cert.Fingerprint())
	res, err := r.agents.Enrol(auth.EnrolRequest{Name: name, PublicKey: pub, IdempotencyKey: "idem-" + name, ClientCertFingerprint: &fp})
	if err != nil {
		r.t.Fatalf("Enrol(%s): %v", name, err)
	}
	ch, err := r.agents.BeginSession(res.AgentID)
	if err != nil {
		r.t.Fatalf("BeginSession(%s): %v", res.AgentID, err)
	}
	if _, err := r.agents.CompleteSession(ch.Token, ed25519.Sign(priv, []byte(auth.SessionSigningContext+ch.Token))); err != nil {
		r.t.Fatalf("CompleteSession(%s): %v", res.AgentID, err)
	}
	r.tokens = append(r.tokens, ch.Token)
	return &opPrincipal{id: res.AgentID, cert: cert, priv: priv, client: r.clientFor(cert)}, ch.Token
}

type opResp struct {
	status int
	header http.Header
	body   string
}

func (r *opRig) do(c *http.Client, method, path, bearer string, body interface{}) opResp {
	r.t.Helper()
	var rd io.Reader
	if body != nil {
		var raw []byte
		switch b := body.(type) {
		case string:
			raw = []byte(b)
		default:
			var err error
			if raw, err = json.Marshal(b); err != nil {
				r.t.Fatalf("marshalling a request body: %v", err)
			}
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, r.hs.URL+path, rd)
	if err != nil {
		r.t.Fatalf("building %s %s: %v", method, path, err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := c.Do(req)
	if err != nil {
		r.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		r.t.Fatalf("reading %s %s: %v", method, path, err)
	}
	return opResp{status: resp.StatusCode, header: resp.Header, body: string(b)}
}

func (r *opRig) begin(c *http.Client, operatorID string) opResp {
	return r.do(c, http.MethodPost, RouteOperatorSessionBegin, "", OperatorSessionBeginRequestBody{OperatorID: operatorID})
}

func (r *opRig) complete(c *http.Client, token string, sig []byte) opResp {
	return r.do(c, http.MethodPost, RouteOperatorSessionComplete, "", OperatorSessionCompleteRequestBody{
		Token:     token,
		Signature: base64.StdEncoding.EncodeToString(sig),
	})
}

func (r *opRig) whoami(c *http.Client, token string) opResp {
	return r.do(c, http.MethodGet, RouteOperatorWhoami, token, nil)
}

// handshake runs begin -> sign -> complete over op's own client and returns the
// ACTIVE operator token.
func (r *opRig) handshake(op *opPrincipal) string {
	r.t.Helper()
	b := r.begin(op.client, op.id)
	if b.status != http.StatusOK {
		r.t.Fatalf("operator begin for %s = %d, want 200; body %s", op.id, b.status, b.body)
	}
	var began OperatorSessionBeginResponseBody
	opDecode(r.t, b.body, &began)
	if began.Token == "" || began.OperatorID != op.id || began.ChallengeExpiresAt == "" {
		r.t.Fatalf("operator begin body %s: want operator_id %q, a token and challenge_expires_at", b.body, op.id)
	}
	r.tokens = append(r.tokens, began.Token)
	c := r.complete(op.client, began.Token, ed25519.Sign(op.priv, []byte(auth.OperatorSessionSigningContext+began.Token)))
	if c.status != http.StatusOK {
		r.t.Fatalf("operator complete for %s = %d, want 200; body %s", op.id, c.status, c.body)
	}
	return began.Token
}

func opDecode(t *testing.T, body string, dst interface{}) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		t.Fatalf("decoding %q into %T (unknown fields refused): %v", body, dst, err)
	}
}

// opWantRefused asserts an operator-plane auth refusal: the status, the ONE
// fixed body, and no "Connection: close" (invariant 10: refusals only).
func opWantRefused(t *testing.T, got opResp, wantStatus int, what string) {
	t.Helper()
	if got.status != wantStatus {
		t.Fatalf("%s: status = %d, want %d; body %s", what, got.status, wantStatus, got.body)
	}
	if got.body != opWantRefusalBody {
		t.Fatalf("%s: body = %q, want the one fixed refusal %q", what, got.body, opWantRefusalBody)
	}
	if strings.EqualFold(got.header.Get("Connection"), "close") {
		t.Fatalf("%s: the refusal set Connection: close; invariant 10 forbids disconnecting here", what)
	}
}

// assertNoTokenLogged fails if any token this rig obtained appears in the log.
func (r *opRig) assertNoTokenLogged() {
	r.t.Helper()
	logs := r.logBuf.String()
	if len(r.tokens) == 0 {
		r.t.Fatal("no tokens were collected, so the log check below would pass having checked nothing")
	}
	for _, tok := range r.tokens {
		if strings.Contains(logs, tok) {
			r.t.Fatalf("a session token appears in the server log; tokens are credentials and are never logged")
		}
	}
}

// TestOperatorSessionRoutes drives the operator session plane end to end over
// real mutual TLS.
func TestOperatorSessionRoutes(t *testing.T) {
	r := newOpRig(t)
	alice := r.addOperator("alice")

	t.Run("begin, sign, complete, whoami", func(t *testing.T) {
		b := r.begin(alice.client, alice.id)
		if b.status != http.StatusOK {
			t.Fatalf("begin = %d, want 200; body %s", b.status, b.body)
		}
		if got := b.header.Get("Cache-Control"); got != "no-store" {
			t.Fatalf("begin Cache-Control = %q, want no-store: the body carries a credential", got)
		}
		var began OperatorSessionBeginResponseBody
		opDecode(t, b.body, &began)
		if began.OperatorID != alice.id || began.Token == "" {
			t.Fatalf("begin body %s: want operator_id %q and a token", b.body, alice.id)
		}
		if _, err := time.Parse(time.RFC3339Nano, began.ChallengeExpiresAt); err != nil {
			t.Fatalf("challenge_expires_at %q is not RFC3339: %v", began.ChallengeExpiresAt, err)
		}
		r.tokens = append(r.tokens, began.Token)

		// whoami on the PENDING token refuses: a pending session is not a
		// credential.
		opWantRefused(t, r.whoami(alice.client, began.Token), http.StatusUnauthorized, "whoami on a pending token")

		c := r.complete(alice.client, began.Token, ed25519.Sign(alice.priv, []byte(auth.OperatorSessionSigningContext+began.Token)))
		if c.status != http.StatusOK {
			t.Fatalf("complete = %d, want 200; body %s", c.status, c.body)
		}
		var done OperatorSessionCompleteResponseBody
		opDecode(t, c.body, &done)
		if done.OperatorID != alice.id {
			t.Fatalf("complete operator_id = %q, want %q", done.OperatorID, alice.id)
		}
		if done.LifetimeSeconds != int(auth.SessionLifetime/time.Second) || done.RefreshAfterSeconds != int(auth.RefreshAfter()/time.Second) {
			t.Fatalf("complete lifetime/refresh = %d/%d, want %d/%d", done.LifetimeSeconds, done.RefreshAfterSeconds,
				int(auth.SessionLifetime/time.Second), int(auth.RefreshAfter()/time.Second))
		}
		if strings.Contains(c.body, began.Token) {
			t.Fatal("complete echoed the token")
		}

		w := r.whoami(alice.client, began.Token)
		if w.status != http.StatusOK {
			t.Fatalf("whoami = %d, want 200; body %s", w.status, w.body)
		}
		var me OperatorWhoamiResponseBody
		opDecode(t, w.body, &me)
		if me.OperatorID != alice.id || me.ExpiresAt != done.ExpiresAt {
			t.Fatalf("whoami = %+v, want operator_id %q expires_at %q", me, alice.id, done.ExpiresAt)
		}

		logs := r.logBuf.String()
		for _, want := range []string{"operator session challenge issued", "operator session activated", "operator request authenticated"} {
			if !strings.Contains(logs, want) {
				t.Fatalf("the log has no %q line; operator actions must be attributable", want)
			}
		}
		if !strings.Contains(logs, alice.id) {
			t.Fatalf("the log never names %s; operator actions must be attributable (invariant 6)", alice.id)
		}
	})

	t.Run("a bad signature on complete is refused 401", func(t *testing.T) {
		b := r.begin(alice.client, alice.id)
		var began OperatorSessionBeginResponseBody
		opDecode(t, b.body, &began)
		r.tokens = append(r.tokens, began.Token)
		_, otherPriv, _ := ed25519.GenerateKey(rand.Reader)
		opWantRefused(t, r.complete(alice.client, began.Token, ed25519.Sign(otherPriv, []byte(auth.OperatorSessionSigningContext+began.Token))),
			http.StatusUnauthorized, "complete with a signature by the wrong key")
		// The AGENT signing context does not verify on the operator plane.
		b = r.begin(alice.client, alice.id)
		opDecode(t, b.body, &began)
		r.tokens = append(r.tokens, began.Token)
		opWantRefused(t, r.complete(alice.client, began.Token, ed25519.Sign(alice.priv, []byte(auth.SessionSigningContext+began.Token))),
			http.StatusUnauthorized, "complete signed under the AGENT signing context")
	})

	t.Run("bodies are decoded strictly", func(t *testing.T) {
		got := r.do(alice.client, http.MethodPost, RouteOperatorSessionBegin, "", `{"operator_id":"`+alice.id+`","extra":1}`)
		if got.status != http.StatusBadRequest {
			t.Fatalf("begin with an unknown field = %d, want 400; body %s", got.status, got.body)
		}
		got = r.do(alice.client, http.MethodGet, RouteOperatorSessionBegin, "", nil)
		if got.status != http.StatusMethodNotAllowed {
			t.Fatalf("GET begin = %d, want 405", got.status)
		}
	})

	t.Run("revoking the operator refuses the very next whoami, no restart", func(t *testing.T) {
		bob := r.addOperator("bob")
		tok := r.handshake(bob)
		if w := r.whoami(bob.client, tok); w.status != http.StatusOK {
			t.Fatalf("whoami before revoke = %d, want 200; body %s", w.status, w.body)
		}
		if _, err := r.reg.Revoke(bob.id, "test: laptop lost", time.Now()); err != nil {
			t.Fatalf("revoking %s: %v", bob.id, err)
		}
		opWantRefused(t, r.whoami(bob.client, tok), http.StatusUnauthorized, "whoami after revocation")
		opWantRefused(t, r.begin(bob.client, bob.id), http.StatusForbidden, "begin by a revoked operator")
	})

	t.Run("begin refusals are byte-identical across unknown, revoked and wrong-certificate", func(t *testing.T) {
		carol := r.addOperator("carol")
		dave := r.addOperator("dave")
		erin := r.addOperator("erin")
		if _, err := r.reg.Revoke(erin.id, "test: retired", time.Now()); err != nil {
			t.Fatalf("revoking %s: %v", erin.id, err)
		}
		ghost, err := auth.MintOperatorID(opTestBusID, "ghost")
		if err != nil {
			t.Fatalf("MintOperatorID: %v", err)
		}
		before := r.ops.SessionCount()
		cases := []struct {
			name string
			got  opResp
		}{
			{"unknown operator over a live operator's certificate", r.begin(carol.client, ghost)},
			{"revoked operator over its own certificate", r.begin(erin.client, erin.id)},
			{"live operator named over ANOTHER operator's certificate", r.begin(dave.client, carol.id)},
			{"malformed operator id", r.begin(carol.client, "not-an-operator-id")},
		}
		for _, c := range cases {
			opWantRefused(t, c.got, http.StatusForbidden, c.name)
		}
		if after := r.ops.SessionCount(); after != before {
			t.Fatalf("refused begins changed the operator session table from %d to %d entries; a refusal must mint nothing", before, after)
		}
	})

	t.Run("whoami refusals carry the one body: unknown token, revoked, wrong certificate", func(t *testing.T) {
		frank := r.addOperator("frank")
		gina := r.addOperator("gina")
		tok := r.handshake(frank)
		opWantRefused(t, r.whoami(frank.client, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"), http.StatusUnauthorized, "unknown token")
		opWantRefused(t, r.whoami(gina.client, tok), http.StatusForbidden, "frank's token over gina's certificate")
		if _, err := r.reg.Revoke(frank.id, "test", time.Now()); err != nil {
			t.Fatalf("revoking %s: %v", frank.id, err)
		}
		opWantRefused(t, r.whoami(frank.client, tok), http.StatusUnauthorized, "revoked operator's token")
	})

	t.Run("no token is ever logged", func(t *testing.T) {
		r.assertNoTokenLogged()
	})
}

// TestOperatorAuthPlanesDisjoint is the GUARD for the operator plane (see the
// file header). Each arm names the mutation it catches.
func TestOperatorAuthPlanesDisjoint(t *testing.T) {
	r := newOpRig(t)
	op := r.addOperator("opal")
	other := r.addOperator("onyx")
	agent, agentToken := r.addAgent("worker")
	opToken := r.handshake(op)

	// Positive control: the operator token works on its own route over its own
	// certificate, so every refusal below is about the plane, not a broken
	// token.
	if w := r.whoami(op.client, opToken); w.status != http.StatusOK {
		t.Fatalf("control: whoami with a live operator token = %d, want 200; body %s", w.status, w.body)
	}

	t.Run("(a) a valid AGENT token never satisfies an operator route", func(t *testing.T) {
		// Catches: the operator arm falling back to s.auth.Authenticate.
		opWantRefused(t, r.whoami(agent.client, agentToken), http.StatusUnauthorized, "agent token over the agent's own certificate")
		opWantRefused(t, r.whoami(op.client, agentToken), http.StatusUnauthorized, "agent token over an operator's certificate")
		// The agent's certificate alone opens no handshake for the operator.
		opWantRefused(t, r.begin(agent.client, op.id), http.StatusForbidden, "operator begin over an agent's certificate")

		// THE ARM ITSELF MUST REFUSE (security gate, INVMINT-8). The whoami
		// checks above cannot tell an arm refusal from handleOperatorWhoami's
		// own "no operator principal" refusal, so an arm that fell back to
		// s.auth.Authenticate and admitted the request with an AGENT principal
		// would still read 401 there. This probe is an ACTION route whose
		// handler fails the test if it is EVER reached by an agent token, and
		// records any agent principal it sees. It is served by a second Server
		// over the same services, with the probe recorded before serving, so
		// no map is written while requests are in flight.
		const probePath = "/v1/opplane-test-action-probe"
		probe := New(Options{Identity: StaticIdentity(opTestBusID), Logger: logging.New(r.logBuf, logging.LevelDebug), Auth: r.agents, Operators: r.ops})
		probe.operatorRoutes[probePath] = operatorRouteAction
		var mu sync.Mutex
		var reached []string
		inner := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if p, ok := PrincipalFromContext(req.Context()); ok {
				reached = append(reached, "AGENT principal "+p.AgentID)
			} else if p, ok := OperatorPrincipalFromContext(req.Context()); ok {
				reached = append(reached, "operator "+p.OperatorID)
			} else {
				reached = append(reached, "no principal")
			}
			w.WriteHeader(http.StatusNoContent)
		})
		phs := httptest.NewUnstartedServer(LoggingMiddleware(probe.log, probe.WithClientCertificate(probe.authMiddleware(inner))))
		phs.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
		phs.StartTLS()
		defer phs.Close()
		probeClient := func(cert *buscert.Material) *http.Client {
			tr := phs.Client().Transport.(*http.Transport).Clone()
			tr.TLSClientConfig = tr.TLSClientConfig.Clone()
			tr.TLSClientConfig.Certificates = []tls.Certificate{cert.TLSCertificate()}
			t.Cleanup(tr.CloseIdleConnections)
			return &http.Client{Transport: tr, Timeout: 10 * time.Second}
		}
		call := func(c *http.Client, token string) int {
			req, err := http.NewRequest(http.MethodGet, phs.URL+probePath, nil)
			if err != nil {
				t.Fatalf("building the probe request: %v", err)
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := c.Do(req)
			if err != nil {
				t.Fatalf("probe request: %v", err)
			}
			resp.Body.Close()
			return resp.StatusCode
		}
		agentProbe, opProbe := probeClient(agent.cert), probeClient(op.cert)
		if got := call(agentProbe, agentToken); got != http.StatusUnauthorized {
			t.Errorf("agent token over the agent's certificate on an operator ACTION route = %d, want 401 from the arm", got)
		}
		if got := call(opProbe, agentToken); got != http.StatusUnauthorized {
			t.Errorf("agent token over an operator's certificate on an operator ACTION route = %d, want 401 from the arm", got)
		}
		mu.Lock()
		gotReached := append([]string(nil), reached...)
		mu.Unlock()
		if len(gotReached) != 0 {
			t.Fatalf("an AGENT token reached an operator ACTION handler (%q); the operator arm must refuse it before any handler runs", gotReached)
		}
		// Positive control: the operator's own token reaches the probe with an
		// OPERATOR principal and no agent principal, so the refusals above are
		// the arm's verdict on the credential, not a broken probe.
		if got := call(opProbe, opToken); got != http.StatusNoContent {
			t.Fatalf("control: operator token on the probe = %d, want 204", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(reached) != 1 || reached[0] != "operator "+op.id {
			t.Fatalf("control: the probe saw %q, want exactly one request carrying operator %s and no agent principal", reached, op.id)
		}
	})

	t.Run("(b) a valid OPERATOR token never satisfies an agent route", func(t *testing.T) {
		// Catches: the agent arm consulting the OperatorService. The control
		// shows the agent gate admits a real agent on the same route (the
		// handler's 405 for GET), so the 401 is the gate's verdict.
		if got := r.do(agent.client, http.MethodGet, RouteLeave, agentToken, nil); got.status != http.StatusMethodNotAllowed {
			t.Fatalf("control: GET %s with a live agent token = %d, want 405 (gate passed, handler refused the method); body %s", RouteLeave, got.status, got.body)
		}
		for _, c := range []*http.Client{op.client, agent.client} {
			got := r.do(c, http.MethodGet, RouteLeave, opToken, nil)
			if got.status != http.StatusUnauthorized {
				t.Fatalf("GET %s with an OPERATOR token = %d, want 401; body %s", RouteLeave, got.status, got.body)
			}
		}
		// A non-canonical spelling of an operator path is not an operator route:
		// it falls to the agent arm and the operator token is refused there.
		for _, p := range []string{RouteOperatorWhoami + "/", "/v1/operator//whoami", "/v1/operator/"} {
			if got := r.do(op.client, http.MethodGet, p, opToken, nil); got.status != http.StatusUnauthorized {
				t.Fatalf("GET %s with an operator token = %d, want 401 (exact-path matching only)", p, got.status)
			}
		}
	})

	t.Run("(c) an operator token over a certificate that is not that operator's is refused", func(t *testing.T) {
		// Catches: Authenticate called with a zero/constant fingerprint, or the
		// fingerprint taken from anywhere but this connection.
		opWantRefused(t, r.whoami(other.client, opToken), http.StatusForbidden, "over another operator's certificate")
		opWantRefused(t, r.whoami(agent.client, opToken), http.StatusForbidden, "over an agent's certificate")
		// And the session is still good over its own certificate: refusals do
		// not destroy it.
		if w := r.whoami(op.client, opToken); w.status != http.StatusOK {
			t.Fatalf("whoami over the right certificate after the refusals = %d, want 200", w.status)
		}
	})

	t.Run("(d) no client certificate is refused on begin, complete and whoami", func(t *testing.T) {
		bare := r.clientFor(nil)
		before := r.logBuf.String()
		opWantRefused(t, r.begin(bare, op.id), http.StatusUnauthorized, "begin with no certificate")
		opWantRefused(t, r.complete(bare, opToken, make([]byte, ed25519.SignatureSize)), http.StatusUnauthorized, "complete with no certificate")
		opWantRefused(t, r.whoami(bare, opToken), http.StatusUnauthorized, "whoami with no certificate")
		// The bearer header is irrelevant on a certificate-less connection.
		opWantRefused(t, r.do(bare, http.MethodGet, RouteOperatorWhoami, "", nil), http.StatusUnauthorized, "whoami with nothing")

		// The HTTP response for begin and complete is byte-identical whether the
		// presence check runs in serveOperatorRoute (the middleware's operator
		// arm) or in the handshake handler's operatorConnFingerprint, which
		// repeats the same check and is documented as unreachable when the arm
		// did its job. The log is where the two are told apart: catches a
		// mutation that moves or skips the arm's presence check for the
		// HANDSHAKE class, which no status-code or body assertion above can see.
		delta := strings.TrimPrefix(r.logBuf.String(), before)
		if strings.Contains(delta, "should have refused it") {
			t.Fatalf("a handshake handler's own (supposedly unreachable) certificate check fired; the operator arm's presence check did not run first for begin/complete:\n%s", delta)
		}
		if !strings.Contains(delta, "no usable client certificate was presented, and every operator route requires one (invariant 11)") {
			t.Fatalf("the operator arm's own presence-check refusal never logged for a certificate-less begin/complete:\n%s", delta)
		}
	})

	t.Run("(e) operator, peer and allow-listed route sets are pairwise disjoint; the allow-list is unchanged", func(t *testing.T) {
		wantAllow := []string{"/healthz", "/v1/discovery", "/v1/enroll", "/v1/info", "/v1/session/begin", "/v1/session/complete"}
		gotAllow := UnauthenticatedRoutes()
		if strings.Join(gotAllow, "\n") != strings.Join(wantAllow, "\n") {
			t.Fatalf("UnauthenticatedRoutes() = %q, want exactly %q", gotAllow, wantAllow)
		}
		// RouteOperatorAgentClearSessions (AUTH-7) and RouteOperatorAgentRemove
		// (ADMIN-11) are mounted whenever an operator service is: they need
		// only the agent auth service, which every server has.
		// RouteOperatorStatus (ADMIN-8) is mounted whenever an operator service
		// is: each counter section it cannot fill is null.
		// RouteOperatorAgents (TUI-36) is mounted when an operator service AND
		// a hub are set; this rig sets both.
		// RouteOperatorAudit (ADMIN-7) is mounted when an operator service AND
		// Options.AuditDataDir are set; this rig sets both. Adding a route here
		// is a deliberate change to the operator surface and goes through the
		// security gate.
		wantOps := []string{RouteOperatorSessionBegin, RouteOperatorSessionComplete, RouteOperatorWhoami, RouteOperatorAgentClearSessions, RouteOperatorAgentRemove, RouteOperatorAgents, RouteOperatorStatus, RouteOperatorAudit}
		sort.Strings(wantOps)
		gotOps := r.srv.OperatorRoutes()
		if strings.Join(gotOps, "\n") != strings.Join(wantOps, "\n") {
			t.Fatalf("OperatorRoutes() = %q, want exactly %q", gotOps, wantOps)
		}
		peer := map[string]bool{}
		for _, p := range r.srv.PeerRoutes() {
			peer[p] = true
		}
		for _, p := range gotOps {
			if IsUnauthenticatedRoute(p) {
				t.Errorf("operator route %s is on unauthenticatedRoutes; it would be served to an anonymous caller", p)
			}
			if peer[p] || r.srv.isPeerRoute(p) {
				t.Errorf("operator route %s is also a peer route", p)
			}
			if !strings.HasPrefix(p, "/v1/operator/") {
				t.Errorf("operator route %s is outside /v1/operator/", p)
			}
		}
		for _, p := range gotAllow {
			if peer[p] {
				t.Errorf("allow-listed %s is also a peer route", p)
			}
		}
	})

	t.Run("(e) the mount helper refuses an allow-listed path and a peer path", func(t *testing.T) {
		// Catches: deleting either refusal in mountOperatorRoute.
		s := New(Options{Identity: StaticIdentity(opTestBusID), Operators: r.ops})
		mux := http.NewServeMux()
		s.mountOperatorRoute(mux, RouteEnroll, operatorRouteAction, s.handleOperatorWhoami)
		if _, ok := s.operatorRoute(RouteEnroll); ok {
			t.Fatalf("mountOperatorRoute recorded %s, which is on unauthenticatedRoutes", RouteEnroll)
		}
		const fakePeer = "/v1/opplane-test-peer"
		if s.peerRoutes == nil {
			s.peerRoutes = map[string]struct{}{}
		}
		s.peerRoutes[fakePeer] = struct{}{}
		s.mountOperatorRoute(mux, fakePeer, operatorRouteAction, s.handleOperatorWhoami)
		if _, ok := s.operatorRoute(fakePeer); ok {
			t.Fatalf("mountOperatorRoute recorded %s, which is a peer route", fakePeer)
		}
	})

	t.Run("operator routes are not in the discovery document", func(t *testing.T) {
		got := r.do(r.clientFor(nil), http.MethodGet, RouteDiscovery, "", nil)
		if got.status != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", RouteDiscovery, got.status)
		}
		if strings.Contains(got.body, "/v1/operator") {
			t.Fatalf("the discovery document mentions /v1/operator; discovery is agent-facing and anonymous, an admin route does not go on it")
		}
	})

	t.Run("without Options.Operators no operator route is mounted and the paths refuse 401", func(t *testing.T) {
		s := New(Options{Identity: StaticIdentity(opTestBusID), Auth: r.agents})
		if got := s.OperatorRoutes(); len(got) != 0 {
			t.Fatalf("OperatorRoutes() = %q on a server with no operator service, want none", got)
		}
		for _, p := range []string{RouteOperatorSessionBegin, RouteOperatorSessionComplete, RouteOperatorWhoami} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, p, strings.NewReader(`{}`))
			req.Header.Set("Authorization", "Bearer "+opToken)
			s.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s on a server without operators = %d, want 401", p, rec.Code)
			}
		}
	})

	t.Run("no token is ever logged", func(t *testing.T) {
		r.tokens = append(r.tokens, opToken, agentToken)
		r.assertNoTokenLogged()
	})
}
