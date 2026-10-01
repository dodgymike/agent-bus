package artifact

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestArtifactPathAndArchiveSafety is ART-13's proof. It covers the Phase 1
// receive-side rules ruled in ART-1 (D7, D9, D10):
//   - filename allow-list: [A-Za-z0-9._-], 1..128 bytes, no leading '.';
//   - safe publish: temp file, fsync, size+SHA-256 verify, no-replace publish,
//     mode 0600, directory fsync; nothing left behind on failure;
//   - never write through a pre-existing file or symlink at the target name;
//   - refuse a symlinked or non-directory destination;
//   - no extraction, decompression or execution code exists in the package.
func TestArtifactPathAndArchiveSafety(t *testing.T) {
	t.Run("filename", testFileNameAllowList)
	t.Run("write", testWriteFileCases)
	t.Run("no_overwrite", testNoOverwrite)
	t.Run("destination", testDestination)
	t.Run("no_extraction_path", testNoExtractionPath)
}

func testFileNameAllowList(t *testing.T) {
	cases := []struct {
		name string
		in   string
		ok   bool
	}{
		{"simple", "report.txt", true},
		{"all classes", "Ab-9_x.Y.patch", true},
		{"single char", "a", true},
		{"max length", strings.Repeat("a", MaxNameBytes), true},
		{"dash leading", "-a", true},
		{"empty", "", false},
		{"too long", strings.Repeat("a", MaxNameBytes+1), false},
		{"dot", ".", false},
		{"dotdot", "..", false},
		{"hidden", ".bashrc", false},
		{"slash traversal", "../etc/passwd", false},
		{"embedded slash", "a/b", false},
		{"absolute", "/etc/passwd", false},
		{"backslash", `a\b`, false},
		{"windows traversal", `..\x`, false},
		{"drive letter", "C:x", false},
		{"space", "a b", false},
		{"nul", "a\x00b", false},
		{"newline", "a\nb", false},
		{"tab", "a\tb", false},
		{"unicode nfc", "café", false},
		{"unicode nfd", "café", false},
		{"homoglyph", "а.txt", false}, // Cyrillic a
		{"fullwidth slash", "a／b", false},
		{"invalid utf8", "a\xffb", false},
		{"star", "a*", false},
		{"tilde", "~", false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateFileName(tc.in)
			if tc.ok && err != nil {
				t.Fatalf("ValidateFileName(%q) = %v, want nil", tc.in, err)
			}
			if !tc.ok {
				if err == nil {
					t.Fatalf("ValidateFileName(%q) = nil, want ErrInvalidName", tc.in)
				}
				if !errors.Is(err, ErrInvalidName) {
					t.Fatalf("ValidateFileName(%q) = %v, want errors.Is ErrInvalidName", tc.in, err)
				}
				// Decode passes untrusted header bytes here, and its errors
				// are documented as safe to log: the text must not repeat
				// the name. The fixed sentinel and rule text are removed
				// first, because ".." occurs in "1..128". Single-byte
				// names are skipped because one character can occur in
				// the remaining detail text by coincidence.
				msg := strings.ReplaceAll(err.Error(), ErrInvalidName.Error(), "")
				msg = strings.ReplaceAll(msg, fmt.Sprintf("want 1..%d bytes of [A-Za-z0-9._-], not starting with '.'", MaxNameBytes), "")
				if len(tc.in) > 1 && strings.Contains(msg, tc.in) {
					t.Fatalf("ValidateFileName(%q) error text repeats the name: %v", tc.in, err)
				}
				// A refused name must also be refused by WriteFile, and
				// nothing may be created anywhere.
				dir := t.TempDir()
				data := []byte("x")
				if _, werr := WriteFile(dir, tc.in, data, int64(len(data)), sha256.Sum256(data)); !errors.Is(werr, ErrInvalidName) {
					t.Fatalf("WriteFile(%q) = %v, want ErrInvalidName", tc.in, werr)
				}
				assertDirEmpty(t, dir)
			}
		})
	}
}

