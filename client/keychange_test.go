package client

// PLUGIN-60: Read's sender-key check. A pinned sender's message that fails
// verification while the bus attests a DIFFERENT key (in a bundle that
// verifies under the invite's bus signing key) is rejected as key_changed;
// a quarantined message carries the bus-attested fingerprint, labelled
// bus-asserted and unapproved. Nothing is ever pinned by Read.
//
// Every test here drives the real Client.Read against an httptest stub bus
// that serves a real attest.Sign bundle.

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/attest"
)

const kcReader = "bus-x.agent-1"

// kcBus stands up a stub bus for kcReader that serves `served` on the read
// route and answers /v1/keys/bundle with bundle(agentID). The reader's
// credential holds busSigning (base64; "" for a pre-CRYPTO-4 identity). The
// stub's automatic pinning is OFF: each test pins exactly what it means to.
func kcBus(t *testing.T, busSigning string, served []Message, bundle func(w http.ResponseWriter, agentID string)) (*stubBus, *Client, *int64) {
	t.Helper()
	var bundleCalls int64
	b := newStubBus(t, kcReader, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case routeKeyBundle:
			atomic.AddInt64(&bundleCalls, 1)
			bundle(w, r.URL.Query().Get("agent_id"))
		case routeMessages, routeWait:
			stubWriteJSON(w, http.StatusOK, Batch{Messages: served, Cursor: "cursor-after"})
		default:
			http.NotFound(w, r)
		}
	})
	b.NoAutoPin = true
	s, err := OpenStore(b.Dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	cred, err := s.Resolve(kcReader)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	cred.BusSigningPublicKey = busSigning
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
	return b, b.client(t, nil), &bundleCalls
}

