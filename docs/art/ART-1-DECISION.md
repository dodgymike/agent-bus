# ART-1 — artifact-transfer semantics, threat model and lifecycle — RULED

Task: `55490a33-557b-4715-9b4c-ea9276394c9e` (ART-1). Prepared 2026-10-01 by `deep-diver` as a
draft for the operator to rule on. **RULED 2026-10-01** by the operator via AskUserQuestion — see
Q1-Q4 below and `DECISIONS.md` "2026-10-01 — ART-1: artifact-transfer phasing, encryption and the
backlog split". The backlog changes in §5 have been applied by spec-keeper the same day (§5.4).

Format follows `docs/conv/LIFECYCLE-DECISION.md` and `docs/conv/SUCCESSION-DECISION.md`: one
machine-readable ruling line per decision, then the reasoning.

## 0. Summary

The recommended scope is **two phases**:

- **Phase 1 (MVP): inline artifacts only, with no server change.** An artifact up to the existing
  message body limit (64 KiB minus a bounded header) is an ordinary signed DM whose body is a
  versioned envelope: a header line naming the media type, safe filename, size and SHA-256, followed
  by the raw bytes. The bus does not know it is an artifact. Signing, relay, idempotency, retention,
  audit and ACK/NACK are all reused unchanged. The new work is in `client/` and `cmd/agent-busctl`:
  envelope encode/decode, safe write-to-disk, the Git patch/bundle adapter, and
  `artifact send/receive` subcommands that call the existing `ack`.
- **Phase 2: chunked, resumable, federated transfer** for artifacts above the inline limit. Deferred
  to a later implementation phase; Q2-Q4 (consent model, storage location, size caps) are ruled (see
  §1 and `DECISIONS.md`), but the Phase 2 tasks themselves remain `deferred` until Phase 1 ships. Its
  manifest is itself a Phase 1 envelope message, so ACK correlation and signing are not built twice.

Phase 1 critical path: **ART-1 → ART-2 → ART-14 → ART-15 → ART-18 (inline)**, 5 tasks deep.
The current graph is 10 deep plus an open external dependency (DEPLOY-3). §5 has the detail.

## 1. Rulings (machine-readable, one per line)

```
RULING_SCOPE:        PHASED — Phase 1 inline-only, client-side; Phase 2 chunked deferred to a later implementation phase (Q2-Q4 ruled; see RULING_ENCRYPTION etc. below)
RULING_SIZES:        INLINE_MAX = store.MaxBodyBytes (65536) minus the envelope header, header <= 1024 B; Phase 2 proposal CHUNK = 256 KiB, ARTIFACT_MAX = 64 MiB (<= 256 chunks)
RULING_QUOTA_RETAIN: Phase 1 = existing message retention (24h, store.DefaultMaxAge) and body budget (1 GiB, store.DefaultMaxBytes); Phase 2 = full declared size charged at admission, per-principal fair share, fail-closed, retained 24h = idem.PeerOutageBudget by reference
RULING_PUSH_PULL:    PUSH hop-by-hop between buses, PULL at the edge (recipient downloads from its OWN bus only)
RULING_STORAGE:      BUS_LOCAL; no external blob store; content above ARTIFACT_MAX is sent by reference
RULING_ENCRYPTION:   NONE beyond mTLS transport; plaintext at rest on every bus on the path; stated, not implied; envelope reserves an `enc` field that MUST be "none" and the receiver fails closed on any other value
RULING_FANOUT:       BROADCAST_PROHIBITED; exactly ONE recipient per artifact in Phase 1; conversation-addressed artifacts deferred
RULING_SCANNING:     EXTERNAL_BOUNDARY; the bus and CLI never scan, execute, decompress or extract; "received and digest-verified" is the only claim
RULING_CHARGING:     Phase 2 charges the DECLARED size at manifest admission, not bytes received; released only on a durable terminal record
RULING_FILENAME:     ASCII allow-list [A-Za-z0-9._-], 1..128 bytes, no leading '.', never "." or ".."; anything else REFUSED at send; filename is advisory metadata, never a bus-side path
RULING_COMPLETION:   ATOMIC — receiver writes to a temp file in the target dir, fsyncs, verifies SHA-256, then rename(2); target opened O_EXCL, never overwritten, mode 0600
RULING_CANCEL:       sender may cancel only before completion; after completion nothing is retractable; recipient may delete its copy or refuse at any time; expiry deletes everything; terminal is absorbing
RULING_FEDERATION:   transfer id minted by the ORIGIN bus, fully qualified; each hop owns the copy it holds; resume is per hop; a partition longer than the retry horizon settles undeliverable/horizon_expired
RULING_GIT:          adapters only; produce/consume format-patch and bundle files; verify and `git apply --check` / `git bundle verify` only; never apply, never run hooks, never touch a checkout by default
```

