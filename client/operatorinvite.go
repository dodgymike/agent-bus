package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// Online invite minting, client side (INVMINT-4).
//
//	POST /v1/operator/invites/mint  Authorization: Bearer <operator token>
//	  {"label","ttl_seconds","idempotency_key"}
//	  201 {"invite_id","bus_id","bus_cert_fingerprint","invite_secret","created_at","expires_at"}
//	  200 {...same, no invite_secret..., "secret_unavailable":true}   (a retry of a mint that already happened)
//
// The route is INVMINT-3 (internal/httpapi/operatorinvites.go). It mints on the
// RUNNING bus, so an operator does not have to stop the bus the way the offline
// `agent-bus invite mint` does.
//
// Nothing here builds a TLS configuration or writes HTTP by hand: every request
// goes through Operator.authed, which uses the pinned mutual-TLS transport from
// pin.go (invariant 11) and the operator session (invariant 3).

const routeOperatorInviteMint = "/v1/operator/invites/mint"

// operatorInviteMintOp names this operation in *Error.Op.
const operatorInviteMintOp = "operator invite mint"

// maxInviteMintAttempts bounds the requests one MintInvite call sends. Every
// attempt carries the SAME idempotency key, so a retry can never mint a second
// invite (invariant 10): at worst it returns the first one without its secret.
const maxInviteMintAttempts = 4

// inviteMintBackoff is the wait before a retry when the bus gave no
// Retry-After. Doubled per attempt, capped at maxInviteMintBackoff.
const (
	inviteMintBackoff    = 250 * time.Millisecond
	maxInviteMintBackoff = 2 * time.Second
)

// ErrInviteMintKeyReused is wrapped when the bus refuses the mint because the
// idempotency key was already used for a mint with a DIFFERENT label or TTL
// (HTTP 409 without Retry-After). Nothing was minted by this request. It is a
// protocol violation by the caller (invariant 10): rejected, never retried,
// and it does not disconnect.
var ErrInviteMintKeyReused = errors.New("client: the idempotency key was already used for an invite mint with a different label or ttl")

// ErrInviteMintInFlight is wrapped when the bus reported that a mint with this
// idempotency key was still in progress (HTTP 409 WITH Retry-After) on every
// attempt MintInvite made. The earlier request may still complete; repeating
// the call with the SAME key returns its result.
var ErrInviteMintInFlight = errors.New("client: an invite mint with this idempotency key is still in progress on the bus")

// OperatorInviteMintOptions are the inputs to MintInvite. There is no field for
// an invite id or a secret: the bus mints both (invariant 1).
type OperatorInviteMintOptions struct {
	// Label is an optional operator note recorded with the invite; the bus
	// never shows it to whoever redeems the invite. The bus is authoritative on
	// its limits (at most 128 bytes of UTF-8, no control characters).
	Label string

	// TTL is the invite's lifetime. Zero means the bus default (24h). It must
	// be a whole number of seconds; the bus refuses one above its maximum
	// (7 days) rather than clamping it.
	TTL time.Duration

	// IdempotencyKey identifies this logical mint (invariant 10): 1-128 bytes of
	// [A-Za-z0-9._-]. Empty means MintInvite generates one from crypto/rand.
	// Pass the key of an earlier call to learn what it minted: the answer is
	// that invite WITHOUT its secret (SecretUnavailable).
	IdempotencyKey string
}

// OperatorMintedInvite is the result of MintInvite.
//
// The invite SECRET is a bearer credential. It is held in an unexported field,
// read only through Secret, and String/GoString never render it, so a %v or a
// log line cannot print it.
type OperatorMintedInvite struct {
	// InviteID is the bus-minted invite id. A name, not a credential: safe to
	// log and to quote.
	InviteID string

	// BusID is the bus's server-minted id, as the bus reported it.
	BusID string

	// BusAddress is the URL this client dialled (OperatorConfig.BusURL,
	// canonical form). It goes into the invite blob as bus_address.
	BusAddress string

	// BusCertFingerprint is the bus certificate fingerprint the bus reported,
	// 64 lowercase hex. It goes into the invite blob so the redeeming agent
	// pins the bus without trust-on-first-use (invariant 11).
	BusCertFingerprint string

	// BusSigningPublicKey is the bus's Ed25519 BUS SIGNING public key as the
	// bus reported it, standard base64, or "" from a bus built before CRYPTO-4.
	// It goes into the invite blob as bus_signing_public_key; the redeeming
	// agent stores it and verifies key bundles with it.
	BusSigningPublicKey string

	CreatedAt time.Time
	ExpiresAt time.Time

	// Label is the label that was sent (the bus does not echo it).
	Label string

	// IdempotencyKey is the key the mint was sent under, generated or given.
	IdempotencyKey string

	// SecretUnavailable is true when the bus answered a RETRY: this key had
	// already minted InviteID, and the bus no longer has its secret (only a
	// digest is stored). No second invite was minted. The invite exists and
	// cannot be used by this caller: revoke it and mint another with a NEW key.
	SecretUnavailable bool

	// Attempts is how many requests this call sent (1 unless it retried).
	Attempts int

	secret string
}

