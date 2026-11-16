package httpapi

import (
	"encoding/base64"
	"errors"
	"net/http"
	"time"
	"unicode/utf8"

	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/invite"
)

// RouteOperatorInviteMint mints an invite on the RUNNING bus (INVMINT-3).
// ACTION class on the operator plane: bearer operator token AND the client
// certificate it is bound to (operatormount.go). An agent credential never
// reaches the handler.
//
// # WHY THE PATH IS NOT /v1/mint
//
// /v1/mint (RouteMint, messages.go) already exists and is MESSAGE-ID minting:
// an agent reserving a message id and sequence before /v1/send, authenticated
// as an AGENT, with its own idempotency semantics (hub.MintRequest). It has
// nothing to do with invites. Reusing or extending it would put an operator
// action behind agent authentication. This route is under /v1/operator/ so the
// path itself says which principal it belongs to.
//
// # WHY THE RUNNING BUS DOES THIS
//
// The running bus holds the data directory's exclusive lock and owns the WAL.
// The offline `agent-bus invite mint` needs the bus STOPPED because two
// processes appending to one log would corrupt it. This route appends through
// the same invite.Store and the same two-phase write path the bus already
// holds.
const RouteOperatorInviteMint = "/v1/operator/invites/mint"

// MaxOperatorInviteMintRequestBytes bounds the request body. The largest
// legitimate body is a 128-byte label and a 128-byte key, each JSON-escaped at
// worst 6 bytes per input byte, plus the field names: about 1.6 KiB. 4 KiB
// leaves room for whitespace without letting a caller stream into the decoder.
const MaxOperatorInviteMintRequestBytes = 4 << 10

// OperatorInviteMintRequest is the body of POST /v1/operator/invites/mint.
//
// IT HAS EXACTLY THREE FIELDS AND MUST NOT GAIN AN ID OR A SECRET (invariant
// 1). The server mints the invite id and the invite secret from crypto/rand;
// there is no field here that could carry, seed or influence either, and no
// map, json.RawMessage or interface{} field that could smuggle one.
// decodeJSONRequest rejects unknown fields, so a client cannot probe for one
// either. TestInviteMintRouteRequestFieldSetIsPinned pins this field set;
// editing that test is a GUARD change and the security gate is mandatory.
type OperatorInviteMintRequest struct {
	// Label is an optional operator note, at most invite.MaxLabelLen bytes of
	// valid UTF-8 with no control characters. It is recorded with the invite
	// and never shown to whoever redeems it.
	Label string `json:"label"`

	// TTLSeconds is the requested lifetime in seconds. 0 or absent means the
	// default (invite.DefaultTTL). Negative, or above invite.MaxTTL, is 400:
	// refused, never clamped.
	TTLSeconds int64 `json:"ttl_seconds"`

	// IdempotencyKey is REQUIRED (invariant 10), validated by idem.ValidateKey,
	// and scoped to the authenticated operator. Only its digest is stored.
	IdempotencyKey string `json:"idempotency_key"`
}

