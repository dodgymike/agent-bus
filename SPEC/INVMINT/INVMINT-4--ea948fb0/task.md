# INVMINT-4: the CLI subcommand for online invite minting + its AGENT_PROTOCOL.md entry (invariant 7)

| Field | Value |
| --- | --- |
| Public id | `ea948fb0-4b9c-43ba-84cf-803abefc0542` |
| Key | INVMINT-4 |
| Epic | [INVMINT](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | CLI |
| Section | backlog |
| Tags | — |
| Created | 2026-08-15T07:46:06.114378+00:00 |
| Updated | 2026-10-04T15:37:49.429245+00:00 |
| Completed | 2026-10-04T15:37:49.429228+00:00 |

## Proof command

```sh
go test -race -count=1 -run 'TestInviteMintOnline' ./cmd/agent-bus ./client && grep -q 'mint an invite without stopping the bus' AGENT_PROTOCOL.md && echo INVMINT4_OK
```

## Description

## UPDATED 2026-10-04 (planner) — supersedes the text below where they conflict
- BINARY DECIDED in INVMINT-10: `agent-bus operator invite mint` (server binary, `operator` noun). Not agent-busctl (agent surface). The proof's package list changes from ./cmd/agent-busctl to ./client accordingly. The offline `agent-bus invite mint` is UNCHANGED.
- Blocked by INVMINT-3 (route) and INVMINT-10 (operator CLI dispatch + connection flags, which this reuses).
- CLIENT: client.(*Operator).MintInvite(ctx, label, ttl) returning a typed result whose secret field has a redacting String()/GoString(); the idempotency key is generated client-side with crypto/rand per invocation and reused on that invocation's retries.
- OUTPUT: the assembled invite blob (same shape as offline mint --json, bus_address = -bus-url) is written ONLY to `-out <path>` created O_EXCL mode 0600, or to stdout only when `-out -` is given explicitly. Default --json reports invite_id/expires_at/out path and NOT the secret. A `secret_unavailable` retry result tells the operator to revoke and re-mint (exit code documented).
- Never prompts. Exit codes appended to the operator table in CONTRACTS-CLI.md.
- FILE BOUNDARY: client/operatorinvite.go (+test), cmd/agent-bus/operator_invite.go (+test), small dispatch edit in cmd/agent-bus/operator.go, CONTRACTS-CLI.md, AGENT_PROTOCOL.md (operator section from INVMINT-10).

---
Ship the operator-facing command that drives INVMINT-3's route, plus its documentation. BLOCKED ON
INVMINT-3.

INVARIANT 7: nobody hand-writes HTTP -- the compiled Go CLI is THE client. Every capability ships with its
subcommand and its `AGENT_PROTOCOL.md` entry IN THE SAME TASK. A capability with no subcommand is the
missing half of the task, not a follow-up. `scripts/bus-*.sh` wrappers are RETIRED and only
`bus-serve.sh` survives -- DO NOT add one.

## Which binary?

Decide and justify in the code comment. The existing split is real and load-bearing:
- `agent-bus invite mint` is on the SERVER binary because its input is filesystem access (E4);
- `agent-bus healthcheck` is on the SERVER binary and is "deliberately not part of `agent-busctl`: an agent
  never runs it, since it needs no session, no enrolment and no identity" (`CONTRACTS-CLI.md:271-276`);
- `agent-busctl` holds the agent-facing surface and speaks pinned mTLS through the `client/` package.

An ONLINE mint needs a network client and the operator principal's credential, not filesystem access -- so
it does not obviously belong with the offline `invite mint`. Whichever you choose, the OFFLINE
`agent-bus invite mint` MUST KEEP WORKING UNCHANGED: it is the bootstrap path (there is no operator
credential before the bus has an identity) and it is the documented fallback.

## Requirements

- `--json` output, stable documented exit codes, never an interactive prompt (all three audiences:
  human interactive, agent shelling out, agent embedding -- which is why client code cannot live under
  `internal/`).
- The SECRET must not be printed unless explicitly requested, must never be logged, and the human output
  should name the invite's ID (safe to log) not its secret. Follow the existing `invite_id` precedent.
- If the command writes the invite blob to a file, it creates it `0600` -- do not make the operator
  discover the mode check the hard way (see INVMINT-7).
- Exit codes documented in `CONTRACTS-CLI.md`, alongside the existing `agent-bus invite mint` table.
- `AGENT_PROTOCOL.md` gains the entry. `CONTRACTS-CLI.md` gains the flags/exit codes.
  `CONTRACTS-HTTP.md` was updated by INVMINT-3.

## Proof

Two halves: the CLI test AND a doc line. The doc half pins the literal phrase
`mint an invite without stopping the bus` in `AGENT_PROTOCOL.md` -- a phrase chosen because it cannot match
incidentally. Baseline observed RED by spec-keeper at filing (2026-08-15):
`grep -c 'mint an invite without stopping the bus' AGENT_PROTOCOL.md` = 0. A grep proof that passes on an
incidental match elsewhere in the file is the more dangerous proof family; confirm RED before the fix.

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
- **blocked by** [INVMINT-10](../INVMINT-10--741d43af/task.md)
- **blocked by** [INVMINT-3](../INVMINT-3--8555e659/task.md)
- **blocks** [ADMIN-10](../../ADMIN/ADMIN-10--958d66e8/task.md)
- **blocks** [INVMINT-5](../INVMINT-5--18f15aa9/task.md)
- **follow-up** [INVMINT-4-FU-FP-PINSET-WARN](../INVMINT-4-FU-FP-PINSET-WARN--4e00e5e3/task.md)
- **follow-up** [INVMINT-4-FU-LABEL-IN-BLOB](../INVMINT-4-FU-LABEL-IN-BLOB--9faae0c1/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [INVMINT-10](../INVMINT-10--741d43af/task.md) — INVMINT-10: \`agent-bus operator whoami\` — the CLI for the online operator plane; \`operato… (done)
- [INVMINT-3](../INVMINT-3--8555e659/task.md) — INVMINT-3: the invite-mint HTTP route on the running bus (NOT /v1/mint, which is message-… (done)
- [INVMINT-7](../INVMINT-7--174c7ba9/task.md) — INVMINT-7: document the pre-minted-invite pool recipe, with the 0600 mode built in (quick… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-10](../../ADMIN/ADMIN-10--958d66e8/task.md) — ADMIN-10: TUI operator view — mint an invite from the TUI on a running bus, using the ope… (done)
- [INVMINT-10](../INVMINT-10--741d43af/task.md) — INVMINT-10: \`agent-bus operator whoami\` — the CLI for the online operator plane; \`operato… (done)
- [INVMINT-3](../INVMINT-3--8555e659/task.md) — INVMINT-3: the invite-mint HTTP route on the running bus (NOT /v1/mint, which is message-… (done)
- [INVMINT-3-FU-409-DISAMBIG](../INVMINT-3-FU-409-DISAMBIG--15837cb4/task.md) — INVMINT-3-FU-409-DISAMBIG: CLI distinguishes key-reuse 409 from in-flight 409 (done)
- [INVMINT-3-FU-WIRE-FP](../INVMINT-3-FU-WIRE-FP--322c061f/task.md) — INVMINT-3-FU-WIRE-FP: wire httpapi.Options.BusCertFingerprint in cmd/agent-bus/main.go (done)
- [INVMINT-4-FU-FP-PINSET-WARN](../INVMINT-4-FU-FP-PINSET-WARN--4e00e5e3/task.md) — INVMINT-4-FU-FP-PINSET-WARN: warn when the bus-reported certificate fingerprint is not in… (done)
- [INVMINT-4-FU-LABEL-IN-BLOB](../INVMINT-4-FU-LABEL-IN-BLOB--9faae0c1/task.md) — INVMINT-4-FU-LABEL-IN-BLOB: the operator label is written into the invite blob handed to… (done)
- [INVMINT-5](../INVMINT-5--18f15aa9/task.md) — INVMINT-5: invite REVOCATION and LISTING over the same online operator surface (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
