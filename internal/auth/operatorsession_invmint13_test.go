package auth_test

import (
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// TestOperatorCompleteSessionRevocationBeforeCertBinding is INVMINT-13's proof.
//
// CompleteSession used to check revocation BEFORE the certificate binding, so a
// caller holding another operator's PENDING token, presenting it over the wrong
// certificate, got ErrOperatorRevoked for a revoked operator and
// ErrOperatorCertMismatch for a live one (401 vs 403 on the wire). Now the
// certificate the challenge was issued over is checked first, and a mismatch
// is ErrOperatorChallengeCertMismatch, which wraps ErrUnknownSession: the same
// answer as a token whose session Revoke already dropped.
func TestOperatorCompleteSessionRevocationBeforeCertBinding(t *testing.T) {
	t.Parallel()

	fpAlice, fpRaced, fpGone, fpMallory := opFP(0xC1), opFP(0xC2), opFP(0xC3), opFP(0xC4)
	reg, svc, clock, log := opRegistry(t)
	idAlice, privAlice := opAdd(t, reg, "alice", fpAlice) // stays live
	idRaced, privRaced := opAdd(t, reg, "raced", fpRaced) // revoked without its sessions dropped
	idGone, privGone := opAdd(t, reg, "gone", fpGone)     // revoked through Revoke
	opAdd(t, reg, "mallory", fpMallory)

	begin := func(id string, fp [32]byte) string {
		t.Helper()
		ch, err := svc.BeginSession(id, fp)
		if err != nil {
			t.Fatalf("BeginSession(%s): %v", id, err)
		}
		return ch.Token
	}
	sign := func(priv ed25519.PrivateKey, tok string) []byte {
		return ed25519.Sign(priv, []byte(auth.OperatorSessionSigningContext+tok))
	}
	tokAlice := begin(idAlice, fpAlice)
	tokRaced := begin(idRaced, fpRaced)
	tokGone := begin(idGone, fpGone)

	// "raced": the window between Revoke's durable write and its RevokeSessions
	// call. Built by writing the revocation record through the log, which
	// applies it to the registry without touching the session table.
	o, ok := reg.Get(idRaced)
	if !ok {
		t.Fatal("raced operator vanished")
	}
	at := clock.Now().UTC()
	o.RevokedAt = &at
	o.RevokedReason = "test: INVMINT-13 race window"
	body, err := auth.EncodeOperator(o)
	if err != nil {
		t.Fatalf("EncodeOperator: %v", err)
	}
	if _, err := log.Write(wal.Entry{Kind: auth.OperatorRecordKind, Body: body}); err != nil {
		t.Fatalf("writing the revocation record: %v", err)
	}
	if got, _ := reg.Get(idRaced); !got.Revoked() {
		t.Fatal("the raced operator is not revoked; the fixture is wrong")
	}
	// "gone": the normal path, which drops its sessions.
	if _, err := reg.Revoke(idGone, "test: INVMINT-13", clock.Now()); err != nil {
		t.Fatalf("Revoke(gone): %v", err)
	}

	before := svc.SessionCount()
	cases := []struct {
		name string
		tok  string
		priv ed25519.PrivateKey
	}{
		{"LIVE operator's pending token", tokAlice, privAlice},
		{"pending token of an operator revoked in the race window", tokRaced, privRaced},
		{"pending token of an operator revoked through Revoke", tokGone, privGone},
	}
	for _, c := range cases {
		_, err := svc.CompleteSession(c.tok, sign(c.priv, c.tok), fpMallory)
		if !errors.Is(err, auth.ErrUnknownSession) {
			t.Fatalf("%s over mallory's certificate: error = %v, want ErrUnknownSession (the unknown-token answer)", c.name, err)
		}
		if errors.Is(err, auth.ErrOperatorRevoked) || errors.Is(err, auth.ErrOperatorCertMismatch) {
			t.Fatalf("%s over mallory's certificate: error = %v, which the wire maps differently from an unknown token; that is the revocation oracle", c.name, err)
		}
		if strings.Contains(err.Error(), "revoked") {
			t.Fatalf("%s over mallory's certificate: error %q mentions revocation", c.name, err)
		}
	}
	// The two still-held challenges were not deleted by the refusals.
	if after := svc.SessionCount(); after != before {
		t.Fatalf("wrong-certificate completes changed the session table from %d to %d; a caller without the certificate must not destroy a challenge", before, after)
	}
	// The zero fingerprint is refused the same way.
	if _, err := svc.CompleteSession(tokAlice, sign(privAlice, tokAlice), [32]byte{}); !errors.Is(err, auth.ErrOperatorChallengeCertMismatch) {
		t.Fatalf("CompleteSession with the zero fingerprint: error = %v, want ErrOperatorChallengeCertMismatch", err)
	}

	// Non-vacuity: over the RIGHT certificate the states really do differ.
	if _, err := svc.CompleteSession(tokRaced, sign(privRaced, tokRaced), fpRaced); !errors.Is(err, auth.ErrOperatorRevoked) {
		t.Fatalf("raced operator over its own certificate: error = %v, want ErrOperatorRevoked", err)
	}
	sess, err := svc.CompleteSession(tokAlice, sign(privAlice, tokAlice), fpAlice)
	if err != nil {
		t.Fatalf("alice over her own certificate: %v", err)
	}
	if sess.State != auth.SessionActive || sess.OperatorID != idAlice {
		t.Fatalf("alice's session = %+v, want active and hers", sess)
	}
}