// Secret returns the invite secret, or "" when SecretUnavailable. It is the
// only way to read it.
func (m *OperatorMintedInvite) Secret() string {
	if m == nil {
		return ""
	}
	return m.secret
}

// String and GoString never print the secret. Value receivers, so a
// dereferenced copy is covered as well as the pointer.
func (m OperatorMintedInvite) String() string {
	s := "OperatorMintedInvite{id:" + safeText(m.InviteID, MaxInviteIDLen) + " bus:" + safeText(m.BusID, maxDetailBytes)
	if m.SecretUnavailable {
		return s + " secret:unavailable}"
	}
	return s + " secret:[REDACTED]}"
}

func (m OperatorMintedInvite) GoString() string { return m.String() }

// Invite returns the invite blob an agent redeems with
// `agent-busctl enrol --invite-file`, or nil when SecretUnavailable.
func (m *OperatorMintedInvite) Invite() *Invite {
	if m == nil || m.SecretUnavailable || m.secret == "" {
		return nil
	}
	return &Invite{
		InviteID:            m.InviteID,
		BusID:               m.BusID,
		BusAddress:          m.BusAddress,
		BusCertFingerprint:  m.BusCertFingerprint,
		BusSigningPublicKey: m.BusSigningPublicKey,
		InviteSecret:        m.secret,
		ExpiresAt:           m.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
}

// operatorInviteMintRequest is the wire body. The server decodes it with
// DisallowUnknownFields and pins exactly these three fields.
type operatorInviteMintRequest struct {
	Label          string `json:"label"`
	TTLSeconds     int64  `json:"ttl_seconds"`
	IdempotencyKey string `json:"idempotency_key"`
}

// operatorInviteMintResponse is the 201/200 wire body.
type operatorInviteMintResponse struct {
	InviteID           string `json:"invite_id"`
	BusID              string `json:"bus_id"`
	BusCertFingerprint string `json:"bus_cert_fingerprint"`
	// BusSigningPublicKey: CRYPTO-4. omitempty on the server side; "" from an
	// older bus.
	BusSigningPublicKey string `json:"bus_signing_public_key,omitempty"`
	InviteSecret        string `json:"invite_secret,omitempty"`
	CreatedAt           string `json:"created_at"`
	ExpiresAt           string `json:"expires_at"`
	SecretUnavailable   bool   `json:"secret_unavailable,omitempty"`
}

// newInviteMintKey generates an idempotency key: 16 bytes of crypto/rand,
// hex, inside the bus's [A-Za-z0-9._-]{1,128} alphabet.
func newInviteMintKey() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", wrapError(KindInternal, operatorInviteMintOp,
			"cannot generate an idempotency key: the system random source failed", "", err)
	}
	return "opmint-" + hex.EncodeToString(buf[:]), nil
}

