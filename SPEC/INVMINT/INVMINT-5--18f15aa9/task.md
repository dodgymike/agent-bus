# INVMINT-5: invite REVOCATION and LISTING over the same online operator surface

| Field | Value |
| --- | --- |
| Public id | `18f15aa9-f3e9-408f-86d9-731e065d2523` |
| Key | INVMINT-5 |
| Epic | [INVMINT](../epic.md) |
| Status | done |
| Priority | P2 |
| Component | BE |
| Section | backlog |
| Tags | — |
| Created | 2026-08-15T07:46:06.417673+00:00 |
| Updated | 2026-10-04T15:38:25.824874+00:00 |
| Completed | 2026-10-04T15:38:25.824858+00:00 |

## Proof command

```sh
go test -race -count=1 -run "TestInviteAdminRevokeAndList" ./internal/httpapi ./internal/invite ./client ./cmd/agent-bus
```

## Description

## UPDATED 2026-10-04 (planner) — supersedes the text below where they conflict
- Blocked by INVMINT-3 and INVMINT-4 (it extends their files: operatorinvites.go, client/operatorinvite.go, cmd/agent-bus/operator_invite.go). CLI is `agent-bus operator invite list|revoke` (binary decided in INVMINT-10); proof package list changed from ./cmd/agent-busctl to ./cmd/agent-bus.
- Routes: GET /v1/operator/invites (list), POST /v1/operator/invites/revoke {invite_id, reason} — ACTION routes via INVMINT-8's mount helper.
- invite.Store has Lookup and Revoke but NO List (internal/invite/store.go); add List returning records sorted by created_at, never the secret digest on the wire.
- Revoke semantics are DECISIONS.md E5 (already implemented in Store.Revoke, store.go:436-447): already-revoked is an idempotent success; already-REDEEMED is refused and does NOT cascade (cascade is AUTH-4). The enrolment path's one-indistinguishable-refusal rule (INVITE-HARDEN) protects an ANONYMOUS caller; this surface is operator-authenticated and the list already shows state, so distinct revoke outcomes here are not an oracle — state that in CONTRACTS-HTTP.md.
- Record: revocation of an online-minted invite carries `revoked_by` (operator id) — same rollback note as INVMINT-3.
- Relates to DOCS-11 (offline `agent-bus invite revoke`, not implemented) and INVITE-REVOKE (its escalated cascade question is already answered by E5).

---
Once the running bus can mint, it should also be able to REVOKE and LIST invites without a stop. BLOCKED ON
INVMINT-3 (and transitively on INVMINT-1/-2).

This is the task most likely to be descoped, and that is fine -- it is filed so the decision is explicit
rather than forgotten. Complete it, or close it with a reason.

## Why it belongs in this epic

Invariant 3 requires invites to be single-use, EXPIRING AND REVOCABLE. Revocation that needs a bus stop is
the same operational gap as minting that needs a bus stop, with a worse profile: you revoke an invite
precisely when you believe it has LEAKED, and "schedule a maintenance window first" is the wrong answer to
a leaked credential. Arguably revocation is the stronger case for this epic than minting is -- minting has
the pre-minted-pool workaround (see the epic description), and revocation has no equivalent.

## Requirements

- Same operator principal, same authentication, same fail-closed posture as INVMINT-3.
- LISTING MUST NOT DISCLOSE SECRETS. List invite IDs, labels, TTL/expiry and spent/revoked state -- never
  the secret, not even truncated. The label is "an operator note... never echoed to a client"
  (`internal/invite/store.go:274-276`); listing to the OPERATOR is a different audience, but say so
  explicitly rather than letting it happen by default.
- Revocation is durable (invariants 4/5) and idempotent: revoking an already-revoked invite is a legitimate
  retry, returns the original result, and does NOT disconnect (invariant 10).
- Do NOT introduce a which-sentinel oracle. Enrolment already collapses its refusals to a single
  `invite not accepted` with no oracle distinguishing spent from revoked from unknown from expired --
  verified behaviour, and a listing/revocation surface must not hand an attacker the distinction the
  enrolment path deliberately withholds. Check whether an existing test pins that collapse before you
  change anything near it.
- Invariant 7: subcommand + `AGENT_PROTOCOL.md` entry in this task. `CONTRACTS-HTTP.md` and
  `CONTRACTS-CLI.md` updated.
