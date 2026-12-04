package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// newStatusBus serves handler over TLS with a real bus certificate from
// internal/buscert, and returns its URL and the fingerprint to pin.
func newStatusBus(t *testing.T, handler http.Handler) (string, string) {
	t.Helper()
	m, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{})
	if err != nil {
		t.Fatalf("minting a bus certificate: %v", err)
	}
	srv := httptest.NewUnstartedServer(handler)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{m.TLSCertificate()}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv.URL, m.Fingerprint().String()
}

func runStatusCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, &stdout, &stderr, emptyEnv)
	return code, stdout.String(), stderr.String()
}

// TestStatusCommandJSONShape runs `agent-busctl status` against the REAL server
// handler over pinned TLS, with no identity enrolled, and pins the JSON shape.
func TestStatusCommandJSONShape(t *testing.T) {
	url, pin := newStatusBus(t, httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity("bus-status"), Version: "v1.2.3-test"}))

	t.Run("json", func(t *testing.T) {
		code, out, errOut := runStatusCLI(t, "--identity", t.TempDir(), "--bus", url, "--bus-fingerprint", pin, "status", "--json")
		if code != client.ExitOK {
			t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, out, errOut)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("stdout is not one JSON object: %v\n%s", err, out)
		}
		var keys []string
		for k := range got {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		if want := "client_version,enrolment,health,info,ok"; strings.Join(keys, ",") != want {
			t.Fatalf("top-level keys = %v, want %s", keys, want)
		}

		var body struct {
			OK            bool   `json:"ok"`
			ClientVersion string `json:"client_version"`
			Health        struct {
				Status string `json:"status"`
			} `json:"health"`
			Info struct {
				BusID         string   `json:"bus_id"`
				Version       string   `json:"version"`
				UptimeSeconds *float64 `json:"uptime_seconds"`
				Discovery     string   `json:"discovery"`
				// PLUGIN-108: the bus's client-API compatibility number.
				CompatVersion *int `json:"compat_version"`
			} `json:"info"`
			Enrolment struct {
				InviteRequired *bool `json:"invite_required"`
				InviteAccepted *bool `json:"invite_accepted"`
			} `json:"enrolment"`
		}
		dec := json.NewDecoder(strings.NewReader(out))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&body); err != nil {
			t.Fatalf("decoding the status JSON strictly: %v\n%s", err, out)
		}
		if !body.OK || body.Health.Status != "ok" || body.Info.BusID != "bus-status" || body.Info.Version != "v1.2.3-test" ||
			body.Info.UptimeSeconds == nil || body.Info.Discovery != httpapi.RouteDiscovery ||
			body.Enrolment.InviteRequired == nil || body.Enrolment.InviteAccepted == nil {
			t.Errorf("unexpected status body: %s", out)
		}
		if body.Info.CompatVersion == nil || *body.Info.CompatVersion != client.CompatVersion {
			t.Errorf("info.compat_version missing or not %d: %s", client.CompatVersion, out)
		}
	})

	t.Run("human", func(t *testing.T) {
		code, out, errOut := runStatusCLI(t, "--identity", t.TempDir(), "--bus", url, "--bus-fingerprint", pin, "status")
		if code != client.ExitOK {
			t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, out, errOut)
		}
		for _, want := range []string{"bus       bus-status", "health    ok", "version   v1.2.3-test", "uptime    ", "enrolment "} {
			if !strings.Contains(out, want) {
				t.Errorf("human output lacks %q:\n%s", want, out)
			}
		}
	})

	t.Run("positional argument is bad usage", func(t *testing.T) {
		code, _, _ := runStatusCLI(t, "--identity", t.TempDir(), "--bus", url, "--bus-fingerprint", pin, "status", "extra")
		if code != client.ExitUsage {
			t.Errorf("exit %d, want %d", code, client.ExitUsage)
		}
	})

	// The client validates bus_id and version against the id alphabet, so a
	// control sequence in either never reaches the printing code: the call
	// fails with exit 6. This asserts that error path, and that neither stream
	// carries the raw ESC byte.
	t.Run("hostile bus id never reaches the terminal raw", func(t *testing.T) {
		hostileURL, hostilePin := newStatusBus(t, httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity("bus\x1b[2J\x1b]0;pwned\a"), Version: "v1.2.3-test"}))
		for _, jsonFlag := range []bool{false, true} {
			args := []string{"--identity", t.TempDir(), "--bus", hostileURL, "--bus-fingerprint", hostilePin, "status"}
			if jsonFlag {
				args = append(args, "--json")
			}
			code, out, errOut := runStatusCLI(t, args...)
			if code != client.ExitServer {
				t.Errorf("json=%v: exit %d, want %d\nstdout: %q\nstderr: %q", jsonFlag, code, client.ExitServer, out, errOut)
			}
			if strings.ContainsRune(out, 0x1b) || strings.ContainsRune(errOut, 0x1b) {
				t.Errorf("json=%v: a raw ESC byte reached the output\nstdout: %q\nstderr: %q", jsonFlag, out, errOut)
			}
		}
	})

	t.Run("wrong pin exits network (zero requests asserted in client.TestClientInfoHealthDiscovery)", func(t *testing.T) {
		other, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{})
		if err != nil {
			t.Fatalf("minting a second certificate: %v", err)
		}
		code, out, errOut := runStatusCLI(t, "--identity", t.TempDir(), "--bus", url, "--bus-fingerprint", other.Fingerprint().String(), "status", "--json")
		if code != client.ExitNetwork {
			t.Errorf("exit %d, want %d\nstdout: %s\nstderr: %s", code, client.ExitNetwork, out, errOut)
		}
	})
}

