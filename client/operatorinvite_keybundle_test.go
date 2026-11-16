package client

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// TestKeyBundleOperatorMintCarriesSigningKey (CRYPTO-4): the online mint copies
// the bus's bus_signing_public_key into OperatorMintedInvite and into the blob
// Invite() returns; an older bus that sends none still mints; a malformed key
// refuses the answer instead of being dropped.
func TestKeyBundleOperatorMintCarriesSigningKey(t *testing.T) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	good := base64.StdEncoding.EncodeToString(pub)
	o := &Operator{busURL: "https://127.0.0.1:8443"}
	now := time.Now().UTC()
	resp := func(key string) operatorInviteMintResponse {
		return operatorInviteMintResponse{
			InviteID:            "inv-abcdefghijklmnop",
			BusID:               "bus-x",
			BusCertFingerprint:  strings.Repeat("ab", 32),
			BusSigningPublicKey: key,
			InviteSecret:        "secret-value",
			CreatedAt:           now.Format(time.RFC3339Nano),
			ExpiresAt:           now.Add(time.Hour).Format(time.RFC3339Nano),
		}
	}

	m, err := o.mintedFromResponse(resp(good), "", "k-1")
	if err != nil {
		t.Fatalf("mintedFromResponse with a key: %v", err)
	}
	if m.BusSigningPublicKey != good || m.Invite().BusSigningPublicKey != good {
		t.Fatalf("minted %q / blob %q, want %q", m.BusSigningPublicKey, m.Invite().BusSigningPublicKey, good)
	}
	if err := m.Invite().Validate(); err != nil {
		t.Fatalf("the blob does not validate: %v", err)
	}

	old, err := o.mintedFromResponse(resp(""), "", "k-2")
	if err != nil {
		t.Fatalf("an older bus without the key must still mint: %v", err)
	}
	if old.Invite().BusSigningPublicKey != "" {
		t.Fatalf("a key appeared from nowhere: %q", old.Invite().BusSigningPublicKey)
	}

	for _, bad := range []string{"not base64!", base64.StdEncoding.EncodeToString(make([]byte, 31))} {
		if _, err := o.mintedFromResponse(resp(bad), "", "k-3"); err == nil || KindOf(err) != KindServer {
			t.Errorf("malformed key %q: err = %v, want a KindServer refusal", bad, err)
		}
	}
}
