package httpapi

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/dodgymike/agent-bus/internal/auth"
)

// MaxBearerTokenLen bounds an inbound bearer token before anything is done
// with it.
//
// A real token is 43 characters: base64.RawURLEncoding of the 32 random bytes
// internal/auth mints. 512 is two orders of magnitude of headroom and still
// finite, which is the whole point -- an unauthenticated caller must not be
// able to push an unbounded string into the token-hashing path on every
// request.
const MaxBearerTokenLen = 512

// unauthenticatedRoutes is the EXPLICIT allow-list of paths that may be served
// without a credential. Everything not in this map requires a bearer token:
// the middleware is DEFAULT-DENY, so a route added tomorrow is authenticated
// the moment it is registered and nobody has to remember to protect it.
//
// Six entries, and each one has to earn its place (invariant 3):
//
//   - "/healthz" -- liveness. A load balancer, an orchestrator's probe and a
//     `docker compose` healthcheck all call it before any agent exists, and it
//     returns no state whatsoever.
//   - "/v1/info" -- pre-enrolment discovery. An agent needs the bus id and
//     version to decide whether to enrol at all; the payload is deliberately
//     kept to bus id, version, uptime and the constant discovery path for
//     exactly this reason.
//   - RouteDiscovery -- the protocol document, and the reason it is anonymous
//     is circular in the way that makes it necessary: it is HOW A CALLER
//     HOLDING ONLY A URL LEARNS TO ENROL, so requiring the credential it
//     explains would make it unreachable by everyone who needs it. It is safe
//     to hand out because it carries no bus state at all -- it is a static,
//     compile-time constant document plus the bus id that "/v1/info" already
//     serves to the same caller. In particular its endpoint list is NOT
//     derived from the registered routes, so it does not disclose which
//     optional surfaces this build serves. See discovery.go.
//   - RouteEnroll -- this is where an identity is created. There is by
//     definition no credential yet.
//   - RouteSessionBegin -- called with NO SESSION AT ALL. It is the request
//     that asks the server for a token to sign.
//   - RouteSessionComplete -- subtler, and the one that looks skippable. The
//     caller does hold a token here, but it is a PENDING one, and
//     auth.Service.Authenticate rejects a pending session exactly like an
//     unknown one. So a bearer requirement on this route could only ever be
//     satisfied by the very credential the call exists to create: it would be
//     unsatisfiable, not strict. Authentication on this route is the Ed25519
//     signature over the server-chosen token, which handleSessionComplete
//     verifies; the token in the body is not a credential until it succeeds.
//
// THE /v1/peer/ ROUTES DO NOT BELONG HERE AND MUST NEVER BE ADDED (RELAY-20).
// They ARE authenticated -- by the TLS client certificate, through
// RequirePeerPrincipal -- so adding one would not be documenting an existing
// exemption, it would CREATE an ungated federation ingress: an anonymous POST in
// front of our roster, our routing table and our relay ingest. authMiddleware
// handles them through s.isPeerRoute, whose membership is derived from the mount
// rather than declared here, and mountPeerRoute REFUSES to register a pattern
// that appears in this map.
//
// THE /v1/operator/ ROUTES DO NOT BELONG HERE EITHER (INVMINT-8), for the same
// reason: they are authenticated by the operator's TLS client certificate and,
// on action routes, an operator session token. authMiddleware handles them
// through s.operatorRoute, whose membership only mountOperatorRoute writes, and
// mountOperatorRoute REFUSES a pattern that appears in this map.
//
// Matching is EXACT string equality against r.URL.Path -- no prefix match, no
// path cleaning, no normalisation, no trailing-slash tolerance. That is
// deliberate and fail-closed: any non-canonical spelling ("//healthz",
// "/healthz/", "/v1/enroll/../x") simply is not on this list, so it requires a
// credential. The failure mode of being strict here is a 401 on a
// misspelled-but-harmless probe; the failure mode of being lenient is a
// normalisation mismatch between this check and the mux, which is how
// allow-list bypasses are built.
var unauthenticatedRoutes = map[string]struct{}{
	"/healthz":           {},
	"/v1/info":           {},
	RouteDiscovery:       {},
	RouteEnroll:          {},
	RouteSessionBegin:    {},
	RouteSessionComplete: {},
}

