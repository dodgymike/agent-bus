package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/signing"
)

// Route paths, pinned as test literals. The CLI reaches them only through the
// client package, which pins its own copies (client/messages.go) — so a
// divergence between the two shows up here as a 404 rather than as a silently
// passing test.
const (
	stubRouteSessionBegin    = "/v1/session/begin"
	stubRouteSessionComplete = "/v1/session/complete"
	stubRouteAgents          = "/v1/agents"
	stubRouteSend            = "/v1/send"
	stubRouteBroadcast       = "/v1/broadcast"
	stubRouteWait            = "/v1/wait"
)

// stubBus is a fake agent-bus for the CLI's authenticated subcommands.
//
// Every messaging route authenticates, so a test of `agent-busctl send` still has to
// serve the whole credential handshake: session/begin issues a token, the
// client SIGNS THE TOKEN THE BUS CHOSE (Ed25519 over
// client.SessionSigningContext + token), session/complete verifies it against
// the enrolled public key. This does that for real — ed25519.Verify, not a
// handler that waves it through — so these tests drive the same path a live bus
// would.
//
// It is factored out rather than copied into watch/send/agents so the handshake
// has one definition to drift from.
type stubBus struct {
	t   *testing.T
	srv *httptest.Server

	// Dir is a credential store directory seeded with one usable identity.
	Dir string

	// AgentID is that identity's fully-qualified id (invariant 2).
	AgentID string

	mu       sync.Mutex
	tokens   map[string]bool
	issued   int
	requests []stubRequest

	// mints is every reservation this stub has handed out, keyed by the
	// (op, idempotency key) scope, and mintSeq is the sequence it allocates
	// from. See the "/v1/mint" case for why a repeat must return the same
	// sequence rather than a fresh one.
	mints   map[string]uint64
	mintSeq uint64

	// NoAutoPin turns off stubPinDeliveredSenders, for a test that needs a
	// sender with NO pinned key even though its messages carry a stub
	// signature.
	NoAutoPin bool

	// PinDirs are further credential store directories to pin into, for a
	// test whose CLI runs against a store other than Dir (--project-scope).
	// Guarded by mu.
	PinDirs []string
}

// stubPinningWriter buffers a read response so the stub can pin its senders
// before the client sees it. Hijack is passed through for a route that takes
// the connection.
type stubPinningWriter struct {
	http.ResponseWriter
	buf      bytes.Buffer
	code     int
	hijacked bool
}

func (w *stubPinningWriter) WriteHeader(code int)        { w.code = code }
func (w *stubPinningWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }
func (w *stubPinningWriter) Flush()                      {}
func (w *stubPinningWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("stub pinning writer: underlying writer cannot hijack")
	}
	w.hijacked = true
	return h.Hijack()
}

// stubRequest is one call the stub bus saw, captured before dispatch.
type stubRequest struct {
	Method string
	Path   string
	Query  url.Values
	Body   []byte
}

// JSON decodes the recorded body as a generic object, or nil.
func (r stubRequest) JSON() map[string]interface{} {
	var m map[string]interface{}
	if err := json.Unmarshal(r.Body, &m); err != nil {
		return nil
	}
	return m
}

// stubSessionBeginResponse etc. mirror the three auth wire shapes.
type stubSessionBeginResponse struct {
	AgentID            string `json:"agent_id"`
	Token              string `json:"token"`
	ChallengeExpiresAt string `json:"challenge_expires_at"`
}

type stubSessionCompleteRequest struct {
	Token     string `json:"token"`
	Signature string `json:"signature"`
}

type stubSessionCompleteResponse struct {
	AgentID             string `json:"agent_id"`
	ExpiresAt           string `json:"expires_at"`
	LifetimeSeconds     int    `json:"lifetime_seconds"`
	RefreshAfterSeconds int    `json:"refresh_after_seconds"`
}

