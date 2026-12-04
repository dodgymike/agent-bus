package client

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// PLUGIN-130: DirKeyRing error texts reach CLI --json through Error(), so
// none of them may name the trust store directory or a path under it. The
// ring is rooted under a directory named pfMarker, so any text that renders a
// path contains the marker.
func TestKeyringErrorsPathFree(t *testing.T) {
	const peer = "bus-x.peer-pathfree"

	// checkText asserts that every rendering of err is path-free and names
	// want.
	checkText := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil {
			t.Fatal("call succeeded, want an error")
		}
		p := NewErrorPayload(err)
		pfNoMarker(t, "error", err.Error(), p.Error, p.Remedy)
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}

	t.Run("MessagingKey read error", func(t *testing.T) {
		// The ring directory is below a regular file, so stat fails with
		// ENOTDIR: a read failure that is not "absent".
		base := filepath.Join(t.TempDir(), pfMarker)
		pfWrite(t, base, "x")
		ring := NewDirKeyRing(filepath.Join(base, "pins"))
		_, err := ring.MessagingKey(peer)
		checkText(t, err, "cannot read the trusted messaging key for "+peer)
		// The cause, kind and exit code are unchanged by the path-free text.
		var pe *fs.PathError
		if !errors.As(err, &pe) {
			t.Fatalf("error %q does not wrap the *fs.PathError cause", err)
		}
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNoTrustedKey) {
			t.Fatalf("error %q matches ErrNotExist or ErrNoTrustedKey", err)
		}
		if KindOf(err) != KindInternal || ExitCode(err) != ExitCode(errors.New("x")) {
			t.Fatalf("kind %q exit %d, want the kind and exit code of a plain error", KindOf(err), ExitCode(err))
		}
		if !strings.Contains(err.Error(), "stat: ") {
			t.Fatalf("error %q does not keep the fs operation", err)
		}
	})

	t.Run("MessagingKey absent pin", func(t *testing.T) {
		ring := NewDirKeyRing(filepath.Join(t.TempDir(), pfMarker))
		_, err := ring.MessagingKey(peer)
		if !errors.Is(err, ErrNoTrustedKey) {
			t.Fatalf("absent pin: error %v, want ErrNoTrustedKey", err)
		}
		checkText(t, err, peer)
	})

	t.Run("Trust cannot create the directory", func(t *testing.T) {
		base := filepath.Join(t.TempDir(), pfMarker)
		pfWrite(t, base, "x")
		ring := NewDirKeyRing(filepath.Join(base, "pins"))
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		checkText(t, ring.Trust(peer, pub), "cannot create the trust store directory")
	})

	t.Run("List cannot read the directory", func(t *testing.T) {
		base := filepath.Join(t.TempDir(), pfMarker)
		pfWrite(t, base, "x")
		_, err := NewDirKeyRing(base).List()
		checkText(t, err, "cannot read the trust store directory")
	})

	t.Run("Tombstones cannot read the directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), pfMarker)
		pfWrite(t, filepath.Join(dir, TrustTombstoneDirName), "x")
		_, err := NewDirKeyRing(dir).Tombstones()
		checkText(t, err, "cannot read the trust store tombstone directory")
	})

	t.Run("CaseVariants cannot read the directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads a mode-000 directory")
		}
		dir := filepath.Join(t.TempDir(), pfMarker)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		_, _, err := NewDirKeyRing(dir).CaseVariants(peer)
		checkText(t, err, "cannot read the trust store directory")
	})

	t.Run("Remove cannot delete the moved-aside entry", func(t *testing.T) {
		// The pin path is a non-empty directory: it is renamed aside, and
		// os.Remove of the staged name then fails with ENOTEMPTY.
		dir := filepath.Join(t.TempDir(), pfMarker)
		pfWrite(t, filepath.Join(dir, peer+trustedKeyFileSuffix, "inner"), "x")
		_, _, err := NewDirKeyRing(dir).Remove(peer)
		checkText(t, err, "was moved aside but could not be deleted: .removing-")
	})
}
