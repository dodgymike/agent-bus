# EPIC ADMIN — ADMIN: the local operator console (agent-busadm)

[← all epics](../../SPEC.md)

**11 open / 25 total.** Full records live in `SPEC/ADMIN/<task>/task.md`.

_Relations (real)_ are authoritative edges from the Spec Server. _Referenced (derived)_ are guesses parsed out of description free text — useful, but not a dependency list.

## Open tasks (11)

| Key | Title | Status | Prio | Task | Relations (real) | Referenced (derived) |
| --- | --- | --- | --- | --- | --- | --- |
| ADMIN-11-FU-CHECKPOINT | ADMIN-11-FU-CHECKPOINT: WALRoster.departed must be in the roster checkpoint snapshot if t… | todo | P3 | [task.md](ADMIN-11-FU-CHECKPOINT--22e0bdcb/task.md) | follow-up of [ADMIN-11](ADMIN-11--07926508/task.md) | [ADMIN-11](ADMIN-11--07926508/task.md) |
| ADMIN-11-FU-KEYS | ADMIN-11-FU-KEYS: operator agent-removal key table can be filled by already_removed resul… | todo | P3 | [task.md](ADMIN-11-FU-KEYS--93d532ff/task.md) | follow-up of [ADMIN-11](ADMIN-11--07926508/task.md) | [AUTH-7](../AUTH/AUTH-7--4ba67a7b/task.md) [ADMIN-11](ADMIN-11--07926508/task.md) |
| ADMIN-11-FU-TESTS | ADMIN-11-FU-TESTS: replay tests for duplicate and orphan tombstones in WALRoster.departed | todo | P3 | [task.md](ADMIN-11-FU-TESTS--f1822eb8/task.md) | follow-up of [ADMIN-11](ADMIN-11--07926508/task.md) | [ADMIN-11](ADMIN-11--07926508/task.md) |
| ADMIN-2-FU-GUARD-SCOPE | ADMIN-2-FU-GUARD-SCOPE: extend TestNoBusRequestBypassesPinnedTLSConfig to cmd/agent-bus-t… | todo | P3 | [task.md](ADMIN-2-FU-GUARD-SCOPE--6e1c3868/task.md) | follow-up of [ADMIN-2](ADMIN-2--786e0de1/task.md) | [ADMIN-2](ADMIN-2--786e0de1/task.md) [TUI-20](../TUI/TUI-20--9ea0162c/task.md) |
| ADMIN-7-FU-AUDITALARM-STATUS | ADMIN-7-FU-AUDITALARM-STATUS: surface the audit torn-tail/poison alarm on GET /v1/operato… | todo | P3 | [task.md](ADMIN-7-FU-AUDITALARM-STATUS--8a782f65/task.md) | follow-up [ADMIN-7](ADMIN-7--2147523d/task.md) | [ADMIN-7](ADMIN-7--2147523d/task.md) [ADMIN-8](ADMIN-8--7f550309/task.md) |
| ADMIN-7-FU-BOOTID | ADMIN-7-FU-BOOTID: per-process boot id in the audit cursor, 409 audit_stream_replaced on… | todo | P3 | [task.md](ADMIN-7-FU-BOOTID--f1ada89d/task.md) | follow-up [ADMIN-7](ADMIN-7--2147523d/task.md) | [ADMIN-7](ADMIN-7--2147523d/task.md) [ADMIN-6](ADMIN-6--f92aa33f/task.md) |
| ADMIN-7-FU-FORGEDCURSOR | ADMIN-7-FU-FORGEDCURSOR: forged operator audit cursors can move the torn-tail alarm posit… | todo | P3 | [task.md](ADMIN-7-FU-FORGEDCURSOR--31838fa9/task.md) | follow-up [ADMIN-7](ADMIN-7--2147523d/task.md) | [ADMIN-7](ADMIN-7--2147523d/task.md) |
| ADMIN-7-FU-GAPCOUNT | ADMIN-7-FU-GAPCOUNT: GET /v1/operator/audit gaps should count missing records, not index… | todo | P3 | [task.md](ADMIN-7-FU-GAPCOUNT--c4c9ca46/task.md) | follow-up [ADMIN-7](ADMIN-7--2147523d/task.md) | [ADMIN-7](ADMIN-7--2147523d/task.md) |
| ADMIN-C1 | ADMIN-C1: versioned control/telemetry schema in a new internal/adminctl -- unknown kinds… | blocked | P3 | [task.md](ADMIN-C1--9074f7f2/task.md) | relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [ADMIN-1](ADMIN-1--db334b3c/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |
| ADMIN-C2 | ADMIN-C2: \`agent-busctl report\` -- the node reporter: allow-list check, refuse-with-reaso… | blocked | P3 | [task.md](ADMIN-C2--d31d77ff/task.md) | relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [ADMIN-C1](ADMIN-C1--9074f7f2/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |
| ADMIN-C3 | ADMIN-C3: console issues/renews telemetry leases and renders the stream -- A REFUSAL MUST… | blocked | P3 | [task.md](ADMIN-C3--ca0653e3/task.md) | blocks [TUI-23](../TUI/TUI-23--677db9a9/task.md)<br>relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [ADMIN-C2](ADMIN-C2--d31d77ff/task.md) [ADMIN-4](ADMIN-4--e12b4149/task.md) [ADMIN-2](ADMIN-2--786e0de1/task.md) [ADMIN-8](ADMIN-8--7f550309/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |

## Closed tasks (14) — done, cancelled, superseded

| Key | Title | Status | Prio | Task | Relations (real) | Referenced (derived) |
| --- | --- | --- | --- | --- | --- | --- |
| ADMIN-10 | ADMIN-10: TUI operator view — mint an invite from the TUI on a running bus, using the ope… | done | P1 | [task.md](ADMIN-10--958d66e8/task.md) | blocked by [INVMINT-3](../INVMINT/INVMINT-3--8555e659/task.md)<br>blocked by [INVMINT-4](../INVMINT/INVMINT-4--ea948fb0/task.md)<br>blocks [INVMINT-11](../INVMINT/INVMINT-11--e0e64bd8/task.md)<br>follow-up [TUI-31](../TUI/TUI-31--e853c875/task.md)<br>follow-up [ADMIN-12](ADMIN-12--f7078389/task.md)<br>relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [INVMINT-1](../INVMINT/INVMINT-1--1bed65a8/task.md) [INVMINT-10](../INVMINT/INVMINT-10--741d43af/task.md) [INVMINT-4](../INVMINT/INVMINT-4--ea948fb0/task.md) [INVMINT-5](../INVMINT/INVMINT-5--18f15aa9/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |
| ADMIN-1 | ADMIN-1: record the operator-console trust/control rulings D2-D7 in DECISIONS.md | done | P2 | [task.md](ADMIN-1--db334b3c/task.md) | — | [INVMINT-1](../INVMINT/INVMINT-1--1bed65a8/task.md) [ADMIN-8](ADMIN-8--7f550309/task.md) [ADMIN-2](ADMIN-2--786e0de1/task.md) [ADMIN-11](ADMIN-11--07926508/task.md) [AUTH-7](../AUTH/AUTH-7--4ba67a7b/task.md) [ADMIN-5](ADMIN-5--fc0b4a88/task.md) +1 more |
| ADMIN-2 | ADMIN-2: client.Info/Health/Discovery + \`agent-busctl status \[--json\]\`, shipped together… | done | P2 | [task.md](ADMIN-2--786e0de1/task.md) | blocks [TUI-20](../TUI/TUI-20--9ea0162c/task.md)<br>follow-up [ADMIN-2-FU-GUARD-SCOPE](ADMIN-2-FU-GUARD-SCOPE--6e1c3868/task.md)<br>relates to [TUI-22](../TUI/TUI-22--01d7b2ec/task.md)<br>relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [ADMIN-1](ADMIN-1--db334b3c/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |
| ADMIN-3 | ADMIN-3: \`agent-busadm serve\` -- loopback-only console with a capability token and an emb… | superseded | P2 | [task.md](ADMIN-3--76bfce36/task.md) | relates to [TUI-1](../TUI/TUI-1--3ea68265/task.md)<br>superseded by [TUI-1](../TUI/TUI-1--3ea68265/task.md) | [ADMIN-1](ADMIN-1--db334b3c/task.md) [ADMIN-2](ADMIN-2--786e0de1/task.md) [ADMIN-4](ADMIN-4--e12b4149/task.md) [ADMIN-C2](ADMIN-C2--d31d77ff/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |
| ADMIN-4 | ADMIN-4: N buses from a config file, polled concurrently -- one hung bus must not stall t… | done | P2 | [task.md](ADMIN-4--e12b4149/task.md) | follow-up [ADMIN-13](ADMIN-13--a9cceae5/task.md)<br>relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [ADMIN-3](ADMIN-3--76bfce36/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |
| ADMIN-5 | ADMIN-5: roster + live flow view from the console's OWN long-poll (/v1/wait) -- metadata… | superseded | P2 | [task.md](ADMIN-5--fc0b4a88/task.md) | relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md)<br>superseded by [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [ADMIN-4](ADMIN-4--e12b4149/task.md) [ADMIN-6](ADMIN-6--f92aa33f/task.md) [ADMIN-7](ADMIN-7--2147523d/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |
| ADMIN-6 | ADMIN-6: bounded, tail-tolerant STREAMING audit reader in internal/wal (no dir lock, torn… | done | P2 | [task.md](ADMIN-6--f92aa33f/task.md) | relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [ADMIN-1](ADMIN-1--db334b3c/task.md) [ADMIN-7](ADMIN-7--2147523d/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |
| ADMIN-11 | ADMIN-11: operator removes another agent from a running bus -- POST /v1/operator/agents/r… | done | P3 | [task.md](ADMIN-11--07926508/task.md) | blocks [TUI-33](../TUI/TUI-33--9418cd01/task.md)<br>follow-up [ADMIN-11-FU-CHECKPOINT](ADMIN-11-FU-CHECKPOINT--22e0bdcb/task.md)<br>follow-up [ADMIN-11-FU-KEYS](ADMIN-11-FU-KEYS--93d532ff/task.md)<br>follow-up [ADMIN-11-FU-TESTS](ADMIN-11-FU-TESTS--f1822eb8/task.md)<br>relates to [AUTH-7](../AUTH/AUTH-7--4ba67a7b/task.md)<br>relates to [AUTH-7](../AUTH/AUTH-7--4ba67a7b/task.md)<br>+2 more (see task.md) | [AUTH-4](../AUTH/AUTH-4--a853261d/task.md) [INVMINT-1](../INVMINT/INVMINT-1--1bed65a8/task.md) [INVMINT-5](../INVMINT/INVMINT-5--18f15aa9/task.md) [AUTH-ROSTER-RECLAIM](../AUTH/AUTH-ROSTER-RECLAIM--b418638c/task.md) [TUI-33](../TUI/TUI-33--9418cd01/task.md) [f505fb57-25ab-46e1-a7a1-2ca5787529ab](../AUTH/Any-roster-reclamation-path-must-ship-a-bound-on-distinc--f505fb57/task.md) |
| ADMIN-12 | ADMIN-12: AGENT_PROTOCOL.md has no entry for the TUI operator view (mint/list/revoke) | done | P3 | [task.md](ADMIN-12--f7078389/task.md) | follow-up of [ADMIN-10](ADMIN-10--958d66e8/task.md) | [ADMIN-10](ADMIN-10--958d66e8/task.md) [INVMINT-11](../INVMINT/INVMINT-11--e0e64bd8/task.md) [TUI-31](../TUI/TUI-31--e853c875/task.md) [INVMINT-3](../INVMINT/INVMINT-3--8555e659/task.md) |
| ADMIN-13 | ADMIN-13: TUI fleet view shows per-bus health status and bus version (ADMIN-2 follow-up) | done | P3 | [task.md](ADMIN-13--a9cceae5/task.md) | follow-up [ADMIN-13-FU-CTRLCHAR-TEST](ADMIN-13-FU-CTRLCHAR-TEST--021c03fb/task.md)<br>follow-up of [ADMIN-4](ADMIN-4--e12b4149/task.md) | [ADMIN-2](ADMIN-2--786e0de1/task.md) [ADMIN-4](ADMIN-4--e12b4149/task.md) |
| ADMIN-13-FU-CTRLCHAR-TEST | ADMIN-13-FU-CTRLCHAR-TEST: fleet health/version segments lack a control-character termina… | done | P3 | [task.md](ADMIN-13-FU-CTRLCHAR-TEST--021c03fb/task.md) | follow-up of [ADMIN-13](ADMIN-13--a9cceae5/task.md) | [ADMIN-13](ADMIN-13--a9cceae5/task.md) |
| ADMIN-7 | ADMIN-7: operator-authenticated audit route (GET /v1/operator/audit) + client + CLI (D5 n… | done | P3 | [task.md](ADMIN-7--2147523d/task.md) | blocks [TUI-35](../TUI/TUI-35--2fbf861b/task.md)<br>follow-up of [ADMIN-7-FU-AUDITALARM-STATUS](ADMIN-7-FU-AUDITALARM-STATUS--8a782f65/task.md)<br>follow-up of [ADMIN-7-FU-BOOTID](ADMIN-7-FU-BOOTID--f1ada89d/task.md)<br>follow-up of [ADMIN-7-FU-FORGEDCURSOR](ADMIN-7-FU-FORGEDCURSOR--31838fa9/task.md)<br>follow-up of [ADMIN-7-FU-GAPCOUNT](ADMIN-7-FU-GAPCOUNT--c4c9ca46/task.md)<br>relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [TUI-35](../TUI/TUI-35--2fbf861b/task.md) [ADMIN-6](ADMIN-6--f92aa33f/task.md) [ADMIN-4](ADMIN-4--e12b4149/task.md) [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) |
| ADMIN-8 | ADMIN-8: GET /v1/operator/status -- operator-authenticated counters, exhaustive field-set… | done | P3 | [task.md](ADMIN-8--7f550309/task.md) | blocks [TUI-22](../TUI/TUI-22--01d7b2ec/task.md)<br>relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md)<br>relates to [INVMINT-3-FU-DISCARDS-SNAPSHOT](../INVMINT/INVMINT-3-FU-DISCARDS-SNAPSHOT--e01b3823/task.md)<br>supersedes [CORE-5](../CORE/CORE-5--06c5b1f5/task.md) | [CORE-5](../CORE/CORE-5--06c5b1f5/task.md) [INVMINT-1](../INVMINT/INVMINT-1--1bed65a8/task.md) [ADMIN-2](ADMIN-2--786e0de1/task.md) [INVMINT-3-FU-DISCARDS-SNAPSHOT](../INVMINT/INVMINT-3-FU-DISCARDS-SNAPSHOT--e01b3823/task.md) |
| ADMIN-9 | ADMIN-9: the console enrols by redeeming an invite blob (BLOCKED on INVITE-GATE) | superseded | P3 | [task.md](ADMIN-9--8bb10db2/task.md) | relates to [TUI-4](../TUI/TUI-4--11898d9b/task.md) | [INVITE-GATE](../INVITE/INVITE-GATE--05a5216d/task.md) [ADMIN-3](ADMIN-3--76bfce36/task.md) [ADMIN-4](ADMIN-4--e12b4149/task.md) |

## Epic description

RE-SCOPED 2026-10-09: there is no agent-busadm. The console is the TUI (cmd/agent-bus-tui, imports client/...
only). Online operator capabilities are operator-principal routes under /v1/operator/* (INVMINT-1), each with a
client.Operator method, an `agent-bus operator ...` subcommand and an AGENT_PROTOCOL.md entry in the same task;
the TUI view for each is a separate TUI task. D1 and D6 are overruled; the D1-D7 rulings below are historical --
ADMIN-1 records their current status.

The local operator console for a set of agent-bus nodes. Ships as a NEW BINARY `agent-busadm`
that runs on the operator's own machine, holds the operator's bus credentials, speaks pinned mutual TLS to each
bus ONLY through the `client/` package, and serves a read-first UI over loopback so that no browser ever
terminates a pinned connection. Monitoring is built from what the system already records -- liveness, identity,
roster, flow, volume, topology, integrity -- and NEVER message bodies (invariant 6). Control is consent-based:
a node is ASKED, over the ordinary authenticated message path, to stream telemetry for a bounded lease, and may
refuse.

EXPLICITLY NOT COVERED: message bodies; any role or privilege tier inside the bus; peering/federation/relay
configuration; multi-user auth, remote administration or internet exposure; replacing `agent-busctl`; any write
to the WAL or audit log; an in-bus scheduler.

## Operator rulings (D1-D7) -- these are DECIDED, not open questions

- D1 -- UI TRANSPORT: plaintext HTTP on loopback + a per-process capability token, strict `Origin` /
  `Sec-Fetch-Site` checks, plus a 0600 unix socket for non-browser access. Ruled EXPLICITLY, not defaulted:
  this is a console surface, not a bus surface, and TLS here would reintroduce the browser trust-store problem
  the architecture exists to eliminate.
- D2 -- THE REPORTER IS AN `agent-busctl report` SUBCOMMAND, not a third binary.
- D3 -- ADVISORY LEASE. Bounded, expires, does NOT survive restart. Cost accepted: if the console is down,
  telemetry stops. That is fail-closed on a control channel, and a stolen console credential buys an attacker
  only until the lease expires. Durable standing configuration was EXPLICITLY REJECTED -- it would need a new
  durable record type, let a remote party permanently alter a node's behaviour, and make revocation a
  distributed problem.
- D4 -- AUTHORISATION IS A LOCAL ALLOW-LIST of admin agent ids per node. No new bus authority, no new route, no
  role tier. This is literally the "configured to allow it" in the request.
- D5 -- NO REMOTE AUDIT READING. Co-located filesystem read only; the audit log is the bus's complete social
  graph, and reading it stays an operator/filesystem capability exactly as invite-minting already is.
- D6 -- NO ONLINE INVITE MINT. `agent-bus invite mint` takes the exclusive dirlock and needs the bus stopped;
  the console links to the command instead.
- D7 -- YES, reserve `admin-control-schema` (done: namespace `admin-control-schema`, value 1).

## Epic-wide constraints (recorded here, not buried in one task)

- NOTHING HERE IS BLOCKED ON RELAY -- the fan-out lives in the console. And IMPORTING `internal/relay` BREAKS
  THE BUILD: `TestHandshakeHandlerIsNotWiredIntoAnyMux` (internal/relay/guards_test.go) fails if any package
  outside it imports it. Any topology view must be built from the traversed bus path in the audit log.
- `/v1/broadcast` ANSWERS 501 UNCONDITIONALLY -- telemetry must be DM, and nothing in this epic may wait on
  broadcast.
- COST WARNING (verbatim): every telemetry sample is two round trips (`/v1/mint` then `/v1/send`), a two-phase
  fsynced durable write, a permanent audit record that can never be deleted, and a sequence number that can
  never be reused. Ten nodes at one sample/second is ~864,000 permanent audit records a day whose entire content
  is "fine". This bus is engineered never to lose a message, which makes it a poor telemetry sink. Prefer the
  poll plane for anything the console can simply ask for.
- SEQUENCING RULING (operator-decided): the whole epic is filed at P2/P3 and MUST NOT START BEFORE `INVITE-GATE`
  LANDS. Enrolment is currently open, so this console would hold fleet-wide credentials against a bus anyone can
  enrol against.
- The console is a CONCENTRATION OF PRIVILEGE that does not exist today -- created by the request, not by the
  implementation. Mitigations belong in ADMIN-3 onward: distinct identity and IdentityDir per bus, 0600 storage,
  lease-bounded blast radius.

Reservations for this epic: epic key `ADMIN` = `epic-key` #3; task keys ADMIN-1..ADMIN-11 = `task-key-ADMIN`
#1..#11 (fresh namespace, DELIBERATELY UNSEEDED); control schema v1 = `admin-control-schema` #1. The
`-C` suffixed keys (ADMIN-C1..C3) are derived keys and need no reservation, but are unique.

---

_Generated by `scripts/gen-spec-mirror.sh`; never hand-edit._
