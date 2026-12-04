package client

// PLUGIN-100: one credential store holds one client TLS keypair, and the bus
// binds that certificate to the agent it enrols. So one store holds one
// identity per bus.
//
//   - A fresh enrolment from a store that already holds an identity on the
//     target bus is refused LOCALLY, before anything is sent or written.
//   - The bus's 409 "client certificate is already bound" refusal of a fresh
//     attempt sent exactly once drops only that attempt's pending record.
//   - The same 409 after an in-call retry, or on a resumed attempt, KEEPS the
//     material: an earlier request under the key may have been applied.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// certBoundBody is the bus's exact 409 body for a client certificate already
// bound to another agent (internal/httpapi writeAuthError).
const certBoundBody = `{"error":"this client certificate is already bound to an agent; enrol with a fresh client keypair"}`

// sequencedEnrolHandler answers /v1/enroll with a 201 minting "<name>-<n>" for
// the first `succeed` requests, and with the cert-bound 409 after that. It
// counts every request that arrives.
func sequencedEnrolHandler(succeed int32, hits *int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(hits, 1)
		var req struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if n > succeed {
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(certBoundBody))
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(enrolResponseBody{
			AgentID:    "bus-testbus." + req.Name + "-1",
			BusID:      "bus-testbus",
			Name:       req.Name,
			EnrolledAt: time.Now().UTC().Format(time.RFC3339Nano),
		})
	})
}

func readFileOrFatal(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return b
}

