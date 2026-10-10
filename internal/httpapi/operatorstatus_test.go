package httpapi

// ADMIN-8: GET /v1/operator/status on the wire, over real mutual TLS (the
// opRig in operatorsession_invmint8_test.go). Every test here is named
// TestOperatorStatus* (the task's proof pattern).

import (
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/invite"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	statusTestVersion = "v9.8.7-statustest"
	// statusTestBodyMarker is a message body. Bodies are never on this route.
	statusTestBodyMarker = "STATUS-BODY-MARKER-must-not-appear"
	// statusTestLabel is an invite label. Labels are not on this route.
	statusTestLabel = "status-label-must-not-appear"
)

// countingDurable is an httpapi.DurableLog that counts writes and applies
// nothing. The status route must leave it at zero.
type countingDurable struct {
	mu sync.Mutex
	n  int
}

func (d *countingDurable) Write(e wal.Entry) (wal.Committed, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.n++
	return wal.Committed{PrepareIndex: uint64(2*d.n - 1), CommitIndex: uint64(2 * d.n), Entry: e}, nil
}

func (d *countingDurable) writes() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n
}

type statusRig struct {
	*opRig
	roster   *auth.MemoryRoster
	hub      *hub.Hub
	invites  *invite.Store
	inviteLg *memInviteLog
	durable  *countingDurable
	started  time.Time
}

// newStatusRig is newOpRig with every status source wired: a hub (message
// store), a roster size, an invite store and a durable log that counts writes.
// With full=false only the operator service and agent auth are wired, and
// RosterSize is left nil.
func newStatusRig(t *testing.T, full bool) *statusRig {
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
	started := time.Now().Add(-90 * time.Second)
	opts := Options{
		Identity:  StaticIdentity(opTestBusID),
		Logger:    lg,
		Version:   statusTestVersion,
		StartedAt: started,
		Auth:      agents,
		Operators: ops,
	}
	sr := &statusRig{roster: roster, started: started, durable: &countingDurable{}}
	if full {
		h, err := hub.Open(hub.Options{BusID: opTestBusID, Roster: hub.NewStaticRoster()})
		if err != nil {
			t.Fatalf("hub.Open: %v", err)
		}
		ml := &memInviteLog{}
		st, err := invite.NewStore(invite.StoreOptions{BusID: opTestBusID, Durable: ml})
		if err != nil {
			t.Fatalf("invite.NewStore: %v", err)
		}
		ml.st = st
		sr.hub, sr.invites, sr.inviteLg = h, st, ml
		opts.Hub = h
		opts.Invites = st
		opts.RosterSize = roster.Len
		opts.Durable = sr.durable
		opts.BusCertFingerprint = testBusFP()
	}
	srv := New(opts)
	hs := httptest.NewUnstartedServer(srv)
	hs.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	hs.StartTLS()
	t.Cleanup(hs.Close)
	sr.opRig = &opRig{t: t, srv: srv, hs: hs, agents: agents, reg: reg, ops: ops, logBuf: logBuf}
	return sr
}

func (r *statusRig) status(c *http.Client, token string) opResp {
	return r.do(c, http.MethodGet, RouteOperatorStatus, token, nil)
}

// keyPaths flattens a decoded JSON object into its dotted key paths, objects
// only (the response has no arrays). A null section contributes its own key.
func keyPaths(prefix string, v interface{}, out *[]string) {
	m, ok := v.(map[string]interface{})
	if !ok {
		return
	}
	for k, child := range m {
		p := k
		if prefix != "" {
			p = prefix + "." + k
		}
		*out = append(*out, p)
		keyPaths(p, child, out)
	}
}

