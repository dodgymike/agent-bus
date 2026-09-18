# CONV-SUCCESSION: creator-only mutation freezes a conversation when the creator's agent id disappears

| Field | Value |
| --- | --- |
| Public id | `422be55b-8ba6-465a-947f-bf9ecc6de12c` |
| Key | CONV-SUCCESSION |
| Epic | [CONV](../epic.md) |
| Status | done |
| Priority | P2 |
| Component | conv |
| Section | backlog |
| Tags | — |
| Created | 2026-08-15T08:53:08.014144+00:00 |
| Updated | 2026-09-08T07:12:57.756081+00:00 |
| Completed | 2026-09-08T07:12:57.756064+00:00 |

## Proof command

```sh
test -f docs/conv/SUCCESSION-DECISION.md && grep -qE '^RULING: (ADMIN_ESCAPE_HATCH|SUCCESSION_TRANSFER|FROZEN_BY_DESIGN|CONVERSATION_EXPIRES)$' docs/conv/SUCCESSION-DECISION.md && grep -q 'INVMINT-2' docs/conv/SUCCESSION-DECISION.md && echo CONV_SUCCESSION_OK
```

## Description

DECISION TASK, raised by the CONSEQUENCE of the operator's answer rather than by the answer
itself. The operator said "only the channel creator may change the receipient list, or an admin".
That is clean; its implication is not.

**THE PROBLEM:** if only the creator may change membership, what happens when the creator's agent id
disappears? Two concrete ways that happens in THIS system, neither hypothetical:
  - an agent that never re-enrols;
  - a name whose SUFFIX ADVANCED, so `<bus>.planner-3` is gone and `<bus>.planner-4` is a
    DIFFERENT principal (invariant 2: ids are fully qualified; invariant 1: never reused). The new
    agent is NOT the old creator and must not inherit its rights by name.

The conversation then becomes **PERMANENTLY FROZEN**: nobody may add or remove anyone, ever. It is
also unbounded retained state, which feeds straight into CONV-LIFECYCLE.

CANDIDATE RULINGS (pick one, with reasoning):
  - `ADMIN_ESCAPE_HATCH` -- the admin arm is the intended remedy. **If this is the ruling, the admin
    principal becomes LOAD-BEARING rather than optional**, which materially sharpens the INVMINT-2
    dependency: CONV then cannot be considered complete on the creator arm alone, and INVMINT-2 (P3,
    itself blocked by INVMINT-1) is on CONV's critical path. Say so explicitly and tell the operator.
  - `SUCCESSION_TRANSFER` -- creator rights transfer by some rule. Specify it; note it is a NEW
    authorization concept the operator did not ask for.
  - `FROZEN_BY_DESIGN` -- acceptable, membership is immutable after the creator leaves. Then state
    what bounds the retained state.
  - `CONVERSATION_EXPIRES` -- the lifecycle rule collects it. Coordinate with CONV-LIFECYCLE.

Definition of done:
  1. docs/conv/SUCCESSION-DECISION.md with a `RULING:` line from the set above, the reasoning, and
     an explicit statement of whether INVMINT-2 is thereby on CONV's critical path.
  2. Explicit treatment of the suffix-advance case -- a re-enrolled agent with a NEW suffix must NOT
     inherit creator rights.
  3. Reported to the operator; a DECISIONS.md entry.

Parallel-safety: design only.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **relates to** [CONV-EXPIRY-SWEEP](../CONV-EXPIRY-SWEEP--0761fcee/task.md)
- **relates to** [CONV-AUTHZ-ADMIN](../CONV-AUTHZ-ADMIN--70dd573a/task.md)
- **relates to** [CONV-AUTHZ-CREATOR](../CONV-AUTHZ-CREATOR--4abd8589/task.md)
- **relates to** [CONV-LIFECYCLE](../CONV-LIFECYCLE--fe5d14d5/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CONV-LIFECYCLE](../CONV-LIFECYCLE--fe5d14d5/task.md) — CONV-LIFECYCLE: decide whether a conversation ENDS, whether a participant may LEAVE, and… (done)
- [INVMINT-1](../../INVMINT/INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (todo)
- [INVMINT-2](../../INVMINT/INVMINT-2--ef18b37a/task.md) — INVMINT-2: introduce an OPERATOR PRINCIPAL — a bus-scoped, non-agent identity that can au… (superseded)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CONV-AUTHZ-ADMIN](../CONV-AUTHZ-ADMIN--70dd573a/task.md) — CONV-AUTHZ-ADMIN: the ADMIN arm of membership change -- BLOCKED, there is no admin princi… (blocked)
- [CONV-AUTHZ-CREATOR](../CONV-AUTHZ-CREATOR--4abd8589/task.md) — CONV-AUTHZ-CREATOR: only the creator may change the recipient list -- the arm that can sh… (done)
- [CONV-EXPIRY-SWEEP](../CONV-EXPIRY-SWEEP--0761fcee/task.md) — CONV-EXPIRY-SWEEP: implement the idle-TTL conversation collector ruled by CONV-LIFECYCLE (done)
- [CONV-LIFECYCLE](../CONV-LIFECYCLE--fe5d14d5/task.md) — CONV-LIFECYCLE: decide whether a conversation ENDS, whether a participant may LEAVE, and… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
