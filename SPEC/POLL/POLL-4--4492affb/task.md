# POLL-4: a parked GET /v1/wait is not re-checked after self-leave drops the session

| Field | Value |
| --- | --- |
| Public id | `4492affb-2fa8-4be5-bb6b-9cf5ed32494e` |
| Key | POLL-4 |
| Epic | [POLL](../epic.md) |
| Status | superseded |
| Priority | P2 |
| Component | core |
| Section | backlog |
| Tags | — |
| Created | 2026-10-02T07:38:25.434215+00:00 |
| Updated | 2026-10-02T07:54:18.957912+00:00 |
| Completed | — |

## Proof command

```sh
go test -race -run "^TestWaitRefusesAfterLeaveDropsParkedSession$" ./internal/hub ./internal/httpapi
```

## Description

Discovered 2026-10-02 during the LIVE-1 backlog restructure (deep-diver's draft, docs/live/LIVE-1-DECISION.md, landmine 2). VERIFIED (not just hypothesised) by reading `internal/hub/wait.go` (`Hub.Wait`, lines ~225-338) and `internal/httpapi/messages.go` (`handleWait`, `messagingPrincipal`): neither re-authenticates nor re-checks the caller's roster membership before delivering a batch off a parked long-poll. `handleWait` reads the principal `authMiddleware` attached at ADMISSION time and never looks at it again; `Hub.Wait` reads `enrolmentEpoch` once, at park time, and the only other roster touch is the wake-time re-read of the STORE (`h.store.Since`), which answers "what messages exist", not "is this caller still entitled to be here".

This directly contradicts `internal/httpapi/authmw.go:275-297`'s own doc comment, which says: "Closing it is AUTH-2-FU-POLLEXPIRY (03d7ca66-110e-4560-803e-1a7825d1accc), which caps the wait at min(pollTimeout, time.Until(principal.ExpiresAt)) and re-authenticates before delivering." AUTH-2-FU-POLLEXPIRY is marked `done` on the Spec Server, but grepping the tree for its three named proof tests
(`TestWaitCapsAtSessionExpiryNotJustPollTimeout`, `TestWaitReAuthenticatesBeforeDelivering`,
`TestWaitReChecksCertBindingBeforeDelivering`) finds NONE of them anywhere -- `grep -rl` returns
nothing. So the behaviour this task needs either was never built, or was built and then reverted
without the task being reopened. This task does not resolve that discrepancy (flagged separately,
AGENT_LOG.md 2026-10-02 LIVE-1 entry) -- it states and fixes the concrete, currently-live gap:
AUTH-4 self-leave (`internal/httpapi/leave.go`) drops the agent's live sessions, but a long-poll
already parked past admission keeps running to its timeout (up to `hub.MaxPollTimeout`, 5 minutes)
and still delivers, even though the caller has since left the bus.

TASK: (1) verify via a test that parks a `/v1/wait`, calls self-leave for that same agent, and then
publishes a message the parked poll would otherwise be woken by -- assert the poll is cut short /
refused rather than delivering; (2) fix `handleWait`/`Hub.Wait` to re-check session validity (and,
per the AUTH-2-FU-POLLEXPIRY comment's own stated scope, the cert-to-agent binding) before
delivering a batch off a parked poll, capping the effective wait at
min(pollTimeout, time.Until(principal.ExpiresAt)) as that comment specifies. Invariants: 3
(session/revocation immediacy), 10 (a buggy client reaching this is fine; this is a refuse, not a
disconnect), 11 (the cert cross-check, if folded in per the comment's scope). Prospective files:
internal/hub/wait.go, internal/httpapi/messages.go, internal/httpapi/authmw.go (comment only, once
fixed).

PROOF CONFIRMED VACUOUS 2026-10-02 via `scripts/proof-check.sh` against the named test, which does
not exist yet (0 tests ran, [no tests to run], across both packages).

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **relates to** [AUTH-2-FU-POLLEXPIRY](../../AUTH/AUTH-2-FU-POLLEXPIRY--03d7ca66/task.md)
- **superseded by** [AUTH-2-FU-POLLEXPIRY](../../AUTH/AUTH-2-FU-POLLEXPIRY--03d7ca66/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-2-FU-POLLEXPIRY](../../AUTH/AUTH-2-FU-POLLEXPIRY--03d7ca66/task.md) — AUTH-2-FU-POLLEXPIRY: A long-poll can outlive its session, quietly contradicting immediat… (todo)
- [AUTH-4](../../AUTH/AUTH-4--a853261d/task.md) — AUTH-4: POST /v1/leave -- leave / revocation (done)
- [LIVE-1](../../LIVE/LIVE-1--354e378c/task.md) — LIVE-1: Liveness contract and status state machine (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-2-FU-POLLEXPIRY](../../AUTH/AUTH-2-FU-POLLEXPIRY--03d7ca66/task.md) — AUTH-2-FU-POLLEXPIRY: A long-poll can outlive its session, quietly contradicting immediat… (todo)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
