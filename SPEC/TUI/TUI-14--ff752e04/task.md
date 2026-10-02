# TUI-14: GUARD follow-up — runtime-built os.Open/os.OpenFile device paths, and os/exec inheriting the terminal

| Field | Value |
| --- | --- |
| Public id | `ff752e04-1819-4469-9d65-92475745dacb` |
| Key | TUI-14 |
| Epic | [TUI](../epic.md) |
| Status | done |
| Priority | P3 |
| Component | CLI |
| Section | backlog |
| Tags | — |
| Created | 2026-10-01T22:06:53.326865+00:00 |
| Updated | 2026-10-02T06:29:16.726319+00:00 |
| Completed | 2026-10-02T06:29:01.924796+00:00 |

## Proof command

```sh
go test -race -run 'TestBusctlNeverPromptsBansRuntimePathsAndExecInherit' ./cmd/agent-busctl/... && echo TUI14_RUNTIMEPATH_EXECINHERIT_BANNED_OK
```

## Description

Follow-up from TUI-7/TUI-8/TUI-10 (security kind=response on all three, 2026-10-01, 61bd48db note (c)/(d); also carried on a5d796ad and a568fab2; TUI-10 documents this blind spot in the test doc comment but does not close it). cmd/agent-busctl/noprompt_guard_test.go check 2 (terminalDeviceStrings) matches only *ast.BasicLit string literals via strings.Contains, so: (c) a device path assembled at run time (concatenation, fmt.Sprintf, or any non-literal expression) bypasses it, and os.Open/os.OpenFile/syscall.Open are not policed at all regardless of how the path is built; (d) an os/exec-spawned child that inherits the parent process controlling terminal (no Stdin/Stdout/Stderr redirection on the *exec.Cmd) is not covered unless os.Stdin is named in the source, so a child process can still prompt on the inherited fd.

Fix: (1) extend the guard to report os.Open/os.OpenFile/syscall.Open calls whose path argument is not a provably-safe literal (any non-BasicLit argument, and any BasicLit matching terminalDeviceStrings), and any argument built by string concatenation or Sprintf that the checker cannot statically rule out; (2) report any os/exec Cmd construction that does not explicitly set Stdin to a non-terminal source (nil, an os.File opened from a non-terminal source, or a byte/string reader); leaving Stdin unset or set to os.Stdin routes to the terminal. Add mutation-style sub-tests per TUI-7/TUI-8 precedent for both shapes, each proven to fail TestBusctlNeverPrompts before the fix and pass after. Update the TUI-10 doc comment once the blind spot it documents is actually closed, so the comment keeps describing current blind spots and not stale ones.

GUARD file (noprompt_guard_test.go matches *guard*_test.go): security review is MANDATORY.

Invariant 7 (agent-busctl never prompts) governs this; read it in full.

RED/VACUOUS baseline observed by spec-keeper at filing (2026-10-01): go test -race -run (quoted below) ./cmd/agent-busctl/... is VACUOUS (test does not exist yet; proof-check.sh verdict=VACUOUS tests_run=0, empty_pkgs=1). Write the test as part of this task; if it lands under a different name, update proof_cmd via spec-keeper before completing.

---
AS SHIPPED 2026-10-02 (spec-keeper amendment, reviewer round-3 PASS condition #3): the shipped fix differs from the original ask above in three respects, each confirmed correct during review:
- A nil exec.Cmd.Stdin is LEGAL and is not reported: os/exec documents that "If Stdin is nil, the process reads from the null device" (GOROOT src/os/exec/exec.go:172), so leaving Stdin unset is not an inherited terminal. The original ask ("report any os/exec Cmd construction that does not explicitly set Stdin to a non-terminal source") is corrected by this.
- os.Open, os.OpenFile and os.ReadFile are NOT policed per call site, by design: the non-test calls in client/, send.go and ART-15's artifact*.go open run-time paths for legitimate reasons, and banning every non-literal os.Open would ban --body-file and the credential store. Instead, check 2b bans literal FRAGMENTS of a terminal/stdin device path (so a path assembled by concatenation, filepath.Join or Sprintf is caught before it reaches os.Open), and the remaining blind spots (run-time-built paths with no literal fragment, e.g. from an env var or a flag) are enumerated in TestBusctlNeverPrompts's doc comment rather than closed.
- Scope grew beyond the original ask to cover fd 1 and fd 2, following security round-1 R2 and round-2 R3/R4: check 4a confines os.Stdout and os.Stderr references to main.go (same as os.Stdin); check 9 bars a child process's .Stdout/.Stderr from being set directly to a process stream (os.Stdout/os.Stderr/env.stdout/env.stderr), and separately bans syscall.SysProcAttr's Setctty, Foreground and Ctty fields plus exec.Cmd.ExtraFiles (controlling-terminal and extra-descriptor handoff).

Shipped as a combined change with TUI-12 and TUI-13 in one file, cmd/agent-busctl/noprompt_guard_test.go, reviewed through three rounds (reviewer: CHANGES-REQUESTED, CHANGES-REQUIRED, PASS; security: CHANGES-REQUIRED, CHANGES-REQUIRED, PASS). Not yet committed to main as of this amendment (code-complete, awaiting integrator); do not read this task as describing live production behaviour until a commit_sha is recorded against it.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **follow-up of** [TUI-7](../TUI-7--61bd48db/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ART-15](../../ART/ART-15--b88c1c59/task.md) — ART-15: Artifact CLI/API/watch observability (done)
- [TUI-10](../TUI-10--a568fab2/task.md) — TUI-10: doc follow-up — no-prompt guard comment must state the concatenated-path blind sp… (done)
- [TUI-12](../TUI-12--b216b490/task.md) — TUI-12: GUARD follow-up — ban syscall.Pread/Exec/ForkExec/Splice/Tee/Sendfile/Open on fd 0 (done)
- [TUI-13](../TUI-13--87bb8d54/task.md) — TUI-13: GUARD follow-up — ban unsafe.Pointer / reflect.FieldByName bypass of check 5 (std… (done)
- [TUI-7](../TUI-7--61bd48db/task.md) — TUI-7: GUARD follow-up — TestBusctlNeverPrompts must ban syscall.Read/Dup/Dup2/Dup3 (toda… (done)
- [TUI-8](../TUI-8--a5d796ad/task.md) — TUI-8: GUARD follow-up — exempt send.go's .stdin bool field by receiver TYPE (bodySource)… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [TUI-24](../TUI-24--b8e3f669/task.md) — TUI-24: GUARD follow-ups (F2/F5/F6/F7) — module-internal scope, /dev/input, type-based ch… (done)
- [TUI-25](../TUI-25--1b487f23/task.md) — TUI-25: client/artifact/gitadapter should Setsid, not Setpgid, so git has no controlling… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
