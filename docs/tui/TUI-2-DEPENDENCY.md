# TUI-2 dependency evidence — RULED

This is the evidence pack for TUI-2 ("DECIDE the TUI rendering dependency"). **RULED 2026-10-01** by
the operator via AskUserQuestion: option 3, `bubbletea` + `lipgloss` (NOT this pack's own
recommendation of option 1, `golang.org/x/term` alone — see the "Operator question" section below).
The ruling is recorded in `DECISIONS.md` ("2026-10-01 — TUI-2: rendering dependency — bubbletea +
lipgloss"), proof `bash scripts/doc-check.sh section DECISIONS.md '## 2026-10-01 — TUI-2: rendering
dependency — bubbletea + lipgloss' …`. No code, `go.mod` or `go.sum` in the repo has been touched by
this ruling — that is implementation work for a follow-up task, not this decision. All measurements
below were taken in a throwaway module under
`/tmp/claude-1000/.../scratchpad/tui2/{term,tcell,bubbletea}`, never in this repo's `go.mod`.

Method, stated once: for each candidate, `go mod init x`, then `go get <module>@<version>` (starting
from `@latest`, falling back to the newest version compatible with `go 1.19` when `@latest` failed to
build), then `go build ./...` against a minimal real usage (not just an empty `import`), `go vet
./...`, `go list -m all`, `go list -deps .`, and `go mod why -m <module>` for every module in the
graph that `go list -deps` did not show as actually compiled. The ambient toolchain is `go1.19.4`
(`go version`), matching `go.mod`'s `go 1.19` line and the Dockerfile's
`FROM golang:1.19.4-alpine@sha256:86d32cc0...` builder stage exactly (`Dockerfile:15`). Network access
to `proxy.golang.org` was available throughout — no number below is a guess.

## Option (a): stdlib only

No module to version. Nothing to `go get`.

**Minimum Go version:** whatever `os`/`io`/`bufio`/ANSI-escape code needs — no floor beyond `go.mod`'s
current `go 1.19`.

**Transitive module count:** 0.

**Crypto packages pulled in:** none.

**Container build impact:** none — this is the status quo. The Dockerfile's builder stage copies
`go.mod` only, "no go.sum: the module has zero third-party dependencies today ... nothing to
download" (`Dockerfile:20-25`), and that sentence stays true.

**Verified: can stdlib alone do raw mode on Linux?**

The claim in the TUI-2 task description is carefully worded: "raw-mode terminal handling on POSIX
needs `golang.org/x/term` **or syscall work**" — it already allows for hand-rolled syscalls, not just
`x/term`. I verified the "syscall work" half directly, because the summary line I was asked to check
("stdlib alone cannot do raw mode on Linux without syscall/x/sys") is easy to misread as "you need a
non-stdlib package," which is false.

- The standard-library `syscall` package (not `golang.org/x/sys`) ships `syscall.Termios`,
  `syscall.TCGETS`, `syscall.TCSETS` and `syscall.SYS_IOCTL` for `linux/amd64`
  (`$(go env GOROOT)/src/syscall/ztypes_linux_amd64.go:716-717`, `types_linux.go:437-438`).
- A 17-line program using only `syscall`, `os` and `unsafe` — no import outside stdlib — compiles and
  runs under `go1.19.4`:
  ```go
  fd := int(os.Stdin.Fd())
  var term syscall.Termios
  _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TCGETS),
      uintptr(unsafe.Pointer(&term)))
  ```
  Run via `go run /tmp/rawmode_check.go`: exit 0, output `ioctl TCGETS errno: inappropriate ioctl for
  device` — the ENOTTY-class errno is expected because stdin in that shell was not a tty; the call
  reached the kernel and returned, proving the syscall path itself works with zero third-party
  imports.

**Verdict: the claim as commonly stated is imprecise, but the underlying worry is real.** You do NOT
strictly need a third-party module (`golang.org/x/term` or `golang.org/x/sys`) to flip a Linux
terminal into raw mode — the stdlib `syscall` package has the needed `Termios` struct and `ioctl`
numbers. What you cannot do is reach raw mode through any HIGH-LEVEL stdlib API (`os`, `io`,
`bufio`) — there is no `os.MakeRaw`. "Stdlib only" really means "stdlib `syscall` package, hand-rolled,
per-GOOS": the `Termios` layout and the `TCGETS`/`TCSETS` ioctl numbers are platform-specific
(`ztypes_linux_amd64.go` vs `ztypes_linux_arm.go` vs `ztypes_linux_ppc64.go` define different
constants; a Darwin or BSD target would need yet another set, and the `syscall` package does not
cover every GOOS/GOARCH combination x/sys does). Picking this option means the project owns that
per-platform table and its maintenance, which is exactly what `golang.org/x/term` exists to not
reinvent — the Go team itself treats `syscall` as effectively frozen and steers new code at
`golang.org/x/sys/unix`.

## Option (b): `golang.org/x/term` only, hand-rolled layout

**`@latest` attempt (recorded, not used):** `go get golang.org/x/term@latest` resolved
`golang.org/x/term v0.46.0` + `golang.org/x/sys v0.48.0`, then failed:
```
golang.org/x/term imports
	golang.org/x/sys/unix imports
	slices: package slices is not in GOROOT (/usr/local/go/src/slices)
```
`slices` entered GOROOT in Go 1.21; `@latest` needs a newer toolchain than our `go 1.19`.

**Version actually usable under go1.19.4** (found by bisecting the module's own tagged `go.mod`
directives via the proxy's `@v/<version>.mod` endpoint): **`golang.org/x/term v0.28.0`**, `go.mod`
directive `go 1.18`, pulling **`golang.org/x/sys v0.29.0`** (`go 1.18`). `v0.30.0` is the first
version to bump to `go 1.23.0`, so `v0.28.0` is the newest usable one. Built and ran a real
`term.MakeRaw`/`term.IsTerminal` call against it — `go build ./...` exit 0, `go vet ./...` exit 0.

**Minimum Go version:** `go 1.18` (both `x/term@v0.28.0` and `x/sys@v0.29.0`) — satisfied by our
`go 1.19` with no bump and no change to the Dockerfile's `golang:1.19.4-alpine` builder.

**Transitive module count:** `go list -m all | wc -l` = **3** (the main module `x`, plus
`golang.org/x/sys`, plus `golang.org/x/term`) — i.e. **2 third-party modules**. No graph-pruning noise
here; every entry in `go list -m all` is also in `go list -deps .`.

**Crypto packages pulled in:** none — `go list -m all | grep -i crypto` returns nothing for this
option.

**Container build impact:** a `go.sum` appears for the first time (currently there is none — see
Dockerfile comment above). Per the Dockerfile's own forward-looking note (`Dockerfile:21-24`),
`go.sum` must be `COPY`'d into the builder stage ahead of the `client/`/`cmd/`/`internal/` copies, or
the layer-cache ordering the comment describes breaks. The builder stage would then need to reach a
Go module proxy (`proxy.golang.org` by default, or a pinned private proxy) during `docker build`
unless a `vendor/` tree is checked in — today's build needs **no** network access at all (`Dockerfile`
comment: "nothing to download"), so this is a real, not cosmetic, change to the build's trust/network
surface. No vendoring is used today (`vendor/` absent) and nothing here requires introducing it.

## Option (c): tcell

**`@latest` attempt:** `go get github.com/gdamore/tcell/v2@latest` resolved `v2.13.10`, then failed on
two separate Go-1.21+ stdlib packages:
```
github.com/gdamore/tcell/v2 imports
	maps: package maps is not in GOROOT (/usr/local/go/src/maps)
github.com/gdamore/tcell/v2 imports
	golang.org/x/sys/unix imports
	slices: package slices is not in GOROOT (/usr/local/go/src/slices)
```
Checking tagged `go.mod` directives by hand: `v2.9.0`+ declare `go 1.23.0`/`go 1.24.0`.
**`v2.8.0`** is the newest tag declaring `go 1.12`. Pinned to it, `go get
github.com/gdamore/tcell/v2@v2.8.0` resolved cleanly with no stdlib-version error, and a real
`tcell.NewScreen` usage built: `go build ./...` exit 0, `go vet ./...` exit 0.

**Minimum Go version:** the binding constraint is the transitive `golang.org/x/sys v0.29.0` /
`golang.org/x/term v0.28.0` (both `go 1.18`) — same floor as option (b), satisfied by `go 1.19`.

**Transitive module count — two numbers, and the gap matters:**
- `go list -m all | wc -l` = **18** (raw module-graph size, main module included).
- `go list -deps .` against a program that actually imports `tcell` shows only **8 third-party
  packages/modules actually compiled in**: `github.com/gdamore/encoding`,
  `github.com/gdamore/tcell/v2` (+ its `terminfo/*` subpackages, same module),
  `github.com/lucasb-eyer/go-colorful`, `github.com/mattn/go-runewidth`, `github.com/rivo/uniseg`,
  `golang.org/x/sys`, `golang.org/x/term`, `golang.org/x/text`.
- The other 9 modules in the raw count — `golang.org/x/tools`, `golang.org/x/telemetry`,
  `github.com/yuin/goldmark`, `github.com/google/go-cmp`, `golang.org/x/mod`, `golang.org/x/net`,
  `golang.org/x/sync`, `golang.org/x/crypto`, `golang.org/x/xerrors` — are present only because
  `golang.org/x/text@v0.21.0`'s own `go.mod` lists `golang.org/x/tools` as a direct (non-indirect,
  non-test) requirement for its own code-generation tooling, and MVS pulls that module's full
  transitive graph in too. Confirmed with `go mod why -m golang.org/x/tools` etc.: **"main module does
  not need module golang.org/x/tools"** for every one of the 9. `go mod tidy` does not remove them
  from `go list -m all` (it only prunes `go.mod`'s own `require` block to the 7 indirect entries that
  are actually used) — they stay in the module graph but never compile into the binary.
