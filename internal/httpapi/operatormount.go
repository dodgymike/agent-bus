package httpapi

import (
	"net/http"
	"sort"
)

// The OPERATOR plane's routes (INVMINT-8). An operator is the principal that
// administers this bus (DECISIONS.md, 2026-10-04 "INVMINT-1"); it is NOT an
// agent, and nothing on this plane accepts an agent credential or produces one.
//
// These paths are EXACT. "/v1/operator/" is never registered as a subtree
// pattern: a subtree would route every spelling under it to one handler, and
// authMiddleware's operator arm matches by exact string equality, so the two
// would disagree about which paths are operator routes.
//
// They are NOT in the discovery document. Discovery is the agent-facing
// protocol description served to anonymous callers; an admin capability does
// not belong on it (TestOperatorAuthPlanesDisjoint asserts its absence).
const (
	// RouteOperatorSessionBegin issues an operator challenge. HANDSHAKE class:
	// authenticated by the TLS client certificate, no bearer token is read.
	RouteOperatorSessionBegin = "/v1/operator/session/begin"

	// RouteOperatorSessionComplete activates an operator challenge. HANDSHAKE
	// class: authenticated by the Ed25519 signature AND the same client
	// certificate the challenge was issued over.
	RouteOperatorSessionComplete = "/v1/operator/session/complete"

	// RouteOperatorWhoami reports the operator an operator session names.
	// ACTION class: bearer operator token AND the client certificate it is
	// bound to.
	RouteOperatorWhoami = "/v1/operator/whoami"
)

// operatorRouteClass says HOW authMiddleware's operator arm authenticates a
// registered operator route.
type operatorRouteClass int

const (
	// operatorRouteHandshake: the route obtains an operator session. No bearer
	// token is read (there is none yet, or it is a pending one that
	// OperatorService.Authenticate would refuse). The arm requires a client
	// certificate and the handler passes its fingerprint to the
	// OperatorService call that decides.
	operatorRouteHandshake operatorRouteClass = iota + 1

	// operatorRouteAction: the route acts AS an operator. The arm requires a
	// bearer operator token that OperatorService.Authenticate accepts over THIS
	// connection's client certificate, and attaches the OperatorPrincipal.
	operatorRouteAction
)

// mountOperatorSurface registers the operator routes, or registers nothing.
//
// Nothing is mounted without an OperatorService: the paths are then not in
// s.operatorRoutes, so authMiddleware sends them down the AGENT arm, which
// answers 401 for every credential an operator could present. That is the
// fail-closed state, and it is the state of every embedder that does not set
// Options.Operators.
func (s *Server) mountOperatorSurface(mux *http.ServeMux) {
	if s.operators == nil {
		return
	}
	s.mountOperatorRoute(mux, RouteOperatorSessionBegin, operatorRouteHandshake, s.handleOperatorSessionBegin)
	s.mountOperatorRoute(mux, RouteOperatorSessionComplete, operatorRouteHandshake, s.handleOperatorSessionComplete)
	s.mountOperatorRoute(mux, RouteOperatorWhoami, operatorRouteAction, s.handleOperatorWhoami)
}

// mountOperatorRoute registers ONE operator route and records its class, in one
// function. It is the ONLY writer of s.operatorRoutes.
//
// # WHY MEMBERSHIP IS DERIVED HERE AND NOT DECLARED
//
// Recording a path in s.operatorRoutes is what makes authMiddleware hand it to
// the operator arm instead of the agent arm. The same reasoning as
// mountPeerRoute: a hand-maintained list of operator paths could drift from
// what is registered, and a path recorded under the wrong class, or recorded
// without the arm that checks it, is the failure. Here the record and the
// registration happen together.
//
// # WHAT IT REFUSES
//
//   - A pattern on unauthenticatedRoutes. That map means "served with NO
//     credential"; an operator route always has one. An operator path on it
//     would be served to an anonymous caller, because authMiddleware consults
//     the allow-list FIRST.
//   - A pattern already in s.peerRoutes. A peer route is authorised by a
//     peer-bus certificate binding; sharing a path would make one request
//     subject to two principals' rules, and whichever arm ran first would win.
//   - A pattern already recorded as an operator route (a second registration
//     would also panic in ServeMux).
//   - An unknown class or a nil handler.
//
// None of these can fire today: the inputs are compile-time constants and the
// disjointness is asserted by TestOperatorAuthPlanesDisjoint. They are here so
// a future edit that makes the sets overlap fails loudly at startup instead of
// silently changing which authenticator a path gets.
func (s *Server) mountOperatorRoute(mux *http.ServeMux, pattern string, class operatorRouteClass, h http.HandlerFunc) {
	refuse := func(why string) {
		s.log.Error("REFUSING to mount an operator route: "+why,
			"pattern", pattern,
			"remedy", "operator routes must be exact paths that are neither on unauthenticatedRoutes (internal/httpapi/authmw.go) nor mounted as peer routes (internal/httpapi/peermount.go)",
		)
	}
	if IsUnauthenticatedRoute(pattern) {
		refuse("it is on the unauthenticated allow-list, which would serve it to an anonymous caller")
		return
	}
	if s.isPeerRoute(pattern) {
		refuse("it is already mounted as a peer-bus route, which is authorised by a different principal")
		return
	}
	if _, dup := s.operatorRoutes[pattern]; dup {
		refuse("it is already mounted as an operator route")
		return
	}
	if class != operatorRouteHandshake && class != operatorRouteAction {
		refuse("its authentication class is not one the operator arm knows")
		return
	}
	if h == nil {
		refuse("it has no handler")
		return
	}
	if s.operatorRoutes == nil {
		s.operatorRoutes = make(map[string]operatorRouteClass, 3)
	}
	s.operatorRoutes[pattern] = class
	s.route(mux, pattern, h)
}

// operatorRoute reports whether path is a mounted operator route, and its
// class. Matching is exact string equality against r.URL.Path, like
// IsUnauthenticatedRoute and isPeerRoute: a non-canonical spelling is not an
// operator route, so it falls to the agent arm and is refused there.
func (s *Server) operatorRoute(path string) (operatorRouteClass, bool) {
	if len(s.operatorRoutes) == 0 {
		return 0, false
	}
	c, ok := s.operatorRoutes[path]
	return c, ok
}

// OperatorRoutes returns the operator routes this server mounted, sorted. It is
// a COPY. Empty when the server was built without Options.Operators.
func (s *Server) OperatorRoutes() []string {
	out := make([]string, 0, len(s.operatorRoutes))
	for p := range s.operatorRoutes {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}