// newStubBus stands up a bus that answers the session handshake itself and
// hands every other route to route, with the original body still readable.
func newStubBus(t *testing.T, agentID string, route http.HandlerFunc) *stubBus {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating a test key pair: %v", err)
	}

	b := &stubBus{t: t, Dir: t.TempDir(), AgentID: agentID, tokens: map[string]bool{}, mints: map[string]uint64{}}
	b.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw []byte
		if r.Body != nil {
			raw, _ = io.ReadAll(r.Body)
		}
		b.mu.Lock()
		b.requests = append(b.requests, stubRequest{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.Query(),
			Body:   append([]byte(nil), raw...),
		})
		b.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(raw))

		switch r.URL.Path {
		case stubRouteSessionBegin:
			b.mu.Lock()
			b.issued++
			token := fmt.Sprintf("stub-session-token-%d", b.issued)
			b.tokens[token] = true
			b.mu.Unlock()
			stubWriteJSON(w, http.StatusOK, stubSessionBeginResponse{
				AgentID:            agentID,
				Token:              token,
				ChallengeExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
			})
		case stubRouteSessionComplete:
			var body stubSessionCompleteRequest
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("stub bus: session/complete body is not JSON: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			sig, derr := base64.StdEncoding.DecodeString(body.Signature)
			if derr != nil {
				t.Errorf("stub bus: signature is not base64: %v", derr)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if !ed25519.Verify(pub, []byte(client.SessionSigningContext+body.Token), sig) {
				t.Errorf("stub bus: signature over %q did not verify against the enrolled public key", body.Token)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			stubWriteJSON(w, http.StatusOK, stubSessionCompleteResponse{
				AgentID:             agentID,
				ExpiresAt:           time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
				LifetimeSeconds:     3600,
				RefreshAfterSeconds: 2700,
			})
		case "/v1/mint":
			// SERVED BY THE STUB ITSELF, like the session handshake above. Since
			// SIGN-1's reserve-then-send every send is a two-call handshake, so a
			// test asserting one thing about `agent-busctl send` would otherwise have to
			// hand-roll a minter first — and several copies of it is several
			// places for the handshake to drift.
			bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			b.mu.Lock()
			mintKnown := b.tokens[bearer]
			b.mu.Unlock()
			if !mintKnown {
				stubWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "no such session"})
				return
			}
			var mreq struct {
				Op             string `json:"op"`
				IdempotencyKey string `json:"idempotency_key"`
			}
			if err := json.Unmarshal(raw, &mreq); err != nil {
				t.Errorf("stub bus: mint body is not JSON: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			// A repeat of one (op, key) scope returns the SAME sequence. That is
			// the property the handshake's retry safety rests on, so the stub
			// honours it rather than hiding a client that re-mints on retry.
			b.mu.Lock()
			scope := mreq.Op + "\x00" + mreq.IdempotencyKey
			seq, minted := b.mints[scope]
			if !minted {
				b.mintSeq++
				seq = b.mintSeq
				b.mints[scope] = seq
			}
			b.mu.Unlock()
			if minted {
				w.Header().Set("Idempotency-Replayed", "true")
			}
			busID := agentID
			if i := strings.IndexByte(agentID, '.'); i > 0 {
				busID = agentID[:i]
			}
			stubWriteJSON(w, http.StatusCreated, map[string]interface{}{
				"message_id": fmt.Sprintf("%s-%d", busID, seq),
				"seq":        seq,
				"sender":     agentID,
				"op":         mreq.Op,
				"expires_at": time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339Nano),
			})
		default:
			bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			b.mu.Lock()
			known := b.tokens[bearer]
			b.mu.Unlock()
			if !known {
				stubWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "no such session"})
				return
			}
			if b.NoAutoPin || (r.URL.Path != stubRouteWait && r.URL.Path != stubRouteMessages) {
				route(w, r)
				return
			}
			// Buffer the read response so the senders are pinned BEFORE the
			// CLI can read it (see stubMessage). A route that hijacks the
			// connection gets the real one and nothing is pinned.
			pw := &stubPinningWriter{ResponseWriter: w, code: http.StatusOK}
			route(pw, r)
			if pw.hijacked {
				return
			}
			b.mu.Lock()
			dirs := append([]string{b.Dir}, b.PinDirs...)
			b.mu.Unlock()
			for _, d := range dirs {
				stubPinDeliveredSenders(t, d, pw.buf.Bytes())
			}
			w.WriteHeader(pw.code)
			_, _ = w.Write(pw.buf.Bytes())
		}
	}))
	t.Cleanup(b.srv.Close)

	s, err := client.OpenStore(b.Dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	busID := agentID
	if i := strings.Index(agentID, "."); i > 0 {
		busID = agentID[:i]
	}
	cred := client.Credential{
		Identity: client.Identity{
			AgentID:    agentID,
			BusID:      busID,
			Name:       "agent",
			BusURL:     b.srv.URL,
			PublicKey:  base64.StdEncoding.EncodeToString(pub),
			EnrolledAt: time.Now().UTC().Format(time.RFC3339Nano),
		},
		PrivateKeySeed: base64.StdEncoding.EncodeToString(priv.Seed()),
	}
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
	return b
}

