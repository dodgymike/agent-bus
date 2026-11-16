package client

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// PLUGIN-76: DirKeyRing.PinIfAbsent is the pin primitive `trust add`
// (PLUGIN-62) must use. It never replaces a different pinned key, is
// idempotent for the same key, and reports a re-pin after `trust remove` as a
// key change, never as a first contact.

const pinPeer = "bus-x.peer-pin"

func pinKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	return pub
}

// pinFileText returns the raw contents of the pin file for id, or "" if absent.
func pinFileText(t *testing.T, ring *DirKeyRing, id string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(ring.Dir(), id+trustedKeyFileSuffix))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatalf("read pin: %v", err)
	}
	return strings.TrimSpace(string(raw))
}

// assertNoScratch fails if a temp file or lock file is left in the store.
func assertNoScratch(t *testing.T, ring *DirKeyRing) {
	t.Helper()
	entries, err := os.ReadDir(ring.Dir())
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, e := range entries {
		n := e.Name()
		if strings.HasPrefix(n, ".tmp-") || strings.HasSuffix(n, ".tmp") || n == trustStoreLock.lockName {
			t.Fatalf("scratch file left in the trust store: %s", n)
		}
	}
}

func TestDirKeyRingPinIfAbsentRefusesDifferentKey(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	a, b := pinKey(t), pinKey(t)

	res, err := ring.PinIfAbsent(pinPeer, a)
	if err != nil {
		t.Fatalf("first pin: %v", err)
	}
	if res.Outcome != PinFirstContact {
		t.Fatalf("first pin outcome = %q, want %q", res.Outcome, PinFirstContact)
	}

	res, err = ring.PinIfAbsent(pinPeer, b)
	if !errors.Is(err, ErrPinConflict) {
		t.Fatalf("pinning a different key: err = %v, want ErrPinConflict", err)
	}
	if res.Outcome != PinRefused {
		t.Fatalf("refusal outcome = %q, want %q", res.Outcome, PinRefused)
	}
	wantFP := MessagingKeyFingerprint(a)
	if res.Fingerprint != wantFP || res.Pinned.PublicKey != base64.StdEncoding.EncodeToString(a) {
		t.Fatalf("refusal names %+v, want the pinned key A (fingerprint %s)", res, wantFP)
	}
	if !strings.Contains(err.Error(), wantFP) {
		t.Fatalf("refusal error %q does not name the pinned fingerprint %s", err, wantFP)
	}
	if got := pinFileText(t, ring, pinPeer); got != base64.StdEncoding.EncodeToString(a) {
		t.Fatalf("pin file = %q after a refused pin, want key A unchanged", got)
	}
	assertNoScratch(t, ring)
}

func TestDirKeyRingPinIfAbsentSameKeyIsIdempotent(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	a := pinKey(t)
	if _, err := ring.PinIfAbsent(pinPeer, a); err != nil {
		t.Fatalf("first pin: %v", err)
	}
	for i := 0; i < 3; i++ {
		res, err := ring.PinIfAbsent(pinPeer, a)
		if err != nil {
			t.Fatalf("repeat pin %d: %v", i, err)
		}
		if res.Outcome != PinAlreadyPinned || res.Fingerprint != MessagingKeyFingerprint(a) {
			t.Fatalf("repeat pin %d = %+v, want already_pinned with A's fingerprint", i, res)
		}
	}
	assertNoScratch(t, ring)
}

func TestDirKeyRingPinIfAbsentAfterRemoveIsKeyChange(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	a, b := pinKey(t), pinKey(t)
	if _, err := ring.PinIfAbsent(pinPeer, a); err != nil {
		t.Fatalf("pin A: %v", err)
	}
	if _, existed, err := ring.Remove(pinPeer); err != nil || !existed {
		t.Fatalf("Remove: existed=%v err=%v", existed, err)
	}

	res, err := ring.PinIfAbsent(pinPeer, b)
	if err != nil {
		t.Fatalf("pin B after remove: %v", err)
	}
	if res.Outcome != PinKeyChange {
		t.Fatalf("outcome = %q, want %q: a re-pin after removal must not look like a first contact", res.Outcome, PinKeyChange)
	}
	if res.PreviousFingerprint != MessagingKeyFingerprint(a) || res.Fingerprint != MessagingKeyFingerprint(b) {
		t.Fatalf("result %+v, want previous=%s new=%s", res, MessagingKeyFingerprint(a), MessagingKeyFingerprint(b))
	}

	// Removing B and pinning B again is a reinstatement, not a key change.
	if _, _, err := ring.Remove(pinPeer); err != nil {
		t.Fatalf("Remove B: %v", err)
	}
	res, err = ring.PinIfAbsent(pinPeer, b)
	if err != nil || res.Outcome != PinReinstated || res.PreviousFingerprint != MessagingKeyFingerprint(b) {
		t.Fatalf("re-pin of the removed key = %+v, err %v; want reinstated with previous=%s", res, err, MessagingKeyFingerprint(b))
	}
	assertNoScratch(t, ring)
}

