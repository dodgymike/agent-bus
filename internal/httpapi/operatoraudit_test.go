package httpapi

// ADMIN-7: GET /v1/operator/audit on the wire, over real mutual TLS (the opRig
// in operatorsession_invmint8_test.go), reading a REAL bus.audit written by
// internal/wal. Every test here is named TestOperatorAudit* (the task's proof
// pattern).

import (
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// auditTestBodyMarker is a message BODY written to the WAL. The audit trail
// never holds it, so the route must never return it (invariant 6).
const auditTestBodyMarker = "AUDIT-BODY-MARKER-must-never-appear"

// auditOffsetClock is time.Now plus an adjustable offset, so the torn-tail
// alarm can be driven without making real sessions look expired.
type auditOffsetClock struct {
	mu  sync.Mutex
	off time.Duration
}

func (c *auditOffsetClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return time.Now().Add(c.off)
}

func (c *auditOffsetClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.off += d
}

type auditRig struct {
	*opRig
	dir   string
	clock *auditOffsetClock
	op    *opPrincipal
	tok   string
}

// newAuditRig is newOpRig with Options.AuditDataDir set to dir and a
// controllable clock, plus one live operator session.
func newAuditRig(t *testing.T, dir string) *auditRig {
	t.Helper()
	minter, err := ids.NewAgentIDMinter(opTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	agents, err := auth.NewService(auth.Options{Minter: minter, Roster: auth.NewMemoryRoster()})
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
	clock := &auditOffsetClock{}
	srv := New(Options{
		Identity:     StaticIdentity(opTestBusID),
		Logger:       lg,
		Auth:         agents,
		Operators:    ops,
		AuditDataDir: dir,
		Now:          clock.now,
	})
	hs := httptest.NewUnstartedServer(srv)
	hs.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
	hs.StartTLS()
	t.Cleanup(hs.Close)
	r := &auditRig{opRig: &opRig{t: t, srv: srv, hs: hs, agents: agents, reg: reg, ops: ops, logBuf: logBuf}, dir: dir, clock: clock}
	r.op = r.addOperator("auditor")
	r.tok = r.handshake(r.op)
	return r
}

// auditTestRecord is the audit metadata for message n.
func auditTestRecord(n int) *wal.AuditRecord {
	return &wal.AuditRecord{
		MessageID:     fmt.Sprintf("%s.msg-%d", opTestBusID, n),
		Seq:           uint64(n),
		Sender:        opTestBusID + ".sender-1",
		Recipients:    []string{opTestBusID + ".worker-2", "bus-other.worker-9"},
		BusPath:       []string{opTestBusID},
		SentAt:        time.Date(2026, 10, 10, 12, 0, n, 0, time.UTC),
		Size:          int64(100 + n),
		ContentSHA256: strings.Repeat("cd", 32),
	}
}

// writeAuditTestTrail writes n messages through the real WAL (prepare, audit,
// commit) and returns the data directory and the size of bus.audit after each
// message (sizes[i] is the size after message i+1).
func writeAuditTestTrail(t *testing.T, n int) (string, []int64) {
	t.Helper()
	dir := t.TempDir()
	l, err := wal.Open(wal.LogOptions{Dir: dir})
	if err != nil {
		t.Fatalf("wal.Open: %v", err)
	}
	sizes := make([]int64, 0, n)
	for i := 1; i <= n; i++ {
		body := fmt.Sprintf(`{"body":%q}`, auditTestBodyMarker)
		if _, err := l.Write(wal.Entry{Kind: "message", Body: json.RawMessage(body), Audit: auditTestRecord(i)}); err != nil {
			t.Fatalf("wal Write(%d): %v", i, err)
		}
		fi, err := os.Stat(filepath.Join(dir, wal.AuditFileName))
		if err != nil {
			t.Fatal(err)
		}
		sizes = append(sizes, fi.Size())
	}
	if err := l.Close(); err != nil {
		t.Fatalf("wal Close: %v", err)
	}
	return dir, sizes
}

func (r *auditRig) get(query string) opResp {
	r.t.Helper()
	p := RouteOperatorAudit
	if query != "" {
		p += "?" + query
	}
	return r.do(r.op.client, http.MethodGet, p, r.tok, nil)
}

func (r *auditRig) page(query string) OperatorAuditResponse {
	r.t.Helper()
	got := r.get(query)
	if got.status != http.StatusOK {
		r.t.Fatalf("GET %s?%s = %d, want 200; body %s", RouteOperatorAudit, query, got.status, got.body)
	}
	if cc := got.header.Get("Cache-Control"); cc != "no-store" {
		r.t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var out OperatorAuditResponse
	opDecode(r.t, got.body, &out)
	return out
}

func auditEntries(t *testing.T, p OperatorAuditResponse) []OperatorAuditEntry {
	t.Helper()
	out := make([]OperatorAuditEntry, len(p.Entries))
	for i, raw := range p.Entries {
		opDecode(t, string(raw), &out[i])
	}
	return out
}

func auditSeqs(es []OperatorAuditEntry) []uint64 {
	s := make([]uint64, len(es))
	for i, e := range es {
		s[i] = e.Seq
	}
	return s
}

func afterQuery(cursor string, limit int) string {
	q := url.Values{}
	if cursor != "" {
		q.Set("after", cursor)
	}
	if limit > 0 {
		q.Set("limit", fmt.Sprint(limit))
	}
	return q.Encode()
}

// TestOperatorAuditRefusesAgentCredential: an ACTION route. No bearer, an agent
// token (over either certificate) and no certificate are 401; an operator
// token over another operator's certificate is 403. Every refusal is the one
// fixed body and carries no audit data.
func TestOperatorAuditRefusesAgentCredential(t *testing.T) {
	dir, _ := writeAuditTestTrail(t, 2)
	r := newAuditRig(t, dir)
	other := r.addOperator("other")
	agent, agentTok := r.addAgent("worker")

	if got := r.get(""); got.status != http.StatusOK {
		t.Fatalf("control: operator token over its own certificate = %d; body %s", got.status, got.body)
	}
	for _, c := range []struct {
		what   string
		client *http.Client
		tok    string
		status int
	}{
		{"no bearer", r.op.client, "", http.StatusUnauthorized},
		{"agent token over the agent's certificate", agent.client, agentTok, http.StatusUnauthorized},
		{"agent token over an operator's certificate", r.op.client, agentTok, http.StatusUnauthorized},
		{"operator token over another operator's certificate", other.client, r.tok, http.StatusForbidden},
		{"operator token with no client certificate", r.clientFor(nil), r.tok, http.StatusUnauthorized},
	} {
		got := r.do(c.client, http.MethodGet, RouteOperatorAudit, c.tok, nil)
		if got.status != c.status || got.body != opWantRefusalBody {
			t.Errorf("%s: %d %q, want %d %q", c.what, got.status, got.body, c.status, opWantRefusalBody)
		}
	}
	if class, ok := r.srv.operatorRoute(RouteOperatorAudit); !ok || class != operatorRouteAction {
		t.Fatalf("operator route class of %s = (%v, %v), want ACTION", RouteOperatorAudit, class, ok)
	}
	if IsUnauthenticatedRoute(RouteOperatorAudit) {
		t.Fatalf("%s is on the unauthenticated allow-list", RouteOperatorAudit)
	}
	if got := r.do(r.op.client, http.MethodPost, RouteOperatorAudit, r.tok, `{}`); got.status != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d, want 405", got.status)
	}
	r.tokens = append(r.tokens, r.tok, agentTok)
	r.assertNoTokenLogged()
}

// TestOperatorAuditRouteAbsentWithoutDataDirOrOperators: the route needs an
// operator service AND a data directory; without either it is not mounted and
// the path falls to the agent arm (401).
func TestOperatorAuditRouteAbsentWithoutDataDirOrOperators(t *testing.T) {
	base := newOpRig(t)
	for name, opts := range map[string]Options{
		"no data dir":          {Identity: StaticIdentity(opTestBusID), Auth: base.agents, Operators: base.ops},
		"no operator service":  {Identity: StaticIdentity(opTestBusID), Auth: base.agents, AuditDataDir: t.TempDir()},
		"neither (zero value)": {Identity: StaticIdentity(opTestBusID)},
	} {
		s := New(opts)
		for _, p := range s.OperatorRoutes() {
			if p == RouteOperatorAudit {
				t.Fatalf("%s: %s mounted", name, RouteOperatorAudit)
			}
		}
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, RouteOperatorAudit, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: GET %s = %d, want 401", name, RouteOperatorAudit, rec.Code)
		}
	}
}

// The exact key sets. Every key is a disclosure to any holder of an operator
// credential; changing a list here is a change the security gate reviews.
var (
	wantAuditPageKeys  = []string{"entries", "gaps", "next_cursor", "snapshot_size", "stop", "tail"}
	wantAuditEntryKeys = []string{"broadcast", "bus_path", "content_sha256", "index", "message_id", "prepare_index", "recipients", "sender", "sent_at", "seq", "size"}
	wantAuditTailKeys  = []string{"alarm", "first_seen", "frame_intact", "offset", "persisted_seconds", "reason", "skip_cursor"}
)

func jsonKeys(t *testing.T, raw []byte) []string {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("decoding %s: %v", raw, err)
	}
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestOperatorAuditFieldSetIsExhaustive pins the page, entry and tail key sets
// on the wire, and checks the Go types carry no other JSON field.
func TestOperatorAuditFieldSetIsExhaustive(t *testing.T) {
	dir, sizes := writeAuditTestTrail(t, 3)
	path := filepath.Join(dir, wal.AuditFileName)
	if err := os.Truncate(path, sizes[1]+7); err != nil {
		t.Fatal(err)
	}
	r := newAuditRig(t, dir)
	got := r.get("")
	if got.status != http.StatusOK {
		t.Fatalf("GET = %d; body %s", got.status, got.body)
	}
	if k := jsonKeys(t, []byte(got.body)); !reflect.DeepEqual(k, wantAuditPageKeys) {
		t.Fatalf("page keys = %q, want %q", k, wantAuditPageKeys)
	}
	var page map[string]json.RawMessage
	_ = json.Unmarshal([]byte(got.body), &page)
	var entries []json.RawMessage
	if err := json.Unmarshal(page["entries"], &entries); err != nil || len(entries) != 2 {
		t.Fatalf("entries = %s (err %v), want 2", page["entries"], err)
	}
	for _, e := range entries {
		if k := jsonKeys(t, e); !reflect.DeepEqual(k, wantAuditEntryKeys) {
			t.Fatalf("entry keys = %q, want %q", k, wantAuditEntryKeys)
		}
	}
	if k := jsonKeys(t, page["tail"]); !reflect.DeepEqual(k, wantAuditTailKeys) {
		t.Fatalf("tail keys = %q, want %q", k, wantAuditTailKeys)
	}

	// The Go types: a field added to a struct without updating the lists
	// above fails here even before it is populated.
	for typ, want := range map[reflect.Type][]string{
		reflect.TypeOf(OperatorAuditResponse{}): wantAuditPageKeys,
		reflect.TypeOf(OperatorAuditEntry{}):    wantAuditEntryKeys,
		reflect.TypeOf(OperatorAuditTail{}):     wantAuditTailKeys,
	} {
		var tags []string
		for i := 0; i < typ.NumField(); i++ {
			tags = append(tags, strings.Split(typ.Field(i).Tag.Get("json"), ",")[0])
		}
		sort.Strings(tags)
		if !reflect.DeepEqual(tags, want) {
			t.Fatalf("%s JSON fields = %q, want %q", typ, tags, want)
		}
	}

	// With no tail the key is still present, as null.
	if err := os.Truncate(path, sizes[1]); err != nil {
		t.Fatal(err)
	}
	got = r.get("")
	_ = json.Unmarshal([]byte(got.body), &page)
	if string(page["tail"]) != "null" {
		t.Fatalf("tail on a clean end = %s, want null", page["tail"])
	}
}

// TestOperatorAuditNoBodies: the WAL holds the message bodies; the route
// returns only the audit metadata, and the metadata is exactly what was
// written.
func TestOperatorAuditNoBodies(t *testing.T) {
	const n = 4
	dir, _ := writeAuditTestTrail(t, n)
	r := newAuditRig(t, dir)
	walBytes, err := os.ReadFile(filepath.Join(dir, wal.WALFileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(walBytes), auditTestBodyMarker) {
		t.Fatal("fixture: the WAL does not hold the body marker, so its absence below would prove nothing")
	}
	got := r.get("")
	if got.status != http.StatusOK {
		t.Fatalf("GET = %d; body %s", got.status, got.body)
	}
	if strings.Contains(got.body, auditTestBodyMarker) || strings.Contains(got.body, `"body"`) {
		t.Fatalf("the audit route returned a message body: %s", got.body)
	}
	var page OperatorAuditResponse
	opDecode(t, got.body, &page)
	es := auditEntries(t, page)
	if len(es) != n || page.Stop != OperatorAuditStopEnd || page.Tail != nil || page.Gaps != 0 {
		t.Fatalf("page = %d entries stop %q tail %v gaps %d, want %d end nil 0", len(es), page.Stop, page.Tail, page.Gaps, n)
	}
	for i, e := range es {
		w := auditTestRecord(i + 1)
		want := OperatorAuditEntry{
			MessageID: w.MessageID, Seq: w.Seq, Sender: w.Sender, Broadcast: false,
			Recipients: w.Recipients, BusPath: w.BusPath, SentAt: formatInstant(w.SentAt),
			Size: w.Size, ContentSHA256: w.ContentSHA256, Index: uint64(i + 1), PrepareIndex: e.PrepareIndex,
		}
		if !reflect.DeepEqual(e, want) {
			t.Fatalf("entry %d = %+v, want %+v", i, e, want)
		}
		if e.PrepareIndex == 0 {
			t.Fatalf("entry %d has prepare_index 0", i)
		}
	}
}

// TestOperatorAuditPagesAndResumes: limit bounds a page, next_cursor resumes
// exactly after it, and reading writes nothing in the data directory.
func TestOperatorAuditPagesAndResumes(t *testing.T) {
	const n = 5
	dir, sizes := writeAuditTestTrail(t, n)
	before := auditDirState(t, dir)
	r := newAuditRig(t, dir)

	var all []uint64
	cursor := ""
	for i := 0; i < 10; i++ {
		p := r.page(afterQuery(cursor, 2))
		all = append(all, auditSeqs(auditEntries(t, p))...)
		if p.NextCursor == "" {
			t.Fatal("next_cursor is empty")
		}
		if p.SnapshotSize != sizes[n-1] {
			t.Fatalf("snapshot_size = %d, want %d", p.SnapshotSize, sizes[n-1])
		}
		cursor = p.NextCursor
		if p.Stop == OperatorAuditStopEnd {
			break
		}
		if p.Stop != OperatorAuditStopBound {
			t.Fatalf("stop = %q mid-trail, want bound", p.Stop)
		}
	}
	if !reflect.DeepEqual(all, []uint64{1, 2, 3, 4, 5}) {
		t.Fatalf("paged seqs = %v, want 1..5 once each", all)
	}
	// At the end, the same cursor returns nothing and stays put.
	p := r.page(afterQuery(cursor, 0))
	if len(p.Entries) != 0 || p.Stop != OperatorAuditStopEnd || p.NextCursor != cursor {
		t.Fatalf("re-read at end = %d entries stop %q cursor %q, want 0 end %q", len(p.Entries), p.Stop, p.NextCursor, cursor)
	}
	if after := auditDirState(t, dir); after != before {
		t.Fatalf("the audit route changed the data directory:\nbefore %s\nafter  %s", before, after)
	}
}

// auditDirState lists every file in dir with its size and mtime.
func auditDirState(t *testing.T, dir string) string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, e := range ents {
		fi, err := e.Info()
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s:%d:%d ", e.Name(), fi.Size(), fi.ModTime().UnixNano())
	}
	return b.String()
}

// TestOperatorAuditTornTailReported: a trail ending mid-frame is stop
// torn-tail with the frame's offset, nothing past it is returned, the cursor
// re-reads the frame once it is complete, and a torn tail that stays at the
// same offset raises the alarm (and logs a WARN once).
func TestOperatorAuditTornTailReported(t *testing.T) {
	dir, sizes := writeAuditTestTrail(t, 3)
	path := filepath.Join(dir, wal.AuditFileName)
	full, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, sizes[1]+9); err != nil {
		t.Fatal(err)
	}
	r := newAuditRig(t, dir)

	p := r.page("")
	if p.Stop != OperatorAuditStopTornTail || p.Tail == nil {
		t.Fatalf("stop = %q tail %v, want torn-tail with a tail", p.Stop, p.Tail)
	}
	if got := auditSeqs(auditEntries(t, p)); !reflect.DeepEqual(got, []uint64{1, 2}) {
		t.Fatalf("delivered %v, want [1 2]", got)
	}
	if p.Tail.Offset != sizes[1] || p.Tail.Alarm || p.Tail.FrameIntact || p.Tail.SkipCursor != "" || p.Tail.Reason == "" || p.Tail.FirstSeen == "" {
		t.Fatalf("tail = %+v, want offset %d, no alarm, not intact, no skip cursor, a reason and first_seen", *p.Tail, sizes[1])
	}
	if strings.Contains(p.Tail.Reason, dir) {
		t.Fatalf("tail reason names the data directory: %q", p.Tail.Reason)
	}
	cursor := p.NextCursor

	// Still torn after less than the alarm window: no alarm.
	r.clock.advance(OperatorAuditTornTailAlarmAfter / 2)
	p = r.page(afterQuery(cursor, 0))
	if p.Stop != OperatorAuditStopTornTail || p.Tail.Alarm || len(p.Entries) != 0 {
		t.Fatalf("before the window: stop %q alarm %v entries %d", p.Stop, p.Tail.Alarm, len(p.Entries))
	}
	// Past the window at the same offset: alarm, and one WARN.
	r.clock.advance(OperatorAuditTornTailAlarmAfter)
	for i := 0; i < 2; i++ {
		p = r.page(afterQuery(cursor, 0))
		if !p.Tail.Alarm || p.Tail.PersistedSeconds < OperatorAuditTornTailAlarmAfter.Seconds() {
			t.Fatalf("after the window (poll %d): tail = %+v, want alarm", i, *p.Tail)
		}
	}
	if c := strings.Count(r.logBuf.String(), "not an append in flight"); c != 1 {
		t.Fatalf("the torn-tail alarm logged %d times, want exactly 1:\n%s", c, r.logBuf.String())
	}

	// The append completes: the frame is read whole from the cursor, and the
	// alarm state is forgotten.
	if err := os.WriteFile(path, full, 0o600); err != nil {
		t.Fatal(err)
	}
	p = r.page(afterQuery(cursor, 0))
	if p.Stop != OperatorAuditStopEnd || p.Tail != nil {
		t.Fatalf("after completion: stop %q tail %v, want end", p.Stop, p.Tail)
	}
	if got := auditSeqs(auditEntries(t, p)); !reflect.DeepEqual(got, []uint64{3}) {
		t.Fatalf("after completion delivered %v, want [3]", got)
	}
	// A new torn tail later at a different offset starts a fresh window. Its
	// mtime is set to the test clock, which runs ahead of the real one.
	if err := os.WriteFile(path, full[:sizes[0]+5], 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, r.clock.now(), r.clock.now()); err != nil {
		t.Fatal(err)
	}
	p = r.page("")
	if p.Stop != OperatorAuditStopTornTail || p.Tail.Alarm || p.Tail.PersistedSeconds > 1 {
		t.Fatalf("new torn tail: %+v, want a fresh window with no alarm", *p.Tail)
	}
}

