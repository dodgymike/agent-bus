package main

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// TestInviteMintCarriesBusSigningKey (CRYPTO-4): the offline invite blob carries
// this data directory's bus SIGNING public key as bus_signing_public_key, in
// both --json and human output, and never any private key material.
func TestInviteMintCarriesBusSigningKey(t *testing.T) {
	t.Parallel()
	dir, _, material := initDataDir(t)
	want := base64.StdEncoding.EncodeToString(material.SigningPublicKey())
	if len(want) != 44 {
		t.Fatalf("signing public key encodes to %d chars, want 44", len(want))
	}

	code, stdout, stderr := runMint(t, "-data-dir", dir, "-bus-address", "https://bus.example:8443", "-json")
	if code != exitInviteOK {
		t.Fatalf("exit = %d\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	var blob map[string]interface{}
	if err := json.Unmarshal([]byte(stdout), &blob); err != nil {
		t.Fatalf("decoding %s: %v", stdout, err)
	}
	if got := blob["bus_signing_public_key"]; got != want {
		t.Fatalf("bus_signing_public_key = %v, want %s", got, want)
	}

	// The private key's seed half must never appear.
	priv := base64.StdEncoding.EncodeToString(material.SigningPrivateKey())
	seed := base64.StdEncoding.EncodeToString(material.SigningPrivateKey().Seed())
	if strings.Contains(stdout+stderr, priv) || strings.Contains(stdout+stderr, seed) {
		t.Fatal("the invite output contains the bus signing PRIVATE key")
	}

	code, human, _ := runMint(t, "-data-dir", dir, "-bus-address", "https://bus.example:8443")
	if code != exitInviteOK || !strings.Contains(human, "bus signing key       "+want) {
		t.Fatalf("human output (exit %d) does not name the bus signing key:\n%s", code, human)
	}
}
