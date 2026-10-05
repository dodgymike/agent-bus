package client

// INVMINT-4: Operator.MintInvite against a stub bus that runs the real
// operator handshake checks (operatorStubBus, operator_test.go) and serves
// /v1/operator/invites/mint from a script.

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// mintScript answers one mint request. fp is the stub's own certificate
// fingerprint, computed in the handler so no test goroutine writes state the
// handler reads.
type mintScript func(w http.ResponseWriter, body map[string]interface{}, fp string)

// newMintStubBus is an operatorStubBus whose server also serves the mint
// route. Each mint request is answered by the next script entry (the last one
// repeats). Requests are recorded.
func newMintStubBus(t *testing.T, script ...mintScript) (*operatorStubBus, *Operator, *[]map[string]interface{}) {
	t.Helper()
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
	var bodies []map[string]interface{}
	var srv *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc(routeOperatorSessionBegin, b.handleBegin)
	mux.HandleFunc(routeOperatorSessionComplete, b.handleComplete)
	mux.HandleFunc(routeOperatorInviteMint, func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		authed := b.active[tok] && b.certOK(r)
		var body map[string]interface{}
		dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
		dec.UseNumber()
		if err := dec.Decode(&body); err != nil {
			b.fail("mint: body did not decode: %v", err)
		}
		bodies = append(bodies, body)
		i := len(bodies) - 1
		if i >= len(script) {
			i = len(script) - 1
		}
		b.mu.Unlock()
		if r.Method != http.MethodPost {
			stubWriteJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method"})
			return
		}
		if !authed {
			stubWriteJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		sum := sha256.Sum256(srv.Certificate().Raw)
		script[i](w, body, hex.EncodeToString(sum[:]))
	})
	srv = httptest.NewUnstartedServer(mux)
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	b.srv = srv
	return b, newTestOperator(t, b, dir), &bodies
}

func mintOK(secret string, replay bool) mintScript {
	return func(w http.ResponseWriter, body map[string]interface{}, fp string) {
		resp := map[string]interface{}{
			"invite_id": "inv-abcdefghijklmnop", "bus_id": "testbus", "bus_cert_fingerprint": fp,
			"created_at": "2026-10-04T12:00:00Z", "expires_at": "2026-10-05T12:00:00Z",
		}
		status := http.StatusCreated
		if replay {
			resp["secret_unavailable"] = true
			status = http.StatusOK
		} else {
			resp["invite_secret"] = secret
		}
		stubWriteJSON(w, status, resp)
	}
}

func mint409(retryAfter bool) mintScript {
	return func(w http.ResponseWriter, _ map[string]interface{}, _ string) {
		if retryAfter {
			w.Header().Set("Retry-After", "1")
		}
		stubWriteJSON(w, http.StatusConflict, map[string]string{"error": "conflict"})
	}
}

const testInviteSecret = "s3cr3t-value-that-must-not-print"

func TestInviteMintOnlineSuccess(t *testing.T) {
	b, op, bodies := newMintStubBus(t, mintOK(testInviteSecret, false))
	fp := b.pin()
	m, err := op.MintInvite(context.Background(), OperatorInviteMintOptions{Label: "ci", TTL: 2 * time.Hour})
	if err != nil {
		t.Fatalf("MintInvite: %v", err)
	}
	b.checkNoFailures(t)
	if m.InviteID != "inv-abcdefghijklmnop" || m.BusID != "testbus" || m.BusCertFingerprint != fp ||
		m.BusAddress != op.BusURL() || m.SecretUnavailable || m.Secret() != testInviteSecret || m.Attempts != 1 {
		t.Fatalf("result = %s attempts=%d", m, m.Attempts)
	}
	// The body is exactly the three pinned fields.
	if len(*bodies) != 1 {
		t.Fatalf("requests = %d, want 1", len(*bodies))
	}
	body := (*bodies)[0]
	if len(body) != 3 || body["label"] != "ci" || fmt.Sprint(body["ttl_seconds"]) != "7200" {
		t.Fatalf("request body = %v", body)
	}
	key, _ := body["idempotency_key"].(string)
	if !strings.HasPrefix(key, "opmint-") || len(key) != len("opmint-")+32 || m.IdempotencyKey != key {
		t.Fatalf("generated key %q, result key %q", key, m.IdempotencyKey)
	}
	// The blob validates as `agent-busctl enrol --invite-file` validates it.
	inv := m.Invite()
	if inv == nil || inv.Validate() != nil || inv.InviteSecret != testInviteSecret || inv.BusAddress != op.BusURL() {
		t.Fatalf("Invite() = %v", inv)
	}
	// Redaction.
	for _, s := range []string{m.String(), fmt.Sprintf("%v", *m), fmt.Sprintf("%+v", m), fmt.Sprintf("%#v", m), fmt.Sprintf("%#v", *m)} {
		if strings.Contains(s, testInviteSecret) {
			t.Fatalf("a formatted result prints the secret: %s", s)
		}
	}
	if raw, _ := json.Marshal(m); strings.Contains(string(raw), testInviteSecret) {
		t.Fatalf("json.Marshal of the result carries the secret: %s", raw)
	}
}