// TestOperatorAuditReplacedFileRestarts: a cursor from a trail that has since
// been replaced (new inode) or truncated below the cursor is 409
// audit_stream_replaced; a restart with no cursor reads the new trail.
func TestOperatorAuditReplacedFileRestarts(t *testing.T) {
	dir, sizes := writeAuditTestTrail(t, 3)
	path := filepath.Join(dir, wal.AuditFileName)
	r := newAuditRig(t, dir)
	p := r.page("")
	cursor := p.NextCursor

	wantReplaced := func(what string) {
		t.Helper()
		got := r.get(afterQuery(cursor, 0))
		if got.status != http.StatusConflict {
			t.Fatalf("%s: status %d body %s, want 409", what, got.status, got.body)
		}
		var e ErrorResponse
		opDecode(t, got.body, &e)
		if e.Code != CodeAuditStreamReplaced {
			t.Fatalf("%s: code %q, want %q", what, e.Code, CodeAuditStreamReplaced)
		}
	}

	// Replaced: same bytes, new inode.
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	tmp := path + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
	wantReplaced("a replaced trail")

	// Restart from no cursor: the whole trail, de-duplicated by the caller.
	p = r.page("")
	if got := auditSeqs(auditEntries(t, p)); !reflect.DeepEqual(got, []uint64{1, 2, 3}) {
		t.Fatalf("restart delivered %v, want [1 2 3]", got)
	}
	cursor = p.NextCursor

	// Truncated in place below the cursor (same inode): also replaced.
	if err := os.Truncate(path, sizes[0]); err != nil {
		t.Fatal(err)
	}
	wantReplaced("a trail truncated below the cursor")
}

