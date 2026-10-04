package client

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The OPERATOR session plane, client side (INVMINT-9).
//
// An operator is a bus-scoped principal that is NOT an agent (DECISIONS.md
// 2026-10-04 INVMINT-1). Its credential is an identity directory written by
// `agent-bus operator keygen` on the operator's own machine and registered on
// the bus with `agent-bus operator add`. This file runs the operator handshake
// against a RUNNING bus with that directory:
//
//	POST /v1/operator/session/begin     {"operator_id"}       -> {"operator_id","token","challenge_expires_at"}
//	POST /v1/operator/session/complete  {"token","signature"} -> {"operator_id","expires_at","lifetime_seconds","refresh_after_seconds"}
//	GET  /v1/operator/whoami            Authorization: Bearer -> {"operator_id","expires_at"}
//
// It lives in package client, not a subpackage, because it needs the
// unexported pinned-TLS helpers (newHTTPClient -> pinnedTLSConfig in pin.go,
// ClientCertificate.certificate()). pin.go stays the ONLY place a TLS
// configuration is built (invariant 11, client/guard_test.go); nothing here
// writes a tls.Config.
//
// It is EXPORTED because the TUI embeds it (invariant 7's third audience), and
// cmd/agent-bus-tui may import only client/...

// OperatorSessionSigningContext is the DOMAIN SEPARATION prefix for an
// operator's challenge signature: the bytes signed are
// OperatorSessionSigningContext + token.
//
// It is PINNED here and never learned from the wire, for the same reason as
// SessionSigningContext: a client that took the prefix from the server would
// sign whatever a man in the middle chose to put in front of the token.
//
// It mirrors internal/auth.OperatorSessionSigningContext and MUST differ from
// SessionSigningContext, so that an operator signature can never verify as an
// agent's or the reverse. The client package cannot import internal/
// (invariant 7), so the value is duplicated; cmd/agent-bus's
// TestOperatorSigningContextMatchesServer fails if the two drift. If they did
// drift every handshake would fail closed — the bus would not verify.
const OperatorSessionSigningContext = "agent-bus:operator-session-token:v1:"

// OperatorAuthKeyFileName is the operator's Ed25519 session-signing PRIVATE
// key inside the identity directory: one PKCS#8 "PRIVATE KEY" PEM block, mode
// 0600. It is the file `agent-bus operator keygen` writes
// (cmd/agent-bus/operator.go operatorAuthKeyFileName).
const OperatorAuthKeyFileName = "operator-auth-key.pem"

// Operator route paths. Exact paths: the bus registers no "/v1/operator/"
// subtree.
const (
	routeOperatorSessionBegin    = "/v1/operator/session/begin"
	routeOperatorSessionComplete = "/v1/operator/session/complete"
	routeOperatorWhoAmI          = "/v1/operator/whoami"
)

// DefaultOperatorTimeout bounds one Operator call (handshake included) when
// OperatorConfig.Timeout is zero and the caller's context has no deadline.
const DefaultOperatorTimeout = 30 * time.Second

// maxOperatorSessionLifetime is invariant 3's ceiling: no session lasts more
// than one hour. A longer lifetime reported by the bus is clamped to it.
const maxOperatorSessionLifetime = time.Hour

// maxOperatorIDLen bounds an operator id before it is sent. The server's own
// bound is auth.MaxOperatorIDLen (155 today); this is looser on purpose — the
// server is authoritative on the format, this only refuses absurd input.
const maxOperatorIDLen = 256

// maxOperatorKeyFileBytes bounds the auth-key read. A PKCS#8 Ed25519 PEM is
// about 120 bytes.
const maxOperatorKeyFileBytes = 64 << 10

// ErrOperatorIdentityUnusable is wrapped by every error that means the
// identity directory cannot be used as it stands: missing, incomplete,
// unparseable, or with permissions that expose the private key. The *Error
// around it names the file and the remedy.
var ErrOperatorIdentityUnusable = errors.New("client: the operator identity directory is not usable")

