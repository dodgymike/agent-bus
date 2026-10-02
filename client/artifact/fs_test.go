package artifact

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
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
			dir := destDir(t)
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
			dir := destDir(t)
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
			real := destDir(t)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			return link, real
		}},
		// Lstat follows a symlink when the path ends in "/" or "/.", so
		// these must be refused too (shell tab completion adds the "/").
		{"symlink to directory trailing slash", func(t *testing.T) (string, string) {
			real := destDir(t)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(real, link); err != nil {
				t.Fatal(err)
			}
			return link + "/", real
		}},
		{"symlink to directory trailing slash dot", func(t *testing.T) (string, string) {
			real := destDir(t)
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
				// The symlink cases: refused because of the symlink, not
				// because of some other destination rule.
				if !strings.Contains(err.Error(), "is a symlink") {
					t.Fatalf("WriteFile(dest=%q) refused for another reason: %v", dest, err)
				}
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
	forbidden := noExtractionForbidden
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

// TestWriteFileRefusesWorldWritableNonStickyDestination is ART-21's proof.
// WriteFile must refuse a destination directory in which another local user
// could rename or unlink the verified temp file before it is linked to its
// final name: one that is group- or world-writable without the sticky bit,
// or one owned by a user other than this process and root. Each refusal
// wraps ErrDestination, names the reason, and leaves the directory empty.
func TestWriteFileRefusesWorldWritableNonStickyDestination(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Fatal("this proof needs Unix permission bits and owners; run it on Unix (a skip would be scored VACUOUS)")
	}
	data := []byte("payload")
	sum := sha256.Sum256(data)

	// The ownership rule depends on statUID reading the owner from a real
	// stat result. If it ever reported false on Unix, every check below
	// would be skipped and the refusal cases would fail, but say so first.
	t.Run("stat carries owner", func(t *testing.T) {
		fi, err := os.Lstat(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		uid, ok := statUID(fi)
		if !ok {
			t.Fatalf("statUID(%T) = false on %s; the destination owner check would never run", fi.Sys(), runtime.GOOS)
		}
		if uid != uint64(os.Geteuid()) {
			t.Fatalf("statUID of a fresh t.TempDir() = %d, want euid %d", uid, os.Geteuid())
		}
	})

	modes := []struct {
		name   string
		mode   os.FileMode
		refuse bool
	}{
		{"0700 owner only", 0o700, false},
		{"0755 others read", 0o755, false},
		{"0750 group read", 0o750, false},
		{"1777 world-writable sticky", os.ModeSticky | 0o777, false},
		{"1770 group-writable sticky", os.ModeSticky | 0o770, false},
		{"0777 world-writable", 0o777, true},
		{"0770 group-writable", 0o770, true},
		{"0775 group-writable (umask 002 default)", 0o775, true},
		{"0730 group write only", 0o730, true},
		{"0707 world-writable only", 0o707, true},
		{"0703 world write only", 0o703, true},
	}
	for _, tc := range modes {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// Chmod after creation: Mkdir's mode is filtered by the umask.
			if err := os.Chmod(dir, tc.mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			fi, err := os.Lstat(dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode() & (os.ModePerm | os.ModeSticky); got != tc.mode {
				t.Fatalf("fixture mode %v, want %v", got, tc.mode)
			}
			p, err := WriteFile(dir, "out.bin", data, int64(len(data)), sum)
			if !tc.refuse {
				if err != nil {
					t.Fatalf("WriteFile into mode %v: %v, want success", tc.mode, err)
				}
				assertDirOnly(t, dir, "out.bin")
				return
			}
			if !errors.Is(err, ErrDestination) {
				t.Fatalf("WriteFile into mode %v: err = %v, path = %q, want ErrDestination", tc.mode, err, p)
			}
			if !strings.Contains(err.Error(), "without the sticky bit") {
				t.Fatalf("WriteFile into mode %v refused for another reason: %v", tc.mode, err)
			}
			if p != "" {
				t.Fatalf("WriteFile returned path %q on refusal", p)
			}
			// Refused before the temp file is created.
			assertDirEmpty(t, dir)
		})
	}

	// A process cannot chown a directory to another user without root, so
	// the owner rule is exercised through checkOwnerMode, which
	// checkDestinationOwner calls with the uid statUID read.
	euid := uint64(os.Geteuid())
	owners := []struct {
		name   string
		uid    uint64
		mode   os.FileMode
		refuse bool
	}{
		{"self 0700", euid, os.ModeDir | 0o700, false},
		{"root 0755", 0, os.ModeDir | 0o755, false},
		{"root 1777 like /tmp", 0, os.ModeDir | os.ModeSticky | 0o777, false},
		{"other user 0700", euid + 1, os.ModeDir | 0o700, true},
		{"other user 1777 sticky", euid + 1, os.ModeDir | os.ModeSticky | 0o777, true},
	}
	if euid == 0 {
		// Running as root: uid 0 IS self; still exercise a foreign owner.
		owners[3].uid, owners[4].uid = 1, 1
	}
	for _, tc := range owners {
		tc := tc
		t.Run("owner "+tc.name, func(t *testing.T) {
			err := checkOwnerMode("/d", tc.uid, int(euid), tc.mode)
			if !tc.refuse {
				if err != nil {
					t.Fatalf("checkOwnerMode(uid %d, %v) = %v, want nil", tc.uid, tc.mode, err)
				}
				return
			}
			if !errors.Is(err, ErrDestination) || !strings.Contains(err.Error(), "is owned by uid") {
				t.Fatalf("checkOwnerMode(uid %d, %v) = %v, want ErrDestination naming the owner", tc.uid, tc.mode, err)
			}
		})
	}

	// A FileInfo whose Sys() is not a *syscall.Stat_t (not from os.Lstat on
	// Unix): statUID reports false and neither rule applies.
	t.Run("no owner information", func(t *testing.T) {
		for _, sys := range []interface{}{nil, struct{ Uid uint32 }{}, &struct{ Uid uint32 }{}} {
			fi := fakeDirInfo{mode: os.ModeDir | 0o777, sys: sys}
			if _, ok := statUID(fi); ok {
				t.Fatalf("statUID(%T) = true, want false", sys)
			}
			if err := checkDestinationOwner("/d", fi); err != nil {
				t.Fatalf("checkDestinationOwner(%T) = %v, want nil", sys, err)
			}
		}
	})

	// checkDestinationOwner must pass the uid statUID read into the owner
	// rule. That needs a syscall.Stat_t, so the subtest lives in the
	// Unix-only owner_unix_test.go. Fail, never skip, if it is not linked.
	t.Run("owner wiring", func(t *testing.T) {
		if ownerWiringTest == nil {
			t.Fatal("owner_unix_test.go did not register ownerWiringTest; the statUID -> checkOwnerMode wiring is untested")
		}
		ownerWiringTest(t)
	})
}

// ownerWiringTest is set by owner_unix_test.go's init.
var ownerWiringTest func(*testing.T)

type fakeDirInfo struct {
	mode os.FileMode
	sys  interface{}
}

func (f fakeDirInfo) Name() string       { return "d" }
func (f fakeDirInfo) Size() int64        { return 0 }
func (f fakeDirInfo) Mode() os.FileMode  { return f.mode }
func (f fakeDirInfo) ModTime() time.Time { return time.Time{} }
func (f fakeDirInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeDirInfo) Sys() interface{}   { return f.sys }

// noExtractionForbidden lists the import paths Phase 1 artifacts must never
// reach (ART-1 D7). An entry ending in "/" forbids that tree; any other entry
// forbids exactly that package and its subtree.
var noExtractionForbidden = []string{"archive/", "compress/", "os/exec", "plugin"}

func isForbiddenImport(path string) bool {
	for _, bad := range noExtractionForbidden {
		if path == strings.TrimSuffix(bad, "/") || strings.HasPrefix(path, strings.TrimSuffix(bad, "/")+"/") {
			return true
		}
	}
	return false
}

// forbiddenProcessCalls are functions that start another program without
// importing os/exec. Keyed by package import path; values are the exported
// names. Any reference counts, not only a call, so a function value taken
// from one is caught too.
var forbiddenProcessCalls = map[string][]string{
	"os":                    {"StartProcess"},
	"syscall":               {"Exec", "ForkExec", "StartProcess"},
	"golang.org/x/sys/unix": {"Exec"},
}

// listedPkg is one package from `go list -deps`.
type listedPkg struct {
	importPath string
	standard   bool
	dir        string
	files      []string // non-test Go files, including ones excluded by build tags
}

// goTool finds the go binary. It FAILS rather than skips when there is none:
// a skipped guard is a guard that checked nothing.
func goTool(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	if gr := runtime.GOROOT(); gr != "" {
		p := filepath.Join(gr, "bin", "go")
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p
		}
	}
	t.Fatal("no go tool on PATH or in GOROOT/bin; the no-extraction transitive guard cannot run")
	return ""
}

// goListDeps returns the dependency closure of pattern, including pattern
// itself, as the toolchain resolves it for a CGO_ENABLED=0 build. Only stdout
// is parsed; stderr is reported on failure.
func goListDeps(t *testing.T, pattern string) []listedPkg {
	t.Helper()
	args := []string{"list", "-deps", "-f",
		`{{.ImportPath}}|{{.Standard}}|{{.Dir}}|{{join .GoFiles ","}},{{join .CgoFiles ","}},{{join .IgnoredGoFiles ","}}`,
		pattern}
	cmd := exec.Command(goTool(t), args...)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("go %s: %v\nstderr:\n%s", strings.Join(args, " "), err, stderr.String())
	}
	var pkgs []listedPkg
	for _, line := range strings.Split(strings.TrimSpace(stdout.String()), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 4)
		if len(parts) != 4 {
			t.Fatalf("unparseable go list line %q (want 4 fields separated by |)", line)
		}
		p := listedPkg{importPath: parts[0], standard: parts[1] == "true", dir: parts[2]}
		for _, f := range strings.Split(parts[3], ",") {
			if f != "" && !strings.HasSuffix(f, "_test.go") {
				p.files = append(p.files, f)
			}
		}
		pkgs = append(pkgs, p)
	}
	if len(pkgs) == 0 {
		t.Fatalf("go list -deps %s returned no packages; the guard checked nothing\nstderr:\n%s", pattern, stderr.String())
	}
	return pkgs
}

