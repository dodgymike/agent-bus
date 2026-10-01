package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// noPromptGuardFile is this file, relative to the package directory. It is the
// only file the walk skips: it must name what it bans in order to ban it. Every
// other file under the roots, including every other test file and
// client/guard_test.go, is scanned and counted.
const noPromptGuardFile = "noprompt_guard_test.go"

// noPromptRoots are the trees that must never prompt: this CLI and the client
// package it shells over (an agent that EMBEDS client/ is the third audience
// of invariant 7 and must not meet a prompt either).
func noPromptRoots() []string { return []string{".", filepath.Join("..", "..", "client")} }

// processEntryFile is the one file allowed to touch the process's real stdin
// and ask whether a descriptor is a terminal. Everything else receives an
// injected io.Reader and two booleans through runWithTTY, which is what lets
// tests drive the TTY-dependent paths without owning a terminal.
const processEntryFile = "main.go"

// stdinReaderFiles are the non-test files allowed to use the injected stdin
// reader (selector .stdin) or the stdin-is-a-terminal answer (.stdinIsTTY),
// each for a reason recorded in DECISIONS.md / CLI-4:
//
//   - root.go:         plumbing; copies the injected values into cliEnv.
//   - send.go:         the message body may come from stdin (CLI-4). On a
//     terminal it prints a notice to stderr first; it never prompts.
//   - conversation.go: the same body rule for `conversation send`.
//   - enrol.go:        `--invite-file -` reads an invite from a PIPE and is
//     REFUSED when stdin is a terminal: a credential is never typed in.
//
// Adding a file here is a design change to the never-prompt contract, not a
// constant to append to. Bring it to the reviewer and security gates.
var stdinReaderFiles = map[string]bool{
	"root.go":         true,
	"send.go":         true,
	"conversation.go": true,
	"enrol.go":        true,
}

// terminalImportPrefixes are terminal-handling libraries. None may be imported
// by agent-busctl or client/; the interactive surface is cmd/agent-bus-tui.
var terminalImportPrefixes = []string{
	"github.com/charmbracelet/",
	"github.com/muesli/",
	"github.com/mattn/go-isatty",
	"github.com/gdamore/tcell",
	"github.com/rivo/tview",
	"github.com/nsf/termbox-go",
	"github.com/chzyer/readline",
	"github.com/peterh/liner",
	"github.com/c-bata/go-prompt",
	"github.com/manifoldco/promptui",
	"github.com/AlecAivazis/survey",
	"github.com/erikgeiser/promptkit",
	"github.com/pkg/term",
	"github.com/containerd/console",
	"github.com/moby/term",
	"github.com/creack/pty",
	"golang.org/x/term",
	"golang.org/x/crypto/ssh/terminal",
}

// terminalImportWords catch a terminal library this list has not heard of.
// Applied only to NON-STDLIB import path elements (stdlib has no package that
// matches), so a false positive is a loud failure, never a silent pass.
var terminalImportWords = []string{"term", "tty", "readline", "prompt", "curses", "isatty", "pty"}

// terminalDeviceStrings name a terminal device, or the process's stdin, by
// path. Opening /dev/tty reads the controlling terminal even when stdin is a
// pipe; opening /dev/stdin and its aliases reads the process stdin without
// naming os.Stdin. Both bypass the checks below.
var terminalDeviceStrings = []string{
	"/dev/tty", "/dev/pts", "/dev/console", "CONIN$", "CONOUT$",
	"/dev/stdin", "/dev/fd/0", "/proc/self/fd/0",
}

// thirdPartyImportAllowList is EMPTY: agent-busctl and client/ import only the
// standard library and this module. That is stronger than a list of known
// terminal libraries, and it has to be: golang.org/x/sys/unix (IoctlGetTermios)
// is already in go.sum because the TUI needs it, so a deny-list would let
// agent-busctl import it with no go.mod change. An embedding agent also gets a
// client with no third-party code in it. Adding an entry is a design change
// (invariant 8 needs a DECISIONS.md entry; a crypto library is the expected
// first case under invariant 9) and goes to the reviewer and security gates.
var thirdPartyImportAllowList = map[string]bool{}

