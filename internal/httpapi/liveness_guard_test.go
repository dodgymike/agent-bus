package httpapi_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// TestLivenessRouteIsNeverUnauthenticated is a GUARD (LIVE-7, invariant 3).
//
// Liveness discloses when each agent last made a request. It is visible only
// to the GET /v1/agents audience (LIVE-1 ruling Q2), so no liveness path may
// ever be served without a credential. This fails if any path containing
// "liveness" (any case) is added to unauthenticatedRoutes, if either SERVED
// liveness route (RouteLiveness, RouteLivenessWait, LIVE-6) is on it under any
// name, if either is not actually registered, and if an anonymous request to
// them is not refused with 401.
//
// Deleting or weakening this test removes an invariant check: security review
// is mandatory for any change to this file.
func TestLivenessRouteIsNeverUnauthenticated(t *testing.T) {
	allow := httpapi.UnauthenticatedRoutes()
	if len(allow) == 0 {
		t.Fatal("UnauthenticatedRoutes() is empty, so the scan below would pass without checking anything")
	}

	t.Run("no allow-list entry mentions liveness", func(t *testing.T) {
		for _, p := range allow {
			if strings.Contains(strings.ToLower(p), "liveness") {
				t.Errorf("%q is on unauthenticatedRoutes. Liveness is visible only to authenticated agents on this bus's roster (LIVE-1 Q2, LIVE-7); remove it from internal/httpapi/authmw.go", p)
			}
		}
		// The served routes are checked by CONSTANT, not only by the substring
		// above, so renaming a route to a path without "liveness" in it cannot
		// slip it past this guard.
		for _, p := range []string{httpapi.RouteLiveness, httpapi.RouteLivenessWait} {
			if httpapi.IsUnauthenticatedRoute(p) {
				t.Errorf("%s is on unauthenticatedRoutes; liveness is visible only to authenticated agents on this bus's roster (LIVE-1 Q2, LIVE-7)", p)
			}
		}
		// The roster route defines the liveness audience; it must not be public either.
		if httpapi.IsUnauthenticatedRoute(httpapi.RouteAgents) {
			t.Errorf("%s is on unauthenticatedRoutes; the liveness audience is defined as its audience, so both would become public", httpapi.RouteAgents)
		}
	})

	t.Run("anonymous requests to liveness paths are refused 401", func(t *testing.T) {
		// A server with a hub, so the two liveness routes are REGISTERED: a 401
		// here is then the middleware refusing a real route, not default-deny
		// on a path nothing serves.
		msrv, _ := newMessagingServer(t)
		registered := map[string]bool{}
		for _, p := range msrv.Routes() {
			registered[p] = true
		}
		for _, p := range []string{httpapi.RouteLiveness, httpapi.RouteLivenessWait} {
			if !registered[p] {
				t.Errorf("%s is not registered on a server with a hub; this guard would only be probing default-deny", p)
			}
			if rec := authProbe(t, msrv, p); rec.Code != http.StatusUnauthorized {
				t.Errorf("anonymous GET %s on a server that serves it = %d, want 401", p, rec.Code)
			}
		}

		srv, _, _ := newAuthMWServer(t)
		paths := []string{httpapi.RouteLiveness, httpapi.RouteLivenessWait, httpapi.RouteLivenessWait + "?cursor=x", "/v1/liveness/" + authTestBusID + ".alpha-1"}
		for _, p := range paths {
			if httpapi.IsUnauthenticatedRoute(p) {
				t.Errorf("IsUnauthenticatedRoute(%q) = true, want false", p)
			}
			rec := authProbe(t, srv, p)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("anonymous GET %s = %d, want 401 (default-deny before routing, invariant 3)", p, rec.Code)
			}
		}
	})
}
