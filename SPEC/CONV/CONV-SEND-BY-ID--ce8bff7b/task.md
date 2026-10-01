# CONV-SEND-BY-ID: address a conversation by id instead of tracking participants -- route + CLI + protocol entry

| Field | Value |
| --- | --- |
| Public id | `ce8bff7b-0717-4c03-b4f7-e93e55c82288` |
| Key | CONV-SEND-BY-ID |
| Epic | [CONV](../epic.md) |
| Status | done |
| Priority | P2 |
| Component | conv |
| Section | backlog |
| Tags | — |
| Created | 2026-08-15T08:56:20.629515+00:00 |
| Updated | 2026-09-01T07:03:12.090714+00:00 |
| Completed | 2026-09-01T07:03:12.090697+00:00 |

## Proof command

```sh
go test -race -run "TestConversationSend" ./internal/httpapi ./internal/hub
```

## Description

The point of the whole epic, in the operator's words: clients "send using the uuid to send messages
rather than track the other participants in the conversation."

Sending to a conversation id resolves to the CURRENT membership AT SEND TIME, server-side. The
client does not enumerate participants and must not need to.

DELIBERATE CONTRAST WITH BROADCAST, and it matters: `store.Message.Broadcast` is stored as a FLAG
rather than an expanded recipient list precisely because expanding it "would freeze the roster as it
stood at send time into the durable record, which is both larger and wrong"
(internal/store/message.go:200-208). **A conversation is the OPPOSITE case** -- its audience is
EXPLICIT and bounded, and the signing layer already covers a sorted, deduplicated recipient list
(internal/signing/canonical.go:236-292). Decide and DOCUMENT whether the durable record stores the
expanded recipient list (signature-covered, auditable, freezes the roster at send time -- which for
a conversation is CORRECT, since membership at send time is exactly what authorised delivery) or a
conversation-id reference. Both are defensible; the reasoning must be written down, and it must
engage with the broadcast comment above rather than ignoring it.

INVARIANT 6: the audit record carries `recipients` PLURAL already
(internal/store/message.go:245-255), and it carries METADATA AND ROUTING ONLY -- never bodies.

BOUND: `store.MaxRecipients = 64` is the OPERATIVE durable bound (internal/store/message.go:72), NOT
`signing.MaxRecipients = 4096` (internal/signing/canonical.go:65). `internal/relay/signed_test.go:667`
asserts store <= signing. A conversation cannot exceed 64 participants without changing the durable
bound, and changing it needs its own justification. State the limit in the CLI help and
AGENT_PROTOCOL.md -- an agent must not discover it by being refused.

INVARIANT 7 (same task, non-negotiable): ship the `cmd/agent-busctl` subcommand AND the
AGENT_PROTOCOL.md entry IN THIS TASK. `--json` everywhere, stable documented exit codes, no
interactive prompt. `scripts/bus-*.sh` wrappers are RETIRED; adding one is FORBIDDEN. The client
package cannot live under `internal/`. Verify through the COMPILED CLI against a running server --
never hand-written curl.

Definition of done:
  1. Send-to-conversation-id route resolving membership server-side.
  2. `agent-busctl` subcommand + AGENT_PROTOCOL.md entry + CONTRACTS-HTTP.md/CONTRACTS-CLI.md.
  3. The expanded-list-vs-reference decision written down with reasoning.
  4. The 64-participant bound documented in the agent-facing surface.
  5. Proof exercised through the COMPILED CLI against a running server.

Blocked by CONV-CREATE-CLI.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [CONV-CREATE-CLI](../CONV-CREATE-CLI--627d20e0/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CONV-CREATE-CLI](../CONV-CREATE-CLI--627d20e0/task.md) — CONV-CREATE-CLI: mint a conversation -- HTTP route + agent-busctl subcommand + AGENT_PROT… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CONV-EXPIRY-SWEEP](../CONV-EXPIRY-SWEEP--0761fcee/task.md) — CONV-EXPIRY-SWEEP: implement the idle-TTL conversation collector ruled by CONV-LIFECYCLE (done)
- [CONV-LIST-CLI](../CONV-LIST-CLI--aafefd8a/task.md) — CONV-LIST-CLI: list and show the conversations the caller participates in (agent surface) (done)
- [CONV-TRACK-WIRE-FU-SENDROUTING](../CONV-TRACK-WIRE-FU-SENDROUTING--71f63368/task.md) — CONV-TRACK-WIRE-FU-SENDROUTING: cross-bus conversation-send routing: let a local client s… (done)
- [TUI-19](../../TUI/TUI-19--8228d24a/task.md) — TUI-19: delivered messages carry no conversation id, so the TUI (and any other client) gr… (todo)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