- **`golang.org/x/crypto v0.23.0` is one of those 9 graph-only, never-compiled entries** — see the
  crypto note below.

So: **"2" is the honest transitive-dependency number for options (b)/(c) combined** at the package
level actually linked (tcell adds 6 more real packages on top of what x/term alone needs: gdamore's
two, go-colorful, go-runewidth, uniseg, x/text), but the raw `go list -m all` figure the task asked me
to report literally is **18**, and a reviewer who only runs that one command and does not also check
`go mod why` will overstate this option's dependency weight by more than 2x.

**Crypto packages pulled in:** `golang.org/x/crypto v0.23.0` appears in `go list -m all`, but **it is
not compiled into the binary** — `go mod why -m golang.org/x/crypto` returns "main module does not
need module golang.org/x/crypto", and it does not appear in `go list -deps .`. It arrives purely as a
graph neighbor of `x/text`'s tooling dependency chain (same mechanism as the previous paragraph), not
as something tcell or any of its real packages import. Flagging it anyway because invariant 9 says any
library that pulls a crypto package into the tree needs a second look, and "it's in `go.mod`'s
dependency graph" is the kind of surface area a careless audit would flag — worth being precise that
it never reaches the binary.

**Container build impact:** same shape as (b) — first `go.sum`, first network-dependent (or
vendored) builder stage — plus a materially larger `go.sum` (18 entries vs. 3) even though only 9 of
those 18 modules' code ends up in the binary.