// OperatorInviteMintResponse is the 201/200 body. Its field names are those of
// `agent-bus invite mint --json` (cmd/agent-bus/invite.go inviteBlob), so a
// client can assemble the same invite blob `agent-busctl enrol` accepts,
// adding bus_address from the URL it dialled.
type OperatorInviteMintResponse struct {
	InviteID           string `json:"invite_id"`
	BusID              string `json:"bus_id"`
	BusCertFingerprint string `json:"bus_cert_fingerprint"`

	// BusSigningPublicKey is this bus's Ed25519 BUS SIGNING public key,
	// standard padded base64 (44 characters) — the key a client verifies
	// GET /v1/keys/bundle attestations with (CRYPTO-4). It travels in the
	// invite so the invite stays the client's only trust anchor (user
	// decision 2026-11-16). omitempty: absent when the server was built
	// without Options.KeyBundles.
	BusSigningPublicKey string `json:"bus_signing_public_key,omitempty"`

	// InviteSecret is the PLAINTEXT BEARER CREDENTIAL, present ONLY on the
	// response that minted it (201). It is never logged and never stored; only
	// its digest is durable.
	InviteSecret string `json:"invite_secret,omitempty"`

	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`

	// SecretUnavailable is true on a RETRY (same idempotency key, same
	// payload): the response names the ORIGINAL invite and carries no secret,
	// because the bus no longer has it. No second invite was minted. An
	// operator who lost the first response revokes this invite and mints
	// another with a new key (DECISIONS.md 2026-10-04, INVMINT-3).
	SecretUnavailable bool `json:"secret_unavailable,omitempty"`
}

// Fixed refusal bodies. None of them quotes the request, and none can contain
// a secret.
const (
	inviteMintBadLabel     = "label must be at most 128 bytes of UTF-8 with no control characters"
	inviteMintBadTTL       = "ttl_seconds must be 0 (default) or a positive number of seconds no greater than the maximum invite lifetime"
	inviteMintBadKey       = "idempotency_key is required: 1-128 bytes of [A-Za-z0-9_.-]"
	inviteMintKeyReuse     = "idempotency_key was already used for a mint with a different label or ttl_seconds"
	inviteMintInFlight     = "a mint with this idempotency_key is in progress; retry"
	inviteMintWithdrawn    = "the invite this idempotency_key minted was withdrawn when the bus started; mint with a new idempotency_key"
	inviteMintOpenCapacity = "too many open invites; revoke unused invites or wait for some to expire or be redeemed"
	inviteMintTableFull    = "the invite table is full, retry later"
)

// mountOperatorInvites registers the online invite-mint route, or nothing.
//
// It mounts only when ALL of these hold: an operator service (who may mint), an
// invite store (where the invite goes), and the bus certificate fingerprint
// (what the blob pins). Without the fingerprint the route would hand out a blob
// the redeeming agent could not pin, so the route is left unmounted and the
// omission is logged at ERROR rather than served degraded.
func (s *Server) mountOperatorInvites(mux *http.ServeMux) {
	if s.operators == nil || s.invites == nil {
		return
	}
	if s.busCertFingerprint == (buscert.Fingerprint{}) {
		s.log.Error("NOT mounting the online invite-mint route: the server was built without the bus certificate fingerprint, so a minted invite blob would carry nothing to pin (invariant 11)",
			"route", RouteOperatorInviteMint,
			"remedy", "set httpapi.Options.BusCertFingerprint from the bus certificate material",
		)
		return
	}
	s.mountOperatorRoute(mux, RouteOperatorInviteMint, operatorRouteAction, s.handleOperatorInviteMint)
}

// handleOperatorInviteMint serves POST /v1/operator/invites/mint.
//
// Durability: invite.Store.MintOnline returns only after the record is
// prepared, committed and fsynced (invariant 4), so the 201 is never written
// for an invite the bus could lose.
func (s *Server) handleOperatorInviteMint(w http.ResponseWriter, r *http.Request) {
	// Set FIRST, so every response from this route -- the secret-bearing 201
	// and every refusal -- is marked uncacheable.
	w.Header().Set("Cache-Control", "no-store")

	if !s.requirePOST(w, r) {
		return
	}
	p, ok := OperatorPrincipalFromContext(r.Context())
	if !ok {
		// Unreachable: the operator arm attaches a principal or refuses.
		s.log.Error("operator invite mint reached its handler without an operator principal",
			"request_id", RequestIDFromContext(r.Context()),
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	var body OperatorInviteMintRequest
	if !s.decodeJSONRequest(w, r, &body, MaxOperatorInviteMintRequestBytes) {
		return
	}
	if err := idem.ValidateKey(body.IdempotencyKey); err != nil {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: inviteMintBadKey})
		return
	}
	logKV := []interface{}{
		"request_id", RequestIDFromContext(r.Context()),
		"operator_id", p.OperatorID,
	}
	keyDigest := invite.MintKeyDigest(p.OperatorID, body.IdempotencyKey)
	payloadDigest := invite.MintPayloadDigest(body.Label, body.TTLSeconds)

	var minted invite.Minted
	var err error
	// Bounded BEFORE the multiplication so it cannot overflow. The store
	// applies its own (possibly lower) configured maximum after this.
	labelOK := validInviteLabel(body.Label)
	ttlOK := body.TTLSeconds >= 0 && body.TTLSeconds <= int64(invite.MaxTTL/time.Second)
	if !labelOK || !ttlOK {
		// A request this route's limits reject may still be the RETRY of a
		// mint that was valid under the limits in force when it was made
		// (INVMINT-3-FU-RETRY-BEFORE-VALIDATE, invariant 10). Look the key up
		// first; only a miss is refused 400. The lookup mints and writes
		// nothing, and the digests need no multiplication.
		var found bool
		minted, found, err = s.invites.ReplayMint(keyDigest, payloadDigest)
		if !found && err == nil {
			if !labelOK {
				s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: inviteMintBadLabel})
			} else {
				s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: inviteMintBadTTL})
			}
			return
		}
	} else {
		minted, err = s.invites.MintOnline(invite.MintRequest{
			Label: body.Label,
			TTL:   time.Duration(body.TTLSeconds) * time.Second,
			// Server-set from the authenticated principal, never from the body.
			MintedBy:          p.OperatorID,
			IdempotencyDigest: keyDigest,
			PayloadDigest:     payloadDigest,
		}, invite.MaxOpenInvites)
	}
	if err != nil {
		// The error text never contains the secret (Mint never puts it in an
		// error) or the idempotency key, and it is never sent to the client.
		logKV = append(logKV, "err", err)
		switch {
		case errors.Is(err, invite.ErrKeyReuse):
			// Invariant 10: rejected and logged, NOT disconnected. The key is
			// the operator's own, so this is most likely a client that lost
			// track of its keys.
			s.log.Warn("online invite mint refused: idempotency key reused with a different payload", logKV...)
			s.writeJSON(w, r, http.StatusConflict, ErrorResponse{Error: inviteMintKeyReuse})
		case errors.Is(err, invite.ErrMintWithdrawn):
			// One key, one invite (invariant 10): the key's invite was
			// withdrawn at replay, and a second invite is not minted under it.
			// Not a disconnect.
			s.log.Warn("online invite mint refused: the idempotency key's invite was withdrawn at replay", logKV...)
			s.writeJSON(w, r, http.StatusConflict, ErrorResponse{Error: inviteMintWithdrawn})
		case errors.Is(err, invite.ErrMintInFlight):
			w.Header().Set("Retry-After", "1")
			s.log.Info("online invite mint refused: the same idempotency key is in flight", logKV...)
			s.writeJSON(w, r, http.StatusConflict, ErrorResponse{Error: inviteMintInFlight})
		case errors.Is(err, invite.ErrOpenCapacity):
			s.log.Warn("online invite mint refused at the open-invite cap", append(logKV, "max_open_invites", invite.MaxOpenInvites)...)
			s.writeJSON(w, r, http.StatusTooManyRequests, ErrorResponse{Error: inviteMintOpenCapacity})
		case errors.Is(err, invite.ErrCapacity):
			w.Header().Set("Retry-After", capacityRetryAfterSeconds)
			s.log.Warn("online invite mint refused: the invite table is full", logKV...)
			s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: inviteMintTableFull})
		case errors.Is(err, invite.ErrInvalidTTL):
			s.log.Info("online invite mint refused: lifetime out of range", logKV...)
			s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: inviteMintBadTTL})
		default:
			// Includes a failed durable write: NOTHING was acknowledged, and
			// the secret generated for it was never returned.
			s.log.Error("online invite mint failed", logKV...)
			s.writeJSON(w, r, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		}
		return
	}

	resp := OperatorInviteMintResponse{
		InviteID:           minted.ID,
		BusID:              minted.BusID,
		BusCertFingerprint: s.busCertFingerprint.String(),
		CreatedAt:          formatInstant(minted.CreatedAt),
		ExpiresAt:          formatInstant(minted.ExpiresAt),
	}
	if pub := s.busSigningPublicKey(); pub != nil {
		resp.BusSigningPublicKey = base64.StdEncoding.EncodeToString(pub)
	}
	status := http.StatusCreated
	if minted.Replayed {
		resp.SecretUnavailable = true
		status = http.StatusOK
	} else {
		resp.InviteSecret = minted.Secret
	}
	// The invite id is a name and is safe to log; the secret is not logged.
	s.log.Info("online invite mint",
		append(logKV, "invite_id", minted.ID, "expires_at", resp.ExpiresAt, "replayed", minted.Replayed)...)
	s.writeJSON(w, r, status, resp)
}

// validInviteLabel reports whether a label may be recorded: within
// invite.MaxLabelLen bytes, valid UTF-8, and free of control characters (it is
// operator text that ends up in a log and on a terminal).
func validInviteLabel(l string) bool {
	if len(l) > invite.MaxLabelLen || !utf8.ValidString(l) {
		return false
	}
	for _, c := range l {
		if c < 0x20 || c == 0x7f || (c >= 0x80 && c < 0xa0) {
			return false
		}
	}
	return true
}