- Note the offline contrast: `agent-bus peer list` writes nothing yet STILL takes the dirlock, because a
  read racing an append can see a half-written tail record (`CONTRACTS-CLI.md:311-316`). An ONLINE listing
  is served by the process that owns the log, so it does not have that problem -- but say so, do not assume
  it.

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
- **blocked by** [INVMINT-3](../INVMINT-3--8555e659/task.md)
- **blocked by** [INVMINT-4](../INVMINT-4--ea948fb0/task.md)
- **blocks** [INVMINT-11](../INVMINT-11--e0e64bd8/task.md)
- **follow-up** [b813eaeb-351c-4287-870b-a1684e085b88](../Exit-11-remedy-interpolates-an-invite-id-validated-only--b813eaeb/task.md)
- **follow-up** [dfd46bd6-343b-4359-83e7-8c1d085cc3c3](../../DUR/TestClientCertConcurrentCreationYieldsOne-flakes-under-f--dfd46bd6/task.md)
- **follow-up** [f4ff80c3-a8a5-4fcb-afbd-07ef40d6d7a9](../Stale-once-INVITE-REVOKE-exists-strings-in-cmd-agent-bus--f4ff80c3/task.md)
- **follow-up** [fa75953c-59aa-4825-8ecf-ce34825eb335](../Count-invite-records-discarded-on-WAL-replay-and-report--fa75953c/task.md)
- **relates to** [DOCS-11](../../DOCS/DOCS-11--a434830e/task.md)
- **relates to** [INVITE-REVOKE](../../INVITE/INVITE-REVOKE--d9def083/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-4](../../AUTH/AUTH-4--a853261d/task.md) — AUTH-4: POST /v1/leave -- leave / revocation (done)
- [DOCS-11](../../DOCS/DOCS-11--a434830e/task.md) — DOCS-11: Invite revocation is documented in three places and implemented in none (todo)
- [INVITE-HARDEN](../../INVITE/INVITE-HARDEN--d250d0dd/task.md) — INVITE-HARDEN: constant-time invite-secret comparison and ONE indistinguishable failure r… (in_progress)
- [INVITE-REVOKE](../../INVITE/INVITE-REVOKE--d9def083/task.md) — INVITE-REVOKE: durably revoke an un-redeemed invite, and state what revocation does to an… (todo)
- [INVMINT-1](../INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)
- [INVMINT-10](../INVMINT-10--741d43af/task.md) — INVMINT-10: \`agent-bus operator whoami\` — the CLI for the online operator plane; \`operato… (done)
- [INVMINT-3](../INVMINT-3--8555e659/task.md) — INVMINT-3: the invite-mint HTTP route on the running bus (NOT /v1/mint, which is message-… (done)
- [INVMINT-4](../INVMINT-4--ea948fb0/task.md) — INVMINT-4: the CLI subcommand for online invite minting + its AGENT_PROTOCOL.md entry (in… (done)
- [INVMINT-8](../INVMINT-8--6cf2f907/task.md) — INVMINT-8: operator ONLINE session plane, server side — /v1/operator/session/{begin,compl… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-10](../../ADMIN/ADMIN-10--958d66e8/task.md) — ADMIN-10: TUI operator view — mint an invite from the TUI on a running bus, using the ope… (done)
- [ADMIN-11](../../ADMIN/ADMIN-11--07926508/task.md) — ADMIN-11: operator removes another agent from a running bus -- POST /v1/operator/agents/r… (done)
- [INVMINT-11](../INVMINT-11--e0e64bd8/task.md) — INVMINT-11: TUI operator view — LIST and REVOKE invites (follow-up to ADMIN-10's mint vie… (done)
- [b813eaeb-351c-4287-870b-a1684e085b88](../Exit-11-remedy-interpolates-an-invite-id-validated-only--b813eaeb/task.md) — Exit-11 remedy interpolates an invite id validated only by serverIDPattern (done)
- [dfd46bd6-343b-4359-83e7-8c1d085cc3c3](../../DUR/TestClientCertConcurrentCreationYieldsOne-flakes-under-f--dfd46bd6/task.md) — TestClientCertConcurrentCreationYieldsOne flakes under full-suite load: worker sees a pri… (todo)
- [f4ff80c3-a8a5-4fcb-afbd-07ef40d6d7a9](../Stale-once-INVITE-REVOKE-exists-strings-in-cmd-agent-bus--f4ff80c3/task.md) — Stale once INVITE-REVOKE exists strings in cmd/agent-bus/invite.go:347,862,871 (done)
- [fa75953c-59aa-4825-8ecf-ce34825eb335](../Count-invite-records-discarded-on-WAL-replay-and-report--fa75953c/task.md) — Count invite records discarded on WAL replay and report the count at startup (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