// TestOperatorStatusRefusesAgentCredential: the route is an operator ACTION
// route. No bearer, an agent token (over the agent's certificate or over an
// operator's), and no client certificate are refused 401; an operator token
// over ANOTHER operator's certificate is refused 403 (invariant 11's
// cross-check). Every refusal carries the one fixed body and no counter.
func TestOperatorStatusRefusesAgentCredential(t *testing.T) {
	r := newStatusRig(t, true)
	op := r.addOperator("owner")
	other := r.addOperator("other")
	agent, agentTok := r.addAgent("worker")
	opTok := r.handshake(op)

	if got := r.status(op.client, opTok); got.status != http.StatusOK {
		t.Fatalf("control: operator token over its own certificate = %d, want 200; body %s", got.status, got.body)
	}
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
		{"operator token with no client certificate", r.clientFor(nil), opTok, http.StatusUnauthorized},
	} {
		got := r.status(c.client, c.tok)
		if got.status != c.status {
			t.Errorf("%s: status = %d, want %d; body %s", c.what, got.status, c.status, got.body)
			continue
		}
		if got.body != opWantRefusalBody {
			t.Errorf("%s: body = %q, want the fixed refusal %q", c.what, got.body, opWantRefusalBody)
		}
	}

	if class, ok := r.srv.operatorRoute(RouteOperatorStatus); !ok || class != operatorRouteAction {
		t.Fatalf("operator route class of %s = (%v, %v), want ACTION", RouteOperatorStatus, class, ok)
	}
	if IsUnauthenticatedRoute(RouteOperatorStatus) {
		t.Fatalf("%s is on the unauthenticated allow-list", RouteOperatorStatus)
	}

	// Method and query are validated after authentication.
	if got := r.do(op.client, http.MethodPost, RouteOperatorStatus, opTok, `{}`); got.status != http.StatusMethodNotAllowed {
		t.Errorf("POST with an operator token = %d, want 405; body %s", got.status, got.body)
	}
	if got := r.status(op.client, opTok+"x"); got.status != http.StatusUnauthorized {
		t.Errorf("a mangled operator token = %d, want 401", got.status)
	}
	got := r.do(op.client, http.MethodGet, RouteOperatorStatus+"?verbose=1", opTok, nil)
	if got.status != http.StatusBadRequest || strings.Contains(got.body, "verbose") {
		t.Errorf("a query string = %d %s, want 400 that does not echo the query", got.status, got.body)
	}

	r.tokens = append(r.tokens, opTok, agentTok)
	r.assertNoTokenLogged()
}

// TestOperatorStatusRouteAbsentWithoutOperatorService: no operator service, no
// route; the path then falls to the agent arm and an agent token is refused.
func TestOperatorStatusRouteAbsentWithoutOperatorService(t *testing.T) {
	t.Parallel()
	s := New(Options{Identity: StaticIdentity(opTestBusID)})
	for _, p := range s.OperatorRoutes() {
		if p == RouteOperatorStatus {
			t.Fatalf("%s mounted without an operator service", RouteOperatorStatus)
		}
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, RouteOperatorStatus, nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET %s on a server without operators = %d, want 401", RouteOperatorStatus, rec.Code)
	}
}

// wantStatusKeys is THE key set. Adding, removing or renaming a field of
// OperatorStatusResponse (or a nested section) must change this list, and
// that change is reviewed by the security gate: every key is a disclosure to
// any holder of an operator credential.
var wantStatusKeys = []string{
	"agents",
	"agents.enrolled",
	"agents.sessions",
	"bus_id",
	"invites",
	"invites.replay_discards",
	"invites.replay_discards.refused",
	"invites.replay_discards.unattributed",
	"invites.replay_discards.undecodable",
	"invites.replay_discards.unremembered",
	"invites.replay_discards.withdrawn",
	"invites.retained",
	"messages",
	"messages.dropped",
	"messages.head_seq",
	"messages.oldest_seq",
	"messages.retained",
	"messages.retained_bytes",
	"operator_sessions",
	"uptime_seconds",
	"version",
}

// TestOperatorStatusFieldSetIsExhaustive pins the EXACT JSON key set, nested
// keys included: it fails on an extra key and on a missing one. On a server
// with no optional source wired the TOP-LEVEL key set is unchanged and the
// sections are null.
func TestOperatorStatusFieldSetIsExhaustive(t *testing.T) {
	r := newStatusRig(t, true)
	op := r.addOperator("owner")
	opTok := r.handshake(op)

	got := r.status(op.client, opTok)
	if got.status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", got.status, got.body)
	}
	if cc := got.header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal([]byte(got.body), &doc); err != nil {
		t.Fatalf("decoding %s: %v", got.body, err)
	}
	var keys []string
	keyPaths("", doc, &keys)
	sort.Strings(keys)
	if strings.Join(keys, "\n") != strings.Join(wantStatusKeys, "\n") {
		t.Fatalf("GET %s key set changed.\n got: %q\nwant: %q\n"+
			"Every key on this route is disclosed to any operator credential holder. Adding one is a\n"+
			"deliberate change: update wantStatusKeys, CONTRACTS-HTTP.md and the client decoder, and\n"+
			"it goes through the security gate. It must stay an aggregate (ADMIN-8).", RouteOperatorStatus, keys, wantStatusKeys)
	}

	// The decoder the client uses refuses unknown fields; the server's own
	// struct must round-trip the body with nothing left over.
	var typed OperatorStatusResponse
	opDecode(t, got.body, &typed)

	// Minimal server: same top-level keys, every optional section null.
	bare := newStatusRig(t, false)
	bop := bare.addOperator("owner")
	btok := bare.handshake(bop)
	bgot := bare.status(bop.client, btok)
	if bgot.status != http.StatusOK {
		t.Fatalf("bare server status = %d, want 200; body %s", bgot.status, bgot.body)
	}
	var bdoc map[string]interface{}
	if err := json.Unmarshal([]byte(bgot.body), &bdoc); err != nil {
		t.Fatalf("decoding %s: %v", bgot.body, err)
	}
	var top []string
	for k := range bdoc {
		top = append(top, k)
	}
	sort.Strings(top)
	if want := "agents,bus_id,invites,messages,operator_sessions,uptime_seconds,version"; strings.Join(top, ",") != want {
		t.Fatalf("bare server top-level keys = %v, want %s", top, want)
	}
	for _, k := range []string{"agents", "invites", "messages"} {
		if bdoc[k] != nil {
			t.Errorf("bare server %s = %v, want null (its source is not wired)", k, bdoc[k])
		}
	}
}