// OperatorConfig configures an Operator.
type OperatorConfig struct {
	// BusURL is the bus's https:// base URL. Plaintext is refused: an operator
	// session token is a bearer credential with administrative reach.
	BusURL string

	// BusPins are the hex SHA-256 fingerprints of the bus certificate(s) to
	// accept — one, or two during a rotation (MaxBusPins). REQUIRED: there is no
	// trust-on-first-use (invariant 11), so an empty set is a construction
	// error, not a prompt.
	BusPins []string

	// OperatorID is the server-minted operator id, "op:<bus-id>.<name>-<suffix>",
	// as printed by `agent-bus operator add`.
	OperatorID string

	// IdentityDir is the directory `agent-bus operator keygen` wrote. It is
	// only READ (plus the session cache, OperatorSessionFileName, which is
	// written there). Nothing in it is ever created or replaced.
	IdentityDir string

	// Timeout bounds each call. Zero means DefaultOperatorTimeout. A deadline
	// already on the caller's context is kept if it is sooner.
	Timeout time.Duration
}

// OperatorIdentity is an operator credential loaded from disk: the TLS client
// certificate and the Ed25519 session-signing key. The private halves are
// unexported and never printed.
type OperatorIdentity struct {
	dir  string
	cert *ClientCertificate
	priv ed25519.PrivateKey
}

// Dir is the identity directory the material was loaded from.
func (id *OperatorIdentity) Dir() string { return id.dir }

// CertificateFingerprint is the SHA-256 of the client certificate's DER, hex —
// the value `agent-bus operator add -cert-fingerprint` registers.
func (id *OperatorIdentity) CertificateFingerprint() string { return id.cert.Fingerprint() }

// AuthPublicKey is the session-signing PUBLIC key — the value
// `agent-bus operator add -auth-pub` registers (base64 there).
func (id *OperatorIdentity) AuthPublicKey() ed25519.PublicKey {
	pub, _ := id.priv.Public().(ed25519.PublicKey)
	return pub
}

// Warnings are permission repairs the client-certificate loader made to
// client-tls/ (see ClientCertificate.Warnings). Empty in the normal case.
func (id *OperatorIdentity) Warnings() []string {
	return append([]string(nil), id.cert.Warnings...)
}

// String and GoString never print the key material. Value receivers, so a
// dereferenced copy is covered as well as the pointer.
func (id OperatorIdentity) String() string {
	return "OperatorIdentity{dir:" + id.dir + " cert:" + id.cert.Fingerprint() + " key:[REDACTED]}"
}

func (id OperatorIdentity) GoString() string { return id.String() }

// identityError builds the typed error for an unusable identity.
func identityError(file, problem, remedy string, cause error) *Error {
	if cause == nil {
		cause = ErrOperatorIdentityUnusable
	} else {
		cause = fmt.Errorf("%w: %v", ErrOperatorIdentityUnusable, cause)
	}
	return wrapError(KindConfig, "operator identity", file+": "+problem, remedy, cause)
}

const operatorKeygenRemedy = "generate the operator identity on this machine with `agent-bus operator keygen -identity-dir <dir>`, then register it on the bus host with `agent-bus operator add`; this client never creates operator material"