func TestInviteMintOnlineRetryReturnsSecretUnavailable(t *testing.T) {
	_, op, bodies := newMintStubBus(t, mint409(true), mintOK("", true))
	m, err := op.MintInvite(context.Background(), OperatorInviteMintOptions{IdempotencyKey: "my-key.1"})
	if err != nil {
		t.Fatalf("MintInvite: %v", err)
	}
	if !m.SecretUnavailable || m.Secret() != "" || m.Invite() != nil || m.Attempts != 2 || m.IdempotencyKey != "my-key.1" {
		t.Fatalf("result = %s attempts=%d", m, m.Attempts)
	}
	for _, body := range *bodies {
		if body["idempotency_key"] != "my-key.1" {
			t.Fatalf("a retry changed the key: %v", *bodies)
		}
	}
}

func TestInviteMintOnline409KeyReuseIsNotRetried(t *testing.T) {
	_, op, bodies := newMintStubBus(t, mint409(false))
	_, err := op.MintInvite(context.Background(), OperatorInviteMintOptions{IdempotencyKey: "k"})
	if !errors.Is(err, ErrInviteMintKeyReused) || errors.Is(err, ErrInviteMintInFlight) {
		t.Fatalf("err = %v, want ErrInviteMintKeyReused", err)
	}
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindRejected || e.IdempotencyKey != "k" || e.Status != http.StatusConflict {
		t.Fatalf("err = %#v", err)
	}
	if len(*bodies) != 1 {
		t.Fatalf("requests = %d, want 1 (a key-reuse 409 is never retried)", len(*bodies))
	}
}

func TestInviteMintOnline409InFlightExhaustsAttempts(t *testing.T) {
	_, op, bodies := newMintStubBus(t, mint409(true))
	_, err := op.MintInvite(context.Background(), OperatorInviteMintOptions{IdempotencyKey: "k"})
	if !errors.Is(err, ErrInviteMintInFlight) || errors.Is(err, ErrInviteMintKeyReused) {
		t.Fatalf("err = %v, want ErrInviteMintInFlight", err)
	}
	if len(*bodies) != maxInviteMintAttempts {
		t.Fatalf("requests = %d, want %d", len(*bodies), maxInviteMintAttempts)
	}
}

func TestInviteMintOnlineRejectsAnInconsistentResponse(t *testing.T) {
	_, op, _ := newMintStubBus(t, func(w http.ResponseWriter, _ map[string]interface{}, fp string) {
		stubWriteJSON(w, http.StatusCreated, map[string]interface{}{
			"invite_id": "inv-abcdefghijklmnop", "bus_id": "testbus", "bus_cert_fingerprint": fp,
			"created_at": "2026-10-04T12:00:00Z", "expires_at": "2026-10-05T12:00:00Z",
			"invite_secret": testInviteSecret, "secret_unavailable": true,
		})
	})
	_, err := op.MintInvite(context.Background(), OperatorInviteMintOptions{})
	if KindOf(err) != KindServer || !strings.Contains(err.Error(), "inv-abcdefghijklmnop") || strings.Contains(err.Error(), testInviteSecret) {
		t.Fatalf("err = %v, want a KindServer error naming the invite and not its secret", err)
	}
}

// mintWithID answers a mint with an operator-chosen invite_id, used by
// TestMintInviteRefusesNonInviteShapedID to drive ids that pass
// serverIDPattern but not inviteIDShape.
func mintWithID(id string, secretUnavailable bool) mintScript {
	return func(w http.ResponseWriter, _ map[string]interface{}, fp string) {
		resp := map[string]interface{}{
			"invite_id": id, "bus_id": "testbus", "bus_cert_fingerprint": fp,
			"created_at": "2026-10-04T12:00:00Z", "expires_at": "2026-10-05T12:00:00Z",
		}
		status := http.StatusCreated
		if secretUnavailable {
			resp["secret_unavailable"] = true
			status = http.StatusOK
		} else {
			resp["invite_secret"] = testInviteSecret
		}
		stubWriteJSON(w, status, resp)
	}
}

