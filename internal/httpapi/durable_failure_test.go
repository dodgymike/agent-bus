package httpapi_test

// Invariant 4 at the HTTP boundary: when the durable write path fails with
// wal.ErrClosed (the log was closed — the server is shutting down) or
// wal.ErrPoisoned (a torn write; the writer refuses to continue), EVERY handler
// that performs a durable write must answer >= 500 with the standard
// ErrorResponse body, and must never write a success-shaped body, partial or
// whole.
//
// The error reaches the handler WRAPPED, never bare: wal.Log.Write wraps it,
// then the owning layer wraps it again (hub: "hub: durably recording message
// ...: %w"; store, ack, auth likewise). No handler branches on the wal
// sentinels; each error mapper's default arm is the one that answers. These
// tests pin that the default arm is reached and that nothing upstream maps a
// wrapped wal failure to a 2xx or a 4xx.
//
// ErrClosed is produced for real: the test closes the actual *wal.Log, so the
// error each layer sees is the one a draining server produces. ErrPoisoned
// cannot be produced on demand without tearing a file, so the fault wrapper
// returns an error matching wal.ErrPoisoned instead — the same wrapping shape
// the writer uses.
//
// The WAL lives under t.TempDir(), never the tracked data/ dir.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/dodgymike/agent-bus/internal/ack"
	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// faultLog delegates to a real *wal.Log until armed. Every durable writer on
// the test bus — hub, roster, conversation store, ack table — writes through
// it, so one switch fails all of them.
type faultLog struct {
	inner *wal.Log

	mu      sync.Mutex
	err     error // non-nil: Write returns it without touching inner
	closed  bool  // inner was closed by the test
	faulted int   // writes attempted while armed or closed
}

func (f *faultLog) Write(e wal.Entry) (wal.Committed, error) {
	f.mu.Lock()
	err, closed := f.err, f.closed
	if err != nil || closed {
		f.faulted++
	}
	f.mu.Unlock()
	if err != nil {
		return wal.Committed{}, err
	}
	// When closed, this reaches the real closed log and returns the real
	// wal.ErrClosed.
	return f.inner.Write(e)
}

// Begin satisfies hub's internal txnLog seam (admission.go), which hub.Open
// now REQUIRES of any non-nil Durable (AUTH-14) — without it, the AUTH-11
// admission re-check could not run under the WAL's transaction lock, and
// Open would refuse this fake outright. faultLog never needs to observe a
// commit, only to fail BEFORE one, so this mirrors Write exactly.
func (f *faultLog) Begin(e wal.Entry) (*wal.Txn, error) {
	f.mu.Lock()
	err, closed := f.err, f.closed
	if err != nil || closed {
		f.faulted++
	}
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	// When closed, this reaches the real closed log and returns the real
	// wal.ErrClosed.
	return f.inner.Begin(e)
}

// poison makes every later Write fail with an error matching wal.ErrPoisoned.
func (f *faultLog) poison() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = fmt.Errorf("wal: sync %s: %w", f.inner.Path(), wal.ErrPoisoned)
}

// heal disarms poison(). It does not reopen a closed log.
func (f *faultLog) heal() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.err = nil
}

// closeLog closes the real log, exactly as shutdown does.
func (f *faultLog) closeLog(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return
	}
	f.closed = true
	if err := f.inner.Close(); err != nil {
		t.Fatalf("closing the write-ahead log: %v", err)
	}
}

func (f *faultLog) faultedWrites() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.faulted
}

// newDurableFaultServer wires every durable-writing surface the client routes
// reach — a WAL roster (enrol, leave), the hub (mint, send), the conversation
// store (create, membership) and the ack table — over ONE faultLog.
func newDurableFaultServer(t *testing.T) (*httpapi.Server, *faultLog, *bytes.Buffer) {
	t.Helper()

	dir := t.TempDir()
	lg := &bytes.Buffer{}
	logger := logging.New(lg, logging.LevelDebug)

	roster := auth.NewWALRoster(logger)
	walLog, err := wal.Open(wal.LogOptions{Dir: dir, Logger: logger, Applier: roster})
	if err != nil {
		t.Fatalf("opening the write-ahead log in %q: %v", dir, err)
	}
	fl := &faultLog{inner: walLog}
	t.Cleanup(func() {
		fl.mu.Lock()
		closed := fl.closed
		fl.mu.Unlock()
		if !closed {
			_ = walLog.Close()
		}
	})
	if err := roster.Attach(fl); err != nil {
		t.Fatalf("attaching the roster: %v", err)
	}

	minter, err := ids.NewAgentIDMinter(msgTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}

	acks := ack.NewStore(ack.Options{Logger: logger})
	if err := acks.Attach(fl); err != nil {
		t.Fatalf("attaching the lifecycle table: %v", err)
	}

	h, err := hub.Open(hub.Options{
		BusID:   msgTestBusID,
		DataDir: filepath.Dir(walLog.Path()),
		Durable: fl,
		Replay: func(fn func(wal.Committed) error) (wal.Recovered, error) {
			return wal.Replay(walLog.Path(), fn)
		},
		NextIndex: walLog.Recovered().NextIndex,
		Roster:    authRosterView{roster},
		Logger:    logger,
		Acks:      acks,
	})
	if err != nil {
		t.Fatalf("opening the hub: %v", err)
	}

	conv, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: msgTestBusID, Logger: logger})
	if err != nil {
		t.Fatalf("building the conversation store: %v", err)
	}
	if err := conv.Attach(fl); err != nil {
		t.Fatalf("attaching the conversation store: %v", err)
	}

	srv := httpapi.New(httpapi.Options{
		Identity:            testIdentity(msgTestBusID),
		Logger:              logger,
		Durable:             fl,
		Auth:                svc,
		Hub:                 h,
		Conversations:       conv,
		ConversationLookup:  conv,
		ConversationMembers: conv,
	})
	if srv.Hub() == nil {
		t.Fatal("the server registered no messaging routes; every assertion below would be about a 404")
	}
	return srv, fl, lg
}

