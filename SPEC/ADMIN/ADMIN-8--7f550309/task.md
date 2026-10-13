# ADMIN-8: GET /v1/operator/status -- operator-authenticated counters, exhaustive field-set pin, client + \`agent-bus operator status\` CLI

| Field | Value |
| --- | --- |
| Public id | `7f550309-9a25-4e60-a949-8a16f363196b` |
| Key | ADMIN-8 |
| Epic | [ADMIN](../epic.md) |
| Status | done |
| Priority | P3 |
| Component | httpapi |
| Section | backlog |
| Tags | — |
| Created | 2026-08-08T10:55:24.681943+00:00 |
| Updated | 2026-10-13T13:52:10.313411+00:00 |
| Completed | 2026-10-13T13:52:10.313396+00:00 |

## Proof command

```sh
go test -race -run "TestOperatorStatusRefusesAgentCredential|TestOperatorStatusFieldSetIsExhaustive|TestOperatorStatusLeaksNoConfiguration|TestEveryRouteRequiresAuth|TestOperatorAuthPlanesDisjoint" ./internal/httpapi && go test -race -run "TestOperatorStatus" ./client ./cmd/agent-bus
```

## Description

SUPERSEDES CORE-5 (06c5b1f5); do not file a second inspect endpoint. AUTHENTICATES THE OPERATOR, not an agent
(planner decision 2026-10-09 applying INVMINT-1: operator principal for all operator actions; ADMIN-2 already
gives any caller /v1/info and /healthz).
Server: register `/v1/operator/status` via mountOperatorRoute (internal/httpapi/operatormount.go) as
operatorRouteAction, GET only. NOT on unauthenticatedRoutes; NOT in the discovery document
(TestOperatorAuthPlanesDisjoint). Counters from existing in-process sources passed in through httpapi.Options
(wired in cmd/agent-bus/main.go): uptime, server version, store Stats (count, bytes, oldest, head, dropped),
roster Len, active agent sessions, active operator sessions, open invites (invite.Store.Len), invite replay
discard counts (invite.Store.Discards -- relates INVMINT-3-FU-DISCARDS-SNAPSHOT e01b3823). Do NOT import
internal/relay into internal/httpapi. Leak no path, listen address, key material, peer list, roster ids or
invite ids/secrets: aggregates only. `TestOperatorStatusFieldSetIsExhaustive` pins the EXACT JSON key set
(fails on an extra key and on a missing one).
Client: `(*client.Operator).Status(ctx) (OperatorStatus, error)` in a NEW file client/operatorstatus.go, decoded
strictly.
CLI (invariant 7, same task): `agent-bus operator status [--json]` in a NEW file cmd/agent-bus/operator_status.go,
one dispatch case in cmd/agent-bus/operator.go; documented exit codes; never prompts.
Docs: AGENT_PROTOCOL.md OPERATOR-FACING section, CONTRACTS-HTTP.md route row, CONTRACTS-CLI.md subcommand row.
Negative tests: an AGENT bearer token over an agent cert is refused; an operator token over a different cert is
refused (invariant 11 cross-check).

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocks** [TUI-22](../../TUI/TUI-22--01d7b2ec/task.md)
- **relates to** [TUI-4](../../TUI/TUI-4--11898d9b/task.md)
- **relates to** [INVMINT-3-FU-DISCARDS-SNAPSHOT](../../INVMINT/INVMINT-3-FU-DISCARDS-SNAPSHOT--e01b3823/task.md)
- **supersedes** [CORE-5](../../CORE/CORE-5--06c5b1f5/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-2](../ADMIN-2--786e0de1/task.md) — ADMIN-2: client.Info/Health/Discovery + \`agent-busctl status \[--json\]\`, shipped together… (done)
- [CORE-5](../../CORE/CORE-5--06c5b1f5/task.md) — CORE-5: Observability: metrics/inspect endpoint (follow-up) (superseded)
- [INVMINT-1](../../INVMINT/INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)
- [INVMINT-3-FU-DISCARDS-SNAPSHOT](../../INVMINT/INVMINT-3-FU-DISCARDS-SNAPSHOT--e01b3823/task.md) — INVMINT-3-FU-DISCARDS-SNAPSHOT: Snapshot invite DiscardCounts at Attach and expose them t… (todo)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-1](../ADMIN-1--db334b3c/task.md) — ADMIN-1: record the operator-console trust/control rulings D2-D7 in DECISIONS.md (done)
- [ADMIN-7-FU-AUDITALARM-STATUS](../ADMIN-7-FU-AUDITALARM-STATUS--8a782f65/task.md) — ADMIN-7-FU-AUDITALARM-STATUS: surface the audit torn-tail/poison alarm on GET /v1/operato… (todo)
- [ADMIN-C3](../ADMIN-C3--ca0653e3/task.md) — ADMIN-C3: console issues/renews telemetry leases and renders the stream -- A REFUSAL MUST… (blocked)
- [CORE-5](../../CORE/CORE-5--06c5b1f5/task.md) — CORE-5: Observability: metrics/inspect endpoint (follow-up) (superseded)
- [LIVE-12](../../LIVE/LIVE-12--26b77c70/task.md) — LIVE-12: Liveness observability, metrics and audit (deferred)
- [LIVE-7](../../LIVE/LIVE-7--09bc72d0/task.md) — LIVE-7: Liveness subscription authorization, privacy and anti-enumeration (done)
- [TUI-1](../../TUI/TUI-1--3ea68265/task.md) — TUI-1: DECIDE whether the terminal interface REPLACES ADMIN's browser console (D1) or com… (done)
- [TUI-22](../../TUI/TUI-22--01d7b2ec/task.md) — TUI-22: TUI operator view: status counters pane from client.Operator.Status (ADMIN-8) (done)
- [TUI-22-FU-MONITOR](../../TUI/TUI-22-FU-MONITOR--a9838aec/task.md) — TUI-22-FU-MONITOR: monitor's counters row points at the operator status pane (done)
- [TUI-4](../../TUI/TUI-4--11898d9b/task.md) — TUI-4: the read-only MONITOR view — renders LIVE/ADMIN data, re-specifies none of it (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
