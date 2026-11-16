package client

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Task 3620e131 (security LOW-2 on d6e00da): the Client trust methods an
// embedding program calls apply the same letter-case refusal as
// `agent-busctl trust` (CheckTrustPeerIDCase), so no pin or tombstone is
// created or removed under a spelling that differs only in case from this
// identity's bus or from an id the store already holds.

// embedderStoreFiles lists the pin and tombstone file names in ring's
// directory, so a refusal can be shown to have written and removed nothing.
func embedderStoreFiles(t *testing.T, ring *DirKeyRing) []string {
	t.Helper()
	var names []string
	for _, dir := range []string{ring.Dir(), filepath.Join(ring.Dir(), TrustTombstoneDirName)} {
		entries, err := os.ReadDir(dir)
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			if !e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				names = append(names, filepath.Join(filepath.Base(dir), e.Name()))
			}
		}
	}
	sort.Strings(names)
	return names
}

func assertCaseRefusal(t *testing.T, err error, suggestion string) {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUsage {
		t.Fatalf("err = %v (%T), want a KindUsage *Error", err, err)
	}
	if !strings.Contains(e.Remedy, "did you mean "+suggestion+"?") {
		t.Fatalf("remedy %q does not suggest %q", e.Remedy, suggestion)
	}
}

func TestEmbedderTrustAPIsRefuseCaseVariant(t *testing.T) {
	remotePub, _ := stubSenderKey(xbusRemotePeer)
	remoteB64 := base64.StdEncoding.EncodeToString(remotePub)
	remoteFP := MessagingKeyFingerprint(remotePub)
	samePub, _ := stubSenderKey(xbusSameBusPeer)
	sameB64 := base64.StdEncoding.EncodeToString(samePub)
	sameFP := MessagingKeyFingerprint(samePub)

	const (
		remoteUpper  = "BUS-O.carol-1" // held spelling: bus-o.carol-1
		ownBusUpper  = "BUS-X.peer-2"  // this identity's bus is bus-x
		sameAgentMix = "bus-x.PEER-2"  // held spelling: bus-x.peer-2
	)

	// setup returns a client whose store holds a pin for xbusRemotePeer and
	// for xbusSameBusPeer, both under their exact (lowercase) spellings.
	setup := func(t *testing.T) (*stubBus, *Client, *DirKeyRing) {
		bus, c, ring := xbusClient(t, nil)
		if err := ring.Trust(xbusRemotePeer, remotePub); err != nil {
			t.Fatal(err)
		}
		if err := ring.Trust(xbusSameBusPeer, samePub); err != nil {
			t.Fatal(err)
		}
		return bus, c, ring
	}

	refusals := []struct {
		name, suggestion string
		call             func(c *Client) error
	}{
		{"TrustPeer cross-bus held variant", xbusRemotePeer, func(c *Client) error {
			_, err := c.TrustPeer(remoteUpper, remoteB64)
			return err
		}},
		{"TrustPeer own bus in another case", xbusSameBusPeer, func(c *Client) error {
			_, err := c.TrustPeer(ownBusUpper, sameB64)
			return err
		}},
		{"TrustPeer agent half in another case", xbusSameBusPeer, func(c *Client) error {
			_, err := c.TrustPeer(sameAgentMix, sameB64)
			return err
		}},
		{"TrustPeerByKey cross-bus held variant", xbusRemotePeer, func(c *Client) error {
			_, err := c.TrustPeerByKey(remoteUpper, remoteB64, remoteFP)
			return err
		}},
		{"TrustPeerByFingerprint agent half in another case", xbusSameBusPeer, func(c *Client) error {
			_, err := c.TrustPeerByFingerprint(context.Background(), sameAgentMix, sameFP)
			return err
		}},
		{"TrustPeerByFingerprint own bus in another case", xbusSameBusPeer, func(c *Client) error {
			_, err := c.TrustPeerByFingerprint(context.Background(), ownBusUpper, sameFP)
			return err
		}},
		{"UntrustPeer cross-bus held variant", xbusRemotePeer, func(c *Client) error {
			_, _, err := c.UntrustPeer(remoteUpper)
			return err
		}},
		{"UntrustPeer own bus in another case", xbusSameBusPeer, func(c *Client) error {
			_, _, err := c.UntrustPeer(ownBusUpper)
			return err
		}},
		{"UntrustPeer agent half in another case", xbusSameBusPeer, func(c *Client) error {
			_, _, err := c.UntrustPeer(sameAgentMix)
			return err
		}},
	}
	for _, tc := range refusals {
		t.Run("refused: "+tc.name, func(t *testing.T) {
			bus, c, ring := setup(t)
			before := embedderStoreFiles(t, ring)
			assertCaseRefusal(t, tc.call(c), tc.suggestion)
			if after := embedderStoreFiles(t, ring); strings.Join(after, "|") != strings.Join(before, "|") {
				t.Fatalf("store changed on a refusal:\nbefore %v\nafter  %v", before, after)
			}
			if n := len(bus.requests); n != 0 {
				t.Fatalf("%d requests to the bus; a case refusal must come before any request", n)
			}
		})
	}

	// Positive controls: the exact spelling still works through every method.
	t.Run("exact spellings accepted", func(t *testing.T) {
		_, c, ring := setup(t)
		if _, err := c.TrustPeer(xbusRemotePeer, remoteB64); err != nil {
			t.Fatalf("TrustPeer exact: %v", err)
		}
		if res, err := c.TrustPeerByKey(xbusRemotePeer, remoteB64, remoteFP); err != nil || res.Outcome != PinAlreadyPinned {
			t.Fatalf("TrustPeerByKey exact: %+v %v", res, err)
		}
		if _, existed, err := c.UntrustPeer(xbusRemotePeer); err != nil || !existed {
			t.Fatalf("UntrustPeer exact: existed=%v err=%v", existed, err)
		}
		if _, err := ring.MessagingKey(xbusRemotePeer); !errors.Is(err, ErrNoTrustedKey) {
			t.Fatalf("pin still held after UntrustPeer: %v", err)
		}
	})

	// A legacy own-bus pin held under exactly the wrong-case spelling can be
	// removed (pinning=false accepts an exact held spelling) but not re-pinned.
	t.Run("legacy wrong-case own-bus pin: removable, not pinnable", func(t *testing.T) {
		_, c, ring := xbusClient(t, nil)
		if err := ring.Trust(ownBusUpper, samePub); err != nil {
			t.Fatal(err)
		}
		_, err := c.TrustPeer(ownBusUpper, sameB64)
		assertCaseRefusal(t, err, xbusSameBusPeer)
		if _, existed, err := c.UntrustPeer(ownBusUpper); err != nil || !existed {
			t.Fatalf("UntrustPeer legacy spelling: existed=%v err=%v", existed, err)
		}
	})
}
