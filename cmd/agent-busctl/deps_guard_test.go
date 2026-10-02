package main

import (
	"bytes"
	"fmt"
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

// depsGuardBuildEnv is the build environment every `go` invocation in this
// guard runs under, appended after os.Environ() so it overrides the host's
// value. It matches the container build: the Dockerfile builds all three
// binaries with CGO_ENABLED=0. Without it `go list` resolves in the host's
// default context (CGO_ENABLED=1 on a box with a C compiler), and a
// third-party import in a file gated behind `//go:build !cgo` would ship in
// the image without being listed here (TUI-11 item 1).
var depsGuardBuildEnv = []string{"CGO_ENABLED=0"}

// goToolCmd builds an exec.Cmd for the go tool with the guard's build
// environment and working directory. Every `go` call in this file goes
// through it so none can run in a different context from the others.
func goToolCmd(goTool, root string, args ...string) *exec.Cmd {
	cmd := exec.Command(goTool, args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), depsGuardBuildEnv...)
	return cmd
}

// runGoTool runs cmd and returns its stdout only. stderr is captured in a
// separate buffer and appears only in the error, so a notice the go tool
// writes to stderr (for example `go: downloading ...` on a cold module cache)
// can never be parsed as a package line (TUI-11 item 2).
func runGoTool(cmd *exec.Cmd) ([]byte, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return out, fmt.Errorf("%s %s (in %s) failed: %v\nstderr:\n%s\nstdout:\n%s",
			cmd.Path, strings.Join(cmd.Args[1:], " "), cmd.Dir, err, stderr.String(), out)
	}
	return out, nil
}

// goListDepsFormat is the -f template goListDeps parses: import path,
// whether the package is standard library, and its module path.
const goListDepsFormat = "{{.ImportPath}}|{{.Standard}}|{{if .Module}}{{.Module.Path}}{{end}}"

// listDeps runs `go list -deps` for the given patterns, rooted at root, and
// parses each stdout line. It returns an error on any `go list` failure or
// malformed line.
//
// Scope limits of this guard (TUI-11 item 4). Neither is a defect to fix
// here; both are listed so nobody reads more into a pass than it covers:
//
//   - `go list -deps` resolves for the HOST GOOS/GOARCH and follows only
//     non-test imports. A third-party import that appears only in a _test.go
//     file, or only in a file built for another OS or architecture, is not in
//     this closure and this guard does not see it. (CGO_ENABLED is pinned to
//     the container's value by depsGuardBuildEnv; GOOS/GOARCH are not, because
//     the image builds for the platform it runs on.)
//   - Third-party source vendored or copied into this module's own tree is
//     reported by `go list` as part of the main module, so isThirdPartyDep
//     classifies it first-party. No module-level check can detect it; it is
//     caught, if at all, by review.
func listDeps(goTool, root string, patterns ...string) ([]depPkg, error) {
	args := append([]string{"list", "-deps", "-f", goListDepsFormat}, patterns...)
	out, err := runGoTool(goToolCmd(goTool, root, args...))
	if err != nil {
		return nil, err
	}
	var pkgs []depPkg
	for _, line := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "|", 3)
		if len(parts) != 3 {
			return nil, fmt.Errorf("unparseable `go list -deps` line %q (want 3 fields separated by |)", line)
		}
		pkgs = append(pkgs, depPkg{
			importPath: parts[0],
			standard:   parts[1] == "true",
			modulePath: parts[2],
		})
	}
	return pkgs, nil
}

// goListDeps is listDeps that fails (not skips) the test on any error: by
// this point the tool was found, so a failure here is this module's build
// graph being broken, not toolchain absence.
func goListDeps(t *testing.T, goTool, root string, patterns ...string) []depPkg {
	t.Helper()
	pkgs, err := listDeps(goTool, root, patterns...)
	if err != nil {
		t.Fatal(err)
	}
	return pkgs
}

