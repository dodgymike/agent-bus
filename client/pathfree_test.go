package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCauseTextDropsPath(t *testing.T) {
	_, err := os.Open(filepath.Join(t.TempDir(), pfMarker, "missing"))
	wrapped := wrapError(KindConfig, "cursor store", "cannot read "+pfMarker, "", err)
	for _, e := range []error{err, wrapped} {
		got := causeText(e)
		pfNoMarker(t, "causeText", got)
		if !strings.Contains(got, "no such file or directory") {
			t.Fatalf("causeText(%v) = %q, want the system error kept", e, got)
		}
	}
	if got := causeText(wrapped); !strings.HasPrefix(got, "cursor store: open: ") {
		t.Fatalf("causeText(wrapped) = %q, want the Op and the fs op", got)
	}
	// A rename failure is an *os.LinkError, which names both paths.
	dir := filepath.Join(t.TempDir(), pfMarker)
	lerr := os.Rename(filepath.Join(dir, "a"), filepath.Join(dir, "b"))
	if lerr == nil {
		t.Fatal("rename of a missing file succeeded")
	}
	lwrapped := wrapError(KindConfig, "client-cert", "cannot install "+dir, "", lerr)
	for _, e := range []error{lerr, lwrapped} {
		got := causeText(e)
		pfNoMarker(t, "causeText", got)
		if !strings.Contains(got, "rename: ") || !strings.Contains(got, "no such file or directory") {
			t.Fatalf("causeText(%v) = %q, want the rename op and system error kept", e, got)
		}
	}
	if got := causeText(lwrapped); !strings.HasPrefix(got, "client-cert: rename: ") {
		t.Fatalf("causeText(lwrapped) = %q, want the Op and the fs op", got)
	}
	if causeText(nil) != "" {
		t.Fatal("causeText(nil) is not empty")
	}
}
