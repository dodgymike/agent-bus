# INVMINT-10: \`agent-bus operator whoami\` — the CLI for the online operator plane; \`operator add\` prints the bus id and certificate fingerprint to pin; operator docs

| Field | Value |
| --- | --- |
| Public id | `741d43af-204e-4218-b21d-6dbc31ab07b3` |
| Key | INVMINT-10 |
| Epic | [INVMINT](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | CLI |
| Section | backlog |
| Tags | — |
| Created | 2026-10-04T11:57:19.733625+00:00 |
| Updated | 2026-10-04T15:37:32.765322+00:00 |
| Completed | 2026-10-04T15:37:32.765305+00:00 |

## Proof command

```sh
go test -race -count=1 -run 'TestOperatorWhoamiOnline' ./cmd/agent-bus && grep -q 'connect to a running bus as an operator' AGENT_PROTOCOL.md && echo INVMINT10_OK
```

## Description

CRITICAL PATH, step 2. Blocked by INVMINT-8 and INVMINT-9. Invariant 7: the operator session plane ships its subcommand and docs here, before any consumer (INVMINT-4) is announced.

## Which binary: `agent-bus` (the server binary), under the `operator` noun
Justification, to be repeated in the code comment:
- AUTH-10 ruled "operator commands belong on `agent-bus` ... NOT on `agent-busctl`, which is the AGENT's client. An admin capability does not go on the agent surface" (cmd/agent-bus/operator.go:26-29). That holds for online commands too.
- `agent-bus` already links the exported client package (operator.go imports client), so a network client adds no dependency and no new binary; TUI-9's zero-third-party-deps guard is unaffected.
- Grouping online commands under `agent-bus operator ...` (whoami now; `operator invite mint|list|revoke` in INVMINT-4/-5) keeps the OFFLINE `agent-bus invite mint` unchanged and unambiguous: offline = filesystem authority, needs the bus stopped; `operator ...` online = operator credential, needs the bus running.
- Rejected: a new `agent-busop` binary (one more artefact to build, ship and version for no isolation gain — the audience split is already by subcommand noun); agent-busctl (agent surface).

## Deliverable
- `agent-bus operator whoami -bus-url <url> -bus-fingerprint <hex> [-bus-fingerprint <hex>] -operator-id <id> -identity-dir <dir> [-json]`, with env fallbacks AGENT_BUS_OPERATOR_URL / _FINGERPRINT / _ID / _IDENTITY_DIR (document them in CONTRACTS-CLI.md). Never prompts. Uses client.NewOperator (INVMINT-9).
- `agent-bus operator add` result gains bus_id and bus_cert_fingerprint (it already opens the data directory holding the bus identity), and its human output prints a ready-to-copy whoami line. That is how the operator obtains the pin without TOFU (invariant 11) — the same role the fingerprint plays in an invite blob.
- New exit codes appended to the operator table (never renumber 0-6): bus unreachable; bus certificate does not match the pin; operator credential rejected. Documented in CONTRACTS-CLI.md "agent-bus operator".
- AGENT_PROTOCOL.md: an OPERATOR section (clearly marked operator-facing, not agent-facing) containing the literal phrase "connect to a running bus as an operator": keygen -> add (bus stopped, once) -> whoami (bus running).
- Update operator usage text: the "REVOCATION TAKES EFFECT ... ONLY AFTER IT IS RESTARTED ... there is no online admin route yet" paragraph (operator.go usage) — keep it true for what ships here (online revoke of an OPERATOR is not in scope; say so).

## Acceptance
- TestOperatorWhoamiOnline drives the COMPILED binary against a real server on a throwaway /tmp data dir and its own port: keygen -> add (bus stopped) -> start -> whoami exits 0 with the operator id in --json; a second whoami within the hour reuses the persisted session (server session count does not grow); an AGENT identity dir used as the operator identity is refused; a wrong -bus-fingerprint exits with the pin-mismatch code; no stdout/stderr line contains the session token.
- The grep half was observed RED first (`grep -c 'connect to a running bus as an operator' AGENT_PROTOCOL.md` = 0 at filing).

## File boundary
cmd/agent-bus/operator.go (dispatch, add result, usage), cmd/agent-bus/operator_online.go (new), cmd/agent-bus/operator_online_test.go (new), CONTRACTS-CLI.md (agent-bus operator section), AGENT_PROTOCOL.md (operator section). Not client/ or internal/.

## Proof status
Test DOES NOT EXIST YET; VACUOUS until written = the RED observation.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [INVMINT-8](../INVMINT-8--6cf2f907/task.md)
- **blocked by** [INVMINT-9](../INVMINT-9--a1b1adba/task.md)
- **blocks** [INVMINT-4](../INVMINT-4--ea948fb0/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-10](../../AUTH/AUTH-10--37993b49/task.md) — AUTH-10: An operator/admin principal -- the missing noun blocking AUTH-7, INVMINT and CON… (done)
- [INVMINT-4](../INVMINT-4--ea948fb0/task.md) — INVMINT-4: the CLI subcommand for online invite minting + its AGENT_PROTOCOL.md entry (in… (done)
- [INVMINT-8](../INVMINT-8--6cf2f907/task.md) — INVMINT-8: operator ONLINE session plane, server side — /v1/operator/session/{begin,compl… (done)
- [INVMINT-9](../INVMINT-9--a1b1adba/task.md) — INVMINT-9: operator ONLINE session plane, client side — exported operator handshake in pa… (done)
- [TUI-9](../../TUI/TUI-9--c2986710/task.md) — TUI-9: GUARD — go list -deps test pinning agent-bus, agent-busctl and client link ZERO th… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-10](../../ADMIN/ADMIN-10--958d66e8/task.md) — ADMIN-10: TUI operator view — mint an invite from the TUI on a running bus, using the ope… (done)
- [INVMINT-3](../INVMINT-3--8555e659/task.md) — INVMINT-3: the invite-mint HTTP route on the running bus (NOT /v1/mint, which is message-… (done)
- [INVMINT-4](../INVMINT-4--ea948fb0/task.md) — INVMINT-4: the CLI subcommand for online invite minting + its AGENT_PROTOCOL.md entry (in… (done)
- [INVMINT-5](../INVMINT-5--18f15aa9/task.md) — INVMINT-5: invite REVOCATION and LISTING over the same online operator surface (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
