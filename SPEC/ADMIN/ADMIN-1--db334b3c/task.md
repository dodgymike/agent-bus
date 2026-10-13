# ADMIN-1: record the operator-console trust/control rulings D2-D7 in DECISIONS.md

| Field | Value |
| --- | --- |
| Public id | `db334b3c-50ca-432f-b3af-e0a2e699366d` |
| Key | ADMIN-1 |
| Epic | [ADMIN](../epic.md) |
| Status | done |
| Priority | P2 |
| Component | docs |
| Section | backlog |
| Tags | — |
| Created | 2026-08-08T10:55:23.121844+00:00 |
| Updated | 2026-10-13T13:52:03.174023+00:00 |
| Completed | 2026-10-13T13:52:03.174005+00:00 |

## Proof command

```sh
grep -Fq 'ADMIN: the console is the TUI, operator actions use the operator principal (D1-D7 status)' DECISIONS.md && bash scripts/doc-check.sh section DECISIONS.md "$(grep -F 'ADMIN: the console is the TUI, operator actions use the operator principal (D1-D7 status)' DECISIONS.md)" '- **D1**' '- **D2**' '- **D3**' '- **D4**' '- **D5**' '- **D6**' '- **D7**'
```

## Description

REPLACE 2026-10-09 (planner re-scope). Write ONE dated DECISIONS.md section whose heading is EXACTLY
    ## <date> -- ADMIN: the console is the TUI, operator actions use the operator principal (D1-D7 status)
containing seven bullets that each begin `- **D1**` .. `- **D7**`, each stating the CURRENT status of that ruling
with the dated entry that changed it: D1 OVERRULED (2026-08-16 ruling 2; 2026-10-01 TUI replaces console);
D2/D3/D4 per the operator's answer to Q2 (in force for the DM telemetry plane, or deferred with the trio);
D5 per Q1 (stands: co-located `agent-bus log` only; or narrowed: the operator principal may read the trail over
/v1/operator/audit, agents never); D6 OVERRULED (2026-08-16 ruling 1; INVMINT-1 2026-10-04); D7 unchanged
(`admin-control-schema` v1 reserved, unused while the trio is deferred). Also record: ADMIN-8's status route is
an OPERATOR route (INVMINT-1 scope: all operator actions; an agent gets only /v1/info and /healthz via ADMIN-2);
ADMIN-11 removal and AUTH-7 session clear are operator routes; ADMIN-5 and ADMIN-9 superseded (reasons below);
relay must not be imported; /v1/broadcast still 501 for telemetry purposes; the telemetry cost warning
verbatim from the epic if the trio stays. Do NOT edit earlier DECISIONS.md entries (append-only).

PROOF DISCIPLINE: confirm RED before the fix.

PROOF NOTE (spec-keeper, 2026-10-09): the heading is DATED, so it cannot be pinned verbatim in the
proof_cmd in advance -- doc-check.sh's heading match is exact-string (full ATX line, or heading text
alone), never a substring or regex, per scripts/doc-check.sh's section_range. The proof_cmd below
therefore (a) greps the file for the fixed, dateless heading text to confirm it exists and to extract
the REAL heading line as written, then (b) feeds that captured line to `doc-check.sh section` as the
heading argument (verbatim match against itself) with all seven `- **D1**`..`- **D7**` needles scoped
to that section. The implementer must finalise this once the entry is written: confirm the grep -F
match is unique (not also matching body prose that happens to repeat the heading text) before relying
on the captured line, and adjust the needle if DECISIONS.md ever quotes this heading elsewhere.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


_None recorded._

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-11](../ADMIN-11--07926508/task.md) — ADMIN-11: operator removes another agent from a running bus -- POST /v1/operator/agents/r… (done)
- [ADMIN-2](../ADMIN-2--786e0de1/task.md) — ADMIN-2: client.Info/Health/Discovery + \`agent-busctl status \[--json\]\`, shipped together… (done)
- [ADMIN-5](../ADMIN-5--fc0b4a88/task.md) — ADMIN-5: roster + live flow view from the console's OWN long-poll (/v1/wait) -- metadata… (superseded)
- [ADMIN-8](../ADMIN-8--7f550309/task.md) — ADMIN-8: GET /v1/operator/status -- operator-authenticated counters, exhaustive field-set… (done)
- [ADMIN-9](../ADMIN-9--8bb10db2/task.md) — ADMIN-9: the console enrols by redeeming an invite blob (BLOCKED on INVITE-GATE) (superseded)
- [AUTH-7](../../AUTH/AUTH-7--4ba67a7b/task.md) — AUTH-7: Operator/admin can clear one agent's active sessions without restarting the bus (done)
- [INVMINT-1](../../INVMINT/INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-2](../ADMIN-2--786e0de1/task.md) — ADMIN-2: client.Info/Health/Discovery + \`agent-busctl status \[--json\]\`, shipped together… (done)
- [ADMIN-3](../ADMIN-3--76bfce36/task.md) — ADMIN-3: \`agent-busadm serve\` -- loopback-only console with a capability token and an emb… (superseded)
- [ADMIN-6](../ADMIN-6--f92aa33f/task.md) — ADMIN-6: bounded, tail-tolerant STREAMING audit reader in internal/wal (no dir lock, torn… (done)
- [ADMIN-C1](../ADMIN-C1--9074f7f2/task.md) — ADMIN-C1: versioned control/telemetry schema in a new internal/adminctl -- unknown kinds… (blocked)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
