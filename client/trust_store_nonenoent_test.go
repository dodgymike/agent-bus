package client

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// PLUGIN-114: a Lstat error other than fs.ErrNotExist is never read as "nothing
// is here" by the pin and quarantine code.

// readPinFile reported exists=false for any Lstat error, so heldPin did not see
// a pin it could not inspect. Here the pin path is under an ENOTDIR component.
func TestReadPinFileNonENOENTLstatErrorIsDamagedPinNotAbsent(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "file", "bus-a.alice.pub") // Lstat: ENOTDIR
	pub, exists := readPinFile(p)
	if !exists || pub != "" {
		t.Fatalf("readPinFile(ENOTDIR path) = (%q, %v); want (\"\", true)", pub, exists)
	}
	if pub, exists := readPinFile(filepath.Join(dir, "absent.pub")); exists || pub != "" {
		t.Fatalf("readPinFile(absent) = (%q, %v); want (\"\", false)", pub, exists)
	}
}

// heldPin with an uninspectable pin path refuses instead of returning held=false.
func TestHeldPinUnsearchableDirRefuses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: EACCES cannot be produced by directory permissions")
	}
	ring := NewDirKeyRing(filepath.Join(t.TempDir(), TrustedKeysDirName))
	pub := pinKey(t)
	if err := ring.Trust(tombstonePeer, pub); err != nil {
		t.Fatal(err)
	}
	path, err := ring.path(tombstonePeer)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ring.Dir(), 0o600); err != nil { // no search bit: Lstat of a child is EACCES
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ring.Dir(), 0o700) })
	_, held, herr := ring.heldPin(tombstonePeer, path, "AAAA")
	if !held || !errors.Is(herr, ErrPinConflict) {
		t.Fatalf("heldPin under an unsearchable dir = held %v, err %v; want held=true with ErrPinConflict", held, herr)
	}
}

// undoLocked renames a released marker back onto the held name, which would
// replace a file already there. A held path that cannot be inspected must be
// treated as occupied.
func TestUndoLockedUninspectableHeldPathIsNotOverwritten(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: EACCES cannot be produced by directory permissions")
	}
	s, q := newTestQuarantine(t, QuarantineLimits{})
	qPutAt(t, q, qSenderA, qID(1), []byte("body"), time.Now())
	m := Message{From: qSenderA, MessageID: qID(1)}
	sdir, held, mark, err := q.releasePaths(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(held, mark); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(sdir, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sdir, 0o700) })
	q.undoLocked([]Message{m})
	_ = os.Chmod(sdir, 0o700)
	if !qHasWarning(s, "cannot be inspected") {
		t.Fatalf("no 'cannot be inspected' warning; warnings: %v", s.Warnings())
	}
	if _, err := os.Lstat(mark); err != nil {
		t.Fatalf("released marker should be left in place: %v", err)
	}
}
