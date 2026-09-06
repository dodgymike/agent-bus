# Audit AGENTS.md vs CLAUDE.md drift and fix the sync mechanism, not just the text

| Field | Value |
| --- | --- |
| Public id | `6a5ece85-5006-4f86-9c61-a33f15a069dc` |
| Key | _(null in the export)_ |
| Epic | [PROCESS](../epic.md) |
| Status | in_progress |
| Priority | P2 |
| Component | docs |
| Section | backlog |
| Tags | — |
| Created | 2026-08-21T14:13:28.031999+00:00 |
| Updated | 2026-09-05T12:29:40.633479+00:00 |
| Completed | — |

## Proof command

```sh
diff AGENTS.md CLAUDE.md | grep -c '^[<>]' | grep -qx 0 && echo SYNC_OK
```

## Status note

Step-4 inspect+plan done at worktree 6aaed56: AGENTS.md==CLAUDE.md already (content half done by f4bd3c9f); remaining work = symlink mechanism + DECISIONS.md entry + README wording + CLAUDE.md/PITFALLS.md pointers. Ready to edit.

## Description

AGENTS.md at repo root is NOT a symlink to CLAUDE.md -- it is a real, independently-tracked file that is a stale copy of it. As of 2026-08-21 the two files differ by roughly 107 diff lines (confirmed by running plain diff between them) and AGENTS.md was last written 2026-08-15. Any runtime that reads AGENTS.md as the project's standing instructions (the convention several agent runtimes follow, including Codex) is working from a six-day-old snapshot of the development protocol.

This was found the hard way. Commits 401f112 and 2828dcf corrected invariant 3's unauthenticated-route allow-list -- the code's unauthenticatedRoutes has six entries, the docs said five, and a test failure message said four. 2828dcf recast the passage as historical and claimed the counts had since been reconciled against the code. That claim was false when committed, because AGENTS.md still carried the original five-entry text at the corresponding line. b95d22d fixed that one paragraph and made the claim true. So the invariant-3 paragraph is now correct in AGENTS.md. The other roughly 100 lines of drift are untouched and unaudited -- nobody has diffed them to find what else is stale. That is this task.

Scope:

1. Diff AGENTS.md against CLAUDE.md and triage every difference. Classify each one: intentional-divergence (an AGENTS.md-specific preamble, if any), stale-copy (a CLAUDE.md correction that never propagated), or unique-to-AGENTS.md content that should be preserved rather than overwritten.

2. Decide and record the steady-state fix, because a hand re-sync only resets the clock until the next CLAUDE.md edit. Weigh the candidates rather than assuming one: make AGENTS.md a symlink to CLAUDE.md; generate AGENTS.md from CLAUDE.md via a small checked-in script; or add a doc-check guard (CI or a scripts/ script) that fails when the two diverge on shared sections. Whichever is chosen needs a DECISIONS.md entry -- this is a standing-contract surface, not a cosmetic one.

3. Second, smaller site to roll into this same task: README.md's line describing the healthz and info routes says both routes are unauthenticated by design. In context that line is scoped to the two curl examples immediately above it and is about response shape; two independent integrators judged it a weaker invitation to misread than the AGENTS.md paragraph was, so it is a wording clarification, not a correctness bug, and must not be inflated into one. It should simply stop implying that only two routes are anonymous. AGENT_PROTOCOL.md already enumerates all six unauthenticated routes correctly near its session-establishment section and needs NO change -- say so explicitly in the audit output so nobody edits a line that is already right.

DOC-TRUTH_DEEPDIVE.md rows 25 and 68 are what surfaced the multi-site nature of the original undercount (row 25: INVARIANTS.md / CLAUDE.md / AGENTS.md all said five instead of six; row 68: AGENT_PROTOCOL.md and README.md independently understated the same allow-list). They are a useful starting inventory for this audit, not a substitute for redoing it against the current tree.

Priority framing: P2. Nothing is currently wrong in main on the invariant-3 axis -- b95d22d closed that. The risk here is the unaudited remainder of the drift plus the absence of any mechanism preventing recurrence, which is why the steady-state fix matters more than a one-off re-sync of the remaining ~100 lines.

Definition of done: the two files (or the generated/symlinked replacement for AGENTS.md) no longer diverge on shared sections; the mechanism preventing re-divergence is in place and documented; the DECISIONS.md entry exists; the README wording is clarified without overclaiming a bug; and the proof_cmd below goes from FAIL to PASS.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **relates to** [e4e31233-cabe-4af4-986b-f28c84347214](../CLAUDE.md-replace-the-flat-mandated-chain-rule-with-the--e4e31233/task.md)
- **relates to** [f4bd3c9f-3af8-4438-bcb0-18203b857255](../Deep-dive-audit-and-refactor-the-repo-s-tracked-.md-file--f4bd3c9f/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [f4bd3c9f-3af8-4438-bcb0-18203b857255](../Deep-dive-audit-and-refactor-the-repo-s-tracked-.md-file--f4bd3c9f/task.md) — Deep-dive: audit and refactor the repo's tracked .md files, CLAUDE.md primary, fix AGENTS… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [e4e31233-cabe-4af4-986b-f28c84347214](../CLAUDE.md-replace-the-flat-mandated-chain-rule-with-the--e4e31233/task.md) — CLAUDE.md: replace the flat mandated-chain rule with the tiered one-liner, byte-neutral,… (todo)
- [f4bd3c9f-3af8-4438-bcb0-18203b857255](../Deep-dive-audit-and-refactor-the-repo-s-tracked-.md-file--f4bd3c9f/task.md) — Deep-dive: audit and refactor the repo's tracked .md files, CLAUDE.md primary, fix AGENTS… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