// TestStatusReportsClientVersion pins that `status` reports this binary's own
// version as client_version, in human and --json output, defaulting to "unversioned",
// and that the value is read at run time and settable by -ldflags -X.
func TestStatusReportsClientVersion(t *testing.T) {
	url, pin := newStatusBus(t, httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity("bus-status"), Version: "v1.2.3-test"}))
	base := []string{"--identity", t.TempDir(), "--bus", url, "--bus-fingerprint", pin, "status"}

	jsonVersion := func(t *testing.T, out string) string {
		t.Helper()
		var b struct {
			ClientVersion *string `json:"client_version"`
		}
		if err := json.Unmarshal([]byte(out), &b); err != nil || b.ClientVersion == nil {
			t.Fatalf("no client_version in %q (err %v)", out, err)
		}
		return *b.ClientVersion
	}

	if version != "unversioned" {
		t.Fatalf("default version = %q, want unversioned", version)
	}
	code, out, errOut := runStatusCLI(t, append(base, "--json")...)
	if code != client.ExitOK {
		t.Fatalf("exit %d: %s %s", code, out, errOut)
	}
	if got := jsonVersion(t, out); got != "unversioned" {
		t.Fatalf("json client_version = %q, want unversioned", got)
	}
	_, human, _ := runStatusCLI(t, base...)
	if !strings.Contains(human, "client    unversioned\n") {
		t.Fatalf("human output lacks client version line:\n%s", human)
	}

	// Read at run time, so a linker-set value is what is reported.
	old := version
	version = "v9.9.9-override"
	t.Cleanup(func() { version = old })
	_, out, _ = runStatusCLI(t, append(base, "--json")...)
	if got := jsonVersion(t, out); got != "v9.9.9-override" {
		t.Fatalf("json client_version = %q after override", got)
	}
	_, human, _ = runStatusCLI(t, base...)
	if !strings.Contains(human, "client    v9.9.9-override\n") {
		t.Fatalf("human output lacks overridden version:\n%s", human)
	}
}

// seedStatusIdentity stores one current identity whose recorded bus is busURL,
// pinned to fingerprints, and returns the store directory.
func seedStatusIdentity(t *testing.T, agentID, busURL string, fingerprints ...string) string {
	t.Helper()
	dir := t.TempDir()
	s, err := client.OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	busID := agentID[:strings.IndexByte(agentID, '.')]
	cred := client.Credential{
		Identity: client.Identity{
			AgentID: agentID, BusID: busID, Name: "status", BusURL: busURL,
			BusFingerprints: fingerprints,
			PublicKey:       "cHVi", EnrolledAt: "2026-12-04T00:00:00Z",
		},
		PrivateKeySeed: "c2VlZA==",
	}
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
	return dir
}

// statusJSONDoc decodes a `status --json` document, success or failure.
type statusJSONDoc struct {
	OK     bool   `json:"ok"`
	Kind   string `json:"kind"`
	Error  string `json:"error"`
	Remedy string `json:"remedy"`
	Info   struct {
		BusID string `json:"bus_id"`
	} `json:"info"`
}

func decodeStatusJSON(t *testing.T, out string) statusJSONDoc {
	t.Helper()
	var d statusJSONDoc
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatalf("status --json output is not JSON: %v\n%s", err, out)
	}
	return d
}