func testWriteFileCases(t *testing.T) {
	good := []byte("diff --git a/x b/x\n")
	goodSum := sha256.Sum256(good)
	otherSum := sha256.Sum256([]byte("other"))
	cases := []struct {
		name    string
		data    []byte
		size    int64
		sum     [sha256.Size]byte
		wantErr error
	}{
		{"ok", good, int64(len(good)), goodSum, nil},
		{"ok empty", []byte{}, 0, sha256.Sum256(nil), nil},
		{"digest mismatch", good, int64(len(good)), otherSum, ErrDigestMismatch},
		{"size short", good, int64(len(good)) + 1, goodSum, ErrSizeMismatch},
		{"size long", good, int64(len(good)) - 1, goodSum, ErrTrailingBytes},
		{"size negative", good, -1, goodSum, ErrTrailingBytes},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			p, err := WriteFile(dir, "out.bin", tc.data, tc.size, tc.sum)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("WriteFile err = %v, want %v", err, tc.wantErr)
				}
				if p != "" {
					t.Fatalf("WriteFile returned path %q on error", p)
				}
				// The temp file is deleted and the final name never appears.
				assertDirEmpty(t, dir)
				return
			}
			if err != nil {
				t.Fatalf("WriteFile: %v", err)
			}
			if want := filepath.Join(dir, "out.bin"); p != want {
				t.Fatalf("path = %q, want %q", p, want)
			}
			fi, err := os.Lstat(p)
			if err != nil {
				t.Fatal(err)
			}
			if !fi.Mode().IsRegular() {
				t.Fatalf("published file mode %v is not regular", fi.Mode())
			}
			if perm := fi.Mode().Perm(); perm != FileMode {
				t.Fatalf("published file perm %o, want %o", perm, FileMode)
			}
			got, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, tc.data) {
				t.Fatalf("content = %q, want %q", got, tc.data)
			}
			// Only the final file remains: no temp file is left behind.
			assertDirOnly(t, dir, "out.bin")
		})
	}
}

// testNoOverwrite asserts that whatever already occupies the target name — a
// regular file, a symlink to a file, a dangling symlink, a directory — is
// never written through, replaced or followed.
func testNoOverwrite(t *testing.T) {
	data := []byte("attacker-controlled payload")
	sum := sha256.Sum256(data)
	orig := []byte("precious original")

	cases := []struct {
		name  string
		setup func(t *testing.T, dir, outside string) (check func(t *testing.T))
	}{
		{"existing regular file", func(t *testing.T, dir, _ string) func(*testing.T) {
			target := filepath.Join(dir, "out.bin")
			mustWrite(t, target, orig)
			return func(t *testing.T) {
				assertFileContent(t, target, orig)
			}
		}},
		{"symlink to existing file", func(t *testing.T, dir, outside string) func(*testing.T) {
			victim := filepath.Join(outside, "victim")
			mustWrite(t, victim, orig)
			if err := os.Symlink(victim, filepath.Join(dir, "out.bin")); err != nil {
				t.Fatal(err)
			}
			return func(t *testing.T) {
				assertFileContent(t, victim, orig)
				assertSymlinkTo(t, filepath.Join(dir, "out.bin"), victim)
			}
		}},
		{"dangling symlink", func(t *testing.T, dir, outside string) func(*testing.T) {
			victim := filepath.Join(outside, "would-be-created")
			if err := os.Symlink(victim, filepath.Join(dir, "out.bin")); err != nil {
				t.Fatal(err)
			}
			return func(t *testing.T) {
				if _, err := os.Lstat(victim); !os.IsNotExist(err) {
					t.Fatalf("dangling symlink target was created (err=%v)", err)
				}
				assertSymlinkTo(t, filepath.Join(dir, "out.bin"), victim)
			}
		}},
		{"existing directory", func(t *testing.T, dir, _ string) func(*testing.T) {
			sub := filepath.Join(dir, "out.bin")
			if err := os.Mkdir(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			return func(t *testing.T) {
				assertDirEmpty(t, sub)
			}
		}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			outside := t.TempDir()
			check := tc.setup(t, dir, outside)
			before := listDir(t, dir)
			p, err := WriteFile(dir, "out.bin", data, int64(len(data)), sum)
			if !errors.Is(err, ErrExists) {
				t.Fatalf("WriteFile over %s: err = %v, path = %q, want ErrExists", tc.name, err, p)
			}
			check(t)
			if after := listDir(t, dir); strings.Join(after, ",") != strings.Join(before, ",") {
				t.Fatalf("directory changed: before %v after %v (temp file left behind?)", before, after)
			}
			assertDirEmpty(t, outside, "victim")
		})
	}

	// The no-replace guarantee must hold at the publish step itself, not only
	// at the up-front check: a file that appears between the check and the
	// publish is still never replaced. publish is exercised directly with a
	// target created after the temp file is complete.
	t.Run("publish race", func(t *testing.T) {
		dir := t.TempDir()
		tmp := filepath.Join(dir, ".tmp-race")
		mustWrite(t, tmp, data)
		target := filepath.Join(dir, "out.bin")
		mustWrite(t, target, orig)
		if err := publishNoReplace(tmp, target); !errors.Is(err, ErrExists) {
			t.Fatalf("publishNoReplace onto existing file: err = %v, want ErrExists", err)
		}
		assertFileContent(t, target, orig)

		link := filepath.Join(dir, "link.bin")
		victim := filepath.Join(t.TempDir(), "victim")
		mustWrite(t, victim, orig)
		if err := os.Symlink(victim, link); err != nil {
			t.Fatal(err)
		}
		if err := publishNoReplace(tmp, link); !errors.Is(err, ErrExists) {
			t.Fatalf("publishNoReplace onto symlink: err = %v, want ErrExists", err)
		}
		assertFileContent(t, victim, orig)
		assertSymlinkTo(t, link, victim)
	})
}

