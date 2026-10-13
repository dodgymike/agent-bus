# TUI-33-FU-REMOVE-WORDING: removeDone misreads Replayed-and-already-removed as a replayed removal

| Field | Value |
| --- | --- |
| Public id | `b688aeb3-6299-42e3-b899-faf3b8da0d17` |
| Key | _(null in the export)_ |
| Epic | [TUI](../epic.md) |
| Status | done |
| Priority | P3 |
| Component | CLI |
| Section | backlog |
| Tags | — |
| Created | 2026-10-10T10:07:02.185178+00:00 |
| Updated | 2026-10-13T13:52:16.090532+00:00 |
| Completed | 2026-10-13T13:52:16.090515+00:00 |

## Proof command

```sh
go test -race -run "TestTUIOperatorRemoveAgentSurfacesRefusal" ./cmd/agent-bus-tui
```

## Description

TUI-33 reviewer nit, filed as a follow-up: in cmd/agent-bus-tui/operator_agents.go, removeDone (around line 578-626), the switch case at line 591-593:

case msg.err == nil && msg.res.Replayed:
    f.outcome = "agent " + id + ": ALREADY removed by an earlier attempt of this request whose answer was lost (removed at " +
        at(msg.res) + fmt.Sprintf(", %d session(s) dropped). Nothing more was changed.", msg.res.SessionsDropped)

always reads as if the earlier attempt performed a removal (names sessions dropped, says "removed at"). But client.OperatorAgentRemoved.Replayed can be true at the same time as AlreadyRemoved is true: that combination means the ORIGINAL attempt itself found the agent already gone and performed no removal -- Replayed just means this is a replay of that original no-op answer, not that a removal happened and got replayed. In that combined case, the current wording wrongly implies sessions were dropped by the earlier attempt when none were.

Fix: reword the msg.res.Replayed case to branch on msg.res.AlreadyRemoved too, so a replay of a no-op (AlreadyRemoved=true) reads differently from a replay of a real removal (AlreadyRemoved=false) -- the latter is the only case where "N session(s) dropped" is accurate.

Add a test case for the Replayed && AlreadyRemoved combination to cmd/agent-bus-tui/operator_agents_remove_test.go. The existing `removed(id string, sessions int, already, replayed bool)` helper at line 69 already takes both booleans; grep confirms (see RED evidence below) that no existing call site passes already=true together with replayed=true, so this combination has zero test coverage today.

RED evidence (spec-keeper, read-only, no code touched, confirmed 2026-10-10):
grep -n 'already, true\|true, true' cmd/agent-bus-tui/operator_agents_remove_test.go -> no output (exit 1): no test currently calls removed(...) with both already=true and replayed=true.

Note on proof_cmd: the eventual completion proof is a go test run of TestTUIOperatorRemoveAgentSurfacesRefusal (cmd/agent-bus-tui/operator_agents_remove_test.go:401), the existing top-level test this task's new subtest/case belongs in -- once the new case/subtest is added. That test function already exists today and already PASSES (ran it: go test -race -run "TestTUIOperatorRemoveAgentSurfacesRefusal" ./cmd/agent-bus-tui -> proof-check verdict=PASS, tests_run=8, top_level=1, 7 passed), because its 7 existing table-driven subtests do not touch the Replayed&&AlreadyRemoved combination -- so that PASS is not evidence this case is covered; the grep above is. The implementer/test-engineer must add a new table-driven case (or dedicated subtest) covering Replayed&&AlreadyRemoved to this same test, then re-run and confirm tests_run increases and the new case's name appears in the -v output, not just that the whole function still PASSES.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **follow-up** [TUI-33-FU-REMOVE-WORDING-FU-CLI](../TUI-33-FU-REMOVE-WORDING-FU-CLI--127da621/task.md)
- **follow-up** [TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT](../TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT--4ffda7db/task.md)
- **follow-up of** [TUI-33](../TUI-33--9418cd01/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [TUI-33](../TUI-33--9418cd01/task.md) — TUI-33: operator view -- remove an agent (ADMIN-11), typed confirmation, refusal visible (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [TUI-33-FU-REMOVE-WORDING-FU-CLI](../TUI-33-FU-REMOVE-WORDING-FU-CLI--127da621/task.md) — TUI-33-FU-REMOVE-WORDING-FU-CLI: CLI remove-agent output claims sessions dropped for a re… (done)
- [TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT](../TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT--4ffda7db/task.md) — TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT: AlreadyRemoved outcomes omit a nonzero session-… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