// TestMintInviteRefusesNonInviteShapedID is
// b813eaeb-351c-4287-870b-a1684e085b88: mintedFromResponse must validate
// resp.InviteID against inviteIDShape (`^inv-[a-z2-7]{16,32}$`), not the
// looser serverIDPattern every other server-returned id uses — because this
// id is interpolated into the exit-11 / lostSecret remedy
// (secretUnavailableRemedy) as a literal `agent-bus operator invite revoke
// -id <id> -reason <why>` command line, and serverIDPattern alone would admit
// a value shaped like a flag or an injected argument there.
func TestMintInviteRefusesNonInviteShapedID(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{"uppercase", "inv-ABCDEFGHIJKLMNOP"},
		{"too short", "inv-abc"},
		{"no inv- prefix", "x.y-z"},
		{"bad base32 digit", "inv-abcdefghijklmnop1"},
		{"too long", "inv-" + strings.Repeat("a", 33)},
	}
	for _, tc := range cases {
		for _, secretUnavailable := range []bool{false, true} {
			name := tc.name + "/201"
			if secretUnavailable {
				name = tc.name + "/200 secret_unavailable"
			}
			t.Run(name, func(t *testing.T) {
				_, op, _ := newMintStubBus(t, mintWithID(tc.id, secretUnavailable))
				_, err := op.MintInvite(context.Background(), OperatorInviteMintOptions{})
				if err == nil {
					t.Fatalf("MintInvite succeeded with a non-invite-shaped id %q", tc.id)
				}
				if KindOf(err) != KindServer {
					t.Errorf("Kind = %v, want KindServer: %v", KindOf(err), err)
				}
				if strings.Contains(err.Error(), tc.id) {
					t.Errorf("error names the bad id %q, which must not reach a remedy that interpolates it: %v", tc.id, err)
				}
			})
		}
	}
	t.Run("a well-formed id passes", func(t *testing.T) {
		_, op, _ := newMintStubBus(t, mintOK(testInviteSecret, false))
		m, err := op.MintInvite(context.Background(), OperatorInviteMintOptions{})
		if err != nil {
			t.Fatalf("MintInvite: %v", err)
		}
		if m.InviteID != "inv-abcdefghijklmnop" {
			t.Errorf("InviteID = %q", m.InviteID)
		}
	})
}

func TestInviteMintOnlinePinMismatchIsNotRetried(t *testing.T) {
	dir, priv, certDER := writeTestOperatorIdentity(t)
	b := newOperatorStubBus(t, priv.Public().(ed25519.PublicKey), certDER, testOperatorID)
	op, err := NewOperator(OperatorConfig{
		BusURL:      b.srv.URL,
		BusPins:     []string{strings.Repeat("ab", 32)},
		OperatorID:  testOperatorID,
		IdentityDir: dir,
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewOperator: %v", err)
	}
	start := time.Now()
	_, err = op.MintInvite(context.Background(), OperatorInviteMintOptions{})
	if !errors.Is(err, ErrBusFingerprintMismatch) {
		t.Fatalf("err = %v, want ErrBusFingerprintMismatch", err)
	}
	// Three retries would wait at least 250+500+1000 ms; a single attempt does
	// not wait at all. The bound sits below the retry total, well above one
	// handshake, so a loaded -race run does not trip it.
	if d := time.Since(start); d >= 7*inviteMintBackoff {
		t.Fatalf("a pin mismatch took %s: it was retried", d)
	}
	if _, _, _, reqs := b.counts(); reqs != 0 {
		t.Fatalf("the stub bus served %d request(s) over a connection that failed the pin", reqs)
	}
}

func TestInviteMintOnlineRefusesBadInputLocally(t *testing.T) {
	_, op, bodies := newMintStubBus(t, mint409(false))
	for _, opts := range []OperatorInviteMintOptions{
		{TTL: -time.Second},
		{TTL: 1500 * time.Millisecond},
		{IdempotencyKey: "has space"},
		{IdempotencyKey: strings.Repeat("a", 129)},
	} {
		if _, err := op.MintInvite(context.Background(), opts); KindOf(err) != KindUsage {
			t.Errorf("%+v: err = %v, want KindUsage", opts, err)
		}
	}
	if len(*bodies) != 0 {
		t.Fatalf("a locally refused mint sent %d request(s)", len(*bodies))
	}
}
