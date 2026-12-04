package client

import (
	"os"
	"path/filepath"
	"testing"
)

// PLUGIN-111: only a genuine not-exist means "never pinned". Any other Lstat
// error (here EACCES from an unsearchable tombstone directory) fails toward
// removed=true, and PinIfAbsent reports a key change with an unknown previous
// fingerprint rather than a first contact.
func TestReadTombstoneFileLstatErrorFailsTowardKeyChange(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: EACCES cannot be produced by directory permissions")
	}
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	tdir := filepath.Join(ring.Dir(), TrustTombstoneDirName)
	if err := os.MkdirAll(tdir, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(tdir, tombstonePeer+trustTombstoneSuffix)
	if err := os.WriteFile(p, []byte(tombstoneFP+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tdir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(tdir, 0o700) })

	fp, removed := readTombstoneFile(p)
	if !removed || fp != "" {
		t.Fatalf("readTombstoneFile under an unsearchable dir = (%q, %v); want (\"\", true)", fp, removed)
	}
	res, err := ring.PinIfAbsent(tombstonePeer, pinKey(t))
	if err != nil || res.Outcome != PinKeyChange || res.PreviousFingerprint != "" {
		t.Fatalf("PinIfAbsent = %+v, err %v; want key_change with unknown previous, not first_contact", res, err)
	}
	// A genuinely absent tombstone is still a first contact.
	if fp, removed := readTombstoneFile(filepath.Join(t.TempDir(), "none.fpr")); removed || fp != "" {
		t.Fatalf("absent tombstone = (%q, %v); want (\"\", false)", fp, removed)
	}
}

// A regular file where the tombstone directory belongs makes Lstat return
// ENOTDIR, which is not "not exist"; it must also fail toward key change.
func TestReadTombstoneFileENOTDIRFailsTowardKeyChange(t *testing.T) {
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	if err := os.MkdirAll(ring.Dir(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ring.Dir(), TrustTombstoneDirName), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(ring.Dir(), TrustTombstoneDirName, tombstonePeer+trustTombstoneSuffix)
	if fp, removed := readTombstoneFile(p); !removed || fp != "" {
		t.Fatalf("readTombstoneFile under a regular file = (%q, %v); want (\"\", true)", fp, removed)
	}
}