// UnauthenticatedRoutes returns the paths served without a credential, sorted.
//
// It returns a COPY: the real allow-list is the security boundary of this
// server and no caller, test or documentation generator gets a handle on it
// that could mutate it.
func UnauthenticatedRoutes() []string {
	out := make([]string, 0, len(unauthenticatedRoutes))
	for p := range unauthenticatedRoutes {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// IsUnauthenticatedRoute reports whether path is served without a credential.
// The comparison is exact; see unauthenticatedRoutes.
func IsUnauthenticatedRoute(path string) bool {
	_, ok := unauthenticatedRoutes[path]
	return ok
}

const ctxKeyPrincipal ctxKey = 1

// PrincipalFromContext returns the authenticated identity attached by
// authMiddleware, and whether there was one.
//
// The principal is placed in the context ONLY by authMiddleware, and ONLY
// after auth.Service.Authenticate returned it. A downstream handler may
// therefore treat it as the authenticated subject of the request, and must
// NEVER take an identity from a header, a query parameter or a request body:
// those are client-supplied claims (invariant 1 -- the server is authoritative
// on every id).
//
// A handler on an allow-listed route gets ok == false, because no principal is
// attached there. That is not an error condition, it is the definition of an
// unauthenticated route.
func PrincipalFromContext(ctx context.Context) (auth.Principal, bool) {
	if ctx == nil {
		return auth.Principal{}, false
	}
	p, ok := ctx.Value(ctxKeyPrincipal).(auth.Principal)
	return p, ok
}

// AgentIDFromContext returns the fully-qualified `<bus-id>.<agent-id>` of the
// authenticated caller (invariant 2), or "" when the request carried no
// principal. See PrincipalFromContext for why this, and nothing else, is the
// subject a handler may act on.
func AgentIDFromContext(ctx context.Context) string {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return ""
	}
	return p.AgentID
}

// errNoAuthHeader and errMalformedAuthHeader separate the two client mistakes
// that deserve different WWW-Authenticate hints: nothing was presented at all,
// versus something was presented that is not a well-formed bearer credential.
// Neither distinguishes anything about a token's VALIDITY -- that is
// Authenticate's job and its outcome is never described to the client.
var (
	errNoAuthHeader        = errors.New("httpapi: no Authorization header")
	errMalformedAuthHeader = errors.New("httpapi: malformed Authorization header")
)

// bearerToken extracts the token from an Authorization header, strictly.
//
// Every rule here is fail-closed, and the function does no I/O and touches no
// state so it can be unit-tested on its own:
//
//   - EXACTLY ONE Authorization header. Zero is "missing"; two or more is
//     malformed and rejected outright rather than resolved by picking one. A
//     proxy in front of us could have produced the duplicate, and choosing
//     which of two credentials to honour is precisely the ambiguity an
//     attacker uses to make the front and back halves of a stack disagree.
//   - Split on the FIRST space; the scheme must be "Bearer" case-insensitively
//     (RFC 7235 makes the scheme case-insensitive), and the remainder must be
//     non-empty and contain no further space.
//   - The length is bounded BEFORE the value is used for anything.
//   - The remainder must be base64url alphabet only, matching what
//     internal/auth mints with base64.RawURLEncoding.
//
// That last check is a cheap SYNTACTIC filter that keeps obviously-forged
// input out of the hashing path. It is emphatically NOT the authentication
// decision: a string can pass every rule here and still be a token this server
// never issued. auth.Service.Authenticate makes the decision, always.
func bearerToken(r *http.Request) (string, error) {
	vals := r.Header.Values("Authorization")
	switch len(vals) {
	case 0:
		return "", errNoAuthHeader
	case 1:
	default:
		return "", errMalformedAuthHeader
	}

	scheme, rest, found := cutFirstSpace(vals[0])
	if !found || !strings.EqualFold(scheme, "Bearer") {
		return "", errMalformedAuthHeader
	}
	if rest == "" || strings.IndexByte(rest, ' ') >= 0 {
		return "", errMalformedAuthHeader
	}
	if len(rest) > MaxBearerTokenLen {
		return "", errMalformedAuthHeader
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_':
		default:
			return "", errMalformedAuthHeader
		}
	}
	return rest, nil
}

