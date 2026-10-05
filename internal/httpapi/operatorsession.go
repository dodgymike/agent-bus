package httpapi

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/buscert"
)

// The operator session plane on the wire (INVMINT-8): the authMiddleware
// operator arm, its context key, and the three handlers.
//
// The wire contract is pinned in the INVMINT-8 and INVMINT-9 task records and
// in CONTRACTS-HTTP.md. The client half (the CLI's operator session and
// `whoami`) is INVMINT-9 / INVMINT-10.

// operatorRefusal is the ONE body every operator-plane authentication refusal
// carries, on 401 and on 403 alike. The status code separates "this credential
// does not authenticate" (401) from "this connection's certificate is not the
// one the credential is bound to" (403), which matches the agent plane's split.
// The body adds nothing: unknown operator, revoked operator, wrong certificate,
// expired or pending session, bad signature and no certificate all read the
// same, so the body is not an oracle. The LOG gets the wrapped error.
const operatorRefusal = "operator credential refused"

// ctxKeyOperatorPrincipal is the context key for the OPERATOR principal. It is
// a different key from ctxKeyPrincipal, and it holds a different Go type
// (auth.OperatorPrincipal, never auth.Principal), so an agent handler reading
// PrincipalFromContext on an operator route finds nothing, and an operator
// handler reading OperatorPrincipalFromContext on an agent route finds nothing.
const ctxKeyOperatorPrincipal ctxKey = 4

// OperatorPrincipalFromContext returns the authenticated OPERATOR attached by
// authMiddleware's operator arm, and whether there was one.
//
// It is attached ONLY on an ACTION-class operator route, ONLY after
// auth.OperatorService.Authenticate accepted the bearer token over this
// connection's client certificate. It is never attached on an agent route and
// never on a handshake route. There is no conversion to or from
// auth.Principal, by design (see auth.OperatorPrincipal).
func OperatorPrincipalFromContext(ctx context.Context) (auth.OperatorPrincipal, bool) {
	if ctx == nil {
		return auth.OperatorPrincipal{}, false
	}
	p, ok := ctx.Value(ctxKeyOperatorPrincipal).(auth.OperatorPrincipal)
	return p, ok
}