func testDestination(t *testing.T) {
	data := []byte("x")
	sum := sha256.Sum256(data)
	cases := []struct {
		name  string
		setup func(t *testing.T) (dest string, untouched string)
	}{
		{"symlink to directory", func(t *testing.T) (string, string) {
			real := t.TempDir()
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			return link, real
		}},
		// Lstat follows a symlink when the path ends in "/" or "/.", so
		// these must be refused too (shell tab completion adds the "/").
		{"symlink to directory trailing slash", func(t *testing.T) (string, string) {
			real := t.TempDir()
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			return link + "/", real
		}},
		{"symlink to directory trailing slash dot", func(t *testing.T) (string, string) {
			real := t.TempDir()
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			return link + "/.", real
		}},
		{"regular file", func(t *testing.T) (string, string) {
			f := filepath.Join(t.TempDir(), "file")
			mustWrite(t, f, []byte("not a dir"))
			return f, ""
		}},
		{"missing", func(t *testing.T) (string, string) {
			return filepath.Join(t.TempDir(), "nope"), ""
		}},
		{"empty path", func(t *testing.T) (string, string) {
			return "", ""
		}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			dest, untouched := tc.setup(t)
			p, err := WriteFile(dest, "out.bin", data, 1, sum)
			if !errors.Is(err, ErrDestination) {
				t.Fatalf("WriteFile(dest=%q): err = %v, path = %q, want ErrDestination", dest, err, p)
			}
			if untouched != "" {
				assertDirEmpty(t, untouched)
			}
		})
	}
}

// testNoExtractionPath asserts ART-1 D7: Phase 1 never extracts, decompresses
// or executes what it receives, so archive and decompression bombs have no
// reachable code path. It fails if any non-test file in this package imports a
// package that could do one of those things. Adding such an import is a scope
// change that needs its own decision and its own bomb defences.
func testNoExtractionPath(t *testing.T) {
	forbidden := []string{"archive/", "compress/", "os/exec", "plugin"}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		af, err := parser.ParseFile(fset, f, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", f, err)
		}
		checked++
		for _, imp := range af.Imports {
			path, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Fatal(err)
			}
			for _, bad := range forbidden {
				if path == strings.TrimSuffix(bad, "/") || strings.HasPrefix(path, bad) {
					t.Errorf("%s imports %q: Phase 1 artifacts are never extracted, decompressed or executed (ART-1 D7)", f, path)
				}
			}
		}
	}
	// fs.go must be among the files checked, or this guard checks nothing.
	if checked == 0 {
		t.Fatal("no non-test Go files found; the no-extraction guard checked nothing")
	}
	if _, err := os.Stat("fs.go"); err != nil {
		t.Fatalf("fs.go not found from test working directory: %v", err)
	}
}

func mustWrite(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func assertFileContent(t *testing.T, p string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s content = %q, want %q (written through)", p, got, want)
	}
}

func assertSymlinkTo(t *testing.T, link, target string) {
	t.Helper()
	fi, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("%s is no longer a symlink (mode %v): it was replaced", link, fi.Mode())
	}
	got, err := os.Readlink(link)
	if err != nil {
		t.Fatal(err)
	}
	if got != target {
		t.Fatalf("%s now points to %q, want %q", link, got, target)
	}
}

func listDir(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

// assertDirEmpty fails if dir holds any entry other than the allowed names.
func assertDirEmpty(t *testing.T, dir string, allowed ...string) {
	t.Helper()
	ok := map[string]bool{}
	for _, a := range allowed {
		ok[a] = true
	}
	for _, n := range listDir(t, dir) {
		if !ok[n] {
			t.Fatalf("unexpected entry %q left in %s", n, dir)
		}
	}
}

func assertDirOnly(t *testing.T, dir string, name string) {
	t.Helper()
	names := listDir(t, dir)
	if len(names) != 1 || names[0] != name {
		t.Fatalf("%s holds %v, want only %q", dir, names, name)
	}
}