// stdinReadingFuncs are functions that read the process's stdin without naming
// os.Stdin: fmt.Scan, fmt.Scanf and fmt.Scanln. fmt.Fscan* on an injected
// reader is fine and is not listed.
var stdinReadingFuncs = map[string]bool{"Scan": true, "Scanf": true, "Scanln": true}

// stdinConsumers are the only calls the injected reader (env.stdin) may be
// passed to. Each reads a message body or an invite from a pipe, with a size
// limit, and never from a terminal branch. Anything else that touches
// env.stdin — an accessor that returns it, a bufio.Reader wrapped around it —
// is a new reader and fails the guard.
var stdinConsumers = map[string]bool{"readBodyStream": true, "ParseInvite": true}

// stdinBoolFields are selector expressions named .stdin that are NOT the
// injected reader: send.go's --stdin flag field, bodySource.stdin. Keyed by
// file, and matched by the TYPE of the selector's operand as resolved by
// go/types: a .stdin selector in send.go is exempt only when its operand is a
// bodySource or *bodySource declared in this package and the selected field is
// a bool (TUI-8). It used to be keyed on the identifier names "src" and "b",
// so `b := env; return b.stdin` passed; a name says nothing about what the
// variable holds. Renaming bodySource fails loudly rather than widening the
// exemption.
var stdinBoolFields = map[string]string{"send.go": "bodySource"}

// termiosSyscallNames are the stdlib syscall identifiers used to put a
// terminal into raw mode or query it, plus the ones that read or duplicate a
// raw descriptor: syscall.Read(0, buf) reads the process stdin and
// syscall.Dup(0) hands it out under another number, neither naming
// syscall.Stdin (TUI-7). client/invite.go's syscall.O_NONBLOCK is not among
// them.
var termiosSyscallNames = map[string]bool{
	"TCGETS": true, "TCSETS": true, "TCSETSW": true, "TCSETSF": true,
	"TIOCGETA": true, "TIOCSETA": true, "TIOCGWINSZ": true, "TIOCSCTTY": true,
	"SYS_IOCTL": true, "Termios": true,
	"Syscall": true, "Syscall6": true, "RawSyscall": true, "RawSyscall6": true,
	"Read": true, "Dup": true, "Dup2": true, "Dup3": true,
}

type noPromptFile struct {
	path   string // as walked, e.g. "send.go" or "../../client/pin.go"
	rel    string // cleaned path; equals the basename for files in this package
	isTest bool
	f      *ast.File
}

// walkNoPromptFiles parses every .go file under noPromptRoots and FAILS if it
// scanned none — a guard that inspected nothing passes (client/guard_test.go's
// discipline, copied deliberately). It also returns the FileSet, so a mutation
// test can parse a planted file into the same position space for go/types.
func walkNoPromptFiles(t *testing.T) ([]noPromptFile, *token.FileSet) {
	t.Helper()
	fset := token.NewFileSet()
	var out []noPromptFile
	for _, root := range noPromptRoots() {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return err
			}
			if info.IsDir() || !strings.HasSuffix(path, ".go") {
				return nil
			}
			// A cleaned path, not a basename: a file of the same name under
			// client/ or a subdirectory is still scanned.
			if filepath.Clean(path) == noPromptGuardFile {
				return nil
			}
			f, perr := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if perr != nil {
				return perr
			}
			out = append(out, noPromptFile{
				path:   path,
				rel:    filepath.Clean(path),
				isTest: strings.HasSuffix(path, "_test.go"),
				f:      f,
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walking %s: %v", root, err)
		}
	}
	if len(out) == 0 {
		t.Fatalf("scanned 0 .go files under %v; this guard is vacuous", noPromptRoots())
	}
	var inPkg int
	for _, nf := range out {
		if nf.rel == filepath.Base(nf.rel) {
			inPkg++
		}
	}
	if inPkg == 0 {
		t.Fatalf("scanned 0 .go files in cmd/agent-busctl itself; this guard is vacuous")
	}
	return out, fset
}