func TestEnrolRefusesSecondIdentityOnSameBusLocally(t *testing.T) {
	t.Run("pinned bus: second fresh enrolment is refused before contact", func(t *testing.T) {
		cert := newSelfSignedBusCert(t)
		var hits int32
		bus := newTLSBus(t, cert, sequencedEnrolHandler(100, &hits))
		dir := t.TempDir()
		c, err := New(Config{BusURL: bus.URL(), BusFingerprint: fingerprintOf(cert).String(), IdentityDir: dir})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		first, err := c.Enrol(context.Background(), EnrolOptions{Name: "ledger", Save: true, MakeCurrent: true})
		if err != nil {
			t.Fatalf("first Enrol: %v", err)
		}
		storeBefore := readFileOrFatal(t, c.Store().Path())

		_, err = c.Enrol(context.Background(), EnrolOptions{Name: "second", Save: true})
		if err == nil {
			t.Fatal("a second enrolment onto the same bus from the same store succeeded; the bus would refuse it with a 409")
		}
		if got := atomic.LoadInt32(&hits); got != 1 {
			t.Fatalf("the bus received %d request(s), want 1: the second enrolment must be refused before contact", got)
		}
		if KindOf(err) != KindUsage || ExitCode(err) != ExitUsage {
			t.Fatalf("KindOf = %q, ExitCode = %d; want %q / %d", KindOf(err), ExitCode(err), KindUsage, ExitUsage)
		}
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("not a *Error: %v", err)
		}
		for _, want := range []string{first.AgentID, "one identity per bus", "client TLS certificate"} {
			if !strings.Contains(e.Message, want) {
				t.Errorf("message lacks %q: %s", want, e.Message)
			}
		}
		for _, want := range []string{"git worktree", "--identity <dir>", "Nothing was sent", "invite was not used"} {
			if !strings.Contains(e.Remedy, want) {
				t.Errorf("remedy lacks %q: %s", want, e.Remedy)
			}
		}
		if after := readFileOrFatal(t, c.Store().Path()); !bytes.Equal(storeBefore, after) {
			t.Errorf("the local refusal changed the store; it must write nothing\nbefore: %s\nafter:  %s", storeBefore, after)
		}
	})

	t.Run("same bus at another address is matched by fingerprint", func(t *testing.T) {
		cert := newSelfSignedBusCert(t)
		var hits int32
		bus := newTLSBus(t, cert, sequencedEnrolHandler(100, &hits))
		dir := t.TempDir()
		pin := fingerprintOf(cert).String()
		c, err := New(Config{BusURL: bus.URL(), BusFingerprint: pin, IdentityDir: dir})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c.Enrol(context.Background(), EnrolOptions{Name: "ledger", Save: true, MakeCurrent: true}); err != nil {
			t.Fatalf("first Enrol: %v", err)
		}
		other := strings.Replace(bus.URL(), "127.0.0.1", "localhost", 1)
		c2, err := New(Config{BusURL: other, BusFingerprint: pin, IdentityDir: dir})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c2.Enrol(context.Background(), EnrolOptions{Name: "second", Save: true}); KindOf(err) != KindUsage {
			t.Fatalf("Enrol at %s = %v, want the local same-bus refusal", other, err)
		}
		if got := atomic.LoadInt32(&hits); got != 1 {
			t.Fatalf("the bus received %d request(s), want 1", got)
		}
	})

	t.Run("a different bus is not refused", func(t *testing.T) {
		certA, certB := newSelfSignedBusCert(t), newSelfSignedBusCert(t)
		var hitsA, hitsB int32
		busA := newTLSBus(t, certA, sequencedEnrolHandler(100, &hitsA))
		busB := newTLSBus(t, certB, sequencedEnrolHandler(100, &hitsB))
		dir := t.TempDir()
		ca, err := New(Config{BusURL: busA.URL(), BusFingerprint: fingerprintOf(certA).String(), IdentityDir: dir})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := ca.Enrol(context.Background(), EnrolOptions{Name: "ledger", Save: true, MakeCurrent: true}); err != nil {
			t.Fatalf("Enrol on bus A: %v", err)
		}
		cb, err := New(Config{BusURL: busB.URL(), BusFingerprint: fingerprintOf(certB).String(), IdentityDir: dir})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := cb.Enrol(context.Background(), EnrolOptions{Name: "ledger", Save: true}); err != nil {
			t.Fatalf("Enrol on a DIFFERENT bus from the same store was refused: %v", err)
		}
	})

	t.Run("a bus replaced at the same address with a new certificate is not refused", func(t *testing.T) {
		homeCert, oldCert, newCert := newSelfSignedBusCert(t), newSelfSignedBusCert(t), newSelfSignedBusCert(t)
		var homeHits, hits int32
		home := newTLSBus(t, homeCert, sequencedEnrolHandler(100, &homeHits))
		bus := newTLSBus(t, oldCert, sequencedEnrolHandler(100, &hits))
		dir := t.TempDir()
		enrol := func(url string, cert tls.Certificate, name string, current bool) error {
			t.Helper()
			c, err := New(Config{BusURL: url, BusFingerprint: fingerprintOf(cert).String(), IdentityDir: dir})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			_, err = c.Enrol(context.Background(), EnrolOptions{Name: name, Save: true, MakeCurrent: current})
			return err
		}
		// The selected identity is on another bus, so the selected identity's
		// stored pin (resolvePins) does not decide this case; identityOnBus does.
		if err := enrol(home.URL(), homeCert, "home", true); err != nil {
			t.Fatalf("Enrol on the home bus: %v", err)
		}
		if err := enrol(bus.URL(), oldCert, "ledger", false); err != nil {
			t.Fatalf("Enrol on the old bus: %v", err)
		}
		// The bus is replaced at the same host and port with a new certificate.
		bus.serve(newCert)
		if err := enrol(bus.URL(), newCert, "ledger2", false); err != nil {
			t.Fatalf("an enrolment onto a different bus at the same address failed: %v", err)
		}
		if got := atomic.LoadInt32(&hits); got != 2 {
			t.Fatalf("the replaced bus received %d request(s) in total, want 2", got)
		}
	})

	t.Run("plaintext loopback bus presents no certificate and is not refused", func(t *testing.T) {
		var hits int32
		srv := httptest.NewServer(sequencedEnrolHandler(100, &hits))
		defer srv.Close()
		dir := t.TempDir()
		c, err := New(Config{BusURL: srv.URL, IdentityDir: dir})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		for _, name := range []string{"one", "two"} {
			if _, err := c.Enrol(context.Background(), EnrolOptions{Name: name, Save: true}); err != nil {
				t.Fatalf("Enrol %s on a plaintext bus: %v", name, err)
			}
		}
	})

	t.Run("a resume of an earlier attempt is not refused", func(t *testing.T) {
		cert := newSelfSignedBusCert(t)
		var hits int32
		bus := newTLSBus(t, cert, sequencedEnrolHandler(100, &hits))
		dir := t.TempDir()
		pin := fingerprintOf(cert).String()
		c, err := New(Config{BusURL: bus.URL(), BusFingerprint: pin, IdentityDir: dir})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		// An interrupted attempt: its pending record is on disk.
		if _, err := c.Store().ClaimEnrolment(pendingEnrolment{
			IdempotencyKey: "resume-me",
			Name:           "second",
			BusURL:         bus.URL(),
			PrivateKeySeed: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			CreatedAt:      time.Now().UTC().Format(time.RFC3339Nano),
		}, time.Now()); err != nil {
			t.Fatalf("seeding a pending record: %v", err)
		}
		if _, err := c.Enrol(context.Background(), EnrolOptions{Name: "ledger", Save: true, MakeCurrent: true}); err != nil {
			t.Fatalf("first Enrol: %v", err)
		}
		before := atomic.LoadInt32(&hits)
		if _, err := c.Enrol(context.Background(), EnrolOptions{Name: "second", Save: true, IdempotencyKey: "resume-me"}); err != nil {
			t.Fatalf("resuming an earlier attempt was refused: %v", err)
		}
		if got := atomic.LoadInt32(&hits); got != before+1 {
			t.Fatalf("the resume sent %d request(s), want 1", got-before)
		}
	})
}

