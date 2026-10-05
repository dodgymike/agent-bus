# ADMIN-10: TUI operator view — mint an invite from the TUI on a running bus, using the operator identity

| Field | Value |
| --- | --- |
| Public id | `958d66e8-ca91-474d-882a-019cab86d468` |
| Key | ADMIN-10 |
| Epic | [ADMIN](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | admin |
| Section | backlog |
| Tags | — |
| Created | 2026-08-08T10:55:29.069991+00:00 |
| Updated | 2026-10-05T22:10:17.570168+00:00 |
| Completed | 2026-10-05T22:10:17.570153+00:00 |

## Proof command

```sh
go test -race -count=1 -run 'TestTUIOperatorMint' ./cmd/agent-bus-tui
```

## Description

## REWRITTEN 2026-10-04 (planner). The original text below is HISTORY: D6 was overruled (DECISIONS.md 2026-08-16), INVMINT-1 is decided (2026-10-04), and the TUI replaced the browser console (2026-10-01), so `cmd/agent-busadm` and the old negative proof are dead.

## Goal
An operator mints an invite from agent-bus-tui against a RUNNING bus, authenticated as the OPERATOR principal (not the TUI's enrolled agent identity).

## Deliverable
- A new TUI view (next free view key; update the key legend), reachable only when an operator identity is configured: -operator-identity-dir / AGENT_BUS_OPERATOR_IDENTITY_DIR plus the same URL/fingerprint/operator-id settings `agent-bus operator whoami` uses (INVMINT-10). Without one, the view shows the offline setup commands (keygen, add) and nothing else — no side door.
- The view shows who it is connected as (client.(*Operator).WhoAmI) and offers "mint invite": label + TTL inputs, then client.(*Operator).MintInvite (INVMINT-4).
- SECRET HANDLING: the blob is shown ONCE in a dedicated panel that is NOT appended to any scrollback/history buffer; it is cleared from the model on dismiss; "save" writes it O_EXCL mode 0600 to a path the operator types; it is never logged, never in an error string, never in the status line. The invite_id (safe) may stay on screen.
- Every server-supplied string passes client.TerminalSafe before rendering.
- The operator identity dir must differ from the TUI's agent identity dir; refuse the same path with a clear message (operator add would also refuse a shared certificate).

## Acceptance
- TestTUIOperatorMint: model-level test against a stub bus — mint succeeds, the secret appears only in the one-time panel, is absent from the model after dismiss, a saved file is 0600 and refuses to overwrite; with no operator identity configured the view offers no mint action.
- TestTUIUsesClientPackageOnly and TestBusctlNeverPrompts still green.
- Docs: the agent-bus-tui sections of CONTRACTS-CLI.md and AGENT_PROTOCOL.md gain the operator view.

## File boundary
cmd/agent-bus-tui/operator.go (new), cmd/agent-bus-tui/operator_test.go (new), cmd/agent-bus-tui/main.go (flags/env, view registration), the agent-bus-tui sections of CONTRACTS-CLI.md and AGENT_PROTOCOL.md. Blocked by INVMINT-4. Can run in parallel with INVMINT-5 (disjoint files).

---
BLOCKED -- RULED OUT FOR NOW BY D6. Filed deliberately so the reasoning survives and nobody re-derives it
from scratch, or worse, implements it without noticing the constraint.

D6: `agent-bus invite mint` takes the EXCLUSIVE data-directory lock and therefore requires the bus to be
STOPPED. A console that is by design a read-first, always-on observer cannot stop the node it is observing in
order to mint an invite, and a mint path that did not take the dirlock would be writing to a directory another
process owns exclusively.

WHAT SHIPS INSTEAD (and what the proof pins today): the console LINKS TO THE COMMAND -- it shows the exact
`agent-bus invite mint` invocation for the selected node and states that the bus must be stopped. The proof is
therefore a NEGATIVE plus a positive: the console has no online mint path, and it does display the command.

UNBLOCKING WOULD REQUIRE a decision recorded in DECISIONS.md about minting without the exclusive dirlock (for
example an in-server authenticated mint route), which is a change to how invites -- the system's trust anchor --
are created. That is a security-gate conversation, not an implementation detail.

SEQUENCING (epic-wide, operator-decided): must not start before INVITE-GATE (05a5216d) lands -- enrolment is currently open, so this console would hold fleet-wide credentials against a bus anyone can enrol against.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [INVMINT-3](../../INVMINT/INVMINT-3--8555e659/task.md)
- **blocked by** [INVMINT-4](../../INVMINT/INVMINT-4--ea948fb0/task.md)
- **blocks** [INVMINT-11](../../INVMINT/INVMINT-11--e0e64bd8/task.md)
- **follow-up** [TUI-31](../../TUI/TUI-31--e853c875/task.md)
- **follow-up** [ADMIN-12](../ADMIN-12--f7078389/task.md)
- **relates to** [TUI-4](../../TUI/TUI-4--11898d9b/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [INVITE-GATE](../../INVITE/INVITE-GATE--05a5216d/task.md) — INVITE-GATE: POST /v1/enroll REQUIRES a valid invite and fails closed; invite consumption… (done)
- [INVMINT-1](../../INVMINT/INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)
- [INVMINT-10](../../INVMINT/INVMINT-10--741d43af/task.md) — INVMINT-10: \`agent-bus operator whoami\` — the CLI for the online operator plane; \`operato… (done)
- [INVMINT-4](../../INVMINT/INVMINT-4--ea948fb0/task.md) — INVMINT-4: the CLI subcommand for online invite minting + its AGENT_PROTOCOL.md entry (in… (done)
- [INVMINT-5](../../INVMINT/INVMINT-5--18f15aa9/task.md) — INVMINT-5: invite REVOCATION and LISTING over the same online operator surface (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-1](../ADMIN-1--db334b3c/task.md) — ADMIN-1: record the operator-console trust/control rulings D2-D7 in DECISIONS.md (blocked)
- [ADMIN-12](../ADMIN-12--f7078389/task.md) — ADMIN-12: AGENT_PROTOCOL.md has no entry for the TUI operator view (mint/list/revoke) (todo)
- [INVMINT-11](../../INVMINT/INVMINT-11--e0e64bd8/task.md) — INVMINT-11: TUI operator view — LIST and REVOKE invites (follow-up to ADMIN-10's mint vie… (done)
- [TUI-31](../../TUI/TUI-31--e853c875/task.md) — TUI-31: participant.go/monitor.go tab legends do not list key 5 (operator view) (todo)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
