# LIVE-1: Liveness contract and status state machine

| Field | Value |
| --- | --- |
| Public id | `354e378c-4bd1-426f-8793-099a6ea88b89` |
| Key | LIVE-1 |
| Epic | [LIVE](../epic.md) |
| Status | done |
| Priority | P0 |
| Component | liveness |
| Section | backlog |
| Tags | — |
| Created | 2026-08-09T08:59:08.531522+00:00 |
| Updated | 2026-10-02T08:03:59.245055+00:00 |
| Completed | 2026-10-02T08:03:20.005622+00:00 |

## Proof command

```sh
bash scripts/doc-check.sh section DECISIONS.md "## 2026-10-02 — LIVE-1: liveness from authenticated activity, in memory, single bus first" "RULING_ACTIVITY" "RULING_VISIBILITY" "RULING_DURABILITY" "RULING_FEDERATION" "Activity now, heartbeat later" "All enrolled, with last-seen" "Nothing stored" "Single bus first"
```

## Status note

Done 2026-10-02. Ruled by operator (DECISIONS.md LIVE-1 section); DECISIONS.md/AGENT_LOG.md/docs/live/LIVE-1-DECISION.md landed in af68827. proof-check.sh verdict=PASS (8/8 needles). See notes journal for the review cycle (CHANGES-REQUESTED then PASS).

## Description

AS RULED 2026-10-02: the state list and alive rule in the paragraph immediately below (unknown/alive/suspect/dead/recovered; strict alive rule = observed authenticated response age < N) are SUPERSEDED by the operator's ruling. Current states are unknown/alive/stale plus a terminal "removed" event -- stale replaces suspect/dead/recovered, and alive is derived from authenticated activity (an open long-poll, or any authenticated request observed strictly <N seconds ago), not from a heartbeat response. See DECISIONS.md "## 2026-10-02 -- LIVE-1: liveness from authenticated activity, in memory, single bus first" and docs/live/LIVE-1-DECISION.md for the full ruling text. The original paragraph is left below unmodified for history.

Define unknown/alive/suspect/dead/recovered states, strict alive rule observed authenticated response age < N, transitions, event ordering and truth owner. Decide whether suspect is required and whether recovered is an event or state. Open decisions: default/range N and grace. Invariants: 1,2,3,4,5,6,10,11. Prospective files: internal/hub/, internal/auth/, PROTOCOL.md, CONTRACTS-HTTP.md, DECISIONS.md. Blocks all LIVE work.

RULED 2026-10-02 (operator, AskUserQuestion; verbatim choices recorded in docs/live/LIVE-1-DECISION.md, superseding docs/live/LIVE-1-DECISION-DRAFT.md).

Q1 = (a): Phase 1 derives liveness from authenticated activity the bus already observes -- an open long-poll, or any authenticated request (passed the session-token check and the invariant-11 cert cross-check, or a successful session-complete) strictly less than N seconds ago. The epic definition changes from "authenticated heartbeat response" to "authenticated request in progress or observed". A signed bus-initiated heartbeat (LIVE-3 + LIVE-4) is DEFERRED to Phase 2 as opt-in, not built now.

Q2 = (a): any enrolled agent on the bus sees state + age_s of every agent on THIS bus's roster -- the same audience that can already list the roster via /v1/agents. No reason field, no per-id lookup route.

Q3 = (a): nothing is stored. Observations live in memory only, timed on the monotonic clock; after a restart every agent is unknown until it authenticates again. Watchers get latest state per agent via an opaque (boot_id, version) cursor; rapid flips inside one poll gap may be coalesced. This cancels LIVE-5 (durable last-observation) and LIVE-8 (durable notification cursors) -- both superseded by this decision.

Q4 = (a): single bus first. Later, each bus reports its own agents to peers over the existing roster sync; an unreachable peer's agents show unknown, never stale.

The full ruling text, with reasoning against the invariants and the resulting backlog restructure, is DECISIONS.md "## 2026-10-02 -- LIVE-1: liveness from authenticated activity, in memory, single bus first" (RULING_ACTIVITY, RULING_VISIBILITY, RULING_DURABILITY, RULING_FEDERATION) and docs/live/LIVE-1-DECISION.md.

PROOF_CMD RETARGETED: this task is a decision/ruling task, not a code change, so its proof is now a doc-check pinned to the DECISIONS.md heading rather than a Go test. The original code proof (TestLivenessStateMachine ./internal/hub) MOVED to LIVE-2, whose scope (monotonic timing, threshold boundary, state derivation at read time) is where that test actually belongs.