func TestDirKeyRingPinIfAbsentUnknownTombstoneIsKeyChange(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	// A damaged pin, removed: the tombstone says "unknown".
	if err := os.MkdirAll(ring.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ring.Dir(), pinPeer+trustedKeyFileSuffix), []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, existed, err := ring.Remove(pinPeer); err != nil || !existed {
		t.Fatalf("Remove: existed=%v err=%v", existed, err)
	}
	res, err := ring.PinIfAbsent(pinPeer, pinKey(t))
	if err != nil || res.Outcome != PinKeyChange || res.PreviousFingerprint != "" {
		t.Fatalf("pin after removing a damaged pin = %+v, err %v; want key_change with unknown previous", res, err)
	}
}

func TestDirKeyRingPinIfAbsentRefusesDamagedPin(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	if err := os.MkdirAll(ring.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(ring.Dir(), pinPeer+trustedKeyFileSuffix)
	if err := os.WriteFile(p, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := ring.PinIfAbsent(pinPeer, pinKey(t))
	if !errors.Is(err, ErrPinConflict) || res.Outcome != PinRefused || res.Fingerprint != "" {
		t.Fatalf("pin over a damaged pin = %+v, err %v; want refused with an empty fingerprint", res, err)
	}
	if raw, _ := os.ReadFile(p); string(raw) != "garbage\n" {
		t.Fatalf("damaged pin was overwritten: %q", raw)
	}
}

func TestDirKeyRingPinIfAbsentRejectsBadInput(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	if _, err := ring.PinIfAbsent("../../etc/passwd", pinKey(t)); err == nil {
		t.Fatal("traversal id accepted")
	}
	if _, err := ring.PinIfAbsent(pinPeer, ed25519.PublicKey(make([]byte, 31))); err == nil {
		t.Fatal("short key accepted")
	}
	if _, err := NewDirKeyRing("").PinIfAbsent(pinPeer, pinKey(t)); err == nil {
		t.Fatal("empty store accepted")
	}
	if _, err := os.Stat(ring.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused input created the store: %v", err)
	}
}

// TestDirKeyRingPinIfAbsentConcurrentOneWinner: many goroutines pin different
// keys for one id. Exactly one wins; every other call is refused and names the
// winner; the file holds the winner's key.
func TestDirKeyRingPinIfAbsentConcurrentOneWinner(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	const n = 16
	keys := make([]ed25519.PublicKey, n)
	for i := range keys {
		keys[i] = pinKey(t)
	}
	results := make([]PinResult, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i], errs[i] = ring.PinIfAbsent(pinPeer, keys[i])
		}(i)
	}
	close(start)
	wg.Wait()

	winner := -1
	for i := 0; i < n; i++ {
		if errs[i] == nil {
			if winner != -1 {
				t.Fatalf("two winners: %d and %d", winner, i)
			}
			winner = i
			if results[i].Outcome != PinFirstContact {
				t.Fatalf("winner outcome = %q", results[i].Outcome)
			}
		}
	}
	if winner == -1 {
		t.Fatalf("no winner; errors: %v", errs)
	}
	wantFP := MessagingKeyFingerprint(keys[winner])
	for i := 0; i < n; i++ {
		if i == winner {
			continue
		}
		if !errors.Is(errs[i], ErrPinConflict) {
			t.Fatalf("loser %d: err = %v, want ErrPinConflict", i, errs[i])
		}
		if results[i].Fingerprint != wantFP || !strings.Contains(errs[i].Error(), wantFP) {
			t.Fatalf("loser %d names %s (%v), want the winner %s", i, results[i].Fingerprint, errs[i], wantFP)
		}
	}
	if got := pinFileText(t, ring, pinPeer); got != base64.StdEncoding.EncodeToString(keys[winner]) {
		t.Fatalf("pin file holds %q, want the winner's key", got)
	}
	assertNoScratch(t, ring)
}