// LoadOperatorIdentity reads the operator credential in identityDir.
//
// It is LOAD-ONLY. It never creates a file or a directory:
// LoadOrCreateClientCertificate is deliberately NOT called, because a freshly
// minted certificate would be unknown to the bus and would leave material
// behind. A missing or incomplete directory is an error naming the file and
// the remedy (`agent-bus operator keygen` + `operator add`).
//
// It REFUSES, rather than repairs, an identity directory or auth key readable
// or writable by group/other: write access to the directory is enough to
// replace the signing key, and read access to the key discloses it. keygen
// creates both private (0700 / 0600), so a loose mode means something changed
// them. The client-tls/ subdirectory is loaded through the same loader the
// agent client uses, which tightens a loose key there and reports it in
// Warnings.
func LoadOperatorIdentity(identityDir string) (*OperatorIdentity, error) {
	if strings.TrimSpace(identityDir) == "" {
		return nil, newError(KindUsage, "operator identity", "no operator identity directory given", operatorKeygenRemedy)
	}
	fi, err := os.Stat(identityDir)
	if err != nil {
		return nil, identityError(identityDir, "cannot read the operator identity directory", operatorKeygenRemedy, err)
	}
	if !fi.IsDir() {
		return nil, identityError(identityDir, "is not a directory", operatorKeygenRemedy, nil)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return nil, identityError(identityDir,
			fmt.Sprintf("the operator identity directory is mode %04o; other local users could read or replace the operator's keys", perm),
			"run: chmod 700 "+identityDir+" — and if it was writable by others, treat the operator credential as compromised (`agent-bus operator revoke`, then keygen a new one)", nil)
	}

	tlsDir := filepath.Join(identityDir, ClientTLSDirName)
	cert, err := loadClientCertificate(tlsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, identityError(tlsDir, "the operator's TLS client certificate is missing", operatorKeygenRemedy, nil)
		}
		return nil, identityError(tlsDir, "the operator's TLS client certificate cannot be loaded", operatorKeygenRemedy, err)
	}

	priv, err := loadOperatorAuthKey(filepath.Join(identityDir, OperatorAuthKeyFileName))
	if err != nil {
		return nil, err
	}
	return &OperatorIdentity{dir: identityDir, cert: cert, priv: priv}, nil
}

// loadOperatorAuthKey reads the PKCS#8 Ed25519 key `operator keygen` wrote,
// with the same format checks keygen applies when it reuses one.
func loadOperatorAuthKey(path string) (ed25519.PrivateKey, error) {
	// Lstat: a symlink planted here would have its TARGET's mode checked.
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, identityError(path, "the operator's session-signing key is missing", operatorKeygenRemedy, nil)
		}
		return nil, identityError(path, "cannot read the operator's session-signing key", "check the file is readable by this user", err)
	}
	if !fi.Mode().IsRegular() {
		return nil, identityError(path, "is not an ordinary file (mode "+fi.Mode().String()+")", operatorKeygenRemedy, nil)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return nil, identityError(path,
			fmt.Sprintf("the operator's private session-signing key is mode %04o and readable or writable by other local users", perm),
			"treat the key as disclosed: `agent-bus operator revoke` this operator on the bus host and generate a new identity with `agent-bus operator keygen`; or, if you are certain no one read it, run: chmod 600 "+path, nil)
	}
	if fi.Size() > maxOperatorKeyFileBytes {
		return nil, identityError(path, fmt.Sprintf("is %d bytes; an operator key is about 120", fi.Size()), operatorKeygenRemedy, nil)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, identityError(path, "cannot read the operator's session-signing key", "check the file is readable by this user", err)
	}
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "PRIVATE KEY" || len(bytes.TrimSpace(rest)) != 0 {
		return nil, identityError(path, "does not hold exactly one PEM \"PRIVATE KEY\" block", operatorKeygenRemedy, nil)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		// The parse error is not wrapped: it describes key bytes.
		return nil, identityError(path, "does not hold a parseable PKCS#8 private key", operatorKeygenRemedy, nil)
	}
	priv, ok := key.(ed25519.PrivateKey)
	if !ok || len(priv) != ed25519.PrivateKeySize {
		return nil, identityError(path, "does not hold an Ed25519 private key", operatorKeygenRemedy, nil)
	}
	return priv, nil
}

// Operator is an operator's connection to one bus: pinned mutual TLS with the
// operator's client certificate, and an operator session obtained by signing a
// server-provided token. It is safe for concurrent use.
type Operator struct {
	busURL     string // canonical, no trailing slash
	operatorID string
	timeout    time.Duration
	identity   *OperatorIdentity
	doer       HTTPDoer

	// now is the clock; replaced only by tests.
	now func() time.Time

	// mu serialises session establishment and guards sess, so concurrent
	// callers in one process share one handshake.
	mu       sync.Mutex
	sess     *operatorSession
	warnings []string
}

