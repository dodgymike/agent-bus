package client

// PLUGIN-113: the bus's cert-bound 409 carries the code
// "client_certificate_bound". The client matches on that code first and falls
// back to the error text only when the bus sent no code (a bus built before
// PLUGIN-113).

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestIsClientCertBoundRefusalMatchesCodeFirst(t *testing.T) {
	const oldText = "this client certificate is already bound to an agent; enrol with a fresh client keypair"
	if ErrorCodeClientCertificateBound != "client_certificate_bound" {
		t.Fatalf("ErrorCodeClientCertificateBound = %q; it is a wire contract with internal/httpapi and must stay %q",
			ErrorCodeClientCertificateBound, "client_certificate_bound")
	}
	for _, tc := range []struct {
		name string
		e    *Error
		want bool
	}{
		{"code, reworded text", &Error{Status: http.StatusConflict, Code: "client_certificate_bound", Message: "reworded"}, true},
		{"code and the old text", &Error{Status: http.StatusConflict, Code: "client_certificate_bound", Message: oldText}, true},
		{"no code, old text (older bus fallback)", &Error{Status: http.StatusConflict, Message: oldText}, true},
		{"no code, other text", &Error{Status: http.StatusConflict, Message: "idempotency key already used with a different payload"}, false},
		{"another code, old text: the code decides", &Error{Status: http.StatusConflict, Code: "idempotency_key_reused", Message: oldText}, false},
		{"code on a non-409", &Error{Status: http.StatusBadRequest, Code: "client_certificate_bound", Message: oldText}, false},
		{"nil", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isClientCertBoundRefusal(tc.e); got != tc.want {
				t.Fatalf("isClientCertBoundRefusal = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestEnrolCertBoundRefusalByCodeDropsAttempt: a bus that sends the code with
// text the client does not recognise is still treated as the cert-bound
// refusal, end to end through Enrol: the fresh attempt's pending record is
// dropped and the remedy names the cause.
func TestEnrolCertBoundRefusalByCodeDropsAttempt(t *testing.T) {
	cert := newSelfSignedBusCert(t)
	var hits int32
	bus := newTLSBus(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"certificate in use","code":"client_certificate_bound"}`))
	}))
	c, err := New(Config{BusURL: bus.URL(), BusFingerprint: fingerprintOf(cert).String(), IdentityDir: t.TempDir()})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Enrol(context.Background(), EnrolOptions{Name: "second", Save: true, IdempotencyKey: "coded-key"})
	if err == nil {
		t.Fatal("Enrol against a bus answering the coded cert-bound 409 succeeded")
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("the bus received %d request(s), want 1", got)
	}
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("not a *Error: %v", err)
	}
	if e.Code != ErrorCodeClientCertificateBound {
		t.Errorf("Error.Code = %q, want %q", e.Code, ErrorCodeClientCertificateBound)
	}
	for _, want := range []string{"nothing was applied", "has been removed", "one identity per bus"} {
		if !strings.Contains(e.Remedy, want) {
			t.Errorf("remedy lacks %q: %s", want, e.Remedy)
		}
	}
	if _, found, perr := c.Store().FindPending("coded-key", bus.URL()); perr != nil || found {
		t.Fatalf("FindPending after a coded cert-bound refusal: found=%v err=%v; the attempt's key material must be removed", found, perr)
	}
}
