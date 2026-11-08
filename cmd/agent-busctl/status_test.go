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
