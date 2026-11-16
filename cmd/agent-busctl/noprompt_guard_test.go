package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path"
	"path/filepath"
	"regexp"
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
//   - inbox.go:        `inbox --hook-context Stop` reads the Stop hook's JSON
//     event from stdin (PLUGIN-72, user decision 2026-11-16, "Build it,
//     metadata only"), and `--hook-context UserPromptSubmit` reads its
//     event for permission_mode (PLUGIN-74, user decision 2026-11-16,
//     "Auto-detect, metadata only"). Only through readHookInput, declared in
//     inbox.go, which must cap the read, refuse a terminal stdin, and run
//     only for --hook-context Stop or UserPromptSubmit. The guard enforces
//     only where the reader may go (and, by check 6, that no stdinIsTTY
//     branch reads). All three of the cap, the terminal refusal before the
//     read, and the event rule are review obligations on that function and
//     its caller (tests: inbox_stop_test.go, inbox_permission_test.go).
//
// Adding a file here is a design change to the never-prompt contract, not a
// constant to append to. Bring it to the reviewer and security gates.
var stdinReaderFiles = map[string]bool{
	"root.go":         true,
	"send.go":         true,
	"conversation.go": true,
	"enrol.go":        true,
	"inbox.go":        true,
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

// terminalDeviceStrings name a terminal device, or one of the process's stdio
// streams (fd 0, 1 or 2), by path. Opening /dev/tty reads the controlling
// terminal even when stdin is a pipe; opening /dev/stdin and its aliases reads
// the process stdin without naming os.Stdin. Both bypass the checks below. On an interactive terminal
// fd 1 and fd 2 are the terminal opened read-write, so /dev/stdout,
// /dev/stderr and every /dev/fd/N or /proc/.../fd/N path reach it too (TUI-14
// security review): the fd entries are prefixes, and "/fd/" covers
// /proc/<pid>/fd/N. /dev/char/MAJOR:MINOR links to a character device by
// number (/dev/char/5:0 is /dev/tty). Matched against the literal and against
// each path.Clean'd piece of it, so "/dev//tty" and "/dev/./tty" are seen.
// "/fd/" also matches an unrelated literal such as a URL path ".../fd/x"; that
// fails loudly and is accepted.
var terminalDeviceStrings = []string{
	"/dev/tty", "/dev/pts", "/dev/console", "CONIN$", "CONOUT$",
	"/dev/stdin", "/dev/stdout", "/dev/stderr", "/dev/char/",
	"/dev/fd/", "/proc/self/fd/", "/proc/thread-self/", "/fd/",
}

// terminalDeviceIn returns the terminalDeviceStrings entry literal v names,
// or "". v is tested as written and as each separator-bearing piece after
// path.Clean (check 2).
func terminalDeviceIn(v string) string {
	cands := []string{v}
	for _, p := range literalPieceSep.Split(v, -1) {
		if strings.Contains(p, "/") {
			cands = append(cands, path.Clean(p))
		}
	}
	for _, c := range cands {
		for _, dev := range terminalDeviceStrings {
			if strings.Contains(c, dev) {
				return dev
			}
		}
	}
	return ""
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
// passed to, PER FILE (PLUGIN-72: before it this was one set shared by every
// stdinReaderFiles entry). Each reads a message body, an invite or a hook
// event from a pipe, with a size limit, and never from a terminal branch.
// Anything else that touches env.stdin — an accessor that returns it, a
// bufio.Reader wrapped around it, a consumer listed for a different file —
// is a new reader and fails the guard. root.go has no consumer: it only
// copies the injected values into cliEnv, which is not a .stdin selector.
var stdinConsumers = map[string]map[string]bool{
	"send.go":         {"readBodyStream": true},
	"conversation.go": {"readBodyStream": true},
	"enrol.go":        {"ParseInvite": true},
	"inbox.go":        {"readHookInput": true},
}

// stdinLocalConsumers are consumers that must be a plain call to a
// package-level function DECLARED IN THE SAME FILE as the call, resolved by
// go/types: not a method or selector call (x.readHookInput), not a local
// variable or closure of that name, not a function in another file. The
// reviewer of the calling file then reads the consumer's body in the same
// file. Fail-closed: a call go/types did not resolve is not a consumer.
var stdinLocalConsumers = map[string]bool{"readHookInput": true}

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
// syscall.Stdin (TUI-7). TUI-12 adds the rest of the same shape: Pread,
// Splice, Tee and Sendfile read from a descriptor (fd 0 is stdin); Open,
// Openat and Creat open a path by raw syscall, including a device path built
// at run time; Exec, ForkExec and StartProcess start a process with whatever
// descriptors the caller lists, fd 0 included, outside os/exec's nil-Stdin
// default (check 9). The ban is by name: whether the descriptor is 0 is a
// run-time value. client/invite.go's syscall.O_NONBLOCK, gitadapter's
// SysProcAttr{Setpgid} and syscall.Kill are not among them.
var termiosSyscallNames = map[string]bool{
	"TCGETS": true, "TCSETS": true, "TCSETSW": true, "TCSETSF": true,
	"TIOCGETA": true, "TIOCSETA": true, "TIOCGWINSZ": true, "TIOCSCTTY": true,
	"SYS_IOCTL": true, "Termios": true,
	"Syscall": true, "Syscall6": true, "RawSyscall": true, "RawSyscall6": true,
	"Read": true, "Dup": true, "Dup2": true, "Dup3": true,
	"Pread": true, "Splice": true, "Tee": true, "Sendfile": true,
	"Open": true, "Openat": true, "Creat": true,
	"Exec": true, "ForkExec": true, "StartProcess": true,
	"AllThreadsSyscall": true, "AllThreadsSyscall6": true,
}

// unsafeImports reach memory by layout rather than by name: unsafe.Pointer on
// a *cliEnv reads the injected reader with no .stdin selector for check 5 to
// see, and cgo ("C") can call read(0) or open a terminal in C. Neither has a
// use in agent-busctl or client/ (TUI-13).
var unsafeImports = map[string]bool{"unsafe": true, "C": true}

// reflectFieldAccess are reflect.Value methods (and reflect.NewAt) that select
// a struct field by index or by name, or turn a Value into a raw address.
// Without package unsafe, reflect cannot return an unexported field's value
// (Interface panics), so the unsafe ban is what closes the bypass; this list
// is the second layer. Banned by selector name in every file, because a file
// that does not import reflect can still call a method on a reflect.Value
// another file returned. "Field" is the exception: it is banned only as a
// CALL, since client/invite.go reads json.UnmarshalTypeError.Field, a plain
// struct field (TUI-13).
var reflectFieldAccess = map[string]bool{
	"FieldByName": true, "FieldByNameFunc": true, "FieldByIndex": true, "FieldByIndexErr": true,
	"UnsafeAddr": true, "UnsafePointer": true, "NewAt": true,
}

// childTerminalFields hand a child process the controlling terminal
// (syscall.SysProcAttr Setctty, Foreground, Ctty) or extra open descriptors
// (exec.Cmd.ExtraFiles). Banned by selector or composite-literal key name;
// gitadapter's SysProcAttr{Setpgid: true} is not among them (TUI-14).
var childTerminalFields = map[string]bool{"Setctty": true, "Foreground": true, "Ctty": true, "ExtraFiles": true}

// childStdinReaders are the only calls a .Stdin field may be set from, besides
// nil: in-memory readers, which cannot be a terminal. Keyed by import path.
// With Stdin nil, os/exec connects the child to the null device
// ("If Stdin is nil, the process reads from the null device (os.DevNull)",
// os/exec.Cmd), so leaving it unset is safe and is not reported (TUI-14).
var childStdinReaders = map[string]map[string]bool{
	"bytes":   {"NewReader": true, "NewBuffer": true, "NewBufferString": true},
	"strings": {"NewReader": true},
}

// terminalPathElements are path elements that only a terminal or process
// stdio path needs, matched case-insensitively against the WHOLE literal after trimming
// separators: filepath.Join("/", "dev", "tty") (TUI-14). Only the whole
// literal, so prose such as "stdout is a TTY" is not a match.
var terminalPathElements = map[string]bool{
	"dev": true, "proc": true, "tty": true, "pts": true, "fd": true, "console": true,
	"conin": true, "conout": true, "conin$": true, "conout$": true,
}

// literalPieceSep splits a string literal into the pieces check 2b examines:
// at printf verbs, whitespace and the punctuation that separates a path from
// the text around it ("GIT_CONFIG_GLOBAL=/dev/null", "cat >/dev/null").
var literalPieceSep = regexp.MustCompile(`%[-+# 0-9.*\[\]]*[a-zA-Z%]|[\s=:,;'"<>()|&]+`)

// terminalPathFragment reports the piece of literal v that is a fragment of a
// terminal device or process stdio path (check 2b), or "". Process stdio means
// fd 0, 1 and 2, and every terminalDeviceStrings entry counts, /dev/char
// included (TUI-14, TUI-24 F7). It is a fragment when the
// whole literal is a terminalPathElements word, or when one of its pieces is
// at least 3 bytes, contains a path separator, and is a substring of a
// terminalDeviceStrings entry ("/dev/", "ev/tty", "/proc/self/fd/").
// "/dev/null" and "/proc/self/cmdline" are not substrings of any entry and
// pass. Each piece is tested as written and after path.Clean ("/dev//").
func terminalPathFragment(v string) string {
	if terminalPathElements[strings.Trim(strings.ToLower(v), `/\`)] {
		return v
	}
	for _, piece := range literalPieceSep.Split(v, -1) {
		lp := strings.ToLower(piece)
		for _, c := range []string{lp, path.Clean(lp)} {
			if len(c) < 3 || !strings.ContainsAny(c, `/\`) {
				continue
			}
			for _, dev := range terminalDeviceStrings {
				if strings.Contains(strings.ToLower(dev), c) {
					return piece
				}
			}
		}
	}
	return ""
}

// processStreamNames are the selector names of the process's own stdio
// (os.Stdin/Stdout/Stderr, value true) and of the injected copies
// (env.stdin/stdout/stderr, value false). A child's .Stdout or .Stderr set
// directly to one of them gets the terminal on fd 1 or 2 when the CLI runs
// on one (check 9). The lower-case names count only in non-test files: a
// test's own harness buffers are commonly named stdout/stderr
// (artifact_test.go, ART-15), and a test never holds the injected streams of
// a real terminal.
var processStreamNames = map[string]bool{
	"Stdin": true, "Stdout": true, "Stderr": true,
	"stdin": false, "stdout": false, "stderr": false,
}

// isProcessStream reports whether e is a selector naming a process stream.
func isProcessStream(e ast.Expr, isTest bool) bool {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			break
		}
		e = p.X
	}
	sel, ok := e.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	osName, known := processStreamNames[sel.Sel.Name]
	return known && (osName || !isTest)
}

// allowedChildStdin reports whether e is a value a .Stdin field may be set
// to: nil, or a childStdinReaders call through a named import (TUI-14).
func allowedChildStdin(e ast.Expr, readerNames map[string]map[string]bool) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "nil"
	case *ast.CallExpr:
		sel, ok := x.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		pkg, ok := sel.X.(*ast.Ident)
		return ok && readerNames[pkg.Name][sel.Sel.Name]
	}
	return false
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
//     such in the message (terminalImportPrefixes / terminalImportWords); the
//     word check applies to this module's own import paths too.
//     1b. A NON-TEST file imports this module only from client/..., the one
//     importable tree this guard scans (moduleImportOutsideRoots). Any other
//     module package (internal/x) is never checked for prompts, so importing
//     it is a design change for review (TUI-24 F2). Test files may import
//     internal/ packages; agent-busctl's tests use internal/buscert and
//     internal/signing to stand up a server, and a test binary is not shipped.
//  2. No string literal names a terminal device or a process stdio stream by
//     path (/dev/tty, /dev/stdin, /dev/stderr, /dev/fd/N, /proc/self/fd/N and
//     friends), as written or after path.Clean ("/dev//tty").
//     2b. No string literal is a FRAGMENT of such a path (terminalPathFragment):
//     a whole literal "dev", "tty", "proc", "pts", "fd", "console", "CONIN"
//     or "CONOUT", or a piece of 3+ bytes containing a separator that is a
//     substring of a check-2 path ("/dev/", "ev/tty", "/dev/fd/%d"). This is
//     what makes a path assembled with +, filepath.Join or Sprintf visible
//     (TUI-14). "/dev/null" and "/proc/self/cmdline" stay legal.
//  3. No termios/ioctl identifier from package syscall is referenced, nor
//     syscall.Read, Pread, Splice, Tee, Sendfile or Dup/Dup2/Dup3 (which read
//     or duplicate a raw descriptor, 0 being stdin, without naming it), nor
//     syscall.Open, Openat or Creat, nor syscall.Exec, ForkExec or
//     StartProcess or os.StartProcess, nor AllThreadsSyscall/6, nor
//     syscall.Stdin (TUI-7, TUI-12).
//  4. os.Stdin, os.Stdout, os.Stderr, os.ModeCharDevice and
//     io/fs.ModeCharDevice are referenced ONLY in cmd/agent-busctl/main.go
//     (on a terminal fd 1 and fd 2 are the terminal opened read-write, so
//     os.Stderr.Read reads it), and isTerminal is called only there.
//     os.NewFile and fmt.Scan/Scanf/Scanln are not used at all.
//  8. Neither unsafe nor cgo ("C") is imported, under any name, and no
//     reflect field access (.FieldByName, .FieldByIndex, .FieldByNameFunc,
//     .FieldByIndexErr, .Field(...) as a call, .UnsafeAddr, .UnsafePointer,
//     .NewAt) is used. These reach cliEnv's injected reader by layout or by
//     string, with no .stdin selector for check 5 to see (TUI-13).
//  9. A child process is not HANDED the terminal. Every .Stdin selector
//     other than os.Stdin must be the direct target of `= nil` or `=` a
//     bytes.NewReader/NewBuffer/NewBufferString or strings.NewReader call
//     (in a _test.go file, any value but a process stream), and the same
//     holds for a Stdin: composite-literal key. A child's .Stdout or .Stderr
//     (by `=`, tuple `=` or composite-literal key) is never given a value that
//     can be os.Stdout/Stderr/Stdin or a .stdout/.stderr/.stdin field. In a
//     non-test file this is decided by stdioFlow, a go/types provenance
//     analysis of the file's package: it follows the stream through aliases,
//     var declarations, conversions, type assertions, *(&x), pointers, slice
//     and map elements, range variables, struct fields, closures, and the
//     parameters and results (multi-value included) of the package's own
//     functions and methods (TUI-24 F6). A process stream stored through a
//     pointer (*p = env.stderr) is reported, because where p points is not
//     tracked. A type switch whose operand go/types could not type (an
//     imported type such as io.Writer, whose switch body the checker skips)
//     is reported as a statement, and so is a .Stdout/.Stderr value rooted at
//     an identifier go/types gave no object. A test file keeps the direct
//     os.Std* check. .Setctty,
//     .Foreground, .Ctty and .ExtraFiles are not used (TUI-14). Leaving
//     exec.Cmd.Stdin unset is legal: os/exec documents that a nil Stdin reads
//     the null device, so it is not an inherited terminal.
//
// Non-test files only (tests legitimately set these to drive both branches):
//
//  5. The injected reader (.stdin) and the terminal answer (.stdinIsTTY) are
//     referenced only in stdinReaderFiles, and env.stdin appears only as a
//     direct argument to a call that stdinConsumers lists FOR THAT FILE (so
//     no accessor or wrapper can hand it to another file). A
//     stdinLocalConsumers call (readHookInput, inbox.go only) must also be a
//     plain call to a package-level function declared in the calling file,
//     decided by go/types (PLUGIN-72). The one other .stdin allowed is
//     stdinBoolFields, matched by the operand's go/types type, not its name.
//  6. No branch of an `if` whose condition mentions stdinIsTTY references
//     stdin. Being a terminal may produce a notice or a refusal, never a read.
//  7. Each of os.Stdin, .stdin and .stdinIsTTY is seen at least once. If a
//     rename made any of them zero, this guard would pass on names that no
//     longer exist; it fails instead and must be updated with the rename.
//     Likewise check 9's stdioFlow must find at least one variable in
//     cmd/agent-busctl that can hold a process stream (runWithTTY's
//     parameters, which main.go passes os.Stdout to); zero means the type
//     check resolved nothing.
//
// It is an AST walk, not a grep: a comment mentioning os.Stdin is not a use,
// and an aliased import of os or syscall is still seen. It sees SHAPE: a value
// copied into a differently named local before branching is outside check 6,
// which is why check 5 limits where the value can be reached at all. It cannot
// tell a notice followed by a read from a prompt followed by a read; that
// residue is confined to the stdinConsumers calls in stdinReaderFiles.
//
// # What it does not see (blind spots, current as of TUI-24)
//
// Checks 2 and 2b see string LITERALS. A device path whose every literal piece
// is under 3 bytes or has no separator ("/" + "d" + "ev" + "/" + "t" + "ty"),
// is built from byte or rune values (string([]byte{47, 100, ...})), is cut
// out of a longer literal (strings.TrimSuffix("/dev/null", "null") + "t" +
// "ty"), or comes from run-time data (an environment variable, a flag, a
// file) passes. /dev/input/event* (raw keyboard input) is not on the device
// list and is not reported: reading it needs root or membership of the input
// group, so it is listed here rather than banned (TUI-24 F5). Neither are
// syscall.Recvfrom on fd 0 nor syscall.Mknod (creating a device node) banned.
// os.Open, os.OpenFile and os.ReadFile themselves are NOT policed: the non-test calls in client/
// and send.go open run-time paths for legitimate reasons, and a path the
// CALLER supplies (--body-file /dev/tty) is the caller's input, not a prompt.
// syscall.Open is banned by name (check 3). Deliberately obfuscated code is
// left to review; these checks catch the direct and the straightforward
// shapes. Examples that pass: a local variable named nil or bytes shadowing
// the predeclared nil or the bytes import (check 9 matches names), and main.go
// itself, which may reference os.Stdin/Stdout/Stderr in any way except as the
// direct value of a child's Stdin, Stdout or Stderr (check 4 exempts it as
// the reviewed process entry point; check 9 still applies there).
//
// Check 9's stdioFlow analyses one package at a time and does not follow a
// stream through a call into another package (a client/... function that
// sets a child's Stdout from its parameter, called with env.stdout), through
// a function value, a method value or an interface method, through a
// channel, out of a function literal's return value, or through
// reflect.Value.Set (reflect.ValueOf(&cmd.Stdout).Elem().Set(...); check 8
// bans reflect's field access but not Set). An imported call is treated as a
// stream when it yields one value and any argument is a stream
// (io.Writer(x), bufio.NewWriter(x), tabwriter.NewWriter(x, ...)), because
// without loading the import a conversion cannot be told from a call; an
// imported call that yields several values (w, err := f(env.stdout)) is not
// followed. Imports are not loaded, so a value of an imported type cannot be
// fully typed: a generic type instantiated with an imported type argument
// (box[io.Writer]{v: env.stdout}) is not followed (with a type of this package
// it is). go/types skips the whole body of a type switch whose operand has an
// imported type, so such a switch is reported as a statement in a non-test
// file, whatever its body does; a .Stdout/.Stderr value rooted at an
// identifier with no type object is also reported.
// A test file is not type-checked, so there only a direct os.Stdout/Stderr/
// Stdin value is seen; check 4 reports os.Std* in any test file anyway. It
// controls what a child is handed, not what it does. A child started
// with a nil Stdin still has the controlling terminal and can open /dev/tty
// itself (git's credential prompt does). client/artifact/gitadapter sets
// GIT_TERMINAL_PROMPT=0 and Setpgid, so git runs in a background process
// group and a terminal read stops it (SIGTTIN) rather than reading input; a
// static check cannot see what an arbitrary child program does.
//
// Check 8's names and check 9's .Stdin, .Stdout, .Stderr and SysProcAttr
// field names are matched by selector name, not by go/types (imports are not
// loaded, so exec.Cmd is not resolved): a field with one
// of those names on an unrelated type is reported too, which fails loudly.
// A method value of reflect's Field (f := v.Field; f(0)) is not seen, because
// without types it cannot be told from a struct field named Field; it still
// cannot read an unexported field without package unsafe, which check 8 bans.
// Non-.go files (assembly .s, .syso) are not walked.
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
	// main.go hands os.Stdin/Stdout/Stderr to runWithTTY, so its parameters
	// and cliEnv's fields must come out tainted. Zero means the type check
	// resolved nothing and check 9's type-based half is vacuous (TUI-24 F6).
	if seen.streamVars == 0 {
		t.Errorf("check 9's stdioFlow found no variable in cmd/agent-busctl that can hold a process stream. main.go passes os.Stdout to runWithTTY, so at least its parameters should be; the type-based analysis is not running and check 9 is name-based only.")
	}
}

// noPromptSeen counts the uses check 7 requires to be non-zero.
// streamVars is the number of variables, parameters and fields in
// cmd/agent-busctl that check 9's stdioFlow found can hold a process stream;
// zero means the type-based analysis resolved nothing and check 9 has fallen
// back to names alone.
type noPromptSeen struct{ osStdin, stdin, stdinTTY, streamVars int }

// scanNoPrompt runs checks 1-6, 2b, 8 and 9 over files and sends every
// violation to report.
// It is separate from TestBusctlNeverPrompts so the mutation tests below can
// run the same checks over the real tree plus one planted file.
func scanNoPrompt(files []noPromptFile, fset *token.FileSet, report func(string, ...interface{})) noPromptSeen {
	seen, _ := scanNoPromptWith(files, fset, report, nil)
	return seen
}

// scanNoPromptWith is scanNoPrompt reusing base's type-checked packages where
// their files are unchanged (see typeCheckPackages). It returns the packages
// it used, for the next call.
func scanNoPromptWith(files []noPromptFile, fset *token.FileSet, report func(string, ...interface{}), base map[string]*typedPkg) (noPromptSeen, map[string]*typedPkg) {
	var osStdinSeen, stdinSeen, stdinTTYSeen int
	typed := typeCheckPackages(files, fset, base)
	var info *types.Info
	if tp := typed["."]; tp != nil {
		info = tp.info
	}
	// 9. Provenance of the process's stdio, per package (TUI-24 F6).
	flows := map[string]*stdioFlow{}
	for d, tp := range typed {
		flows[d] = tp.flow
	}
	var streamVars int
	if fl := flows["."]; fl != nil {
		streamVars = len(fl.vars)
	}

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
			if unsafeImports[p] {
				// 8. unsafe and cgo, under any import name including _.
				report("%s imports %q. Package unsafe and cgo reach the injected reader, or fd 0, by memory layout or C with no name for this guard to see; agent-busctl and client/ do not use them (TUI-13).", nf.path, p)
				continue
			}
			if why := terminalImport(p); why != "" {
				report("%s imports %s (%s). agent-busctl and client/ must never depend on a terminal; interactive UI belongs in cmd/agent-bus-tui (TUI-1, TUI-3, CLI-4).", nf.path, p, why)
				continue
			}
			if isThirdParty(p) && !thirdPartyImportAllowList[p] {
				report("%s imports %s. agent-busctl and client/ import only the standard library and this module (thirdPartyImportAllowList is empty); a third-party import here is a design change that needs a DECISIONS.md entry and review (TUI-3, invariant 8).", nf.path, p)
			}
			// 1b. A non-test file imports this module only from client/...,
			// the tree this guard scans. Test files are exempt: a test
			// binary is not shipped, and agent-busctl's tests use
			// internal/buscert and internal/signing to stand up a server.
			if !nf.isTest && moduleImportOutsideRoots(p) {
				report("%s imports %s, a package of this module outside client/. This guard scans only cmd/agent-busctl and client/, so that package is never checked for prompts or terminal reads; importing it from a non-test file is a design change that needs review (TUI-24, invariant 7).", nf.path, p)
			}
		}

		osNames := importNames(report, nf, "os")
		sysNames := importNames(report, nf, "syscall")
		fsNames := importNames(report, nf, "io/fs")
		fmtNames := importNames(report, nf, "fmt")
		// Local names of bytes/strings for check 9's allowed readers. A
		// dot-import is not reported here; it leaves NewReader unqualified,
		// which check 9 then rejects (fail-closed).
		readerNames := map[string]map[string]bool{}
		for p, funcs := range childStdinReaders {
			for n := range importNames(func(string, ...interface{}) {}, nf, p) {
				readerNames[n] = funcs
			}
		}

		// 9. A value a child's Stdin may be set to: nil or an in-memory
		// reader; in a test file, anything but a process stream (a test may
		// feed a child through a pipe; it is not the shipped binary).
		stdinValueOK := func(e ast.Expr) bool {
			return allowedChildStdin(e, readerNames) || (nf.isTest && !isProcessStream(e, true))
		}
		// 9. Whether the i-th of n values produced by rhs can be a process
		// stream. In a non-test file this is the package's stdioFlow, which
		// follows aliases, conversions, type assertions, pointers, calls and
		// fields (TUI-24 F6) on top of the name-based isProcessStream. A test
		// file is not type-checked and keeps the direct os.Std* check; its
		// lower-case harness buffers are not streams (see processStreamNames).
		var flow *stdioFlow
		if !nf.isTest {
			flow = flows[filepath.Dir(nf.rel)]
		}
		streamAt := func(rhs []ast.Expr, i, n int) bool {
			if nf.isTest {
				return len(rhs) == n && isProcessStream(rhs[i], true)
			}
			if len(rhs) == n && isProcessStream(rhs[i], false) {
				return true
			}
			return flow != nil && flow.assignedStream(rhs, i, n)
		}
		// 9. Fail-closed for what go/types did not check. Imports are not
		// loaded, so a statement whose operand has an imported type (switch
		// w := x.(type) with x an io.Writer) can be skipped by the checker,
		// and the identifiers inside it get no object. stdioFlow cannot say
		// what such a value holds, so a child's .Stdout/.Stderr set from one
		// is reported (TUI-24 round 2).
		unresolvedAt := func(rhs []ast.Expr, i, n int) bool {
			if nf.isTest || flow == nil || len(rhs) != n {
				return false
			}
			return flow.unresolvedRoot(rhs[i])
		}
		unresolvedMsg := "%s sets a child process's .%s from a value whose type this guard could not resolve (a statement go/types skipped, such as a type switch on a value of an imported type). It cannot rule out the process's own stdio; give the child a buffer or a pipe assigned directly (TUI-24)."
		// 9. .Stdin selectors that are the direct target of an `=` whose
		// paired value is stdinValueOK. Every other .Stdin selector (other
		// than os.Stdin, which check 4 owns) is reported below: a different
		// value, a read, &x.Stdin, or a tuple assignment. A child's
		// .Stdout/.Stderr assigned a value that can be a process stream, and
		// a process stream stored through a pointer, are reported here.
		okStdin := map[*ast.SelectorExpr]bool{}
		ast.Inspect(nf.f, func(n ast.Node) bool {
			as, ok := n.(*ast.AssignStmt)
			if !ok || as.Tok != token.ASSIGN {
				return true
			}
			for i, l := range as.Lhs {
				switch lhs := unparen(l).(type) {
				case *ast.SelectorExpr:
					switch lhs.Sel.Name {
					case "Stdin":
						if len(as.Lhs) == len(as.Rhs) && stdinValueOK(as.Rhs[i]) {
							okStdin[lhs] = true
						}
					case "Stdout", "Stderr":
						if streamAt(as.Rhs, i, len(as.Lhs)) {
							report("%s sets a child process's .%s to the process's own stdio. On a terminal fd 1 and fd 2 are the terminal opened read-write, so the child can read input from them; give it a buffer or a pipe (TUI-14).", nf.path, lhs.Sel.Name)
						} else if unresolvedAt(as.Rhs, i, len(as.Lhs)) {
							report(unresolvedMsg, nf.path, lhs.Sel.Name)
						}
					}
				case *ast.StarExpr:
					// p := &cmd.Stderr; *p = env.stderr. Where p points is
					// not tracked, so a stream stored through any pointer
					// is reported (TUI-24 F6).
					if !nf.isTest && streamAt(as.Rhs, i, len(as.Lhs)) {
						report("%s stores the process's own stdio through a pointer. This guard cannot see what the pointer addresses, which may be a child process's .Stdout or .Stderr; assign the field directly from a buffer or a pipe (TUI-24).", nf.path)
					}
				}
			}
			return true
		})

		// env.stdin selectors that are a direct argument to a stdinConsumers
		// call. Collected first so check 5 can tell them from any other use.
		consumed := map[*ast.SelectorExpr]bool{}
		var fileConsumers map[string]bool
		if inPkg && !nf.isTest {
			fileConsumers = stdinConsumers[nf.rel]
		}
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
			if !fileConsumers[fn] {
				return true
			}
			if stdinLocalConsumers[fn] && !declaredInCallingFile(info, fset, call) {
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
				named := terminalDeviceIn(v) != ""
				if named {
					report("%s: string literal %q names a terminal device or a process stdio stream by path. Opening it reads the terminal or stdio without the checks on os.Stdin, os.Stdout and os.Stderr (TUI-3, CLI-4, TUI-14).", nf.path, v)
				}
				// 2b. A piece of such a path, to be assembled at run time.
				if frag := terminalPathFragment(v); frag != "" && !named {
					report("%s: string literal %q is a fragment of a terminal device or process stdio path (piece %q). Concatenation, filepath.Join or Sprintf would assemble the path check 2 bans as a whole literal (TUI-14).", nf.path, v, frag)
				}
			case *ast.CallExpr:
				// 4b. isTerminal is called only from main.go.
				if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "isTerminal" && !isEntry {
					report("%s calls isTerminal. Only %s may ask whether a descriptor is a terminal; everything else receives the answer through runWithTTY (TUI-3).", nf.path, processEntryFile)
				}
				// 8. reflect.Value.Field(i), banned as a call only (see
				// reflectFieldAccess for why the name alone is not enough).
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Field" {
					report("%s calls .Field(...), reflect's field access by index. It reaches a struct field, such as cliEnv's injected reader, with no selector naming it (TUI-13).", nf.path)
				}
			case *ast.KeyValueExpr:
				key, ok := x.Key.(*ast.Ident)
				if !ok {
					return true
				}
				// 9. Composite-literal keys: exec.Cmd{Stdin: ...},
				// syscall.SysProcAttr{Setctty: ...}.
				if childTerminalFields[key.Name] {
					report("%s references .%s, which hands a child process the controlling terminal or extra open descriptors. A child of agent-busctl gets the null device or an in-memory reader as stdin and no terminal (TUI-14).", nf.path, key.Name)
				}
				if key.Name == "Stdin" && !stdinValueOK(x.Value) {
					report("%s: .Stdin is set, read or addressed other than by `= nil` or `= bytes.NewReader/NewBuffer/NewBufferString or strings.NewReader(...)`. With Stdin nil os/exec gives the child the null device; any other reader can be the terminal or the process stdin (TUI-14).", nf.path)
				}
				if (key.Name == "Stdout" || key.Name == "Stderr") && streamAt([]ast.Expr{x.Value}, 0, 1) {
					report("%s sets a child process's .%s to the process's own stdio. On a terminal fd 1 and fd 2 are the terminal opened read-write, so the child can read input from them; give it a buffer or a pipe (TUI-14).", nf.path, key.Name)
				} else if (key.Name == "Stdout" || key.Name == "Stderr") && unresolvedAt([]ast.Expr{x.Value}, 0, 1) {
					report(unresolvedMsg, nf.path, key.Name)
				}
			case *ast.SelectorExpr:
				pkg, _ := x.X.(*ast.Ident)
				name := x.Sel.Name
				switch {
				case pkg != nil && sysNames[pkg.Name] && (termiosSyscallNames[name] || name == "Stdin"):
					// 3. termios / ioctl, and the raw stdin descriptor.
					report("%s references syscall.%s, a terminal-control, raw-syscall, raw-read/dup/open, process-exec or stdin-descriptor identifier. agent-busctl and client/ never touch terminal modes or the process stdin directly (TUI-3, TUI-12).", nf.path, name)
				case pkg != nil && osNames[pkg.Name] && name == "NewFile":
					report("%s references os.NewFile. Wrapping a raw descriptor (0 is stdin) bypasses the os.Stdin check; agent-busctl and client/ do not use it (TUI-3).", nf.path)
				case pkg != nil && osNames[pkg.Name] && name == "StartProcess":
					report("%s references os.StartProcess. It hands the child whatever descriptors ProcAttr.Files lists, fd 0 included; use os/exec, whose nil Stdin is the null device (TUI-12).", nf.path)
				case reflectFieldAccess[name]:
					// 8. reflect field access by name, and raw addresses.
					report("%s references .%s, reflect field access or a raw address. It reaches a struct field, such as cliEnv's injected reader, by string or offset with no selector naming it (TUI-13).", nf.path, name)
				case childTerminalFields[name]:
					// 9. The controlling terminal, or extra descriptors.
					report("%s references .%s, which hands a child process the controlling terminal or extra open descriptors. A child of agent-busctl gets the null device or an in-memory reader as stdin and no terminal (TUI-14).", nf.path, name)
				case pkg != nil && fmtNames[pkg.Name] && stdinReadingFuncs[name]:
					report("%s references fmt.%s, which reads the process stdin. Read the injected reader with a stdinConsumers call instead (TUI-3, CLI-4).", nf.path, name)
				case pkg != nil && fsNames[pkg.Name] && name == "ModeCharDevice":
					report("%s references fs.ModeCharDevice, a terminal test. Only cmd/agent-busctl/%s may test for a terminal (TUI-3).", nf.path, processEntryFile)
				case pkg != nil && osNames[pkg.Name] && (name == "Stdin" || name == "Stdout" || name == "Stderr" || name == "ModeCharDevice"):
					// 4a. Process stdio and the char-device test. os.Stdout
					// and os.Stderr are included because on a terminal they
					// are the terminal opened read-write (TUI-14).
					if !isEntry {
						report("%s references os.%s. Only cmd/agent-busctl/%s may touch the process's stdio or test for a terminal; pass the injected reader or writers instead (TUI-3, TUI-14).", nf.path, name, processEntryFile)
					}
					if name == "Stdin" && isEntry {
						osStdinSeen++
					}
				case name == "Stdin" && !okStdin[x]:
					// 9. A child process's stdin (exec.Cmd.Stdin).
					report("%s: .Stdin is set, read or addressed other than by `= nil` or `= bytes.NewReader/NewBuffer/NewBufferString or strings.NewReader(...)`. With Stdin nil os/exec gives the child the null device; any other reader can be the terminal or the process stdin (TUI-14).", nf.path)
				case name == "stdin" || name == "stdinIsTTY":
					if !inPkg || nf.isTest {
						return true
					}
					// 5. Confined to stdinReaderFiles.
					if !stdinReaderFiles[nf.rel] {
						report("%s references .%s. Only %v may read stdin or branch on stdin being a terminal (TUI-3, CLI-4). A new reader is a change to the never-prompt contract: take it to review.", nf.path, name, sortedKeys(stdinReaderFiles))
					}
					if name == "stdin" && !consumed[x] && !isStdinBoolField(info, nf.rel, x) {
						report("%s uses .stdin other than as a direct argument to %v, the consumers stdinConsumers lists for this file (%v must be a plain call to a function declared in the calling file). An accessor, alias or wrapper hands the injected reader to code this guard does not confine (TUI-3, CLI-4, PLUGIN-72).", nf.path, sortedKeys(stdinConsumers[nf.rel]), sortedKeys(stdinLocalConsumers))
					}
					if name == "stdin" {
						stdinSeen++
					} else {
						stdinTTYSeen++
					}
				}
			case *ast.TypeSwitchStmt:
				// 9. Fail-closed on a type switch go/types could not check.
				// Imports are not loaded, so when the operand has an
				// imported type (x io.Writer) the checker skips the whole
				// body, and stdioFlow sees nothing written inside it: an
				// outer variable, a field, a pointer or a call can carry a
				// stream out to a child's .Stdout/.Stderr. Reported for the
				// statement itself (TUI-24 round 2). Non-test files only.
				if nf.isTest || flow == nil {
					return true
				}
				if op := typeSwitchOperand(x); op != nil && !flow.hasType(op) {
					report("%s has a type switch on a value whose type this guard could not resolve (an imported type such as io.Writer). go/types skips the body of such a switch, so check 9 cannot see whether it hands the process's own stdio to a child process. Switch on a value of a type declared in this package, or restructure without a type switch (TUI-24).", nf.path)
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
	return noPromptSeen{osStdin: osStdinSeen, stdin: stdinSeen, stdinTTY: stdinTTYSeen, streamVars: streamVars}, typed
}

// typedPkg is one package directory under the roots, type-checked from its
// non-test files.
type typedPkg struct {
	pkg   *types.Package
	info  *types.Info
	files []*ast.File
	flow  *stdioFlow // check 9's provenance analysis of this package
}

// typeCheckPackages type-checks the non-test files of every package directory
// under the roots, keyed by directory as walked ("." is cmd/agent-busctl).
// isStdinBoolField uses the "." entry; check 9's stdioFlow uses all of them.
// Every import is deliberately left unresolved (the importer always fails and
// errors are discarded): the types both checks need (bodySource, cliEnv,
// output, and each package's own functions and variables) are declared in the
// package being checked, and loading the standard library and client/ from
// source would make the guard slow and dependent on the build environment.
// Fail-closed: an expression whose type cannot be resolved is not exempt from
// check 5, and check 9 keeps its name-based floor (isProcessStream) for it.
//
// base, when non-nil, holds a previous result for the same FileSet: a
// directory whose file list is unchanged (the same *ast.File values in the
// same order) reuses it. The mutation tests plant one file at a time, so this
// re-checks only the planted file's package.
func typeCheckPackages(files []noPromptFile, fset *token.FileSet, base map[string]*typedPkg) map[string]*typedPkg {
	byDir := map[string][]*ast.File{}
	var dirs []string
	for _, nf := range files {
		if nf.isTest {
			continue
		}
		d := filepath.Dir(nf.rel)
		if _, ok := byDir[d]; !ok {
			dirs = append(dirs, d)
		}
		byDir[d] = append(byDir[d], nf.f)
	}
	out := map[string]*typedPkg{}
	for _, d := range dirs {
		if prev := base[d]; prev != nil && sameASTFiles(prev.files, byDir[d]) {
			out[d] = prev
			continue
		}
		info := &types.Info{
			Types:      map[ast.Expr]types.TypeAndValue{},
			Defs:       map[*ast.Ident]types.Object{},
			Uses:       map[*ast.Ident]types.Object{},
			Selections: map[*ast.SelectorExpr]*types.Selection{},
			Implicits:  map[ast.Node]types.Object{},
		}
		conf := types.Config{
			Importer: noImporter{},
			Error:    func(error) {}, // keep going past the unresolved imports
		}
		pkg, _ := conf.Check(noPromptPkgPath(d), fset, byDir[d], info)
		tp := &typedPkg{pkg: pkg, info: info, files: byDir[d]}
		tp.flow = newStdioFlow(tp)
		out[d] = tp
	}
	return out
}

func sameASTFiles(a, b []*ast.File) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// noPromptPkgPath is the import path typeCheckPackages gives the package in
// walked directory dir.
func noPromptPkgPath(dir string) string {
	if dir == "." {
		return busctlPkgPath
	}
	rel := filepath.ToSlash(dir)
	for strings.HasPrefix(rel, "../") {
		rel = strings.TrimPrefix(rel, "../")
	}
	return noPromptModulePath + "/" + rel
}

// busctlPkgPath is the import path typeCheckPackages gives this package.
const busctlPkgPath = "github.com/dodgymike/agent-bus/cmd/agent-busctl"

// stdioFlow is check 9's provenance analysis for one package (TUI-24 F6). It
// records which variables, parameters, struct fields and function results can
// hold one of the process's own stdio streams, so that a stream reaching a
// child's .Stdout or .Stderr is reported however it got there: through a
// local alias, a conversion, a type assertion, a type switch, *(&x), a
// function parameter, a function result (including a multi-value call), a
// struct field (generic types included), a slice or map element, copy(), or a
// range variable.
//
// The seeds are the name-based isProcessStream selectors: os.Stdin/Stdout/
// Stderr and any .stdin/.stdout/.stderr selector (cliEnv's and output's
// fields). Taint then spreads over assignments, var declarations, composite
// literals, type-switch bindings, the builtin copy, calls to this package's
// own functions and methods and to function literals called in place
// (argument to parameter, receiver included for a method expression; return
// value to call result) and range statements, to a fixed point. Variables are
// keyed by their generic origin, so a field or parameter of an instantiated
// generic type is the same entry as its declaration. It is a may-analysis:
// one path that can carry a stream taints the variable on every path.
//
// What it does not follow (listed in TestBusctlNeverPrompts's blind spots):
// a call through a function value or an interface method, a call into
// another package (client/... included; each package is analysed alone), a
// channel send, a function literal's return value, reflect.Value.Set, and an
// imported call that yields more than one value (w, err := f(env.stdout)).
// An imported call that yields one value is treated as a stream when any
// argument is one (bufio.NewWriter, tabwriter.NewWriter, io.MultiWriter).
type stdioFlow struct {
	pkg     *types.Package
	info    *types.Info
	vars    map[*types.Var]bool
	results map[*types.Func]map[int]bool
}

// newStdioFlow runs the analysis to a fixed point over tp's non-test files.
func newStdioFlow(tp *typedPkg) *stdioFlow {
	s := &stdioFlow{pkg: tp.pkg, info: tp.info, vars: map[*types.Var]bool{}, results: map[*types.Func]map[int]bool{}}
	for changed := true; changed; {
		changed = false
		taint := func(v *types.Var) {
			if v == nil {
				return
			}
			v = v.Origin()
			if !s.vars[v] {
				s.vars[v] = true
				changed = true
			}
		}
		taintResult := func(fn *types.Func, i int) {
			if fn == nil {
				return
			}
			fn = fn.Origin()
			if s.results[fn] == nil {
				s.results[fn] = map[int]bool{}
			}
			if !s.results[fn][i] {
				s.results[fn][i] = true
				changed = true
			}
		}
		for _, f := range tp.files {
			for _, d := range f.Decls {
				var fn *types.Func
				if fd, ok := d.(*ast.FuncDecl); ok {
					fn, _ = s.info.Defs[fd.Name].(*types.Func)
				}
				s.propagate(d, fn, taint, taintResult)
			}
		}
	}
	return s
}

// propagate walks n, whose enclosing function is fn (nil at package level
// and inside a function literal, whose returns are not attributed).
func (s *stdioFlow) propagate(n ast.Node, fn *types.Func, taint func(*types.Var), taintResult func(*types.Func, int)) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			s.propagate(x.Body, nil, taint, taintResult)
			return false
		case *ast.AssignStmt:
			for i, l := range x.Lhs {
				if s.assignedStream(x.Rhs, i, len(x.Lhs)) {
					taint(s.target(l))
				}
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if s.assignedStream(x.Values, i, len(x.Names)) {
					v, _ := s.info.Defs[name].(*types.Var)
					taint(v)
				}
			}
		case *ast.RangeStmt:
			if x.Value != nil && s.isStream(x.X) {
				taint(s.target(x.Value))
			}
		case *ast.TypeSwitchStmt:
			// switch w := X.(type): each clause declares its own w.
			as, ok := x.Assign.(*ast.AssignStmt)
			if !ok || len(as.Rhs) != 1 {
				return true
			}
			ta, ok := unparen(as.Rhs[0]).(*ast.TypeAssertExpr)
			if !ok || !s.isStream(ta.X) {
				return true
			}
			for _, c := range x.Body.List {
				v, _ := s.info.Implicits[c].(*types.Var)
				taint(v)
			}
		case *ast.CompositeLit:
			st := s.structOf(x)
			if st == nil {
				return true
			}
			for i, elt := range x.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					if key, ok := kv.Key.(*ast.Ident); ok && s.isStream(kv.Value) {
						v, _ := s.info.Uses[key].(*types.Var)
						taint(v)
					}
					continue
				}
				if i < st.NumFields() && s.isStream(elt) {
					taint(st.Field(i))
				}
			}
		case *ast.CallExpr:
			// The builtin copy(dst, src) moves src's elements into dst.
			if id, ok := unparen(x.Fun).(*ast.Ident); ok && len(x.Args) == 2 {
				if b, ok := s.info.Uses[id].(*types.Builtin); ok && b.Name() == "copy" {
					if s.isStream(x.Args[1]) {
						taint(s.target(x.Args[0]))
					}
					return true
				}
			}
			var sig *types.Signature
			if callee := s.calledFunc(x); callee != nil {
				sig, _ = callee.Type().(*types.Signature)
			} else if lit, ok := unparen(x.Fun).(*ast.FuncLit); ok {
				// A function literal called in place, including by go or
				// defer: its parameters are the literal's own variables.
				if tv, ok := s.info.Types[lit]; ok {
					sig, _ = tv.Type.(*types.Signature)
				}
			}
			if sig == nil {
				return true
			}
			args := x.Args
			if s.isMethodExpr(x) && len(args) > 0 {
				// (*T).m(recv, a...): the first argument is the receiver.
				if sig.Recv() != nil && s.isStream(args[0]) {
					taint(sig.Recv())
				}
				args = args[1:]
			}
			if sig.Params().Len() == 0 {
				return true
			}
			for i, a := range args {
				if !s.isStream(a) {
					continue
				}
				j := i
				if j >= sig.Params().Len() {
					if !sig.Variadic() {
						continue
					}
					j = sig.Params().Len() - 1
				}
				taint(sig.Params().At(j))
			}
		case *ast.ReturnStmt:
			if fn == nil {
				return true
			}
			sig, _ := fn.Type().(*types.Signature)
			if sig == nil {
				return true
			}
			for i := 0; i < sig.Results().Len(); i++ {
				if s.assignedStream(x.Results, i, sig.Results().Len()) {
					taintResult(fn, i)
				}
			}
		}
		return true
	})
}

// assignedStream reports whether the i-th of n values produced by rhs can be
// a stream: rhs[i] when the counts match, else result i of a single
// multi-value expression (a call, or a comma-ok type assertion or index).
func (s *stdioFlow) assignedStream(rhs []ast.Expr, i, n int) bool {
	if len(rhs) == n {
		return s.isStream(rhs[i])
	}
	if len(rhs) != 1 {
		return false
	}
	switch r := unparen(rhs[0]).(type) {
	case *ast.CallExpr:
		return s.callStream(r, i, n)
	case *ast.TypeAssertExpr, *ast.IndexExpr:
		return i == 0 && s.isStream(r)
	}
	return false
}

// isStream reports whether e can evaluate to a process stream, or to a
// pointer to or container of one.
func (s *stdioFlow) isStream(e ast.Expr) bool {
	if isProcessStream(e, false) {
		return true
	}
	if s == nil || s.info == nil {
		return false
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return s.isStream(x.X)
	case *ast.StarExpr:
		return s.isStream(x.X)
	case *ast.UnaryExpr:
		return x.Op == token.AND && s.isStream(x.X)
	case *ast.TypeAssertExpr:
		return s.isStream(x.X)
	case *ast.IndexExpr:
		return s.isStream(x.X)
	case *ast.SliceExpr:
		return s.isStream(x.X)
	case *ast.Ident:
		v, ok := s.info.Uses[x].(*types.Var)
		return ok && s.vars[v.Origin()]
	case *ast.SelectorExpr:
		if sel, ok := s.info.Selections[x]; ok && sel.Kind() == types.FieldVal {
			v, _ := sel.Obj().(*types.Var)
			return v != nil && s.vars[v.Origin()]
		}
	case *ast.CompositeLit:
		// A slice, array or map literal holding a stream. A struct literal
		// taints its fields instead (propagate).
		if s.structOf(x) != nil {
			return false
		}
		for _, elt := range x.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok {
				elt = kv.Value
			}
			if s.isStream(elt) {
				return true
			}
		}
	case *ast.CallExpr:
		return s.callStream(x, 0, 1)
	}
	return false
}

// callStream reports whether result i of the n results of call can be a
// stream. A conversion carries its operand. A call to this package's own
// function or method carries what its returns carry. Any other call (an
// imported function, which may be a conversion to an imported type such as
// io.Writer, or a function value) is a stream when it yields one value and
// has a stream argument: fail-closed, since the guard cannot see inside it.
func (s *stdioFlow) callStream(call *ast.CallExpr, i, n int) bool {
	if s.isConversion(call) {
		return len(call.Args) == 1 && s.isStream(call.Args[0])
	}
	if fn := s.calledFunc(call); fn != nil {
		if s.results[fn.Origin()][i] {
			return true
		}
		// A named result assigned a stream and returned by a bare return.
		if sig, ok := fn.Type().(*types.Signature); ok && i < sig.Results().Len() {
			return s.vars[sig.Results().At(i).Origin()]
		}
		return false
	}
	if n != 1 {
		return false
	}
	for _, a := range call.Args {
		if s.isStream(a) {
			return true
		}
	}
	return false
}

// isConversion reports whether call is a type conversion go/types can see,
// or one whose type is written as a type literal.
func (s *stdioFlow) isConversion(call *ast.CallExpr) bool {
	fun := unparen(call.Fun)
	switch fun.(type) {
	case *ast.InterfaceType, *ast.ArrayType, *ast.MapType, *ast.ChanType, *ast.FuncType, *ast.StructType, *ast.StarExpr:
		return true
	}
	tv, ok := s.info.Types[call.Fun]
	return ok && tv.IsType()
}

// calledFunc returns the function or concrete method of this package that
// call invokes, or nil (an imported function, a function value, a builtin,
// an interface method).
func (s *stdioFlow) calledFunc(call *ast.CallExpr) *types.Func {
	var obj types.Object
	switch f := unparen(call.Fun).(type) {
	case *ast.Ident:
		obj = s.info.Uses[f]
	case *ast.SelectorExpr:
		if sel, ok := s.info.Selections[f]; ok && (sel.Kind() == types.MethodVal || sel.Kind() == types.MethodExpr) {
			obj = sel.Obj()
		} else {
			obj = s.info.Uses[f.Sel]
		}
	}
	fn, ok := obj.(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg() != s.pkg {
		return nil
	}
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		if _, isIface := sig.Recv().Type().Underlying().(*types.Interface); isIface {
			return nil
		}
	}
	return fn
}

// typeSwitchOperand returns X in `switch X.(type)` or `switch v := X.(type)`.
func typeSwitchOperand(ts *ast.TypeSwitchStmt) ast.Expr {
	var e ast.Expr
	switch a := ts.Assign.(type) {
	case *ast.ExprStmt:
		e = a.X
	case *ast.AssignStmt:
		if len(a.Rhs) == 1 {
			e = a.Rhs[0]
		}
	}
	if ta, ok := unparen(e).(*ast.TypeAssertExpr); ok {
		return ta.X
	}
	return nil
}

// hasType reports whether go/types recorded a valid type for e.
func (s *stdioFlow) hasType(e ast.Expr) bool {
	tv, ok := s.info.Types[e]
	if !ok || tv.Type == nil {
		return false
	}
	b, isBasic := tv.Type.(*types.Basic)
	return !isBasic || b.Kind() != types.Invalid
}

// unresolvedRoot reports whether e is rooted (through parentheses, *, &,
// selectors, indexing, slicing and type assertions) at an identifier that
// go/types gave no object: one inside a statement the checker skipped.
func (s *stdioFlow) unresolvedRoot(e ast.Expr) bool {
	for {
		switch x := e.(type) {
		case *ast.ParenExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.UnaryExpr:
			e = x.X
		case *ast.SelectorExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.SliceExpr:
			e = x.X
		case *ast.TypeAssertExpr:
			e = x.X
		case *ast.Ident:
			if x.Name == "_" {
				return false
			}
			return s.info.Uses[x] == nil && s.info.Defs[x] == nil
		default:
			return false
		}
	}
}

// isMethodExpr reports whether call invokes a method expression, (*T).m or
// T.m, whose first argument is the receiver.
func (s *stdioFlow) isMethodExpr(call *ast.CallExpr) bool {
	f, ok := unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	sel, ok := s.info.Selections[f]
	return ok && sel.Kind() == types.MethodExpr
}

// target returns the variable an assignment to e taints: the variable itself,
// the selected field, the container written into (ws[0] = ...), or the
// pointer written through (*p = ...).
func (s *stdioFlow) target(e ast.Expr) *types.Var {
	switch x := unparen(e).(type) {
	case *ast.Ident:
		if v, ok := s.info.Defs[x].(*types.Var); ok {
			return v
		}
		v, _ := s.info.Uses[x].(*types.Var)
		return v
	case *ast.SelectorExpr:
		if sel, ok := s.info.Selections[x]; ok && sel.Kind() == types.FieldVal {
			v, _ := sel.Obj().(*types.Var)
			return v
		}
	case *ast.IndexExpr:
		return s.target(x.X)
	case *ast.StarExpr:
		return s.target(x.X)
	}
	return nil
}

// structOf returns the struct type a composite literal builds, or nil.
func (s *stdioFlow) structOf(lit *ast.CompositeLit) *types.Struct {
	tv, ok := s.info.Types[lit]
	if !ok || tv.Type == nil {
		return nil
	}
	t := tv.Type
	if p, ok := t.Underlying().(*types.Pointer); ok {
		t = p.Elem()
	}
	st, _ := t.Underlying().(*types.Struct)
	return st
}

// unparen strips any parentheses around e.
func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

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

// declaredInCallingFile reports whether call is a plain identifier call that
// go/types resolved to a package-level function declared in the same file as
// the call (stdinLocalConsumers, PLUGIN-72). A method, a selector call, a
// local variable or closure of the same name, a function declared in another
// file, or anything go/types did not resolve is false.
func declaredInCallingFile(info *types.Info, fset *token.FileSet, call *ast.CallExpr) bool {
	id, ok := unparen(call.Fun).(*ast.Ident)
	if !ok || info == nil {
		return false
	}
	fn, ok := info.Uses[id].(*types.Func)
	if !ok || !fn.Pos().IsValid() || fn.Pkg() == nil || fn.Parent() != fn.Pkg().Scope() {
		return false
	}
	// Compare the *token.File, not Position().Filename: Position follows
	// //line directives, so a declaration in another file under
	// `//line inbox.go:1` would otherwise pass as declared in inbox.go.
	callFile := fset.File(call.Pos())
	return callFile != nil && fset.File(fn.Pos()) == callFile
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
	// This module's own packages get the word check too: no other guard
	// covers a module package outside the walked roots (TUI-24 F2), and
	// moduleImportOutsideRoots reports any non-test import of one.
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
	return p != noPromptModulePath && !strings.HasPrefix(p, noPromptModulePath+"/")
}

// noPromptModulePath is this module's path.
const noPromptModulePath = "github.com/dodgymike/agent-bus"

// noPromptImportableRoot is the one importable package tree this guard walks:
// client/... (cmd/agent-busctl is package main and cannot be imported). A
// module package outside it is not scanned by any no-prompt check.
const noPromptImportableRoot = noPromptModulePath + "/client"

// moduleImportOutsideRoots reports whether p is a package of this module that
// this guard does not scan: anything in the module other than client/...
// (TUI-24 F2). Before TUI-24 every module import was exempt on the grounds
// that "its own guards cover it", but no other module package has a
// no-prompt guard: an internal/x package that reads os.Stdin, imported by
// agent-busctl, passed.
func moduleImportOutsideRoots(p string) bool {
	if p != noPromptModulePath && !strings.HasPrefix(p, noPromptModulePath+"/") {
		return false
	}
	return p != noPromptImportableRoot && !strings.HasPrefix(p, noPromptImportableRoot+"/")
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
	typed map[string]*typedPkg // the unmodified tree's packages, reused by scan
}

func newNoPromptPlanter(t *testing.T) noPromptPlanter {
	t.Helper()
	files, fset := walkNoPromptFiles(t)
	var base []string
	_, typed := scanNoPromptWith(files, fset, func(f string, a ...interface{}) { base = append(base, fmt.Sprintf(f, a...)) }, nil)
	if len(base) != 0 {
		t.Fatalf("the unmodified tree already fails the no-prompt guard, so a planted violation proves nothing: %q", base)
	}
	return noPromptPlanter{files: files, fset: fset, typed: typed}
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
	scanNoPromptWith(out, fset, func(f string, a ...interface{}) { msgs = append(msgs, fmt.Sprintf(f, a...)) }, p.typed)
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

// plantedCase is one row of the TUI-12/13/14 mutation tables: src is planted
// as path; when want is non-empty some reported message must start with it,
// and when want is empty the planted file must report nothing (a control).
type plantedCase struct{ name, path, src, want string }

func runPlantedCases(t *testing.T, check string, cases []plantedCase) {
	t.Helper()
	planter := newNoPromptPlanter(t)
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			msgs := planter.scan(t, tc.path, tc.src)
			if tc.want != "" && !anyHasPrefix(msgs, tc.want) {
				t.Fatalf("planted %s was not reported by %s; want a message starting %q, got %q", tc.path, check, tc.want, msgs)
			}
			if tc.want == "" && len(msgs) != 0 {
				t.Fatalf("planted %s should be legal (control), got %q", tc.path, msgs)
			}
		})
	}
}

// TestBusctlNeverPromptsBansFdZeroSyscalls is TUI-12: check 3 must also reject
// syscall.Pread, Splice, Tee and Sendfile (each reads a descriptor, so fd 0
// is the process stdin), syscall.Open, Openat and Creat (a device path,
// including one built at run time), and syscall.Exec, ForkExec and
// StartProcess plus os.StartProcess (the child gets whatever descriptors the
// caller hands it, fd 0 included). The ban is by name, as for TUI-7: whether
// the descriptor is 0 is a run-time value. Before TUI-12 every banned case
// below reported nothing.
func TestBusctlNeverPromptsBansFdZeroSyscalls(t *testing.T) {
	sys := func(body string) string {
		return "package main\nimport \"syscall\"\nfunc zzProbe() {\n" + body + "\n}\n"
	}
	clientPath := filepath.Join("..", "..", "client", "zz_probe.go")
	cases := []plantedCase{
		{"Pread", "zz_probe.go", sys(`buf := make([]byte, 1); _, _ = syscall.Pread(0, buf, 0)`), "zz_probe.go references syscall.Pread,"},
		{"Splice", "zz_probe.go", sys(`_, _ = syscall.Splice(0, nil, 1, nil, 1, 0)`), "zz_probe.go references syscall.Splice,"},
		{"Tee", "zz_probe.go", sys(`_, _ = syscall.Tee(0, 1, 1, 0)`), "zz_probe.go references syscall.Tee,"},
		{"Sendfile", "zz_probe.go", sys(`_, _ = syscall.Sendfile(1, 0, nil, 1)`), "zz_probe.go references syscall.Sendfile,"},
		{"Open_runtime_path", "zz_probe.go", sys(`p := string([]byte{47}); _, _ = syscall.Open(p, syscall.O_RDONLY, 0)`), "zz_probe.go references syscall.Open,"},
		{"Openat", "zz_probe.go", sys(`_, _ = syscall.Openat(0, "x", 0, 0)`), "zz_probe.go references syscall.Openat,"},
		{"Creat", "zz_probe.go", sys(`_, _ = syscall.Creat("x", 0)`), "zz_probe.go references syscall.Creat,"},
		{"Exec", "zz_probe.go", sys(`_ = syscall.Exec("/bin/sh", nil, nil)`), "zz_probe.go references syscall.Exec,"},
		{"ForkExec", "zz_probe.go", sys(`_, _ = syscall.ForkExec("/bin/sh", nil, &syscall.ProcAttr{Files: []uintptr{0, 1, 2}})`), "zz_probe.go references syscall.ForkExec,"},
		{"StartProcess", "zz_probe.go", sys(`_, _, _ = syscall.StartProcess("/bin/sh", nil, nil)`), "zz_probe.go references syscall.StartProcess,"},
		{"aliased_import", "zz_probe.go", "package main\nimport sc \"syscall\"\nfunc zzProbe() { buf := make([]byte, 1); _, _ = sc.Pread(0, buf, 0) }\n", "zz_probe.go references syscall.Pread,"},
		{"in_test_file", "zz_probe_test.go", sys(`_, _ = syscall.Splice(0, nil, 1, nil, 1, 0)`), "zz_probe_test.go references syscall.Splice,"},
		{"in_client", clientPath, "package client\nimport \"syscall\"\nfunc zzProbe() { _ = syscall.Exec(\"/bin/sh\", nil, nil) }\n", clientPath + " references syscall.Exec,"},
		{"os_StartProcess", "zz_probe.go", "package main\nimport \"os\"\nfunc zzProbe() { _, _ = os.StartProcess(\"/bin/sh\", nil, &os.ProcAttr{}) }\n", "zz_probe.go references os.StartProcess."},
		{"AllThreadsSyscall", "zz_probe.go", sys(`_, _, _ = syscall.AllThreadsSyscall(0, 0, 0, 0)`), "zz_probe.go references syscall.AllThreadsSyscall,"},
		{"AllThreadsSyscall6", "zz_probe.go", sys(`_, _, _ = syscall.AllThreadsSyscall6(0, 0, 0, 0, 0, 0, 0)`), "zz_probe.go references syscall.AllThreadsSyscall6,"},
		// Control: ART-15's no-follow open (artifact_nofollow_unix.go).
		{"O_NOFOLLOW_ELOOP_allowed", "zz_probe.go", "package main\nimport (\n\t\"errors\"\n\t\"os\"\n\t\"syscall\"\n)\nfunc zzProbe(p string) bool { _, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0); return errors.Is(err, syscall.ELOOP) }\n", ""},
		// Controls: client/artifact/gitadapter's process-group setup and kill.
		{"SysProcAttr_Setpgid_allowed", "zz_probe.go", "package main\nimport \"syscall\"\nvar zzProbe = &syscall.SysProcAttr{Setpgid: true}\n", ""},
		{"Kill_allowed", "zz_probe.go", sys(`_ = syscall.Kill(-1, syscall.SIGKILL)`), ""},
	}
	runPlantedCases(t, "check 3 (TUI-12)", cases)
}

// TestBusctlNeverPromptsBansUnsafeReflectBypass is TUI-13: check 8 must reject
// package unsafe (and cgo, import "C"), which reach cliEnv's injected reader
// by memory layout with no .stdin selector for check 5 to see, and reflect's
// field-access methods, which name the field by string. Before TUI-13 every
// banned case below reported nothing.
func TestBusctlNeverPromptsBansUnsafeReflectBypass(t *testing.T) {
	clientPath := filepath.Join("..", "..", "client", "zz_probe.go")
	refl := func(body string) string {
		return "package main\nimport \"reflect\"\nfunc zzProbe(env *cliEnv) interface{} {\n" + body + "\n}\n"
	}
	cases := []plantedCase{
		{"unsafe_pointer_cast", "zz_probe.go", "package main\nimport (\n\t\"io\"\n\t\"unsafe\"\n)\nfunc zzProbe(env *cliEnv) io.Reader { return *(*io.Reader)(unsafe.Pointer(env)) }\n", `zz_probe.go imports "unsafe".`},
		{"unsafe_aliased", "zz_probe.go", "package main\nimport u \"unsafe\"\nfunc zzProbe(env *cliEnv) uintptr { return uintptr(u.Pointer(env)) }\n", `zz_probe.go imports "unsafe".`},
		{"unsafe_blank", "zz_probe.go", "package main\nimport _ \"unsafe\"\n", `zz_probe.go imports "unsafe".`},
		{"unsafe_in_test_file", "zz_probe_test.go", "package main\nimport \"unsafe\"\nvar zzProbe = unsafe.Sizeof(0)\n", `zz_probe_test.go imports "unsafe".`},
		{"unsafe_in_client", clientPath, "package client\nimport \"unsafe\"\nvar zzProbe = unsafe.Sizeof(0)\n", clientPath + ` imports "unsafe".`},
		{"cgo", "zz_probe.go", "package main\nimport \"C\"\n", `zz_probe.go imports "C".`},
		{"FieldByName", "zz_probe.go", refl(`return reflect.ValueOf(env).Elem().FieldByName("stdin")`), "zz_probe.go references .FieldByName,"},
		{"Field", "zz_probe.go", refl(`return reflect.ValueOf(env).Elem().Field(0)`), "zz_probe.go calls .Field("},
		{"FieldByIndex", "zz_probe.go", refl(`return reflect.ValueOf(env).Elem().FieldByIndex([]int{0})`), "zz_probe.go references .FieldByIndex,"},
		{"FieldByNameFunc", "zz_probe.go", refl(`return reflect.ValueOf(env).Elem().FieldByNameFunc(func(string) bool { return true })`), "zz_probe.go references .FieldByNameFunc,"},
		{"UnsafeAddr", "zz_probe.go", refl(`return reflect.ValueOf(env).Elem().UnsafeAddr()`), "zz_probe.go references .UnsafeAddr,"},
		{"UnsafePointer", "zz_probe.go", refl(`return reflect.ValueOf(env).UnsafePointer()`), "zz_probe.go references .UnsafePointer,"},
		{"NewAt", "zz_probe.go", refl(`return reflect.NewAt(nil, nil)`), "zz_probe.go references .NewAt,"},
		{"method_value", "zz_probe.go", refl(`f := reflect.ValueOf(env).Elem().FieldByName; return f("stdin")`), "zz_probe.go references .FieldByName,"},
		// A file that does not import reflect can still call a method on a
		// reflect.Value another file returns; the ban is by selector name.
		{"no_reflect_import", "zz_probe.go", "package main\nfunc zzProbe(v zzValue) interface{} { return v.FieldByName(\"stdin\") }\n", "zz_probe.go references .FieldByName,"},
		// Controls: reflect.DeepEqual (client tests) and a struct field
		// named Field (client/invite.go reads json.UnmarshalTypeError.Field).
		{"DeepEqual_allowed", "zz_probe_test.go", "package main\nimport \"reflect\"\nvar zzProbe = reflect.DeepEqual(1, 1)\n", ""},
		{"Field_struct_field_allowed", "zz_probe.go", "package main\nimport \"encoding/json\"\nfunc zzProbe(e *json.UnmarshalTypeError) string { return e.Field }\n", ""},
	}
	runPlantedCases(t, "check 8 (TUI-13)", cases)
}

// TestBusctlNeverPromptsBansRuntimePathsAndExecInherit is TUI-14: check 2b
// must reject string literals that are fragments of a terminal device path
// (so a path assembled by concatenation, filepath.Join or Sprintf is seen),
// and check 9 must reject a child process given anything but the null device
// or an in-memory reader as stdin, or given the controlling terminal. Before
// TUI-14 every banned case below reported nothing.
func TestBusctlNeverPromptsBansRuntimePathsAndExecInherit(t *testing.T) {
	mainSrc, err := os.ReadFile(processEntryFile)
	if err != nil {
		t.Fatalf("reading %s: %v", processEntryFile, err)
	}
	clientPath := filepath.Join("..", "..", "client", "zz_probe.go")
	open := func(imports, expr string) string {
		return "package main\nimport (\n\t\"os\"\n" + imports + ")\nfunc zzProbe() { _, _ = os.Open(" + expr + ") }\n"
	}
	ex := func(imports, body string) string {
		return "package main\nimport (\n\t\"os/exec\"\n" + imports + ")\nfunc zzProbe(r interface{ Read([]byte) (int, error) }, b []byte) {\n\tcmd := exec.Command(\"git\")\n" + body + "\n\t_ = cmd.Run()\n}\n"
	}
	frag := func(path, lit string) string {
		return fmt.Sprintf("%s: string literal %q is a fragment of a terminal device or process stdio path", path, lit)
	}
	named := func(path, lit string) string {
		return fmt.Sprintf("%s: string literal %q names a terminal device or a process stdio stream by path", path, lit)
	}
	stdinMsg := func(path string) string { return path + ": .Stdin is set, read or addressed" }
	cases := []plantedCase{
		// Runtime-built device paths (check 2b).
		{"concat_dev", "zz_probe.go", open("", `"/dev/" + "tty"`), frag("zz_probe.go", "/dev/")},
		{"concat_split_word", "zz_probe.go", open("", `"/d" + "ev/tty"`), frag("zz_probe.go", "ev/tty")},
		{"join_elements", "zz_probe.go", open("\t\"path/filepath\"\n", `filepath.Join("/", "dev", "tty")`), frag("zz_probe.go", "dev")},
		{"join_proc", "zz_probe.go", open("\t\"path/filepath\"\n", `filepath.Join("/proc", "self", "fd", "0")`), frag("zz_probe.go", "/proc")},
		{"sprintf_fd", "zz_probe.go", open("\t\"fmt\"\n", `fmt.Sprintf("/dev/fd/%d", 0)`), named("zz_probe.go", "/dev/fd/%d")},
		{"proc_self_fd_itoa", "zz_probe.go", open("\t\"strconv\"\n", `"/proc/self/fd/" + strconv.Itoa(0)`), named("zz_probe.go", "/proc/self/fd/")},
		{"windows_conin", "zz_probe.go", open("", `"CONIN" + "$"`), frag("zz_probe.go", "CONIN")},
		{"const_elsewhere", "zz_probe.go", "package main\nconst zzDir = \"/dev/\"\n", frag("zz_probe.go", "/dev/")},
		{"OpenFile_pts", "zz_probe.go", "package main\nimport \"os\"\nfunc zzProbe(n string) { _, _ = os.OpenFile(\"/dev/p\"+\"ts/\"+n, os.O_RDWR, 0) }\n", frag("zz_probe.go", "/dev/p")},
		{"in_test_file", "zz_probe_test.go", open("", `"/dev/" + "tty"`), frag("zz_probe_test.go", "/dev/")},
		{"in_client", clientPath, "package client\nimport \"os\"\nfunc zzProbe() { _, _ = os.Open(\"/dev/\" + \"tty\") }\n", frag(clientPath, "/dev/")},
		{"syscall_Open_runtime", "zz_probe.go", "package main\nimport \"syscall\"\nfunc zzProbe(p string) { _, _ = syscall.Open(p, 0, 0) }\n", "zz_probe.go references syscall.Open,"},
		// Non-canonical and fd 1/2 paths (check 2; TUI-14 security R1, R2).
		{"double_slash", "zz_probe.go", open("", `"/dev//tty"`), named("zz_probe.go", "/dev//tty")},
		{"dot_segment", "zz_probe.go", open("", `"/dev/./tty"`), named("zz_probe.go", "/dev/./tty")},
		{"dev_stderr", "zz_probe.go", open("", `"/dev/stderr"`), named("zz_probe.go", "/dev/stderr")},
		{"dev_stdout", "zz_probe.go", open("", `"/dev/stdout"`), named("zz_probe.go", "/dev/stdout")},
		{"dev_fd_2", "zz_probe.go", open("", `"/dev/fd/2"`), named("zz_probe.go", "/dev/fd/2")},
		{"proc_self_fd_2", "zz_probe.go", open("", `"/proc/self/fd/2"`), named("zz_probe.go", "/proc/self/fd/2")},
		{"proc_thread_self", "zz_probe.go", open("", `"/proc/thread-self/fd/0"`), named("zz_probe.go", "/proc/thread-self/fd/0")},
		{"dev_char", "zz_probe.go", open("", `"/dev/char/5:0"`), named("zz_probe.go", "/dev/char/5:0")},
		{"dev_char_concat", "zz_probe.go", open("", `"/dev/char/" + "136:0"`), named("zz_probe.go", "/dev/char/")},
		{"proc_pid_fd", "zz_probe.go", open("\t\"strconv\"\n", `"/proc/" + strconv.Itoa(os.Getpid()) + "/fd/0"`), frag("zz_probe.go", "/proc/")},
		{"double_slash_fragment", "zz_probe.go", open("", `"/dev//" + "tty"`), frag("zz_probe.go", "/dev//")},
		// The parent's own fd 1/2 (check 4a; TUI-14 security R2).
		{"os_Stdout", "zz_probe.go", "package main\nimport (\n\t\"bufio\"\n\t\"os\"\n)\nvar zzProbe = bufio.NewReader(os.Stdout)\n", "zz_probe.go references os.Stdout."},
		{"os_Stderr_Read", "zz_probe.go", "package main\nimport \"os\"\nfunc zzProbe(b []byte) { _, _ = os.Stderr.Read(b) }\n", "zz_probe.go references os.Stderr."},
		// A child process inheriting the terminal (check 9).
		{"stdin_os_Stdin_in_main", processEntryFile, string(mainSrc) + "\nfunc zzProbe() { cmd := exec.Command(\"git\"); cmd.Stdin = os.Stdin; _ = cmd.Run() }\n", stdinMsg(processEntryFile)},
		{"stdin_variable", "zz_probe.go", ex("", `cmd.Stdin = r`), stdinMsg("zz_probe.go")},
		{"stdin_composite", "zz_probe.go", "package main\nimport \"os/exec\"\nfunc zzProbe(r interface{ Read([]byte) (int, error) }) { _ = (&exec.Cmd{Path: \"git\", Stdin: r}).Run() }\n", stdinMsg("zz_probe.go")},
		{"stdin_address_taken", "zz_probe.go", ex("", `p := &cmd.Stdin; *p = r`), stdinMsg("zz_probe.go")},
		{"stdin_multi_assign", "zz_probe.go", ex("", `cmd.Stdin, cmd.Stdout = r, nil`), stdinMsg("zz_probe.go")},
		{"stdin_tuple_assign", "zz_probe.go", ex("\t\"os\"\n", `var err error; cmd.Stdin, err = os.Open("x"); _ = err`), stdinMsg("zz_probe.go")},
		{"stdin_in_client", clientPath, "package client\nimport \"os/exec\"\nfunc zzProbe(r interface{ Read([]byte) (int, error) }) { cmd := exec.Command(\"git\"); cmd.Stdin = r; _ = cmd.Run() }\n", stdinMsg(clientPath)},
		{"Setctty", "zz_probe.go", ex("\t\"syscall\"\n", `cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}`), "zz_probe.go references .Setctty,"},
		{"Foreground_key", "zz_probe.go", ex("\t\"syscall\"\n", `cmd.SysProcAttr = &syscall.SysProcAttr{Foreground: true}`), "zz_probe.go references .Foreground,"},
		{"Foreground_selector", "zz_probe.go", ex("\t\"syscall\"\n", `cmd.SysProcAttr = &syscall.SysProcAttr{}; cmd.SysProcAttr.Foreground = true`), "zz_probe.go references .Foreground,"},
		{"Ctty_selector", "zz_probe.go", ex("\t\"syscall\"\n", `cmd.SysProcAttr = &syscall.SysProcAttr{}; cmd.SysProcAttr.Ctty = 0`), "zz_probe.go references .Ctty,"},
		{"ExtraFiles", "zz_probe.go", ex("\t\"os\"\n", `f, _ := os.Open("x"); cmd.ExtraFiles = append(cmd.ExtraFiles, f)`), "zz_probe.go references .ExtraFiles,"},
		// A child's fd 1/2 as the terminal (check 9; TUI-14 reviewer 2).
		{"stdout_os_Stdout_in_main", processEntryFile, string(mainSrc) + "\nfunc zzProbe() { cmd := exec.Command(\"git\"); cmd.Stdout = os.Stdout; _ = cmd.Run() }\n", processEntryFile + " sets a child process's .Stdout to the process's own stdio"},
		{"stderr_key_in_main", processEntryFile, string(mainSrc) + "\nfunc zzProbe() { _ = (&exec.Cmd{Path: \"git\", Stderr: os.Stderr}).Run() }\n", processEntryFile + " sets a child process's .Stderr to the process's own stdio"},
		{"stderr_env_stderr", "zz_probe.go", "package main\nimport \"os/exec\"\nfunc zzProbe(env *cliEnv) { cmd := exec.Command(\"git\"); cmd.Stderr = env.stderr; _ = cmd.Run() }\n", "zz_probe.go sets a child process's .Stderr to the process's own stdio"},
		{"stdin_os_Stdin_in_test", "zz_probe_test.go", ex("\t\"os\"\n", `cmd.Stdin = os.Stdin`), stdinMsg("zz_probe_test.go")},
		// Controls: the shapes the real tree uses.
		{"dev_null_allowed", "zz_probe.go", "package main\nvar zzProbe = []string{\"GIT_CONFIG_GLOBAL=/dev/null\", \"core.hooksPath=/dev/null\", \"cat >/dev/null 2>&1\"}\n", ""},
		{"proc_cmdline_allowed", "zz_probe_test.go", "package main\nvar zzProbe = \"/proc/self/cmdline is Linux-only\"\n", ""},
		{"open_param_allowed", "zz_probe.go", "package main\nimport (\n\t\"os\"\n\t\"path/filepath\"\n)\nfunc zzProbe(dir, name string) { _, _ = os.OpenFile(filepath.Join(dir, name+\".tmp\"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) }\n", ""},
		{"exec_stdin_unset_allowed", "zz_probe.go", ex("", ``), ""},
		{"exec_stdin_nil_allowed", "zz_probe.go", ex("", `cmd.Stdin = nil`), ""},
		{"exec_stdin_bytes_allowed", "zz_probe.go", ex("\t\"bytes\"\n", `if b != nil { cmd.Stdin = bytes.NewReader(b) }`), ""},
		{"exec_stdin_strings_allowed", "zz_probe.go", ex("\t\"strings\"\n", `cmd.Stdin = strings.NewReader("x")`), ""},
		{"exec_stdin_composite_bytes_allowed", "zz_probe.go", "package main\nimport (\n\t\"bytes\"\n\t\"os/exec\"\n)\nfunc zzProbe(b []byte) { _ = (&exec.Cmd{Path: \"git\", Stdin: bytes.NewBuffer(b)}).Run() }\n", ""},
		{"exec_setpgid_allowed", "zz_probe.go", ex("\t\"syscall\"\n", `cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}`), ""},
		{"exec_stdout_stderr_buffers_allowed", "zz_probe.go", ex("\t\"bytes\"\n", `var out, errBuf bytes.Buffer; cmd.Stdout, cmd.Stderr = &out, &errBuf`), ""},
		// A test may feed a child through a pipe, and its harness buffers
		// are often named stdout/stderr (artifact_test.go, ART-15).
		{"test_stdin_pipe_allowed", "zz_probe_test.go", ex("\t\"io\"\n", `pr, pw := io.Pipe(); _ = pw; cmd.Stdin = pr`), ""},
		{"test_stderr_harness_buffer_allowed", "zz_probe_test.go", "package main\nimport (\n\t\"bytes\"\n\t\"os/exec\"\n)\ntype zzBus struct{ stderr *bytes.Buffer }\nfunc zzProbe(b *zzBus) { srv := exec.Command(\"x\"); srv.Stderr = b.stderr; _ = srv.Run() }\n", ""},
	}
	runPlantedCases(t, "check 2b / check 9 (TUI-14)", cases)
}

// TestBusctlNeverPromptsTUI24ModuleScope is TUI-24 F2: a non-test file in
// cmd/agent-busctl or client/ may import this module only from client/...,
// the tree this guard scans, and the terminal-word check now applies to this
// module's own import paths too. Before TUI-24 every module import was exempt
// ("its own guards cover it"), so every banned case below reported nothing.
func TestBusctlNeverPromptsTUI24ModuleScope(t *testing.T) {
	mod := noPromptModulePath
	clientPath := filepath.Join("..", "..", "client", "zz_probe.go")
	imp := func(pkg, p string) string { return "package " + pkg + "\nimport _ \"" + p + "\"\n" }
	outside := func(path, p string) string {
		return fmt.Sprintf("%s imports %s, a package of this module outside client/.", path, p)
	}
	cases := []plantedCase{
		{"internal_from_busctl", "zz_probe.go", imp("main", mod+"/internal/x"), outside("zz_probe.go", mod+"/internal/x")},
		{"internal_from_client", clientPath, imp("client", mod+"/internal/x"), outside(clientPath, mod+"/internal/x")},
		{"module_root", "zz_probe.go", imp("main", mod), outside("zz_probe.go", mod)},
		{"client_prefix_lookalike", "zz_probe.go", imp("main", mod+"/clientx"), outside("zz_probe.go", mod+"/clientx")},
		{"other_cmd", "zz_probe.go", imp("main", mod+"/cmd/agent-bus-tui"), outside("zz_probe.go", mod+"/cmd/agent-bus-tui")},
		{"terminal_word_in_module_path_test_file", "zz_probe_test.go", imp("main", mod+"/internal/terminal"), "zz_probe_test.go imports " + mod + "/internal/terminal (path element \"terminal\" looks like a terminal library)."},
		{"terminal_word_in_client_subpackage", "zz_probe.go", imp("main", mod+"/client/ttyutil"), "zz_probe.go imports " + mod + "/client/ttyutil (path element \"ttyutil\" looks like a terminal library)."},
		// Controls: client/... from a non-test file, and the internal
		// packages agent-busctl's tests use to stand up a server.
		{"client_root_allowed", "zz_probe.go", imp("main", mod+"/client"), ""},
		{"client_subpackage_allowed", "zz_probe.go", imp("main", mod+"/client/artifact"), ""},
		{"client_internal_from_client_allowed", clientPath, imp("client", mod+"/client/artifact/gitadapter"), ""},
		{"internal_from_test_allowed", "zz_probe_test.go", imp("main", mod+"/internal/buscert"), ""},
	}
	runPlantedCases(t, "check 1 (TUI-24 F2)", cases)
}

// TestBusctlNeverPromptsTUI24StdioByType is TUI-24 F6: check 9 follows a
// process stream to a child's .Stdout or .Stderr through go/types
// (stdioFlow), not only as the field's direct value. Before TUI-24 every
// banned case below reported nothing; the first six are the shapes the
// TUI-14 blind-spot list named.
func TestBusctlNeverPromptsTUI24StdioByType(t *testing.T) {
	mainSrc, err := os.ReadFile(processEntryFile)
	if err != nil {
		t.Fatalf("reading %s: %v", processEntryFile, err)
	}
	ex := func(imports, decls, body string) string {
		return "package main\nimport (\n\t\"os/exec\"\n" + imports + ")\n" + decls +
			"\nfunc zzProbe(env *cliEnv) {\n\tcmd := exec.Command(\"git\")\n" + body + "\n\t_ = cmd.Run()\n}\n"
	}
	io := "\t\"io\"\n"
	sets := func(path, field string) string {
		return path + " sets a child process's ." + field + " to the process's own stdio"
	}
	const p = "zz_probe.go"
	// zzW is a writer interface declared in the planted file, so go/types can
	// resolve it without loading package io.
	const zzW = "type zzW interface{ Write([]byte) (int, error) }\n"
	clientPath := filepath.Join("..", "..", "client", "zz_probe.go")
	cases := []plantedCase{
		// The six TUI-14 blind-spot shapes.
		{"alias", p, ex("", "", `w := env.stdout; cmd.Stdout = w`), sets(p, "Stdout")},
		{"conversion", p, ex(io, "", `cmd.Stderr = io.Writer(env.stderr)`), sets(p, "Stderr")},
		{"type_assertion", p, ex(io, "", `cmd.Stdout = env.stdout.(io.Writer)`), sets(p, "Stdout")},
		{"star_amp", p, ex("", "", `cmd.Stderr = *(&env.stderr)`), sets(p, "Stderr")},
		{"pointer_write", p, ex("", "", `ptr := &cmd.Stderr; *ptr = env.stderr`), p + " stores the process's own stdio through a pointer"},
		{"tuple_call", p, ex(io, "func zzW(env *cliEnv) (io.Writer, error) { return env.stdout, nil }\n", `var err error; cmd.Stdout, err = zzW(env); _ = err`), sets(p, "Stdout")},
		// Further shapes the same analysis covers.
		{"alias_chain", p, ex("", "", `a := env.stderr; b := a; cmd.Stderr = b`), sets(p, "Stderr")},
		{"var_decl", p, ex(io, "", `var w io.Writer = env.stderr; cmd.Stderr = w`), sets(p, "Stderr")},
		{"conversion_type_literal", p, ex("", "", `cmd.Stdout = interface{ Write([]byte) (int, error) }(env.stdout)`), sets(p, "Stdout")},
		{"comma_ok_assertion", p, ex(io, "", `w, _ := env.stdout.(io.Writer); cmd.Stdout = w`), sets(p, "Stdout")},
		{"pointer_to_stream", p, ex("", "", `ptr := &env.stderr; cmd.Stderr = *ptr`), sets(p, "Stderr")},
		{"single_result_call", p, ex(io, "func zzW(env *cliEnv) io.Writer { return env.stderr }\n", `cmd.Stderr = zzW(env)`), sets(p, "Stderr")},
		{"named_result_bare_return", p, ex(io, "func zzW(env *cliEnv) (w io.Writer) { w = env.stdout; return }\n", `cmd.Stdout = zzW(env)`), sets(p, "Stdout")},
		{"param_flow", p, ex(io, "func zzSet(cmd *exec.Cmd, w io.Writer) { cmd.Stdout = w }\n", `zzSet(cmd, env.stdout)`), sets(p, "Stdout")},
		{"variadic_param_flow", p, ex(io, "func zzSet(cmd *exec.Cmd, ws ...io.Writer) { cmd.Stderr = ws[0] }\n", `zzSet(cmd, env.stderr)`), sets(p, "Stderr")},
		{"method_param_flow", p, ex(io, "type zzRunner struct{ cmd *exec.Cmd }\nfunc (r *zzRunner) set(w io.Writer) { r.cmd.Stderr = w }\n", `(&zzRunner{cmd: cmd}).set(env.stderr)`), sets(p, "Stderr")},
		{"field_keyed", p, ex(io, "type zzOut struct{ w io.Writer }\n", `o := zzOut{w: env.stdout}; cmd.Stdout = o.w`), sets(p, "Stdout")},
		{"field_positional", p, ex(io, "type zzOut struct{ w io.Writer }\n", `o := &zzOut{env.stderr}; cmd.Stderr = o.w`), sets(p, "Stderr")},
		{"field_assigned", p, ex(io, "type zzOut struct{ w io.Writer }\n", `var o zzOut; o.w = env.stdout; cmd.Stdout = o.w`), sets(p, "Stdout")},
		{"slice_element", p, ex(io, "", `ws := []io.Writer{env.stdout}; cmd.Stdout = ws[0]`), sets(p, "Stdout")},
		{"range_value", p, ex(io, "", `for _, w := range []io.Writer{env.stderr} { cmd.Stderr = w }`), sets(p, "Stderr")},
		{"inside_closure", p, ex("", "", `f := func() { w := env.stdout; cmd.Stdout = w }; f()`), sets(p, "Stdout")},
		{"composite_key_alias", p, ex("", "", `w := env.stderr; _ = (&exec.Cmd{Path: "git", Stderr: w}).Run()`), sets(p, "Stderr")},
		{"imported_wrapper_fail_closed", p, ex("\t\"bufio\"\n", "", `cmd.Stdout = bufio.NewWriter(env.stdout)`), sets(p, "Stdout")},
		{"main_alias_os_Stdout", processEntryFile, string(mainSrc) + "\nfunc zzProbe() { w := os.Stdout; cmd := exec.Command(\"git\"); cmd.Stdout = w; _ = cmd.Run() }\n", sets(processEntryFile, "Stdout")},
		{"main_param_flow_os_Stderr", processEntryFile, string(mainSrc) + "\nfunc zzSet(w interface{ Write([]byte) (int, error) }) { cmd := exec.Command(\"git\"); cmd.Stderr = w; _ = cmd.Run() }\nfunc zzCall() { zzSet(os.Stderr) }\n", sets(processEntryFile, "Stderr")},
		{"client_alias_named_stream_field", clientPath, "package client\nimport (\n\t\"io\"\n\t\"os/exec\"\n)\ntype zzT struct{ stdout io.Writer }\nfunc zzProbe(t *zzT) { w := t.stdout; cmd := exec.Command(\"git\"); cmd.Stdout = w; _ = cmd.Run() }\n", sets(clientPath, "Stdout")},
		// Round 2 (reviewer and security findings on TUI-24).
		{"type_switch_bound", p, ex(io, "", `switch w := interface{}(env.stdout).(type) { case io.Writer: cmd.Stdout = w }`), sets(p, "Stdout")},
		{"type_switch_default", p, ex(io, zzW, `var x zzW = env.stderr; switch w := x.(type) { default: cmd.Stderr = w }`), sets(p, "Stderr")},
		{"type_switch_imported_type_fail_closed", p, ex(io, "", `var x io.Writer = env.stderr; switch w := x.(type) { default: cmd.Stderr = w }`), p + " sets a child process's .Stderr from a value whose type this guard could not resolve"},
		{"type_switch_imported_outer_var", p, ex(io, "", `var x io.Writer = env.stdout; var o io.Writer; switch w := x.(type) { default: o = w }; cmd.Stdout = o`), p + " has a type switch on a value whose type this guard could not resolve"},
		{"type_switch_imported_no_binding", p, ex(io, "", `var x io.Reader; var o io.Writer; switch x.(type) { default: o = env.stdout }; cmd.Stdout = o`), p + " has a type switch on a value whose type this guard could not resolve"},
		{"type_switch_imported_call_wrap", p, ex(io+"\t\"bufio\"\n", "", `var x io.Writer = env.stdout; switch w := x.(type) { default: cmd.Stdout = bufio.NewWriter(w) }`), p + " has a type switch on a value whose type this guard could not resolve"},
		{"type_switch_imported_pointer", p, ex(io, "", `var x io.Writer = env.stdout; ptr := &cmd.Stdout; switch w := x.(type) { default: *ptr = w }`), p + " has a type switch on a value whose type this guard could not resolve"},
		{"method_expression", p, ex(io, "type zzRunner struct{ cmd *exec.Cmd }\nfunc (r *zzRunner) set(w io.Writer) { r.cmd.Stderr = w }\n", `(*zzRunner).set(&zzRunner{cmd: cmd}, env.stderr)`), sets(p, "Stderr")},
		{"builtin_copy", p, ex(io, "", `ws := make([]io.Writer, 1); copy(ws, []io.Writer{env.stdout}); cmd.Stdout = ws[0]`), sets(p, "Stdout")},
		{"generic_field_keyed", p, ex(io, zzW+"type zzBox[T any] struct{ v T }\n", `b := zzBox[zzW]{v: env.stdout}; cmd.Stdout = b.v`), sets(p, "Stdout")},
		{"generic_field_positional", p, ex(io, zzW+"type zzBox[T any] struct{ v T }\n", `b := zzBox[zzW]{env.stderr}; cmd.Stderr = b.v`), sets(p, "Stderr")},
		{"generic_method_sets_field", p, ex(io, zzW+"type zzBox[T any] struct{ v T }\nfunc (b *zzBox[T]) put(v T) { b.v = v }\n", `var b zzBox[zzW]; b.put(env.stdout); cmd.Stdout = b.v`), sets(p, "Stdout")},
		{"funclit_called_in_place", p, ex(io, "", `func(w io.Writer) { cmd.Stdout = w }(env.stdout)`), sets(p, "Stdout")},
		{"funclit_go", p, ex(io, "", `go func(w io.Writer) { cmd.Stderr = w }(env.stderr)`), sets(p, "Stderr")},
		{"funclit_defer", p, ex(io, "", `defer func(w io.Writer) { cmd.Stdout = w }(env.stdout)`), sets(p, "Stdout")},
		{"imported_multi_arg_alias", p, ex("\t\"text/tabwriter\"\n", "", `w := tabwriter.NewWriter(env.stdout, 0, 8, 1, ' ', 0); cmd.Stdout = w`), sets(p, "Stdout")},
		// Controls: buffers, pipes and local writers, which a child may be
		// given, and ordinary writes to the streams.
		{"buffer_allowed", p, ex("\t\"bytes\"\n", "", `var out bytes.Buffer; cmd.Stdout = &out`), ""},
		{"type_switch_local_type_allowed", p, ex("", zzW+"type zzBuf struct{}\nfunc (zzBuf) Write(b []byte) (int, error) { return len(b), nil }\n", `var x zzW = zzBuf{}; switch w := x.(type) { case zzBuf: cmd.Stdout = w }`), ""},
		{"local_writer_allowed", p, ex("", "type zzCap struct{ n int }\nfunc (c *zzCap) Write(b []byte) (int, error) { c.n += len(b); return len(b), nil }\n", `w := &zzCap{}; cmd.Stdout, cmd.Stderr = w, w`), ""},
		{"param_flow_buffer_allowed", p, ex(io+"\t\"bytes\"\n", "func zzSet(cmd *exec.Cmd, w io.Writer) { cmd.Stdout = w }\n", `var b bytes.Buffer; zzSet(cmd, &b)`), ""},
		{"pipe_allowed", p, ex(io, "", `pr, pw := io.Pipe(); _ = pr; cmd.Stdout = pw`), ""},
		{"pointer_write_buffer_allowed", p, ex("\t\"bytes\"\n", "", `var b bytes.Buffer; ptr := &cmd.Stderr; *ptr = &b`), ""},
		{"fprintf_error_is_not_a_stream", p, ex("\t\"fmt\"\n", "func zzE(env *cliEnv, errp *error) { _, err := fmt.Fprintf(env.stderr, \"x\"); *errp = err }\n", `var e error; zzE(env, &e); _ = e`), ""},
		{"writes_to_streams_allowed", p, ex("\t\"fmt\"\n", "", `_, _ = env.stdout.Write(nil); fmt.Fprintln(env.stderr, "x")`), ""},
	}
	runPlantedCases(t, "check 9 (TUI-24 F6)", cases)
}

// TestBusctlNeverPromptsTUI24FragmentWording is TUI-24 F7: check 2b's message
// names a terminal device or PROCESS STDIO path, because the device list
// covers fd 1 and fd 2 and /dev/char too (TUI-14). It used to say "stdin
// path". The fd 1 and /dev/char fragments below are reported with the new
// wording.
func TestBusctlNeverPromptsTUI24FragmentWording(t *testing.T) {
	frag := func(lit string) string {
		return fmt.Sprintf("zz_probe.go: string literal %q is a fragment of a terminal device or process stdio path", lit)
	}
	open := func(expr string) string {
		return "package main\nimport \"os\"\nfunc zzProbe() { _, _ = os.Open(" + expr + ") }\n"
	}
	cases := []plantedCase{
		{"dev_stdout_fragment", "zz_probe.go", open(`"/dev/std" + "out"`), frag("/dev/std")},
		{"dev_char_fragment", "zz_probe.go", open(`"/dev/ch" + "ar/5:0"`), frag("/dev/ch")},
	}
	runPlantedCases(t, "check 2b (TUI-24 F7)", cases)
}

// scanPlantedFiles is planter.scan for several planted files at once: each
// src is parsed as its path and replaces the walked file of that path, or is
// added. PLUGIN-72 needs two at once to plant a consumer declared in one file
// and called from another.
func scanPlantedFiles(t *testing.T, p noPromptPlanter, planted map[string]string) []string {
	t.Helper()
	paths := make([]string, 0, len(planted))
	for path := range planted {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	byRel := map[string]noPromptFile{}
	for _, path := range paths {
		f, err := parser.ParseFile(p.fset, path, planted[path], parser.SkipObjectResolution)
		if err != nil {
			t.Fatalf("parsing planted %s: %v", path, err)
		}
		rel := filepath.Clean(path)
		byRel[rel] = noPromptFile{path: path, rel: rel, isTest: strings.HasSuffix(path, "_test.go"), f: f}
	}
	var out []noPromptFile
	for _, nf := range p.files {
		if pf, ok := byRel[nf.rel]; ok {
			out = append(out, pf)
			delete(byRel, nf.rel)
			continue
		}
		out = append(out, nf)
	}
	for _, path := range paths {
		if pf, ok := byRel[filepath.Clean(path)]; ok {
			out = append(out, pf)
		}
	}
	var msgs []string
	scanNoPromptWith(out, p.fset, func(f string, a ...interface{}) { msgs = append(msgs, fmt.Sprintf(f, a...)) }, p.typed)
	return msgs
}

// TestBusctlNeverPromptsPLUGIN72HookStdin is PLUGIN-72: inbox.go may read the
// injected stdin, for `inbox --hook-context Stop` (and UserPromptSubmit since
// PLUGIN-74, through the same one call site), ONLY by passing env.stdin
// directly to readHookInput, a package-level function declared in inbox.go.
// The consumers are per file, so readHookInput is not a consumer anywhere
// else and inbox.go may not use readBodyStream or ParseInvite. A terminal
// branch never reads.
//
// PLUGIN-26 added the real readHookInput to inbox.go. Every case therefore
// plants inbox.go WITHOUT it (inboxBase: the real declaration renamed, the
// real call site given nil instead of env.stdin), so that a case declares
// readHookInput at most once in package main, where it chooses. Without
// this, the undeclared and declared-elsewhere cases resolve to the real
// same-file function and are legal, and the cases that plant a stand-in
// declaration are redeclarations that go/types reports and the scan ignores.
// The inbox_base_clean control shows the base itself reports nothing, so a
// message in any other case comes from what that case planted.
func TestBusctlNeverPromptsPLUGIN72HookStdin(t *testing.T) {
	inboxReal, err := os.ReadFile("inbox.go")
	if err != nil {
		t.Fatalf("reading inbox.go: %v", err)
	}
	inboxSrc := string(inboxReal)
	for _, r := range []struct{ old, new string }{
		{"func readHookInput(", "func zzRealReadHookInput("},
		{"readHookInput(env.stdin, env.stdinIsTTY, *event)", "zzRealReadHookInput(nil, false, *event)"},
	} {
		if n := strings.Count(inboxSrc, r.old); n != 1 {
			t.Fatalf("inbox.go has %d occurrence(s) of %q, want 1; update inboxBase in this test to match inbox.go", n, r.old)
		}
		inboxSrc = strings.Replace(inboxSrc, r.old, r.new, 1)
	}
	if strings.Contains(inboxSrc, "env.stdin") {
		t.Fatalf("inboxBase still references env.stdin; update this test to neutralise every real read in inbox.go")
	}
	inboxBase := inboxSrc
	sendSrc, err := os.ReadFile("send.go")
	if err != nil {
		t.Fatalf("reading send.go: %v", err)
	}
	const decl = "func readHookInput(r interface{ Read([]byte) (int, error) }) ([]byte, error) { return nil, nil }\n"
	inbox := func(extra string) string { return inboxBase + "\n" + extra + "\n" }
	send := func(extra string) string { return string(sendSrc) + "\n" + extra + "\n" }
	uses := func(path string) string { return path + " uses .stdin other than as a direct argument" }
	tty := func(path string) string { return path + ": a branch taken on stdinIsTTY reads stdin" }
	clientProbe := filepath.Join("..", "..", "client", "zz_probe.go")

	cases := []struct {
		name    string
		planted map[string]string
		want    string // "" = legal control: nothing may be reported
	}{
		// Legal: the base with no readHookInput at all, and the sanctioned
		// route, plain and after a terminal refusal.
		{"inbox_base_clean", map[string]string{"inbox.go": inboxBase}, ""},
		{"inbox_readHookInput_allowed", map[string]string{"inbox.go": inbox(decl +
			`func zzProbe(env *cliEnv) { _, _ = readHookInput(env.stdin) }`)}, ""},
		{"inbox_refuse_tty_then_read_allowed", map[string]string{"inbox.go": inbox(decl +
			`func zzProbe(env *cliEnv) error { if env.stdinIsTTY { return errors.New("refused") }; _, err := readHookInput(env.stdin); return err }`)}, ""},

		// inbox.go passing .stdin to anything other than readHookInput.
		{"inbox_readBodyStream", map[string]string{"inbox.go": inbox(
			`func zzProbe(ctx context.Context, env *cliEnv) { _, _ = readBodyStream(ctx, "op", env.stdin, "stdin") }`)}, uses("inbox.go")},
		{"inbox_ParseInvite", map[string]string{"inbox.go": inbox(
			`func zzProbe(env *cliEnv) { _, _ = client.ParseInvite(env.stdin) }`)}, uses("inbox.go")},
		{"inbox_accessor", map[string]string{"inbox.go": inbox(decl +
			`func zzProbe(env *cliEnv) interface{} { return env.stdin }`)}, uses("inbox.go")},
		{"inbox_alias_then_consumer", map[string]string{"inbox.go": inbox(decl +
			`func zzProbe(env *cliEnv) { r := env.stdin; _, _ = readHookInput(r) }`)}, uses("inbox.go")},
		{"inbox_method_named_readHookInput", map[string]string{"inbox.go": inbox(
			"type zzT struct{}\nfunc (zzT) readHookInput(r interface{}) {}\n" +
				`func zzProbe(env *cliEnv) { var t zzT; t.readHookInput(env.stdin) }`)}, uses("inbox.go")},
		{"inbox_local_closure_named_readHookInput", map[string]string{"inbox.go": inbox(
			`func zzProbe(env *cliEnv) { readHookInput := func(r interface{}) {}; readHookInput(env.stdin) }`)}, uses("inbox.go")},
		{"inbox_readHookInput_undeclared", map[string]string{"inbox.go": inbox(
			`func zzProbe(env *cliEnv) { readHookInput(env.stdin) }`)}, uses("inbox.go")},
		{"inbox_readHookInput_declared_in_other_file", map[string]string{
			"inbox.go":   inbox(`func zzProbe(env *cliEnv) { _, _ = readHookInput(env.stdin) }`),
			"zz_decl.go": "package main\n\n" + decl,
		}, uses("inbox.go")},
		// A //line directive must not make another file's declaration look
		// as if it were in inbox.go (security review, PLUGIN-72).
		{"inbox_readHookInput_declared_elsewhere_line_comment", map[string]string{
			"inbox.go":   inbox(`func zzProbe(env *cliEnv) { _, _ = readHookInput(env.stdin) }`),
			"zz_decl.go": "package main\n\n//line inbox.go:1\n" + decl,
		}, uses("inbox.go")},
		{"inbox_readHookInput_declared_elsewhere_line_block_comment", map[string]string{
			"inbox.go":   inbox(`func zzProbe(env *cliEnv) { _, _ = readHookInput(env.stdin) }`),
			"zz_decl.go": "package main\n\n/*line inbox.go:1:1*/" + decl,
		}, uses("inbox.go")},

		// readHookInput is a consumer in inbox.go only.
		{"send_readHookInput", map[string]string{"inbox.go": inboxBase, "send.go": send(decl +
			`func zzProbe(env *cliEnv) { _, _ = readHookInput(env.stdin) }`)}, uses("send.go")},
		{"send_ParseInvite_now_per_file", map[string]string{"send.go": send(
			`func zzProbe(env *cliEnv) { _, _ = client.ParseInvite(env.stdin) }`)}, uses("send.go")},

		// A .stdin read in any file outside stdinReaderFiles.
		// (client/ is not in check 5's scope and needs no case here: cliEnv
		// is in package main, which client/ cannot import, so a .stdin
		// selector there cannot be the injected reader. client/ reaching
		// the process stdin itself is check 4's os.Stdin rule, below.)
		{"other_file_readHookInput", map[string]string{"inbox.go": inboxBase, "zz_probe.go": "package main\n\n" + decl +
			`func zzProbe(env *cliEnv) { _, _ = readHookInput(env.stdin) }`}, "zz_probe.go references .stdin."},
		{"other_file_inbox_hook_go", map[string]string{"inbox.go": inboxBase, "inbox_hook.go": "package main\n\n" + decl +
			`func zzProbe(env *cliEnv) { _, _ = readHookInput(env.stdin) }`}, "inbox_hook.go references .stdin."},
		{"client_file_os_stdin", map[string]string{clientProbe: "package client\n\nimport \"os\"\n\n" + decl +
			`func zzProbe() { _, _ = readHookInput(os.Stdin) }`}, clientProbe + " references os.Stdin."},

		// A TTY branch never reads, even through the sanctioned consumer.
		{"inbox_tty_branch_reads", map[string]string{"inbox.go": inbox(decl +
			`func zzProbe(env *cliEnv) { if env.stdinIsTTY { _, _ = readHookInput(env.stdin) } }`)}, tty("inbox.go")},
		{"inbox_tty_else_branch_reads", map[string]string{"inbox.go": inbox(decl +
			`func zzProbe(env *cliEnv) { if env.stdinIsTTY { return } else { _, _ = readHookInput(env.stdin) } }`)}, tty("inbox.go")},
	}
	planter := newNoPromptPlanter(t)
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			msgs := scanPlantedFiles(t, planter, tc.planted)
			if tc.want != "" && !anyHasPrefix(msgs, tc.want) {
				t.Fatalf("planted violation was not reported by check 5/6 (PLUGIN-72); want a message starting %q, got %q", tc.want, msgs)
			}
			if tc.want == "" && len(msgs) != 0 {
				t.Fatalf("planted control should be legal, got %q", msgs)
			}
		})
	}
}