// serveOperatorRoute is authMiddleware's OPERATOR ARM. authMiddleware calls it
// for a path mountOperatorRoute recorded, and for no other path.
//
// It NEVER calls the agent auth.Service: an agent token presented here is not
// looked up as an agent token, so it cannot authenticate, and no agent
// principal is ever attached. The agent arm, in turn, never consults the
// OperatorService. The two credentials are disjoint by construction, not by a
// check that could be forgotten.
//
// # WHY THIS DOES NOT TRIGGER THE PEER ARM'S REVERSAL CLAUSE
//
// The peer arm's comment says its invariant-11 narrowing reverses "the moment
// a BUS-SCOPED bearer credential exists -- one naming the peer bus rather than
// an agent". An operator token is a bearer credential, but it names an
// OPERATOR, not a peer bus, and it authorises nothing on a peer route (peer
// routes never reach this function). So its existence does not make the peer
// pair constructible, and the peer arm's narrowing is unchanged.
//
// # INVARIANT 11 IS APPLIED UNNARROWED HERE
//
// Every operator route requires a client certificate, and the fingerprint
// comes from the TLS connection state (WithClientCertificate, the same source
// enforceCertBinding uses), never from a header or body. On an ACTION route the
// token and the certificate must name the SAME operator
// (OperatorService.Authenticate takes the fingerprint as a required parameter).
//
// # INVARIANT 10: REFUSALS ONLY
//
// Nothing here disconnects. A merely buggy client reaches every refusal below
// (a stale token, a missing certificate), and the connection carries nobody
// else's traffic that a disconnect would protect.
func (s *Server) serveOperatorRoute(w http.ResponseWriter, r *http.Request, next http.Handler, class operatorRouteClass) {
	if s.operators == nil {
		// Unreachable: mountOperatorSurface mounts nothing without a service,
		// so no path is an operator route. Refused rather than assumed.
		s.log.Error("operator request refused: an operator route is mounted but this server has no operator service",
			"request_id", RequestIDFromContext(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	fp, present := ClientCertFingerprintFromContext(r.Context())
	if !present {
		// No certificate, or one outside its validity window
		// (WithClientCertificate drops those). Every operator route needs one.
		s.log.Info("operator request refused: no usable client certificate was presented, and every operator route requires one (invariant 11)",
			"request_id", RequestIDFromContext(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidRequest, operatorRefusal)
		return
	}

	if class == operatorRouteHandshake {
		// The handler makes the decision, through BeginSession or
		// CompleteSession, each of which takes this connection's fingerprint.
		// No principal of either kind is attached.
		next.ServeHTTP(w, r)
		return
	}

	if class != operatorRouteAction {
		// Unreachable: mountOperatorRoute refuses an unknown class.
		s.log.Error("operator request refused: the route has an unknown authentication class",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	token, err := bearerToken(r)
	if err != nil {
		s.log.Info("operator request refused: no usable bearer credential",
			"request_id", RequestIDFromContext(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"client_cert_sha256", fp.String(),
			"err", err,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidRequest, operatorRefusal)
		return
	}

	principal, err := s.operators.Authenticate(token, [32]byte(fp))
	if err != nil {
		// The token is never logged. err comes from internal/auth and names
		// operator ids and reasons, never the token.
		kv := []interface{}{
			"request_id", RequestIDFromContext(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"client_cert_sha256", fp.String(),
			"err", err,
		}
		if isOperatorCertError(err) {
			s.log.Warn("operator request refused: the operator token was presented over a client certificate that is not the one it is bound to (invariant 11)", kv...)
			s.writeJSON(w, r, http.StatusForbidden, ErrorResponse{Error: operatorRefusal})
			return
		}
		s.log.Info("operator request refused: the bearer token is not a live operator session", kv...)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	// Operator actions are attributable (invariant 6): every admitted operator
	// request names its operator at Info.
	s.log.Info("operator request authenticated",
		"request_id", RequestIDFromContext(r.Context()),
		"method", r.Method,
		"path", r.URL.Path,
		"operator_id", principal.OperatorID,
	)
	next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKeyOperatorPrincipal, principal)))
}

// isOperatorCertError reports whether err is a certificate cross-check failure
// (403) rather than a credential that does not authenticate (401).
func isOperatorCertError(err error) bool {
	return errors.Is(err, auth.ErrOperatorCertMismatch) ||
		errors.Is(err, auth.ErrOperatorCertUnknown) ||
		errors.Is(err, auth.ErrOperatorCertAmbiguous)
}

// OperatorSessionBeginRequestBody is the body of POST /v1/operator/session/begin.
type OperatorSessionBeginRequestBody struct {
	OperatorID string `json:"operator_id"`
}

// OperatorSessionBeginResponseBody is the 200 answer to
// POST /v1/operator/session/begin. Token is a live credential once completed.
type OperatorSessionBeginResponseBody struct {
	OperatorID         string `json:"operator_id"`
	Token              string `json:"token"`
	ChallengeExpiresAt string `json:"challenge_expires_at"`
}

// OperatorSessionCompleteRequestBody is the body of
// POST /v1/operator/session/complete. Signature is standard base64 of the
// Ed25519 signature over auth.OperatorSessionSigningContext + Token.
type OperatorSessionCompleteRequestBody struct {
	Token     string `json:"token"`
	Signature string `json:"signature"`
}

// OperatorSessionCompleteResponseBody is the 200 answer to
// POST /v1/operator/session/complete. It echoes no token.
type OperatorSessionCompleteResponseBody struct {
	OperatorID          string `json:"operator_id"`
	ExpiresAt           string `json:"expires_at"`
	LifetimeSeconds     int    `json:"lifetime_seconds"`
	RefreshAfterSeconds int    `json:"refresh_after_seconds"`
}

// OperatorWhoamiResponseBody is the 200 answer to GET /v1/operator/whoami.
type OperatorWhoamiResponseBody struct {
	OperatorID string `json:"operator_id"`
	ExpiresAt  string `json:"expires_at"`
}

// operatorConnFingerprint returns this connection's client-certificate
// fingerprint for a handshake handler. The operator arm already refused a
// request without one, so the false branch is unreachable; it is refused
// rather than assumed, because the zero value would be passed to internal/auth
// otherwise.
func (s *Server) operatorConnFingerprint(w http.ResponseWriter, r *http.Request) ([32]byte, bool) {
	fp, ok := ClientCertFingerprintFromContext(r.Context())
	if !ok {
		s.log.Error("operator handshake reached its handler without a client certificate; the operator arm should have refused it",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidRequest, operatorRefusal)
		return [32]byte{}, false
	}
	return [32]byte(fp), true
}

// operatorIDLogFields renders a CLIENT-SUPPLIED operator id for a log line: the
// id itself only if it is well-formed (a bounded, restricted alphabet),
// otherwise its length. The same rule as agentIDLogFields.
func operatorIDLogFields(id string) []interface{} {
	if !auth.IsOperatorID(id) {
		return []interface{}{"operator_id_len", len(id)}
	}
	return []interface{}{"operator_id", id}
}

// handleOperatorSessionBegin serves POST /v1/operator/session/begin.
func (s *Server) handleOperatorSessionBegin(w http.ResponseWriter, r *http.Request) {
	if !s.requirePOST(w, r) {
		return
	}
	var body OperatorSessionBeginRequestBody
	if !s.decodeAuthRequest(w, r, &body) {
		return
	}
	fp, ok := s.operatorConnFingerprint(w, r)
	if !ok {
		return
	}

	ch, err := s.operators.BeginSession(body.OperatorID, fp)
	if err != nil {
		s.writeOperatorAuthError(w, r, "operator session begin", err,
			append(operatorIDLogFields(body.OperatorID), "client_cert_sha256", fingerprintHex(fp))...)
		return
	}

	// No token in this line.
	s.log.Info("operator session challenge issued",
		"request_id", RequestIDFromContext(r.Context()),
		"operator_id", ch.OperatorID,
	)
	// The body carries a credential, so no cache may store it (the same reason
	// handleSessionBegin sets it).
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, r, http.StatusOK, OperatorSessionBeginResponseBody{
		OperatorID:         ch.OperatorID,
		Token:              ch.Token,
		ChallengeExpiresAt: formatInstant(ch.ChallengeExpiresAt),
	})
}

// handleOperatorSessionComplete serves POST /v1/operator/session/complete.
func (s *Server) handleOperatorSessionComplete(w http.ResponseWriter, r *http.Request) {
	if !s.requirePOST(w, r) {
		return
	}
	var body OperatorSessionCompleteRequestBody
	if !s.decodeAuthRequest(w, r, &body) {
		return
	}
	sig, ok := s.decodeBase64Field(w, r, "signature", body.Signature)
	if !ok {
		return
	}
	fp, ok := s.operatorConnFingerprint(w, r)
	if !ok {
		return
	}

	sess, err := s.operators.CompleteSession(body.Token, sig, fp)
	if err != nil {
		// Neither the token nor the signature is logged.
		s.writeOperatorAuthError(w, r, "operator session complete", err,
			"client_cert_sha256", fingerprintHex(fp))
		return
	}

	s.log.Info("operator session activated",
		"request_id", RequestIDFromContext(r.Context()),
		"operator_id", sess.OperatorID,
		"expires_at", formatInstant(sess.ExpiresAt),
	)
	s.writeJSON(w, r, http.StatusOK, OperatorSessionCompleteResponseBody{
		OperatorID:          sess.OperatorID,
		ExpiresAt:           formatInstant(sess.ExpiresAt),
		LifetimeSeconds:     int(auth.SessionLifetime / time.Second),
		RefreshAfterSeconds: int(auth.RefreshAfter() / time.Second),
	})
}

// handleOperatorWhoami serves GET /v1/operator/whoami: the operator the
// presented operator session names. It is the minimal ACTION-class route, and
// the connection check the CLI and TUI use.
func (s *Server) handleOperatorWhoami(w http.ResponseWriter, r *http.Request) {
	if !s.requireGET(w, r) {
		return
	}
	p, ok := OperatorPrincipalFromContext(r.Context())
	if !ok {
		// Unreachable: the operator arm attaches a principal before this
		// handler runs, or refuses.
		s.log.Error("operator whoami reached its handler without an operator principal",
			"request_id", RequestIDFromContext(r.Context()),
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}
	s.writeJSON(w, r, http.StatusOK, OperatorWhoamiResponseBody{
		OperatorID: p.OperatorID,
		ExpiresAt:  formatInstant(p.ExpiresAt),
	})
}

// writeOperatorAuthError maps an internal/auth operator-session error to the
// wire, by sentinel. The client gets operatorRefusal on 401 and 403; the log
// gets the wrapped error, which never contains a token.
func (s *Server) writeOperatorAuthError(w http.ResponseWriter, r *http.Request, op string, err error, logKV ...interface{}) {
	kv := append([]interface{}{
		"request_id", RequestIDFromContext(r.Context()),
		"op", op,
		"err", err,
	}, logKV...)

	switch {
	case errors.Is(err, auth.ErrOperatorChallengeCertMismatch):
		// INVMINT-13. Logged at Warn as the invariant 11 cross-check failure it
		// is, but ANSWERED exactly as an unknown token (same status, same
		// WWW-Authenticate, same body): a 403 here would tell a caller holding
		// someone else's pending token whether that operator is live (its
		// challenge still exists) or revoked (Revoke dropped it, so 401). This
		// case must stay ABOVE the 401 group below, which would also match it,
		// only so the log line names the reason.
		s.log.Warn("operator request refused: the challenge token was presented over a client certificate other than the one it was issued over (invariant 11); answered as an unknown token so the answer does not reveal the operator's state", kv...)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)

	case isOperatorCertError(err):
		s.log.Warn("operator request refused: this connection's client certificate is not the one the operator is bound to (invariant 11)", kv...)
		s.writeJSON(w, r, http.StatusForbidden, ErrorResponse{Error: operatorRefusal})

	case errors.Is(err, auth.ErrUnknownSession),
		errors.Is(err, auth.ErrUnknownOperator),
		errors.Is(err, auth.ErrOperatorRevoked),
		errors.Is(err, auth.ErrBadSignature):
		s.log.Info("operator request refused: the credential did not authenticate", kv...)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)

	case errors.Is(err, auth.ErrCapacity):
		w.Header().Set("Retry-After", capacityRetryAfterSeconds)
		s.log.Warn("operator request refused at a capacity limit", kv...)
		s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: "server at capacity, retry later"})

	default:
		// Includes ErrInvalidPublicKey: a registry record with a malformed key
		// is server state, not something the client did.
		s.log.Error("operator request failed", kv...)
		s.writeJSON(w, r, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
	}
}

// fingerprintHex renders a fingerprint for a log line, in the same spelling as
// buscert.Fingerprint.String.
func fingerprintHex(fp [32]byte) string {
	return buscert.Fingerprint(fp).String()
}
