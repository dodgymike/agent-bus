package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// TestPlugin108ClientInfoCompatVersion covers how Info reads compat_version
// (PLUGIN-108): from the real server, from a bus built before the field
// existed, from a bus that adds a field this client does not model, and a
// malformed value.
func TestPlugin108ClientInfoCompatVersion(t *testing.T) {
	infoFrom := func(t *testing.T, h http.Handler) (BusInfo, error) {
		t.Helper()
		cert := newSelfSignedBusCert(t)
		bus := newTLSBus(t, cert, h)
		c, err := New(Config{BusURL: bus.URL(), BusFingerprint: fingerprintOf(cert).String(), IdentityDir: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return c.Info(context.Background())
	}
	body := func(s string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(s))
		})
	}

	t.Run("the real server's compat_version is read", func(t *testing.T) {
		srv := httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity("bus-compat"), Version: "v1.0.0"})
		info, err := infoFrom(t, srv)
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		if info.CompatVersion != CompatVersion {
			t.Fatalf("Info.CompatVersion = %d, want %d", info.CompatVersion, CompatVersion)
		}
	})

	t.Run("a bus built before the field (4897a3b shape) reads as 0, no error", func(t *testing.T) {
		info, err := infoFrom(t, body(`{"bus_id":"bus-old","version":"4897a3b","uptime_seconds":1.5,"discovery":"/v1/discovery"}`))
		if err != nil {
			t.Fatalf("Info against an old bus: %v", err)
		}
		if info.CompatVersion != 0 || info.BusID != "bus-old" || info.Version != "4897a3b" {
			t.Fatalf("Info = %+v, want bus-old/4897a3b with CompatVersion 0", info)
		}
	})

	t.Run("a field a later bus adds is ignored, not an error", func(t *testing.T) {
		info, err := infoFrom(t, body(`{"bus_id":"bus-new","version":"v2","uptime_seconds":1,"discovery":"/v1/discovery","compat_version":3,"some_future_field":"x"}`))
		if err != nil {
			t.Fatalf("Info with an unknown field: %v", err)
		}
		if info.CompatVersion != 3 {
			t.Fatalf("Info.CompatVersion = %d, want 3", info.CompatVersion)
		}
	})

	for _, tc := range []struct {
		name, body string
	}{
		{"a negative compat_version", `{"bus_id":"bus-x","version":"v1","uptime_seconds":1,"discovery":"/v1/discovery","compat_version":-1}`},
		{"a string compat_version", `{"bus_id":"bus-x","version":"v1","uptime_seconds":1,"discovery":"/v1/discovery","compat_version":"1"}`},
		{"trailing data after the object", `{"bus_id":"bus-x","version":"v1","uptime_seconds":1,"discovery":"/v1/discovery"} {}`},
		{"a JSON array", `[1,2]`},
		{"a hostile version string", `{"bus_id":"bus-x","version":"v1\u001b[2J","uptime_seconds":1,"discovery":"/v1/discovery","compat_version":1}`},
	} {
		t.Run(tc.name+" is a server error", func(t *testing.T) {
			_, err := infoFrom(t, body(tc.body))
			var ce *Error
			if !errors.As(err, &ce) || ce.Kind != KindServer {
				t.Fatalf("Info: err = %v, want a KindServer *Error", err)
			}
			if strings.ContainsRune(ce.Error(), 0x1b) {
				t.Fatalf("error text carries a raw ESC byte: %q", ce.Error())
			}
		})
	}
}

// TestPlugin108BusInfoCoversServerFields replaces, for /v1/info only, the
// check strict decoding used to give: every field the real server sends has a
// matching field in BusInfo. Info now ignores unknown fields so that an older
// client survives a newer bus; this test keeps a field added to the server in
// this tree from being silently dropped by this tree's client.
func TestPlugin108BusInfoCoversServerFields(t *testing.T) {
	srv := httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity("bus-fields"), Version: "v1.0.0"})
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/info", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/info = %d, want 200 (body=%q)", rec.Code, rec.Body.String())
	}
	// decodeStrict rejects unknown fields, which is exactly the check Info no
	// longer makes: it fails here if the server sends a key BusInfo lacks.
	var got BusInfo
	if err := decodeStrict(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("/v1/info sends a field client.BusInfo has no field for: %v (body=%q)", err, rec.Body.String())
	}
	if got.CompatVersion != CompatVersion {
		t.Fatalf("decoded CompatVersion = %d, want %d", got.CompatVersion, CompatVersion)
	}

	// Show the check can fail: a body with an extra key is refused.
	extra := strings.TrimSuffix(strings.TrimSpace(rec.Body.String()), "}") + `,"not_in_businfo":1}`
	if err := decodeStrict([]byte(extra), new(BusInfo)); err == nil {
		t.Fatalf("decodeStrict accepted a /v1/info body with an unmodelled key: %s", extra)
	}
}
