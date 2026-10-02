# LIVE-6: Authorized status subscription HTTP API and CLI watch

| Field | Value |
| --- | --- |
| Public id | `5825cf57-d329-4ac1-9d80-2d741c3cb9d0` |
| Key | LIVE-6 |
| Epic | [LIVE](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | liveness |
| Section | backlog |
| Tags | — |
| Created | 2026-08-09T08:59:09.810406+00:00 |
| Updated | 2026-10-02T09:32:55.290662+00:00 |
| Completed | 2026-10-02T09:32:48.031943+00:00 |

## Proof command

```sh
go test -race -count=1 -timeout 40m -run "^(TestLivenessHTTPRoutes|TestLivenessRouteIsNeverUnauthenticated|TestClientLiveness|TestCLILivenessAgainstRealBus)$" ./internal/httpapi ./client ./cmd/agent-busctl
```

## Status note

Committed as 1e8ef093dd0e8dfb2712fcc191f60b0be7f7b4cb on main. Verified via proof-check.sh PASS 28 on a clean overlay of that commit.

## Description

Offer authorized subscribe/watch/status APIs and compiled agent-busctl support with JSON/stable exit behavior. Reuse long-poll/watch primitives where contract permits; define initial snapshot and cursor semantics. Invariants: 2,3,6,7,10,11. Prospective files: internal/httpapi/, client/, cmd/agent-busctl/, AGENT_PROTOCOL.md, CONTRACTS-CLI.md, CONTRACTS-HTTP.md.

WIDENED 2026-10-02 per LIVE-1's ruling (Q1=a, Q3=a, Q4=a) -- this is the Phase-1 read/subscribe surface and ABSORBS LIVE-9 (unsubscribe/cleanup) and the removal half of LIVE-10 (both merged here via supersedes edges). Scope: GET /v1/liveness (snapshot: agent_id, state, age_s per agent on this bus's roster, same audience as /v1/agents) and GET /v1/liveness/wait?cursor=&timeout= (long-poll, own waiter registry modelled on hub.waiter -- never /v1/wait, which already caps at MaxWaitersPerAgent=1 for the message inbox). Latest-state semantics: a poll with cursor=(boot_id,version) returns every entry whose change-version is above v, at its CURRENT state; a boot_id mismatch or malformed cursor returns the full snapshot with reset:true. One parked liveness poll per agent (second => 409, refuse-and-respond, no disconnect -- invariant 10). Poll timeout capped at hub.MaxPollTimeout. A 1s sweeper (from LIVE-2) drives time-based alive->stale wakes. UNSUBSCRIBE (absorbed from LIVE-9): with a stateless long-poll there is no subscription record to cancel -- "unsubscribe" is closing the poll, cleanup is the existing deferred-deregistration pattern. ROSTER REMOVAL (absorbed from LIVE-10's removal half): self-leave (AUTH-4) deletes the agent's liveness entry and emits one terminal "removed" event at the next version -- never read as stale; a future operator revocation (AUTH-7) uses the same event, without disclosing which. A parked liveness poll must re-check that its own caller is still on the roster before it answers (so a caller that left mid-poll gets the ordinary refusal, not fresh data). client.Liveness(ctx) and client.WatchLiveness(ctx, opts, handle) in client/ (invariant 7); agent-busctl liveness [--json] and agent-busctl liveness --watch [--json] [--poll-timeout d] [--for d] (NDJSON stream), stable exit codes, never a prompt, with an AGENT_PROTOCOL.md entry in this same task. NOT "status" -- ADMIN-2 already owns agent-busctl status for bus info/health. Depends on LIVE-2 and LIVE-7 (both feed this task); the LIVE-3 edge is dropped (no heartbeat dependency in Phase 1). TUI-21 renders from client.WatchLiveness and becomes reachable once this ships.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [LIVE-1](../LIVE-1--354e378c/task.md)
- **blocked by** [LIVE-2](../LIVE-2--c0f4db11/task.md)
- **blocked by** [LIVE-7](../LIVE-7--09bc72d0/task.md)
- **blocks** [LIVE-14](../LIVE-14--d4e8063c/task.md)
- **blocks** [LIVE-15](../LIVE-15--c9e65431/task.md)
- **blocks** [TUI-21](../../TUI/TUI-21--e443884a/task.md)
- **follow-up** [LIVE-6-FU-DOCNITS](../LIVE-6-FU-DOCNITS--14666bf1/task.md)
- **follow-up** [LIVE-6-FU-REMOVED-SCOPE](../LIVE-6-FU-REMOVED-SCOPE--5301fc1d/task.md)
- **follow-up** [LIVE-6-FU-REVOKE-TOMBSTONE](../LIVE-6-FU-REVOKE-TOMBSTONE--578091f8/task.md)
- **relates to** [TUI-21](../../TUI/TUI-21--e443884a/task.md)
- **relates to** [TUI-4](../../TUI/TUI-4--11898d9b/task.md)
- **supersedes** [LIVE-10](../LIVE-10--e06af8b7/task.md)
- **supersedes** [LIVE-8](../LIVE-8--742dd0ec/task.md)
- **supersedes** [LIVE-9](../LIVE-9--8fa73253/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-2](../../ADMIN/ADMIN-2--786e0de1/task.md) — ADMIN-2: client.Info/Health/Discovery + \`agent-busctl status \[--json\]\`, shipped together… (todo)
- [AUTH-4](../../AUTH/AUTH-4--a853261d/task.md) — AUTH-4: POST /v1/leave -- leave / revocation (done)
- [AUTH-7](../../AUTH/AUTH-7--4ba67a7b/task.md) — AUTH-7: Operator/admin can clear one agent's active sessions without restarting the bus (todo)
- [LIVE-1](../LIVE-1--354e378c/task.md) — LIVE-1: Liveness contract and status state machine (done)
- [LIVE-10](../LIVE-10--e06af8b7/task.md) — LIVE-10: Broadcast and roster-removal liveness interactions (superseded)
- [LIVE-2](../LIVE-2--c0f4db11/task.md) — LIVE-2: Monotonic timing, threshold boundary and clock-skew contract (done)
- [LIVE-3](../LIVE-3--c5c0a210/task.md) — LIVE-3: Authenticated heartbeat request/response and replay resistance (deferred)
- [LIVE-7](../LIVE-7--09bc72d0/task.md) — LIVE-7: Liveness subscription authorization, privacy and anti-enumeration (done)
- [LIVE-9](../LIVE-9--8fa73253/task.md) — LIVE-9: Unsubscribe, expiry and subscriber-resource cleanup (superseded)
- [TUI-21](../../TUI/TUI-21--e443884a/task.md) — TUI-21: TUI monitor: render per-agent liveness once LIVE-6 lands (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [LIVE-14](../LIVE-14--d4e8063c/task.md) — LIVE-14: Document liveness and status-subscription contract (done)
- [LIVE-15](../LIVE-15--c9e65431/task.md) — LIVE-15: Single-bus liveness subscription acceptance (Phase 1) (done)
- [LIVE-2](../LIVE-2--c0f4db11/task.md) — LIVE-2: Monotonic timing, threshold boundary and clock-skew contract (done)
- [LIVE-3](../LIVE-3--c5c0a210/task.md) — LIVE-3: Authenticated heartbeat request/response and replay resistance (deferred)
- [LIVE-4](../LIVE-4--6376660b/task.md) — LIVE-4: Heartbeat scheduler, jitter, backpressure and fanout limits (deferred)
- [LIVE-6-FU-DOCNITS](../LIVE-6-FU-DOCNITS--14666bf1/task.md) — LIVE-6-FU-DOCNITS: liveness doc and CLI wording nits (done)
- [LIVE-7](../LIVE-7--09bc72d0/task.md) — LIVE-7: Liveness subscription authorization, privacy and anti-enumeration (done)
- [TUI-21](../../TUI/TUI-21--e443884a/task.md) — TUI-21: TUI monitor: render per-agent liveness once LIVE-6 lands (done)
- [TUI-4](../../TUI/TUI-4--11898d9b/task.md) — TUI-4: the read-only MONITOR view — renders LIVE/ADMIN data, re-specifies none of it (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