## Option (d): bubbletea + lipgloss

**`@latest` attempt:** `go get github.com/charmbracelet/bubbletea@latest` resolved `v1.3.10`, same
failure shape as the other two:
```
github.com/charmbracelet/bubbletea imports
	github.com/charmbracelet/x/term imports
	golang.org/x/sys/unix imports
	slices: package slices is not in GOROOT (/usr/local/go/src/slices)
```
Checking tags: `v1.0.0`, `v1.1.0`, `v1.2.0` all declare `go 1.18`, but the transitive `x/sys` version
they resolve to matters more than the headline module's own directive. **`v1.0.0`** resolved cleanly
with `golang.org/x/sys v0.24.0` (old enough), pulling lipgloss `v0.13.0` as a transitive requirement.
Built a real `tea.Model`/`lipgloss.NewStyle().Render(...)` program: `go build ./...` exit 0, `go vet
./...` exit 0.

**Reviewer correction (2026-10-01), applied by spec-keeper: `v1.0.0` is not the newest
go1.19-compatible tag.** The original pass stopped at `v1.0.0` without checking later tags; the
reviewer measured `v1.1.0`, `v1.2.0`, `v1.2.4` and `v1.3.0` directly and all four also build and
`go vet` clean on `go1.19.4`, with no `go.mod`/Dockerfile Go-version change. `v1.3.0` resolves
**`golang.org/x/sys v0.29.0`** and pulls **`lipgloss v1.0.0`** as its transitive requirement; every
compiled module in that set declares `go.mod` `go <=1.18`. This is the pin this document and
`DECISIONS.md` now use: **`bubbletea v1.3.0` + `lipgloss v1.0.0` + `golang.org/x/sys v0.29.0`** — a
*verified* go1.19-compatible pair, not asserted to be the newest one possible (later tags were not
tested).