// isThirdPartyDep is the ONE classification this guard makes: a package is
// third-party unless `go list` reports it as standard library or as part of
// mainModule. A non-standard package with no module at all (GOPATH mode) is
// third-party, because nothing shows it is ours. Both the main assertion and
// the positive control call this function, so a broken classification fails
// the positive control too (TUI-11 item 3).
func isThirdPartyDep(p depPkg, mainModule string) bool {
	if p.standard {
		return false
	}
	return p.modulePath != mainModule
}

// goListMainModule returns the main module path as `go list -m` reports it.
func goListMainModule(t *testing.T, goTool, root string) string {
	t.Helper()
	out, err := runGoTool(goToolCmd(goTool, root, "list", "-m"))
	if err != nil {
		t.Fatal(err)
	}
	mainModule := strings.TrimSpace(string(out))
	if mainModule == "" {
		t.Fatalf("`go list -m` printed an empty module path; cannot decide module membership")
	}
	return mainModule
}

// TestGoListDepsNoThirdParty is TUI-9: the full dependency closure of
// cmd/agent-bus, cmd/agent-busctl and client/... contains nothing outside
// the standard library and this module (github.com/dodgymike/agent-bus).
// Membership is decided by the Module field `go list` itself reports, never
// by a path heuristic (a package whose import path happens to look
// first-party, or whose path contains no dot, is not evidence either way —
// only Module.Path is). The scope limits are on listDeps.
func TestGoListDepsNoThirdParty(t *testing.T) {
	goTool := findGoTool(t)
	root := depsGuardModuleRoot(t)
	mainModule := goListMainModule(t, goTool, root)

	pkgs := goListDeps(t, goTool, root, depsGuardRoots...)
	if len(pkgs) == 0 {
		t.Fatalf("`go list -deps %v` returned 0 packages; this guard inspected nothing and would pass on anything (vacuous)", depsGuardRoots)
	}

	for _, p := range pkgs {
		if isThirdPartyDep(p, mainModule) {
			t.Errorf("%s (module %q) is a third-party dependency of %v. cmd/agent-bus, cmd/agent-busctl and client/ import only the standard library and %s (invariant 8); a new third-party dependency here needs a DECISIONS.md entry and review.",
				p.importPath, p.modulePath, depsGuardRoots, mainModule)
		}
	}

	// Positive control: prove this guard can actually SEE a third-party
	// module, by pointing it at the one tree that is allowed to have one,
	// and classifying it with the SAME predicate the assertion above uses.
	// If this sub-test ever failed, the checks above would be passing
	// vacuously — not because the build graph is clean, but because the
	// guard cannot detect a third-party dependency at all.
	t.Run("PositiveControlTUILinksBubbletea", func(t *testing.T) {
		tuiPkgs := goListDeps(t, goTool, root, depsGuardTUIRoot)
		if len(tuiPkgs) == 0 {
			t.Fatalf("`go list -deps %s` returned 0 packages; cannot prove this guard can see a third-party module", depsGuardTUIRoot)
		}
		seen, flagged := false, false
		for _, p := range tuiPkgs {
			if p.modulePath == depsGuardTUIThirdPartyModule {
				seen = true
				if isThirdPartyDep(p, mainModule) {
					flagged = true
				}
			}
		}
		if !seen {
			t.Errorf("%s does not link module %q. Either the TUI dropped bubbletea (update CONTRACTS-CLI.md / DECISIONS.md), or this guard's module listing is broken and the checks above are vacuous.",
				depsGuardTUIRoot, depsGuardTUIThirdPartyModule)
		} else if !flagged {
			t.Errorf("%s links module %q but isThirdPartyDep does not classify it as third-party; the classification the main assertion uses is broken and the checks above are vacuous.",
				depsGuardTUIRoot, depsGuardTUIThirdPartyModule)
		}
	})
}

