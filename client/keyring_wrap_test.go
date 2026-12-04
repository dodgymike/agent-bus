package client

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// PLUGIN-127: the cause of a pin read failure is wrapped with %w, so causeText
// can drop the path from the quarantine warning, and wrapping does not make
// ErrNotExist or ErrNoTrustedKey match (a read failure is not "no pin").
func TestMessagingKeyReadErrorWrapsCausePathFree(t *testing.T) {
	// The ring directory is below a regular file, so stat fails with ENOTDIR,
	// not ENOENT: a read failure that is not "absent".
	base := filepath.Join(t.TempDir(), pfMarker)
	if err := os.WriteFile(base, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ring := NewDirKeyRing(filepath.Join(base, "pins"))
	_, err := ring.MessagingKey("bus-x.peer-wrap")
	if err == nil {
		t.Fatal("MessagingKey succeeded on an unreadable pin directory")
	}
	var pe *fs.PathError
	if !errors.As(err, &pe) {
		t.Fatalf("error %q does not wrap the *fs.PathError cause", err)
	}
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNoTrustedKey) {
		t.Fatalf("error %q matches ErrNotExist or ErrNoTrustedKey; a read failure must stay distinct from an absent pin", err)
	}
	got := causeText(err)
	pfNoMarker(t, "causeText", got)
	if !strings.Contains(got, "stat: ") {
		t.Fatalf("causeText = %q, want the fs op kept", got)
	}
}