// URL is the bus base URL.
func (b *stubBus) URL() string { return b.srv.URL }

// calls returns every recorded request for one path, in order.
func (b *stubBus) calls(path string) []stubRequest {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]stubRequest, 0, len(b.requests))
	for _, r := range b.requests {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// cliResult is one agent-busctl invocation's observable output.
type cliResult struct {
	Code   int
	Stdout string
	Stderr string
}

// args prefixes the global flags that point agent-busctl at this stub bus. --identity
// is ALWAYS passed: without it the CLI would fall back to DefaultIdentityDir
// and a test would read and write the developer's real credential store.
func (b *stubBus) args(rest ...string) []string {
	return append([]string{"--identity", b.Dir, "--bus", b.srv.URL}, rest...)
}

// run drives the CLI the way the process does, with the TTY answers supplied
// explicitly so the TTY-dependent behaviour of `watch` and `send` is reachable
// from a test that owns no terminal.
func (b *stubBus) run(t *testing.T, stdin string, stdoutIsTTY, stdinIsTTY bool, rest ...string) cliResult {
	t.Helper()
	return b.runCtx(t, context.Background(), stdin, stdoutIsTTY, stdinIsTTY, rest...)
}

func (b *stubBus) runCtx(t *testing.T, ctx context.Context, stdin string, stdoutIsTTY, stdinIsTTY bool, rest ...string) cliResult {
	t.Helper()
	return b.runEnv(t, ctx, emptyEnv, stdin, stdoutIsTTY, stdinIsTTY, rest...)
}

// runEnv is runCtx with the environment lookup supplied, for the handful of
// behaviours that read one (COLUMNS, AGENT_BUS_*). The process environment is
// never touched: lookupEnv is injected all the way down from run(), so tests
// stay parallel-safe.
func (b *stubBus) runEnv(t *testing.T, ctx context.Context, lookupEnv func(string) (string, bool), stdin string, stdoutIsTTY, stdinIsTTY bool, rest ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := runWithTTY(ctx, b.args(rest...), strings.NewReader(stdin), &stdout, &stderr, lookupEnv, stdoutIsTTY, stdinIsTTY)
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

// stubWriteJSON writes a JSON body with a status.
func stubWriteJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// stubMessage builds one wire-shaped message with a real content hash, SIGNED
// with the sender's stub messaging key (stubSenderKey) through the server's
// own encoder (internal/signing.Sign).
//
// Since SIGN-9 the CLI's read path verifies every message against the key
// PINNED for its sender. newStubBus pins a sender's stub key the first time it
// serves a message from that sender that verifies under it
// (stubPinDeliveredSenders), through the real client.DirKeyRing.PinIfAbsent:
// the fixture equivalent of a user running `agent-busctl trust add`.
// Verification still runs in full. A sender id the server's grammar refuses
// (no "-<n>" suffix) cannot be signed and is left unsigned, so it is
// quarantined; use suffixed ids. A test that changes a signed field after this
// call must call stubResign.
func stubMessage(seq uint64, from, to, body string) client.Message {
	sum := sha256.Sum256([]byte(body))
	return stubResign(client.Message{
		MessageID:     fmt.Sprintf("bus-x-%d", seq),
		Seq:           seq,
		From:          from,
		To:            []string{to},
		BusPath:       []string{"bus-x"},
		SentAt:        time.Now().UTC().Format(time.RFC3339Nano),
		TimestampMS:   1754130896789,
		Size:          len(body),
		ContentSHA256: hex.EncodeToString(sum[:]),
		Body:          []byte(body),
	})
}

// stubSenderKey is the deterministic TEST messaging keypair for a sender id.
func stubSenderKey(from string) (ed25519.PublicKey, ed25519.PrivateKey) {
	seed := sha256.Sum256([]byte("agent-bus cli test stub sender key\x00" + from))
	priv := ed25519.NewKeyFromSeed(seed[:])
	return priv.Public().(ed25519.PublicKey), priv
}

// stubSigningForm maps a wire message to the signed fields, the way
// client.Message.signingMessage does: a relayed message (correlation key set
// and different from the id) is signed under the ORIGIN id and sequence.
func stubSigningForm(m client.Message) (signing.Message, bool) {
	id, seq := m.MessageID, m.Seq
	if m.CorrelationKey != "" && m.CorrelationKey != m.MessageID {
		_, s, err := ids.ParseMessageID(m.CorrelationKey)
		if err != nil {
			return signing.Message{}, false
		}
		id, seq = m.CorrelationKey, s
	}
	return signing.Message{
		MessageID: id, Sequence: seq, Sender: m.From, Recipients: m.To,
		TimestampUnixMilli: m.TimestampMS, Body: m.Body,
	}, true
}

// stubResign re-signs m with its sender's stub key. A message that cannot be
// canonicalized is returned UNSIGNED.
func stubResign(m client.Message) client.Message {
	m.Signature = ""
	sm, ok := stubSigningForm(m)
	if !ok {
		return m
	}
	_, priv := stubSenderKey(m.From)
	raw, err := signing.Sign(priv, sm)
	if err != nil {
		return m
	}
	m.Signature = base64.StdEncoding.EncodeToString(raw)
	return m
}

// pinStubSender pins id's stub key in the trust store under dir, for a test
// that needs a sender pinned before any of its messages verified.
func pinStubSender(t *testing.T, dir, id string) {
	t.Helper()
	pub, _ := stubSenderKey(id)
	if _, err := client.NewDirKeyRing(filepath.Join(dir, client.TrustedKeysDirName)).PinIfAbsent(id, pub); err != nil {
		t.Fatalf("pinning the stub key for %s: %v", id, err)
	}
}

// stubPinDeliveredSenders pins, in the trust store under dir, the stub key of
// every sender in a served batch whose message verifies under that key, with
// client.DirKeyRing.PinIfAbsent. A message signed by any other key, or
// unsigned, pins nothing, so the CLI sees it quarantined or rejected as it
// would in production.
func stubPinDeliveredSenders(t *testing.T, dir string, body []byte) {
	var batch struct {
		Messages []client.Message `json:"messages"`
	}
	if json.Unmarshal(body, &batch) != nil {
		return
	}
	ring := client.NewDirKeyRing(filepath.Join(dir, client.TrustedKeysDirName))
	for _, m := range batch.Messages {
		sm, ok := stubSigningForm(m)
		if !ok {
			continue
		}
		sig, err := base64.StdEncoding.DecodeString(m.Signature)
		if err != nil {
			continue
		}
		pub, _ := stubSenderKey(m.From)
		if signing.Verify(pub, sm, sig) != nil {
			continue
		}
		if _, err := ring.PinIfAbsent(m.From, pub); err != nil && !errors.Is(err, client.ErrPinConflict) {
			t.Errorf("stub bus: pinning the stub key for %s: %v", m.From, err)
		}
	}
}

// stubSendResponse mirrors httpapi.SendResponseBody. It deliberately omits
// `replayed` and `idempotency_key`: the bus does not send those in the body
// (one is a header, the other is the client's own).
type stubSendResponse struct {
	MessageID     string   `json:"message_id"`
	Seq           uint64   `json:"seq"`
	From          string   `json:"from"`
	Broadcast     bool     `json:"broadcast"`
	To            []string `json:"to"`
	SentAt        string   `json:"sent_at"`
	ContentSHA256 string   `json:"content_sha256"`
}

func stubAccepted(seq uint64, from string, to []string, broadcast bool, body []byte) stubSendResponse {
	sum := sha256.Sum256(body)
	return stubSendResponse{
		MessageID:     fmt.Sprintf("bus-x-%d", seq),
		Seq:           seq,
		From:          from,
		Broadcast:     broadcast,
		To:            to,
		SentAt:        time.Now().UTC().Format(time.RFC3339Nano),
		ContentSHA256: hex.EncodeToString(sum[:]),
	}
}
