package client

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// testOperatorID is a well-formed operator id: "op:" + bus id + "." + name +
// "-" + a 16-character base32 suffix (internal/auth/operatorid.go).
const testOperatorID = "op:testbus.alice-abcdefghijklmnop"

// writeTestOperatorIdentity builds an identity directory with the SAME layout
// `agent-bus operator keygen` writes (cmd/agent-bus/operator.go): client-tls/
// via the client's own minting path, and operator-auth-key.pem as one PKCS#8
// "PRIVATE KEY" PEM block, mode 0600, in a 0700 directory.
// cmd/agent-bus/operatorsigningctx_test.go checks the real keygen output
// loads through the same loader.
func writeTestOperatorIdentity(t *testing.T) (dir string, priv ed25519.PrivateKey, certDER []byte) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "op-identity")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	cc, err := loadOrCreateClientCertificate(dir, time.Now())
	if err != nil {
		t.Fatalf("minting operator client TLS material: %v", err)
	}
	_, priv, err = ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	if err := os.WriteFile(filepath.Join(dir, OperatorAuthKeyFileName), pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, priv, cc.Leaf.Raw
}

// operatorStubBus implements the INVMINT-8/INVMINT-9 wire contract for the
// three operator routes. It VERIFIES what a real bus verifies: the presented
// client certificate (by fingerprint), the Ed25519 signature over
// OperatorSessionSigningContext + token, and the bearer on whoami — and it
// decodes request bodies with DisallowUnknownFields, as the server does.
type operatorStubBus struct {
	srv        *httptest.Server
	pub        ed25519.PublicKey
	certFP     [32]byte
	operatorID string

	mu        sync.Mutex
	pending   map[string]bool
	active    map[string]bool
	begins    int
	completes int
	whoamis   int
	requests  int
	// always401 makes whoami refuse every token, to prove the client
	// re-handshakes exactly once and then gives up rather than looping.
	always401 bool
	// always403 makes whoami answer a certificate cross-check failure for a
	// valid token, to prove a 403 is NOT retried.
	always403 bool
	// lifetime and refreshAfter are what complete reports.
	lifetime     int
	refreshAfter int
	failures     []string

	// lastCompleteToken/lastCompleteSig capture the most recent
	// session/complete request verbatim (decoded token and raw signature
	// bytes), regardless of whether it verified. Used by
	// TestOperatorClientSignatureWouldFailUnderAgentContext to prove the
	// verification above is exercised on real client output, not vacuous.
	lastCompleteToken string
	lastCompleteSig   []byte
}

func newOperatorStubBus(t *testing.T, pub ed25519.PublicKey, certDER []byte, operatorID string) *operatorStubBus {
	t.Helper()
	b := &operatorStubBus{
		pub:          pub,
		certFP:       sha256.Sum256(certDER),
		operatorID:   operatorID,
		pending:      map[string]bool{},
		active:       map[string]bool{},
		lifetime:     3600,
		refreshAfter: 2700,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/operator/session/begin", b.handleBegin)
	mux.HandleFunc("/v1/operator/session/complete", b.handleComplete)
	mux.HandleFunc("/v1/operator/whoami", b.handleWhoAmI)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		b.requests++
		b.mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	// RequireAnyClientCert: the stub demands a certificate and checks it by
	// fingerprint below, which is what the real bus's operator plane does.
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	b.srv = srv
	return b
}

func (b *operatorStubBus) pin() string {
	sum := sha256.Sum256(b.srv.Certificate().Raw)
	return hex.EncodeToString(sum[:])
}

func (b *operatorStubBus) fail(format string, args ...interface{}) {
	b.failures = append(b.failures, fmt.Sprintf(format, args...))
}

func (b *operatorStubBus) certOK(r *http.Request) bool {
	if r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
		return false
	}
	return sha256.Sum256(r.TLS.PeerCertificates[0].Raw) == b.certFP
}

func stubDecode(r *http.Request, out interface{}) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<16))
	dec.DisallowUnknownFields()
	return dec.Decode(out)
}