## 2. Constraints these rulings are measured against (with evidence)

| Constraint | Value | Where |
| --- | --- | --- |
| Message body limit (decoded) | 64 KiB, "an agent with a megabyte to share should send a reference to it" | `internal/store/message.go:54-65`; mirrored `client/messages.go:52-56`; enforced `internal/hub/hub.go:1637`, `internal/relay/message.go:790` |
| Send request limit | 128 KiB (base64 + JSON headroom) | `internal/httpapi/messages.go:51-58` |
| Relay payload limit | derived from 64 KiB body x 4/3 + routing | `internal/relay/message.go:137-150` |
| WAL frame limit | 1 MiB per record, "a safety bound, not a tuning knob" | `internal/wal/format.go:69-73` |
| Signing format body limit | 1 MiB; raising it is a new format version | `internal/signing/canonical.go:47-51`; `client/canonical.go:80-92` |
| Message retention | 24h, 1 GiB of retained bodies | `internal/store/store.go:20-37` |
| Recipients per message | 64 | `internal/store/message.go:74` |
| Retry horizon / outage budget | 24h; relay ceiling and ACK retention reference it | `internal/idem/retention.go:27`; `internal/relay/forward.go:70-77`; `internal/ack/retention.go:57` |
| Idempotency retention | 50h10m22s, derived | `internal/idem/retention.go:62-78` |
| ACK terminal states | `delivered`, `refused`, `undeliverable`; terminal is absorbing; no `polled` state | `ACK-CONTRACT.md` §8.1; `internal/ack/state.go:32-60` |
| Recipient refusal classes | `recipient_refused_policy`, `_undecodable`, `_not_addressed`; reveal THAT, never WHAT | `internal/signing/ack.go:137-145`; `internal/ack/state.go:181-184` |
| Recipient ACK boundary | explicit application ACK, never inferred from a poll | `ACK-CONTRACT.md` §4 |
| Broadcast | `POST /v1/broadcast` answers 501; ACK aggregation, when defined, is per-recipient with no roll-up | `ACK-CONTRACT.md` §5.5 |
| Encryption | none; operator 2026-08-02: "encryption can come later" | `SPEC/SIGN/epic.md`; `DECISIONS.md:211` |
| Recipient signature verification | `verifySignedMessage` exists but has no non-test caller | `client/canonical.go:571`; `INVARIANTS.md` "Enforcement status" |
| Metadata bound precedent | conversation name: <= 128 bytes or it is "a body wearing metadata's clothes" | `internal/store/conversation.go:36-45` |
| Expiry as the bound on honest-use state | CONV ruled EXPIRING with no admin path | `docs/conv/LIFECYCLE-DECISION.md` |

## 3. Decisions

Each entry: options, recommendation, reasoning against the invariants, and whether it needs the
operator ("OPERATOR") or is a safe default ("DEFAULT", vetoable but not blocking).

### D0. Scope and phasing — OPERATOR (Q1)

