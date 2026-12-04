package httpapi_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// TestPlugin108InfoCompatVersion pins the compat_version field PLUGIN-108 added
// to the unauthenticated /v1/info: it is present, it is a positive integer, and
// it is the compile-time constant httpapi.CompatVersion, not anything derived
// from the bus's identity or configuration (two differently configured buses
// serve the same value).
func TestPlugin108InfoCompatVersion(t *testing.T) {
	for _, tc := range []struct {
		name    string
		busID   string
		version string
	}{
		{"one bus", "bus-compat-a", "v1.0.0"},
		{"another bus and build", "bus-compat-b", "v9.9.9-dirty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity(tc.busID), Version: tc.version})
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/info", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("GET /v1/info = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
			}
			var generic map[string]json.RawMessage
			if err := json.Unmarshal(rec.Body.Bytes(), &generic); err != nil {
				t.Fatalf("decoding body: %v (body=%q)", err, rec.Body.String())
			}
			raw, ok := generic["compat_version"]
			if !ok {
				t.Fatalf("/v1/info has no compat_version field: %s", rec.Body.String())
			}
			var got int
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatalf("compat_version = %s, want a JSON integer: %v", raw, err)
			}
			if got != httpapi.CompatVersion {
				t.Fatalf("compat_version = %d, want httpapi.CompatVersion = %d", got, httpapi.CompatVersion)
			}
			if got < 1 {
				t.Fatalf("compat_version = %d, want >= 1 (0 is what a client reads for an absent field)", got)
			}
		})
	}
}

// TestCompatVersionMatchesClient fails when the server's and the client's
// compatibility numbers differ in one tree. A bump must change both, or a
// client and bus built from the same commit would warn about each other.
func TestCompatVersionMatchesClient(t *testing.T) {
	if httpapi.CompatVersion != client.CompatVersion {
		t.Fatalf("httpapi.CompatVersion = %d, client.CompatVersion = %d; bump both together (DECISIONS.md, PLUGIN-108)",
			httpapi.CompatVersion, client.CompatVersion)
	}
}
