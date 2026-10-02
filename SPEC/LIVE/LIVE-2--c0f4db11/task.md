# LIVE-2: Monotonic timing, threshold boundary and clock-skew contract

| Field | Value |
| --- | --- |
| Public id | `c0f4db11-86ea-4216-a997-2f56a31444ff` |
| Key | LIVE-2 |
| Epic | [LIVE](../epic.md) |
| Status | done |
| Priority | P0 |
| Component | liveness |
| Section | backlog |
| Tags | — |
| Created | 2026-08-09T08:59:08.733240+00:00 |
| Updated | 2026-10-02T08:20:26.551571+00:00 |
| Completed | 2026-10-02T08:20:21.687642+00:00 |

## Proof command

```sh
bash scripts/proof-check.sh 'go test -race -run "^(TestLivenessStateMachine|TestLivenessStrictThresholdAndMonotonicClock)$" ./internal/hub'
```

## Description

Use monotonic elapsed time for liveness; prove exact N is not alive and age < N is alive. Define restart wall/monotonic reconstruction and configurable safe bounds. Invariants: 4,5,10. Prospective files: internal/hub/, internal/config/, CONTRACTS-CLI.md, PROTOCOL.md.

WIDENED 2026-10-02 per LIVE-1's ruling (Q1=a, Q3=a): this is now the Phase-1 OBSERVATION TRACKER, not just the clock contract. Scope: (1) a hook after authMiddleware's cert cross-check, and one on successful session-complete, each recording (agent_id, now) on the monotonic clock, in memory only, keyed by agent id; (2) an in-flight counter per agent so a request already in progress counts as alive even if its start predates N; (3) the strict state rule, computed at READ time from (in_flight, last_observed, now): unknown (never observed this process lifetime) / alive (in_flight>0 or now-last_observed<N, strict -- matches auth.Service.Authenticate's own boundary, !now.Before(deadline)) / stale (observed earlier, nothing in flight, age>=N); (4) an injectable clock so tests do not sleep real seconds; (5) a 1s-tick sweeper goroutine that recomputes state and bumps a version counter on change (bounds how late a watcher hears about a time-driven alive->stale, not the read itself, which is always exact); (6) an opaque (boot_id, version) cursor, boot_id = 16 bytes from crypto/rand at process start (an identifier, not a construction -- invariant 9 not engaged); (7) a bus-wide server flag for the threshold (name TBD by the implementer, e.g. -liveness-threshold), default 90s, min 10s, max 3600s (= auth.SessionLifetime), out-of-range refuses to start rather than clamping; (8) a benchmark showing the observation-hook cost is small next to the fsync on any write path. Suggest a new internal/liveness package so internal/hub does not grow further; proof paths below assume internal/hub -- move them if the implementer adopts the new package.

PROOFS: TestLivenessStateMachine (MOVED here from LIVE-1 -- the state derivation (unknown/alive/stale, strict boundary) is this task's scope, not a pure decision task's) and TestLivenessStrictThresholdAndMonotonicClock (original scope: the N boundary and monotonic-clock contract).

SCOPE AMENDED 2026-10-02 (reviewer gate, option b): the session-complete observation hook in scope item (1) moves to LIVE-2-FU-SESSIONCOMPLETE (55b2d60e-36b8-4c48-bab7-6d99c73a596a), because internal/httpapi/auth.go was outside LIVE-2's assigned file boundary. LIVE-2 ships Liveness.Observe for it. Also recorded: removal is kept as a terminal tombstone state (LivenessRemoved) rather than deleting the entry, so a request authenticated just before removal cannot revive the agent; Hub.LivenessSnapshot filters by roster so removed ids are absent from it; LIVE-6 builds on this.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [LIVE-1](../LIVE-1--354e378c/task.md)
- **blocks** [LIVE-3](../LIVE-3--c5c0a210/task.md)
- **blocks** [LIVE-6](../LIVE-6--5825cf57/task.md)
- **follow-up** [LIVE-2-FU-SESSIONCOMPLETE](../LIVE-2-FU-SESSIONCOMPLETE--55b2d60e/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [LIVE-1](../LIVE-1--354e378c/task.md) — LIVE-1: Liveness contract and status state machine (done)
- [LIVE-2-FU-SESSIONCOMPLETE](../LIVE-2-FU-SESSIONCOMPLETE--55b2d60e/task.md) — LIVE-2-FU-SESSIONCOMPLETE: record a liveness observation on successful session-complete (done)
- [LIVE-6](../LIVE-6--5825cf57/task.md) — LIVE-6: Authorized status subscription HTTP API and CLI watch (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [LIVE-1](../LIVE-1--354e378c/task.md) — LIVE-1: Liveness contract and status state machine (done)
- [LIVE-14](../LIVE-14--d4e8063c/task.md) — LIVE-14: Document liveness and status-subscription contract (done)
- [LIVE-15](../LIVE-15--c9e65431/task.md) — LIVE-15: Single-bus liveness subscription acceptance (Phase 1) (done)
- [LIVE-2-FU-SESSIONCOMPLETE](../LIVE-2-FU-SESSIONCOMPLETE--55b2d60e/task.md) — LIVE-2-FU-SESSIONCOMPLETE: record a liveness observation on successful session-complete (done)
- [LIVE-3](../LIVE-3--c5c0a210/task.md) — LIVE-3: Authenticated heartbeat request/response and replay resistance (deferred)
- [LIVE-6](../LIVE-6--5825cf57/task.md) — LIVE-6: Authorized status subscription HTTP API and CLI watch (done)
- [LIVE-7](../LIVE-7--09bc72d0/task.md) — LIVE-7: Liveness subscription authorization, privacy and anti-enumeration (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