func (b *operatorStubBus) handleBegin(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.begins++
	if r.Method != http.MethodPost {
		b.fail("begin: method %s", r.Method)
		stubWriteJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
		return
	}
	if r.Header.Get("Authorization") != "" {
		b.fail("begin: an Authorization header was sent; begin is authenticated by the client certificate only")
	}
	var body struct {
		OperatorID string `json:"operator_id"`
	}
	if err := stubDecode(r, &body); err != nil {
		b.fail("begin: body did not decode strictly: %v", err)
		stubWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	if !b.certOK(r) || body.OperatorID != b.operatorID {
		stubWriteJSON(w, http.StatusForbidden, map[string]string{"error": "operator session refused"})
		return
	}
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	tok := base64.RawURLEncoding.EncodeToString(raw[:])
	b.pending[tok] = true
	stubWriteJSON(w, http.StatusOK, map[string]string{
		"operator_id":          b.operatorID,
		"token":                tok,
		"challenge_expires_at": time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
	})
}

func (b *operatorStubBus) handleComplete(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.completes++
	if r.Header.Get("Authorization") != "" {
		b.fail("complete: an Authorization header was sent")
	}
	var body struct {
		Token     string `json:"token"`
		Signature string `json:"signature"`
	}
	if err := stubDecode(r, &body); err != nil {
		b.fail("complete: body did not decode strictly: %v", err)
		stubWriteJSON(w, http.StatusBadRequest, map[string]string{"error": "bad request"})
		return
	}
	if !b.certOK(r) {
		stubWriteJSON(w, http.StatusForbidden, map[string]string{"error": "operator session refused"})
		return
	}
	sig, err := base64.StdEncoding.DecodeString(body.Signature)
	b.lastCompleteToken = body.Token
	b.lastCompleteSig = sig
	if err != nil || !b.pending[body.Token] ||
		!ed25519.Verify(b.pub, []byte("agent-bus:operator-session-token:v1:"+body.Token), sig) {
		if err == nil && b.pending[body.Token] {
			b.fail("complete: the signature did not verify over the operator signing context + token")
		}
		stubWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "operator session refused"})
		return
	}
	delete(b.pending, body.Token)
	b.active[body.Token] = true
	stubWriteJSON(w, http.StatusOK, map[string]interface{}{
		"operator_id":           b.operatorID,
		"expires_at":            time.Now().Add(time.Duration(b.lifetime) * time.Second).UTC().Format(time.RFC3339Nano),
		"lifetime_seconds":      b.lifetime,
		"refresh_after_seconds": b.refreshAfter,
	})
}

func (b *operatorStubBus) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.whoamis++
	if r.Method != http.MethodGet {
		b.fail("whoami: method %s", r.Method)
	}
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if b.always401 || !b.active[tok] {
		stubWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	if b.always403 || !b.certOK(r) {
		stubWriteJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return
	}
	stubWriteJSON(w, http.StatusOK, map[string]string{
		"operator_id": b.operatorID,
		"expires_at":  time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
	})
}

// forgetAll simulates a bus restart: every session is gone.
func (b *operatorStubBus) forgetAll() {
	b.mu.Lock()
	b.active = map[string]bool{}
	b.pending = map[string]bool{}
	b.mu.Unlock()
}

func (b *operatorStubBus) counts() (begins, completes, whoamis, requests int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.begins, b.completes, b.whoamis, b.requests
}

func (b *operatorStubBus) checkNoFailures(t *testing.T) {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, f := range b.failures {
		t.Error("stub bus: " + f)
	}
}