// durableWriteCase prepares, with the log healthy, everything one durable
// write needs, and returns the request that performs it. The request runs
// after the fault is armed, and again after heal() in poison mode.
type durableWriteCase struct {
	name    string
	prepare func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder
	// healed, when set, checks the 2xx body of the retry after heal(). It is
	// needed where a 2xx alone does not mean "applied": /v1/ack also answers
	// 200 {"accepted":false,"state":"unknown"}.
	healed func(t *testing.T, rec *httptest.ResponseRecorder)
}

func durableWriteCases() []durableWriteCase {
	return []durableWriteCase{
		{"POST /v1/enroll", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			_, _, pubB64 := newAuthKeypair(t)
			body := fmt.Sprintf(`{"name":"newcomer","public_key":%q,"idempotency_key":"k-enrol-fault"}`, pubB64)
			return func() *httptest.ResponseRecorder { return postJSON(t, srv, httpapi.RouteEnroll, body) }
		}, nil},
		{"POST /v1/leave", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			a := enrolAndAuthenticate(t, srv, "leaver")
			return func() *httptest.ResponseRecorder {
				return authed(t, srv, a, http.MethodPost, httpapi.RouteLeave, `{}`)
			}
		}, nil},
		{"POST /v1/mint (first mint burns the sequence floor)", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			a := enrolAndAuthenticate(t, srv, "alpha")
			return func() *httptest.ResponseRecorder {
				return authed(t, srv, a, http.MethodPost, httpapi.RouteMint, `{"op":"send","idempotency_key":"k-mint-fault"}`)
			}
		}, nil},
		{"POST /v1/send", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			a := enrolAndAuthenticate(t, srv, "alpha")
			b := enrolAndAuthenticate(t, srv, "beta")
			msgID, seq := mintOverHTTP(t, srv, a, "send", "k-send-fault")
			body := signedSendBody(b.id, b64("never acknowledged"), "k-send-fault", a.id, msgID, seq)
			return func() *httptest.ResponseRecorder {
				return authed(t, srv, a, http.MethodPost, httpapi.RouteSend, body)
			}
		}, nil},
		{"POST /v1/conversations", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			a := enrolAndAuthenticate(t, srv, "alpha")
			b := enrolAndAuthenticate(t, srv, "beta")
			body := fmt.Sprintf(`{"recipients":[%q],"idempotency_key":"k-conv-fault"}`, b.id)
			return func() *httptest.ResponseRecorder {
				return authed(t, srv, a, http.MethodPost, httpapi.RouteConversations, body)
			}
		}, nil},
		{"POST /v1/conversations/mint (first mint burns the sequence floor)", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			a := enrolAndAuthenticate(t, srv, "alpha")
			b := enrolAndAuthenticate(t, srv, "beta")
			convID := createConversation(t, srv, a, []string{b.id}, "k-conv")
			body := fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":"k-convmint-fault"}`, convID)
			return func() *httptest.ResponseRecorder {
				return authed(t, srv, a, http.MethodPost, httpapi.RouteConversationMint, body)
			}
		}, nil},
		{"POST /v1/conversations/send", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			a := enrolAndAuthenticate(t, srv, "alpha")
			b := enrolAndAuthenticate(t, srv, "beta")
			convID := createConversation(t, srv, a, []string{b.id}, "k-conv")
			msgID, seq, _ := convMint(t, srv, a, convID, "k-convsend-fault")
			body := convSendBody(convID, b64("never acknowledged"), "k-convsend-fault", a.id, msgID, seq)
			return func() *httptest.ResponseRecorder {
				return authed(t, srv, a, http.MethodPost, httpapi.RouteConversationSend, body)
			}
		}, nil},
		{"POST /v1/conversations/members", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			a := enrolAndAuthenticate(t, srv, "alpha")
			b := enrolAndAuthenticate(t, srv, "beta")
			c := enrolAndAuthenticate(t, srv, "gamma")
			convID := createConversation(t, srv, a, []string{b.id}, "k-conv")
			newMembers := []string{b.id, c.id}
			msgID, seq := membersMintOK(t, srv, a, convID, newMembers, "k-members-fault")
			body := membersChangeBody(convID, newMembers, b64("never acknowledged"), "k-members-fault", a.id, msgID, seq)
			return func() *httptest.ResponseRecorder {
				return authed(t, srv, a, http.MethodPost, httpapi.RouteConversationMembers, body)
			}
		}, nil},
		{"POST /v1/conversations/members/mint (first mint burns the sequence floor)", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			a := enrolAndAuthenticate(t, srv, "alpha")
			b := enrolAndAuthenticate(t, srv, "beta")
			c := enrolAndAuthenticate(t, srv, "gamma")
			convID := createConversation(t, srv, a, []string{b.id}, "k-conv")
			return func() *httptest.ResponseRecorder {
				return membersMint(t, srv, a, convID, []string{b.id, c.id}, "k-membersmint-fault")
			}
		}, nil},
		{"POST /v1/ack", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			a := enrolAndAuthenticate(t, srv, "alpha")
			b := enrolAndAuthenticate(t, srv, "beta")
			key := sendForAck(t, srv, a, b.id, "k-ack-fault")
			return func() *httptest.ResponseRecorder {
				return authed(t, srv, b, http.MethodPost, httpapi.RouteAck, deliveredFrame(key, b.id))
			}
		}, func(t *testing.T, rec *httptest.ResponseRecorder) {
			body := decodeBody(t, rec)
			if body["accepted"] != true || body["duplicate"] != false || body["state"] != "delivered" {
				t.Fatalf("the ack after heal answered %s, want accepted=true duplicate=false state=delivered", rec.Body.String())
			}
		}},
		{"POST /v1/client-cert/bootstrap", func(t *testing.T, srv *httpapi.Server) func() *httptest.ResponseRecorder {
			// Enrol and open a session by hand: the bootstrap is signed with
			// the agent's enrolment key, which enrolAndAuthenticate discards.
			_, priv, pubB64 := newAuthKeypair(t)
			agentID := enrolOverHTTP(t, srv, "legacy", pubB64, "idem-enrol-legacy")
			begin := postJSON(t, srv, httpapi.RouteSessionBegin, `{"agent_id":"`+agentID+`"}`)
			if begin.Code != http.StatusOK {
				t.Fatalf("session begin = %d, want 200; body %s", begin.Code, begin.Body.String())
			}
			token, _ := decodeBody(t, begin)["token"].(string)
			sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(auth.SessionSigningContext+token)))
			complete := postJSON(t, srv, httpapi.RouteSessionComplete, `{"token":"`+token+`","signature":"`+sig+`"}`)
			if complete.Code != http.StatusOK {
				t.Fatalf("session complete = %d, want 200; body %s", complete.Code, complete.Body.String())
			}

			material, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{BusID: "agent-durable-fault"})
			if err != nil {
				t.Fatalf("buscert.LoadOrCreate: %v", err)
			}
			cert := material.Certificate()
			fp := [32]byte(buscert.FingerprintOf(cert))
			const idemKey = "k-bootstrap-fault"
			bootSig := ed25519.Sign(priv, auth.ClientCertificateBootstrapSigningBytes(token, idemKey, fp))
			body := `{"idempotency_key":"` + idemKey + `","signature":"` + base64.StdEncoding.EncodeToString(bootSig) + `"}`
			return func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodPost, httpapi.RouteClientCertBootstrap, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+token)
				req.TLS = &tls.ConnectionState{PeerCertificates: []*x509.Certificate{cert}}
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				return rec
			}
		}, nil},
	}
}

