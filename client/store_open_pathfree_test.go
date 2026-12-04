package client

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Task a484af39: OpenStore's errors and warnings named the store directory,
// which can be the identity-directory variable's value. The CLI prints the
// errors in --json, in human mode and through hookNote in hook mode, and
// prints the warnings on stderr in every mode, so the text is path-free.
// Exit code, kind, op and the wrapped filesystem cause are unchanged.

const storeOpenMarker = "storeopen-marker"

// storeOpenNoPath fails when any rendering of err names the marker or base.
func storeOpenNoPath(t *testing.T, err error, base string) {
	t.Helper()
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %#v, want a *client.Error", err)
	}
	if ce.Kind != KindConfig || ExitCode(err) != ExitConfig || ce.Op != "store" {
		t.Fatalf("kind/exit/op = %q/%d/%q, want config/%d/store", ce.Kind, ExitCode(err), ce.Op, ExitConfig)
	}
	p := NewErrorPayload(err)
	for where, text := range map[string]string{
		"Message": ce.Message, "Remedy": ce.Remedy, "Error()": err.Error(),
		"payload.Error": p.Error, "payload.Remedy": p.Remedy,
	} {
		if strings.Contains(text, storeOpenMarker) || strings.Contains(text, base) {
			t.Fatalf("%s names the path: %q", where, text)
		}
	}
}

func TestStoreOpenMkdirErrorHasNoPath(t *testing.T) {
	base := filepath.Join(t.TempDir(), storeOpenMarker)
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := OpenStore(filepath.Join(file, "store"))
	if err == nil {
		t.Fatal("OpenStore under a regular file succeeded, want an error")
	}
	storeOpenNoPath(t, err, base)
	if !strings.Contains(err.Error(), "cannot create the credential store directory") {
		t.Fatalf("Error() = %q, want the create failure named", err.Error())
	}
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("err = %v, want the ENOTDIR cause kept for errors.Is", err)
	}
}

// storeOpenForeignLooseDir returns a world-accessible directory this process
// does not own, so chmod on it fails. It skips when none is usable.
func storeOpenForeignLooseDir(t *testing.T) string {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root can chmod any directory; the refusal cannot be provoked")
	}
	for _, d := range []string{"/tmp", "/var/tmp", "/dev/shm"} {
		fi, err := os.Stat(d)
		if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 == 0 {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() && storeOpenChmodRefused(fi, d) {
			return d
		}
	}
	t.Skip("no world-accessible directory owned by another user that this process cannot chmod")
	return ""
}

// storeOpenChmodRefused reports whether chmod on path is refused. The probe
// sets the mode path already has, so it changes nothing even when it succeeds.
// A non-root process with CAP_FOWNER can chmod files it does not own; the tests
// must skip there, or OpenStore would really tighten a system path.
func storeOpenChmodRefused(fi os.FileInfo, path string) bool {
	return os.Chmod(path, fi.Mode()) != nil
}

func TestStoreOpenDirChmodErrorHasNoPath(t *testing.T) {
	target := storeOpenForeignLooseDir(t)
	base := filepath.Join(t.TempDir(), storeOpenMarker)
	if err := os.MkdirAll(base, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(base, "store")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, err := OpenStore(link)
	if err == nil {
		t.Fatalf("OpenStore(%s -> %s) succeeded, want the chmod refusal", link, target)
	}
	storeOpenNoPath(t, err, base)
	if strings.Contains(err.Error(), target) || strings.Contains(NewErrorPayload(err).Remedy, target) {
		t.Fatalf("error names the link target: %q", err.Error())
	}
	if !strings.Contains(err.Error(), "could not be tightened") || !strings.Contains(NewErrorPayload(err).Remedy, "chmod 700") {
		t.Fatalf("error = %q remedy = %q, want the tightening failure and the chmod 700 remedy", err.Error(), NewErrorPayload(err).Remedy)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want the permission cause kept for errors.Is", err)
	}
}

func TestStoreOpenFileChmodErrorHasNoPath(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can chmod any file; the refusal cannot be provoked")
	}
	// A credential file that is a symlink to a world-readable file this
	// process does not own: os.Stat and os.Chmod follow the link, so the
	// chmod fails and nothing is modified.
	var target string
	for _, f := range []string{"/etc/passwd", "/etc/hostname", "/etc/os-release"} {
		fi, err := os.Stat(f)
		if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 == 0 {
			continue
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Geteuid() && storeOpenChmodRefused(fi, f) {
			target = f
			break
		}
	}
	if target == "" {
		t.Skip("no world-readable file owned by another user that this process cannot chmod")
	}
	base := filepath.Join(t.TempDir(), storeOpenMarker)
	if err := os.MkdirAll(base, storeDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(base, storeFileName)); err != nil {
		t.Fatal(err)
	}
	_, err := OpenStore(base)
	if err == nil {
		t.Fatal("OpenStore with an un-chmoddable credential file succeeded, want the chmod refusal")
	}
	storeOpenNoPath(t, err, base)
	if !strings.Contains(err.Error(), storeFileName) || !strings.Contains(NewErrorPayload(err).Remedy, "chmod 600") {
		t.Fatalf("error = %q remedy = %q, want the file name and the chmod 600 remedy", err.Error(), NewErrorPayload(err).Remedy)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want the permission cause kept for errors.Is", err)
	}
}

func TestStoreOpenWarningsHaveNoPath(t *testing.T) {
	base := filepath.Join(t.TempDir(), storeOpenMarker)
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, storeFileName), []byte(`{"version":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(base, storeFileName), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(base)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	w := s.Warnings()
	if len(w) != 2 {
		t.Fatalf("Warnings() = %q, want the directory and the file warnings", w)
	}
	for _, text := range w {
		if strings.Contains(text, storeOpenMarker) || strings.Contains(text, base) {
			t.Fatalf("warning names the path: %q", text)
		}
	}
	if !strings.Contains(w[0], "credential store directory was mode 0755") || !strings.Contains(w[0], "tightened to 0700") {
		t.Fatalf("directory warning = %q", w[0])
	}
	if !strings.Contains(w[1], storeFileName) || !strings.Contains(w[1], "readable by other local users") ||
		!strings.Contains(w[1], "tightened to 0600") || !strings.Contains(w[1], "compromised") {
		t.Fatalf("file warning = %q", w[1])
	}
}