func newTestOperator(t *testing.T, b *operatorStubBus, dir string) *Operator {
	t.Helper()
	op, err := NewOperator(OperatorConfig{
		BusURL:      b.srv.URL,
		BusPins:     []string{b.pin()},
		OperatorID:  testOperatorID,
		IdentityDir: dir,
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOperator: %v", err)
	}
	return op
}

func TestOperatorClientSigningContextIsPinned(t *testing.T) {
	// The literal is repeated here ON PURPOSE: if the constant drifts, this
	// fails, and cmd/agent-bus's TestOperatorSigningContextMatchesServer says
	// which side moved.
	if OperatorSessionSigningContext != "agent-bus:operator-session-token:v1:" {
		t.Fatalf("OperatorSessionSigningContext = %q", OperatorSessionSigningContext)
	}
	if OperatorSessionSigningContext == SessionSigningContext {
		t.Fatal("the operator signing context equals the agent one; an agent signature would then verify on the operator plane")
	}
}

// TestOperatorClientSignatureWouldFailUnderAgentContext closes the gap left
// by TestOperatorClientSigningContextIsPinned, which only compares two string
// constants. It captures the EXACT signature a real handshake produces
// (handleComplete's lastCompleteToken/lastCompleteSig) and re-verifies those
// same bytes under the AGENT plane's SessionSigningContext instead of
// OperatorSessionSigningContext. If that re-verification could ever succeed,
// handleComplete's ed25519.Verify check in every other test in this file
// would be rubber-stamping whatever signature arrived rather than proving the
// client signed with the operator-specific context — i.e. the stub's
// cryptographic check would be vacuous.
func TestOperatorClientSignatureWouldFailUnderAgentContext(t *testing.T) {
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
	op := newTestOperator(t, b, dir)

	if _, err := op.WhoAmI(context.Background()); err != nil {
		t.Fatalf("WhoAmI: %v", err)
	}
	b.mu.Lock()
	token, sig := b.lastCompleteToken, append([]byte(nil), b.lastCompleteSig...)
	b.mu.Unlock()
	if token == "" || len(sig) == 0 {
		t.Fatal("stub captured no completed signature")
	}
	pub := priv.Public().(ed25519.PublicKey)
	// Sanity: the captured signature verifies under its own (operator) context
	// — otherwise the test below would pass for the trivial reason that the
	// signature is garbage.
	if !ed25519.Verify(pub, []byte(OperatorSessionSigningContext+token), sig) {
		t.Fatal("sanity: the real operator signature does not verify under OperatorSessionSigningContext")
	}
	if ed25519.Verify(pub, []byte(SessionSigningContext+token), sig) {
		t.Fatal("the real operator signature ALSO verifies under the agent plane's SessionSigningContext; domain separation is broken, so handleComplete's check (and the server's) could not tell an operator signature from an agent one")
	}
}

// TestOperatorClientConcurrentWhoAmISharesOneHandshake drives many goroutines
// through WhoAmI on one Operator at once (run with -race). ensureSession
// holds o.mu across the whole load-session-or-handshake decision, so exactly
// one of them must reach the bus for begin/complete; the rest must observe
// the session the winner persisted. This is the concurrency guarantee
// Operator's doc comment ("safe for concurrent use") claims but which no
// other test here exercises with more than one goroutine.
func TestOperatorClientConcurrentWhoAmISharesOneHandshake(t *testing.T) {
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
	op := newTestOperator(t, b, dir)

	const n = 20
	var wg sync.WaitGroup
	errs := make([]error, n)
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func(i int) {
			defer wg.Done()
			_, err := op.WhoAmI(context.Background())
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Errorf("goroutine %d: WhoAmI: %v", i, err)
		}
	}
	begins, completes, whoamis, _ := b.counts()
	if begins != 1 || completes != 1 {
		t.Errorf("begin/complete = %d/%d, want 1/1: concurrent callers sharing one Operator must share a single handshake", begins, completes)
	}
	if whoamis != n {
		t.Errorf("whoamis = %d, want %d: every caller's WhoAmI must still reach the bus once a session exists", whoamis, n)
	}
	b.checkNoFailures(t)
}

