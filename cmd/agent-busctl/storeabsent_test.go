package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestStoreDirAbsentTable pins the shared store-absent check and the one
// deliberate split between its two callers: signalStoreAbsent (watch) reports
// absent only for "does not exist", while the inbox hook (nonDirIsAbsent)
// also treats a non-directory or an unreadable path as absent.
func TestStoreDirAbsentTable(t *testing.T) {
	root := t.TempDir()

	present := filepath.Join(root, "present")
	if err := os.Mkdir(present, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkToDir := filepath.Join(root, "link-dir")
	if err := os.Symlink(present, linkToDir); err != nil {
		t.Fatal(err)
	}
	linkToFile := filepath.Join(root, "link-file")
	if err := os.Symlink(file, linkToFile); err != nil {
		t.Fatal(err)
	}
	dangling := filepath.Join(root, "dangling")
	if err := os.Symlink(filepath.Join(root, "nowhere"), dangling); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o700); err != nil {
		t.Fatal(err)
	}
	denied := filepath.Join(locked, "store")
	if err := os.Mkdir(denied, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if _, err := os.Stat(denied); err == nil {
		t.Skip("permission checks are not enforced (running as root?)")
	}

	cases := []struct {
		name        string
		path        string
		watchAbsent bool // nonDirIsAbsent=false
		inboxAbsent bool // nonDirIsAbsent=true
	}{
		{"absent", filepath.Join(root, "missing"), true, true},
		{"present directory", present, false, false},
		{"non-directory file", file, false, true},
		{"symlink to directory", linkToDir, false, false},
		{"symlink to file", linkToFile, false, true},
		{"dangling symlink", dangling, true, true},
		{"permission denied", denied, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := storeDirAbsent(tc.path, false); got != tc.watchAbsent {
				t.Errorf("nonDirIsAbsent=false: got %v, want %v", got, tc.watchAbsent)
			}
			if got := storeDirAbsent(tc.path, true); got != tc.inboxAbsent {
				t.Errorf("nonDirIsAbsent=true: got %v, want %v", got, tc.inboxAbsent)
			}
		})
	}
}