// NewOperator loads the operator identity and builds the pinned transport. It
// performs no network I/O.
func NewOperator(cfg OperatorConfig) (*Operator, error) {
	const op = "operator"
	u, err := parseBusURL(cfg.BusURL)
	if err != nil {
		return nil, err
	}
	if u.Scheme != "https" {
		return nil, newError(KindUsage, op,
			"the operator plane is reached only over https; "+u.String()+" is plaintext",
			"use the bus's https:// URL (invariant 11: an operator session token is a bearer credential)")
	}
	var hexes []string
	for _, p := range cfg.BusPins {
		if s := strings.TrimSpace(p); s != "" {
			hexes = append(hexes, s)
		}
	}
	noPin := newError(KindConfig, op,
		"no usable bus certificate fingerprint is pinned, and this client will not accept a certificate it was not told to expect",
		"pass the bus's certificate fingerprint (on the bus host: `agent-bus` prints it at startup, and the invite blob carries it); there is deliberately no trust-on-first-use")
	if len(hexes) == 0 {
		return nil, noPin
	}
	pins, err := ParseBusPinSet(hexes)
	if err != nil {
		return nil, err
	}
	// Checked on the PARSED set, not the raw strings: NewBusPinSet drops an
	// all-zero fingerprint, and an empty set makes newHTTPClient take its
	// unpinned branch (system CAs, no pin, no client certificate). A zero pin
	// must therefore be refused exactly like no pin (security gate F1).
	if pins.IsEmpty() {
		return nil, noPin
	}
	// The same check the agent plane runs before every request.
	if err := transportSecurity(u, pins); err != nil {
		return nil, err
	}
	if err := validateOperatorIDShape(cfg.OperatorID); err != nil {
		return nil, err
	}
	identity, err := LoadOperatorIdentity(cfg.IdentityDir)
	if err != nil {
		return nil, err
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultOperatorTimeout
	}
	return &Operator{
		busURL:     strings.TrimRight(u.String(), "/"),
		operatorID: cfg.OperatorID,
		timeout:    timeout,
		identity:   identity,
		doer:       newHTTPClient(pins, identity.cert.certificate()),
		now:        time.Now,
		// The loader's permission repairs (a loose client-tls key it
		// tightened) must reach an embedder that only reads o.Warnings().
		warnings: identity.Warnings(),
	}, nil
}

// validateOperatorIDShape refuses an id that is plainly not an operator id.
// The server is authoritative on the full format (auth.ParseOperatorID).
func validateOperatorIDShape(id string) error {
	if !strings.HasPrefix(id, "op:") || len(id) <= len("op:") || len(id) > maxOperatorIDLen {
		return newError(KindUsage, "operator",
			"the operator id must be the server-minted \"op:<bus-id>.<name>-<suffix>\"",
			"use the id `agent-bus operator add` printed (or `agent-bus operator list` on the bus host)")
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.', c == ':':
		default:
			return newError(KindUsage, "operator",
				"the operator id contains a character an operator id cannot contain",
				"use the id `agent-bus operator add` printed (or `agent-bus operator list` on the bus host)")
		}
	}
	return nil
}

// OperatorID is the operator this connection authenticates as.
func (o *Operator) OperatorID() string { return o.operatorID }

// BusURL is the canonical bus URL this connection talks to.
func (o *Operator) BusURL() string { return o.busURL }

// Identity is the loaded operator credential (public accessors only).
func (o *Operator) Identity() *OperatorIdentity { return o.identity }

// String and GoString never print the session token or the key.
func (o *Operator) String() string {
	if o == nil {
		return "<nil Operator>"
	}
	return "Operator{id:" + o.operatorID + " bus:" + o.busURL + " session:[REDACTED]}"
}

func (o *Operator) GoString() string { return o.String() }

// OperatorWhoAmI is GET /v1/operator/whoami's answer.
type OperatorWhoAmI struct {
	OperatorID string    `json:"operator_id"`
	ExpiresAt  time.Time `json:"expires_at"`
}

