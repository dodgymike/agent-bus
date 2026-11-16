package client

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// SIGN-9-FU-XBUS-PIN: TrustPeerByKey pins a user-supplied key for an agent on
// another bus, only when its fingerprint matches, never for a same-bus agent,
// and a relayed message from that sender is then delivered, not quarantined.

const (
	xbusLocalAgent  = "bus-x.agent-1"
	xbusRemotePeer  = "bus-o.carol-1"
	xbusSameBusPeer = "bus-x.peer-2"
)

func xbusClient(t *testing.T, served []Message) (*stubBus, *Client, *DirKeyRing) {
	t.Helper()
	bus := newStubBus(t, xbusLocalAgent, func(w http.ResponseWriter, r *http.Request) {
		stubWriteJSON(w, http.StatusOK, Batch{Messages: served, Cursor: "cursor-after"})
	})
	bus.NoAutoPin = true
	c := bus.client(t, nil)
	ring, ok := c.Config().KeyRing.(*DirKeyRing)
	if !ok {
		t.Fatalf("default KeyRing is %T, want *DirKeyRing", c.Config().KeyRing)
	}
	return bus, c, ring
}

func xbusAssertNothingPinned(t *testing.T, ring *DirKeyRing) {
	t.Helper()
	if keys, err := ring.List(); err != nil || len(keys) != 0 {
		t.Fatalf("trust store holds %v (err %v); nothing may be pinned", keys, err)
	}
}

