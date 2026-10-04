package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// TestOperatorServiceWiredIntoServer proves INVMINT-8's wiring in main.go: the
// server built by run() constructs auth.NewOperatorService over the replayed
// operator registry and hands it to httpapi, so the operator routes are
// mounted and a registered operator completes a session over real mutual TLS.
//
// The operator is added through the REAL offline subcommand, with the
// fingerprint of a REAL certificate the test then presents in the handshake.
// Without the Operators wiring, begin falls to the agent arm and answers 401,
// so this test fails on the begin step.
func TestOperatorServiceWiredIntoServer(t *testing.T) {
	dir, _ := operatorDataDir(t)

	opCert, err := buscert.LoadOrCreate(t.TempDir(), buscert.Options{BusID: "operator-wiring"})
	if err != nil {
		t.Fatalf("minting the operator's client certificate: %v", err)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("ed25519.GenerateKey: %v", err)
	}

	code, stdout, stderr := runOperator(t, "add", "-data-dir", dir,
		"-name", "wiring",
		"-auth-pub", base64.StdEncoding.EncodeToString(pub),
		"-cert-fingerprint", opCert.Fingerprint().String(),
		"-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add exit = %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	operatorID := onlyOperatorID(t, stdout)

	seedSuffixFloorsFile(t, dir)
	proc := startServer(t, dir)
	addr := proc.awaitServerStarted(t)

	client := busTestClient(t, dir)
	tr := client.Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	tr.TLSClientConfig.Certificates = []tls.Certificate{opCert.TLSCertificate()}
	t.Cleanup(tr.CloseIdleConnections)
	client = &http.Client{Transport: tr, Timeout: busTestTimeout}

	call := func(method, path, bearer string, body interface{}) (int, []byte) {
		t.Helper()
		var rd io.Reader
		if body != nil {
			b, err := json.Marshal(body)
			if err != nil {
				t.Fatalf("marshalling: %v", err)
			}
			rd = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, busURL(addr, path), rd)
		if err != nil {
			t.Fatalf("building %s %s: %v", method, path, err)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", method, path, err, proc.stderr())
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, out
	}

	status, body := call(http.MethodPost, httpapi.RouteOperatorSessionBegin, "", httpapi.OperatorSessionBeginRequestBody{OperatorID: operatorID})
	if status != http.StatusOK {
		t.Fatalf("POST %s = %d, want 200: main.go does not wire the operator service into httpapi.Options.Operators; body %s\n%s",
			httpapi.RouteOperatorSessionBegin, status, body, proc.stderr())
	}
	var began httpapi.OperatorSessionBeginResponseBody
	if err := json.Unmarshal(body, &began); err != nil || began.Token == "" || began.OperatorID != operatorID {
		t.Fatalf("begin body %s (err %v): want operator_id %q and a token", body, err, operatorID)
	}

	sig := ed25519.Sign(priv, []byte(auth.OperatorSessionSigningContext+began.Token))
	status, body = call(http.MethodPost, httpapi.RouteOperatorSessionComplete, "", httpapi.OperatorSessionCompleteRequestBody{
		Token:     began.Token,
		Signature: base64.StdEncoding.EncodeToString(sig),
	})
	if status != http.StatusOK {
		t.Fatalf("POST %s = %d, want 200; body %s", httpapi.RouteOperatorSessionComplete, status, body)
	}

	status, body = call(http.MethodGet, httpapi.RouteOperatorWhoami, began.Token, nil)
	if status != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200; body %s", httpapi.RouteOperatorWhoami, status, body)
	}
	var me httpapi.OperatorWhoamiResponseBody
	if err := json.Unmarshal(body, &me); err != nil || me.OperatorID != operatorID {
		t.Fatalf("whoami body %s (err %v): want operator_id %q", body, err, operatorID)
	}

	proc.signal(t, syscall.SIGTERM)
	if code := proc.awaitExit(t, shutdownTimeout); code != 0 {
		t.Fatalf("exit code after SIGTERM = %d, want 0\n%s", code, proc.stderr())
	}
	logs := proc.stderr()
	if strings.Contains(logs, began.Token) {
		t.Fatal("the operator session token appears in the server's log")
	}
	if !strings.Contains(logs, "operator session activated") || !strings.Contains(logs, operatorID) {
		t.Fatalf("the server log does not attribute the operator session to %s\n%s", operatorID, logs)
	}
}