// forbiddenDeps returns the packages in pkgs that isForbiddenImport refuses.
func forbiddenDeps(pkgs []listedPkg) []string {
	var bad []string
	for _, p := range pkgs {
		if isForbiddenImport(p.importPath) {
			bad = append(bad, p.importPath)
		}
	}
	return bad
}

// processCallRefs parses one Go source file and returns every reference to a
// forbiddenProcessCalls function, resolving import aliases. A dot import of
// one of those packages is reported too, since its names could then be used
// unqualified.
func processCallRefs(fset *token.FileSet, filename string, src interface{}) ([]string, error) {
	af, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	local := map[string]string{} // local name -> import path
	var refs []string
	for _, imp := range af.Imports {
		path, err := strconv.Unquote(imp.Path.Value)
		if err != nil {
			return nil, err
		}
		if _, watched := forbiddenProcessCalls[path]; !watched {
			continue
		}
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		if name == "." {
			refs = append(refs, fmt.Sprintf("%s: dot import of %q", fset.Position(imp.Pos()), path))
			continue
		}
		local[name] = path
	}
	ast.Inspect(af, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		path, ok := local[id.Name]
		if !ok {
			return true
		}
		for _, fn := range forbiddenProcessCalls[path] {
			if sel.Sel.Name == fn {
				refs = append(refs, fmt.Sprintf("%s: %s.%s", fset.Position(sel.Pos()), path, fn))
			}
		}
		return true
	})
	return refs, nil
}