// WhoAmI asks the bus which operator the current session authenticates. It
// establishes or reuses a session as needed, so it is also the connection
// check for the CLI and the TUI.
func (o *Operator) WhoAmI(ctx context.Context) (OperatorWhoAmI, error) {
	ctx, cancel := o.withTimeout(ctx)
	defer cancel()
	var out struct {
		OperatorID string `json:"operator_id"`
		ExpiresAt  string `json:"expires_at"`
	}
	if err := o.authed(ctx, "operator whoami", http.MethodGet, routeOperatorWhoAmI, nil, &out); err != nil {
		return OperatorWhoAmI{}, err
	}
	if out.OperatorID != o.operatorID {
		return OperatorWhoAmI{}, newError(KindServer, "operator whoami",
			"the bus reports a different operator than the one this session was opened for",
			"check the bus URL and fingerprint point at the bus this operator is registered on")
	}
	exp, err := time.Parse(time.RFC3339Nano, out.ExpiresAt)
	if err != nil {
		return OperatorWhoAmI{}, newError(KindServer, "operator whoami",
			"the bus returned an unparseable expires_at", "check the bus URL points at an agent-bus server")
	}
	return OperatorWhoAmI{OperatorID: out.OperatorID, ExpiresAt: exp}, nil
}

func (o *Operator) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, o.timeout)
}

// authed runs one operator-authenticated request. On a 401 it discards the
// session, re-handshakes ONCE and retries ONCE: a 401 means the bus no longer
// knows the token (expired, revoked, bus restarted) and the request was not
// processed. A 403 is a certificate cross-check failure and is not retried —
// a fresh handshake over the same certificate cannot fix it.
func (o *Operator) authed(ctx context.Context, op, method, path string, in, out interface{}) error {
	for attempt := 0; ; attempt++ {
		token, err := o.ensureSession(ctx)
		if err != nil {
			return err
		}
		status, err := o.call(ctx, op, method, path, token, in, out)
		if err == nil {
			return nil
		}
		if status == http.StatusUnauthorized {
			o.dropSession(token)
			if attempt == 0 {
				continue
			}
		}
		return err
	}
}

// operatorBeginRequest / operatorCompleteRequest are the wire bodies. The
// server decodes them with DisallowUnknownFields, so they carry nothing else.
type operatorBeginRequest struct {
	OperatorID string `json:"operator_id"`
}

type operatorBeginResponse struct {
	OperatorID         string `json:"operator_id"`
	Token              string `json:"token"`
	ChallengeExpiresAt string `json:"challenge_expires_at"`
}

type operatorCompleteRequest struct {
	Token     string `json:"token"`
	Signature string `json:"signature"`
}

type operatorCompleteResponse struct {
	OperatorID          string `json:"operator_id"`
	ExpiresAt           string `json:"expires_at"`
	LifetimeSeconds     int    `json:"lifetime_seconds"`
	RefreshAfterSeconds int    `json:"refresh_after_seconds"`
}