func TestOperatorClientHandshake(t *testing.T) {
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
	op := newTestOperator(t, b, dir)

	who, err := op.WhoAmI(context.Background())
	if err != nil {
		t.Fatalf("WhoAmI: %v", err)
	}
	if who.OperatorID != testOperatorID {
		t.Errorf("WhoAmI.OperatorID = %q, want %q", who.OperatorID, testOperatorID)
	}
	if who.ExpiresAt.IsZero() {
		t.Error("WhoAmI.ExpiresAt is zero")
	}
	begins, completes, whoamis, _ := b.counts()
	if begins != 1 || completes != 1 || whoamis != 1 {
		t.Errorf("begin/complete/whoami = %d/%d/%d, want 1/1/1", begins, completes, whoamis)
	}

	// Reuse within the process: no second handshake.
	if _, err := op.WhoAmI(context.Background()); err != nil {
		t.Fatalf("second WhoAmI: %v", err)
	}
	if begins, _, _, _ := b.counts(); begins != 1 {
		t.Errorf("begins after a second WhoAmI = %d, want 1 (the session must be reused)", begins)
	}
	b.checkNoFailures(t)

	// A certificate the bus does not know is refused (403), and NOT retried.
	other, _, _ := writeTestOperatorIdentity(t)
	op2 := newTestOperator(t, b, other)
	before, _, _, _ := b.counts()
	_, err = op2.WhoAmI(context.Background())
	if err == nil {
		t.Fatal("WhoAmI with an unbound certificate succeeded")
	}
	if KindOf(err) != KindAuth {
		t.Errorf("KindOf = %q, want %q (err: %v)", KindOf(err), KindAuth, err)
	}
	if after, _, _, _ := b.counts(); after-before != 1 {
		t.Errorf("a refused begin was attempted %d times, want exactly 1", after-before)
	}
}

func TestOperatorClientRefusesUnpinnedBus(t *testing.T) {
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)

	t.Run("wrong fingerprint", func(t *testing.T) {
		wrong := strings.Repeat("ab", 32)
		op, err := NewOperator(OperatorConfig{BusURL: b.srv.URL, BusPins: []string{wrong}, OperatorID: testOperatorID, IdentityDir: dir})
		if err != nil {
			t.Fatalf("NewOperator: %v", err)
		}
		_, err = op.WhoAmI(context.Background())
		if err == nil {
			t.Fatal("WhoAmI against a bus whose certificate does not match the pin succeeded")
		}
		if !errors.Is(err, ErrBusFingerprintMismatch) {
			t.Errorf("error does not wrap ErrBusFingerprintMismatch: %v", err)
		}
		if _, _, _, requests := b.counts(); requests != 0 {
			t.Errorf("the stub served %d requests; a pin failure must stop before any request body is sent", requests)
		}
		if _, err := os.Stat(filepath.Join(dir, OperatorSessionFileName)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a session file exists after a failed handshake: %v", err)
		}
	})

	for _, tc := range []struct {
		name string
		cfg  OperatorConfig
	}{
		{"no pins (no trust-on-first-use)", OperatorConfig{BusURL: b.srv.URL, OperatorID: testOperatorID, IdentityDir: dir}},
		{"blank pin", OperatorConfig{BusURL: b.srv.URL, BusPins: []string{" "}, OperatorID: testOperatorID, IdentityDir: dir}},
		// An all-zero fingerprint is dropped by NewBusPinSet, leaving an EMPTY
		// set; accepting it would build an unpinned transport (security gate F1).
		{"all-zero pin", OperatorConfig{BusURL: b.srv.URL, BusPins: []string{strings.Repeat("0", 64)}, OperatorID: testOperatorID, IdentityDir: dir}},
		{"plaintext URL", OperatorConfig{BusURL: "http://127.0.0.1:1", BusPins: []string{b.pin()}, OperatorID: testOperatorID, IdentityDir: dir}},
		{"no operator id", OperatorConfig{BusURL: b.srv.URL, BusPins: []string{b.pin()}, IdentityDir: dir}},
		{"agent id, not an operator id", OperatorConfig{BusURL: b.srv.URL, BusPins: []string{b.pin()}, OperatorID: "testbus.alice", IdentityDir: dir}},
		{"no identity dir", OperatorConfig{BusURL: b.srv.URL, BusPins: []string{b.pin()}, OperatorID: testOperatorID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op, err := NewOperator(tc.cfg)
			if err == nil {
				t.Fatalf("NewOperator accepted the config: %v", op)
			}
			// The pin cases must be refused by NewOperator's OWN no-pin check
			// (KindConfig, "no usable ... fingerprint"), not only by the
			// transportSecurity backstop, so deleting the IsEmpty check on the
			// parsed set turns this red (security re-verify LOW).
			if strings.Contains(tc.name, "pin") {
				if KindOf(err) != KindConfig || !strings.Contains(err.Error(), "no usable bus certificate fingerprint") {
					t.Errorf("refusal = %v (kind %q), want KindConfig naming no usable bus certificate fingerprint", err, KindOf(err))
				}
			}
		})
	}
	if _, _, _, requests := b.counts(); requests != 0 {
		t.Errorf("the stub served %d requests during refused constructions", requests)
	}
}

