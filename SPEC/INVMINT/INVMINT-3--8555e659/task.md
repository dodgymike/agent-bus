# INVMINT-3: the invite-mint HTTP route on the running bus (NOT /v1/mint, which is message-id minting)

| Field | Value |
| --- | --- |
| Public id | `8555e659-597e-46b1-8571-032626c41271` |
| Key | INVMINT-3 |
| Epic | [INVMINT](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | BE |
| Section | backlog |
| Tags | — |
| Created | 2026-08-15T07:46:05.883274+00:00 |
| Updated | 2026-10-04T15:37:07.149670+00:00 |
| Completed | 2026-10-04T15:37:07.149654+00:00 |

## Proof command

```sh
go test -race -count=1 -run 'TestInviteMintRoute|TestInviteMintRejectsClientSuppliedSecret' ./internal/httpapi ./internal/invite
```

## Description

## UPDATED 2026-10-04 (planner) — supersedes the dependency and authentication text below where they conflict
- INVMINT-1 is DECIDED (DECISIONS.md 2026-10-04: operator principal, all operator actions). INVMINT-2 is superseded by AUTH-10 (done); AUTH-10-WIRING is done. The real blocker is now INVMINT-8 (the operator session plane + authmw operator arm). Relations updated accordingly.
- PATH: POST /v1/operator/invites/mint, mounted through INVMINT-8's operator mount helper as an ACTION route (operator bearer + certificate cross-check). The principal is read with OperatorPrincipalFromContext; an agent principal can never reach the handler. Not /v1/mint (message-id minting) — say why in the code comment.
- REQUEST STRUCT: {label, ttl_seconds, idempotency_key} and NOTHING else; DisallowUnknownFields; no map/RawMessage/any; a test pins the field set (as TestInviteMintRejectsClientSuppliedSecret pins invite.MintRequest).
- RESPONSE: {invite_id, bus_id, bus_cert_fingerprint, invite_secret, created_at, expires_at} — the same field names `agent-bus invite mint --json` uses (cmd/agent-bus/invite.go:329-362), so the CLI (INVMINT-4) can assemble the same invite blob `agent-busctl enrol` already accepts, filling bus_address from its own -bus-url.
- ATTRIBUTION: the invite record gains `minted_by` (the operator id, server-set from the principal, never from the body). On-disk change: CONTRACTS-ONDISK.md. invite.DecodeRecord uses DisallowUnknownFields (internal/invite/record.go:437), so an OLDER binary will DISCARD (loudly) any record carrying a new field after a rollback. Offline-minted invites never carry it (omitempty) and stay readable; online-minted ones become unredeemable after a rollback — fail-closed. Record that in DECISIONS.md.
- IDEMPOTENCY (invariant 10) — OPEN DECISION, recommendation: store a digest of (operator id, idempotency_key) and of the payload in the record (`mint_key_sha256`, `mint_payload_sha256`). Same key + same payload -> return the ORIGINAL invite_id/expires_at with `invite_secret` OMITTED and `secret_unavailable: true`: only the secret's digest is durable (invite.Minted, store.go:289-312), so the original secret cannot be re-disclosed after the first response — the operator revokes and re-mints. Same key + different payload -> 409, logged, no disconnect. This narrows "return the original result" for this one route and needs a DECISIONS.md entry; holding plaintext secrets in memory for retry was considered and rejected.
- BOUND: cap OPEN (unredeemed, unexpired) invites per bus (constant, documented); over the cap -> 429 with a fixed body. Decide the number in the DECISIONS.md entry.
- MintRequest (internal/invite/store.go:273) may gain server-set fields only (minted_by, idempotency digests); it must still have NO id and NO secret field. Editing the structural pin test makes this a GUARD change -> security gate mandatory.
- FILE BOUNDARY: internal/httpapi/operatorinvites.go (new) + its test, one mount line in internal/httpapi/server.go, internal/invite/{store.go,record.go,mint_test.go}, CONTRACTS-HTTP.md, CONTRACTS-ONDISK.md. Serial after INVMINT-8 (shared internal/httpapi/server.go). Can run IN PARALLEL with INVMINT-9/INVMINT-10 (disjoint files).

---
Add the HTTP route that lets the RUNNING bus mint an invite, authenticated by the operator principal from
INVMINT-2. BLOCKED ON INVMINT-1 and INVMINT-2.

The running bus is the only process that CAN do this without a stop: it already holds the data directory's
exclusive dirlock and owns the WAL. Minting appends an invite record through `internal/wal`'s two-phase
path; two processes appending to one log destroys it, and there is no version of that worth the
convenience.

## NAME COLLISION -- THE MOST LIKELY WAY THIS TASK GOES WRONG

`/v1/mint` ALREADY EXISTS (`internal/httpapi/messages.go:38` `RouteMint`, `client/messages.go:27`) and it
is MESSAGE-ID MINTING -- an agent reserving a message id/sequence before `/v1/send`, with its own
idempotency semantics (`internal/hub/mint.go:180` `MintRequest{Sender, Op, IdempotencyKey}`). It has
NOTHING to do with invites. DO NOT reuse that path. DO NOT extend that handler. DO NOT add an invite branch
to it. Choose a clearly distinct path and say in the code comment why the name is not `/v1/mint`, so the
next reader does not have to rediscover this.

## INVARIANT 1 MUST STAY STRUCTURAL -- THIS IS THE REVIEW CONDITION THAT MATTERS

Today `agent-bus invite mint` has NO `-invite-id` and NO `-invite-secret` flag, AND
`invite.MintRequest` (`internal/invite/store.go:273`) has NO FIELD for either -- it carries only `Label`
and `TTL`. That ABSENCE is what makes a client-supplied id IMPOSSIBLE rather than merely forbidden.
`TestInviteMintRejectsClientSuppliedSecret` (`internal/invite/mint_test.go:161`) pins it, and
`cmd/agent-bus/invite.go:212-218` records the reasoning: a supplied value is predictable to whoever wrote
the command line -- in a shell history, in a CI log, in a process list.

A REQUEST BODY FOR A NETWORK MINT ROUTE IS EXACTLY WHERE THAT PROPERTY IS LOST BY ACCIDENT. A decoded
struct with one extra field, or a passthrough into `invite.MintRequest`, silently converts a structural
guarantee into a validation rule that some later refactor drops. Requirements:
- the route's request struct carries NO id and NO secret field, and no map/`json.RawMessage`/`any`
  passthrough that could smuggle one;
- unknown fields are REJECTED, not ignored (`DisallowUnknownFields` or equivalent), so a client cannot
  probe for one;
- a test pins the request struct's field set the way `TestInviteMintRejectsClientSuppliedSecret` pins
  `MintRequest`'s. Structural, not a comment.

## The secret is a BEARER CREDENTIAL in a response body

Today its protection is a file mode the CLI enforces. Over the network it lands in a response body and from
there into a shell variable, a pipe, a CI log, a terminal scrollback. It must never be logged, never appear
in an error message, and never be echoed back on a retry path. The invite's ID is a name safe to log; the
SECRET is not. Existing code already draws that line (`agent-busctl` `--json` gains `invite_id`, not the
secret) -- follow it.

## Also required

- Read `INVARIANTS.md` invariants 1, 3, 4, 5, 6, 10 and 11 IN FULL; name them in your `kind=report` note.
- Invariant 4/5: the mint must be durable BEFORE the response is written. Never acknowledge an invite the
  bus could lose -- the operator would hand out a credential the bus does not know about.
- Invariant 10: a retried mint with the same idempotency key and the SAME payload returns the ORIGINAL
  result and does NOT mint a second invite; same key + DIFFERENT payload is rejected and logged; neither
  disconnects.
- Rate-limit or otherwise bound minting. An unbounded mint route recreates the ~4096-anonymous-enrolments
  roster-bricking failure that INVITE-GATE-ENFORCE (3cedcb7) closed, only authenticated.
- `CONTRACTS-HTTP.md` gains the route, its authentication, its request/response shape and its status codes.

## Scope

Route only. The CLI subcommand and `AGENT_PROTOCOL.md` entry are INVMINT-4 -- BUT see invariant 7: a
capability with no subcommand is the missing half. If -3 and -4 are worked separately, -4 must land before
the capability is announced as usable anywhere.

PROOF STATUS -- READ THIS BEFORE COMPLETING. The test named in `proof_cmd` DOES NOT EXIST YET; writing it is
part of this task's deliverable, not a pre-existing artefact. `scripts/proof-check.sh` will report VACUOUS
until it is written, and THAT VACUOUS IS THE RED OBSERVATION -- record it before you start. If the design
lands under a different test or command name, have spec-keeper UPDATE this task's `proof_cmd` to the real
name; DO NOT complete the task behind a proof naming a test nobody wrote. That mechanism has produced 88
broken proofs in this backlog and closed 2 tasks on targets that never existed.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [INVMINT-1](../INVMINT-1--1bed65a8/task.md)
- **blocked by** [INVMINT-8](../INVMINT-8--6cf2f907/task.md)
- **blocks** [ADMIN-10](../../ADMIN/ADMIN-10--958d66e8/task.md)
- **blocks** [INVMINT-4](../INVMINT-4--ea948fb0/task.md)
- **blocks** [INVMINT-5](../INVMINT-5--18f15aa9/task.md)
- **follow-up** [INVMINT-3-FU-409-DISAMBIG](../INVMINT-3-FU-409-DISAMBIG--15837cb4/task.md)
- **follow-up** [INVMINT-3-FU-WIRE-FP](../INVMINT-3-FU-WIRE-FP--322c061f/task.md)
- **follow-up** [INVMINT-3-FU-RETRY-BEFORE-VALIDATE](../INVMINT-3-FU-RETRY-BEFORE-VALIDATE--59a5a44d/task.md)
- **follow-up** [INVMINT-3-FU-TERMINAL-RESTART](../INVMINT-3-FU-TERMINAL-RESTART--986fb189/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-10](../../AUTH/AUTH-10--37993b49/task.md) — AUTH-10: An operator/admin principal -- the missing noun blocking AUTH-7, INVMINT and CON… (done)
- [AUTH-10-WIRING](../../AUTH/AUTH-10-WIRING--b11ef24c/task.md) — AUTH-10-WIRING: wire the operator principal into cmd/agent-bus/main.go — until this lands… (done)
- [INVITE-GATE-ENFORCE](../../INVITE/INVITE-GATE-ENFORCE--8297d7e2/task.md) — INVITE-GATE-ENFORCE: enforce invite-only enrolment (P0: anonymous roster exhaustion) (in_progress)
- [INVMINT-1](../INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)
- [INVMINT-10](../INVMINT-10--741d43af/task.md) — INVMINT-10: \`agent-bus operator whoami\` — the CLI for the online operator plane; \`operato… (done)
- [INVMINT-2](../INVMINT-2--ef18b37a/task.md) — INVMINT-2: introduce an OPERATOR PRINCIPAL — a bus-scoped, non-agent identity that can au… (superseded)
- [INVMINT-4](../INVMINT-4--ea948fb0/task.md) — INVMINT-4: the CLI subcommand for online invite minting + its AGENT_PROTOCOL.md entry (in… (done)
- [INVMINT-8](../INVMINT-8--6cf2f907/task.md) — INVMINT-8: operator ONLINE session plane, server side — /v1/operator/session/{begin,compl… (done)
- [INVMINT-9](../INVMINT-9--a1b1adba/task.md) — INVMINT-9: operator ONLINE session plane, client side — exported operator handshake in pa… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-12](../../ADMIN/ADMIN-12--f7078389/task.md) — ADMIN-12: AGENT_PROTOCOL.md has no entry for the TUI operator view (mint/list/revoke) (done)
- [INVMINT-1](../INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)
- [INVMINT-4](../INVMINT-4--ea948fb0/task.md) — INVMINT-4: the CLI subcommand for online invite minting + its AGENT_PROTOCOL.md entry (in… (done)
- [INVMINT-5](../INVMINT-5--18f15aa9/task.md) — INVMINT-5: invite REVOCATION and LISTING over the same online operator surface (done)
- [INVMINT-8](../INVMINT-8--6cf2f907/task.md) — INVMINT-8: operator ONLINE session plane, server side — /v1/operator/session/{begin,compl… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
