# CONV-AUTHZ-ADMIN: the ADMIN arm of membership change -- BLOCKED, there is no admin principal in this system

| Field | Value |
| --- | --- |
| Public id | `70dd573a-b63e-4f95-becb-c4a1df867431` |
| Key | CONV-AUTHZ-ADMIN |
| Epic | [CONV](../epic.md) |
| Status | todo |
| Priority | P3 |
| Component | conv |
| Section | backlog |
| Tags | — |
| Created | 2026-08-15T08:54:48.123237+00:00 |
| Updated | 2026-10-10T07:32:56.987197+00:00 |
| Completed | — |

## Proof command

```sh
go test -race -run 'TestConversationMembershipAdminAuthz' ./internal/httpapi ./internal/auth
```

## Status note

AUTH-10 (37993b49) shipped the operator/admin principal this task was blocked on; implement the admin arm against that operator principal (resolves reading (a) in this task's own ambiguity note, not the unbuilt agent-busadm console). Design left to the implementer.

## Description

**FILED BLOCKED ON PURPOSE. Do not start this by inventing an admin identity.**

The operator asked for "only the channel creator may change the receipient list, **or an admin**".

**THERE IS NO ADMIN PRINCIPAL IN THIS SYSTEM TODAY.** All authentication here is AGENT
authentication: every route authenticates except enrolment, session begin/complete, `/healthz` and
`/v1/info`, and all of it resolves to an agent. There is no non-agent identity to check against.

This is the **SECOND** request to depend on that gap. `INVMINT-2`
(`ef18b37a-72b5-4b00-865f-edac288a0659`, "introduce an OPERATOR PRINCIPAL -- a bus-scoped, non-agent
identity") was filed for exactly it, most naturally an operator client certificate under invariant
11's mTLS. A HARD `blocks` edge is wired from INVMINT-2 to this task.

**SCHEDULING REALITY, stated so nobody is surprised:** INVMINT-2 is P3 and is itself `blocked by`
INVMINT-1 (the invite-minting AUTHORITY MODEL decision). So this arm sits behind a blocked P3. If
CONV-SUCCESSION rules `ADMIN_ESCAPE_HATCH`, that chain becomes CONV's critical path and the operator
must be told.

**AMBIGUITY -- FLAG IT, DO NOT RESOLVE IT SILENTLY.** "Admin" may mean:
  (a) INVMINT-2's bus-scoped operator principal (an mTLS client certificate); or
  (b) the ADMIN epic's `agent-busadm` console -- which is UNBUILT, and whose D1 ruling is a browser
      console on LOOPBACK.
These are DIFFERENT principals with different trust properties. Loopback-console authority and a
certificate-bearing operator identity are not interchangeable, and picking one silently decides a
security boundary the operator has not been asked about.

Definition of done (once unblocked):
  1. Confirm which principal INVMINT-2 landed, and confirm with the OPERATOR that it is the "admin"
     they meant.
  2. Admin membership-change authorization, refusing everything that is neither creator nor that
     principal.
  3. Tests including a negative: an ordinary agent, however privileged-looking, is refused.
  4. CONTRACTS-HTTP.md + AGENT_PROTOCOL.md + CLI surface per invariant 7.

READ IN FULL: INVARIANTS.md invariants 3 and 11.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [AUTH-10](../../AUTH/AUTH-10--37993b49/task.md)
- **blocked by** [AUTH-10-WIRING](../../AUTH/AUTH-10-WIRING--b11ef24c/task.md)
- **blocked by** [INVMINT-2](../../INVMINT/INVMINT-2--ef18b37a/task.md)
- **relates to** [CONV-SUCCESSION](../CONV-SUCCESSION--422be55b/task.md)
- **relates to** [INVMINT-8](../../INVMINT/INVMINT-8--6cf2f907/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-10](../../AUTH/AUTH-10--37993b49/task.md) — AUTH-10: An operator/admin principal -- the missing noun blocking AUTH-7, INVMINT and CON… (done)
- [CONV-SUCCESSION](../CONV-SUCCESSION--422be55b/task.md) — CONV-SUCCESSION: creator-only mutation freezes a conversation when the creator's agent id… (done)
- [INVMINT-1](../../INVMINT/INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)
- [INVMINT-2](../../INVMINT/INVMINT-2--ef18b37a/task.md) — INVMINT-2: introduce an OPERATOR PRINCIPAL — a bus-scoped, non-agent identity that can au… (superseded)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-10](../../AUTH/AUTH-10--37993b49/task.md) — AUTH-10: An operator/admin principal -- the missing noun blocking AUTH-7, INVMINT and CON… (done)
- [AUTH-10-WIRING-DOCS](../../AUTH/AUTH-10-WIRING-DOCS--82724d91/task.md) — AUTH-10-WIRING-DOCS: six published sites still say the operator plane is unwired - correc… (done)
- [CONV-AUTHZ-CREATOR](../CONV-AUTHZ-CREATOR--4abd8589/task.md) — CONV-AUTHZ-CREATOR: only the creator may change the recipient list -- the arm that can sh… (done)
- [INVMINT-8](../../INVMINT/INVMINT-8--6cf2f907/task.md) — INVMINT-8: operator ONLINE session plane, server side — /v1/operator/session/{begin,compl… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
