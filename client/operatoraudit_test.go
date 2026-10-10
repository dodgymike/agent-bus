package client

// ADMIN-7: (*Operator).Audit and AuditFollower against a pinned-TLS stub bus
// that runs the real operator session handshake (operator_test.go's
// operatorStubBus) and answers the audit route from a per-test handler. Every
// test here is named TestOperatorAudit* (the task's proof pattern).

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type auditStub struct {
	bus *operatorStubBus

	mu       sync.Mutex
	handler  func(w http.ResponseWriter, r *http.Request)
	requests []string
}

func newAuditStub(t *testing.T) (*auditStub, *Operator) {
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
	s := &auditStub{bus: b}

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/operator/session/begin", b.handleBegin)
	mux.HandleFunc("/v1/operator/session/complete", b.handleComplete)
	mux.HandleFunc(routeOperatorAudit, func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		authed := b.active[tok] && b.certOK(r)
		b.mu.Unlock()
		s.mu.Lock()
		s.requests = append(s.requests, r.Method+" "+r.URL.RequestURI())
		h := s.handler
		s.mu.Unlock()
		if !authed {
			stubWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "operator credential refused"})
			return
		}
		h(w, r)
	})
	srv := httptest.NewUnstartedServer(mux)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	b.srv = srv
	return s, newTestOperator(t, b, dir)
}

