package httpapi

import (
	"crypto/x509"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// TestEnrolCertBoundRefusalCarriesStableCode (PLUGIN-113): the 409 for a client
// certificate already bound to an agent carries the stable code
// "client_certificate_bound", so a client can recognise it without matching
// the error text.
//
// The literal is pinned here, not taken from the constant, because the value is
// a wire contract that client/errorcode.go repeats as a literal of its own.
//
// It also checks the code is specific to this refusal: another 409 on the same
// route (idempotency key reused with a different payload) carries no code.
//
// MUTATION THAT KILLS IT ALONE: drop Code from the ErrCertFingerprintBound
// branch of writeAuthError.
func TestEnrolCertBoundRefusalCarriesStableCode(t *testing.T) {
	cert := ccCert(t, "agent-shared")
	srv, _ := ccEnrolServer(t, ccValidNow(cert))

	first := ccEnrol(t, srv, "alpha", "k-1", []*x509.Certificate{cert})
	if first.Code != http.StatusCreated {
		t.Fatalf("first enrolment gave %d, want 201: %s", first.Code, first.Body.String())
	}
	var firstBody struct {
		AgentID string `json:"agent_id"`
	}
	if err := json.Unmarshal(first.Body.Bytes(), &firstBody); err != nil {
		t.Fatalf("decoding the first 201 body: %v", err)
	}

	second := ccEnrol(t, srv, "beta", "k-2", []*x509.Certificate{cert})
	if second.Code != http.StatusConflict {
		t.Fatalf("second enrolment with the same client certificate gave %d, want 409: %s", second.Code, second.Body.String())
	}
	var body map[string]interface{}
	if err := json.Unmarshal(second.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding the 409 body %q: %v", second.Body.String(), err)
	}
	if got, _ := body["code"].(string); got != "client_certificate_bound" {
		t.Fatalf("code = %q, want %q; body %s", got, "client_certificate_bound", second.Body.String())
	}
	if len(body) != 2 || body["error"] == nil {
		t.Fatalf("409 body has keys %v, want exactly error and code: %s", body, second.Body.String())
	}
	if strings.Contains(second.Body.String(), firstBody.AgentID) {
		t.Fatalf("the 409 body names the agent that holds the binding: %s", second.Body.String())
	}

	// A different 409 on the same route carries no code.
	reuse := ccEnrol(t, srv, "gamma", "k-1", nil)
	if reuse.Code != http.StatusConflict {
		t.Fatalf("idempotency-key reuse gave %d, want 409: %s", reuse.Code, reuse.Body.String())
	}
	if strings.Contains(reuse.Body.String(), `"code"`) {
		t.Fatalf("the idempotency-reuse 409 carries a code; only the cert-bound refusal should: %s", reuse.Body.String())
	}
}