// TestGoListDepsNoThirdPartyRefinements is TUI-11's proof. It pins the three
// behaviour changes to the guard above so that reverting any of them fails
// here, not only in review.
func TestGoListDepsNoThirdPartyRefinements(t *testing.T) {
	const mainMod = "github.com/dodgymike/agent-bus"

	// Item 3: the single classification predicate.
	t.Run("PredicateClassifies", func(t *testing.T) {
		cases := []struct {
			name string
			p    depPkg
			want bool
		}{
			{"stdlib", depPkg{importPath: "net/http", standard: true}, false},
			{"stdlib with a module field still stdlib", depPkg{importPath: "fmt", standard: true, modulePath: "std"}, false},
			{"main module", depPkg{importPath: mainMod + "/client", modulePath: mainMod}, false},
			{"third-party module", depPkg{importPath: "github.com/charmbracelet/bubbletea", modulePath: "github.com/charmbracelet/bubbletea"}, true},
			{"first-party-looking path in another module", depPkg{importPath: mainMod + "/x", modulePath: mainMod + "-fork"}, true},
			{"non-standard with no module (GOPATH)", depPkg{importPath: "example/nomod"}, true},
			{"main-module prefix is not membership", depPkg{importPath: "github.com/dodgymike/agent-bus2/y", modulePath: "github.com/dodgymike/agent-bus2"}, true},
		}
		for _, c := range cases {
			if got := isThirdPartyDep(c.p, mainMod); got != c.want {
				t.Errorf("%s: isThirdPartyDep(%+v) = %v, want %v", c.name, c.p, got, c.want)
			}
		}
	})

	// Items 1 and 2 are checked against a stub go tool, so the result does
	// not depend on the host's cgo default or on the module cache state.
	stubDir := t.TempDir()
	stub := filepath.Join(stubDir, "go")
	// The stub writes a download notice to stderr (what a cold module cache
	// produces), then one package line on stdout whose module field is the
	// CGO_ENABLED value it was run with. STUB_FAIL makes it exit 1.
	script := "#!/bin/sh\n" +
		"echo 'go: downloading example.com/notice v1.0.0' >&2\n" +
		"if [ -n \"$STUB_FAIL\" ]; then echo 'stub failure detail' >&2; exit 1; fi\n" +
		"echo \"example.com/stub|false|cgo=${CGO_ENABLED-unset}\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatalf("writing the stub go tool: %v", err)
	}

	t.Run("StderrNeverParsedAndCgoDisabled", func(t *testing.T) {
		// Force the opposite value in the parent so the stub can only see 0
		// if the guard's own environment overrides it.
		t.Setenv("CGO_ENABLED", "1")
		pkgs, err := listDeps(stub, stubDir, "./...")
		if err != nil {
			t.Fatalf("listDeps over a stub that wrote a notice to stderr failed; stderr is being parsed as package lines: %v", err)
		}
		if len(pkgs) != 1 {
			t.Fatalf("listDeps returned %d packages, want exactly the 1 stdout line: %+v", len(pkgs), pkgs)
		}
		if got := pkgs[0].modulePath; got != "cgo=0" {
			t.Errorf("the go tool ran with %s, want cgo=0: goListDeps must run under CGO_ENABLED=0 to match the Dockerfile build", got)
		}
	})

	t.Run("StderrSurfacedOnFailure", func(t *testing.T) {
		t.Setenv("STUB_FAIL", "1")
		_, err := listDeps(stub, stubDir, "./...")
		if err == nil {
			t.Fatal("listDeps over a failing go tool returned no error")
		}
		if !strings.Contains(err.Error(), "stub failure detail") {
			t.Errorf("listDeps error does not include the tool's stderr: %v", err)
		}
	})

	// Item 1 against the real tool: the context `go list` resolves in has
	// cgo disabled, whatever the host default is.
	t.Run("RealGoListRunsWithCgoDisabled", func(t *testing.T) {
		goTool := findGoTool(t)
		root := depsGuardModuleRoot(t)
		t.Setenv("CGO_ENABLED", "1")
		out, err := runGoTool(goToolCmd(goTool, root, "list", "-f", "{{context.CgoEnabled}}", "./cmd/agent-busctl"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(string(out)); got != "false" {
			t.Errorf("go list resolved with context.CgoEnabled=%s, want false (the container builds with CGO_ENABLED=0)", got)
		}
	})
}