func (s *auditStub) serveRaw(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func (s *auditStub) reqs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

// auditEntryJSON is a well-formed entry. Its keys are the server's
// (internal/httpapi TestOperatorAuditFieldSetIsExhaustive).
func auditEntryJSON(n int) string {
	return fmt.Sprintf(`{"message_id":"bus-a.msg-%d","seq":%d,"sender":"bus-a.s-1","broadcast":false,`+
		`"recipients":["bus-a.w-2"],"bus_path":["bus-a"],"sent_at":"2026-10-10T12:00:0%dZ","size":%d,`+
		`"content_sha256":"%s","index":%d,"prepare_index":%d}`, n, n, n%10, 100+n, strings.Repeat("ab", 32), n, 2*n-1)
}

func auditPageJSON(stop, cursor, tail string, entries ...int) string {
	es := make([]string, len(entries))
	for i, n := range entries {
		es[i] = auditEntryJSON(n)
	}
	return fmt.Sprintf(`{"entries":[%s],"stop":%q,"next_cursor":%q,"gaps":0,"snapshot_size":500,"tail":%s}`,
		strings.Join(es, ","), stop, cursor, tail)
}

const auditTornTailJSON = `{"offset":440,"reason":"truncated payload: have 3 of 200 bytes","frame_intact":false,"skip_cursor":"","first_seen":"2026-10-10T12:00:00Z","persisted_seconds":7.5,"alarm":true}`

// TestOperatorAuditClientDecodesPage: the query carries after and limit, and
// every field decodes, including a torn-tail alarm.
func TestOperatorAuditClientDecodesPage(t *testing.T) {
	s, op := newAuditStub(t)
	s.serveRaw(http.StatusOK, auditPageJSON(AuditStopTornTail, "a1.440.2.5.6", auditTornTailJSON, 1, 2))
	p, err := op.Audit(context.Background(), AuditOptions{After: "a1.40.0.5.6", Limit: 2})
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if len(p.Entries) != 2 || p.Entries[1].Seq != 2 || p.Entries[1].PrepareIndex != 3 || p.Entries[0].Recipients[0] != "bus-a.w-2" {
		t.Fatalf("entries = %+v", p.Entries)
	}
	if p.Stop != AuditStopTornTail || p.NextCursor != "a1.440.2.5.6" || p.Tail == nil || !p.Tail.Alarm || p.Tail.Offset != 440 || p.Tail.FirstSeen.IsZero() {
		t.Fatalf("page = %+v tail %+v", p, p.Tail)
	}
	if r := s.reqs(); len(r) != 1 || r[0] != "GET "+routeOperatorAudit+"?after=a1.40.0.5.6&limit=2" {
		t.Fatalf("requests = %q", r)
	}
}

// TestOperatorAuditClientRefusesMalformedBodies: strict decoding at every
// level. Each case is KindServer.
func TestOperatorAuditClientRefusesMalformedBodies(t *testing.T) {
	good := auditEntryJSON(1)
	page := func(entry string) string {
		return `{"entries":[` + entry + `],"stop":"end","next_cursor":"c1","gaps":0,"snapshot_size":1,"tail":null}`
	}
	cases := map[string]string{
		"not JSON":              `nope`,
		"unknown page key":      strings.Replace(page(good), `"gaps":0`, `"gaps":0,"extra":1`, 1),
		"missing page key":      strings.Replace(page(good), `"gaps":0,`, ``, 1),
		"null entries":          strings.Replace(page(good), `"entries":[`+good+`]`, `"entries":null`, 1),
		"unknown stop":          strings.Replace(page(good), `"stop":"end"`, `"stop":"done"`, 1),
		"empty cursor":          strings.Replace(page(good), `"next_cursor":"c1"`, `"next_cursor":""`, 1),
		"cursor with a space":   strings.Replace(page(good), `"next_cursor":"c1"`, `"next_cursor":"c 1"`, 1),
		"negative gaps":         strings.Replace(page(good), `"gaps":0`, `"gaps":-1`, 1),
		"a body field":          page(strings.Replace(good, `"size":101`, `"size":101,"body":"hello"`, 1)),
		"missing entry key":     page(strings.Replace(good, `"seq":1,`, ``, 1)),
		"null entry field":      page(strings.Replace(good, `"sender":"bus-a.s-1"`, `"sender":null`, 1)),
		"zero seq":              page(strings.Replace(good, `"seq":1`, `"seq":0`, 1)),
		"broadcast + recipient": page(strings.Replace(good, `"broadcast":false`, `"broadcast":true`, 1)),
		"no recipients":         page(strings.Replace(good, `["bus-a.w-2"]`, `[]`, 1)),
		"empty bus path":        page(strings.Replace(good, `"bus_path":["bus-a"]`, `"bus_path":[]`, 1)),
		"uppercase hash":        page(strings.Replace(good, strings.Repeat("ab", 32), strings.Repeat("AB", 32), 1)),
		"bad sent_at":           page(strings.Replace(good, `2026-10-10T12:00:01Z`, `yesterday`, 1)),
		"index order":           `{"entries":[` + auditEntryJSON(2) + `,` + auditEntryJSON(1) + `],"stop":"end","next_cursor":"c1","gaps":0,"snapshot_size":1,"tail":null}`,
		"tail on end":           auditPageJSON(AuditStopEnd, "c1", auditTornTailJSON),
		"no tail on torn-tail":  auditPageJSON(AuditStopTornTail, "c1", "null"),
		"skip cursor on torn":   auditPageJSON(AuditStopTornTail, "c1", strings.Replace(auditTornTailJSON, `"skip_cursor":""`, `"skip_cursor":"c2"`, 1)),
		"alarm on damage":       auditPageJSON(AuditStopDamaged, "c1", auditTornTailJSON),
		"unknown tail key":      auditPageJSON(AuditStopTornTail, "c1", strings.Replace(auditTornTailJSON, `"alarm":true`, `"alarm":true,"path":"/x"`, 1)),
		"negative persisted":    auditPageJSON(AuditStopTornTail, "c1", strings.Replace(auditTornTailJSON, `7.5`, `-1`, 1)),
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			s, op := newAuditStub(t)
			s.serveRaw(http.StatusOK, body)
			if _, err := op.Audit(context.Background(), AuditOptions{}); KindOf(err) != KindServer {
				t.Fatalf("err = %v (kind %q), want KindServer", err, KindOf(err))
			}
		})
	}
	t.Run("more entries than the limit", func(t *testing.T) {
		s, op := newAuditStub(t)
		s.serveRaw(http.StatusOK, auditPageJSON(AuditStopBound, "c1", "null", 1, 2))
		if _, err := op.Audit(context.Background(), AuditOptions{Limit: 1}); KindOf(err) != KindServer {
			t.Fatalf("err = %v, want KindServer", err)
		}
	})
}

