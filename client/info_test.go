package client

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// countingHandler counts requests that actually ARRIVED at the bus. The
// negative subtests assert zero: a refused handshake must mean the request
// never left this process.
func countingHandler(hits *int32, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		next.ServeHTTP(w, r)
	})
}

// TestClientInfoHealthDiscovery drives Health, Info and Discovery against the
// REAL server handler (internal/httpapi), served over pinned TLS.
//
// The real handler, not a stub, because the mirror types in info.go are
// decoded strictly (decodeStrict rejects unknown fields): a field added to the
// server's HealthResponse, InfoResponse or DiscoveryResponse without a matching
// field here fails this test instead of failing every caller in production.
// Info is the exception since PLUGIN-108: it ignores unknown fields so an older
// client survives a newer bus, and TestPlugin108BusInfoCoversServerFields does
// that check for InfoResponse instead.
func TestClientInfoHealthDiscovery(t *testing.T) {
	const busID = "bus-infotest"
	cert := newSelfSignedBusCert(t)
	var hits int32
	srv := httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity(busID), Version: "v0.1.0-3-gabc123"})
	bus := newTLSBus(t, cert, countingHandler(&hits, srv))
	pin := fingerprintOf(cert)

	t.Run("all three decode the real server's responses over pinned TLS without an identity", func(t *testing.T) {
		c, err := New(Config{BusURL: bus.URL(), BusFingerprint: pin.String(), IdentityDir: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		ctx := context.Background()

		h, err := c.Health(ctx)
		if err != nil {
			t.Fatalf("Health: %v", err)
		}
		if h.Status != "ok" {
			t.Errorf("Health.Status = %q, want ok", h.Status)
		}

		info, err := c.Info(ctx)
		if err != nil {
			t.Fatalf("Info: %v", err)
		}
		if info.BusID != busID {
			t.Errorf("Info.BusID = %q, want %q", info.BusID, busID)
		}
		if info.Version != "v0.1.0-3-gabc123" {
			t.Errorf("Info.Version = %q, want v0.1.0-3-gabc123", info.Version)
		}
		if info.UptimeSeconds < 0 {
			t.Errorf("Info.UptimeSeconds = %v, want >= 0", info.UptimeSeconds)
		}
		if info.Discovery != httpapi.RouteDiscovery {
			t.Errorf("Info.Discovery = %q, want %q", info.Discovery, httpapi.RouteDiscovery)
		}

		doc, err := c.Discovery(ctx)
		if err != nil {
			t.Fatalf("Discovery: %v", err)
		}
		if doc.BusID != busID {
			t.Errorf("Discovery.BusID = %q, want %q", doc.BusID, busID)
		}
		if len(doc.Endpoints) == 0 || doc.Endpoints[0].Path == "" {
			t.Errorf("Discovery.Endpoints = %+v, want a non-empty list with paths", doc.Endpoints)
		}
		if doc.Session.LifetimeSeconds <= 0 || doc.Session.RefreshAfterSeconds <= 0 {
			t.Errorf("Discovery.Session = %+v, want positive lifetime and refresh", doc.Session)
		}
		// This server was built without an auth service, so it accepts no
		// invite and requires none. The real values, not a hard-coded guess.
		if doc.Enrolment.InviteRequired || doc.Enrolment.InviteAccepted {
			t.Errorf("Discovery.Enrolment = %+v, want both false for a server built without auth", doc.Enrolment)
		}
		if atomic.LoadInt32(&hits) == 0 {
			t.Errorf("the bus saw no requests; the calls did not reach it")
		}
	})

	t.Run("a wrong pin is refused before any request reaches the bus", func(t *testing.T) {
		before := atomic.LoadInt32(&hits)
		other := fingerprintOf(newSelfSignedBusCert(t))
		c, err := New(Config{BusURL: bus.URL(), BusFingerprint: other.String(), IdentityDir: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		calls := map[string]func() error{
			"Health":    func() error { _, err := c.Health(context.Background()); return err },
			"Info":      func() error { _, err := c.Info(context.Background()); return err },
			"Discovery": func() error { _, err := c.Discovery(context.Background()); return err },
		}
		for name, call := range calls {
			err := call()
			if !errors.Is(err, ErrBusFingerprintMismatch) {
				t.Errorf("%s with the wrong pin: err = %v, want ErrBusFingerprintMismatch", name, err)
			}
		}
		if got := atomic.LoadInt32(&hits) - before; got != 0 {
			t.Errorf("the bus saw %d requests over a connection whose certificate did not match the pin, want 0", got)
		}
	})

	t.Run("https with no pin is a config refusal before any connection", func(t *testing.T) {
		before := atomic.LoadInt32(&hits)
		c, err := New(Config{BusURL: bus.URL(), IdentityDir: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = c.Info(context.Background())
		var ce *Error
		if !errors.As(err, &ce) || ce.Kind != KindConfig {
			t.Fatalf("Info with no pin: err = %v, want a KindConfig *Error", err)
		}
		if got := atomic.LoadInt32(&hits) - before; got != 0 {
			t.Errorf("the bus saw %d requests with no pin in force, want 0", got)
		}
	})

	t.Run("a bus id carrying a terminal control sequence is a server error", func(t *testing.T) {
		hostileCert := newSelfSignedBusCert(t)
		hostile := httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity("bus\x1b[2J"), Version: "v1.2.3-test"})
		hb := newTLSBus(t, hostileCert, hostile)
		c, err := New(Config{BusURL: hb.URL(), BusFingerprint: fingerprintOf(hostileCert).String(), IdentityDir: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for name, call := range map[string]func() error{
			"Info":      func() error { _, err := c.Info(context.Background()); return err },
			"Discovery": func() error { _, err := c.Discovery(context.Background()); return err },
		} {
			err := call()
			var ce *Error
			if !errors.As(err, &ce) || ce.Kind != KindServer {
				t.Errorf("%s with a hostile bus id: err = %v, want a KindServer *Error", name, err)
				continue
			}
			if strings.ContainsRune(ce.Error(), 0x1b) {
				t.Errorf("%s: the error text carries a raw ESC byte: %q", name, ce.Error())
			}
		}
	})
}
