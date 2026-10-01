# ADMIN-1: record the operator-console trust/control rulings D2-D7 in DECISIONS.md

| Field | Value |
| --- | --- |
| Public id | `db334b3c-50ca-432f-b3af-e0a2e699366d` |
| Key | ADMIN-1 |
| Epic | [ADMIN](../epic.md) |
| Status | blocked |
| Priority | P2 |
| Component | docs |
| Section | backlog |
| Tags | — |
| Created | 2026-08-08T10:55:23.121844+00:00 |
| Updated | 2026-10-01T20:39:46.817165+00:00 |
| Completed | — |

## Proof command

```sh
grep -Fq 'ADMIN: the operator console is LOCAL, CONSENT-BASED and READ-FIRST (D2-D7)' DECISIONS.md && test "$(grep -cE '^- \*\*D[2-7]\*\*' DECISIONS.md)" = 6
```

## Status note

BLOCKED on INVITE-GATE (05a5216d, P0 todo). UNBLOCK WHEN INVITE-GATE CLOSES; the epic's sequencing ruling is in the ADMIN epic description -- read it before clearing this flag. Same blocker and same reason as ADMIN-9. This task is docs-only and harmless in itself; what is being guarded is the SIGNAL. An agent that claims an ADMIN task reasonably concludes the epic is live, and the NEXT claim after this one is not docs-only -- it is a console holding fleet-wide credentials against a bus anyone can currently enrol against. The sequencing ruling was prose in an epic description, and claim-next cannot read prose: `blocked` is the mechanism that enforces it. Also lowered P1 -> P2 so nothing in the epic sits above the band the operator ruled. CLEARING THIS DOES NOT CLEAR THE EPIC: ADMIN-9 (INVITE-GATE), ADMIN-10 (ruled out by D6) and ADMIN-11 (AUTH-4) are blocked INDEPENDENTLY on their own blockers and must each be judged on their own.

## Description

DEPENDENCIES: none. BLOCKS EVERYTHING ELSE IN THE ADMIN EPIC -- no console code lands before the rulings are written down.

NOTE (2026-10-01, spec-keeper, per the TUI-1 ruling "TUI replaces console" -- DECISIONS.md "2026-10-01 -- TUI: terminal interface vs the browser console"): this task's scope is MIXED. D1 (the browser-transport ruling) and the "name agent-busadm in the CONTRACTS.md index" deliverable are DROPPED -- ADMIN-3's browser surface is superseded outright and D1 has nothing left to govern. D2-D7 are transport-agnostic control decisions that remain in force, now serving the TUI instead of a browser console. The description and proof below reflect this: D2-D7 only, no CONTRACTS.md/agent-busadm requirement.

Write a dated DECISIONS.md section whose heading is EXACTLY (the proof pins this string, so do not paraphrase it):

    ## <date> -- ADMIN: the operator console is LOCAL, CONSENT-BASED and READ-FIRST (D2-D7)

and inside it, six bullets that each BEGIN `- **D2**` ... `- **D7**` (the proof counts exactly 6 such lines):

- **D2** the reporter is an `agent-busctl report` subcommand, not a third binary.
- **D3** ADVISORY LEASE: bounded, expires, does NOT survive restart. Cost accepted -- if the console is down, telemetry stops; that is fail-closed on a control channel, and a stolen console credential buys an attacker only until the lease expires. Durable standing configuration was EXPLICITLY REJECTED (it would need a new durable record type, let a remote party permanently alter a node's behaviour, and make revocation a distributed problem).
- **D4** authorisation is a LOCAL ALLOW-LIST of admin agent ids per node. No new bus authority, no new route, no role tier.
- **D5** NO REMOTE AUDIT READING. Co-located filesystem read only: the audit log is the bus's complete social graph, and reading it stays an operator/filesystem capability exactly as invite-minting already is.
- **D6** NO ONLINE INVITE MINT. `agent-bus invite mint` takes the exclusive dirlock and needs the bus stopped; the console links to the command instead.
- **D7** the control-message schema gets its OWN reserved namespace, `admin-control-schema` (v1 reserved 2026-08-08), so it can never be confused with `signing-format-version` or `ondisk-format-version`.

Also record the epic-wide constraints: relay must not be imported (`TestHandshakeHandlerIsNotWiredIntoAnyMux` fails the build if any package outside `internal/relay` imports it), `/v1/broadcast` answers 501 so telemetry must be DM, the telemetry cost warning (two round trips + a fsynced durable write + a permanent audit record + a never-reusable sequence number per sample; ten nodes at 1/s is ~864k permanent records a day saying "fine" -- this bus is engineered never to lose a message, which makes it a poor telemetry sink), and the fact that the console is a NEW concentration of privilege created by the request rather than by the implementation.

Do NOT add `cmd/agent-busadm` to CONTRACTS.md. That binary and its D1 transport ruling are superseded by TUI-1 (the TUI replaces the console); no browser-facing binary ships, so there is nothing to index.

PROOF DISCIPLINE: the proof pins the exact heading text and counts the six `- **Dn**` bullets rather than grepping the word "admin" (an incidental match elsewhere in DECISIONS.md would green-light nothing). CONFIRM IT IS RED BEFORE THE FIX and quote scripts/proof-check.sh's verdict; a doc proof never observed failing is not evidence.

SEQUENCING (epic-wide, operator-decided): must not start before INVITE-GATE (05a5216d) lands -- enrolment is currently open, so this console would hold fleet-wide credentials against a bus anyone can enrol against.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


_None recorded._

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-10](../ADMIN-10--958d66e8/task.md) — ADMIN-10: online invite mint from the console (BLOCKED -- ruled out for now by D6; filed… (blocked)
- [ADMIN-11](../ADMIN-11--07926508/task.md) — ADMIN-11: remove an agent from the console (BLOCKED on AUTH-4) (blocked)
- [ADMIN-3](../ADMIN-3--76bfce36/task.md) — ADMIN-3: \`agent-busadm serve\` -- loopback-only console with a capability token and an emb… (superseded)
- [ADMIN-9](../ADMIN-9--8bb10db2/task.md) — ADMIN-9: the console enrols by redeeming an invite blob (BLOCKED on INVITE-GATE) (blocked)
- [AUTH-4](../../AUTH/AUTH-4--a853261d/task.md) — AUTH-4: POST /v1/leave -- leave / revocation (done)
- [INVITE-GATE](../../INVITE/INVITE-GATE--05a5216d/task.md) — INVITE-GATE: POST /v1/enroll REQUIRES a valid invite and fails closed; invite consumption… (done)
- [TUI-1](../../TUI/TUI-1--3ea68265/task.md) — TUI-1: DECIDE whether the terminal interface REPLACES ADMIN's browser console (D1) or com… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-2](../ADMIN-2--786e0de1/task.md) — ADMIN-2: client.Info/Health/Discovery + \`agent-busctl status \[--json\]\`, shipped together… (todo)
- [ADMIN-3](../ADMIN-3--76bfce36/task.md) — ADMIN-3: \`agent-busadm serve\` -- loopback-only console with a capability token and an emb… (superseded)
- [ADMIN-6](../ADMIN-6--f92aa33f/task.md) — ADMIN-6: bounded, tail-tolerant STREAMING audit reader in internal/wal (no dir lock, torn… (todo)
- [ADMIN-C1](../ADMIN-C1--9074f7f2/task.md) — ADMIN-C1: versioned control/telemetry schema in a new internal/adminctl -- unknown kinds… (todo)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