// snapshotTree lists every path under root with its mode and size, so a test
// can assert a call created, removed and modified nothing.
func snapshotTree(t *testing.T, root string) []string {
	t.Helper()
	var out []string
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		out = append(out, fmt.Sprintf("%s %v %d", path, info.Mode(), info.Size()))
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	sort.Strings(out)
	return out
}

func TestOperatorClientLoadOnlyIdentity(t *testing.T) {
	pin := strings.Repeat("cd", 32)
	newCfg := func(dir string) OperatorConfig {
		return OperatorConfig{BusURL: "https://127.0.0.1:1", BusPins: []string{pin}, OperatorID: testOperatorID, IdentityDir: dir}
	}

	full, _, _ := writeTestOperatorIdentity(t)

	cases := []struct {
		name     string
		setup    func(t *testing.T) string
		wantFile string // the file the error must name
	}{
		{"missing dir", func(t *testing.T) string { return filepath.Join(t.TempDir(), "absent") }, "absent"},
		{"empty dir", func(t *testing.T) string {
			d := filepath.Join(t.TempDir(), "empty")
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			return d
		}, ClientTLSDirName},
		{"no auth key", func(t *testing.T) string {
			d, _, _ := writeTestOperatorIdentity(t)
			if err := os.Remove(filepath.Join(d, OperatorAuthKeyFileName)); err != nil {
				t.Fatal(err)
			}
			return d
		}, OperatorAuthKeyFileName},
		{"no client-tls", func(t *testing.T) string {
			d, _, _ := writeTestOperatorIdentity(t)
			if err := os.RemoveAll(filepath.Join(d, ClientTLSDirName)); err != nil {
				t.Fatal(err)
			}
			return d
		}, ClientTLSDirName},
		{"garbage auth key", func(t *testing.T) string {
			d, _, _ := writeTestOperatorIdentity(t)
			if err := os.WriteFile(filepath.Join(d, OperatorAuthKeyFileName), []byte("not pem"), 0o600); err != nil {
				t.Fatal(err)
			}
			return d
		}, OperatorAuthKeyFileName},
		{"world-readable auth key", func(t *testing.T) string {
			d, _, _ := writeTestOperatorIdentity(t)
			if err := os.Chmod(filepath.Join(d, OperatorAuthKeyFileName), 0o644); err != nil {
				t.Fatal(err)
			}
			return d
		}, OperatorAuthKeyFileName},
		{"auth key is a symlink", func(t *testing.T) string {
			d, _, _ := writeTestOperatorIdentity(t)
			p := filepath.Join(d, OperatorAuthKeyFileName)
			if err := os.Rename(p, p+".real"); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(p+".real", p); err != nil {
				t.Fatal(err)
			}
			return d
		}, OperatorAuthKeyFileName},
		{"group-accessible identity dir", func(t *testing.T) string {
			d, _, _ := writeTestOperatorIdentity(t)
			if err := os.Chmod(d, 0o750); err != nil {
				t.Fatal(err)
			}
			return d
		}, "op-identity"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := tc.setup(t)
			before := snapshotTree(t, dir)
			_, err := NewOperator(newCfg(dir))
			if err == nil {
				t.Fatal("NewOperator succeeded on an incomplete identity")
			}
			if KindOf(err) != KindConfig {
				t.Errorf("KindOf = %q, want %q", KindOf(err), KindConfig)
			}
			if !errors.Is(err, ErrOperatorIdentityUnusable) {
				t.Errorf("error does not wrap ErrOperatorIdentityUnusable: %v", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.wantFile) {
				t.Errorf("error does not name %q: %v", tc.wantFile, msg)
			}
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("error is not a *client.Error: %T", err)
			}
			if !strings.Contains(e.Remedy, "operator keygen") && !strings.Contains(e.Remedy, "chmod") {
				t.Errorf("Remedy names neither `agent-bus operator keygen` nor chmod: %q", e.Remedy)
			}
			if after := snapshotTree(t, dir); strings.Join(before, "\n") != strings.Join(after, "\n") {
				t.Errorf("the identity directory changed:\nbefore %v\nafter  %v", before, after)
			}
		})
	}

	t.Run("complete identity loads and is unchanged", func(t *testing.T) {
		before := snapshotTree(t, full)
		id, err := LoadOperatorIdentity(full)
		if err != nil {
			t.Fatalf("LoadOperatorIdentity: %v", err)
		}
		if len(id.CertificateFingerprint()) != 64 || len(id.AuthPublicKey()) != ed25519.PublicKeySize {
			t.Errorf("fingerprint %q / public key %d bytes", id.CertificateFingerprint(), len(id.AuthPublicKey()))
		}
		if after := snapshotTree(t, full); strings.Join(before, "\n") != strings.Join(after, "\n") {
			t.Errorf("loading changed the identity directory:\nbefore %v\nafter  %v", before, after)
		}
	})
}

