# SIGN: recipients verify message signatures on receive (wait/history/conversation), refusing unverifiable messages

| Field | Value |
| --- | --- |
| Public id | `37d8fd74-5338-4c0c-8ab3-936832336e62` |
| Key | _(null in the export)_ |
| Epic | [SIGN](../epic.md) |
| Status | todo |
| Priority | P1 |
| Component | crypto |
| Section | backlog |
| Tags | — |
| Created | 2026-10-01T20:21:41.377073+00:00 |
| Updated | 2026-10-01T20:22:39.719536+00:00 |
| Completed | — |

## Proof command

```sh
go test -race -run "^TestReceiveRejectsBadSignature$" ./client
```

## Description

EVIDENCE (verified first-hand 2026-10-01, not taken on SIGN-6's word). `verifySignedMessage` at client/canonical.go:571 has ZERO non-test callers anywhere in the repo: `grep -rn verifySignedMessage client/ cmd/ internal/` shows only canonical.go's own definition/comments plus client/wedge_test.go and client/relayverify_test.go (both _test.go). client/messages.go:946 `Client.Read` calls validateBatch (client/messages.go:1009) and nothing else -- validateBatch (messages.go:1042) only checks that server-supplied strings are safe to print/store, per its own doc comment. cmd/agent-busctl has no call either. internal/relay's `VerifyRelayed`/`attest.Verify` (internal/relay/signed.go, ack.go) verify a DIFFERENT thing -- the BUS-level attestation/trust signature on a relayed envelope -- not the end recipient's verification of the sender's Ed25519 MESSAGE signature; that plane is unaffected by this gap and this task does not touch it.

client/wedge_test.go:505-552 `TestReadDoesNotYetVerifyReceivedMessages` is live at HEAD and pins exactly this: its own comment says 'Client.Read does not call verifySignedMessage... an unverifiable body reaches the caller' and 'Do NOT fix this test by deleting it. Deleting it removes the only record that the read path is unverified.' The seam (verifySignedMessage + KeyRing) is proved in isolation by TestVerificationSeamCannotBeWedged in the same file, but nothing wires it into the production read path.

SIGN-6 (c9e4aea1-3eb8-4a75-9684-35cca569a0aa) is marked done, but its OWN description carries a 2026-08-14 amendment (author codex-1, per the task's notes journal) stating verbatim: 'the receive-side requirement is production, not only a future helper... wire the fail-closed verification policy through the actual watch/read path... This task therefore BLOCKS RELAY-25 (10491a01) for its signed-delivery acceptance.' RELAY-25 (10491a01-30ae-4699-b5f1-a1993e026dd8) is ALSO marked done (completed 2026-08-23), and no note or commit in either task's journal shows the wiring landing -- the wedge test confirms it did not: it is unchanged and still describes the gap as open. So both tasks were completed over an unresolved blocking requirement in SIGN-6's own text. This task (SIGN-9) is the one that actually closes it; do not re-close SIGN-6 or re-open it, file forward.

WHAT 'DONE' MEANS FOR THIS TASK. The client verifies every received message's detached Ed25519 signature (client/canonical.go's signedMessage/verifySignedMessage, SIGN-1's canonical format) against the sender's enrolled/trusted messaging key BEFORE surfacing it to a caller, on every production receive path: Client.Read (client/messages.go:946, used by `agent-busctl watch` and anything polling /v1/wait or /v1/messages), and any history/conversation read path that returns message bodies (check client/ and cmd/agent-busctl for a conversation/history reader at the time this is picked up -- CONV-CREATE-CLI and related CONV tasks post-date SIGN-6's amendment and may already have one; if so it needs the same wiring, not a separate task).

SENDER KEY RESOLUTION: use the KeyRing interface that already exists (client/keyring.go) -- resolves a fully-qualified sender id to a trusted Ed25519 messaging public key via a local trust store (client/keyring.go's TrustedKey / TrustedKeysDirName, populated out-of-band today via `agent-busctl trust <agent-id> <base64-key>`). CRYPTO-4 (68ff679d, todo) -- the server-attested key-bundle distribution endpoint -- does NOT exist; client/keyring.go's own file comment states this plainly and forbids any fallback (no TOFU, no 'trust the key the bus handed over', no verification-optional switch). Do NOT invent one here. On a bus where no key has been exchanged out-of-band, every message is unverifiable and every body must be discarded -- that is the correct, documented behaviour per client/keyring.go, not a blocker for this task. If CRYPTO-4 landing later changes how keys are resolved, that is CRYPTO-4's scope, not this one's.

BEHAVIOUR ON VERIFICATION FAILURE, per the already-settled wedge policy (client/wedge_test.go's file comment, SIGN-6's description item 5): the CURSOR ADVANCES (an unverifiable message was durably delivered and cannot be un-sent; blocking the cursor hands anyone who can inject one bad message a permanent DoS), the BODY IS DISCARDED and never reaches the calling agent, and the event is RECORDED loudly (message id, claimed sender, which check failed -- never swallowed). Populate Batch.Rejected (client/messages.go's Batch/RejectionReason types already exist: RejectedNoSignature, RejectedSignatureEncoded, RejectedSignatureLength, RejectedSignatureInvalid, etc., client/messages.go:380-384) instead of Batch.Messages for anything that fails verifySignedMessage. `agent-busctl watch`/the CLI read path needs a stable, documented exit code and a --json field surfacing rejections (invariant 7) -- never silently drop them, never silently pass them through.

RELAYED MESSAGES: a message that arrived via internal/relay from another bus carries the SAME signed envelope byte-exact (SIGN-7, aeb90793, done) -- the recipient verifies the ORIGIN sender's message signature exactly as for a locally-originated message; the bus-level VerifyRelayed/attestation check (internal/relay/signed.go) is a separate, already-enforced plane and this task must not conflate or duplicate it.

INVARIANTS TO READ IN FULL BEFORE CODING: 2 (fully-qualified ids -- sender resolution must use the full <bus-id>.<agent-id> key into the KeyRing, never a shortened form), 7 (CLI surface -- the capability ships with a cmd/agent-busctl change and an AGENT_PROTOCOL.md entry in the SAME task; no hand-written HTTP, no scripts/bus-*.sh wrapper), 9 (never write our own crypto -- this task calls verifySignedMessage/crypto/ed25519's existing Verify and nothing more; no new primitive), 10 (idempotency/disconnects -- a rejected-on-receive message must not disconnect the poller; this is a receive-side verification failure, not a protocol violation by the CALLER of /v1/wait, so apply invariant 10's 'can a merely buggy client reach this line' test before adding any disconnect).

DOWNSTREAM: ART Phase 1 artifact authenticity depends on this (relates to ART-2 d8b2b551-d100-4e90-9a6c-70767d8ba0d5 and ART-18 ef028209-2744-46ec-bdeb-daff7d4e54b2 -- edges to be added by spec-keeper). relates to / follow_up of SIGN-6 (c9e4aea1-3eb8-4a75-9684-35cca569a0aa) -- the task whose own description first named this gap and whose completion did not close it.

PROOF: go test -race -run "^TestReceiveRejectsBadSignature$" ./client -- RED TODAY: scripts/proof-check.sh reports verdict=VACUOUS class=test exit=0 tests_run=0 top_level=0 skipped=0 failed=0 empty_pkgs=1 (the test does not exist yet; empty package, zero tests run). The test must assert: an unsigned, a tampered-body, a wrong-key and a replayed-but-stale-trust message are all absent from Batch.Messages and present in Batch.Rejected with the correct RejectionReason, driven through the REAL Client.Read over a real httptest server (matching the composition-test style already used for SIGN-2/SIGN-6, internal/httpapi/composition_test.go), plus a compiled-CLI (`agent-busctl watch --json`) exercise per invariant 7 and PITFALLS.md's 'exercise it the way an agent would' rule.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **relates to** [ART-18](../../ART/ART-18--ef028209/task.md)
- **relates to** [ART-2](../../ART/ART-2--d8b2b551/task.md)
- **relates to** [SIGN-6](../SIGN-6--c9e4aea1/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [ART-18](../../ART/ART-18--ef028209/task.md) — ART-18: Single-bus and three-bus inline artifact acceptance (Phase 1) (done)
- [ART-2](../../ART/ART-2--d8b2b551/task.md) — ART-2: Versioned authenticated artifact manifest and canonical metadata (done)
- [CONV-CREATE-CLI](../../CONV/CONV-CREATE-CLI--627d20e0/task.md) — CONV-CREATE-CLI: mint a conversation -- HTTP route + agent-busctl subcommand + AGENT_PROT… (done)
- [CRYPTO-10](../../CRYPTO/CRYPTO-10--68ff679d/task.md) — CRYPTO-10: \`agent-bus verify\` helper + scripts/bus-*.sh validate-before-accept + AGENT_PR… (done)
- [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md) — CRYPTO-4: Key-distribution endpoint -- server-attested messaging key bundles (todo)
- [RELAY-25](../../RELAY/RELAY-25--10491a01/task.md) — RELAY-25: fed-smoke.sh: the epic's deliverable -- three-bus loopback federation smoke test (done)
- [SIGN-1](../SIGN-1--43fd21ae/task.md) — SIGN-1: Canonical signing format for messages (Ed25519 detached signatures) (done)
- [SIGN-2](../SIGN-2--1c183f10/task.md) — SIGN-2: Sign on the send path (Ed25519 detached signature travels with the message) (todo)
- [SIGN-6](../SIGN-6--c9e4aea1/task.md) — SIGN-6: A signature is MANDATORY on the wire -- ingest policy and fail-closed handling of… (done)
- [SIGN-7](../SIGN-7--aeb90793/task.md) — SIGN-7: Cross-bus relay preserves the signed envelope byte-exact -- an intermediate bus c… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
