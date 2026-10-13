# ADMIN-13: TUI fleet view shows per-bus health status and bus version (ADMIN-2 follow-up)

| Field | Value |
| --- | --- |
| Public id | `a9cceae5-b888-47ed-a8e3-8b813c618945` |
| Key | ADMIN-13 |
| Epic | [ADMIN](../epic.md) |
| Status | done |
| Priority | P3 |
| Component | admin |
| Section | backlog |
| Tags | — |
| Created | 2026-10-10T08:39:42.828751+00:00 |
| Updated | 2026-10-13T13:52:11.270302+00:00 |
| Completed | 2026-10-13T13:52:11.270285+00:00 |

## Proof command

```sh
go test -race -run "TestTUIFleetShowsHealthAndVersion|TestTUIFleetHungBusDoesNotStallOthers|TestTUIFleetRealBusAndHungEndpoint" ./cmd/agent-bus-tui
```

## Description

GAP: cmd/agent-bus-tui/fleet.go hardcodes a dim row health unavailable: client/ has no Info/Health accessor (ADMIN-2) (fleet.go:716, within fleetRows) and a doc comment at fleet.go:44-46 (Health and /v1/info are NOT drawn yet: client/ has no Info/Health accessor until ADMIN-2 lands. fleetPoll is the hook: add the call there, carry the result on fleetPollMsg, and render it in fleetRow.) -- both written before ADMIN-2 landed. ADMIN-2 (sha 7e2fd18) has since shipped client.Client.Health(ctx) (HealthStatus, error) and client.Client.Info(ctx) (BusInfo, error) in client/info.go, both unauthenticated GETs over the pinned mTLS transport.

WHAT MUST CHANGE:
- fleetPoll calls bus.Health(ctx) and bus.Info(ctx) inside the SAME per-bus context.WithTimeout already used for the Agents/Liveness calls for that member -- do not add a second outstanding call or a second deadline per bus (the ADMIN-4 one-call-per-bus bound must hold).
- fleetPollMsg carries the Health/Info results (or their errors) alongside the existing roster/liveness results.
- fleetRow/fleetRows render the health status and bus version per row, replacing the hardcoded unavailable (ADMIN-2) line and the stale doc comment at fleet.go:44-46.
- Every bus-supplied string (health status text, version string, any error text from Health/Info) goes through client.TerminalSafe before being drawn -- same treatment as every other bus-supplied field in this view.
- Import only client/... ; no internal/relay, no hand-written HTTP (invariant 7; TestTUIUsesClientPackageOnly must stay green).

CONSTRAINTS:
- TestTUIFleetHungBusDoesNotStallOthers and TestTUIFleetRealBusAndHungEndpoint must stay green -- a hung bus Health/Info call must not stall other members polling, and must not add a second goroutine/call outside the existing per-bus bound.
- New test TestTUIFleetShowsHealthAndVersion must assert a fleet row renders a real bus health status and version (against a real client.Client/server pair, as the existing real-bus test does), and that an unreachable/hung bus row does not show stale or fabricated health/version data.

FILE BOUNDARY: cmd/agent-bus-tui/fleet.go and its tests (fleet_test.go / fleet_e2e_test.go) only; CONTRACTS-CLI.md fleet-view paragraph (cmd/agent-bus-tui entry) updated to describe the health/version fields now shown; DECISIONS.md dated append; AGENT_LOG.md dated append. Do not touch client/info.go (ADMIN-2) or any other package.

PRE-IMPLEMENTATION PROOF STATE (recorded 2026-10-10 by spec-keeper, filing this task -- no code written): Ran scripts/proof-check.sh against the proof_cmd exactly as stored above (the three-test alternation). Observed verdict: PASS, tests_run=2, top_level=2, skipped=0, failed=0 -- NOT VACUOUS/FAIL as expected, because TestTUIFleetShowsHealthAndVersion does not exist yet and go test -run regex alternation silently drops the non-matching name and runs only the two pre-existing tests (TestTUIFleetRealBusAndHungEndpoint, TestTUIFleetHungBusDoesNotStallOthers), both already passing on main. This is a sibling of the A passing parent test does not rescue skipped children false-pass class (CLAUDE.md Verify section): a non-existent alternation member is swallowed silently rather than skipped loudly.
To get real pre-implementation evidence, re-ran proof-check with ONLY the new test name: go test -race -run "TestTUIFleetShowsHealthAndVersion" ./cmd/agent-bus-tui -> verdict=VACUOUS, exit=4, tests_run=0, empty_pkgs=1 (the -run pattern matched nothing). THIS is the true pre-implementation signal: the feature and its test do not exist yet. The implementer must, after writing the new test, re-run the FULL stored proof_cmd (all three names) and confirm verdict=PASS with tests_run=3 (not 2) -- confirming the new test actually ran, not just that the old two still pass.

Invariants relevant: 7 (CLI/client-only surface -- no hand-written HTTP, client/ package is the only import), 11 (mTLS pinning -- Health/Info calls already go over the pinned transport inside client.Client, this task must not weaken that). Not read in full by the filer (spec-keeper only files tasks and does not write code); the implementer must read both in full per CLAUDE.md step 4 before coding.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **follow-up** [ADMIN-13-FU-CTRLCHAR-TEST](../ADMIN-13-FU-CTRLCHAR-TEST--021c03fb/task.md)
- **follow-up of** [ADMIN-4](../ADMIN-4--e12b4149/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-2](../ADMIN-2--786e0de1/task.md) — ADMIN-2: client.Info/Health/Discovery + \`agent-busctl status \[--json\]\`, shipped together… (done)
- [ADMIN-4](../ADMIN-4--e12b4149/task.md) — ADMIN-4: N buses from a config file, polled concurrently -- one hung bus must not stall t… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-13-FU-CTRLCHAR-TEST](../ADMIN-13-FU-CTRLCHAR-TEST--021c03fb/task.md) — ADMIN-13-FU-CTRLCHAR-TEST: fleet health/version segments lack a control-character termina… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