Options: (a) inline-only Phase 1 with no server change, chunked Phase 2 later; (b) build chunked
transfer directly, as the current graph assumes; (c) inline only, cancel chunked.

**Recommend (a).** An inline artifact is a DM. `agent-busctl send --file` already reads a file up
to 64 KiB (`cmd/agent-busctl/send.go:455-466`), so the gap for small artifacts is typing, integrity
check, safe write and the Git adapter, all client-side. Reasoning:

- Invariants 1, 4, 5, 6, 10, 11 are already met by the message path; Phase 1 adds no id, record
  type, WAL record, route or peer frame, so it cannot weaken them.
- Invariant 7: the new capability is CLI subcommands plus `AGENT_PROTOCOL.md` entries, which is
  exactly what invariant 7 asks for. The envelope code goes in `client/`, not `internal/`, so an
  embedding agent can use it.
- Typical agent patches fit in 64 KiB. Larger ones get a clear refusal naming the limit, which is
  the current behaviour of `send` today.
- (b) puts seven server tasks (ART-4..10) on the path before anything is usable. (c) leaves bundles
  and large patches with no path; it is acceptable only if the operator does not need them.

### D1. Maximum inline / artifact / chunk sizes — DEFAULT (Phase 1), OPERATOR for Phase 2 caps (Q4)

- **Inline:** content <= `store.MaxBodyBytes` minus the envelope header; header capped at 1024 B,
  so the guaranteed content capacity is 64512 B. Nothing is raised: the epic forbids silently
  changing RELAY-25 body limits, and raising `MaxBodyBytes` would move `MaxMessageRequestBytes`,
  `MaxRelayBytes`, `MaxBatchBytes` and the store byte budget with it.
- **Phase 2 proposal:** chunk 256 KiB; artifact max 64 MiB (256 chunks). 256 x 32 B SHA-256
  digests = 8 KiB raw, 16 KiB hex, so the full manifest fits in one inline envelope message and is
  signed by the existing SIGN path. 256 KiB also stays under the 1 MiB WAL frame even base64-encoded
  (341 KiB) if a chunk ever has to travel inside one. These are proposed constants; only "fixed
  chunk size, manifest fits in one message" is load-bearing.

### D2. Durable storage quota and retention — DEFAULT

- **Phase 1:** inline artifacts are messages and are bounded by the existing message retention
  (24h) and the 1 GiB retained-body budget. No new quota.
- **Phase 2:** per-bus artifact byte budget (proposed 2 GiB, server flag), per-principal fair share
  on the `maxEntries / (agents + 1)` rule used by idem and ACK (`ACK-CONTRACT.md` §11.2), engaged
  above half the budget. Fail closed (`local_capacity`); nothing is evicted to make room, because
  evicting a live transfer turns an in-progress state into a false absence, the same reason ACK
  §11.2 gives. Retention = `idem.PeerOutageBudget` (24h) by reference: completed artifacts are
  retained 24h from completion, incomplete transfers 24h from last progress. This is the CONV
  EXPIRING pattern: expiry is what bounds honest-use state; no admin cleanup path is required.

### D3. Push versus pull — DEFAULT

Options: (a) push hop-by-hop, recipient pulls from its own bus; (b) recipient pulls end-to-end
from the origin bus; (c) destination bus pulls lazily on consent.

**Recommend (a).** It is forced by the topology: an agent holds an invite, a pinned certificate
and a session for ITS OWN bus only (invariants 3, 11), so (b) would need cross-bus agent sessions
that do not exist. (c) needs reverse-path request routing through intermediates, a new peer-plane
concept. (a) is how message relay already works (outbox, retry horizon, tombstones), so Phase 2
reuses that custody model. In Phase 1 the question does not arise: the message path is (a).

### D4. Bus-local storage versus external blob store — OPERATOR for Phase 2 (Q4), DEFAULT for Phase 1

