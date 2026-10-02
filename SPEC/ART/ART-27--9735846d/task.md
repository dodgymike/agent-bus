# ART-27: replace GIT_NO_LAZY_FETCH-alone version gate with a behaviour probe; fix PROTOCOL.md 15.1 backport wording

| Field | Value |
| --- | --- |
| Public id | `9735846d-c99e-4b4f-945a-ad4732475ece` |
| Key | ART-27 |
| Epic | [ART](../epic.md) |
| Status | todo |
| Priority | P3 |
| Component | artifact |
| Section | backlog |
| Tags | — |
| Created | 2026-10-02T06:17:04.541570+00:00 |
| Updated | 2026-10-02T06:17:04.541570+00:00 |
| Completed | — |

## Proof command

```sh
grep -n "distribution backports vary" PROTOCOL.md && go test -race -count=100 -run '^TestGitAdapterLazyFetchBlocked$/GIT_NO_LAZY_FETCH_alone_blocks$' ./client/artifact/gitadapter/ && echo ART27_BEHAVIOURPROBE_OK
```

## Description

Follow-up from ART-23 (reviewer kind=response note on 05583716, non-blocking (1)/(2); security round-1 L1). client/artifact/gitadapter/lazyfetch_internal_test.go's case (a) (GIT_NO_LAZY_FETCH_alone_blocks) gates on `git version` being >= 2.45.1 and t.Skip()s otherwise, on the theory that upstream git before 2.45.1 silently ignores GIT_NO_LAZY_FETCH. On this box (Ubuntu, git 2.43.0) that makes case (a) SKIPPED and therefore VACUOUS -- but Ubuntu backports GIT_NO_LAZY_FETCH support into its 2.43.0 package, so the feature actually works here; feature-runner confirmed this by lowering the gate in a scratch overlay, where case (a) passed 100/100 runs against this box's real git binary. The version-number gate is therefore wrong on any distribution that backports the fix, and undersells what the test could prove.

Fix (1): replace the `git version` number comparison with a BEHAVIOUR probe -- run a minimal, fast fixture that would lazy-fetch with GIT_NO_LAZY_FETCH=1 set and no other control, and skip only if that probe itself shows the env var has no effect (i.e. detect the absence of the feature, not the absence of a version number). This makes case (a) live on this box today, and on any other distribution build that carries the same backport, while still skipping honestly on a git that truly lacks it.

Fix (2): PROTOCOL.md section 15.1 is stale in two places, both from before ART-23 landed:
  - Lines ~1591-1596 ("What stops execution and mutation"), present wording: "...That run removed the three together, so it does not show that `GIT_NO_LAZY_FETCH` or the transport keys block the fetch alone." ART-23's case (b) now DOES show the per-transport keys (`protocol.<name>.allow=never`) block the fetch alone (with the generic `protocol.allow=never` and `GIT_NO_LAZY_FETCH` both removed). Update this sentence to say so, citing the new test.
  - Line 1631 ("The other two are extra layers: git releases before 2.45.1 ignore `GIT_NO_LAZY_FETCH`...") and line 1667 ("...Tested with git 2.43. git releases before 2.45.1 ignore `GIT_NO_LAZY_FETCH`; the partial-clone refusal still applies."): both say flatly "ignore" below 2.45.1. Per the ART-23 reviewer/security notes, this is upstream git's behaviour; a distribution can and does backport the fix (Ubuntu 2.43.0-1ubuntu7.3 on this box honours GIT_NO_LAZY_FETCH despite being nominally pre-2.45.1). Reword both to: "upstream git before 2.45.1 ignores `GIT_NO_LAZY_FETCH`; distribution backports vary."

Invariant 7 (client correctness) governs the test change; this is a product-test + doc task, not a GUARD or CONTROL-PLANE file, so the roster security carve-out applies UNLESS the behaviour-probe fixture itself resembles a guard (judge by content, not filename, when implementing).

RED/VACUOUS baseline observed by spec-keeper at filing (2026-10-02): the version-gate wording `grep -n "before 2.45.1" PROTOCOL.md` currently matches lines 1631 and 1667, both with the unqualified "ignore" wording this task must replace with "upstream... distribution backports vary"; `grep -n "distribution backports vary" PROTOCOL.md` currently matches nothing (exit 1) and must match after the fix.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **follow-up of** [ART-23](../ART-23--05583716/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ART-23](../ART-23--05583716/task.md) — ART-23: white-box test proving GIT_NO_LAZY_FETCH and protocol.allow=never each independen… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ART-23](../ART-23--05583716/task.md) — ART-23: white-box test proving GIT_NO_LAZY_FETCH and protocol.allow=never each independen… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
