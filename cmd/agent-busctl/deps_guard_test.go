package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// depsGuardRoots are the build graphs that must never link a third-party
// module: the server binary, the CLI binary, and the client package an
// agent can embed (invariant 7). cmd/agent-bus-tui is deliberately NOT
// here — TUI-1/TUI-2 let it link bubbletea/lipgloss; it is used below only
// as a POSITIVE control proving this guard can see a third-party module at
// all.
//
// noprompt_guard_test.go's TestBusctlNeverPrompts already bans a DIRECT
// third-party import in these same two trees via an AST walk, but it is
// blind to a package reached TRANSITIVELY (an internal/ package that picks
// up a dependency, or a future indirect one). This test closes that gap by
// asking the Go toolchain for the full dependency closure instead of
// parsing import declarations by hand (TUI-9, invariant 8).
var depsGuardRoots = []string{
	"./cmd/agent-bus",
	"./cmd/agent-busctl",
	"./client/...",
}

// depsGuardTUIRoot is cmd/agent-bus-tui, the ONE tree allowed to link a
// terminal UI library. If this guard ever reported it clean, that would
// mean the guard cannot see third-party modules at all and is vacuously
// passing everything else too.
const depsGuardTUIRoot = "./cmd/agent-bus-tui"

// depsGuardTUIThirdPartyModule is a module cmd/agent-bus-tui is known to
// depend on (go.mod: github.com/charmbracelet/bubbletea). Pinned to the
// module path, not a version, so a bump does not break this control.
const depsGuardTUIThirdPartyModule = "github.com/charmbracelet/bubbletea"

// depPkg is one line of `go list -deps -f` output: the import path,
// whether it is a standard-library package, and the module it belongs to
// (empty for stdlib and for GOPATH-mode packages with no module).
type depPkg struct {
	importPath string
	standard   bool
	modulePath string
}

// findGoTool locates the `go` binary the same way go/build's own tests do:
// first by PATH, then by GOROOT/bin/go. If neither exists, the test SKIPS
// rather than failing — but a skip here means the dependency closure was
// never inspected, so the proof is VACUOUS, not a pass. proof-check.sh
// treats a skipped leaf as exactly that.
func findGoTool(t *testing.T) string {
	t.Helper()
	if p, err := exec.LookPath("go"); err == nil {
		return p
	}
	if gr := runtime.GOROOT(); gr != "" {
		candidate := filepath.Join(gr, "bin", "go")
		if fi, err := os.Stat(candidate); err == nil && !fi.IsDir() {
			return candidate
		}
	}
	t.Skip("no `go` tool found via exec.LookPath(\"go\") or runtime.GOROOT()/bin/go; " +
		"this guard did not run `go list -deps` and its result is VACUOUS, not a pass")
	return "" // unreachable; t.Skip stops the test
}

// depsGuardModuleRoot walks up from this test file's own source location to
// find the directory containing go.mod, so the test does not depend on
// `go test`'s working directory (the package directory, cmd/agent-busctl)
// matching the module root.
func depsGuardModuleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed; cannot locate this test file to find the module root")
	}
	dir := filepath.Dir(file)
	for {
		if fi, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil && !fi.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("walked up from %s to filesystem root without finding go.mod", file)
		}
		dir = parent
	}
}

// goListDeps runs `go list -deps` for the given patterns, rooted at root,
// and parses each result line. It fails (not skips) on any `go list`
// error or malformed output line: by this point the tool was found, so a
// failure here is this module's build graph being broken, not toolchain
// absence.
func goListDeps(t *testing.T, goTool, root string, patterns ...string) []depPkg {
	t.Helper()
	args := append([]string{"list", "-deps", "-f",
		"{{.ImportPath}}|{{.Standard}}|{{if .Module}}{{.Module.Path}}{{end}}"},
		patterns...)
	cmd := exec.Command(goTool, args...)
	cmd.Dir = root
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s (in %s) failed: %v\n%s", goTool, strings.Join(args, " "), root, err, out)
	}
	var pkgs []depPkg
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 3)
		if len(parts) != 3 {
			t.Fatalf("unparseable `go list -deps` line %q (want 3 fields separated by |)", line)
		}
		pkgs = append(pkgs, depPkg{
			importPath: parts[0],
			standard:   parts[1] == "true",
			modulePath: parts[2],
		})
	}
	return pkgs
}

// TestGoListDepsNoThirdParty is TUI-9: the full dependency closure of
// cmd/agent-bus, cmd/agent-busctl and client/... contains nothing outside
// the standard library and this module (github.com/dodgymike/agent-bus).
// Membership is decided by the Module field `go list` itself reports, never
// by a path heuristic (a package whose import path happens to look
// first-party, or whose path contains no dot, is not evidence either way —
// only Module.Path is).
func TestGoListDepsNoThirdParty(t *testing.T) {
	goTool := findGoTool(t)
	root := depsGuardModuleRoot(t)

	mainModCmd := exec.Command(goTool, "list", "-m")
	mainModCmd.Dir = root
	out, err := mainModCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s list -m (in %s) failed: %v\n%s", goTool, root, err, out)
	}
	mainModule := strings.TrimSpace(string(out))
	if mainModule == "" {
		t.Fatalf("`go list -m` printed an empty module path; cannot decide module membership")
	}

	pkgs := goListDeps(t, goTool, root, depsGuardRoots...)
	if len(pkgs) == 0 {
		t.Fatalf("`go list -deps %v` returned 0 packages; this guard inspected nothing and would pass on anything (vacuous)", depsGuardRoots)
	}

	var thirdParty []depPkg
	for _, p := range pkgs {
		if p.standard {
			continue
		}
		if p.modulePath == mainModule {
			continue
		}
		thirdParty = append(thirdParty, p)
	}
	for _, p := range thirdParty {
		t.Errorf("%s (module %q) is a third-party dependency of %v. cmd/agent-bus, cmd/agent-busctl and client/ import only the standard library and %s (invariant 8); a new third-party dependency here needs a DECISIONS.md entry and review.",
			p.importPath, p.modulePath, depsGuardRoots, mainModule)
	}

	// Positive control: prove this guard can actually SEE a third-party
	// module, by pointing it at the one tree that is allowed to have one.
	// If this sub-test ever failed, the checks above would be passing
	// vacuously — not because the build graph is clean, but because the
	// guard cannot detect a third-party dependency at all.
	t.Run("PositiveControlTUILinksBubbletea", func(t *testing.T) {
		tuiPkgs := goListDeps(t, goTool, root, depsGuardTUIRoot)
		if len(tuiPkgs) == 0 {
			t.Fatalf("`go list -deps %s` returned 0 packages; cannot prove this guard can see a third-party module", depsGuardTUIRoot)
		}
		for _, p := range tuiPkgs {
			if p.modulePath == depsGuardTUIThirdPartyModule {
				return
			}
		}
		t.Errorf("%s does not link module %q. Either the TUI dropped bubbletea (update CONTRACTS-CLI.md / DECISIONS.md), or this guard's module-membership check is broken and the checks above are vacuous.",
			depsGuardTUIRoot, depsGuardTUIThirdPartyModule)
	})
}