// TestOperatorAuditClientUsageErrors: a bad limit or cursor is refused before
// any request.
func TestOperatorAuditClientUsageErrors(t *testing.T) {
	s, op := newAuditStub(t)
	s.serveRaw(http.StatusOK, auditPageJSON(AuditStopEnd, "c1", "null"))
	for _, o := range []AuditOptions{{Limit: -1}, {Limit: AuditMaxLimit + 1}, {After: "a b"}, {After: "a1&limit=5"}, {After: strings.Repeat("a", 129)}} {
		if _, err := op.Audit(context.Background(), o); KindOf(err) != KindUsage {
			t.Fatalf("%+v: err = %v, want KindUsage", o, err)
		}
	}
	if r := s.reqs(); len(r) != 0 {
		t.Fatalf("requests = %q, want none", r)
	}
}

// TestOperatorAuditClient404IsVersionSkew: a bus without the route.
func TestOperatorAuditClient404IsVersionSkew(t *testing.T) {
	s, op := newAuditStub(t)
	s.serveRaw(http.StatusNotFound, `{"error":"not found"}`)
	_, err := op.Audit(context.Background(), AuditOptions{})
	if KindOf(err) != KindVersionSkew || !strings.Contains(err.Error(), "operator audit route") {
		t.Fatalf("err = %v (kind %q), want KindVersionSkew naming the audit route", err, KindOf(err))
	}
}

// TestOperatorAuditClientReplacedCarriesCode: 409 audit_stream_replaced is an
// *Error with that Code and a restart remedy.
func TestOperatorAuditClientReplacedCarriesCode(t *testing.T) {
	s, op := newAuditStub(t)
	s.serveRaw(http.StatusConflict, `{"error":"replaced","code":"audit_stream_replaced"}`)
	_, err := op.Audit(context.Background(), AuditOptions{After: "c1"})
	var e *Error
	if !errors.As(err, &e) || e.Code != ErrorCodeAuditStreamReplaced || e.Status != http.StatusConflict || !strings.Contains(e.Remedy, "restart") {
		t.Fatalf("err = %#v, want a 409 *Error with code %s and a restart remedy", err, ErrorCodeAuditStreamReplaced)
	}
}

