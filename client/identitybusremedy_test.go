package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestNetworkRemedyNamesTheIdentityThatSuppliedTheBusURL pins PLUGIN-90.
//
// When the bus URL came from the selected identity (no --bus, no
// AGENT_BUS_URL), an unreachable or timed-out bus must say so in the remedy and
// name the agent id: the old remedy, "check --bus / AGENT_BUS_URL ...", named a
// flag the caller never used, and two agents read it as "status ignores my
// identity" when the real cause was a stale identity on a deleted bus.
//
// The remedy must carry no filesystem path: the store directory is not named.
// When the URL came from --bus / AGENT_BUS_URL the remedy is unchanged, byte
// for byte (annotateInviteNetworkRemedy in enrol.go matches it exactly).
func TestNetworkRemedyNamesTheIdentityThatSuppliedTheBusURL(t *testing.T) {
	const agent = "bus-remedy.agent-1"

	remedyOf := func(t *testing.T, err error) *Error {
		t.Helper()
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("error %v (%T) is not a *client.Error", err, err)
		}
		if e.Kind != KindNetwork {
			t.Fatalf("kind = %s, want network (err %v)", e.Kind, err)
		}
		return e
	}
	oneAttempt := func(cfg *Config) {
		cfg.Retry = RetryPolicy{Attempts: 1, BaseDelay: time.Millisecond}
	}

	t.Run("unreachable bus from the identity names the agent id and not the store path", func(t *testing.T) {
		b := newStubBus(t, agent, http.NotFound)
		busURL := b.srv.URL
		b.srv.Close()
		c := b.client(t, func(cfg *Config) { cfg.BusURL = ""; oneAttempt(cfg) })

		_, err := c.Health(context.Background())
		e := remedyOf(t, err)
		for _, want := range []string{"came from identity " + agent, busURL, "agent-busctl use", "--as", "re-enrol"} {
			if !strings.Contains(e.Remedy, want) {
				t.Errorf("remedy lacks %q:\n%s", want, e.Remedy)
			}
		}
		if strings.Contains(e.Remedy, networkRemedyFragment) {
			t.Errorf("remedy still carries the --bus wording for a URL that came from the identity:\n%s", e.Remedy)
		}
		if strings.Contains(e.Remedy, b.Dir) {
			t.Errorf("remedy names the credential store path %q:\n%s", b.Dir, e.Remedy)
		}
	})

	t.Run("unreachable bus named by --bus keeps the original remedy", func(t *testing.T) {
		b := newStubBus(t, agent, http.NotFound)
		b.srv.Close()
		c := b.client(t, oneAttempt) // BusURL set: the flag path

		_, err := c.Health(context.Background())
		if e := remedyOf(t, err); e.Remedy != networkRemedyFragment {
			t.Errorf("remedy = %q, want exactly %q", e.Remedy, networkRemedyFragment)
		}
	})

	t.Run("timeout against the identity's bus keeps the timeout advice and names the identity", func(t *testing.T) {
		// A bus that accepts the connection and never answers, so the
		// caller's deadline is what ends the call.
		release := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(slow.Close)
		t.Cleanup(func() { close(release) })

		// Repoint the stored identity at it: the URL must come off the
		// credential, not off Config.BusURL.
		b := newStubBus(t, agent, http.NotFound)
		s, err := OpenStore(b.Dir)
		if err != nil {
			t.Fatalf("OpenStore: %v", err)
		}
		cred, err := s.Resolve(agent)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		cred.BusURL = slow.URL
		if err := s.PromotePending("", cred, true); err != nil {
			t.Fatalf("PromotePending: %v", err)
		}
		c := b.client(t, func(cfg *Config) { cfg.BusURL = ""; oneAttempt(cfg) })

		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		_, err = c.Health(ctx)
		e := remedyOf(t, err)
		if !strings.HasPrefix(e.Remedy, "raise --timeout, or check the bus is reachable; ") {
			t.Errorf("timeout advice not kept as the leading clause:\n%s", e.Remedy)
		}
		if !strings.Contains(e.Remedy, "came from identity "+agent) {
			t.Errorf("remedy does not name the identity:\n%s", e.Remedy)
		}
	})
}