Options for Phase 2 chunk bytes: (a) side files on the bus data volume, with the WAL as the only
truth for whether a chunk exists; (b) chunk bytes inside WAL records and served from memory;
(c) an external blob store (S3 or similar).

**Recommend (a).** Write order: chunk file written and fsynced, then the WAL record that references
it commits; a chunk file not referenced by a committed WAL record is an orphan and is deleted at
startup **with a specific log line** (invariant 6: discard is allowed, silent discard is not). This
keeps one source of truth, as ART-6 requires ("no independent competing truth").

**This narrows invariant 5's first clause** ("memory is the serving copy") for artifact BYTES:
they would be served from disk, with only metadata in memory. Its second clause (crash recovers to
a prefix of accepted history) is kept. A narrowing needs a dated `DECISIONS.md` entry, which is
why this is an operator question. (b) keeps invariant 5 literally but puts up to the full artifact
budget in RAM and in replay time; it is only acceptable with a much smaller cap (for example
256 MiB per bus). (c) adds a trust boundary, credentials and a dependency (invariant 8) and is not
recommended for this project.

### D5. Encryption and key distribution (ART-12) — OPERATOR to confirm (Q2)

Options: (a) no encryption beyond mTLS: every bus on the path can read artifacts, plaintext at
rest; (b) at-rest encryption under a bus-held key (protects a stolen disk only, not a malicious
bus); (c) end-to-end encryption with an audited library (for example libsodium sealed boxes or
`age`).

**Recommend (a), stated explicitly.** It is the operator's 2026-08-02 ruling for messages ("encryption
can come later"), and artifacts travel the same path. (c) is blocked on prerequisites that do not
exist: no endpoint distributes messaging public keys (`ACK-CONTRACT.md` §6), CRYPTO-4 key-bundle
distribution is open, and CRYPTO-5..9 are parked pending a new operator decision. Starting (c) under
ART would revive the parked CRYPTO work through a side door. (b) adds key storage and rotation for
a narrow threat and still needs an invariant-9 library review.

Kept open for later: the envelope carries `enc`, which MUST be `"none"` in v1, and the receiver
refuses any other value with `recipient_refused_undecodable`. A future encrypted envelope can then
never be misread as plaintext, and the SHA-256 digests work over ciphertext unchanged.

Metadata exposed to every bus on the path under (a): sender, recipient, size, media type, safe
filename, digest, and the content itself. The audit log records metadata only (invariant 6), as
for any message.

Invariant 9 note: Phase 1 uses stdlib `crypto/sha256` as a content digest and the existing Ed25519
message signature. A Phase 2 flat list of per-chunk SHA-256 digests inside a signed manifest is a
plain content-addressing list, not a new MAC or signature construction, but the security gate
should confirm that reading in ART-2. Recipient-side signature verification is still not wired
(`client/canonical.go:571`), so artifact authenticity is bus-attributed, exactly as for messages.
ART does not fix that and should not try to.

### D6. Broadcast prohibited versus explicit aggregation — DEFAULT

**Recommend prohibit.** Broadcast answers 501 today, and `ACK-CONTRACT.md` §5.5 rules that any
future aggregation is per-recipient with no roll-up (a roll-up is a roster-size oracle). Phase 1:
exactly one recipient per artifact; the CLI refuses more. Sending to N agents is N sends. Multiple
recipients (<= 64, `store.MaxRecipients`) and conversation-addressed artifacts are later additions
that need no format change, because ACK rows are already keyed per recipient (`ACK-CONTRACT.md`
§3.2).

### D7. Malware / content-scanning boundary (ART-13, part 1) — DEFAULT