// kcAttest serves a bundle for agentID binding key, signed by busPriv exactly
// as the bus signs one (attest.Sign).
func kcAttest(t *testing.T, busPriv ed25519.PrivateKey, key func(agentID string) ed25519.PublicKey) func(http.ResponseWriter, string) {
	return func(w http.ResponseWriter, agentID string) {
		now := time.Now()
		a, err := attest.Sign(busPriv, "bus-x", agentID, key(agentID), 42, now, now.Add(time.Hour))
		if err != nil {
			t.Errorf("attest.Sign: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		stubWriteJSON(w, http.StatusOK, a)
	}
}

func kcRing(b *stubBus) *DirKeyRing {
	return NewDirKeyRing(filepath.Join(b.Dir, TrustedKeysDirName))
}

func kcPin(t *testing.T, b *stubBus, id string, pub ed25519.PublicKey) {
	t.Helper()
	if _, err := kcRing(b).PinIfAbsent(id, pub); err != nil {
		t.Fatalf("PinIfAbsent(%s): %v", id, err)
	}
}

func kcRead(t *testing.T, c *Client) Batch {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	batch, err := c.Read(ctx, ReadOptions{})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return batch
}

// TestReadKeyChangedIsHardFailure is PLUGIN-60's proof. alice is pinned under
// her OLD key; the bus now attests her NEW key and serves messages signed with
// it. Read must: deliver none of them; reject each as key_changed with both
// fingerprints; discard the bodies (not in the batch, not in the quarantine);
// leave the pin unchanged; advance the cursor; and fetch the bundle ONCE for
// the sender, not once per message.
func TestReadKeyChangedIsHardFailure(t *testing.T) {
	const alice = "bus-x.alice-1"
	const poison = "POISON-BODY-PLUGIN60"
	busPub, busPriv := kbKey(t)
	oldPub, _ := kbKey(t)
	newPub, _ := stubSenderKey(alice) // stubMessage signs with this key

	served := []Message{
		stubMessage(1, alice, poison+" one"),
		stubMessage(2, alice, poison+" two"),
		stubMessage(3, alice, poison+" three"),
	}
	b, c, calls := kcBus(t, base64.StdEncoding.EncodeToString(busPub), served,
		kcAttest(t, busPriv, func(string) ed25519.PublicKey { return newPub }))
	kcPin(t, b, alice, oldPub)

	batch := kcRead(t, c)

	if len(batch.Messages) != 0 {
		t.Fatalf("delivered %d message(s) from a sender whose key changed; want 0", len(batch.Messages))
	}
	if len(batch.Quarantined) != 0 {
		t.Fatalf("quarantined %d message(s) from a PINNED sender; a key change is a rejection, not a quarantine", len(batch.Quarantined))
	}
	if len(batch.Rejected) != len(served) {
		t.Fatalf("rejected %d, want %d: %+v", len(batch.Rejected), len(served), batch.Rejected)
	}
	for _, rj := range batch.Rejected {
		if rj.Reason != RejectedKeyChanged {
			t.Errorf("message %s: reason %q, want %q (detail %q)", rj.MessageID, rj.Reason, RejectedKeyChanged, rj.Detail)
		}
		if rj.PinnedFingerprint != MessagingKeyFingerprint(oldPub) {
			t.Errorf("message %s: pinned_fingerprint %q, want the pinned (old) key's", rj.MessageID, rj.PinnedFingerprint)
		}
		if rj.AttestedFingerprint != MessagingKeyFingerprint(newPub) {
			t.Errorf("message %s: attested_fingerprint %q, want the attested (new) key's", rj.MessageID, rj.AttestedFingerprint)
		}
		if !strings.Contains(rj.Detail, "signature_does_not_verify") || !strings.Contains(rj.Detail, "KEY CHANGED") {
			t.Errorf("message %s: detail %q must say KEY CHANGED and name the failed check", rj.MessageID, rj.Detail)
		}
		if strings.Contains(rj.Detail, poison) {
			t.Errorf("message %s: the body leaked into the detail", rj.MessageID)
		}
	}
	raw, _ := json.Marshal(batch)
	if strings.Contains(string(raw), poison) {
		t.Errorf("the body reached the batch: %s", raw)
	}

	// Never re-pinned: the trust store still holds the OLD key.
	got, err := kcRing(b).MessagingKey(alice)
	if err != nil || !got.Equal(oldPub) {
		t.Errorf("pin for %s after Read = %x, %v; want the old key unchanged", alice, got, err)
	}
	// Discarded, not held.
	if held, err := c.quarantineStore().List(alice); err != nil || len(held) != 0 {
		t.Errorf("quarantine for %s holds %d entries (%v); a key_changed body is discarded", alice, len(held), err)
	}
	if batch.Cursor != "cursor-after" {
		t.Errorf("cursor %q, want it advanced past the rejected messages", batch.Cursor)
	}
	if n := atomic.LoadInt64(calls); n != 1 {
		t.Errorf("bundle fetched %d times for one sender in one Read; want 1", n)
	}
	// Loud: a store warning names the change.
	found := false
	for _, w := range c.store.Warnings() {
		if strings.Contains(w, "KEY CHANGED") && strings.Contains(w, MessagingKeyFingerprint(newPub)) {
			found = true
		}
	}
	if !found {
		t.Errorf("no KEY CHANGED store warning; got %q", c.store.Warnings())
	}
}

// TestReadSenderKeyCheckKeepsReasonWhenNotAKeyChange: a pinned sender's
// message fails, but the check cannot show a key change. The original reason
// stays.
func TestReadSenderKeyCheckKeepsReasonWhenNotAKeyChange(t *testing.T) {
	const alice = "bus-x.alice-1"
	busPub, busPriv := kbKey(t)
	_, otherBusPriv := kbKey(t)
	pinned, _ := kbKey(t)
	signedBy, _ := stubSenderKey(alice)
	busB64 := base64.StdEncoding.EncodeToString(busPub)

	cases := []struct {
		name      string
		busSign   string
		bundle    func(t *testing.T) func(http.ResponseWriter, string)
		wantCalls int64
	}{
		{"the attested key equals the pin", busB64, func(t *testing.T) func(http.ResponseWriter, string) {
			return kcAttest(t, busPriv, func(string) ed25519.PublicKey { return pinned })
		}, 1},
		{"the bundle is signed by a different bus key", busB64, func(t *testing.T) func(http.ResponseWriter, string) {
			return kcAttest(t, otherBusPriv, func(string) ed25519.PublicKey { return signedBy })
		}, 1},
		{"the bus refuses the bundle", busB64, func(t *testing.T) func(http.ResponseWriter, string) {
			return func(w http.ResponseWriter, _ string) {
				stubWriteJSON(w, http.StatusNotFound, map[string]string{"error": "x", "code": "key_bundle_unknown_agent"})
			}
		}, 1},
		{"the identity holds no bus signing key", "", func(t *testing.T) func(http.ResponseWriter, string) {
			return kcAttest(t, busPriv, func(string) ed25519.PublicKey { return signedBy })
		}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, c, calls := kcBus(t, tc.busSign, []Message{stubMessage(1, alice, "hi")}, tc.bundle(t))
			kcPin(t, b, alice, pinned)
			batch := kcRead(t, c)
			if len(batch.Messages) != 0 || len(batch.Rejected) != 1 {
				t.Fatalf("messages %d rejected %d, want 0 and 1", len(batch.Messages), len(batch.Rejected))
			}
			rj := batch.Rejected[0]
			if rj.Reason != RejectedSignatureInvalid || rj.PinnedFingerprint != "" || rj.AttestedFingerprint != "" {
				t.Errorf("rejection = %+v, want reason %q and no fingerprints", rj, RejectedSignatureInvalid)
			}
			if n := atomic.LoadInt64(calls); n != tc.wantCalls {
				t.Errorf("bundle calls %d, want %d", n, tc.wantCalls)
			}
			if got, err := kcRing(b).MessagingKey(alice); err != nil || !got.Equal(pinned) {
				t.Errorf("pin changed: %x, %v", got, err)
			}
		})
	}
}

// TestReadQuarantineCarriesBusAssertedFingerprint: an unpinned sender's
// message is quarantined with the attested fingerprint, labelled
// bus_asserted_unapproved, and the sender is NOT pinned.
func TestReadQuarantineCarriesBusAssertedFingerprint(t *testing.T) {
	const bob = "bus-x.bob-1"
	busPub, busPriv := kbKey(t)
	bobPub, _ := stubSenderKey(bob)
	b, c, calls := kcBus(t, base64.StdEncoding.EncodeToString(busPub),
		[]Message{stubMessage(1, bob, "one"), stubMessage(2, bob, "two")},
		kcAttest(t, busPriv, func(string) ed25519.PublicKey { return bobPub }))

	batch := kcRead(t, c)
	if len(batch.Quarantined) != 2 || len(batch.Messages) != 0 || len(batch.Rejected) != 0 {
		t.Fatalf("quarantined %d messages %d rejected %d, want 2 0 0", len(batch.Quarantined), len(batch.Messages), len(batch.Rejected))
	}
	for _, q := range batch.Quarantined {
		if q.Fingerprint != MessagingKeyFingerprint(bobPub) || q.FingerprintStatus != FingerprintBusAssertedUnapproved || q.FingerprintError != "" {
			t.Errorf("notice %+v, want the attested fingerprint labelled %q", q, FingerprintBusAssertedUnapproved)
		}
	}
	if _, err := kcRing(b).MessagingKey(bob); err == nil {
		t.Errorf("Read pinned %s; it must never pin", bob)
	}
	if n := atomic.LoadInt64(calls); n != 1 {
		t.Errorf("bundle calls %d for one sender, want 1", n)
	}
}

// TestReadQuarantineFingerprintFailureNeverBlocks: every way of failing to get
// the fingerprint still quarantines the body, with an empty fingerprint and a
// closed-vocabulary reason.
func TestReadQuarantineFingerprintFailureNeverBlocks(t *testing.T) {
	const bob = "bus-x.bob-1"
	busPub, busPriv := kbKey(t)
	_, otherBusPriv := kbKey(t)
	bobPub, _ := stubSenderKey(bob)
	busB64 := base64.StdEncoding.EncodeToString(busPub)

	cases := []struct {
		name    string
		busSign string
		from    string
		timeout time.Duration
		bundle  func(t *testing.T) func(http.ResponseWriter, string)
		want    string
	}{
		{"bundle signed by another bus key", busB64, bob, 0, func(t *testing.T) func(http.ResponseWriter, string) {
			return kcAttest(t, otherBusPriv, func(string) ed25519.PublicKey { return bobPub })
		}, FingerprintErrorBundleInvalid},
		{"bus refuses", busB64, bob, 0, func(t *testing.T) func(http.ResponseWriter, string) {
			return func(w http.ResponseWriter, _ string) {
				stubWriteJSON(w, http.StatusConflict, map[string]string{"error": "x", "code": "key_bundle_no_messaging_key"})
			}
		}, FingerprintErrorBusRefused},
		{"bus errors", busB64, bob, 0, func(t *testing.T) func(http.ResponseWriter, string) {
			return func(w http.ResponseWriter, _ string) { w.WriteHeader(http.StatusBadRequest) }
		}, FingerprintErrorFetchFailed},
		{"no bus signing key", "", bob, 0, func(t *testing.T) func(http.ResponseWriter, string) {
			return kcAttest(t, busPriv, func(string) ed25519.PublicKey { return bobPub })
		}, FingerprintErrorNoBusSigningKey},
		{"sender on another bus", busB64, "bus-y.carol-1", 0, func(t *testing.T) func(http.ResponseWriter, string) {
			return kcAttest(t, busPriv, func(string) ed25519.PublicKey { return bobPub })
		}, FingerprintErrorOtherBus},
		{"slow bus", busB64, bob, 300 * time.Millisecond, func(t *testing.T) func(http.ResponseWriter, string) {
			return func(w http.ResponseWriter, r string) { time.Sleep(3 * time.Second); w.WriteHeader(http.StatusOK) }
		}, FingerprintErrorFetchFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			b, _, _ := kcBus(t, tc.busSign, []Message{stubMessage(1, tc.from, "held")}, tc.bundle(t))
			c := b.client(t, func(cfg *Config) {
				if tc.timeout > 0 {
					cfg.Timeout = tc.timeout
				}
			})
			start := time.Now()
			batch := kcRead(t, c)
			if el := time.Since(start); el > 2*time.Second {
				t.Errorf("Read took %s; a slow bundle fetch must not hold up the read", el)
			}
			if len(batch.Quarantined) != 1 || len(batch.Rejected) != 0 {
				t.Fatalf("quarantined %d rejected %d (%+v), want 1 0", len(batch.Quarantined), len(batch.Rejected), batch.Rejected)
			}
			q := batch.Quarantined[0]
			if q.Fingerprint != "" || q.FingerprintStatus != FingerprintUnavailable || q.FingerprintError != tc.want {
				t.Errorf("notice %+v, want empty fingerprint, status %q, error %q", q, FingerprintUnavailable, tc.want)
			}
			if held, err := c.quarantineStore().List(tc.from); err != nil || len(held) != 1 {
				t.Errorf("held %d (%v), want the body held", len(held), err)
			}
		})
	}
}