func TestOperatorClientSessionFileMode(t *testing.T) {
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
	path := filepath.Join(dir, OperatorSessionFileName)

	op := newTestOperator(t, b, dir)
	if _, err := op.WhoAmI(context.Background()); err != nil {
		t.Fatalf("WhoAmI: %v", err)
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("no session file after a handshake: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("session file mode = %04o, want 0600", perm)
	}
	if leftovers, _ := filepath.Glob(path + ".tmp-*"); len(leftovers) != 0 {
		t.Errorf("temp files left behind: %v", leftovers)
	}

	t.Run("a second process reuses the persisted session", func(t *testing.T) {
		op2 := newTestOperator(t, b, dir)
		if _, err := op2.WhoAmI(context.Background()); err != nil {
			t.Fatalf("WhoAmI: %v", err)
		}
		if begins, _, _, _ := b.counts(); begins != 1 {
			t.Errorf("begins = %d, want 1: a fresh Operator must reuse the session on disk (the bus caps active sessions at 8 per operator and evicts nothing)", begins)
		}
	})

	t.Run("a 401 triggers exactly one re-handshake", func(t *testing.T) {
		b.forgetAll() // the bus restarted
		op3 := newTestOperator(t, b, dir)
		b0, _, w0, _ := b.counts()
		if _, err := op3.WhoAmI(context.Background()); err != nil {
			t.Fatalf("WhoAmI after a bus restart: %v", err)
		}
		b1, _, w1, _ := b.counts()
		if b1-b0 != 1 {
			t.Errorf("re-handshakes after a 401 = %d, want exactly 1", b1-b0)
		}
		if w1-w0 != 2 {
			t.Errorf("whoami calls = %d, want 2 (the refused one and the retry)", w1-w0)
		}
		if fi, err := os.Lstat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("session file after re-handshake: %v %v", fi, err)
		}
	})

	t.Run("a persistent 401 does not loop", func(t *testing.T) {
		b.mu.Lock()
		b.always401 = true
		b.mu.Unlock()
		defer func() { b.mu.Lock(); b.always401 = false; b.mu.Unlock() }()
		op4 := newTestOperator(t, b, dir)
		b0, _, w0, _ := b.counts()
		_, err := op4.WhoAmI(context.Background())
		if err == nil {
			t.Fatal("WhoAmI succeeded against a bus refusing every token")
		}
		if KindOf(err) != KindAuth {
			t.Errorf("KindOf = %q, want auth", KindOf(err))
		}
		b1, _, w1, _ := b.counts()
		if b1-b0 != 1 || w1-w0 != 2 {
			t.Errorf("begins/whoamis = %d/%d, want 1/2", b1-b0, w1-w0)
		}
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a token the bus refused is still cached on disk: %v", err)
		}
	})

	t.Run("a session file with a loose mode is refused, not used", func(t *testing.T) {
		op5 := newTestOperator(t, b, dir)
		if _, err := op5.WhoAmI(context.Background()); err != nil {
			t.Fatalf("WhoAmI: %v", err)
		}
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
		b0, _, w0, _ := b.counts()
		op6 := newTestOperator(t, b, dir)
		_, err := op6.WhoAmI(context.Background())
		if err == nil {
			t.Fatal("WhoAmI used (or silently replaced) a world-readable session file")
		}
		if !errors.Is(err, ErrOperatorSessionFileNotPrivate) {
			t.Errorf("error does not wrap ErrOperatorSessionFileNotPrivate: %v", err)
		}
		if !strings.Contains(err.Error(), path) {
			t.Errorf("error does not name the file: %v", err)
		}
		if b1, _, w1, _ := b.counts(); b1 != b0 || w1 != w0 {
			t.Errorf("requests were sent with an insecure cache present: begins %d->%d whoamis %d->%d", b0, b1, w0, w1)
		}
		if fi, err := os.Lstat(path); err != nil || fi.Mode().Perm() != 0o644 {
			t.Errorf("the insecure file was modified or removed (evidence must survive): %v %v", fi, err)
		}
		_ = os.Remove(path)
	})

	t.Run("a session file bound to another bus is not presented", func(t *testing.T) {
		op7 := newTestOperator(t, b, dir)
		if _, err := op7.WhoAmI(context.Background()); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]interface{}
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		doc["bus_url"] = "https://elsewhere.example:8443"
		raw, _ = json.Marshal(doc)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		b0, _, _, _ := b.counts()
		op8 := newTestOperator(t, b, dir)
		if _, err := op8.WhoAmI(context.Background()); err != nil {
			t.Fatal(err)
		}
		if b1, _, _, _ := b.counts(); b1-b0 != 1 {
			t.Errorf("begins = %d, want 1: a session bound to a different bus must be discarded", b1-b0)
		}
	})
	b.checkNoFailures(t)
}