// importNames returns the local names a file uses for the given import path,
// and reports a dot-import (which would make the package's identifiers
// invisible to a selector check).
func importNames(report func(string, ...interface{}), nf noPromptFile, importPath string) map[string]bool {
	names := map[string]bool{}
	for _, imp := range nf.f.Imports {
		p, err := strconv.Unquote(imp.Path.Value)
		if err != nil || p != importPath {
			continue
		}
		switch {
		case imp.Name == nil:
			names[filepath.Base(importPath)] = true
		case imp.Name.Name == ".":
			report("%s dot-imports %q, which hides its identifiers from TestBusctlNeverPrompts; import it by name", nf.path, importPath)
		case imp.Name.Name == "_":
		default:
			names[imp.Name.Name] = true
		}
	}
	return names
}

// TestBusctlNeverPrompts is TUI-3 property 2: agent-busctl, and the client
// package it shells over, never read from a terminal, never block on a
// terminal for a credential, and confine every terminal-dependent decision to
// a fixed, reviewed set of places.
//
// CLI-4 states the contract for an agent shelling out: --json, stable exit
// codes, NO interactive prompts, NO TTY-dependent credential input. The TUI is
// interactive by definition; the two are reconciled by SEPARATION (TUI-1: the
// TUI is its own binary, cmd/agent-bus-tui) plus this guard.
//
// # What CLI-4 already allows, and this guard keeps
//
// agent-busctl is not TTY-blind today, and the task text ("changes behaviour
// based on IsTerminal") is narrower than a literal reading. These existing,
// documented behaviours stay legal, each pinned to the file it lives in:
//
//   - `send` / `conversation send` read a message BODY from stdin, and print a
//     stderr notice first when stdin is a terminal. That is input the caller
//     chose to give, not a prompt, and it never happens to a pipe.
//   - `enrol --invite-file -` reads an invite from a pipe and REFUSES when stdin
//     is a terminal.
//   - `watch` emits NDJSON when stdout is not a terminal. That is output
//     format, not input; stdoutIsTTY is not policed here.
//
// # What it asserts, over every .go file under cmd/agent-busctl and client/
//
// All files, tests included:
//
//  1. Only the standard library and this module are imported
//     (thirdPartyImportAllowList is empty). A terminal library is named as
//     such in the message (terminalImportPrefixes / terminalImportWords).
//  2. No string literal names a terminal device or stdin by path (/dev/tty,
//     /dev/stdin, /proc/self/fd/0 and friends). Literals only; see the
//     blind spot stated at the end of this comment.
//  3. No termios/ioctl identifier from package syscall is referenced, nor
//     syscall.Read or syscall.Dup/Dup2/Dup3 (which read or duplicate the raw
//     stdin descriptor without naming it), nor syscall.Stdin.
//  4. os.Stdin, os.ModeCharDevice and io/fs.ModeCharDevice are referenced
//     ONLY in cmd/agent-busctl/main.go, and isTerminal is called only there.
//     os.NewFile and fmt.Scan/Scanf/Scanln are not used at all.
//
// Non-test files only (tests legitimately set these to drive both branches):
//
//  5. The injected reader (.stdin) and the terminal answer (.stdinIsTTY) are
//     referenced only in stdinReaderFiles, and env.stdin appears only as a
//     direct argument to a stdinConsumers call (so no accessor or wrapper
//     can hand it to another file). The one other .stdin allowed is
//     stdinBoolFields, matched by the operand's go/types type, not its name.
//  6. No branch of an `if` whose condition mentions stdinIsTTY references
//     stdin. Being a terminal may produce a notice or a refusal, never a read.
//  7. Each of os.Stdin, .stdin and .stdinIsTTY is seen at least once. If a
//     rename made any of them zero, this guard would pass on names that no
//     longer exist; it fails instead and must be updated with the rename.
//
// It is an AST walk, not a grep: a comment mentioning os.Stdin is not a use,
// and an aliased import of os or syscall is still seen. It sees SHAPE: a value
// copied into a differently named local before branching is outside check 6,
// which is why check 5 limits where the value can be reached at all. It cannot
// tell a notice followed by a read from a prompt followed by a read; that
// residue is confined to the stdinConsumers calls in stdinReaderFiles.
//
// Check 2 does not see a path assembled by concatenation or built at run
// time: "/dev/" + "tty" and "/dev/fd/" + strconv.Itoa(0) both pass, because
// it tests each string literal (*ast.BasicLit) on its own. Opening such a path
// goes through os.Open, os.OpenFile or syscall.Open, none of which this guard
// polices; review is what catches it.
func TestBusctlNeverPrompts(t *testing.T) {
	files, fset := walkNoPromptFiles(t)
	seen := scanNoPrompt(files, fset, t.Errorf)

	// 7. The names this guard polices still exist.
	if seen.osStdin == 0 {
		t.Errorf("cmd/agent-busctl/%s no longer references os.Stdin. If the process entry point moved, move processEntryFile with it; a guard pointing at a file that no longer does the thing passes forever.", processEntryFile)
	}
	if seen.stdin == 0 || seen.stdinTTY == 0 {
		t.Errorf("no non-test file references .stdin (%d) or .stdinIsTTY (%d). They were renamed or removed; update this guard to the new names rather than letting it pass on names nobody uses.", seen.stdin, seen.stdinTTY)
	}
}