// TestReadSenderKeyCheckBudget: many distinct unknown senders in one batch
// cost at most keyCheckMaxFetches bundle requests; the rest are quarantined
// with fetch_budget_exhausted.
func TestReadSenderKeyCheckBudget(t *testing.T) {
	busPub, busPriv := kbKey(t)
	var served []Message
	for i := 1; i <= keyCheckMaxFetches+4; i++ {
		served = append(served, stubMessage(uint64(i), fmt.Sprintf("bus-x.s-%d", i), "x"))
	}
	_, c, calls := kcBus(t, base64.StdEncoding.EncodeToString(busPub), served,
		kcAttest(t, busPriv, func(id string) ed25519.PublicKey { p, _ := stubSenderKey(id); return p }))
	batch := kcRead(t, c)
	if n := atomic.LoadInt64(calls); n != keyCheckMaxFetches {
		t.Errorf("bundle calls %d, want %d", n, keyCheckMaxFetches)
	}
	var withFP, exhausted int
	for _, q := range batch.Quarantined {
		switch {
		case q.FingerprintStatus == FingerprintBusAssertedUnapproved:
			withFP++
		case q.FingerprintError == FingerprintErrorBudgetExhausted:
			exhausted++
		}
	}
	if len(batch.Quarantined) != len(served) || withFP != keyCheckMaxFetches || exhausted != 4 {
		t.Errorf("quarantined %d (with fingerprint %d, budget exhausted %d), want %d (%d, 4)",
			len(batch.Quarantined), withFP, exhausted, len(served), keyCheckMaxFetches)
	}
}