**Recommend an explicit external boundary.** The bus never scans, executes, decompresses or extracts.
The CLI writes one opaque regular file and never unpacks an archive. "Received and digest-verified"
is the only claim made; it is never described as "safe". A caller that wants scanning runs its own
scanner on the written file. Because nothing is ever extracted, archive bombs and decompression
bombs have no reachable code path in Phase 1; ART-13's test asserts that no extraction exists
rather than defending one. Multi-file archives are out of scope; a Git bundle is one file and is
only inspected by `git bundle verify` (D13).

### D8. Partial-transfer charging and backpressure — DEFAULT (Phase 2 only)

**Recommend charging the full declared size at manifest admission** as a durable reservation,
released only when a terminal record (complete, cancelled, expired, refused) is committed. Charging
bytes as they arrive lets a principal open many transfers and stall them, which is the partial-upload
bypass ART-4 names. Backpressure is the existing shape: 503 with `Retry-After`, and `local_capacity`
when refused for capacity. Relay retries do not re-charge because the reservation is keyed on the
origin transfer id (invariant 10: same key + same payload is a retry). Phase 1 has no partial state.

### D9. Unicode filename normalization and metadata disclosure (ART-13, part 2) — DEFAULT

Options: (a) ASCII allow-list; (b) NFC normalization via `golang.org/x/text/unicode/norm`;
(c) accept any valid UTF-8.

**Recommend (a):** `[A-Za-z0-9._-]`, 1..128 bytes, no leading `.`, never `.` or `..`, refused at
send with a message naming the rule (`--name` overrides the source filename). This removes
normalization, homoglyph, case-folding and path-separator questions instead of handling them, and
needs no third-party dependency (invariant 8). 128 bytes matches the conversation-name bound
(`internal/store/conversation.go:36-45`). The filename is advisory: the receiver writes to a path
the CALLER names or to `<dir>/<safe-name>`, never to a path derived from the sender's original. (b)
is a dependency for a cosmetic gain; (c) reopens traversal and normalized-duplicate attacks. Metadata
disclosure is covered in D5.

### D10. Atomic completion and publish — DEFAULT

**Recommend:** Phase 1 receiver: create a temp file in the target directory, write, fsync, verify
size and SHA-256, `rename(2)` to the final name opened `O_EXCL` (never overwrite), mode 0600,
regular file only, fsync the directory. Only after that does the CLI send `ack` delivered. A digest
or size mismatch deletes the temp file and sends `refused` with `recipient_refused_undecodable`.
Phase 2 adds the bus-side equivalent: one WAL commit of a `complete` record after every chunk file is
fsynced and the whole digest verified (ART-8).

### D11. Sender versus recipient deletion and cancel authority — DEFAULT

**Recommend:** the sender may cancel only before completion. After completion nothing is retractable,
the same as a delivered message; a retraction is a new message (`docs/comms/RETRACT.md`). The
recipient may delete its local copy, or refuse, at any time; refusal is the existing `ack --refuse`.
Expiry (D2) deletes all bus-side state. Terminal states are absorbing (ACK §8.1): `complete` cannot
become pending, and `cancelled` cannot become complete. No admin path is required, by the same
reasoning as CONV-SUCCESSION: expiry already bounds state.

### D12. Cross-bus ownership and partition resume — DEFAULT (Phase 2 only)

**Recommend:** the transfer id is minted by the ORIGIN bus and fully qualified like a message id
(invariants 1, 2); intermediates never mint one. Each hop owns the copy it holds, with the same
custody rule as the relay outbox. Resume is per hop: the receiving hop reports what it has, the
sending hop sends the rest, idempotent per (transfer id, chunk index, digest). A partition longer
than the retry horizon settles `undeliverable` / `horizon_expired` to the sender through the existing
ACK path (ACK-14 bounce). In Phase 1 this is all the message path.

### D13. Git adapters (ART-14) — DEFAULT

Adapters only. `artifact send --git-patch <range>` runs `git format-patch --stdout`;
`--git-bundle <ref>` runs `git bundle create`. On receive, verification is limited to
`git apply --check` (patch) or `git bundle verify` (bundle), plus the optional base SHA from the
header. Never apply, never fetch into a repository, never run hooks, never change a checkout. Git is
invoked with a fixed argv (no shell) and `-c core.hooksPath=/dev/null`. The bus is not a Git
replacement.

