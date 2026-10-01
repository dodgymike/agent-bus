package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// tuiGuardFile is this file, relative to the package directory. It is the
// only file the walk skips: it must name the imports it bans in order to ban
// them. Every other file in the package, including every other test file, is
// scanned and counted.
const tuiGuardFile = "guard_test.go"

// clientImport is the one sanctioned way for the TUI to reach a bus.
const clientImport = "github.com/dodgymike/agent-bus/client"

// modulePath is this module. tuiPackagePrefix is the TUI's own tree.
const (
	modulePath       = "github.com/dodgymike/agent-bus"
	tuiPackagePrefix = modulePath + "/cmd/agent-bus-tui"
)

// moduleInternal is the prefix of every server-side package. The TUI is a
// client; nothing under it is for the TUI.
const moduleInternal = "github.com/dodgymike/agent-bus/internal"

// tuiGuardRoots is the directory this guard polices: the TUI binary.
func tuiGuardRoots() []string { return []string{"."} }

// walkTUIFiles parses every .go file under the guard roots and calls fn with
// the parsed file. It FAILS if it scanned no files: a guard that inspected
// nothing passes, and that is the failure mode this helper exists to rule out
// (the same discipline as client/guard_test.go's walkGoFiles).
func walkTUIFiles(t *testing.T, fn func(path string, isTest bool, f *ast.File)) (scanned, scannedProd int) {
	t.Helper()
	fset := token.NewFileSet()
	for _, root := range tuiGuardRoots() {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() || !strings.HasSuffix(path, ".go") {
				return nil
			}
			// Compared as a cleaned path, not a basename, so a file with the
			// same name in a future subdirectory is still scanned.
			if filepath.Clean(path) == tuiGuardFile {
				return nil
			}
			f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if perr != nil {
				return perr
			}
			isTest := strings.HasSuffix(path, "_test.go")
			scanned++
			if !isTest {
				scannedProd++
			}
			fn(path, isTest, f)
			return nil
		})
		if err != nil {
			t.Fatalf("walking %s: %v", root, err)
		}
	}
	if scanned == 0 {
		t.Fatalf("scanned 0 .go files under %v; this guard is vacuous", tuiGuardRoots())
	}
	if scannedProd == 0 {
		t.Fatalf("scanned 0 non-test .go files under %v; the TUI binary is missing and this guard is vacuous", tuiGuardRoots())
	}
	return scanned, scannedProd
}

// TestTUIUsesClientPackageOnly is TUI-3 property 1: the terminal interface
// sits ON the client package and cannot reach past it.
//
// Invariant 7: nobody hand-writes HTTP, and client/ is outside internal/ so it
// can be embedded. The TUI is a fourth surface over that package. If it built
// its own requests, or named the server's routes, it would be a second,
// divergent implementation of enrol/send/wait that none of client/'s pinning,
// signing or retry rules cover.
//
// What it asserts, over every .go file in cmd/agent-bus-tui except this one:
//
//  1. NON-TEST files import none of: net/http or any net/http/ subpackage
//     (request construction), net (raw sockets), crypto/tls and crypto/x509
//     (a second TLS configuration; client/pin.go is the only one), os/exec
//     (shelling out to curl or another binary is hand-written HTTP by another
//     route), or anything under the module's internal/ tree. A non-test file
//     may import a package from THIS module only if it is client/... or the
//     TUI's own cmd/agent-bus-tui/...: a helper package elsewhere in the
//     module would sit outside this walk, and could build requests for the
//     TUI with none of these checks seeing it.
//  2. NO file, test or not, imports internal/httpapi. Its route constants are
//     the server's surface; a TUI that names them is constructing routes.
//     Test files may import net/http(/httptest) to stand up a stub bus, as
//     cmd/agent-busctl's tests do.
//  3. NO non-test file contains a string literal containing "/v1/" (or equal
//     to "/v1"). Those are bus route paths; spelling one is constructing a
//     route by hand even with no forbidden import in sight. It does not see
//     a path assembled by concatenation; with net/http banned that only
//     matters through a client escape hatch.
//  4. AT LEAST ONE non-test file imports the client package. Without this
//     check the guard passes on a TUI that talks to nothing, and keeps passing
//     after someone deletes the client import and hand-rolls the transport in
//     a package this walk does not see.
//
// It reads the import graph through go/parser, not grep, so a comment that
// mentions net/http is not an import and an aliased import still is.
func TestTUIUsesClientPackageOnly(t *testing.T) {
	bannedProd := func(p string) string {
		switch {
		case p == "net/http" || strings.HasPrefix(p, "net/http/"):
			return "builds HTTP requests directly; go through the client package"
		case p == "net":
			return "opens raw sockets; go through the client package"
		case p == "crypto/tls" || p == "crypto/x509":
			return "configures TLS itself; client/pin.go is the only TLS configuration a client may use (invariant 11)"
		case p == "os/exec":
			return "can shell out to curl or another binary, which is hand-written HTTP by another route; embed the client package instead"
		case p == moduleInternal || strings.HasPrefix(p, moduleInternal+"/"):
			return "is a server package; the TUI is a client and reaches the bus only through the client package"
		}
		return ""
	}

	var clientImports int
	walkTUIFiles(t, func(path string, isTest bool, f *ast.File) {
		for _, imp := range f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				t.Errorf("%s: unparseable import %s: %v", path, imp.Path.Value, err)
				continue
			}
			if p == moduleInternal+"/httpapi" || strings.HasPrefix(p, moduleInternal+"/httpapi/") {
				t.Errorf("%s imports %s. Its route constants are the server's surface; the TUI must not name routes (TUI-3, invariant 7). Use the client package.", path, p)
				continue
			}
			if isTest {
				continue
			}
			if why := bannedProd(p); why != "" {
				t.Errorf("%s imports %s, which %s (TUI-3, invariant 7).", path, p, why)
			} else if (p == modulePath || strings.HasPrefix(p, modulePath+"/")) &&
				p != clientImport && !strings.HasPrefix(p, clientImport+"/") &&
				p != tuiPackagePrefix && !strings.HasPrefix(p, tuiPackagePrefix+"/") {
				t.Errorf("%s imports %s. From this module the TUI may import only the client package (and its subpackages) and its own cmd/agent-bus-tui tree; any other package is outside this guard's walk (TUI-3, invariant 7).", path, p)
			}
			if p == clientImport {
				clientImports++
			}
		}
		if isTest {
			return
		}
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			v, err := strconv.Unquote(lit.Value)
			if err != nil {
				return true
			}
			if strings.Contains(v, "/v1/") || v == "/v1" {
				t.Errorf("%s: string literal %q names a bus route. The TUI must not construct routes; call the client package (TUI-3, invariant 7).", path, v)
			}
			return true
		})
	})
	if clientImports == 0 {
		t.Errorf("no non-test file in cmd/agent-bus-tui imports %s. The TUI must reach the bus through the client package; a TUI that imports nothing from it is either not talking to the bus or doing it some other way (TUI-3).", clientImport)
	}
}