// TestReadSenderKeyCheckMalformedPinIsNotAKeyChange: an embedder's KeyRing
// that returns a key of the wrong length is an operator fault
// (malformed_trusted_key), never relabelled key_changed (security gate).
func TestReadSenderKeyCheckMalformedPinIsNotAKeyChange(t *testing.T) {
	const alice = "bus-x.alice-1"
	busPub, busPriv := kbKey(t)
	newPub, _ := stubSenderKey(alice)
	b, _, calls := kcBus(t, base64.StdEncoding.EncodeToString(busPub), []Message{stubMessage(1, alice, "hi")},
		kcAttest(t, busPriv, func(string) ed25519.PublicKey { return newPub }))
	short := ed25519.PublicKey(make([]byte, 16))
	c := b.client(t, func(cfg *Config) { cfg.KeyRing = stubOneKeyRing{id: alice, pub: short} })
	batch := kcRead(t, c)
	if len(batch.Rejected) != 1 || batch.Rejected[0].Reason != RejectedMalformedKey || batch.Rejected[0].AttestedFingerprint != "" {
		t.Fatalf("rejected %+v, want one %q with no fingerprints", batch.Rejected, RejectedMalformedKey)
	}
	if n := atomic.LoadInt64(calls); n != 1 {
		t.Errorf("bundle calls %d, want 1 (the check ran and was not applied)", n)
	}
}

// TestReadSenderKeyCheckHalfDeadline: with a caller deadline, the key check
// spends at most half of what remains, so a slow bundle route cannot use up
// the caller's budget (a 3s hook).
func TestReadSenderKeyCheckHalfDeadline(t *testing.T) {
	busPub, _ := kbKey(t)
	_, c, _ := kcBus(t, base64.StdEncoding.EncodeToString(busPub), []Message{stubMessage(1, "bus-x.bob-1", "held")},
		func(w http.ResponseWriter, _ string) { time.Sleep(5 * time.Second); w.WriteHeader(http.StatusOK) })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	start := time.Now()
	batch, err := c.Read(ctx, ReadOptions{})
	el := time.Since(start)
	if err != nil {
		t.Fatalf("Read: %v (after %s)", err, el)
	}
	if el > 1500*time.Millisecond {
		t.Errorf("Read took %s with a 2s deadline; the key check may use at most half", el)
	}
	if len(batch.Quarantined) != 1 || batch.Quarantined[0].FingerprintError != FingerprintErrorFetchFailed {
		t.Errorf("quarantined %+v, want one with fetch_failed", batch.Quarantined)
	}
}