// cutFirstSpace splits s at its first space. It is strings.Cut, which this
// module's Go version (1.19) has, spelled out locally only so the split point
// -- the FIRST space, never the last -- is stated where it is relied on.
func cutFirstSpace(s string) (before, after string, found bool) {
	i := strings.IndexByte(s, ' ')
	if i < 0 {
		return s, "", false
	}
	return s[:i], s[i+1:], true
}

// WWW-Authenticate values for the two 401 shapes. The error codes are RFC 6750
// vocabulary: invalid_request for a credential that was absent or not
// well-formed, invalid_token for one that was well-formed and did not
// authenticate. That distinction is about the SHAPE of the request, which the
// client already knows, and reveals nothing about server state.
const (
	wwwAuthenticateInvalidRequest = `Bearer realm="agent-bus", error="invalid_request"`
	wwwAuthenticateInvalidToken   = `Bearer realm="agent-bus", error="invalid_token"`
)

// authMiddleware enforces invariant 3 across the WHOLE mux: every request is
// authenticated unless its exact path is on unauthenticatedRoutes.
//
// It is a METHOD rather than a free function so a 401 from here is written by
// s.writeJSON and carries the same ErrorResponse shape, Content-Type and
// nosniff header as every other error this server emits -- a client parses one
// error format, not two -- and so refusals land in s.log.
//
// Three things it deliberately does NOT do:
//
//   - It does not parse, decode or verify the token. Tokens are opaque
//     server-side handles (DECISIONS.md, 2026-08-02), not signed claims.
//   - It does not CACHE the result. Every request resolves against live
//     session state, which is what keeps invariant 3's choice real: tokens
//     are opaque server-side handles rather than signed claims PRECISELY so
//     they can be revoked before they expire, and a cache would hand back a
//     window of its own TTL in which a revoked credential still works.
//     But note the scope: "every request" is not "every moment". This
//     function runs at ADMISSION only. The one handler that parks for
//     messages, handleWait, re-runs the same decision itself
//     (reauthorizeInFlight) immediately before it answers; see KNOWN
//     COVERAGE BOUNDARIES (2) below for what that does and does not cover.
//   - It never logs, echoes or otherwise records the token -- not truncated,
//     not hashed, not in an error string. The only value that ever leaves this
//     function is the resulting agent id.
//
// The client-facing 401 body is deliberately identical for "no such session",
// "expired" and "pending". Telling those apart is an enumeration oracle: it
// would let a caller probe which handles exist. The LOG gets the wrapped error
// from internal/auth, which names the reason precisely.
//
// KNOWN COVERAGE BOUNDARIES, verified rather than assumed. There are two, and
// they are different in kind: (1) is a request this function never sees, (2) is
// a request it sees exactly once and then stops watching.
//
// (1) SPATIAL -- `OPTIONS *` never reaches the mux (security audit,
// 2026-08-02). This covers the mux, and the mux is everything this package
// serves -- but ONE request never reaches it. Go's net/http answers
// `OPTIONS * HTTP/1.1` itself, in serverHandler.ServeHTTP, with
// globalOptionsHandler: a bare 200 and Content-Length: 0, before the
// application handler runs at all. It exposes no application data, no route
// list and no state, so it is a curiosity rather than a hole -- but it is NOT
// authenticated by this function and nothing here can make it so.
// http.Server.DisableGeneralOptionsHandler, which would turn it off, is
// go1.20+ and this module is pinned at go1.19 (see go.mod). Written down so
// the next person to audit the 401 surface does not spend an afternoon
// rediscovering it.
//
// (2) TEMPORAL -- an admitted request outlives the check that admitted it
// (external security review, 2026-08-08, F8/S8b). This function is a gate, not
// a supervisor: it runs ONCE, at admission. That is invisible for a handler
// returning in microseconds and matters for one that parks.
//
// For GET /v1/wait (handleWait, messages.go) this is CLOSED by
// AUTH-2-FU-POLLEXPIRY (03d7ca66-110e-4560-803e-1a7825d1accc). handleWait does
// two things this function cannot:
//
//   - It caps the park at min(poll timeout, time until principal.ExpiresAt),
//     so a poll never stays parked past its session's end.
//   - Immediately before it answers -- with messages or with a timeout -- it
//     calls reauthorizeInFlight, which re-runs THIS function's decision against
//     live state: the bearer token must still authenticate, must still name the
//     same agent, and enforceCertBinding must still pass for the connection's
//     certificate. A session dropped while parked (leave, expiry, revocation)
//     gets the same 401 this function writes; a binding that changed under the
//     connection gets the same 403. Nothing is delivered and the client's
//     cursor is not advanced, so the messages stay in the store for a poll that
//     re-authenticates.
//
// What remains. The re-check and the response write are not atomic, so a
// revoke landing between them still delivers that one batch -- a window of
// microseconds, not a poll timeout. GET /v1/liveness/wait re-authenticates the
// session before every answer (LIVE-6) but does not re-run enforceCertBinding.
// Re-polling never chains past a revoke: neither route is on
// unauthenticatedRoutes, so the next poll is refused here. hub.MaxWaitersPerAgent
// is 1, so an agent has at most one parked /v1/wait at a time.
func (s *Server) authMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if IsUnauthenticatedRoute(r.URL.Path) {
			// No principal is attached here, on purpose: a handler on an
			// unauthenticated route must never see one, so it cannot come to
			// depend on an identity that is not always present.
			next.ServeHTTP(w, r)
			return
		}

		// A REGISTERED PEER-BUS ROUTE IS AUTHENTICATED BY A DIFFERENT
		// AUTHENTICATOR, NOT BY NONE (RELAY-20). This is NOT the allow-list
		// above wearing a second name, and the difference is the whole point:
		//
		//   - the allow-list means "served with NO credential at all";
		//   - this means "served with a credential this function cannot read".
		//
		// WHY THE BEARER PATH IS SKIPPED, AND IT IS NOT BECAUSE A TOKEN COULD
		// NEVER BE PRESENTED HERE. An earlier version of this comment argued
		// that a peer bus is not an enrolled agent, cannot obtain a session
		// token at all, and that a bearer requirement would therefore be
		// unsatisfiable -- the same shape as /v1/session/complete on the
		// allow-list above. THAT PREMISE IS FALSE. A security gate refuted it
		// (DECISIONS.md, 2026-08-14, the FEDERATION AMENDMENT's ruling (i) --
		// NOT the 2026-08-08 FEDERATION section, whose rulings stop at (f)) and
		// peerprincipal.go says so in terms: enrolment is open to a peer bus
		// like any other client, so a peer bus is ALSO an enrolled principal on
		// the buses it peers with, and a peer request may well arrive carrying a
		// valid session token that authMiddleware could authenticate.
		//
		// The true reason is CONFLATION, and it is the stronger objection: A
		// SESSION TOKEN NAMES AN AGENT. Requiring one on a peer route would let
		// an AGENT credential authorise a BUS-scoped route -- one principal
		// accepted as the other, which is the confusion invariant 11 exists to
		// prevent. A bearer requirement here would be SATISFIABLE AND WRONG,
		// which is why the token is not consulted at all rather than consulted
		// and found missing. Its credential is the TLS client certificate, and
		// the decision belongs to RequirePeerPrincipal, which is fail-closed: no
		// resolver, no TLS, no certificate, an out-of-date leaf, an unknown
		// fingerprint, a withdrawn binding or an ambiguous one all refuse.
		//
		// AND SAY THE REST OF IT, because the sentence above is the half that
		// flatters us. Invariant 11's cross-check clause is about a MISMATCHED
		// PAIR -- a session token presented over a certificate belonging to a
		// DIFFERENT AGENT -- and on this surface there is no pair at all: the
		// certificate alone authorises. Ruling (i) records that as a NAMED
		// NARROWING of invariant 11, not as compliance with it, and the cost is
		// real: a peer's authority has no online revocation (withdrawal is an
		// offline operator action needing a restart) and nothing caps a peer
		// certificate's NotAfter. Do not read this arm as "invariant 11 is fully
		// honoured on peer routes". It is narrowed here, deliberately, and the
		// narrowing REVERSES the moment a BUS-SCOPED bearer credential exists --
		// one naming the peer bus rather than an agent -- at which point the
		// pair becomes constructible and the clause applies unnarrowed.
		//
		// SO DO NOT READ THIS AS "LIKE /v1/session/complete, ONLY MORE SO", AND
		// DO NOT EXTEND IT BY ADDING A PEER PATH TO unauthenticatedRoutes. The
		// allow-list means NO credential; this means a credential this function
		// cannot read. The false premise argued for exactly that extension --
		// the one thing two separate guards exist to prevent -- which is why it
		// is corrected here rather than merely deleted.
		//
		// WHAT MAKES THIS SAFE IS THAT MEMBERSHIP IS DERIVED, NOT DECLARED.
		// s.peerRoutes is written by exactly one function -- mountPeerRoute --
		// which in the same breath wraps the handler in RequirePeerPrincipal.
		// There is no way to add a path here without gating it, which is
		// precisely the property a hand-maintained second allow-list could not
		// offer. The set is also empty on every build that does not federate.
		//
		// The peer gate REMOVES any agent principal rather than merely ignoring
		// it, so a session token can never be read as a peer-bus credential
		// downstream; see peerprincipal.go.
		if s.isPeerRoute(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		// A REGISTERED OPERATOR ROUTE IS AUTHENTICATED BY THE OPERATOR ARM
		// (INVMINT-8), and it runs BEFORE the agent bearer path so that an
		// operator path NEVER reaches s.auth.Authenticate and never gets an
		// agent principal. Like the peer set, membership is DERIVED: only
		// mountOperatorRoute writes s.operatorRoutes, and it refuses any path
		// on the allow-list above or in s.peerRoutes. An operator token names
		// an OPERATOR, not a peer bus, so it does not trigger the peer arm's
		// reversal clause; serveOperatorRoute says why. The agent arm below
		// never consults the OperatorService, so an operator token presented
		// on an agent route is simply an unknown agent token: 401.
		if class, ok := s.operatorRoute(r.URL.Path); ok {
			s.serveOperatorRoute(w, r, next, class)
			return
		}

		if s.auth == nil {
			// A server built without an auth service can authenticate nobody,
			// so it serves the allow-list and nothing else. Warn, not Debug:
			// this is an operator misconfiguration, and every agent-facing
			// route answering 401 is worth one line per request to explain.
			s.log.Warn("request refused: this server was built without an auth service, so only the unauthenticated routes are served",
				"request_id", RequestIDFromContext(r.Context()),
				"method", r.Method,
				"path", r.URL.Path,
			)
			s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "authentication required")
			return
		}

		token, err := bearerToken(r)
		if err != nil {
			s.log.Debug("request refused: no usable bearer credential",
				"request_id", RequestIDFromContext(r.Context()),
				"method", r.Method,
				"path", r.URL.Path,
				"err", err,
			)
			s.writeUnauthorized(w, r, wwwAuthenticateInvalidRequest, "authentication required")
			return
		}

		principal, err := s.auth.Authenticate(token)
		if err != nil {
			// Info, not Debug: a well-formed token that does not authenticate
			// is either a stale client or someone guessing, and an operator
			// should see the second by default. The wrapped error says which
			// of unknown/pending/expired it was; the client is told none of it.
			s.log.Info("request refused: bearer token did not authenticate",
				"request_id", RequestIDFromContext(r.Context()),
				"method", r.Method,
				"path", r.URL.Path,
				"err", err,
			)
			s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "invalid or expired credential")
			return
		}

		// INVARIANT 11'S CROSS-CHECK, BEFORE THE PRINCIPAL IS ATTACHED
		// (MTLS-CROSSCHECK). The token has authenticated; that proves possession
		// of a bearer credential and nothing about which CONNECTION it arrived
		// over. This is where the two mechanisms meet: a token presented over a
		// client certificate belonging to a different agent is refused, and an
		// agent that HAS a binding must present a matching certificate. It runs
		// BEFORE the context is enriched so that no downstream handler can ever
		// see a principal the cross-check did not accept.
		//
		// principal.AgentID is SERVER-MINTED -- it comes out of the roster via
		// Authenticate, never from the request -- so agentIDLogFields will always
		// take its valid branch on this call site. It is routed through the helper
		// anyway because the other two call sites are not so lucky and one shared
		// gate must be safe for the worst of them.
		if !s.enforceCertBinding(w, r, principal.AgentID) {
			return
		}

		s.log.Debug("request authenticated",
			"request_id", RequestIDFromContext(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"agent_id", principal.AgentID,
		)
		// LIVENESS OBSERVATION (LIVE-2). Placed AFTER the token check and the
		// invariant-11 cross-check, so only a request that passed both is
		// recorded; every refusal above returned before this line. It does not
		// influence the auth decision. The request counts as in flight until
		// the handler returns, so a parked /v1/wait keeps its agent alive for
		// the whole poll. In memory only, never persisted (hub/liveness.go).
		// Hub.Liveness and its methods are nil-safe, so a server built without
		// a hub records nothing.
		lv := s.hub.Liveness()
		lv.Begin(principal.AgentID)
		defer lv.End(principal.AgentID)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxKeyPrincipal, principal)))
	})
}