// TestOperatorStatusCountsReflectTheBus: each counter reads its source, and
// reading writes nothing durable.
func TestOperatorStatusCountsReflectTheBus(t *testing.T) {
	r := newStatusRig(t, true)
	op := r.addOperator("owner")
	_, _ = r.addAgent("worker")
	_, _ = r.addAgent("helper")
	opTok := r.handshake(op)
	if _, err := r.invites.Mint(invite.MintRequest{Label: statusTestLabel}); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := r.hub.Store().Append(store.Message{ID: opTestBusID + ".m-1", Seq: 7, Pos: 3, Body: []byte(statusTestBodyMarker), SentAt: time.Now()}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	inviteWrites, durableWrites := r.inviteLg.writes(), r.durable.writes()

	var body OperatorStatusResponse
	for i := 0; i < 2; i++ { // twice: the second read must see the same table
		got := r.status(op.client, opTok)
		if got.status != http.StatusOK {
			t.Fatalf("status = %d, want 200; body %s", got.status, got.body)
		}
		opDecode(t, got.body, &body)
	}
	if body.BusID != opTestBusID || body.Version != statusTestVersion {
		t.Errorf("bus_id/version = %q/%q, want %q/%q", body.BusID, body.Version, opTestBusID, statusTestVersion)
	}
	if body.UptimeSeconds < 89 || body.UptimeSeconds > 3600 {
		t.Errorf("uptime_seconds = %v, want about 90", body.UptimeSeconds)
	}
	if body.Agents == nil || body.Agents.Enrolled != 2 || body.Agents.Sessions != 2 {
		t.Errorf("agents = %+v, want enrolled 2, sessions 2", body.Agents)
	}
	if body.OperatorSessions != 1 {
		t.Errorf("operator_sessions = %d, want 1", body.OperatorSessions)
	}
	if body.Invites == nil || body.Invites.Retained != 1 || body.Invites.ReplayDiscards != (OperatorStatusInviteDiscards{}) {
		t.Errorf("invites = %+v, want retained 1 and no discards", body.Invites)
	}
	if m := body.Messages; m == nil || m.Retained != 1 || m.RetainedBytes != int64(len(statusTestBodyMarker)) || m.HeadSeq != 7 || m.OldestSeq != 7 || m.Dropped != 0 {
		t.Errorf("messages = %+v, want retained 1, %d bytes, oldest/head 7", body.Messages, len(statusTestBodyMarker))
	}
	if r.inviteLg.writes() != inviteWrites || r.durable.writes() != durableWrites {
		t.Fatalf("reading status wrote to a durable log: invite writes %d -> %d, bus log %d -> %d",
			inviteWrites, r.inviteLg.writes(), durableWrites, r.durable.writes())
	}
}

// TestOperatorStatusUptimeClampedAndRounded: a clock behind StartedAt (a wall
// clock stepped back) reports 0, never a negative uptime the client would
// refuse; a normal uptime is rounded to the millisecond. Called in process so
// the clock fields are set and read on one goroutine.
func TestOperatorStatusUptimeClampedAndRounded(t *testing.T) {
	r := newStatusRig(t, false)
	base := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	r.srv.startedAt = base
	for _, c := range []struct {
		name string
		now  time.Time
		want float64
	}{
		{"clock behind start", base.Add(-time.Hour), 0},
		{"at start", base, 0},
		{"sub-millisecond rounded", base.Add(90*time.Second + 1234567*time.Nanosecond), 90.001},
		{"half millisecond rounds up", base.Add(1500 * time.Microsecond), 0.002},
	} {
		now := c.now
		r.srv.now = func() time.Time { return now }
		if got := r.srv.operatorStatus().UptimeSeconds; got != c.want {
			t.Errorf("%s: uptime_seconds = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestOperatorStatusLeaksNoConfiguration: on a populated server the body holds
// none of the identifying or configuration values the server knows: agent and
// operator ids, tokens, invite ids and labels, certificate fingerprints, the
// listen address, a filesystem path, or a message body.
func TestOperatorStatusLeaksNoConfiguration(t *testing.T) {
	r := newStatusRig(t, true)
	op := r.addOperator("owner")
	other := r.addOperator("other")
	agent, agentTok := r.addAgent("worker")
	opTok := r.handshake(op)
	otherTok := r.handshake(other)
	m, err := r.invites.Mint(invite.MintRequest{Label: statusTestLabel})
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if err := r.hub.Store().Append(store.Message{ID: opTestBusID + ".m-1", Seq: 1, Pos: 1, Body: []byte(statusTestBodyMarker), SentAt: time.Now()}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	got := r.status(op.client, opTok)
	if got.status != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", got.status, got.body)
	}
	hsURL, err := url.Parse(r.hs.URL)
	if err != nil {
		t.Fatalf("parsing %s: %v", r.hs.URL, err)
	}
	busFP, opFP, agentFP := testBusFP(), op.cert.Fingerprint(), agent.cert.Fingerprint()
	forbidden := map[string]string{
		"operator id":                  op.id,
		"other operator id":            other.id,
		"agent id":                     agent.id,
		"operator token":               opTok,
		"other operator token":         otherTok,
		"agent token":                  agentTok,
		"invite id":                    m.ID,
		"invite secret":                m.Secret,
		"invite label":                 statusTestLabel,
		"message body":                 statusTestBodyMarker,
		"message id":                   opTestBusID + ".m-1",
		"operator cert fingerprint":    hex.EncodeToString(opFP[:]),
		"agent cert fingerprint":       hex.EncodeToString(agentFP[:]),
		"bus cert fingerprint":         hex.EncodeToString(busFP[:]),
		"listen address":               hsURL.Host,
		"listen port":                  ":" + hsURL.Port(),
		"operator name":                "owner",
		"agent name":                   "worker",
		"filesystem path separator":    "/",
		"https scheme of the listener": "https",
	}
	for what, v := range forbidden {
		if v == "" {
			t.Fatalf("fixture %q is empty; the check would pass vacuously", what)
		}
		if strings.Contains(got.body, v) {
			t.Errorf("GET %s disclosed the %s (%q): %s", RouteOperatorStatus, what, v, got.body)
		}
	}
	// Control: the check can fail. The bus id IS in the body.
	if !strings.Contains(got.body, opTestBusID) {
		t.Fatalf("control: the body does not contain the bus id; the scan above may be reading the wrong body: %s", got.body)
	}
}

// TestOperatorStatusInviteDiscardsMappedFieldByField: each discard count lands
// in its own key. Distinct values catch two fields swapped in the copy.
func TestOperatorStatusInviteDiscardsMappedFieldByField(t *testing.T) {
	t.Parallel()
	got := inviteDiscardsView(invite.DiscardCounts{Undecodable: 1, Unattributed: 2, Refused: 3, Withdrawn: 4, Unremembered: 5})
	want := OperatorStatusInviteDiscards{Undecodable: 1, Unattributed: 2, Refused: 3, Withdrawn: 4, Unremembered: 5}
	if got != want {
		t.Fatalf("inviteDiscardsView = %+v, want %+v", got, want)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != `{"undecodable":1,"unattributed":2,"refused":3,"withdrawn":4,"unremembered":5}` {
		t.Fatalf("replay_discards JSON = %s", raw)
	}
}

// TestOperatorStatusNoOmitempty: no field of the response or its sections may
// carry omitempty or a "-" tag. An omitempty key vanishes when its value is
// empty, so TestOperatorStatusFieldSetIsExhaustive (which reads a populated
// body) would not see it, and the key set would depend on bus state.
func TestOperatorStatusNoOmitempty(t *testing.T) {
	t.Parallel()
	seen := 0
	var check func(rt reflect.Type)
	check = func(rt reflect.Type) {
		for rt.Kind() == reflect.Ptr {
			rt = rt.Elem()
		}
		if rt.Kind() != reflect.Struct {
			return
		}
		for i := 0; i < rt.NumField(); i++ {
			f := rt.Field(i)
			seen++
			tag := f.Tag.Get("json")
			if tag == "" || tag == "-" || strings.Contains(tag, "omitempty") || strings.Contains(tag, ",string") {
				t.Errorf("%s.%s has json tag %q; every status key must be a plain, always-present name", rt.Name(), f.Name, tag)
			}
			check(f.Type)
		}
	}
	check(reflect.TypeOf(OperatorStatusResponse{}))
	if seen != len(wantStatusKeys) {
		t.Fatalf("walked %d fields, want %d (one per key in wantStatusKeys)", seen, len(wantStatusKeys))
	}
}