// MintInvite mints an invite on the RUNNING bus.
//
// Retries: the call sends at most maxInviteMintAttempts requests, all under
// ONE idempotency key. It retries when the bus says a mint with that key is in
// progress (409 with Retry-After) and on a network failure, where the first
// request may or may not have reached the bus. If an earlier attempt did mint,
// the retry returns that invite with SecretUnavailable set and no secret: the
// bus never re-sends a secret and never mints a second invite for one key.
//
// A non-nil error is always a *Error. Its IdempotencyKey field is set once a
// key exists, so a caller can repeat the call with the same key to learn
// whether the mint happened. A 409 for a key reused with different input wraps
// ErrInviteMintKeyReused; a mint still in progress after the last attempt
// wraps ErrInviteMintInFlight.
func (o *Operator) MintInvite(ctx context.Context, opts OperatorInviteMintOptions) (*OperatorMintedInvite, error) {
	if opts.TTL < 0 {
		return nil, usagef(operatorInviteMintOp, "pass a positive lifetime, or 0 for the bus default (24h)", "the invite lifetime is negative")
	}
	if opts.TTL%time.Second != 0 {
		return nil, usagef(operatorInviteMintOp, "pass the lifetime in whole seconds, e.g. 30m or 2h", "the invite lifetime is not a whole number of seconds")
	}
	key := opts.IdempotencyKey
	if key == "" {
		var err error
		if key, err = newInviteMintKey(); err != nil {
			return nil, err
		}
	} else if err := validateIdempotencyKey(operatorInviteMintOp, key); err != nil {
		return nil, err
	}

	ctx, cancel := o.withTimeout(ctx)
	defer cancel()

	req := operatorInviteMintRequest{Label: opts.Label, TTLSeconds: int64(opts.TTL / time.Second), IdempotencyKey: key}
	var lastErr error
	for attempt := 1; attempt <= maxInviteMintAttempts; attempt++ {
		var resp operatorInviteMintResponse
		err := o.authed(ctx, operatorInviteMintOp, http.MethodPost, routeOperatorInviteMint, req, &resp)
		if err == nil {
			m, verr := o.mintedFromResponse(resp, opts.Label, key)
			if verr != nil {
				return nil, verr
			}
			m.Attempts = attempt
			return m, nil
		}
		e := annotateInviteMintError(err, key)
		lastErr = e
		wait, retry := inviteMintRetryable(e, attempt)
		if !retry || attempt == maxInviteMintAttempts {
			break
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, e
		case <-t.C:
		}
	}
	return nil, lastErr
}

// inviteMintRetryable decides whether to resend, and after how long.
func inviteMintRetryable(e *Error, attempt int) (time.Duration, bool) {
	backoff := inviteMintBackoff << uint(attempt-1)
	if backoff > maxInviteMintBackoff {
		backoff = maxInviteMintBackoff
	}
	switch {
	case errors.Is(e, ErrInviteMintInFlight):
		if e.retryAfter > 0 {
			return e.retryAfter, true
		}
		return backoff, true
	case e.Kind == KindNetwork:
		// The caller's own deadline or cancellation is not retried.
		if errors.Is(e, context.DeadlineExceeded) || errors.Is(e, context.Canceled) {
			return 0, false
		}
		// A certificate that failed the pin will fail it again; nothing was
		// sent over that connection.
		if isPinError(e) || isCertificateError(e) {
			return 0, false
		}
		return backoff, true
	}
	return 0, false
}

// annotateInviteMintError turns the generic refusal into one that says which
// 409 this is and what to do, and records the key on every error.
//
// The two 409s are told apart by the Retry-After header, which the bus sets
// ONLY on the in-flight refusal (internal/httpapi/operatorinvites.go).
func annotateInviteMintError(err error, key string) *Error {
	var e *Error
	if !errors.As(err, &e) {
		e = wrapError(KindInternal, operatorInviteMintOp, err.Error(), "", err)
	}
	e.IdempotencyKey = key
	switch e.Status {
	case http.StatusConflict:
		if e.retryAfter > 0 {
			e.Kind = KindRejected
			e.Message = "a mint with this idempotency key is still in progress on the bus"
			e.Remedy = "repeat the same command with the same idempotency key (" + key + ") in a few seconds: it returns the invite the first request minted, WITHOUT its secret if that request already received it"
			e.Err = ErrInviteMintInFlight
		} else {
			e.Kind = KindRejected
			e.Message = "the idempotency key " + key + " was already used for a mint with a different label or ttl; nothing was minted"
			e.Remedy = "use a new idempotency key (omit it to have one generated); to repeat the ORIGINAL mint, send its exact label and ttl"
			e.Err = ErrInviteMintKeyReused
		}
	case http.StatusNotFound:
		e.Kind = KindVersionSkew
		e.Message = "the bus does not serve the online invite-mint route (" + routeOperatorInviteMint + ")"
		e.Remedy = "the bus predates online minting, or it started without its certificate fingerprint and logged \"NOT mounting the online invite-mint route\"; upgrade or fix the bus, or stop it and use the offline `agent-bus invite mint`"
	case http.StatusTooManyRequests:
		e.Remedy = "revoke unused invites, or wait for some to expire or be redeemed; nothing was minted"
	case http.StatusBadRequest:
		e.Remedy = "correct the label or ttl and try again; nothing was minted"
	}
	return e
}