**Minimum Go version:** `go 1.18` across the pinned set (`bubbletea@v1.3.0`, `lipgloss@v1.0.0`,
`golang.org/x/sys@v0.29.0` all declare `go 1.18` or lower) — satisfied by `go 1.19`, no bump needed,
same as (b)/(c).

**Transitive module count — re-measured by spec-keeper in a scratch module on go1.19.4, at the
`v1.3.0`/`v1.0.0` pin (`go get github.com/charmbracelet/bubbletea@v1.3.0` against the same
`tea.Model`/`lipgloss.NewStyle` program as above):**
- `go list -m all | wc -l` = **22** after `go mod tidy` (main module plus 21 third-party modules in
  the graph — fewer than the `v1.0.0` pin's 26, because `v1.3.0` drops `golang.org/x/text`'s
  `v0.21.0`-era dependents from the direct graph; see below).
- `go list -deps -f '{{with .Module}}{{.Path}}{{end}}' .` (deduplicated, excluding stdlib and the
  main module) shows **14 third-party modules actually compiled** for `linux/amd64`:
  `aymanbagabas/go-osc52/v2`, `charmbracelet/bubbletea`, `charmbracelet/lipgloss`,
  `charmbracelet/x/ansi`, `charmbracelet/x/term`, `lucasb-eyer/go-colorful`, `mattn/go-isatty`,
  `mattn/go-runewidth`, `muesli/ansi`, `muesli/cancelreader`, `muesli/termenv`, `rivo/uniseg`,
  `golang.org/x/sync`, `golang.org/x/sys`.
- Two modules (`erikgeiser/coninput`, `mattn/go-localereader`) are in `go.mod` and reachable from
  `bubbletea`'s source per `go mod why -m`, but are excluded from the `linux/amd64` build by their
  own build-tag guards (confirmed: both show a direct `x -> bubbletea -> <module>` import path via
  `go mod why`, yet neither appears in `go list -deps` for this `GOOS`/`GOARCH`) — so they inflate
  the raw graph without compiling in, the same shape as the golden-file-tooling noise below.
- The remaining graph-only modules — `aymanbagabas/go-udiff`, `charmbracelet/x/exp/golden`,
  `golang.org/x/mod`, `golang.org/x/text`, `golang.org/x/tools` — trace to the same pattern as
  tcell: `lipgloss@v1.0.0`'s own `go.mod` lists `github.com/aymanbagabas/go-udiff` and
  `github.com/charmbracelet/x/exp/golden` as DIRECT (non-indirect) requires for its own test
  golden-file tooling, and `golang.org/x/text` is pulled in only by `mattn/go-localereader` (itself
  not compiled on linux); `go mod why -m` confirms each as "main module does not need" except the
  `x/text` chain through the non-compiled `go-localereader`.
- **14 real modules is still the largest of the three candidates** — 1.75x tcell's 8 and far beyond
  x/term's 2 — because bubbletea pulls a full input/ANSI/terminfo/color stack (`termenv`,
  `go-colorful`, `go-runewidth`, `uniseg`, `cancelreader`, `ansi`, OSC52 clipboard support via
  `go-osc52`) that tcell mostly reimplements internally in fewer modules, and lipgloss adds its own
  styling layer on top. (The `v1.0.0` pin's count was 17 against a larger 26-module raw graph; at
  `v1.3.0` three previously-compiled modules — `charmbracelet/x/input`, `erikgeiser/coninput`,
  `xo/terminfo` — are gone or no longer compiled in on `linux/amd64`, net 14.)

**Crypto packages pulled in:** none, in either the raw graph or the actually-compiled set —
`go list -m all | grep -i crypto` returns nothing for this option.

**Container build impact:** same first-`go.sum`/first-network-builder-stage change as (b)/(c), with
the largest `go.sum` of the three (22 entries at this pin, 14 of them load-bearing).

## Cross-option summary