// noPromptSeen counts the uses check 7 requires to be non-zero.
type noPromptSeen struct{ osStdin, stdin, stdinTTY int }

// scanNoPrompt runs checks 1-6 over files and sends every violation to report.
// It is separate from TestBusctlNeverPrompts so the mutation tests below can
// run the same checks over the real tree plus one planted file.
func scanNoPrompt(files []noPromptFile, fset *token.FileSet, report func(string, ...interface{})) noPromptSeen {
	var osStdinSeen, stdinSeen, stdinTTYSeen int
	info := typeCheckBusctl(files, fset)

	for _, nf := range files {
		inPkg := nf.rel == filepath.Base(nf.rel)
		isEntry := inPkg && nf.rel == processEntryFile

		// 1. Imports.
		for _, imp := range nf.f.Imports {
			p, err := strconv.Unquote(imp.Path.Value)
			if err != nil {
				report("%s: unparseable import %s: %v", nf.path, imp.Path.Value, err)
				continue
			}
			if why := terminalImport(p); why != "" {
				report("%s imports %s (%s). agent-busctl and client/ must never depend on a terminal; interactive UI belongs in cmd/agent-bus-tui (TUI-1, TUI-3, CLI-4).", nf.path, p, why)
				continue
			}
			if isThirdParty(p) && !thirdPartyImportAllowList[p] {
				report("%s imports %s. agent-busctl and client/ import only the standard library and this module (thirdPartyImportAllowList is empty); a third-party import here is a design change that needs a DECISIONS.md entry and review (TUI-3, invariant 8).", nf.path, p)
			}
		}

		osNames := importNames(report, nf, "os")
		sysNames := importNames(report, nf, "syscall")
		fsNames := importNames(report, nf, "io/fs")
		fmtNames := importNames(report, nf, "fmt")

		// env.stdin selectors that are a direct argument to a stdinConsumers
		// call. Collected first so check 5 can tell them from any other use.
		consumed := map[*ast.SelectorExpr]bool{}
		ast.Inspect(nf.f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			var fn string
			switch f := call.Fun.(type) {
			case *ast.Ident:
				fn = f.Name
			case *ast.SelectorExpr:
				fn = f.Sel.Name
			}
			if !stdinConsumers[fn] {
				return true
			}
			for _, a := range call.Args {
				if sel, ok := a.(*ast.SelectorExpr); ok && sel.Sel.Name == "stdin" {
					consumed[sel] = true
				}
			}
			return true
		})

		ast.Inspect(nf.f, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.BasicLit:
				// 2. Terminal device names.
				if x.Kind != token.STRING {
					return true
				}
				v, err := strconv.Unquote(x.Value)
				if err != nil {
					return true
				}
				for _, dev := range terminalDeviceStrings {
					if strings.Contains(v, dev) {
						report("%s: string literal %q names a terminal device or the process stdin by path. Opening it reads the terminal or stdin without the checks on os.Stdin (TUI-3, CLI-4).", nf.path, v)
					}
				}
			case *ast.CallExpr:
				// 4b. isTerminal is called only from main.go.
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "isTerminal" && !isEntry {
					report("%s calls isTerminal. Only %s may ask whether a descriptor is a terminal; everything else receives the answer through runWithTTY (TUI-3).", nf.path, processEntryFile)
				}
			case *ast.SelectorExpr:
				pkg, _ := x.X.(*ast.Ident)
				name := x.Sel.Name
				switch {
				case pkg != nil && sysNames[pkg.Name] && (termiosSyscallNames[name] || name == "Stdin"):
					// 3. termios / ioctl, and the raw stdin descriptor.
					report("%s references syscall.%s, a terminal-control, raw-syscall, raw-read/dup or stdin-descriptor identifier. agent-busctl and client/ never touch terminal modes or the process stdin directly (TUI-3).", nf.path, name)
				case pkg != nil && osNames[pkg.Name] && name == "NewFile":
					report("%s references os.NewFile. Wrapping a raw descriptor (0 is stdin) bypasses the os.Stdin check; agent-busctl and client/ do not use it (TUI-3).", nf.path)
				case pkg != nil && fmtNames[pkg.Name] && stdinReadingFuncs[name]:
					report("%s references fmt.%s, which reads the process stdin. Read the injected reader with a stdinConsumers call instead (TUI-3, CLI-4).", nf.path, name)
				case pkg != nil && fsNames[pkg.Name] && name == "ModeCharDevice":
					report("%s references fs.ModeCharDevice, a terminal test. Only cmd/agent-busctl/%s may test for a terminal (TUI-3).", nf.path, processEntryFile)
				case pkg != nil && osNames[pkg.Name] && (name == "Stdin" || name == "ModeCharDevice"):
					// 4a. Process stdin and the char-device test.
					if !isEntry {
						report("%s references os.%s. Only cmd/agent-busctl/%s may touch the process's stdin or test for a terminal; pass the injected reader instead (TUI-3).", nf.path, name, processEntryFile)
					}
					if name == "Stdin" && isEntry {
						osStdinSeen++
					}
				case name == "stdin" || name == "stdinIsTTY":
					if !inPkg || nf.isTest {
						return true
					}
					// 5. Confined to stdinReaderFiles.
					if !stdinReaderFiles[nf.rel] {
						report("%s references .%s. Only %v may read stdin or branch on stdin being a terminal (TUI-3, CLI-4). A new reader is a change to the never-prompt contract: take it to review.", nf.path, name, sortedKeys(stdinReaderFiles))
					}
					if name == "stdin" && !consumed[x] && !isStdinBoolField(info, nf.rel, x) {
						report("%s uses .stdin other than as a direct argument to %v. An accessor, alias or wrapper hands the injected reader to code this guard does not confine (TUI-3, CLI-4).", nf.path, sortedKeys(stdinConsumers))
					}
					if name == "stdin" {
						stdinSeen++
					} else {
						stdinTTYSeen++
					}
				}
			case *ast.IfStmt:
				// 6. A terminal never causes a read.
				if !inPkg || nf.isTest || !mentions(x.Cond, "stdinIsTTY") {
					return true
				}
				if mentions(x.Body, "stdin") || (x.Else != nil && mentions(x.Else, "stdin")) {
					report("%s: a branch taken on stdinIsTTY reads stdin. When stdin is a terminal agent-busctl may print a notice or refuse; it must never read (prompt) in that branch (TUI-3, CLI-4).", nf.path)
				}
			}
			return true
		})
	}
	return noPromptSeen{osStdin: osStdinSeen, stdin: stdinSeen, stdinTTY: stdinTTYSeen}
}