// TestStatusUsesTheSelectedIdentitysBus pins PLUGIN-90's regression cases.
// `status` with an identity selected and no --bus / AGENT_BUS_URL talks to the
// identity's recorded bus, pinned to its recorded fingerprints; an explicit
// --bus or AGENT_BUS_URL wins; with no identity it is exit 3; a bus whose
// certificate is outside the identity's pin set is refused; and a bus the
// identity names that is gone says the URL came from that identity.
func TestStatusUsesTheSelectedIdentitysBus(t *testing.T) {
	const agent = "bus-status.agent-1"
	urlA, pinA := newStatusBus(t, httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity("bus-status"), Version: "v1"}))
	urlB, pinB := newStatusBus(t, httpapi.New(httpapi.Options{Identity: httpapi.StaticIdentity("bus-other"), Version: "v1"}))

	t.Run("identity selected, no --bus: reaches the identity's bus over its pin", func(t *testing.T) {
		dir := seedStatusIdentity(t, agent, urlA, pinA)
		code, out, errOut := runStatusCLI(t, "--identity", dir, "status", "--json")
		if code != client.ExitOK {
			t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, out, errOut)
		}
		if d := decodeStatusJSON(t, out); d.Info.BusID != "bus-status" {
			t.Errorf("bus_id = %q, want bus-status", d.Info.BusID)
		}
	})

	t.Run("explicit --bus overrides the identity's bus", func(t *testing.T) {
		dir := seedStatusIdentity(t, agent, urlA, pinA)
		code, out, errOut := runStatusCLI(t, "--identity", dir, "--bus", urlB, "--bus-fingerprint", pinB, "status", "--json")
		if code != client.ExitOK {
			t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, out, errOut)
		}
		if d := decodeStatusJSON(t, out); d.Info.BusID != "bus-other" {
			t.Errorf("bus_id = %q, want bus-other (the --bus target)", d.Info.BusID)
		}
	})

	t.Run("AGENT_BUS_URL overrides the identity's bus", func(t *testing.T) {
		dir := seedStatusIdentity(t, agent, urlA, pinA)
		env := func(k string) (string, bool) {
			switch k {
			case client.EnvBusURL:
				return urlB, true
			case client.EnvBusFingerprint:
				return pinB, true
			}
			return "", false
		}
		var stdout, stderr bytes.Buffer
		code := run(context.Background(), []string{"--identity", dir, "status", "--json"}, &stdout, &stderr, env)
		if code != client.ExitOK {
			t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
		}
		if d := decodeStatusJSON(t, stdout.String()); d.Info.BusID != "bus-other" {
			t.Errorf("bus_id = %q, want bus-other (the AGENT_BUS_URL target)", d.Info.BusID)
		}
	})

	t.Run("no identity and no --bus is exit 3, unchanged", func(t *testing.T) {
		code, out, errOut := runStatusCLI(t, "--identity", t.TempDir(), "status", "--json")
		if code != client.ExitConfig {
			t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, client.ExitConfig, out, errOut)
		}
		if d := decodeStatusJSON(t, out); d.OK || d.Kind != "config" {
			t.Errorf("ok=%v kind=%q, want ok=false kind=config\n%s", d.OK, d.Kind, out)
		}
	})

	t.Run("the identity's pin is enforced: a different certificate is refused", func(t *testing.T) {
		dir := seedStatusIdentity(t, agent, urlB, pinA) // bus B presents cert B; the identity pins A
		code, out, errOut := runStatusCLI(t, "--identity", dir, "status", "--json")
		if code != client.ExitNetwork {
			t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, client.ExitNetwork, out, errOut)
		}
		// WHY it failed, not just that it did: the pin-mismatch refusal names
		// the presented and the pinned certificate.
		d := decodeStatusJSON(t, out)
		if !strings.Contains(d.Error, "REFUSING to talk to") || !strings.Contains(d.Error, pinB) || !strings.Contains(d.Error, pinA) {
			t.Errorf("error is not the pin-mismatch refusal naming presented %s and pinned %s:\n%s", pinB, pinA, d.Error)
		}
	})

	t.Run("the identity's bus is gone: the remedy says the URL came from that identity", func(t *testing.T) {
		gone, gonePin := newStatusBusClosed(t)
		dir := seedStatusIdentity(t, agent, gone, gonePin)
		code, out, errOut := runStatusCLI(t, "--identity", dir, "status", "--json")
		if code != client.ExitNetwork {
			t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, client.ExitNetwork, out, errOut)
		}
		d := decodeStatusJSON(t, out)
		if !strings.Contains(d.Remedy, "came from identity "+agent) || !strings.Contains(d.Remedy, gone) {
			t.Errorf("remedy does not say the URL %s came from identity %s:\n%s", gone, agent, d.Remedy)
		}
		if strings.Contains(d.Remedy, dir) {
			t.Errorf("remedy names the credential store path:\n%s", d.Remedy)
		}
	})
}

// newStatusBusClosed returns the URL and pin of a TLS bus that has already
// shut down, so a connection to it is refused.
func newStatusBusClosed(t *testing.T) (string, string) {
	t.Helper()
	m, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{})
	if err != nil {
		t.Fatalf("minting a bus certificate: %v", err)
	}
	srv := httptest.NewUnstartedServer(http.NotFoundHandler())
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{m.TLSCertificate()}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	u := srv.URL
	srv.Close()
	return u, m.Fingerprint().String()
}