// writeUnauthorized answers 401 with a WWW-Authenticate challenge and the
// standard error body. reason is the ONLY thing the client learns, and it is
// chosen from a fixed set: it must never depend on server state.
func (s *Server) writeUnauthorized(w http.ResponseWriter, r *http.Request, challenge, reason string) {
	w.Header().Set("WWW-Authenticate", challenge)
	s.writeJSON(w, r, http.StatusUnauthorized, ErrorResponse{Error: reason})
}

// reauthorizeInFlight re-runs authMiddleware's decision for a request that was
// admitted earlier and has been parked since (AUTH-2-FU-POLLEXPIRY). It returns
// true when the request may still be answered for agentID. On false it has
// already written the refusal, which is the response authMiddleware writes for
// the same state:
//
//   - no auth service -> 401, invalid_token, "authentication required";
//   - a token that no longer authenticates (unknown, expired, dropped by leave
//     or revocation) -> 401, invalid_token, "invalid or expired credential";
//   - a token that now names a different agent -> the same 401. Unreachable
//     today (a token names one agent for its whole life) and refused anyway,
//     because the alternative is answering one principal's poll for another;
//   - a client certificate that no longer satisfies enforceCertBinding -> the
//     403 enforceCertBinding writes at admission (invariant 11).
//
// It reads the token from the SAME request, so it re-checks the credential this
// request was admitted on, never a new claim. It never disconnects (invariant
// 10): a session ending mid-poll is ordinary, and a merely buggy client reaches
// it. It is NOT a gate a route may use instead of authMiddleware; it repeats a
// decision authMiddleware already made once for this request.
func (s *Server) reauthorizeInFlight(w http.ResponseWriter, r *http.Request, agentID string) bool {
	if s.auth == nil {
		s.log.Warn("in-flight request refused: this server was built without an auth service",
			"request_id", RequestIDFromContext(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "authentication required")
		return false
	}
	token, err := bearerToken(r)
	if err != nil {
		// Unreachable: authMiddleware admitted this same request on this same
		// header. Refused with the middleware's answer rather than assumed.
		s.log.Warn("in-flight request refused: its bearer credential no longer parses",
			"request_id", RequestIDFromContext(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"err", err,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidRequest, "authentication required")
		return false
	}
	principal, err := s.auth.Authenticate(token)
	if err == nil && principal.AgentID != agentID {
		err = errors.New("the bearer token now names a different agent than the one this request was admitted for")
	}
	if err != nil {
		s.log.Info("in-flight request refused: its bearer token no longer authenticates, so nothing is delivered",
			"request_id", RequestIDFromContext(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"agent_id", agentID,
			"err", err,
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "invalid or expired credential")
		return false
	}
	return s.enforceCertBinding(w, r, agentID)
}