// typeCheckBusctl type-checks the non-test files of package main in
// cmd/agent-busctl, for isStdinBoolField. Every import is deliberately left
// unresolved (the importer always fails and errors are discarded): the only
// type the exemption needs, bodySource, is declared in this package, and
// loading the standard library and client/ from source would make the guard
// slow and dependent on the build environment. Fail-closed: an expression
// whose type cannot be resolved is not exempt.
func typeCheckBusctl(files []noPromptFile, fset *token.FileSet) *types.Info {
	var asts []*ast.File
	for _, nf := range files {
		if nf.rel == filepath.Base(nf.rel) && !nf.isTest {
			asts = append(asts, nf.f)
		}
	}
	info := &types.Info{Selections: map[*ast.SelectorExpr]*types.Selection{}}
	conf := types.Config{
		Importer: noImporter{},
		Error:    func(error) {}, // keep going past the unresolved imports
	}
	_, _ = conf.Check(busctlPkgPath, fset, asts, info)
	return info
}

// busctlPkgPath is the import path typeCheckBusctl gives this package.
const busctlPkgPath = "github.com/dodgymike/agent-bus/cmd/agent-busctl"

type noImporter struct{}

func (noImporter) Import(path string) (*types.Package, error) {
	return nil, fmt.Errorf("noprompt guard: import %q not loaded", path)
}

