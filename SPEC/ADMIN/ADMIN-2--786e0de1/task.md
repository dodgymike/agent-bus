# ADMIN-2: client.Info/Health/Discovery + \`agent-busctl status \[--json\]\`, shipped together (invariant 7)

| Field | Value |
| --- | --- |
| Public id | `786e0de1-b9c2-439d-a343-96248cb1bb81` |
| Key | ADMIN-2 |
| Epic | [ADMIN](../epic.md) |
| Status | done |
| Priority | P2 |
| Component | client |
| Section | backlog |
| Tags | — |
| Created | 2026-08-08T10:55:23.364957+00:00 |
| Updated | 2026-10-13T13:52:04.192355+00:00 |
| Completed | 2026-10-13T13:52:04.192337+00:00 |

## Proof command

```sh
go test -race -run 'TestClientInfoHealthDiscovery|TestStatusCommandJSONShape|TestNoBusRequestBypassesPinnedTLSConfig' ./client ./cmd/agent-busctl && bash scripts/doc-check.sh section CONTRACTS-AGENT.md 'Bus status — `client.Info`/`Health`/`Discovery` and `agent-busctl status` (`ADMIN-2`, 2026-10-09)' 'agent-busctl status' 'invite_required' 'TestNoBusRequestBypassesPinnedTLSConfig' 'unkeyed'
```

## Description

DEPENDENCIES: NONE -- this is startable independently of ADMIN-1's docs (though the epic-wide sequencing
below still applies). `/healthz` and `/v1/info` are on the unauthenticated allow-list, so this works BEFORE
enrolment, which is exactly why it is the console's first real capability.

Add `Info`, `Health` and `Discovery` methods to the exported `client/` package (it CANNOT live under
`internal/` -- invariant 7's third audience is an agent EMBEDDING the client), and ship the
`agent-busctl status [--json]` subcommand in the SAME task. A capability without its subcommand and its
`AGENT_PROTOCOL.md` / `CONTRACTS-AGENT.md` entry is not done.

Requirements:
- Human output is readable by default; `--json` is a stable documented shape; exit codes documented; never an
  interactive prompt; credentials from config/env.
- Every request still goes out over the pinned mutual-TLS transport built by `client/transport.go` /
  `client/pin.go`. Unauthenticated ROUTE does not mean unpinned CONNECTION.

THE NEGATIVE IS PART OF THE PROOF: `TestNoBusRequestBypassesPinnedTLSConfig` must fail if ANY code path in
`client/` or `cmd/agent-busctl` can reach a bus without going through `pinnedTLSConfig` (e.g. a bare
`http.DefaultClient`, an `http.Get`, or a hand-rolled `&http.Client{}`). Model it on the existing
`client/guard_test.go` style. Without that negative, the positive tests pass just as happily against an
unpinned connection.

SEQUENCING (epic-wide, operator-decided): must not start before INVITE-GATE (05a5216d) lands -- enrolment is currently open, so this console would hold fleet-wide credentials against a bus anyone can enrol against.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocks** [TUI-20](../../TUI/TUI-20--9ea0162c/task.md)
- **follow-up** [ADMIN-2-FU-GUARD-SCOPE](../ADMIN-2-FU-GUARD-SCOPE--6e1c3868/task.md)
- **relates to** [TUI-22](../../TUI/TUI-22--01d7b2ec/task.md)
- **relates to** [TUI-4](../../TUI/TUI-4--11898d9b/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-1](../ADMIN-1--db334b3c/task.md) — ADMIN-1: record the operator-console trust/control rulings D2-D7 in DECISIONS.md (done)
- [INVITE-GATE](../../INVITE/INVITE-GATE--05a5216d/task.md) — INVITE-GATE: POST /v1/enroll REQUIRES a valid invite and fails closed; invite consumption… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-1](../ADMIN-1--db334b3c/task.md) — ADMIN-1: record the operator-console trust/control rulings D2-D7 in DECISIONS.md (done)
- [ADMIN-13](../ADMIN-13--a9cceae5/task.md) — ADMIN-13: TUI fleet view shows per-bus health status and bus version (ADMIN-2 follow-up) (done)
- [ADMIN-2-FU-GUARD-SCOPE](../ADMIN-2-FU-GUARD-SCOPE--6e1c3868/task.md) — ADMIN-2-FU-GUARD-SCOPE: extend TestNoBusRequestBypassesPinnedTLSConfig to cmd/agent-bus-t… (todo)
- [ADMIN-3](../ADMIN-3--76bfce36/task.md) — ADMIN-3: \`agent-busadm serve\` -- loopback-only console with a capability token and an emb… (superseded)
- [ADMIN-8](../ADMIN-8--7f550309/task.md) — ADMIN-8: GET /v1/operator/status -- operator-authenticated counters, exhaustive field-set… (done)
- [ADMIN-C3](../ADMIN-C3--ca0653e3/task.md) — ADMIN-C3: console issues/renews telemetry leases and renders the stream -- A REFUSAL MUST… (blocked)
- [LIVE-6](../../LIVE/LIVE-6--5825cf57/task.md) — LIVE-6: Authorized status subscription HTTP API and CLI watch (done)
- [TUI-1](../../TUI/TUI-1--3ea68265/task.md) — TUI-1: DECIDE whether the terminal interface REPLACES ADMIN's browser console (D1) or com… (done)
- [TUI-20](../../TUI/TUI-20--9ea0162c/task.md) — TUI-20: TUI monitor: render bus info/health once ADMIN-2 lands (done)
- [TUI-4](../../TUI/TUI-4--11898d9b/task.md) — TUI-4: the read-only MONITOR view — renders LIVE/ADMIN data, re-specifies none of it (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