// TestOperatorAuditDamagedSkipCursor: a complete frame that fails its MAC is
// stop damaged, nothing at or past it is returned, it has NO skip_cursor (its
// length is not vouched for), and it is logged once across polls. A frame that
// verifies but is out of index order is damaged AND intact, so it carries a
// skip_cursor, which resumes after it only when the operator passes it.
func TestOperatorAuditDamagedSkipCursor(t *testing.T) {
	t.Run("MAC mismatch: no skip cursor", func(t *testing.T) {
		dir, sizes := writeAuditTestTrail(t, 3)
		path := filepath.Join(dir, wal.AuditFileName)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		b[sizes[0]+(sizes[1]-sizes[0])/2] ^= 0xff // inside record 2's payload
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		r := newAuditRig(t, dir)
		for i := 0; i < 2; i++ {
			p := r.page("")
			if p.Stop != OperatorAuditStopDamaged || p.Tail == nil || p.Tail.Offset != sizes[0] {
				t.Fatalf("stop %q tail %v, want damaged at %d", p.Stop, p.Tail, sizes[0])
			}
			if got := auditSeqs(auditEntries(t, p)); !reflect.DeepEqual(got, []uint64{1}) {
				t.Fatalf("delivered %v, want [1]", got)
			}
			if p.Tail.FrameIntact || p.Tail.SkipCursor != "" || p.Tail.Alarm || p.Tail.FirstSeen != "" {
				t.Fatalf("tail = %+v, want not intact, no skip_cursor, no alarm, no first_seen", *p.Tail)
			}
		}
		if c := strings.Count(r.logBuf.String(), "stopped at a damaged record"); c != 1 {
			t.Fatalf("damage logged %d times, want 1", c)
		}
	})
	t.Run("out-of-order verified frame: skip cursor", func(t *testing.T) {
		dir, sizes := writeAuditTestTrail(t, 3)
		path := filepath.Join(dir, wal.AuditFileName)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		// A verbatim copy of record 2's frame after record 3: it verifies,
		// but its index does not follow.
		dup := append([]byte(nil), b[sizes[0]:sizes[1]]...)
		if err := os.WriteFile(path, append(b, dup...), 0o600); err != nil {
			t.Fatal(err)
		}
		r := newAuditRig(t, dir)
		p := r.page("")
		if p.Stop != OperatorAuditStopDamaged || p.Tail == nil || p.Tail.Offset != sizes[2] {
			t.Fatalf("stop %q tail %v, want damaged at %d", p.Stop, p.Tail, sizes[2])
		}
		if got := auditSeqs(auditEntries(t, p)); !reflect.DeepEqual(got, []uint64{1, 2, 3}) {
			t.Fatalf("delivered %v, want [1 2 3]", got)
		}
		if !p.Tail.FrameIntact || p.Tail.SkipCursor == "" {
			t.Fatalf("tail = %+v, want frame_intact with a skip_cursor", *p.Tail)
		}
		// next_cursor stays before the damage; only skip_cursor passes it.
		again := r.page(afterQuery(p.NextCursor, 0))
		if again.Stop != OperatorAuditStopDamaged || len(again.Entries) != 0 {
			t.Fatalf("next_cursor re-read: stop %q entries %d, want damaged and none", again.Stop, len(again.Entries))
		}
		q := r.page(afterQuery(p.Tail.SkipCursor, 0))
		if len(q.Entries) != 0 || q.Stop != OperatorAuditStopEnd || q.SnapshotSize != int64(len(b)+len(dup)) {
			t.Fatalf("after skip: %d entries stop %q, want none and end", len(q.Entries), q.Stop)
		}
	})
}

