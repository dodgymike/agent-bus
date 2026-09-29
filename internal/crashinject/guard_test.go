package crashinject

import (
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const importPath = "github.com/dodgymike/agent-bus/internal/crashinject"

// productionImporters walks every non-test .go file under root and returns the
// ones that import this package, plus how many files it parsed.
func productionImporters(t *testing.T, root string) (bad []string, scanned int) {
	t.Helper()
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || name == "vendor" || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, perr := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if perr != nil {
			return perr
		}
		scanned++
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if p == importPath {
				bad = append(bad, path)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", root, err)
	}
	return bad, scanned
}

// TestNoProductionImport fails if any non-test file in the module imports this
// package. KillOnNth SIGKILLs its own process; linked into a server binary it
// is a remote-triggerable crash waiting for a caller.
func TestNoProductionImport(t *testing.T) {
	_, self, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed; the guard cannot locate the module root")
	}
	root := filepath.Join(filepath.Dir(self), "..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("no go.mod at %s: %v; the guard must not pass by scanning nothing", root, err)
	}
	bad, scanned := productionImporters(t, root)
	// This package's own two non-test files are always scanned; a figure this
	// low means the walk found almost nothing and the guard is vacuous.
	if scanned < 50 {
		t.Fatalf("scanned only %d non-test .go files under %s; the guard is not looking at the module", scanned, root)
	}
	if len(bad) != 0 {
		t.Fatalf("non-test files import %s, which SIGKILLs its own process: %v", importPath, bad)
	}
}

// TestNoProductionImportCanFail proves the walker reports a violating file and
// ignores the same import in a _test.go file.
func TestNoProductionImportCanFail(t *testing.T) {
	root := t.TempDir()
	write := func(name, src string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(root, name), []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("prod.go", "package x\n\nimport _ \""+importPath+"\"\n")
	write("ok_test.go", "package x\n\nimport _ \""+importPath+"\"\n")
	bad, scanned := productionImporters(t, root)
	if scanned != 1 || len(bad) != 1 || filepath.Base(bad[0]) != "prod.go" {
		t.Fatalf("got bad=%v scanned=%d, want exactly prod.go flagged out of 1 scanned file", bad, scanned)
	}
}