// assertRefusedNotAcknowledged is the invariant-4 assertion: >= 500, the
// ErrorResponse shape and nothing else, and no idempotent-replay marker.
func assertRefusedNotAcknowledged(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	t.Logf("refused: %d %s", rec.Code, strings.TrimSpace(rec.Body.String()))
	if rec.Code < 500 {
		t.Fatalf("status = %d, want >= 500: the durable write failed, so this must not read as accepted or as a client error (invariant 4); body %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if v := rec.Header().Get(httpapi.IdempotencyReplayedHeader); v != "" {
		t.Fatalf("a failed write carried %s=%q, which tells the client an earlier attempt was applied", httpapi.IdempotencyReplayedHeader, v)
	}
	// Strict decode: any field beyond "error" means part of a success body
	// was written.
	dec := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	dec.DisallowUnknownFields()
	var er httpapi.ErrorResponse
	if err := dec.Decode(&er); err != nil {
		t.Fatalf("body is not exactly the ErrorResponse shape: %v; body %s", err, rec.Body.String())
	}
	if dec.More() {
		t.Fatalf("body carries more than one JSON value; body %s", rec.Body.String())
	}
	if strings.TrimSpace(er.Error) == "" {
		t.Fatalf("ErrorResponse.error is empty; body %s", rec.Body.String())
	}
	// The cause belongs in the server log, not the response: no wal sentinel
	// text and no log path may reach the client.
	for _, leak := range []string{wal.ErrClosed.Error(), wal.ErrPoisoned.Error(), "wal:", ".wal"} {
		if strings.Contains(rec.Body.String(), leak) {
			t.Fatalf("the refusal body leaks internal detail %q; body %s", leak, rec.Body.String())
		}
	}
}

// TestDurableWriteFailureIsNeverAcknowledged covers the client routes served by
// internal/httpapi that perform a durable write, under both a closed log (real
// wal.ErrClosed) and a poisoned one (wal.ErrPoisoned). The peer routes are not
// here: relay ingest is served by internal/relay (its own mapper answers 503),
// and the peer conversation-members route is a read-only query.
//
// In poison mode it also heals the log and repeats the identical request,
// which must then succeed: the failed attempt applied nothing and recorded no
// idempotency key, so the retry is a fresh application (invariants 5 and 10).
func TestDurableWriteFailureIsNeverAcknowledged(t *testing.T) {
	for _, tc := range durableWriteCases() {
		tc := tc
		t.Run(tc.name+"/wal.ErrClosed", func(t *testing.T) {
			srv, fl, lg := newDurableFaultServer(t)
			do := tc.prepare(t, srv)
			fl.closeLog(t)

			rec := do()
			assertRefusedNotAcknowledged(t, rec)
			if fl.faultedWrites() == 0 {
				t.Fatalf("no durable write was attempted after the log closed, so this case did not reach the write path (status %d, body %s)", rec.Code, rec.Body.String())
			}
			if !strings.Contains(lg.String(), wal.ErrClosed.Error()) {
				t.Fatalf("the server log does not name %q; a refused write must be logged with its cause", wal.ErrClosed)
			}
		})

		t.Run(tc.name+"/wal.ErrPoisoned", func(t *testing.T) {
			srv, fl, lg := newDurableFaultServer(t)
			do := tc.prepare(t, srv)
			fl.poison()

			rec := do()
			assertRefusedNotAcknowledged(t, rec)
			if fl.faultedWrites() == 0 {
				t.Fatalf("no durable write was attempted while poisoned, so this case did not reach the write path (status %d, body %s)", rec.Code, rec.Body.String())
			}
			if !strings.Contains(lg.String(), wal.ErrPoisoned.Error()) {
				t.Fatalf("the server log does not name %q; a refused write must be logged with its cause", wal.ErrPoisoned)
			}

			fl.heal()
			again := do()
			if again.Code < 200 || again.Code > 299 {
				t.Fatalf("the identical request after the log healed = %d, want 2xx: the refused attempt must have applied nothing; body %s", again.Code, again.Body.String())
			}
			if v := again.Header().Get(httpapi.IdempotencyReplayedHeader); v != "" {
				t.Fatalf("the first successful attempt carried %s=%q; the refused attempt must not have been recorded as applied", httpapi.IdempotencyReplayedHeader, v)
			}
			if tc.healed != nil {
				tc.healed(t, again)
			}
		})
	}
}

// TestBroadcastRefusedWithoutDurableWrite: POST /v1/broadcast was listed as a
// durable-write handler when this requirement was filed. It is not one — it
// refuses with 501 before touching the log — and this pins that a closed log
// does not change that answer into anything success-shaped.
func TestBroadcastRefusedWithoutDurableWrite(t *testing.T) {
	srv, fl, _ := newDurableFaultServer(t)
	a := enrolAndAuthenticate(t, srv, "alpha")
	fl.closeLog(t)

	rec := authed(t, srv, a, http.MethodPost, httpapi.RouteBroadcast, `{"body":"aGk=","idempotency_key":"k-bcast"}`)
	if rec.Code != http.StatusNotImplemented {
		t.Fatalf("POST /v1/broadcast = %d, want 501; body %s", rec.Code, rec.Body.String())
	}
	assertRefusedNotAcknowledged(t, rec)
	if n := fl.faultedWrites(); n != 0 {
		t.Fatalf("broadcast attempted %d durable writes; it is refused before the write path", n)
	}
}
