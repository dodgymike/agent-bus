# ADMIN-7: operator-authenticated audit route (GET /v1/operator/audit) + client + CLI (D5 narrowed by Q1)

| Field | Value |
| --- | --- |
| Public id | `2147523d-2f2c-4d33-bfce-e892b0010a64` |
| Key | ADMIN-7 |
| Epic | [ADMIN](../epic.md) |
| Status | done |
| Priority | P3 |
| Component | admin |
| Section | backlog |
| Tags | — |
| Created | 2026-08-08T10:55:24.461647+00:00 |
| Updated | 2026-10-13T13:52:13.231598+00:00 |
| Completed | 2026-10-13T13:52:13.231583+00:00 |

## Proof command

```sh
go test -race -count=1 -run "TestOperatorAudit" ./internal/httpapi ./client ./cmd/agent-bus
```

## Description

SUPERSEDED IN PART 2026-10-10 by operator ruling Q1: the operator principal reads the audit trail remotely through GET /v1/operator/audit; agents never. The TUI pane is TUI-35. See DECISIONS.md '2026-10-10 — ADMIN-7'.

DEPENDENCIES: ADMIN-6 (the streaming reader), ADMIN-4 (the multi-bus console).

Render the audit log in the console for a bus whose data directory is on THE SAME MACHINE, read through
ADMIN-6's streaming reader. Per D5 there is NO REMOTE AUDIT READING and no route is added for it: the audit log
is the bus's complete social graph, and reading it stays an operator/filesystem capability exactly as
invite-minting already is.

So the view must REFUSE, visibly and with a reason, for any configured bus that has no local data-dir path --
not silently show an empty panel. A blank panel and "you are not permitted to read this remotely" are the same
pixels and completely different facts.

Show what the log holds and nothing else: message id, sequence, sender, recipient(s), traversed bus path,
timestamp, size, content hash. NO BODIES (invariant 6). The TRAVERSED BUS PATH is also the ONLY sanctioned way
to build a topology view -- importing `internal/relay` breaks the build
(`TestHandshakeHandlerIsNotWiredIntoAnyMux`).

Surface ADMIN-6's torn-tail signal in the UI. Silent discard is the defect; a UI that hides an incomplete tail
reintroduces it one layer up.

SEQUENCING (epic-wide, operator-decided): must not start before INVITE-GATE (05a5216d) lands -- enrolment is currently open, so this console would hold fleet-wide credentials against a bus anyone can enrol against.

REQUIREMENTS FROM ADMIN-6 (reviewer + reliability-reviewer + security re-verify gates, 2026-10-09, on task f92aa33f-a95f-4634-8b67-bfd4d0574025):
(a) Alarm when StreamAudit reports AuditStopTornTail at the SAME Tail.Offset across polls for more than a few seconds -- that is damage or a poisoned writer, not an append in flight. A mid-file length field damaged upward reads as a torn tail indistinguishable from a legitimate in-flight append; only persistence across polls separates the two.
(b) Pass the previous result's File as the next call's AuditStreamOptions.SameFileAs; on ErrAuditStreamReplaced, restart the stream from offset 0 and de-duplicate delivered records on MessageID.
(c) Show AuditStreamResult.Gaps to the operator as losses.
(d) Entries read by StreamAudit are "audited", not "acknowledged" -- pair with the WAL via PrepareIndex before claiming acceptance.
(e) The TUI may import only client/... (cmd/agent-bus-tui/guard_test.go) and may not use os/exec, so it cannot call wal.StreamAudit directly (internal/wal is under internal/). An exported surface outside internal/ -- a client/ or pkg-level wrapper over wal.StreamAudit for a co-located data dir -- does not exist yet; building it is part of this task, not a detail to improvise during implementation.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocks** [TUI-35](../../TUI/TUI-35--2fbf861b/task.md)
- **follow-up of** [ADMIN-7-FU-AUDITALARM-STATUS](../ADMIN-7-FU-AUDITALARM-STATUS--8a782f65/task.md)
- **follow-up of** [ADMIN-7-FU-BOOTID](../ADMIN-7-FU-BOOTID--f1ada89d/task.md)
- **follow-up of** [ADMIN-7-FU-FORGEDCURSOR](../ADMIN-7-FU-FORGEDCURSOR--31838fa9/task.md)
- **follow-up of** [ADMIN-7-FU-GAPCOUNT](../ADMIN-7-FU-GAPCOUNT--c4c9ca46/task.md)
- **relates to** [TUI-4](../../TUI/TUI-4--11898d9b/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-4](../ADMIN-4--e12b4149/task.md) — ADMIN-4: N buses from a config file, polled concurrently -- one hung bus must not stall t… (done)
- [ADMIN-6](../ADMIN-6--f92aa33f/task.md) — ADMIN-6: bounded, tail-tolerant STREAMING audit reader in internal/wal (no dir lock, torn… (done)
- [INVITE-GATE](../../INVITE/INVITE-GATE--05a5216d/task.md) — INVITE-GATE: POST /v1/enroll REQUIRES a valid invite and fails closed; invite consumption… (done)
- [TUI-35](../../TUI/TUI-35--2fbf861b/task.md) — TUI-35: TUI operator view: audit pane over the operator audit route (ADMIN-7) (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ADMIN-5](../ADMIN-5--fc0b4a88/task.md) — ADMIN-5: roster + live flow view from the console's OWN long-poll (/v1/wait) -- metadata… (superseded)
- [ADMIN-6](../ADMIN-6--f92aa33f/task.md) — ADMIN-6: bounded, tail-tolerant STREAMING audit reader in internal/wal (no dir lock, torn… (done)
- [ADMIN-7-FU-AUDITALARM-STATUS](../ADMIN-7-FU-AUDITALARM-STATUS--8a782f65/task.md) — ADMIN-7-FU-AUDITALARM-STATUS: surface the audit torn-tail/poison alarm on GET /v1/operato… (todo)
- [ADMIN-7-FU-BOOTID](../ADMIN-7-FU-BOOTID--f1ada89d/task.md) — ADMIN-7-FU-BOOTID: per-process boot id in the audit cursor, 409 audit_stream_replaced on… (todo)
- [ADMIN-7-FU-FORGEDCURSOR](../ADMIN-7-FU-FORGEDCURSOR--31838fa9/task.md) — ADMIN-7-FU-FORGEDCURSOR: forged operator audit cursors can move the torn-tail alarm posit… (todo)
- [ADMIN-7-FU-GAPCOUNT](../ADMIN-7-FU-GAPCOUNT--c4c9ca46/task.md) — ADMIN-7-FU-GAPCOUNT: GET /v1/operator/audit gaps should count missing records, not index… (todo)
- [TUI-33-FU-REMOVE-WORDING-FU-CLI](../../TUI/TUI-33-FU-REMOVE-WORDING-FU-CLI--127da621/task.md) — TUI-33-FU-REMOVE-WORDING-FU-CLI: CLI remove-agent output claims sessions dropped for a re… (done)
- [TUI-35](../../TUI/TUI-35--2fbf861b/task.md) — TUI-35: TUI operator view: audit pane over the operator audit route (ADMIN-7) (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
