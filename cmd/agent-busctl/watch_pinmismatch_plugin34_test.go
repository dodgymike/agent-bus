package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/buscert"
)

// TestWatchPinMismatchIsFatal checks that `agent-busctl watch` stops on a bus
// certificate that does not match the pin, instead of retrying it as a network
// fault (PLUGIN-34).
//
// Before the fix, watchShouldRetry (client/watch.go) retried every KindNetwork
// failure, and a pin mismatch is KindNetwork (client/pin.go pinError). An
// unbounded watch therefore printed "retrying in ..." for ever against a bus it
// had decided was the wrong one, and exited 0 when it was finally stopped.
//
// The test asserts WHY the watch stopped, not only that it did:
//   - the exit code is client.ExitNetwork (5), the documented code for a pin
//     failure;
//   - the error text is pinError's MISMATCH branch: it names the presented
//     fingerprint and the pinned one. A generic "cannot reach the bus" or a
//     plain cancellation carries neither value;
//   - no "retrying in" line was printed, so the pin failure was never retried;
//   - under --json the error object has kind "network".
//
// The watch runs UNBOUNDED under a 20s safety context. A watch that still
// retries runs until that context ends and exits 0, which fails the exit-code
// assertion, so the test cannot pass by timing out.
func TestWatchPinMismatchIsFatal(t *testing.T) {
	served, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{})
	if err != nil {
		t.Fatalf("minting the served bus certificate: %v", err)
	}
	pinned, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{})
	if err != nil {
		t.Fatalf("minting the pinned bus certificate: %v", err)
	}
	if served.Fingerprint().String() == pinned.Fingerprint().String() {
		t.Fatalf("two freshly minted certificates share a fingerprint; the fixture is broken")
	}

	var requests int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The handshake must fail before any request is sent. A request here
		// means the client talked to a bus whose certificate it did not pin.
		atomic.AddInt32(&requests, 1)
		w.WriteHeader(http.StatusTeapot)
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{served.TLSCertificate()}, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	for _, jsonMode := range []bool{false, true} {
		dir := t.TempDir()
		enrolPinned(t, dir, srv.URL, pinned.Fingerprint().String())

		args := []string{"--identity", dir, "--bus", srv.URL, "watch", "--poll-timeout", "5s"}
		if jsonMode {
			args = append(args, "--json")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		var stdout, stderr bytes.Buffer
		start := time.Now()
		code := runWithTTY(ctx, args, strings.NewReader(""), &stdout, &stderr, emptyEnv, false, false)
		elapsed := time.Since(start)
		cancel()

		if code != client.ExitNetwork {
			t.Fatalf("json=%v: unbounded watch against a mismatched pin exited %d after %s, want client.ExitNetwork (%d) — it must stop at once, not retry until cancelled; stdout=%q stderr=%q",
				jsonMode, code, elapsed, client.ExitNetwork, stdout.String(), stderr.String())
		}
		if strings.Contains(stderr.String(), "retrying in") {
			t.Fatalf("json=%v: the pin mismatch was retried; stderr=%q", jsonMode, stderr.String())
		}
		combined := stdout.String() + stderr.String()
		for _, want := range []string{"REFUSING", served.Fingerprint().String(), pinned.Fingerprint().String()} {
			if !strings.Contains(combined, want) {
				t.Fatalf("json=%v: the error does not contain %q, so it is not pinError's mismatch report; stdout=%q stderr=%q",
					jsonMode, want, stdout.String(), stderr.String())
			}
		}
		if jsonMode {
			var payload map[string]interface{}
			if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &payload); err != nil {
				t.Fatalf("--json did not render the failure as one parseable object: %v (%q)", err, stdout.String())
			}
			if kind, _ := payload["kind"].(string); kind != string(client.KindNetwork) {
				t.Fatalf("kind = %v, want %q", payload["kind"], client.KindNetwork)
			}
		}
	}
	if n := atomic.LoadInt32(&requests); n != 0 {
		t.Fatalf("the bus received %d HTTP request(s) over a connection whose certificate was not pinned", n)
	}
}

// enrolPinned writes an enrolled identity for busURL that pins fingerprint.
func enrolPinned(t *testing.T, dir, busURL, fingerprint string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating a test key pair: %v", err)
	}
	s, err := client.OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	cred := client.Credential{
		Identity: client.Identity{
			AgentID:         "bus-x.agent-1",
			BusID:           "bus-x",
			Name:            "agent",
			BusURL:          busURL,
			BusFingerprints: []string{fingerprint},
			PublicKey:       base64.StdEncoding.EncodeToString(pub),
			EnrolledAt:      time.Now().UTC().Format(time.RFC3339Nano),
		},
		PrivateKeySeed: base64.StdEncoding.EncodeToString(priv.Seed()),
	}
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
}