// isStdinBoolField reports whether sel, in file rel, selects the bool field
// stdin of the type stdinBoolFields names for that file, by the operand's
// resolved type and never by its identifier name (TUI-8).
func isStdinBoolField(info *types.Info, rel string, sel *ast.SelectorExpr) bool {
	want := stdinBoolFields[rel]
	if want == "" || info == nil {
		return false
	}
	s, ok := info.Selections[sel]
	if !ok || s.Kind() != types.FieldVal || len(s.Index()) != 1 {
		return false
	}
	recv := s.Recv()
	if p, ok := recv.(*types.Pointer); ok {
		recv = p.Elem()
	}
	named, ok := recv.(*types.Named)
	if !ok || named.Obj().Name() != want || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != busctlPkgPath {
		return false
	}
	b, ok := s.Obj().Type().(*types.Basic)
	return ok && b.Kind() == types.Bool
}

// terminalImport reports why an import path is a terminal library, or "".
func terminalImport(p string) string {
	for _, pre := range terminalImportPrefixes {
		if p == strings.TrimSuffix(pre, "/") || strings.HasPrefix(p, pre) {
			return "a terminal library"
		}
	}
	first := strings.SplitN(p, "/", 2)[0]
	if !strings.Contains(first, ".") {
		return "" // stdlib
	}
	if strings.HasPrefix(p, "github.com/dodgymike/agent-bus/") {
		return "" // this module; its own guards cover it
	}
	for _, elem := range strings.Split(p, "/")[1:] {
		e := strings.ToLower(elem)
		for _, w := range terminalImportWords {
			if strings.Contains(e, w) {
				return "path element " + strconv.Quote(elem) + " looks like a terminal library"
			}
		}
	}
	return ""
}

// isThirdParty reports whether an import path is neither the standard
// library nor this module.
func isThirdParty(p string) bool {
	first := strings.SplitN(p, "/", 2)[0]
	if !strings.Contains(first, ".") {
		return false
	}
	return p != "github.com/dodgymike/agent-bus" && !strings.HasPrefix(p, "github.com/dodgymike/agent-bus/")
}