func TestOperatorClientSessionRefresh(t *testing.T) {
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
	op := newTestOperator(t, b, dir)
	now := time.Now()
	op.now = func() time.Time { return now }
	if _, err := op.WhoAmI(context.Background()); err != nil {
		t.Fatal(err)
	}
	now = now.Add(44 * time.Minute) // before refresh_after (45 min)
	if _, err := op.WhoAmI(context.Background()); err != nil {
		t.Fatal(err)
	}
	if begins, _, _, _ := b.counts(); begins != 1 {
		t.Errorf("begins before refresh_after = %d, want 1", begins)
	}
	now = now.Add(2 * time.Minute) // past refresh_after
	if _, err := op.WhoAmI(context.Background()); err != nil {
		t.Fatal(err)
	}
	if begins, _, _, _ := b.counts(); begins != 2 {
		t.Errorf("begins after refresh_after = %d, want 2", begins)
	}
}

func TestOperatorClientNeverPrintsSecrets(t *testing.T) {
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
	op := newTestOperator(t, b, dir)
	if _, err := op.WhoAmI(context.Background()); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, OperatorSessionFileName))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc.Token == "" {
		t.Fatalf("session file has no token: %v", err)
	}
	secrets := []string{
		doc.Token,
		base64.StdEncoding.EncodeToString(priv),
		base64.StdEncoding.EncodeToString(priv.Seed()),
		hex.EncodeToString(priv.Seed()),
	}
	id, err := LoadOperatorIdentity(dir)
	if err != nil {
		t.Fatal(err)
	}
	var printed []string
	for _, v := range []interface{}{op, id, *id} {
		printed = append(printed, fmt.Sprintf("%v", v), fmt.Sprintf("%+v", v), fmt.Sprintf("%#v", v), fmt.Sprintf("%s", v))
	}
	// An error from an authenticated call after the bus drops the session.
	b.mu.Lock()
	b.always401 = true
	b.mu.Unlock()
	if _, err := op.WhoAmI(context.Background()); err != nil {
		printed = append(printed, err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err))
	}
	for _, p := range printed {
		for _, s := range secrets {
			if strings.Contains(p, s) {
				t.Fatalf("a secret appears in printed output: %q", p)
			}
		}
		// Raw key bytes as a %v byte slice would be "[12 34 ...".
		if strings.Contains(p, strings.Trim(fmt.Sprint([]byte(priv[:16])), "[]")) {
			t.Fatalf("raw private key bytes appear in printed output: %q", p)
		}
	}
}