func TestCrossBusPinOutcomes(t *testing.T) {
	pub, _ := stubSenderKey(xbusRemotePeer)
	b64 := base64.StdEncoding.EncodeToString(pub)
	fp := MessagingKeyFingerprint(pub)
	otherPub, _ := stubSenderKey("bus-o.someone-else")
	otherB64 := base64.StdEncoding.EncodeToString(otherPub)
	otherFP := MessagingKeyFingerprint(otherPub)

	t.Run("match pins as first_contact, user_supplied, with no request", func(t *testing.T) {
		bus, c, ring := xbusClient(t, nil)
		res, err := c.TrustPeerByKey(xbusRemotePeer, b64, fp)
		if err != nil {
			t.Fatalf("TrustPeerByKey: %v", err)
		}
		if res.Outcome != PinFirstContact || res.Source != TrustSourceUserSupplied || res.Fingerprint != fp ||
			res.PublicKey != b64 || res.AgentID != xbusRemotePeer || res.RemovedBefore || res.PreviousFingerprint != "" {
			t.Fatalf("result %+v", res)
		}
		got, err := ring.MessagingKey(xbusRemotePeer)
		if err != nil || !got.Equal(pub) {
			t.Fatalf("pinned %x (err %v), want %x", got, err, pub)
		}
		if n := len(bus.requests); n != 0 {
			t.Fatalf("%d requests to the bus; TrustPeerByKey must not contact any bus", n)
		}

		again, err := c.TrustPeerByKey(xbusRemotePeer, b64, fp)
		if err != nil || again.Outcome != PinAlreadyPinned || again.Source != TrustSourceUserSupplied {
			t.Fatalf("retry: %+v err %v, want already_pinned", again, err)
		}
	})

	t.Run("fingerprint mismatch: ErrTrustFingerprintMismatch, exit 17, nothing pinned", func(t *testing.T) {
		_, c, ring := xbusClient(t, nil)
		for _, tc := range []struct{ key, fp string }{{b64, otherFP}, {otherB64, fp}} {
			_, err := c.TrustPeerByKey(xbusRemotePeer, tc.key, tc.fp)
			if !errors.Is(err, ErrTrustFingerprintMismatch) || TrustExitCode(err) != ExitTrustFingerprintMismatch {
				t.Fatalf("err %v (exit %d), want ErrTrustFingerprintMismatch / %d", err, TrustExitCode(err), ExitTrustFingerprintMismatch)
			}
		}
		xbusAssertNothingPinned(t, ring)
	})

	t.Run("a same-bus id is refused as usage, nothing pinned", func(t *testing.T) {
		samePub, _ := stubSenderKey(xbusSameBusPeer)
		_, c, ring := xbusClient(t, nil)
		_, err := c.TrustPeerByKey(xbusSameBusPeer, base64.StdEncoding.EncodeToString(samePub), MessagingKeyFingerprint(samePub))
		if ExitCode(err) != ExitUsage || TrustExitCode(err) != ExitUsage {
			t.Fatalf("err %v (exit %d), want usage", err, ExitCode(err))
		}
		var ce *Error
		if !errors.As(err, &ce) || !strings.Contains(ce.Remedy, "--fingerprint") || strings.Contains(ce.Remedy, "--public-key <") {
			t.Fatalf("remedy %q must point at the bus-attested --fingerprint path", ce.Remedy)
		}
		xbusAssertNothingPinned(t, ring)
	})

	// Since task 3620e131 the letter-case check (CheckTrustPeerIDCase) runs
	// first and refuses these with the correct spelling, as `trust add` did
	// already; the same-bus refusal below it is still reached by an exact
	// own-bus id (previous subtest). Either way: exit 2, nothing pinned.
	// The case-insensitive same-bus comparison itself is asserted by
	// TestSameBusIgnoringCase.
	t.Run("an own-bus id in another letter case is refused, naming the bus spelling", func(t *testing.T) {
		_, c, ring := xbusClient(t, nil)
		for _, id := range []string{"BUS-X.peer-2", "Bus-X.peer-2", "bus-X.peer-2"} {
			_, err := c.TrustPeerByKey(id, b64, fp)
			var ce *Error
			if ExitCode(err) != ExitUsage || !errors.As(err, &ce) ||
				!strings.Contains(ce.Message, "this identity's bus bus-x in a different letter case") ||
				!strings.Contains(ce.Remedy, "did you mean bus-x.peer-2?") {
				t.Fatalf("%s: err %v, want the own-bus letter-case usage refusal", id, err)
			}
		}
		xbusAssertNothingPinned(t, ring)
	})

	t.Run("a different pinned key is refused with ErrPinConflict, exit 16, untouched", func(t *testing.T) {
		_, c, ring := xbusClient(t, nil)
		if _, err := ring.PinIfAbsent(xbusRemotePeer, otherPub); err != nil {
			t.Fatal(err)
		}
		_, err := c.TrustPeerByKey(xbusRemotePeer, b64, fp)
		if !errors.Is(err, ErrPinConflict) || TrustExitCode(err) != ExitKeyBundlePinMismatch {
			t.Fatalf("err %v (exit %d), want ErrPinConflict / %d", err, TrustExitCode(err), ExitKeyBundlePinMismatch)
		}
		if got, _ := ring.MessagingKey(xbusRemotePeer); !got.Equal(otherPub) {
			t.Fatalf("the pinned key was replaced")
		}
	})

	t.Run("after remove: key_change, then reinstated", func(t *testing.T) {
		_, c, ring := xbusClient(t, nil)
		if _, err := ring.PinIfAbsent(xbusRemotePeer, otherPub); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ring.Remove(xbusRemotePeer); err != nil {
			t.Fatal(err)
		}
		res, err := c.TrustPeerByKey(xbusRemotePeer, b64, fp)
		if err != nil || res.Outcome != PinKeyChange || res.PreviousFingerprint != otherFP || !res.RemovedBefore {
			t.Fatalf("result %+v err %v, want key_change from %s", res, err, otherFP)
		}
		again, err := c.TrustPeerByKey(xbusRemotePeer, b64, fp)
		if err != nil || again.Outcome != PinAlreadyPinned || again.PreviousFingerprint != otherFP || !again.RemovedBefore {
			t.Fatalf("retry %+v err %v; the previous fingerprint must survive a retry", again, err)
		}
		if _, _, err := ring.Remove(xbusRemotePeer); err != nil {
			t.Fatal(err)
		}
		back, err := c.TrustPeerByKey(xbusRemotePeer, b64, fp)
		if err != nil || back.Outcome != PinReinstated {
			t.Fatalf("result %+v err %v, want reinstated", back, err)
		}
	})
}

