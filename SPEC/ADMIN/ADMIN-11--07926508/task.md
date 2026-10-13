# ADMIN-11: operator removes another agent from a running bus -- POST /v1/operator/agents/remove + client + \`agent-bus operator agent remove\`

| Field | Value |
| --- | --- |
| Public id | `07926508-4fa7-42ac-b882-5f5929143d2e` |
| Key | ADMIN-11 |
| Epic | [ADMIN](../epic.md) |
| Status | done |
| Priority | P3 |
| Component | admin |
| Section | backlog |
| Tags | — |
| Created | 2026-08-08T10:55:29.395609+00:00 |
| Updated | 2026-10-13T13:52:05.310667+00:00 |
| Completed | 2026-10-13T13:52:05.310649+00:00 |

## Proof command

```sh
go test -race -run "TestOperatorRemoveAgent" ./internal/auth ./internal/httpapi ./client ./cmd/agent-bus
```

## Description

AUTH-4 shipped self-leave only and deferred removal of ANOTHER agent to 'a different authority model'
(DECISIONS.md 2026-08-22). That model now exists: the operator principal (INVMINT-1). Build it on the operator
plane, never on an agent credential.
Server: operator ACTION route `POST /v1/operator/agents/remove`, body {agent_id, reason, idempotency_key}
(strict decode, unknown fields refused; agent_id must be a fully qualified `<bus-id>.<agent-id>` of THIS bus,
invariant 2). Reuse AUTH-4's durable tombstone (Roster.Remove, the 'agent' wal kind with left_at) and its
session sweep -- no new record type, no reservation. Removal frees the roster SLOT, never the id or suffix
(invariant 1; TestRosterLeaveDoesNotReclaimSuffixFloor still holds). Invariant 10: same key + same body returns
the original result; same key + different body is refused and logged; removing an already-removed agent is a
distinct, documented outcome. Log LOUDLY: operator id, removed agent id, reason, sessions dropped. Whether the
operator id goes on disk: follow INVMINT-5's 'no revoker field on disk' precedent unless there is a reason to
differ, and record it in DECISIONS.md. Crash-injection test: kill between prepare and commit, assert recovery
yields either enrolled or removed, never torn. Check f505fb57 (distinct-name bound) against AUTH-4's
invite-bound argument and state in the report that operator removal does not change it.
Client: `(*client.Operator).RemoveAgent` in a NEW file client/operatoragents.go.
CLI: `agent-bus operator agent remove <fq-id> --reason <text> [--json]` in a NEW file
cmd/agent-bus/operator_agent.go + one dispatch case in cmd/agent-bus/operator.go. Never prompts (the TUI owns
confirmation).
Docs: AGENT_PROTOCOL.md, CONTRACTS-HTTP.md, CONTRACTS-CLI.md, DECISIONS.md.
Relation to AUTH-ROSTER-RECLAIM (b418638c): that is the OFFLINE escape hatch for a saturated roster and stays a
separate task. TUI half: TUI-33.

Required test names inside the proof_cmd's package set: TestOperatorRemoveAgentRefusesAgentCredential,
TestOperatorRemoveAgentCrashRecovery, TestOperatorRemoveAgentRetryIsIdempotent,
TestOperatorRemoveAgentRequiresFullyQualifiedID, TestOperatorRemoveAgentDropsSessions.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocks** [TUI-33](../../TUI/TUI-33--9418cd01/task.md)
- **follow-up** [ADMIN-11-FU-CHECKPOINT](../ADMIN-11-FU-CHECKPOINT--22e0bdcb/task.md)
- **follow-up** [ADMIN-11-FU-KEYS](../ADMIN-11-FU-KEYS--93d532ff/task.md)
- **follow-up** [ADMIN-11-FU-TESTS](../ADMIN-11-FU-TESTS--f1822eb8/task.md)
- **relates to** [AUTH-7](../../AUTH/AUTH-7--4ba67a7b/task.md)
- **relates to** [AUTH-7](../../AUTH/AUTH-7--4ba67a7b/task.md)
- **relates to** [TUI-4](../../TUI/TUI-4--11898d9b/task.md)
- **relates to** [AUTH-ROSTER-RECLAIM](../../AUTH/AUTH-ROSTER-RECLAIM--b418638c/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-4](../../AUTH/AUTH-4--a853261d/task.md) — AUTH-4: POST /v1/leave -- leave / revocation (done)
- [AUTH-ROSTER-RECLAIM](../../AUTH/AUTH-ROSTER-RECLAIM--b418638c/task.md) — AUTH-ROSTER-RECLAIM: operator-side "agent-bus roster remove &lt;id&gt;" escape hatch -- filesys… (todo)
- [INVMINT-1](../../INVMINT/INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)
- [INVMINT-5](../../INVMINT/INVMINT-5--18f15aa9/task.md) — INVMINT-5: invite REVOCATION and LISTING over the same online operator surface (done)
- [TUI-33](../../TUI/TUI-33--9418cd01/task.md) — TUI-33: operator view -- remove an agent (ADMIN-11), typed confirmation, refusal visible (done)
- [f505fb57-25ab-46e1-a7a1-2ca5787529ab](../../AUTH/Any-roster-reclamation-path-must-ship-a-bound-on-distinc--f505fb57/task.md) — Any roster-reclamation path must ship a bound on distinct agent names in the SAME change… (todo)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-1](../ADMIN-1--db334b3c/task.md) — ADMIN-1: record the operator-console trust/control rulings D2-D7 in DECISIONS.md (done)
- [ADMIN-11-FU-CHECKPOINT](../ADMIN-11-FU-CHECKPOINT--22e0bdcb/task.md) — ADMIN-11-FU-CHECKPOINT: WALRoster.departed must be in the roster checkpoint snapshot if t… (todo)
- [ADMIN-11-FU-KEYS](../ADMIN-11-FU-KEYS--93d532ff/task.md) — ADMIN-11-FU-KEYS: operator agent-removal key table can be filled by already_removed resul… (todo)
- [ADMIN-11-FU-TESTS](../ADMIN-11-FU-TESTS--f1822eb8/task.md) — ADMIN-11-FU-TESTS: replay tests for duplicate and orphan tombstones in WALRoster.departed (todo)
- [TUI-33](../../TUI/TUI-33--9418cd01/task.md) — TUI-33: operator view -- remove an agent (ADMIN-11), typed confirmation, refusal visible (done)
- [TUI-33-FU-XKEY-DOCS](../../TUI/TUI-33-FU-XKEY-DOCS--a960c063/task.md) — TUI-33-FU-XKEY-DOCS: operator-key enumeration sentence missing the x remove-agent key (done)
- [TUI-36](../../TUI/TUI-36--67745bd9/task.md) — TUI-36: operator view -- pick the agent to act on from an operator-side agent list (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