func TestEnrolCertBoundRefusalDropsOnlyThisAttempt(t *testing.T) {
	// The store already holds an identity on bus A. Bus B answers the
	// cert-bound 409 (the store's certificate is bound there to an agent this
	// store no longer lists, e.g. after a local logout).
	certA, certB := newSelfSignedBusCert(t), newSelfSignedBusCert(t)
	var hitsA, hitsB int32
	busA := newTLSBus(t, certA, sequencedEnrolHandler(100, &hitsA))
	busB := newTLSBus(t, certB, sequencedEnrolHandler(0, &hitsB))
	dir := t.TempDir()

	ca, err := New(Config{BusURL: busA.URL(), BusFingerprint: fingerprintOf(certA).String(), IdentityDir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	held, err := ca.Enrol(context.Background(), EnrolOptions{Name: "ledger", Save: true, MakeCurrent: true})
	if err != nil {
		t.Fatalf("Enrol on bus A: %v", err)
	}
	credBefore, err := ca.Store().Resolve(held.AgentID)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	certPath := filepath.Join(dir, ClientTLSDirName, ClientCertFileName)
	keyPath := filepath.Join(dir, ClientTLSDirName, ClientKeyFileName)
	certBefore, keyBefore := readFileOrFatal(t, certPath), readFileOrFatal(t, keyPath)

	cb, err := New(Config{BusURL: busB.URL(), BusFingerprint: fingerprintOf(certB).String(), IdentityDir: dir})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = cb.Enrol(context.Background(), EnrolOptions{Name: "second", Save: true, IdempotencyKey: "fresh-key"})
	if err == nil {
		t.Fatal("Enrol against a bus answering the cert-bound 409 succeeded")
	}
	if got := atomic.LoadInt32(&hitsB); got != 1 {
		t.Fatalf("bus B received %d request(s), want exactly 1", got)
	}
	if ExitCode(err) != ExitRejected {
		t.Fatalf("ExitCode = %d, want %d", ExitCode(err), ExitRejected)
	}
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("not a *Error: %v", err)
	}
	for _, want := range []string{"nothing was applied", "invite was not spent", "has been removed", "one identity per bus", "git worktree"} {
		if !strings.Contains(e.Remedy, want) {
			t.Errorf("remedy lacks %q: %s", want, e.Remedy)
		}
	}
	if strings.Contains(e.Remedy, "idempotency key was reused") || strings.Contains(e.Remedy, "KEPT") {
		t.Errorf("remedy names the wrong cause or claims the material was kept: %s", e.Remedy)
	}

	// Only this attempt's pending record is gone.
	if _, found, perr := cb.Store().FindPending("fresh-key", busB.URL()); perr != nil || found {
		t.Fatalf("FindPending after a definite refusal: found=%v err=%v; the attempt's key material must be removed", found, perr)
	}
	// The existing identity and the client TLS material are untouched.
	credAfter, err := cb.Store().Resolve(held.AgentID)
	if err != nil {
		t.Fatalf("the existing identity is gone after the cleanup: %v", err)
	}
	if credAfter.PrivateKeySeed != credBefore.PrivateKeySeed || credAfter.MessagingKeySeed != credBefore.MessagingKeySeed || credAfter.BusURL != credBefore.BusURL {
		t.Error("the cleanup changed the existing identity's credential")
	}
	if !bytes.Equal(certBefore, readFileOrFatal(t, certPath)) || !bytes.Equal(keyBefore, readFileOrFatal(t, keyPath)) {
		t.Error("the cleanup changed the client TLS material, which belongs to the existing identity")
	}
	ids, current, err := cb.Store().List()
	if err != nil || len(ids) != 1 || current != held.AgentID {
		t.Errorf("store after cleanup: ids=%v current=%q err=%v; want only %s, still current", ids, current, err, held.AgentID)
	}
}

func TestEnrolCertBoundRefusalKeepsMaterialWhenAnEarlierRequestMayHaveLanded(t *testing.T) {
	newBus := func(t *testing.T) *httptest.Server {
		var hits int32
		srv := httptest.NewServer(sequencedEnrolHandler(0, &hits))
		t.Cleanup(srv.Close)
		return srv
	}

	t.Run("after an in-call retry", func(t *testing.T) {
		// A PINNED bus, so every drop condition but the send count holds:
		// the first request is cut off mid-response (the client sees a
		// network failure and retries), the second gets the cert-bound 409.
		cert := newSelfSignedBusCert(t)
		var hits int32
		bus := newTLSBus(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if atomic.AddInt32(&hits, 1) == 1 {
				panic(http.ErrAbortHandler)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(certBoundBody))
		}))
		c, err := New(Config{
			BusURL: bus.URL(), BusFingerprint: fingerprintOf(cert).String(), IdentityDir: t.TempDir(),
			Retry: RetryPolicy{Attempts: 2, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = c.Enrol(context.Background(), EnrolOptions{Name: "second", Save: true, IdempotencyKey: "retried-key"})
		if err == nil {
			t.Fatal("Enrol succeeded")
		}
		if got := atomic.LoadInt32(&hits); got != 2 {
			t.Fatalf("the bus saw %d request(s), want 2 (one cut off, one 409): %v", got, err)
		}
		if _, found, _ := c.Store().FindPending("retried-key", bus.URL()); !found {
			t.Fatal("the pending record was dropped after an in-call retry; the first attempt may have been applied")
		}
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("not a *Error: %v", err)
		}
		if !strings.Contains(e.Remedy, "KEPT") || !strings.Contains(e.Remedy, "one identity per bus") {
			t.Errorf("remedy must say the material is KEPT and name the cause: %s", e.Remedy)
		}
		if strings.Contains(e.Remedy, "invite was not spent") {
			t.Errorf("remedy claims the invite was not spent when an earlier request may have landed: %s", e.Remedy)
		}
	})

	t.Run("on a plaintext URL, where no client certificate is presented", func(t *testing.T) {
		// A single request, fresh material: every drop condition but one
		// holds. A plaintext connection presents no client certificate, so a
		// cert-bound 409 there is not genuine (whatever answered may have
		// forwarded the request and had it applied) and the material is kept.
		srv := newBus(t)
		c, err := New(Config{BusURL: srv.URL, IdentityDir: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c.Enrol(context.Background(), EnrolOptions{Name: "second", Save: true, IdempotencyKey: "plain-key"}); err == nil {
			t.Fatal("Enrol succeeded")
		}
		if _, found, _ := c.Store().FindPending("plain-key", srv.URL); !found {
			t.Fatal("the pending record was dropped on a cert-bound 409 received over plaintext")
		}
	})

	t.Run("on a resumed attempt", func(t *testing.T) {
		srv := newBus(t)
		c, err := New(Config{BusURL: srv.URL, IdentityDir: t.TempDir()})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		if _, err := c.Store().ClaimEnrolment(pendingEnrolment{
			IdempotencyKey: "resumed-key",
			Name:           "second",
			BusURL:         srv.URL,
			PrivateKeySeed: "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
			CreatedAt:      time.Now().UTC().Format(time.RFC3339Nano),
		}, time.Now()); err != nil {
			t.Fatalf("seeding a pending record: %v", err)
		}
		if _, err := c.Enrol(context.Background(), EnrolOptions{Name: "second", Save: true, IdempotencyKey: "resumed-key"}); err == nil {
			t.Fatal("Enrol succeeded")
		}
		if _, found, _ := c.Store().FindPending("resumed-key", srv.URL); !found {
			t.Fatal("a resumed attempt's pending record was dropped on the cert-bound 409")
		}
	})
}