// TestDirKeyRingTrustConcurrentReportsWhatIsPinned: concurrent Trust calls for
// one id (overwrite semantics) each write through their own temp file, so the
// file always holds exactly one complete key that one of the calls wrote, and
// nothing is left behind.
func TestDirKeyRingTrustConcurrentReportsWhatIsPinned(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	const n = 16
	keys := make([]ed25519.PublicKey, n)
	valid := map[string]bool{}
	for i := range keys {
		keys[i] = pinKey(t)
		valid[base64.StdEncoding.EncodeToString(keys[i])] = true
	}
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = ring.Trust(pinPeer, keys[i])
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Trust %d: %v", i, err)
		}
	}
	if got := pinFileText(t, ring, pinPeer); !valid[got] {
		t.Fatalf("pin file holds %q, which no call wrote", got)
	}
	assertNoScratch(t, ring)
}

// TestDirKeyRingTrustIgnoresPlantedTempSymlink: the old fixed temp name
// "<id>.pub.tmp" followed a planted symlink. The unique O_EXCL temp name does
// not use that path at all.
func TestDirKeyRingTrustIgnoresPlantedTempSymlink(t *testing.T) {
	base := t.TempDir()
	ring := NewDirKeyRing(filepath.Join(base, TrustedKeysDirName))
	if err := os.MkdirAll(ring.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(base, "victim")
	if err := os.WriteFile(victim, []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(ring.Dir(), pinPeer+trustedKeyFileSuffix+".tmp")); err != nil {
		t.Fatal(err)
	}
	if err := ring.Trust(pinPeer, pinKey(t)); err != nil {
		t.Fatalf("Trust: %v", err)
	}
	if raw, _ := os.ReadFile(victim); string(raw) != "keep\n" {
		t.Fatalf("Trust wrote through a planted symlink: victim now %q", raw)
	}
}

// TestDirKeyRingWritePinNoReplace: the no-replace write path fails with
// fs.ErrExist and leaves an existing pin untouched. This pins the os.Link
// half of PinIfAbsent independently of the lock.
func TestDirKeyRingWritePinNoReplace(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	a, b := pinKey(t), pinKey(t)
	path, err := ring.preparePin(pinPeer, a)
	if err != nil {
		t.Fatal(err)
	}
	if err := ring.writePin(pinPeer, path, a, false); err != nil {
		t.Fatalf("first writePin: %v", err)
	}
	if err := ring.writePin(pinPeer, path, b, false); !errors.Is(err, fs.ErrExist) {
		t.Fatalf("no-replace writePin over a pin: err = %v, want fs.ErrExist", err)
	}
	if got := pinFileText(t, ring, pinPeer); got != base64.StdEncoding.EncodeToString(a) {
		t.Fatalf("pin file = %q, want key A unchanged", got)
	}
	assertNoScratch(t, ring)
}

// TestDirKeyRingMutatorsTakeTheLock: while another holder owns the trust store
// lock, Trust, PinIfAbsent and Remove all time out and change nothing. This
// pins the lock half independently of os.Link.
func TestDirKeyRingMutatorsTakeTheLock(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	a := pinKey(t)
	const other = "bus-x.peer-other"
	if _, err := ring.PinIfAbsent(pinPeer, a); err != nil {
		t.Fatal(err)
	}
	release, err := ring.lock()
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	defer release()

	if _, err := ring.PinIfAbsent(other, pinKey(t)); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("PinIfAbsent under a held lock: err = %v, want a lock timeout", err)
	}
	if err := ring.Trust(pinPeer, pinKey(t)); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Trust under a held lock: err = %v, want a lock timeout", err)
	}
	if _, _, err := ring.Remove(pinPeer); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Remove under a held lock: err = %v, want a lock timeout", err)
	}
	if got := pinFileText(t, ring, pinPeer); got != base64.StdEncoding.EncodeToString(a) {
		t.Fatalf("pin changed under a held lock: %q", got)
	}
	if got := pinFileText(t, ring, other); got != "" {
		t.Fatalf("PinIfAbsent wrote a pin under a held lock: %q", got)
	}
}

// TestDirKeyRingRemoveMissingStore: Remove on a store directory that does not
// exist reports existed=false and does not create the directory to take the
// lock.
func TestDirKeyRingRemoveMissingStore(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	if _, existed, err := ring.Remove(pinPeer); err != nil || existed {
		t.Fatalf("Remove on a missing store: existed=%v err=%v", existed, err)
	}
	if _, err := os.Stat(ring.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Remove created the store: %v", err)
	}
}
