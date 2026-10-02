# AUTH-11: a send racing a self-leave can be durably accepted after the leave (roster check outside writeMu)

| Field | Value |
| --- | --- |
| Public id | `6161c139-6aa1-4676-8ffb-3f88140e38c2` |
| Key | AUTH-11 |
| Epic | [AUTH](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | core |
| Section | backlog |
| Tags | — |
| Created | 2026-10-02T07:38:04.994066+00:00 |
| Updated | 2026-10-02T12:25:40.912540+00:00 |
| Completed | 2026-10-02T12:25:34.996514+00:00 |

## Proof command

```sh
go test -race -run "^TestSendAdmissionRaceAgainstSelfLeave$" ./internal/hub
```

## Description

Discovered 2026-10-02 during the LIVE-1 backlog restructure (deep-diver's draft, docs/live/LIVE-1-DECISION.md, landmine 1). `internal/hub/roster.go:276-282`'s `Enrolled` doc comment says: "There is no way to leave today -- no roster source has a removal path -- so the window is empty. The day AUTH-4 adds leave or revocation it stops being empty, and the check must move inside writeMu (or the roster must be re-read there)." AUTH-4 (`internal/httpapi/leave.go`) shipped self-leave since that comment was written, and the move it calls for has NOT happened: `internal/hub/hub.go:430-452`'s publish doc comment still says "The roster is validated BEFORE writeMu is taken" on the admission path, and the actual check (`hub.go:1652`, `!h.Enrolled(sender)`) runs before `writeMu` is acquired for the durable write.

THE RACE: agent A calls POST /v1/leave (self-leave, AUTH-4) concurrently with a send FROM A. If the publish path's `h.Enrolled(sender)` check passes before the leave's roster tombstone lands, but the leave completes before publish takes `writeMu` and durably writes, the message is durably accepted and delivered from an agent that has, by the time of commit, already left the bus. This is a TOCTOU window the original code comment explicitly predicted and named as the fix trigger.

TASK: (1) a crash/race test that drives a leave and a send from the same agent concurrently (goroutines + a synchronization point, or a controllable roster-source fake) and asserts the send is REFUSED once the leave has been accepted, never durably admitted after; (2) the fix -- move the sender-enrollment check inside writeMu (or re-read the roster there, per the roster.go comment's own suggested remedies), preserving the comment's stated lock order (writeMu -> {waitMu, store lock, roster lock}, hub.go:447-459) and not reintroducing the deadlock that ordering note exists to prevent. Recipient-side enrollment checks (hub.go:1679, also before writeMu) share the same pattern and should be covered by the same test/fix if the race applies equally there. Invariants: 1 (no id-space injury), 2, 10 (this is an admission-correctness defect, not an idempotency-key collapse, but invariant 10's "does this connection carry only one principal's traffic" framing applies to the same analysis), 11 is NOT engaged (no TLS/cert involvement). Prospective files: internal/hub/hub.go, internal/hub/roster.go, internal/hub/hub_test.go or a new race test file, internal/httpapi/leave.go (read-only, to understand the write-path shape AUTH-4 uses).

PROOF CONFIRMED VACUOUS 2026-10-02 via `scripts/proof-check.sh` against the named test, which does not exist yet (0 tests ran, [no tests to run]).

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **follow-up** [AUTH-14](../AUTH-14--549c5a78/task.md)
- **follow-up** [AUTH-15](../AUTH-15--0e98ac24/task.md)
- **follow-up** [AUTH-16](../AUTH-16--3edc835c/task.md)
- **follow-up** [DUR-13](../../DUR/DUR-13--06f045d0/task.md)
- **follow-up** [RELAY-56](../../RELAY/RELAY-56--3686c319/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-4](../AUTH-4--a853261d/task.md) — AUTH-4: POST /v1/leave -- leave / revocation (done)
- [LIVE-1](../../LIVE/LIVE-1--354e378c/task.md) — LIVE-1: Liveness contract and status state machine (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-14](../AUTH-14--549c5a78/task.md) — AUTH-14: hub.Open should refuse or warn when the Durable log lacks Begin (writeAdmitted s… (done)
- [AUTH-15](../AUTH-15--0e98ac24/task.md) — AUTH-15: AUTH-11 grouped P3 follow-ups -- admission-refusal observability, missing race c… (todo)
- [AUTH-16](../AUTH-16--3edc835c/task.md) — AUTH-16: review other authenticated write routes for the leave-tombstone / session-revoca… (done)
- [AUTH-19](../AUTH-19--26e0baab/task.md) — AUTH-19: AGENT_PROTOCOL.md exit code 4 ("credential rejected") is loose for the not-enrol… (todo)
- [AUTH-20](../AUTH-20--a3ff4257/task.md) — AUTH-20: AUTH-14 cleanup - stale fallback wording, un-skip ordering test via DM, rename o… (todo)
- [CONV-5](../../CONV/CONV-5--a139edcf/task.md) — CONV-5: CONV-DOCS-FU-DEPARTED-MEMBER reliability gaps bundle -- restart replay, event/con… (todo)
- [DUR-13](../../DUR/DUR-13--06f045d0/task.md) — DUR-13: noteRecoveredIdentities' startup ERROR text says "enrolment records were lost" ev… (todo)
- [RELAY-56](../../RELAY/RELAY-56--3686c319/task.md) — RELAY-56: relayhttp.go maps hub.ErrUnknownRecipient to retriable 503 instead of final 404 (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
