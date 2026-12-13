package auth_test

import (
	"crypto/ed25519"
	"errors"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
)

// TestBindClientCertificateMalformedPublicKey pins the length check in front of
// the ed25519.Verify call in Service.BindClientCertificate
// (POST /v1/client-cert/bootstrap).
//
// crypto/ed25519.Verify PANICS when len(publicKey) != ed25519.PublicKeySize; it
// does not return false. The shipped rosters refuse a wrong-size key on Put and
// on reload from disk, so this check is defence in depth: it keeps the call site
// safe against any Roster implementation that does not validate, the same way
// CompleteSession and CompleteOperatorSession already are.
//
// The stub roster stores whatever it is given, which is the only way to put a
// wrong-size key in front of this call site. Each case must return an error
// wrapping ErrInvalidPublicKey, and must not panic.
//
// Mutation that kills it: delete the len(entry.AuthPublicKey) check in
// certbind.go; every case then panics inside ed25519.Verify.
func TestBindClientCertificateMalformedPublicKey(t *testing.T) {
	cases := []struct {
		name string
		key  ed25519.PublicKey
	}{
		{"nil key", nil},
		{"0 bytes", make(ed25519.PublicKey, 0)},
		{"31 bytes", make(ed25519.PublicKey, ed25519.PublicKeySize-1)},
		{"33 bytes", make(ed25519.PublicKey, ed25519.PublicKeySize+1)},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			roster := newStubRoster()
			svc, _ := newService(t, auth.Options{Roster: roster})
			agentID := testBusID + ".alpha-1"
			if err := roster.Put(auth.RosterEntry{AgentID: agentID, Name: "alpha", AuthPublicKey: tc.key}); err != nil {
				t.Fatalf("seeding the stub roster: %v", err)
			}

			var err error
			mustNotPanic(t, "BindClientCertificate with a "+tc.name+" roster key", func() {
				_, err = svc.BindClientCertificate(agentID, "session-token", "idem-1", [32]byte{0xAB}, make([]byte, ed25519.SignatureSize))
			})
			if !errors.Is(err, auth.ErrInvalidPublicKey) {
				t.Fatalf("err = %v, want one wrapping ErrInvalidPublicKey", err)
			}
		})
	}
}