func TestCrossBusPinStrictKeyDecoding(t *testing.T) {
	pub, _ := stubSenderKey(xbusRemotePeer)
	b64 := base64.StdEncoding.EncodeToString(pub)
	fp := MessagingKeyFingerprint(pub)
	long := base64.StdEncoding.EncodeToString(append(append([]byte(nil), pub...), 0))
	short := base64.StdEncoding.EncodeToString(pub[:31])

	_, c, ring := xbusClient(t, nil)
	for name, bad := range map[string]string{
		"empty":               "",
		"leading space":       " " + b64,
		"trailing newline":    b64 + "\n",
		"embedded newline":    b64[:20] + "\n" + b64[20:],
		"embedded CR":         b64[:20] + "\r" + b64[20:],
		"tab":                 b64[:20] + "\t" + b64[20:],
		"unpadded":            strings.TrimRight(b64, "="),
		"url alphabet":        base64.URLEncoding.EncodeToString(pub),
		"non-canonical bits":  b64[:42] + "B=",
		"33 bytes":            long,
		"31 bytes":            short,
		"hex instead":         fp,
		"not base64 at all":   "!!!!" + b64[4:],
		"raw std no padding":  base64.RawStdEncoding.EncodeToString(pub),
		"double padding tail": b64 + "=",
	} {
		if _, err := ParseMessagingPublicKey(bad); ExitCode(err) != ExitUsage {
			t.Errorf("%s: ParseMessagingPublicKey err %v, want usage", name, err)
		}
		if _, err := c.TrustPeerByKey(xbusRemotePeer, bad, fp); ExitCode(err) != ExitUsage {
			t.Errorf("%s: TrustPeerByKey err %v, want usage", name, err)
		} else if strings.Contains(err.Error(), bad) && bad != "" {
			t.Errorf("%s: the error quotes the input: %v", name, err)
		}
	}
	if raw, err := ParseMessagingPublicKey(b64); err != nil || !ed25519.PublicKey(raw).Equal(pub) {
		t.Fatalf("the canonical key did not parse: %v", err)
	}
	// The fingerprint is parsed exactly as PLUGIN-62 parses it.
	for _, bad := range []string{strings.ToUpper(fp), fp[:63], " " + fp, "sha256:" + fp} {
		if _, err := c.TrustPeerByKey(xbusRemotePeer, b64, bad); ExitCode(err) != ExitUsage {
			t.Errorf("--fingerprint %q: err %v, want usage", bad, err)
		}
	}
	xbusAssertNothingPinned(t, ring)
}

// TestCrossBusPinBusAttestedRefusesCrossBusWithRemedy checks that the
// bus-attested path refuses an agent on another bus before any request and
// names the --public-key form.
func TestCrossBusPinBusAttestedRefusesCrossBusWithRemedy(t *testing.T) {
	bus, c, ring := xbusClient(t, nil)
	pub, _ := stubSenderKey(xbusRemotePeer)
	_, err := c.TrustPeerByFingerprint(context.Background(), xbusRemotePeer, MessagingKeyFingerprint(pub))
	var ce *Error
	if ExitCode(err) != ExitUsage || !errors.As(err, &ce) || !strings.Contains(ce.Remedy, "--public-key") {
		t.Fatalf("err %v, want usage naming --public-key", err)
	}
	if n := len(bus.calls(routeKeyBundle)); n != 0 {
		t.Fatalf("%d key-bundle requests; a cross-bus id must be refused before any request", n)
	}
	xbusAssertNothingPinned(t, ring)
}