### ACK correlation (ART-11) — DEFAULT, follows from D0

The artifact is a message, so its ACK correlation key is the message id. The recipient's
`artifact receive` sends `delivered` only after D10 completes, and `refused` with a fixed class
otherwise: `_undecodable` (bad envelope, unknown `enc`, digest mismatch), `_policy` (unsafe filename,
media type refused, target exists). Hop receipt and recipient verification stay separate because
ACK already separates `in_flight` from `delivered` (§1). The sender uses the existing
`ack-status`. No new state, frame or class. In Phase 2 the manifest message is the ACK subject, so
this does not change.

## 4. Invariant check (all read in full: 1, 2, 4, 5, 6, 7, 9, 10, 11)

| Inv | Phase 1 | Phase 2 |
| --- | --- | --- |
| 1 | No new id; message id minted by the bus | Transfer id minted by the origin bus; never reused |
| 2 | Fully qualified sender and recipient, unchanged | Transfer id qualified by origin bus |
| 4 | Send path unchanged; recipient ACK only after fsync + verify | Chunk file fsync before WAL commit before acknowledgement |
| 5 | Unchanged | **Narrowed** for artifact bytes if D4 (a) — needs `DECISIONS.md` |
| 6 | Audit records metadata only; artifact is a body | Orphan chunk discard logged specifically; no artifact bytes in the audit log |
| 7 | `artifact send/receive` subcommands + `AGENT_PROTOCOL.md` in the same task; code in `client/` | Same |
| 9 | stdlib SHA-256 digest + existing Ed25519 signature; no new construction | Flat digest list in a signed manifest; security gate confirms |
| 10 | Message idempotency key reused | Per (transfer id, chunk index, digest); conflicting digest refused and logged, no disconnect |
| 11 | Unchanged | Peer chunk route under `RequirePeerPrincipal`, never on the unauthenticated allow-list |

## 5. Effect on the ART backlog (applied by spec-keeper after the operator ruled — see §5.4)

### 5.1 Current graph (from `SPEC/ART/*/task.md`)

Longest chain, 10 tasks:
`ART-1 → ART-2 → ART-4 → ART-6 → ART-7 → ART-8 → ART-9 → ART-10 → ART-15 → ART-18`,
and ART-18 also waits on DEPLOY-3 (todo, P2). ACK-1 and ACK-12 are done.

### 5.2 Proposed changes