// TestOperatorAuditFollowerRestartsAndDedups: on a replaced trail the follower
// restarts from the beginning within one Next and drops entries it already
// delivered; it never follows a skip cursor by itself.
func TestOperatorAuditFollowerRestartsAndDedups(t *testing.T) {
	s, op := newAuditStub(t)
	s.mu.Lock()
	s.handler = func(w http.ResponseWriter, r *http.Request) {
		after := r.URL.Query().Get("after")
		switch after {
		case "":
			if strings.Contains(strings.Join(s.requests, " "), "after=c1") {
				_, _ = io.WriteString(w, auditPageJSON(AuditStopEnd, "n3", "null", 1, 2, 3))
				return
			}
			_, _ = io.WriteString(w, auditPageJSON(AuditStopBound, "c1", "null", 1, 2))
		case "c1":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"replaced","code":"audit_stream_replaced"}`)
		default:
			t.Errorf("unexpected cursor %q", after)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}
	s.mu.Unlock()

	f := op.NewAuditFollower("", 0)
	p, err := f.Next(context.Background())
	if err != nil || len(p.Entries) != 2 || p.Restarted || f.Cursor() != "c1" {
		t.Fatalf("first Next = %+v err %v cursor %q", p, err, f.Cursor())
	}
	p, err = f.Next(context.Background())
	if err != nil {
		t.Fatalf("second Next: %v", err)
	}
	if !p.Restarted || p.Duplicates != 2 || len(p.Entries) != 1 || p.Entries[0].Seq != 3 || f.Cursor() != "n3" {
		t.Fatalf("second Next = restarted %v dups %d entries %+v cursor %q, want a restart delivering only seq 3", p.Restarted, p.Duplicates, p.Entries, f.Cursor())
	}
}

// TestOperatorAuditFollowerSeenIsBounded: the de-duplication memory holds at
// most MaxAuditFollowerSeen ids, evicting the oldest.
func TestOperatorAuditFollowerSeenIsBounded(t *testing.T) {
	f := (&Operator{}).NewAuditFollower("", 0)
	for i := 0; i < MaxAuditFollowerSeen+10; i++ {
		f.remember(fmt.Sprint("m", i))
	}
	if len(f.seen) != MaxAuditFollowerSeen || len(f.order) != MaxAuditFollowerSeen {
		t.Fatalf("seen %d order %d, want %d", len(f.seen), len(f.order), MaxAuditFollowerSeen)
	}
	if _, ok := f.seen["m0"]; ok {
		t.Fatal("the oldest id was not evicted")
	}
	if _, ok := f.seen[fmt.Sprint("m", MaxAuditFollowerSeen+9)]; !ok {
		t.Fatal("the newest id is missing")
	}
}

// TestOperatorAuditFollowerDedupsTrailLargerThanSeenCap: through the real
// Next, a restart over a trail holding MORE than MaxAuditFollowerSeen records
// suppresses every id among the last MaxAuditFollowerSeen delivered and
// re-delivers only the older ones. Before the catch-up fix, re-reading the
// oldest (forgotten) id evicted the next one still to come, and no duplicate
// at all was suppressed.
func TestOperatorAuditFollowerDedupsTrailLargerThanSeenCap(t *testing.T) {
	const n = MaxAuditFollowerSeen + 1
	const per = AuditMaxLimit
	s, op := newAuditStub(t)
	replaced := false
	served := func(w http.ResponseWriter, from int) {
		to := from + per
		if to > n {
			to = n
		}
		es := make([]string, 0, to-from)
		for i := from; i < to; i++ {
			es = append(es, auditEntryJSON(i+1))
		}
		stop := AuditStopBound
		if to == n {
			stop = AuditStopEnd
		}
		next := fmt.Sprintf("p%d", to)
		if replaced {
			next = fmt.Sprintf("q%d", to)
		}
		_, _ = fmt.Fprintf(w, `{"entries":[%s],"stop":%q,"next_cursor":%q,"gaps":0,"snapshot_size":1,"tail":null}`,
			strings.Join(es, ","), stop, next)
	}
	s.mu.Lock()
	s.handler = func(w http.ResponseWriter, r *http.Request) {
		after := r.URL.Query().Get("after")
		switch {
		case after == "":
			served(w, 0)
		case after == fmt.Sprintf("p%d", n):
			replaced = true
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"replaced","code":"audit_stream_replaced"}`)
		default:
			var k int
			_, _ = fmt.Sscanf(after[1:], "%d", &k)
			served(w, k)
		}
	}
	s.mu.Unlock()

	f := op.NewAuditFollower("", 0)
	first := 0
	for {
		p, err := f.Next(context.Background())
		if err != nil {
			t.Fatalf("first pass: %v", err)
		}
		first += len(p.Entries)
		if p.Stop == AuditStopEnd {
			break
		}
	}
	if first != n {
		t.Fatalf("first pass delivered %d, want %d", first, n)
	}
	delivered, dups := 0, 0
	for i := 0; ; i++ {
		p, err := f.Next(context.Background())
		if err != nil {
			t.Fatalf("restart pass: %v", err)
		}
		if i == 0 && !p.Restarted {
			t.Fatal("the first page after the replacement is not marked Restarted")
		}
		delivered += len(p.Entries)
		dups += p.Duplicates
		if p.Stop == AuditStopEnd {
			break
		}
	}
	if dups != MaxAuditFollowerSeen || delivered != 1 {
		t.Fatalf("restart over %d records: %d suppressed, %d re-delivered; want %d suppressed and only the oldest re-delivered",
			n, dups, delivered, MaxAuditFollowerSeen)
	}
}