// mentions reports whether n contains an identifier or selector named name.
func mentions(n ast.Node, name string) bool {
	found := false
	ast.Inspect(n, func(m ast.Node) bool {
		if found {
			return false
		}
		switch x := m.(type) {
		case *ast.Ident:
			if x.Name == name {
				found = true
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == name {
				found = true
			}
		}
		return !found
	})
	return found
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// noPromptPlanter walks the real tree once and asserts that, unmodified, it
// reports NOTHING, so every message a planted file produces is caused by it.
type noPromptPlanter struct {
	files []noPromptFile
	fset  *token.FileSet
}

func newNoPromptPlanter(t *testing.T) noPromptPlanter {
	t.Helper()
	files, fset := walkNoPromptFiles(t)
	var base []string
	scanNoPrompt(files, fset, func(f string, a ...interface{}) { base = append(base, fmt.Sprintf(f, a...)) })
	if len(base) != 0 {
		t.Fatalf("the unmodified tree already fails the no-prompt guard, so a planted violation proves nothing: %q", base)
	}
	return noPromptPlanter{files: files, fset: fset}
}

// scan runs scanNoPrompt over the real tree with one file planted: src is
// parsed as path (relative to this package, like the walk's paths) and
// replaces the walked file of that path if there is one, else is added. It
// returns every violation reported. Subtests using it must not be parallel:
// they share the FileSet.
func (p noPromptPlanter) scan(t *testing.T, path, src string) []string {
	t.Helper()
	files, fset := p.files, p.fset
	f, err := parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parsing planted %s: %v", path, err)
	}
	planted := noPromptFile{path: path, rel: filepath.Clean(path), isTest: strings.HasSuffix(path, "_test.go"), f: f}
	var out []noPromptFile
	replaced := false
	for _, nf := range files {
		if nf.rel == planted.rel {
			out = append(out, planted)
			replaced = true
			continue
		}
		out = append(out, nf)
	}
	if !replaced {
		out = append(out, planted)
	}
	var msgs []string
	scanNoPrompt(out, fset, func(f string, a ...interface{}) { msgs = append(msgs, fmt.Sprintf(f, a...)) })
	return msgs
}

func anyHasPrefix(msgs []string, prefix string) bool {
	for _, m := range msgs {
		if strings.HasPrefix(m, prefix) {
			return true
		}
	}
	return false
}

// TestBusctlNeverPromptsBansRawSyscallReads is TUI-7: check 3 must reject
// syscall.Read and syscall.Dup/Dup2/Dup3, which read or duplicate the raw
// stdin descriptor without naming syscall.Stdin. No file in the tree uses them,
// so the ban is proved by planting each one and asserting the guard names it.
// Before TUI-7 every "banned" case below reported nothing.
func TestBusctlNeverPromptsBansRawSyscallReads(t *testing.T) {
	cases := []struct {
		name, path, src, ident string
		banned                 bool
	}{
		{"Read", "zz_probe.go", `package main
import "syscall"
func zzProbe() { buf := make([]byte, 1); _, _ = syscall.Read(0, buf) }`, "Read", true},
		{"Dup", "zz_probe.go", `package main
import "syscall"
func zzProbe() { _, _ = syscall.Dup(0) }`, "Dup", true},
		{"Dup2", "zz_probe.go", `package main
import "syscall"
func zzProbe() { _ = syscall.Dup2(0, 9) }`, "Dup2", true},
		{"Dup3", "zz_probe.go", `package main
import "syscall"
func zzProbe() { _ = syscall.Dup3(0, 9, 0) }`, "Dup3", true},
		{"aliased_import", "zz_probe.go", `package main
import sc "syscall"
func zzProbe() { buf := make([]byte, 1); _, _ = sc.Read(0, buf) }`, "Read", true},
		{"in_test_file", "zz_probe_test.go", `package main
import "syscall"
func zzProbe() { buf := make([]byte, 1); _, _ = syscall.Read(0, buf) }`, "Read", true},
		{"in_client", filepath.Join("..", "..", "client", "zz_probe.go"), `package client
import "syscall"
func zzProbe() { buf := make([]byte, 1); _, _ = syscall.Read(0, buf) }`, "Read", true},
		// Control: the ban is by name, not on package syscall as a whole.
		// client/invite.go uses syscall.O_NONBLOCK and must stay legal.
		{"O_NONBLOCK_allowed", "zz_probe.go", `package main
import "syscall"
var zzProbe = syscall.O_NONBLOCK`, "O_NONBLOCK", false},
	}
	planter := newNoPromptPlanter(t)
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			msgs := planter.scan(t, tc.path, tc.src)
			want := fmt.Sprintf("%s references syscall.%s,", tc.path, tc.ident)
			if tc.banned && !anyHasPrefix(msgs, want) {
				t.Fatalf("planted syscall.%s in %s was not reported by check 3; want a message starting %q, got %q", tc.ident, tc.path, want, msgs)
			}
			if !tc.banned && len(msgs) != 0 {
				t.Fatalf("planted syscall.%s in %s should be legal, got %q", tc.ident, tc.path, msgs)
			}
		})
	}
}