// TestNoExtractionGuardTransitiveDeps is ART-22's proof. It extends ART-13's
// direct-import guard (testNoExtractionPath) to:
//   - the full dependency closure of package client/artifact, as reported by
//     `go list -deps` for a CGO_ENABLED=0 build: no package in it may be
//     archive/*, compress/*, os/exec or plugin;
//   - every non-standard-library package in that closure, including
//     client/artifact itself: no source file may reference os.StartProcess,
//     syscall.Exec, syscall.ForkExec, syscall.StartProcess or
//     golang.org/x/sys/unix.Exec, which start a program without os/exec.
//
// The closure is that of client/artifact only. client/artifact/gitadapter
// is a separate package that runs git through os/exec by design; it is not
// a dependency of client/artifact and is not checked here.
func TestNoExtractionGuardTransitiveDeps(t *testing.T) {
	const self = "github.com/dodgymike/agent-bus/client/artifact"
	pkgs := goListDeps(t, ".")

	t.Run("closure", func(t *testing.T) {
		found := false
		for _, p := range pkgs {
			if p.importPath == self {
				found = true
			}
		}
		if !found {
			t.Fatalf("go list -deps . from the test directory did not include %s; the guard is not looking at this package", self)
		}
		// The closure always holds the runtime and os; a short list means
		// go list did not resolve the graph.
		if len(pkgs) < 10 {
			t.Fatalf("closure of %s has only %d packages; expected the full stdlib graph", self, len(pkgs))
		}
		for _, bad := range forbiddenDeps(pkgs) {
			t.Errorf("%s depends (directly or transitively) on %s: Phase 1 artifacts are never extracted, decompressed or executed (ART-1 D7)", self, bad)
		}
	})

	t.Run("process_start_calls", func(t *testing.T) {
		fset := token.NewFileSet()
		scanned, sawFS := 0, false
		for _, p := range pkgs {
			if p.standard {
				continue
			}
			for _, f := range p.files {
				full := filepath.Join(p.dir, f)
				refs, err := processCallRefs(fset, full, nil)
				if err != nil {
					t.Fatalf("parse %s: %v", full, err)
				}
				scanned++
				if p.importPath == self && f == "fs.go" {
					sawFS = true
				}
				for _, r := range refs {
					t.Errorf("%s (package %s) references a process-start function: Phase 1 artifacts are never executed (ART-1 D7)", r, p.importPath)
				}
			}
		}
		if scanned == 0 || !sawFS {
			t.Fatalf("scanned %d files and fs.go seen=%v; the process-start check visited nothing useful", scanned, sawFS)
		}
	})

	// Positive controls: the same functions applied to inputs known to be
	// bad must report them. If these fail, the checks above pass vacuously.
	t.Run("control_transitive_dep_seen", func(t *testing.T) {
		// net/rpc does not import compress/* itself; it reaches
		// compress/gzip through net/http. The control proves the check
		// sees a TRANSITIVE dependency, not just a direct import.
		bad := forbiddenDeps(goListDeps(t, "net/rpc"))
		if !containsString(bad, "compress/gzip") {
			t.Fatalf("forbiddenDeps(closure of net/rpc) = %v, want it to include compress/gzip", bad)
		}
		if got := forbiddenDeps(goListDeps(t, "os/exec")); !containsString(got, "os/exec") {
			t.Fatalf("forbiddenDeps(closure of os/exec) = %v, want os/exec", got)
		}
	})

	t.Run("control_process_call_seen", func(t *testing.T) {
		src := `package x
import (
	"os"
	sc "syscall"
	. "syscall"
)
var f = os.StartProcess
func g() { sc.ForkExec("", nil, nil); _ = ForkExec; os.Open("") }
`
		refs, err := processCallRefs(token.NewFileSet(), "control.go", src)
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Join(refs, "\n")
		for _, want := range []string{"os.StartProcess", "syscall.ForkExec", `dot import of "syscall"`} {
			if !strings.Contains(joined, want) {
				t.Errorf("processCallRefs missed %s; got:\n%s", want, joined)
			}
		}
		if strings.Contains(joined, "Open") {
			t.Errorf("processCallRefs flagged os.Open:\n%s", joined)
		}
		if len(refs) != 3 {
			t.Errorf("processCallRefs found %d refs, want 3:\n%s", len(refs), joined)
		}
	})
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// destDir returns a fresh directory with mode 0700. t.TempDir() creates its
// directory with 0777 filtered by the umask, which is 0775 under umask 002,
// and WriteFile refuses a group-writable destination (ART-21). Using destDir
// also means a case meant to be refused for another reason (a symlink) is not
// refused for the mode instead.
func destDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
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