// TestOperatorAuditBadQueryRefused: anything but limit and after, each once and
// well-formed, is 400 with a fixed body that does not echo the request.
func TestOperatorAuditBadQueryRefused(t *testing.T) {
	dir, _ := writeAuditTestTrail(t, 1)
	r := newAuditRig(t, dir)
	good := r.page("").NextCursor
	for _, q := range []string{
		"verbose=1",
		"limit=0", "limit=1001", "limit=-1", "limit=01", "limit=abc", "limit=", "limit=1&limit=2",
		"after=", "after=x", "after=a2.0.0.0.0", "after=a1.1.0.0.0", "after=a1.0.5.0.0",
		"after=a1.01.0.0.0", "after=a1.+5.0.0.0", "after=a1.40.0.0", "after=a1.40.0.0.0.0",
		"after=a1.99999999999999999999.0.0.0",
		"after=" + good + "&after=" + good,
		"after=%zz",
		"limit=1&" + strings.Repeat("x", 300),
	} {
		got := r.get(q)
		if got.status != http.StatusBadRequest || got.body != `{"error":"`+operatorAuditBadQuery+`"}`+"\n" {
			t.Errorf("query %q: %d %s, want 400 with the fixed body", q, got.status, got.body)
		}
	}
}

// TestOperatorAuditConcurrencyBounded: with every read slot taken a request is
// 503 with Retry-After and reads nothing.
func TestOperatorAuditConcurrencyBounded(t *testing.T) {
	dir, _ := writeAuditTestTrail(t, 1)
	r := newAuditRig(t, dir)
	for i := 0; i < cap(r.srv.auditSlots); i++ {
		r.srv.auditSlots <- struct{}{}
	}
	got := r.get("")
	if got.status != http.StatusServiceUnavailable || got.header.Get("Retry-After") == "" {
		t.Fatalf("with every slot taken: %d (Retry-After %q), want 503 with Retry-After", got.status, got.header.Get("Retry-After"))
	}
	for i := 0; i < cap(r.srv.auditSlots); i++ {
		<-r.srv.auditSlots
	}
	if got := r.get(""); got.status != http.StatusOK {
		t.Fatalf("after release: %d", got.status)
	}
}