| Task | Proposal | Reason |
| --- | --- | --- |
| ART-1 | Close on the operator's ruling + `DECISIONS.md` entry | This doc |
| ART-2 | **Phase 1, keep.** Retarget to the client-side envelope v1 (header + bytes) in `client/`, with a reserved envelope-version namespace; include the Phase 2 manifest form so it is designed once. Proof path moves from `./internal/artifact` to `./client` | D0, D1, D5 |
| ART-12 | **Close as decided by ART-1** (no encryption, `enc` must be `none`, fail closed). Fold the policy test into ART-2. File a parked/deferred successor for E2E artifact encryption, blocked on a new operator decision, like CRYPTO-8. Drop its edges to ART-7 and ART-11 | D5 |
| ART-13 | **Phase 1, keep, shrink.** Filename allow-list + safe atomic write + assert no extraction path exists. Code in `client/`/`cmd/agent-busctl`. Can start in parallel with ART-2 | D7, D9, D10 |
| ART-14 | **Phase 1, keep.** Depends on ART-2 | D13 |
| ART-11 | **Merge into ART-15** (Phase 1): the mapping is two CLI calls to the existing `ack`. Drop its ACK-1/ART-3/ART-5/ART-9/ART-12 edges | ACK correlation section |
| ART-15 | **Phase 1, keep.** `artifact send/receive/status`, `--json`, stable exits; status reuses `ack-status` | D0 |
| ART-17 | **Phase 1, keep, run in parallel.** Invariant 7 already requires each task's `AGENT_PROTOCOL.md` entry; ART-17 is the closing consolidation | — |
| ART-18 | **Split.** ART-18 (inline) in Phase 1 on the existing `tests/e2e` three-bus harness (`tests/e2e/threebus_ack_test.go`, bus-serve.sh-based), **dropping the DEPLOY-3 edge**. A Phase 2 successor covers chunked/partition/restart | D0 |
| ART-16 | **Defer to Phase 2.** Inline artifacts are already audited as messages (metadata only) | D0 |
| ART-3 | **Defer to Phase 2.** Phase 1 consent = the existing DM rules plus recipient refusal | D0, Q3 |
| ART-4 | **Defer to Phase 2.** Consider merging into ART-6 (the charge is a durable reservation) | D2, D8 |
| ART-5 | **Defer, merge into ART-7.** Version negotiation follows the ACK-10 pattern; a separate task adds a hop to the chain | — |
| ART-6, ART-7, ART-8, ART-10 | **Defer to Phase 2** | D0 |
| ART-9 | **Defer, merge into ART-8.** With digests in the signed manifest, a chunk is idempotent by (index, digest); substitution fails digest verification in ART-8 | D12 |

### 5.4 Applied (spec-keeper, 2026-10-01)

The table above is now applied against the live backlog, exactly as proposed except where noted:

- ART-2, ART-13, ART-14, ART-15, ART-17 retargeted/kept per the table.
- ART-11 merged into ART-15; its ACK-1/ART-3/ART-5/ART-9/ART-12 edges dropped.
- ART-12 closed (superseded by ART-1) as decided by Q2; its policy test folded into ART-2's scope.
  A new successor, **ART-19** (`task-key-ART` reservation, value 19), files the parked E2E
  artifact-encryption follow-up, deferred, blocked on a new operator decision.
  Its ART-7/ART-11 edges were dropped rather than carried forward (ART-11 no longer exists as a
  separate task).
- ART-18 split: ART-18 itself retargeted to the Phase 1 inline acceptance scope (three-bus harness,
  `tests/e2e`), with its DEPLOY-3 edge dropped. A new successor, **ART-20** (`task-key-ART`
  reservation, value 20), carries the Phase 2 chunked/partition/restart acceptance scope and depends
  on ART-18.
- ART-5 merged into ART-7, ART-9 merged into ART-8, ART-4 merged into ART-6 — each absorption keeps
  the absorbing task's number, appends the merged scope to its description, and records a
  `supersedes` edge from the absorbing task to the absorbed one.
- Phase 2 tasks — ART-3, ART-6, ART-7, ART-8, ART-10, ART-16, ART-19, ART-20 — set to status
  `deferred` so `claim-next` does not hand them out ahead of Phase 1.
- ART-2/ART-13/ART-14 `proof_cmd`s repointed from the never-created `./internal/artifact` package to
  `./client` or `./cmd/agent-busctl`, matching the Phase 1 client-side design.

Resulting ART task count: 18 before, 15 after (18 minus ART-11/ART-5/ART-9/ART-4 merged away, plus
ART-19/ART-20 added) = 15.

### 5.3 Resulting critical path

Phase 1 (5 deep; ART-13 and ART-17 run beside it):

```
ART-1 ──> ART-2 ──> ART-14 ──> ART-15 (+ART-11) ──> ART-18 (inline)
  └─────> ART-13 ──────────────────┘
  └─────> ART-17 (docs, parallel; closes last)
```

Phase 2 (Q2-Q4 ruled; implementation deferred until Phase 1 ships), 5 deep from ART-2:

```
ART-2 ──> ART-6 (+ART-4) ──> ART-7 (+ART-5) ──> ART-8 (+ART-9) ──> ART-10 ──> ART-18-P2
           ART-3 ───────────────┘                                   ART-16 ──┘
```

Total ART task count: 18 before, 15 after (see §5.4) — ART-11, ART-5, ART-9 and ART-4 merged away,
ART-12 closed, ART-19 and ART-20 added, and Phase 1 no longer depends on DEPLOY-3.

## 6. Risks and residual unknowns

- **Phase 1 usefulness depends on size.** Patches over ~63 KiB and most bundles are refused until
  Phase 2. I did not measure real patch sizes from agent traffic; that is a hypothesis.
- **Authenticity is bus-attributed only** until recipient-side signature verification is wired
  (`client/canonical.go:571` has no non-test caller). This affects all messages, not just artifacts.
- **Inline artifacts share the message body budget** (1 GiB, 24h). A burst of 64 KiB artifacts
  competes with ordinary messages. Existing per-agent send limits apply; no new bound is added.
- **ACK retention is 24h.** A recipient that runs `artifact receive` after 24h leaves the sender at
  `unknown`. That is the existing ACK contract, not a new gap.
- Reading coverage: I read INVARIANTS.md in full, every `SPEC/ART/*/task.md`, both CONV decision
  docs, and `ACK-CONTRACT.md` §§4, 5.5, 8.1 and 11 only (not the whole contract). I did not read
  PROTOCOL.md or the CONV epic tasks.
- Rollback: Phase 1 adds client code and subcommands only. Removing it leaves no server state or
  on-disk format behind, apart from messages whose bodies happen to be envelopes, which expire in 24h.

## 7. Questions for the operator

**Q1. MVP scope. RULED: (a), "Inline now, chunked later".** Should the first deliverable be
inline-only artifacts (up to ~63 KiB, client-side, no server change), with chunked transfer later?
- (a) Phase 1 inline now, Phase 2 chunked later — **recommended, RULED**
- (b) Build chunked/resumable transfer directly (current plan, about 10 tasks deep)
- (c) Inline only; cancel chunked transfer

**Q2. Encryption for artifacts. RULED: (a), "mTLS only for now".** Your 2026-08-02 ruling for
messages was "encryption can come later". Does that also apply to artifacts (code, patches,
bundles)?
- (a) Yes: mTLS only, every bus on the path can read them, plaintext at rest, stated in the docs; the
  format reserves a field so encryption can be added later — **recommended, RULED**
- (b) Encrypt at rest on the bus with a bus-held key (protects a stolen disk, not a malicious bus)
- (c) End-to-end encryption is required before artifacts ship (reopens the parked CRYPTO work)

**Q3. Consent for large (Phase 2) artifacts. RULED: (a), "Push within quota".** May a sender push a
large artifact to a recipient without asking first?
- (a) Yes, within the recipient's quota; the recipient can refuse, which deletes it — **recommended,
  RULED**
- (b) No: the recipient must accept the manifest before any chunk is stored or relayed
- (c) Only from senders on a per-recipient allow-list

**Q4. Where large (Phase 2) artifact bytes live, and the size cap. RULED: (a), "Files on data
volume".**
- (a) Files on the bus data volume, with the WAL as the only record of what exists; 64 MiB per
  artifact, 2 GiB per bus. This narrows invariant 5 ("memory is the serving copy") for artifact
  bytes and needs a `DECISIONS.md` entry — **recommended, RULED**
- (b) Inside the WAL and in memory, keeping invariant 5 as written, with a small cap (for example
  8 MiB per artifact, 256 MiB per bus)
- (c) An external blob store (adds a dependency and a new trust boundary)

All four rulings, and the narrowing of invariant 5 for Q4, are recorded in `DECISIONS.md`
("2026-10-01 — ART-1: artifact-transfer phasing, encryption and the backlog split"), which also
folds in ART-12 (Q2 settles it).
