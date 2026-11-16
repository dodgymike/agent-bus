package httpapi

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/invite"
	"github.com/dodgymike/agent-bus/internal/logging"
)

// TestKeyBundleOnlineInviteMintCarriesSigningKey: the online invite mint
// (POST /v1/operator/invites/mint) returns the bus SIGNING public key beside
// the TLS fingerprint when KeyBundles is wired — the user's 2026-11-16 decision
// that the invite is the client's only trust anchor for it (CRYPTO-4) — and
// omits it when KeyBundles is not wired, so an older composition still mints.
func TestKeyBundleOnlineInviteMintCarriesSigningKey(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating the bus signing key: %v", err)
	}

	for _, tc := range []struct {
		name  string
		wired bool
	}{
		{"wired", true},
		{"not wired", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOpRig(t)
			ml := &memInviteLog{}
			st, err := invite.NewStore(invite.StoreOptions{BusID: opTestBusID, Durable: ml})
			if err != nil {
				t.Fatalf("invite.NewStore: %v", err)
			}
			ml.st = st
			var kb *KeyBundleOptions
			if tc.wired {
				kb = &KeyBundleOptions{SigningKey: priv, Roster: auth.NewMemoryRoster()}
			}
			srv := New(Options{
				Identity:           StaticIdentity(opTestBusID),
				Logger:             logging.New(r.logBuf, logging.LevelDebug),
				Auth:               r.agents,
				Operators:          r.ops,
				Invites:            st,
				BusCertFingerprint: testBusFP(),
				KeyBundles:         kb,
			})
			hs := httptest.NewUnstartedServer(srv)
			hs.TLS = &tls.Config{ClientAuth: tls.RequestClientCert, MinVersion: tls.VersionTLS12}
			hs.StartTLS()
			t.Cleanup(hs.Close)
			r.srv, r.hs = srv, hs
			mr := &mintRig{opRig: r, invites: st, busFP: testBusFP()}

			op := mr.addOperator("minter")
			tok := mr.handshake(op)
			got := mr.mint(op.client, tok, mintBody("kb", 600, "k-kb-"+strconv.FormatBool(tc.wired)))
			if got.status != http.StatusCreated {
				t.Fatalf("mint = %d, want 201; body %s", got.status, got.body)
			}
			var resp OperatorInviteMintResponse
			opDecode(t, got.body, &resp)
			want := ""
			if kb != nil {
				want = base64.StdEncoding.EncodeToString(pub)
			}
			if resp.BusSigningPublicKey != want {
				t.Fatalf("bus_signing_public_key = %q, want %q", resp.BusSigningPublicKey, want)
			}
		})
	}
}