// TestBusctlNeverPromptsStdinBoolFieldByType is TUI-8: the send.go exemption
// for bodySource's --stdin bool field must be decided by the operand's TYPE.
// Before TUI-8 it was keyed on the names "src" and "b", and every "rejected"
// case below that uses one of those names passed the guard.
func TestBusctlNeverPromptsStdinBoolFieldByType(t *testing.T) {
	sendSrc, err := os.ReadFile("send.go")
	if err != nil {
		t.Fatalf("reading send.go: %v", err)
	}
	cases := []struct {
		name, path, extra string
		exempt            bool
	}{
		// The injected reader smuggled through the exempted names.
		{"alias_named_b", "send.go", `func zzProbe(env *cliEnv) bool { b := env; return b.stdin != nil }`, false},
		{"alias_named_src", "send.go", `func zzProbe(env *cliEnv) bool { src := env; return src.stdin != nil }`, false},
		{"param_named_b_of_type_cliEnv", "send.go", `func zzProbe(b *cliEnv) bool { return b.stdin != nil }`, false},
		{"b_shadowed_inside_bodySource_method", "send.go", `func (b *bodySource) zzProbe(env *cliEnv) bool { if b != nil { b := env; return b.stdin != nil }; return false }`, false},
		// The exemption is scoped to send.go; bodySource elsewhere is not exempt.
		{"bodySource_outside_send_go", "zz_probe.go", `func zzProbe(b *bodySource) bool { return b.stdin }`, false},
		// Legal: the bool field, under any name, by pointer or by value.
		{"bodySource_receiver_other_name", "send.go", `func (x *bodySource) zzProbe() bool { return x.stdin }`, true},
		{"bodySource_value_var", "send.go", `func zzProbe() bool { var src bodySource; return src.stdin }`, true},
		{"bodySource_composite_literal", "send.go", `func zzProbe() bool { b := &bodySource{}; return b.stdin }`, true},
	}
	planter := newNoPromptPlanter(t)
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			src := "package main\n\n" + tc.extra + "\n"
			if tc.path == "send.go" {
				src = string(sendSrc) + "\n" + tc.extra + "\n"
			}
			msgs := planter.scan(t, tc.path, src)
			want := tc.path + " uses .stdin other than as a direct argument"
			if !tc.exempt && !anyHasPrefix(msgs, want) {
				t.Fatalf("planted %q in %s was not reported by check 5; want a message starting %q, got %q", tc.extra, tc.path, want, msgs)
			}
			if tc.exempt && len(msgs) != 0 {
				t.Fatalf("planted %q in %s selects bodySource's bool field and should be exempt, got %q", tc.extra, tc.path, msgs)
			}
		})
	}
}