STATUS: left in_progress, no commit sha -- the DECISIONS.md entry itself has not landed yet (it is staged for the orchestrator, who is committing other work touching DECISIONS.md/AGENT_LOG.md in the same window). This task's own proof_cmd is confirmed RED until that entry lands.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocks** [LIVE-10](../LIVE-10--e06af8b7/task.md)
- **blocks** [LIVE-11](../LIVE-11--3662e698/task.md)
- **blocks** [LIVE-12](../LIVE-12--26b77c70/task.md)
- **blocks** [LIVE-13](../LIVE-13--f24219e0/task.md)
- **blocks** [LIVE-14](../LIVE-14--d4e8063c/task.md)
- **blocks** [LIVE-2](../LIVE-2--c0f4db11/task.md)
- **blocks** [LIVE-3](../LIVE-3--c5c0a210/task.md)
- **blocks** [LIVE-4](../LIVE-4--6376660b/task.md)
- **blocks** [LIVE-5](../LIVE-5--7f62eeee/task.md)
- **blocks** [LIVE-6](../LIVE-6--5825cf57/task.md)
- **blocks** [LIVE-7](../LIVE-7--09bc72d0/task.md)
- **blocks** [LIVE-8](../LIVE-8--742dd0ec/task.md)
- **blocks** [LIVE-9](../LIVE-9--8fa73253/task.md)
- **relates to** [TUI-21](../../TUI/TUI-21--e443884a/task.md)
- **supersedes** [LIVE-5](../LIVE-5--7f62eeee/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [LIVE-2](../LIVE-2--c0f4db11/task.md) — LIVE-2: Monotonic timing, threshold boundary and clock-skew contract (done)
- [LIVE-3](../LIVE-3--c5c0a210/task.md) — LIVE-3: Authenticated heartbeat request/response and replay resistance (deferred)
- [LIVE-4](../LIVE-4--6376660b/task.md) — LIVE-4: Heartbeat scheduler, jitter, backpressure and fanout limits (deferred)
- [LIVE-5](../LIVE-5--7f62eeee/task.md) — LIVE-5: Durable last-observation and restart liveness reconstruction (superseded)
- [LIVE-8](../LIVE-8--742dd0ec/task.md) — LIVE-8: Durable status-change notifications, cursors and idempotency (superseded)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-11](../../AUTH/AUTH-11--6161c139/task.md) — AUTH-11: a send racing a self-leave can be durably accepted after the leave (roster check… (todo)
- [AUTH-12](../../AUTH/AUTH-12--1b4f2162/task.md) — AUTH-12: stale comment overstates MaxWaitersPerAgent as 32 (actual 1) (todo)
- [AUTH-2-FU-POLLEXPIRY](../../AUTH/AUTH-2-FU-POLLEXPIRY--03d7ca66/task.md) — AUTH-2-FU-POLLEXPIRY: A long-poll can outlive its session, quietly contradicting immediat… (todo)
- [LIVE-11](../LIVE-11--3662e698/task.md) — LIVE-11: Federation ownership, multi-hop liveness and partition semantics (deferred)
- [LIVE-12](../LIVE-12--26b77c70/task.md) — LIVE-12: Liveness observability, metrics and audit (deferred)
- [LIVE-14](../LIVE-14--d4e8063c/task.md) — LIVE-14: Document liveness and status-subscription contract (done)
- [LIVE-15](../LIVE-15--c9e65431/task.md) — LIVE-15: Single-bus liveness subscription acceptance (Phase 1) (done)
- [LIVE-16](../LIVE-16--51ba89b6/task.md) — LIVE-16: Multi-bus liveness subscription acceptance (Phase 2) (deferred)
- [LIVE-2](../LIVE-2--c0f4db11/task.md) — LIVE-2: Monotonic timing, threshold boundary and clock-skew contract (done)
- [LIVE-2-FU-SESSIONCOMPLETE](../LIVE-2-FU-SESSIONCOMPLETE--55b2d60e/task.md) — LIVE-2-FU-SESSIONCOMPLETE: record a liveness observation on successful session-complete (done)
- [LIVE-3](../LIVE-3--c5c0a210/task.md) — LIVE-3: Authenticated heartbeat request/response and replay resistance (deferred)
- [LIVE-4](../LIVE-4--6376660b/task.md) — LIVE-4: Heartbeat scheduler, jitter, backpressure and fanout limits (deferred)
- [LIVE-6](../LIVE-6--5825cf57/task.md) — LIVE-6: Authorized status subscription HTTP API and CLI watch (done)
- [LIVE-6-FU-REMOVED-SCOPE](../LIVE-6-FU-REMOVED-SCOPE--5301fc1d/task.md) — LIVE-6-FU-REMOVED-SCOPE: limit liveness \`removed\` events to departures the caller could h… (todo)
- [LIVE-7](../LIVE-7--09bc72d0/task.md) — LIVE-7: Liveness subscription authorization, privacy and anti-enumeration (done)
- [POLL-4](../../POLL/POLL-4--4492affb/task.md) — POLL-4: a parked GET /v1/wait is not re-checked after self-leave drops the session (superseded)
- [TUI-4](../../TUI/TUI-4--11898d9b/task.md) — TUI-4: the read-only MONITOR view — renders LIVE/ADMIN data, re-specifies none of it (done)
- [a1b59f8e-57f6-42f1-8b2d-187efdbf3575](../../PROCESS/Spec-Server-fresh-namespace-reservation-auto-seed-missed--a1b59f8e/task.md) — Spec Server: fresh-namespace reservation auto-seed missed existing AUTH-9/AUTH-10 keys (todo)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