// TestCrossBusPinRelayedMessageDelivered: a message relayed from another bus
// is quarantined while its sender is unpinned, and is delivered through
// SIGN-9's verification after TrustPeerByKey pins the sender's key.
func TestCrossBusPinRelayedMessageDelivered(t *testing.T) {
	relayed := Message{
		MessageID: "bus-x-10", Seq: 10, CorrelationKey: "bus-o-5",
		From: xbusRemotePeer, To: []string{xbusLocalAgent}, BusPath: []string{"bus-o", "bus-x"},
		TimestampMS: 1754130896789, Body: []byte("relayed from carol on bus-o"),
	}
	relayed = stubResign(rehash(relayed))
	if relayed.Signature == "" {
		t.Fatal("fixture: the relayed message did not get a signature")
	}
	_, c, _ := xbusClient(t, []Message{relayed})

	before, err := c.Read(context.Background(), ReadOptions{})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(before.Messages) != 0 || len(before.Quarantined) != 1 || before.Quarantined[0].From != xbusRemotePeer {
		t.Fatalf("before the pin: messages %d quarantined %+v; want the relayed message quarantined", len(before.Messages), before.Quarantined)
	}

	pub, _ := stubSenderKey(xbusRemotePeer)
	res, err := c.TrustPeerByKey(xbusRemotePeer, base64.StdEncoding.EncodeToString(pub), MessagingKeyFingerprint(pub))
	if err != nil || res.Outcome != PinFirstContact {
		t.Fatalf("TrustPeerByKey: %+v err %v", res, err)
	}

	after, err := c.Read(context.Background(), ReadOptions{})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(after.Messages) != 1 || string(after.Messages[0].Body) != string(relayed.Body) ||
		len(after.Quarantined) != 0 || len(after.Rejected) != 0 {
		t.Fatalf("after the pin: messages %d quarantined %d rejected %+v; want the relayed message delivered",
			len(after.Messages), len(after.Quarantined), after.Rejected)
	}
}

// TestCrossBusPinFileIsOrdinaryPin: the pin TrustPeerByKey writes is an
// ordinary trusted-keys entry, readable by trust list.
func TestCrossBusPinFileIsOrdinaryPin(t *testing.T) {
	bus, c, _ := xbusClient(t, nil)
	pub, _ := stubSenderKey(xbusRemotePeer)
	if _, err := c.TrustPeerByKey(xbusRemotePeer, base64.StdEncoding.EncodeToString(pub), MessagingKeyFingerprint(pub)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(bus.Dir, TrustedKeysDirName, xbusRemotePeer+".pub")); err != nil {
		t.Fatalf("pin file: %v", err)
	}
	keys, err := c.TrustedKeys()
	if err != nil || len(keys) != 1 || keys[0].AgentID != xbusRemotePeer {
		t.Fatalf("TrustedKeys %v err %v", keys, err)
	}
}

// TestTrustPeerByFingerprintBusIDCaseInsensitive: the early own-bus/cross-bus
// check ignores letter case, so a mixed-case spelling of the identity's own
// bus is not told to use --public-key (which would then refuse it as same-bus).
// A malformed id is still refused as usage.
func TestTrustPeerByFingerprintBusIDCaseInsensitive(t *testing.T) {
	pub, _ := stubSenderKey(xbusSameBusPeer)
	fp := MessagingKeyFingerprint(pub)

	t.Run("mixed-case own bus gets no cross-bus remedy", func(t *testing.T) {
		_, c, ring := xbusClient(t, nil)
		_, err := c.TrustPeerByFingerprint(context.Background(), "BUS-X.peer-2", fp)
		var ce *Error
		if errors.As(err, &ce) && (strings.Contains(ce.Remedy, "--public-key") || strings.Contains(ce.Message, "a bus attests only its own agents")) {
			t.Fatalf("own-bus id in other case got the cross-bus remedy: %v", err)
		}
		xbusAssertNothingPinned(t, ring)
	})

	t.Run("real other bus still gets the cross-bus remedy", func(t *testing.T) {
		_, c, _ := xbusClient(t, nil)
		_, err := c.TrustPeerByFingerprint(context.Background(), xbusRemotePeer, fp)
		var ce *Error
		if ExitCode(err) != ExitUsage || !errors.As(err, &ce) || !strings.Contains(ce.Remedy, "--public-key") {
			t.Fatalf("err %v, want usage naming --public-key", err)
		}
	})

	t.Run("malformed id is still usage", func(t *testing.T) {
		_, c, _ := xbusClient(t, nil)
		for _, bad := range []string{"BUS-X", "BUS X.peer", " BUS-X.peer", "BUS-X."} {
			if _, err := c.TrustPeerByFingerprint(context.Background(), bad, fp); ExitCode(err) != ExitUsage {
				t.Errorf("%q: err %v, want usage", bad, err)
			}
		}
	})
}