// TestOperatorAuditFollowerSecondRestartDuringCatchUp: trail [1,2] (end),
// replaced by [1,2,3] read as a bound page, then replaced again by
// [1,2,3,4]: seq 3 is delivered once, not twice.
func TestOperatorAuditFollowerSecondRestartDuringCatchUp(t *testing.T) {
	s, op := newAuditStub(t)
	calls := 0
	replaced := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = io.WriteString(w, `{"error":"replaced","code":"audit_stream_replaced"}`)
	}
	s.mu.Lock()
	s.handler = func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			_, _ = io.WriteString(w, auditPageJSON(AuditStopEnd, "c1", "null", 1, 2))
		case 2:
			replaced(w)
		case 3:
			_, _ = io.WriteString(w, auditPageJSON(AuditStopBound, "c2", "null", 1, 2, 3))
		case 4:
			replaced(w)
		default:
			_, _ = io.WriteString(w, auditPageJSON(AuditStopEnd, "c3", "null", 1, 2, 3, 4))
		}
	}
	s.mu.Unlock()
	f := op.NewAuditFollower("", 0)
	count := map[uint64]int{}
	for i := 0; i < 3; i++ {
		p, err := f.Next(context.Background())
		if err != nil {
			t.Fatalf("Next %d: %v", i, err)
		}
		for _, e := range p.Entries {
			count[e.Seq]++
		}
	}
	for seq := uint64(1); seq <= 4; seq++ {
		if count[seq] != 1 {
			t.Fatalf("seq %d delivered %d times, want once (all: %v)", seq, count[seq], count)
		}
	}
}

// TestOperatorAuditFollowerCatchUpEndsAtEnd: through Next, a restart puts the
// follower in catch-up until a non-bound page, then the ids delivered during
// catch-up are remembered.
func TestOperatorAuditFollowerCatchUpEndsAtEnd(t *testing.T) {
	s, op := newAuditStub(t)
	calls := 0
	s.mu.Lock()
	s.handler = func(w http.ResponseWriter, r *http.Request) {
		calls++
		switch calls {
		case 1:
			_, _ = io.WriteString(w, auditPageJSON(AuditStopEnd, "c1", "null", 1))
		case 2:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":"replaced","code":"audit_stream_replaced"}`)
		case 3:
			_, _ = io.WriteString(w, auditPageJSON(AuditStopBound, "c2", "null", 1, 2))
		default:
			_, _ = io.WriteString(w, auditPageJSON(AuditStopEnd, "c3", "null", 3))
		}
	}
	s.mu.Unlock()
	f := op.NewAuditFollower("", 0)
	if _, err := f.Next(context.Background()); err != nil {
		t.Fatal(err)
	}
	p, err := f.Next(context.Background())
	if err != nil || !p.Restarted || p.Duplicates != 1 || !f.catchingUp {
		t.Fatalf("restart page = %+v err %v catchingUp %v", p, err, f.catchingUp)
	}
	if _, inSeen := f.seen["bus-a.msg-2"]; inSeen {
		t.Fatal("an id delivered during catch-up was remembered before catch-up ended")
	}
	if _, err := f.Next(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.catchingUp || len(f.pending) != 0 {
		t.Fatal("catch-up did not end at a non-bound page")
	}
	for _, id := range []string{"bus-a.msg-1", "bus-a.msg-2", "bus-a.msg-3"} {
		if _, ok := f.seen[id]; !ok {
			t.Fatalf("%s not remembered after catch-up", id)
		}
	}
}