// TestOperatorAuditPageBytesBounded: records large enough that a full page
// would pass operatorAuditMaxEntryBytes are split across pages, and every page
// fits the client's 1 MiB response limit.
func TestOperatorAuditPageBytesBounded(t *testing.T) {
	dir := t.TempDir()
	l, err := wal.Open(wal.LogOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	const n = 12
	for i := 1; i <= n; i++ {
		a := auditTestRecord(i)
		a.Recipients = nil
		for j := 0; j < 240; j++ {
			a.Recipients = append(a.Recipients, fmt.Sprintf("%s.r%03d-%s", opTestBusID, j, strings.Repeat("x", 480)))
		}
		if _, err := l.Write(wal.Entry{Kind: "message", Body: json.RawMessage(`{}`), Audit: a}); err != nil {
			t.Fatalf("Write(%d): %v", i, err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	r := newAuditRig(t, dir)
	var seqs []uint64
	cursor := ""
	pages := 0
	for pages < 20 {
		got := r.get(afterQuery(cursor, OperatorAuditMaxLimit))
		if got.status != http.StatusOK {
			t.Fatalf("GET = %d", got.status)
		}
		if len(got.body) > 1<<20 {
			t.Fatalf("a page is %d bytes, over the client's 1 MiB limit", len(got.body))
		}
		var p OperatorAuditResponse
		opDecode(t, got.body, &p)
		pages++
		seqs = append(seqs, auditSeqs(auditEntries(t, p))...)
		cursor = p.NextCursor
		if p.Stop == OperatorAuditStopEnd {
			break
		}
	}
	if len(seqs) != n || pages < 2 {
		t.Fatalf("read %d records in %d pages, want %d records over at least 2 pages", len(seqs), pages, n)
	}
}

// TestOperatorAuditEntryByteCapSplitsPage: a record whose JSON encoding alone
// approaches operatorAuditMaxEntryBytes is delivered as the only entry on its
// page (the first entry is always returned, even alone); a second such record
// goes to the next page rather than pushing the response past the client's
// 1 MiB limit. TestOperatorAuditPageBytesBounded above does not exercise this
// bound by itself: its records are split by StreamAudit's 1 MiB RAW frame
// budget before the encoded-entry cap ever has to act. Here each record's raw
// bytes stay under 130 KiB -- far under the 1 MiB frame budget even for two of
// them -- so only operatorAuditMaxEntryBytes can be the thing that splits them.
func TestOperatorAuditEntryByteCapSplitsPage(t *testing.T) {
	dir := t.TempDir()
	l, err := wal.Open(wal.LogOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	// Every variable-length field is NUL bytes, which encoding/json escapes 6x
	// (each byte becomes \u0000), so each record encodes to roughly
	// 445 KB on the wire (measured) from about 74 KB of raw field bytes --
	// comfortably under the audit writer's 128 KiB per-record budget
	// (internal/wal/audit.go maxAuditFieldBytes). Two such records sum to about
	// 889 KB, under StreamAudit's 1 MiB RAW frame budget (so both are read off
	// disk in one request) but over operatorAuditMaxEntryBytes (768 KiB), which
	// is what must split them across pages.
	nul := strings.Repeat("\x00", 500)
	recips := make([]string, 145)
	for i := range recips {
		recips[i] = nul
	}
	for n := 1; n <= 2; n++ {
		a := &wal.AuditRecord{
			MessageID:     nul,
			Seq:           uint64(n),
			Sender:        nul,
			Recipients:    recips,
			BusPath:       []string{nul},
			SentAt:        time.Date(2026, 10, 10, 12, 0, n, 0, time.UTC),
			Size:          100,
			ContentSHA256: strings.Repeat("ab", 32),
		}
		if _, err := l.Write(wal.Entry{Kind: "message", Body: json.RawMessage(`{}`), Audit: a}); err != nil {
			t.Fatalf("Write(%d): %v", n, err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	r := newAuditRig(t, dir)

	got := r.get(afterQuery("", OperatorAuditMaxLimit))
	if got.status != http.StatusOK {
		t.Fatalf("GET page 1 = %d; body length %d", got.status, len(got.body))
	}
	if len(got.body) > 1<<20 {
		t.Fatalf("page 1 is %d bytes, over the client's 1 MiB limit", len(got.body))
	}
	var p1 OperatorAuditResponse
	opDecode(t, got.body, &p1)
	if seqs := auditSeqs(auditEntries(t, p1)); !reflect.DeepEqual(seqs, []uint64{1}) || p1.Stop != OperatorAuditStopBound {
		t.Fatalf("page 1 = seqs %v stop %q, want [1] bound", seqs, p1.Stop)
	}

	got = r.get(afterQuery(p1.NextCursor, OperatorAuditMaxLimit))
	if got.status != http.StatusOK {
		t.Fatalf("GET page 2 = %d; body length %d", got.status, len(got.body))
	}
	if len(got.body) > 1<<20 {
		t.Fatalf("page 2 is %d bytes, over the client's 1 MiB limit", len(got.body))
	}
	var p2 OperatorAuditResponse
	opDecode(t, got.body, &p2)
	if seqs := auditSeqs(auditEntries(t, p2)); !reflect.DeepEqual(seqs, []uint64{2}) || p2.Stop != OperatorAuditStopEnd {
		t.Fatalf("page 2 = seqs %v stop %q, want [2] end", seqs, p2.Stop)
	}
}

// TestOperatorAuditGapsReportedAcrossPages: a hole in the trail's index
// sequence (recovery having discarded a record in place, invariant 1: the
// sequence advances past the hole rather than rewinding or closing it) is
// counted in Gaps, including the hole between a cursor's AfterIndex and the
// first entry the next page delivers -- the case the route's own comment
// calls out and which no other test here drives.
func TestOperatorAuditGapsReportedAcrossPages(t *testing.T) {
	const n = 4
	dir, sizes := writeAuditTestTrail(t, n)
	path := filepath.Join(dir, wal.AuditFileName)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Remove record 2's frame outright (bytes [sizes[0], sizes[1])). Records 1,
	// 3 and 4 keep their own index and MAC, which are per-frame and not
	// chained, so they still verify; only record 2's index is now missing from
	// the sequence.
	spliced := append(append([]byte(nil), b[:sizes[0]]...), b[sizes[1]:]...)
	if err := os.WriteFile(path, spliced, 0o600); err != nil {
		t.Fatal(err)
	}
	r := newAuditRig(t, dir)

	// One page, no cursor: the hole is inside the page's own run of entries.
	p := r.page(afterQuery("", 10))
	if seqs := auditSeqs(auditEntries(t, p)); !reflect.DeepEqual(seqs, []uint64{1, 3, 4}) {
		t.Fatalf("seqs = %v, want [1 3 4] (seq 2 discarded)", seqs)
	}
	if p.Gaps != 1 || p.Stop != OperatorAuditStopEnd {
		t.Fatalf("gaps = %d stop %q, want 1 gap and stop end", p.Gaps, p.Stop)
	}

	// Paged one at a time: the hole is between the cursor (after index 1) and
	// the first entry of the next page (index 3).
	p1 := r.page(afterQuery("", 1))
	if seqs := auditSeqs(auditEntries(t, p1)); !reflect.DeepEqual(seqs, []uint64{1}) || p1.Gaps != 0 {
		t.Fatalf("page 1 = seqs %v gaps %d, want [1] with no gap yet", seqs, p1.Gaps)
	}
	p2 := r.page(afterQuery(p1.NextCursor, 1))
	if seqs := auditSeqs(auditEntries(t, p2)); !reflect.DeepEqual(seqs, []uint64{3}) || p2.Gaps != 1 {
		t.Fatalf("page 2 = seqs %v gaps %d, want [3] with the gap counted on this page", seqs, p2.Gaps)
	}
}

// TestOperatorAuditHEADMirrorsGET: requireGET serves HEAD as a GET without a
// body (RFC 9110, CORE-7, CONTRACTS-HTTP.md AllowGET) on every GET-only route,
// including this one: 200, the same headers as GET, an empty body, and no
// audit record leaked onto a HEAD response.
func TestOperatorAuditHEADMirrorsGET(t *testing.T) {
	dir, _ := writeAuditTestTrail(t, 2)
	r := newAuditRig(t, dir)
	got := r.do(r.op.client, http.MethodHead, RouteOperatorAudit, r.tok, nil)
	if got.status != http.StatusOK {
		t.Fatalf("HEAD = %d, want 200 (HEAD mirrors GET)", got.status)
	}
	if got.body != "" {
		t.Fatalf("HEAD returned a body: %q", got.body)
	}
	if cc := got.header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("HEAD Cache-Control = %q, want no-store", cc)
	}
	// POST still 405 with the same Allow header HEAD confirms is accepted.
	post := r.do(r.op.client, http.MethodPost, RouteOperatorAudit, r.tok, `{}`)
	if post.status != http.StatusMethodNotAllowed || post.header.Get("Allow") != AllowGET {
		t.Fatalf("POST = %d Allow %q, want 405 with Allow %q", post.status, post.header.Get("Allow"), AllowGET)
	}
}

// TestOperatorAuditConcurrentWithWriter: the route's own doc comment claims
// StreamAudit takes no lock, writes nothing and never waits on the bus's
// writer, so a read cannot delay a send and a read mid-append sees a torn
// tail rather than racing the writer. This drives that under -race with a
// real concurrent wal.Log.Write: every record is eventually delivered exactly
// once, and a torn tail (an append caught in flight) is tolerated and
// resolves on a later poll rather than being treated as damage.
func TestOperatorAuditConcurrentWithWriter(t *testing.T) {
	dir := t.TempDir()
	l, err := wal.Open(wal.LogOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	const n = 60
	writeDone := make(chan error, 1)
	go func() {
		for i := 1; i <= n; i++ {
			if _, err := l.Write(wal.Entry{Kind: "message", Body: json.RawMessage(`{}`), Audit: auditTestRecord(i)}); err != nil {
				writeDone <- err
				return
			}
		}
		writeDone <- l.Close()
	}()

	r := newAuditRig(t, dir)
	seen := map[uint64]bool{}
	cursor := ""
	deadline := time.Now().Add(10 * time.Second)
	for len(seen) < n {
		if time.Now().After(deadline) {
			t.Fatalf("saw %d/%d records before the deadline", len(seen), n)
		}
		got := r.get(afterQuery(cursor, 8))
		if got.status != http.StatusOK {
			t.Fatalf("GET = %d; body %s", got.status, got.body)
		}
		var p OperatorAuditResponse
		opDecode(t, got.body, &p)
		if p.Stop == OperatorAuditStopDamaged {
			t.Fatalf("a concurrent append read as damage, not a torn tail: tail %+v", p.Tail)
		}
		for _, seq := range auditSeqs(auditEntries(t, p)) {
			if seen[seq] {
				t.Fatalf("seq %d delivered twice", seq)
			}
			seen[seq] = true
		}
		cursor = p.NextCursor
		if p.Stop == OperatorAuditStopTornTail && len(p.Entries) == 0 {
			time.Sleep(time.Millisecond)
		}
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("writer: %v", err)
	}
}

// TestOperatorAuditUnreadableTrailIs500: a data directory with no trail is a
// 500 whose body names no path; the cause is logged.
func TestOperatorAuditUnreadableTrailIs500(t *testing.T) {
	dir := t.TempDir()
	r := newAuditRig(t, dir)
	got := r.get("")
	if got.status != http.StatusInternalServerError || strings.Contains(got.body, dir) {
		t.Fatalf("no trail: %d %s, want 500 naming no path", got.status, got.body)
	}
	if !strings.Contains(r.logBuf.String(), "operator audit read failed") {
		t.Fatal("the failure was not logged")
	}
}
