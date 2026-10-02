# TUI-24: GUARD follow-ups (F2/F5/F6/F7) — module-internal scope, /dev/input, type-based check 9, fd-wording

| Field | Value |
| --- | --- |
| Public id | `b8e3f669-fe79-4b5b-af84-3de66681c413` |
| Key | TUI-24 |
| Epic | [TUI](../epic.md) |
| Status | done |
| Priority | P3 |
| Component | CLI |
| Section | backlog |
| Tags | — |
| Created | 2026-10-02T06:14:43.180327+00:00 |
| Updated | 2026-10-02T22:32:19.271857+00:00 |
| Completed | 2026-10-02T22:32:19.271839+00:00 |

## Proof command

```sh
bash scripts/proof-check.sh 'go test -race -run "^TestBusctlNeverPromptsTUI24" ./cmd/agent-busctl'
```

## Description

Four follow-ups from the TUI-12/13/14 security/reviewer gates (ff752e04 notes), grouped into one task because each is a small, independent correction to the same guard file, cmd/agent-busctl/noprompt_guard_test.go, with no shared code path.

F2 (security round 1, F2): the guard walks only noPromptRoots() (cmd/agent-busctl and client/); terminalImport exempts every github.com/dodgymike/agent-bus/* import with the comment "its own guards cover it" (noprompt_guard_test.go:815), but no other module-internal package (e.g. internal/x) has such a guard. Probed: a new internal/x package that reads os.Stdin, imported by agent-busctl, passes TestBusctlNeverPrompts today. Fix: either walk the transitive closure of this module's internal imports, or report any non-test import of this module outside client/... as a design change needing review (same treatment as a third-party import), and drop the "its own guards cover it" exemption text to match.

F5 (security round 3): the obfuscation-only blind-spot list (doc comment, "What it does not see") does not mention /dev/input/event* (raw keyboard input). Security's note: list it rather than ban it — it needs root or the input group, same documented-not-chased treatment as the other obfuscation shapes (shadowed nil/bytes, reflect Field method value, Recvfrom on fd 0, Mknod).

F6 (security round 2/3, F6): check 9 is selector/name-based, so six shapes that keep the *os.File dynamic type underneath a child's .Stdout/.Stderr pass unreported and are instead documented as blind spots: conversion io.Writer(env.stderr), type assertion env.stdout.(io.Writer), *(&env.stderr), pointer write p := &cmd.Stderr; *p = env.stderr, plus the two already-listed alias and tuple shapes. Make check 9 type-based via go/types (the same technique check 5/isStdinBoolField already uses for the stdinBoolFields exemption): resolve the assigned expression's type and flag any *os.File or env.stdout/env.stderr-typed value reaching a child's Stdout/Stderr field, closing these shapes instead of listing them.

F7 (security round 3, cosmetic, explicitly "fold into F6"): the terminalDeviceStrings header comment's check-2b cross-reference and the check-2b message/comment (terminalPathFragment doc comment at :230, the report string at :653 and the plantedCase helper at :1141) still say "terminal device or stdin path", even though the device list and check 2 now also cover fd 1/fd 2 and /dev/char (TUI-14). Update the wording in the same pass as F6 since both touch check 2b's documentation.

Invariant 7 governs the whole guard (CLI never prompts); read it in full before touching any of the four.

GUARD file (noprompt_guard_test.go matches *guard*_test.go): security review is MANDATORY regardless of how small any individual fix looks.

RED/VACUOUS baseline observed by spec-keeper at filing (2026-10-02), against worktree agent-aee599bf83b24742e (TUI-12/13/14 code, not yet committed to main): `go test -race -run '^TestBusctlNeverPromptsTUI24ModuleScopeAndWording$' ./cmd/agent-busctl/...` — proof-check.sh verdict=VACUOUS tests_run=0 empty_pkgs=1 (test does not exist yet; this is a placeholder name — the implementer should add table-driven mutation tests per F2/F5/F6/F7, naming them as fits the existing TestBusctlNeverPrompts* convention, and update proof_cmd via spec-keeper before completing if the name differs). F2's exemption-text baseline: `grep -n "its own guards cover it" cmd/agent-busctl/noprompt_guard_test.go` currently matches line 815 and must change if F2 removes the exemption. F5's baseline: `grep -n "dev/input" cmd/agent-busctl/noprompt_guard_test.go` currently matches nothing.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **follow-up of** [TUI-12](../TUI-12--b216b490/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [TUI-12](../TUI-12--b216b490/task.md) — TUI-12: GUARD follow-up — ban syscall.Pread/Exec/ForkExec/Splice/Tee/Sendfile/Open on fd 0 (done)
- [TUI-14](../TUI-14--ff752e04/task.md) — TUI-14: GUARD follow-up — runtime-built os.Open/os.OpenFile device paths, and os/exec inh… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
