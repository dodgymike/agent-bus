package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/auth"
)

// TestOperatorSigningContextMatchesServer pins the two halves of the operator
// handshake together (INVMINT-9). It lives here because cmd/agent-bus is the
// one package that can import both client and internal/auth: the client
// package cannot import internal/ (invariant 7), so it carries its own copy of
// the signing context, and this test is what stops the copies drifting.
//
// It also proves the client's LOAD-ONLY identity loader reads exactly what
// `agent-bus operator keygen` writes, and reports the same public values keygen
// prints for `operator add`.
func TestOperatorSigningContextMatchesServer(t *testing.T) {
	if client.OperatorSessionSigningContext != auth.OperatorSessionSigningContext {
		t.Fatalf("client.OperatorSessionSigningContext = %q, auth.OperatorSessionSigningContext = %q; every operator handshake would fail",
			client.OperatorSessionSigningContext, auth.OperatorSessionSigningContext)
	}
	if client.OperatorSessionSigningContext == auth.SessionSigningContext {
		t.Fatal("the operator signing context equals the agent one; an agent signature would verify on the operator plane")
	}
	if client.OperatorAuthKeyFileName != operatorAuthKeyFileName {
		t.Fatalf("client.OperatorAuthKeyFileName = %q, keygen writes %q", client.OperatorAuthKeyFileName, operatorAuthKeyFileName)
	}

	dir := filepath.Join(t.TempDir(), "operator")
	var stdout, stderr bytes.Buffer
	if code := runOperatorCommand([]string{"keygen", "-identity-dir", dir, "-json"}, &stdout, &stderr); code != exitOperatorOK {
		t.Fatalf("operator keygen exit %d; stderr: %s", code, stderr.String())
	}
	var res operatorKeygenResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("keygen -json output: %v\n%s", err, stdout.String())
	}

	id, err := client.LoadOperatorIdentity(dir)
	if err != nil {
		t.Fatalf("client.LoadOperatorIdentity on a keygen-produced directory: %v", err)
	}
	if got := id.CertificateFingerprint(); got != res.CertFingerprint {
		t.Errorf("loaded certificate fingerprint %q, keygen printed %q", got, res.CertFingerprint)
	}
	if got := base64.StdEncoding.EncodeToString(id.AuthPublicKey()); got != res.AuthPublicKey {
		t.Errorf("loaded auth public key %q, keygen printed %q", got, res.AuthPublicKey)
	}
	if len(id.AuthPublicKey()) != ed25519.PublicKeySize {
		t.Errorf("auth public key is %d bytes", len(id.AuthPublicKey()))
	}
}
