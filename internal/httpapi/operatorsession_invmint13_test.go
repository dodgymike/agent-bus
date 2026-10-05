package httpapi

// INVMINT-13 on the wire: a pending operator token presented over the wrong
// client certificate gets the same answer as an unknown token, whether the
// operator is live or revoked. Real mutual TLS; reuses the rig in
// operatorsession_invmint8_test.go.

import (
	"crypto/ed25519"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
)

// TestOperatorCompleteWrongCertAnswersLikeUnknownToken is INVMINT-13 on the
// wire: a pending operator token presented over a certificate other than the
// one it was issued over gets exactly the answer an unknown token gets --
// status, WWW-Authenticate and body -- for a LIVE operator and for a REVOKED
// one. With the old order a live operator's token answered 403 and a revoked
// one's 401.
func TestOperatorCompleteWrongCertAnswersLikeUnknownToken(t *testing.T) {
	r := newOpRig(t)
	frank := r.addOperator("frank") // stays live
	gina := r.addOperator("gina")   // will be revoked
	mallory := r.addOperator("mallory")

	pendingToken := func(op *opPrincipal) string {
		t.Helper()
		b := r.begin(op.client, op.id)
		if b.status != http.StatusOK {
			t.Fatalf("begin for %s = %d; body %s", op.id, b.status, b.body)
		}
		var began OperatorSessionBeginResponseBody
		opDecode(t, b.body, &began)
		r.tokens = append(r.tokens, began.Token)
		return began.Token
	}
	frankTok := pendingToken(frank)
	ginaTok := pendingToken(gina)
	if _, err := r.reg.Revoke(gina.id, "test: INVMINT-13", time.Now()); err != nil {
		t.Fatalf("revoking %s: %v", gina.id, err)
	}

	sig := func(op *opPrincipal, tok string) []byte {
		return ed25519.Sign(op.priv, []byte(auth.OperatorSessionSigningContext+tok))
	}
	unknown := r.complete(mallory.client, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", make([]byte, ed25519.SignatureSize))
	live := r.complete(mallory.client, frankTok, sig(frank, frankTok))
	revoked := r.complete(mallory.client, ginaTok, sig(gina, ginaTok))

	for _, c := range []struct {
		name string
		got  opResp
	}{
		{"unknown token", unknown},
		{"LIVE operator's pending token over another certificate", live},
		{"REVOKED operator's pending token over another certificate", revoked},
	} {
		opWantRefused(t, c.got, http.StatusUnauthorized, c.name)
		if got, want := c.got.header.Get("WWW-Authenticate"), unknown.header.Get("WWW-Authenticate"); got != want {
			t.Fatalf("%s: WWW-Authenticate = %q, want the unknown-token value %q", c.name, got, want)
		}
	}

	// The refusal did not destroy frank's challenge: frank completes it over his
	// own certificate.
	if got := r.complete(frank.client, frankTok, sig(frank, frankTok)); got.status != http.StatusOK {
		t.Fatalf("frank completing his own challenge after a wrong-certificate attempt = %d, want 200; a caller without the certificate must not be able to destroy it; body %s", got.status, got.body)
	}

	// The log still names the cross-check failure for the live case.
	if !strings.Contains(r.logBuf.String(), "presented over a client certificate other than the one it was issued over") {
		t.Fatal("the wrong-certificate complete was not logged as an invariant 11 cross-check failure")
	}
	r.assertNoTokenLogged()
}
