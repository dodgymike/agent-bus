package client

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// PLUGIN-126: follow-up to a484af39 and e73b6c0d. Store.load, Store.parse,
// Store.saveJSON and Store.lockFile named the store directory or a file under
// it in their Message and Remedy. Those texts reach --json errors directly and,
// for the lock timeout (which has no fs cause), reach warnings through
// causeText. The directory can be the identity-directory variable's value.
//
// Each case asserts no rendering names the store path, and that the kind, op
// and wrapped cause are unchanged.

// pfReadOnlyDir makes dir unwritable and skips the test when this process can
// still create files in it (root, or CAP_DAC_OVERRIDE).
func pfReadOnlyDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	probe := filepath.Join(dir, "probe")
	if fh, err := os.OpenFile(probe, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
		_ = fh.Close()
		_ = os.Remove(probe)
		t.Skip("this process can create files in a 0500 directory; the write-refusal case cannot be set up")
	}
}

func pfKindOp(t *testing.T, ce *Error, op string) {
	t.Helper()
	if ce.Kind != KindConfig || ce.Op != op {
		t.Errorf("kind/op = %v/%q, want %v/%q", ce.Kind, ce.Op, KindConfig, op)
	}
}

func TestStoreLoadSaveLockPathFree(t *testing.T) {
	t.Run("load read error", func(t *testing.T) {
		s, dir := pfStore(t)
		// A directory where the file should be: ReadFile fails with EISDIR.
		if err := os.Mkdir(filepath.Join(dir, storeFileName), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := s.load()
		ce := pfErr(t, err)
		pfKindOp(t, ce, "store")
		if !errors.Is(err, syscall.EISDIR) {
			t.Errorf("err does not wrap EISDIR: %#v", err)
		}
		if !strings.Contains(ce.Message, storeFileName) {
			t.Errorf("message %q does not name %s", ce.Message, storeFileName)
		}
	})

	t.Run("load not JSON", func(t *testing.T) {
		s, dir := pfStore(t)
		pfWrite(t, filepath.Join(dir, storeFileName), "{")
		_, err := s.load()
		ce := pfErr(t, err)
		pfKindOp(t, ce, "store")
		var se *json.SyntaxError
		if !errors.As(err, &se) {
			t.Errorf("err does not wrap a *json.SyntaxError: %#v", err)
		}
		if !strings.Contains(ce.Message, storeFileName) {
			t.Errorf("message %q does not name %s", ce.Message, storeFileName)
		}
	})

	t.Run("load format version", func(t *testing.T) {
		s, dir := pfStore(t)
		pfWrite(t, filepath.Join(dir, storeFileName), `{"version": 999}`)
		_, err := s.load()
		ce := pfErr(t, err)
		pfKindOp(t, ce, "store")
		if !strings.Contains(ce.Message, "999") {
			t.Errorf("message %q does not name the version", ce.Message)
		}
	})

	t.Run("save temp create refused", func(t *testing.T) {
		s, dir := pfStore(t)
		pfReadOnlyDir(t, dir)
		err := s.save(storeData{})
		ce := pfErr(t, err)
		pfKindOp(t, ce, "store")
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("err does not wrap fs.ErrPermission: %#v", err)
		}
	})

	t.Run("save rename refused", func(t *testing.T) {
		s, dir := pfStore(t)
		// A non-empty directory at the target: rename(2) of a file over it fails.
		pfWrite(t, filepath.Join(dir, storeFileName, "x"), "x")
		err := s.save(storeData{})
		ce := pfErr(t, err)
		pfKindOp(t, ce, "store")
		var le *os.LinkError
		if !errors.As(err, &le) {
			t.Errorf("err does not wrap an *os.LinkError: %#v", err)
		}
		if !strings.Contains(ce.Message, storeFileName) {
			t.Errorf("message %q does not name %s", ce.Message, storeFileName)
		}
	})

	t.Run("lock create refused", func(t *testing.T) {
		s, dir := pfStore(t)
		pfReadOnlyDir(t, dir)
		_, err := s.lock()
		ce := pfErr(t, err)
		pfKindOp(t, ce, "store")
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("err does not wrap fs.ErrPermission: %#v", err)
		}
		if !strings.Contains(ce.Message, lockFileName) {
			t.Errorf("message %q does not name %s", ce.Message, lockFileName)
		}
	})

	t.Run("lock timeout", func(t *testing.T) {
		s, dir := pfStore(t)
		// A fresh lock held by nobody: not stale, so lockFile waits out
		// lockAcquireTimeout and fails.
		pfWrite(t, filepath.Join(dir, lockFileName), "held")
		_, err := s.lock()
		ce := pfErr(t, err)
		pfKindOp(t, ce, "store")
		if !strings.Contains(ce.Message, "timed out") || !strings.Contains(ce.Message, lockFileName) {
			t.Errorf("message %q is not a timeout naming %s", ce.Message, lockFileName)
		}
		if !strings.Contains(ce.Remedy, lockFileName) {
			t.Errorf("remedy %q does not name %s", ce.Remedy, lockFileName)
		}
		// The timeout has no fs cause, so causeText falls back to Error();
		// that is how it reaches inbox and quarantine warnings.
		pfNoMarker(t, "causeText", causeText(err))
	})
}