// handshake runs begin -> sign -> complete. Neither step is retried: each
// begin mints a pending challenge the bus holds against a bounded table.
func (o *Operator) handshake(ctx context.Context) (*operatorSession, error) {
	var begun operatorBeginResponse
	if _, err := o.call(ctx, "operator session begin", http.MethodPost, routeOperatorSessionBegin, "",
		operatorBeginRequest{OperatorID: o.operatorID}, &begun); err != nil {
		return nil, err
	}
	if validateChallengeToken(begun.Token) != nil {
		return nil, newError(KindServer, "operator session begin",
			"the bus issued an operator challenge token that is empty, too long, or not base64url",
			"check the bus URL and fingerprint point at an agent-bus server with the operator session routes")
	}
	// Never sign a challenge issued for someone else.
	if begun.OperatorID != o.operatorID {
		return nil, newError(KindServer, "operator session begin",
			"the bus issued a challenge for a different operator than the one requested",
			"check the bus URL and fingerprint point at the bus this operator is registered on")
	}

	sig := ed25519.Sign(o.identity.priv, []byte(OperatorSessionSigningContext+begun.Token))

	var done operatorCompleteResponse
	if _, err := o.call(ctx, "operator session complete", http.MethodPost, routeOperatorSessionComplete, "",
		operatorCompleteRequest{Token: begun.Token, Signature: base64.StdEncoding.EncodeToString(sig)}, &done); err != nil {
		return nil, err
	}
	if done.OperatorID != o.operatorID {
		return nil, newError(KindServer, "operator session complete",
			"the bus activated a session for a different operator than the one that signed",
			"check the bus URL and fingerprint point at the bus this operator is registered on")
	}

	now := o.now()
	s := &operatorSession{operatorID: o.operatorID, token: begun.Token}
	// Clamped BEFORE the multiplication, so a huge value cannot overflow
	// time.Duration, and to invariant 3's one-hour ceiling, so a bus cannot
	// make this client hold a token longer than any session may live.
	maxSecs := int(maxOperatorSessionLifetime / time.Second)
	if secs := done.LifetimeSeconds; secs > 0 {
		if secs > maxSecs {
			secs = maxSecs
		}
		s.lifetime = time.Duration(secs) * time.Second
	} else if t, err := time.Parse(time.RFC3339Nano, done.ExpiresAt); err == nil {
		s.lifetime = t.Sub(now)
		if s.lifetime > maxOperatorSessionLifetime {
			s.lifetime = maxOperatorSessionLifetime
		}
	}
	// Expiry is scheduled from OUR clock plus the server's lifetime, so a skew
	// between the two clocks cannot make a dead token look live here.
	if s.lifetime <= 0 {
		return nil, newError(KindServer, "operator session complete",
			"the bus activated the session but gave no usable lifetime", "check the bus URL points at an agent-bus server")
	}
	s.expiresAt = now.Add(s.lifetime)
	if secs := done.RefreshAfterSeconds; secs > 0 && secs < maxSecs {
		s.refreshAt = now.Add(time.Duration(secs) * time.Second)
	} else {
		s.refreshAt = now.Add(time.Duration(float64(s.lifetime) * refreshFractionFallback))
	}
	if !s.refreshAt.Before(s.expiresAt) {
		s.refreshAt = s.expiresAt.Add(-sessionExpiryGrace)
	}
	return s, nil
}

// call performs one request and decodes a 2xx body strictly into out. It
// returns the HTTP status (0 when there was no response) with any error. No
// retries: the transport-level retry loop of Client.do is deliberately not
// reused, because every operator route either mints server state (begin) or is
// cheap to call again from the caller.
func (o *Operator) call(ctx context.Context, op, method, path, bearer string, in, out interface{}) (int, error) {
	var body io.Reader
	if in != nil {
		payload, err := json.Marshal(in)
		if err != nil {
			return 0, wrapError(KindInternal, op, "cannot encode the request", "", err)
		}
		body = bytes.NewReader(payload)
	}
	urlStr := o.busURL + path
	req, err := http.NewRequestWithContext(ctx, method, urlStr, body)
	if err != nil {
		return 0, wrapError(KindInternal, op, "cannot build the request", "", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := o.doer.Do(req)
	if err != nil {
		return 0, networkError(op, o.busURL, err)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		_ = resp.Body.Close()
	}()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return resp.StatusCode, wrapError(KindNetwork, op, "the connection failed while reading the response", "retry", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, operatorStatusError(op, path, o.identity.CertificateFingerprint(), resp, raw)
	}
	if out != nil {
		if err := decodeStrict(raw, out); err != nil {
			return resp.StatusCode, wrapError(KindServer, op,
				"the bus returned a "+strconv.Itoa(resp.StatusCode)+" whose body is not the expected JSON",
				"check the bus URL points at an agent-bus server built with the operator session routes", err)
		}
	}
	return resp.StatusCode, nil
}

// operatorStatusError classifies a refusal with operator-specific remedies;
// the agent-plane wording (statusError) points at `agentbusctl enrol`, which
// is wrong here.
func operatorStatusError(op, path, certFP string, resp *http.Response, body []byte) *Error {
	e := statusError(op, path, resp, body)
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		e.Message = "the bus refused this operator credential (HTTP " + strconv.Itoa(resp.StatusCode) + ")"
		e.Remedy = "on the bus host, `agent-bus operator list` must show this operator id live with certificate fingerprint " + certFP +
			"; a revoked or unknown operator gets this same refusal by design. If it is live, check the bus URL and fingerprint name that bus"
	case http.StatusNotFound:
		e.Kind = KindVersionSkew
		e.Message = "the bus has no operator session route (" + path + ")"
		e.Remedy = "this bus build predates the operator session plane; upgrade the bus"
	}
	return e
}