// TestOperatorClientForbiddenIsNotRetried: a 403 on an authenticated route is
// a certificate cross-check failure; a fresh handshake over the same
// certificate cannot fix it, so the client must not re-handshake or retry.
func TestOperatorClientForbiddenIsNotRetried(t *testing.T) {
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
	op := newTestOperator(t, b, dir)
	if _, err := op.WhoAmI(context.Background()); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	b.always403 = true
	b.mu.Unlock()
	b0, _, w0, _ := b.counts()
	_, err := op.WhoAmI(context.Background())
	if err == nil {
		t.Fatal("WhoAmI succeeded on a 403")
	}
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusForbidden || e.Kind != KindAuth {
		t.Errorf("error = %#v, want a KindAuth *Error with Status 403", err)
	}
	if b1, _, w1, _ := b.counts(); b1 != b0 || w1-w0 != 1 {
		t.Errorf("after a 403: begins %d->%d, whoamis %d->%d; want no re-handshake and exactly one call", b0, b1, w0, w1)
	}
}

// TestOperatorClientClampsSessionLifetime: invariant 3 caps a session at one
// hour; a bus reporting more must not make the client hold the token longer,
// and an absurd value must not overflow time.Duration.
func TestOperatorClientClampsSessionLifetime(t *testing.T) {
	for _, tc := range []struct {
		name                   string
		lifetime, refreshAfter int
	}{
		{"two hours", 7200, 7000},
		{"overflowing", int(^uint(0) >> 1), int(^uint(0) >> 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, priv, certDER := writeTestOperatorIdentity(t)
			b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
			b.lifetime, b.refreshAfter = tc.lifetime, tc.refreshAfter
			op := newTestOperator(t, b, dir)
			now := time.Now()
			op.now = func() time.Time { return now }
			if _, err := op.WhoAmI(context.Background()); err != nil {
				t.Fatal(err)
			}
			op.mu.Lock()
			s := *op.sess
			op.mu.Unlock()
			if s.expiresAt.After(now.Add(time.Hour)) || !s.expiresAt.After(now) {
				t.Errorf("expiresAt = now+%v, want in (0, 1h]", s.expiresAt.Sub(now))
			}
			if !s.refreshAt.Before(s.expiresAt) || !s.refreshAt.After(now) {
				t.Errorf("refreshAt = now+%v, expiresAt = now+%v", s.refreshAt.Sub(now), s.expiresAt.Sub(now))
			}
		})
	}
}

// TestOperatorClientSurfacesIdentityWarnings: a loose client-tls key is
// tightened by the shared loader and reported; the report must reach an
// embedder that reads only (*Operator).Warnings (security gate F2).
func TestOperatorClientSurfacesIdentityWarnings(t *testing.T) {
	dir, _, _ := writeTestOperatorIdentity(t)
	if err := os.Chmod(filepath.Join(dir, ClientTLSDirName, ClientKeyFileName), 0o644); err != nil {
		t.Fatal(err)
	}
	op, err := NewOperator(OperatorConfig{BusURL: "https://127.0.0.1:1", BusPins: []string{strings.Repeat("cd", 32)}, OperatorID: testOperatorID, IdentityDir: dir})
	if err != nil {
		t.Fatalf("NewOperator: %v", err)
	}
	w := op.Warnings()
	if len(w) == 0 || !strings.Contains(strings.Join(w, "\n"), ClientKeyFileName) {
		t.Errorf("Warnings() = %q, want the client-tls key repair reported", w)
	}
}