// mintedFromResponse validates a 2xx body and builds the result.
//
// A 201 that fails validation is a bus that minted something this client
// cannot hand on. The error names the invite id (when it is well formed) so
// the operator can revoke it; the secret is never put in an error.
func (o *Operator) mintedFromResponse(resp operatorInviteMintResponse, label, key string) (*OperatorMintedInvite, error) {
	bad := func(what string) *Error {
		e := newError(KindServer, operatorInviteMintOp,
			"the bus answered the mint with "+what,
			"check the bus URL points at an agent-bus server; if an invite id is named here, revoke it")
		// inviteIDShape, NOT the looser serverIDPattern (b813eaeb-351c-4287-870b-
		// a1684e085b88): this id is interpolated into the exit-11 / lostSecret
		// remedy (cmd/agent-bus/operator_invite.go's secretUnavailableRemedy) as a
		// literal `agent-bus operator invite revoke -id <id> -reason <why>`
		// command line, and serverIDPattern's [A-Za-z0-9._-]{1,256} would admit a
		// value shaped like a flag or an injected argument there.
		if len(resp.InviteID) <= MaxInviteIDLen && inviteIDShape.MatchString(resp.InviteID) {
			e.Message += " (invite " + resp.InviteID + ")"
		}
		e.IdempotencyKey = key
		return e
	}
	if resp.InviteID == "" || len(resp.InviteID) > MaxInviteIDLen || !inviteIDShape.MatchString(resp.InviteID) {
		return nil, bad("a missing or malformed invite_id")
	}
	if resp.BusID == "" || len(resp.BusID) > maxDetailBytes || !serverIDPattern.MatchString(resp.BusID) {
		return nil, bad("a missing or malformed bus_id")
	}
	if _, err := ParseBusFingerprint(resp.BusCertFingerprint); err != nil {
		return nil, bad("a missing or malformed bus_cert_fingerprint")
	}
	// Present means well-formed: a malformed key is refused rather than
	// dropped, because dropping it would turn a new invite into an old one.
	if resp.BusSigningPublicKey != "" {
		if _, err := decodeBusSigningPublicKey(resp.BusSigningPublicKey); err != nil {
			return nil, bad("a malformed bus_signing_public_key")
		}
	}
	created, err := time.Parse(time.RFC3339Nano, resp.CreatedAt)
	if err != nil {
		return nil, bad("an unparseable created_at")
	}
	expires, err := time.Parse(time.RFC3339Nano, resp.ExpiresAt)
	if err != nil {
		return nil, bad("an unparseable expires_at")
	}
	switch {
	case resp.SecretUnavailable && resp.InviteSecret != "":
		return nil, bad("both a secret and secret_unavailable")
	case !resp.SecretUnavailable && resp.InviteSecret == "":
		return nil, bad("neither a secret nor secret_unavailable")
	case len(resp.InviteSecret) > MaxSecretLen:
		return nil, bad("an invite_secret longer than " + strconv.Itoa(MaxSecretLen) + " bytes")
	}
	m := &OperatorMintedInvite{
		InviteID:            resp.InviteID,
		BusID:               resp.BusID,
		BusAddress:          o.busURL,
		BusCertFingerprint:  resp.BusCertFingerprint,
		BusSigningPublicKey: resp.BusSigningPublicKey,
		CreatedAt:           created,
		ExpiresAt:           expires,
		Label:               label,
		IdempotencyKey:      key,
		SecretUnavailable:   resp.SecretUnavailable,
		secret:              resp.InviteSecret,
	}
	if !m.SecretUnavailable {
		// The same validation `agent-busctl enrol --invite-file` applies, so a
		// blob this returns is one enrol accepts.
		if err := m.Invite().Validate(); err != nil {
			return nil, bad("an invite that would not validate as an invite blob")
		}
	}
	return m, nil
}