| | (a) stdlib | (b) x/term | (c) tcell | (d) bubbletea+lipgloss |
|---|---|---|---|---|
| Exact module(s), pinned version | — | `golang.org/x/term v0.28.0` | `github.com/gdamore/tcell/v2 v2.8.0` | `github.com/charmbracelet/bubbletea v1.3.0` + `github.com/charmbracelet/lipgloss v1.0.0` |
| `@latest` buildable on go1.19.4? | n/a | No (`v0.46.0` needs go1.21+, `slices`) | No (`v2.13.10` needs go1.23/24+, `maps`+`slices`) | No (`v1.3.10` needs go1.21+ via transitive `x/sys`, `slices`) |
| A verified go1.19-compatible version (not asserted newest) | n/a | v0.28.0 (go.mod `go 1.18`) | v2.8.0 (go.mod `go 1.12`) | v1.3.0 + lipgloss v1.0.0 (go.mod `go 1.18`; v1.1.0/v1.2.x also verified buildable) |
| Min Go version of pinned set | go1.19 (unchanged) | go1.18 | go1.18 | go1.18 |
| `go list -m all \| wc -l` (raw) | 0 | 3 | 18 | 22 |
| Actually-compiled 3rd-party modules (`go list -deps`) | 0 | 2 | 8 | 14 |
| Crypto package reaches the binary? | no | no | no (x/crypto present in graph, never compiled — `go mod why` confirms) | no |
| First `go.sum` / network builder stage? | no (status quo) | yes | yes | yes |
| Raw-mode without a 3rd-party module? | yes, via stdlib `syscall` (verified, hand-rolled per-GOOS) | n/a (this IS the 3rd-party module) | n/a | n/a |

## Recommendation

**Option (b), `golang.org/x/term` pinned to `v0.28.0`, is the smallest correct change that answers
TUI-2.** It is Go-team-maintained (not a community framework), adds exactly 2 modules to the build
(verified, not 18 or 26), pulls no crypto, needs no `go.mod`/Dockerfile Go-version bump, and gives up
nothing option (a) actually offers — stdlib's own raw-mode path still requires hand-rolling and
maintaining `Termios`/`TCGETS`/`TCSETS` per GOOS/GOARCH, which is precisely the portability work
`x/term` already carries. The real cost is accepting the project's first `go.sum` and the first
builder stage that needs proxy reachability (or vendoring) during `docker build` — that cost is paid
once regardless of which non-stdlib option is picked, so it is not a reason to prefer tcell or
bubbletea over x/term.

tcell is the fallback if TUI-4/TUI-5's actual screen model (multi-pane, scrolling, mouse, synchronized
redraw) turns out to need more than hand-rolled ANSI over `x/term` can comfortably give — 8 real
modules is still notably smaller than bubbletea's 14 (at the `v1.3.0` pin), and tcell owns its own
input/color/terminfo stack rather than depending on a further half-dozen small modules bubbletea
assembles. I would not recommend starting there without first trying (b); the TUI-4 proof requirement
("separate the VIEW MODEL from the rendering... the model is a pure function from bus state") doesn't
obviously need a full-screen-buffer library.

bubbletea+lipgloss is hardest to justify on dependency-count grounds alone (14 real modules at the
`v1.3.0` pin, the largest of the three) — the case for it is development speed/ergonomics (the
Elm-architecture `Model`/`Update`/`View` pattern, which several agents already know), not dependency
weight. If the operator cares about minimizing the standing dependency surface (invariant 8's stated
preference) over development speed, this is the option to rule out first, not last.

## Operator question — RULED: option 3

**Which rendering dependency should TUI-2's `DECISIONS.md` entry name?**

1. **`golang.org/x/term` only, hand-rolled layout** (my recommendation) — smallest footprint (2
   modules), Go-team-maintained, but the TUI's own code owns panel layout, scrolling and redraw
   diffing by hand.
2. **`tcell`** — a real screen/cell-buffer abstraction (8 modules) if TUI-4/TUI-5's monitor+chat panes
   need more than raw ANSI writes to stay maintainable.
3. **`bubbletea` + `lipgloss`** — richest ergonomics and the pattern some agents already know, at the
   largest dependency cost (14 modules at the pin below) of the three real candidates. **RULED,
   2026-10-01** — the operator's ruling was the verbatim choice of this option, not a stated
   reason; the case above (development speed, the familiar Elm-architecture pattern, against
   minimising the dependency count) is this evidence pack's case for option 3, not the operator's
   own words. Pinned (re-pinned 2026-10-01 after reviewer CHANGES-REQUESTED; the orchestrator rules
   the library, not the version) to **`bubbletea v1.3.0` + `lipgloss v1.0.0`** — a *verified*
   go1.19-compatible pair (v1.1.0/v1.2.x were also confirmed to build; later tags were not tested,
   so this is not asserted to be the newest possible).
4. **Stdlib only, no module at all** — keeps the zero-dependency status quo and the Dockerfile's
   "nothing to download" property, at the cost of hand-rolling and maintaining a per-GOOS/per-arch
   `ioctl`/`Termios` table inside this repo instead of depending on one upstream package that already
   does it.
