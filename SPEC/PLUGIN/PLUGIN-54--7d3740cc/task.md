# PLUGIN-54: whoami prints the agent's own messaging-key fingerprint

| Field | Value |
| --- | --- |
| Public id | `7d3740cc-c946-46ca-b2d0-ff19d2434aaa` |
| Key | PLUGIN-54 |
| Epic | [PLUGIN](../epic.md) |
| Status | done |
| Priority | P2 |
| Component | cli |
| Section | backlog |
| Tags | — |
| Created | 2026-11-15T23:09:58.045186+00:00 |
| Updated | 2026-11-16T09:57:57.485116+00:00 |
| Completed | 2026-11-16T09:57:57.485083+00:00 |

## Proof command

```sh
go test -race -run "^TestWhoamiMessagingKeyFingerprint$" ./cmd/agent-busctl
```

## Status note

whoami messaging key fingerprint; code complete in worktree, uncommitted, gates running

## Description

PLUGIN-54 (plan label) of the sender-trust round, plan by planner 2026-11-15.

whoami prints the agent's own messaging-key fingerprint. P2, cli. Files: client/keyring.go (MessagingKeyFingerprint), cmd/agent-busctl/whoami.go, cmd/agent-busctl/whoami_test.go, AGENT_PROTOCOL.md, CONTRACTS-CLI.md. Human line + --json `messaging_key_fingerprint`. Must print the key already in the credential (the one registered at enrolment since RELAY-13) and MUST NOT mint one: Client.MessagingPublicKey mints on first use, and a key minted after enrolment is not the key the bus serves, so its fingerprint would not match what a peer sees. No key -> say so. Invariants: 2, 7, 9. Deps: PLUGIN-50; PLUGIN-40 (whoami.go has uncommitted edits in the worktree now). Proof: go test -race -run "^TestWhoamiMessagingKeyFingerprint$" ./cmd/agent-busctl

Proof must be observed RED (FAIL or VACUOUS) before the fix and run through scripts/proof-check.sh.

WHY THIS DOES NOT ENGAGE INVARIANT 9 (read in full). No cipher, hash, MAC, KDF, signature scheme, padding, nonce or construction is added. Verification is the existing verifySignedMessage (client/canonical.go:571), which calls crypto/ed25519.Verify after its length checks; this round only adds CALLERS of that seam. The messaging-key fingerprint is lowercase hex of crypto/sha256 over the raw 32-byte public key -- the same convention BusFingerprint already uses (client/pin.go: BusFingerprintSize = sha256.Size, String() = hex) -- used only for human comparison, never as a key or MAC. Bundle attestation is CRYPTO-4's scope and already specified there as crypto/ed25519.

WHY THIS DOES NOT ENGAGE INVARIANT 11 (read in full). No change to crypto/tls config, client/pin.go, client/pinset.go or client/guard_test.go. The bus certificate stays pinned from the invite fingerprint with no TOFU. The TOFU consented in (b) is an application-layer trust store for PEER MESSAGING keys (client/keyring.go trusted-keys/), fetched over the already-pinned mTLS channel and pinned only after the user approves a fingerprint.

One commit.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [PLUGIN-40](../PLUGIN-40--9e189cd5/task.md)
- **blocked by** [PLUGIN-50](../PLUGIN-50--aaeb964a/task.md)
- **blocks** [PLUGIN-56](../PLUGIN-56--5b33242b/task.md)
- **blocks** [PLUGIN-60](../PLUGIN-60--2b223004/task.md)
- **blocks** [PLUGIN-62](../PLUGIN-62--feb6590b/task.md)
- **blocks** [PLUGIN-70](../PLUGIN-70--ac4900b9/task.md)
- **relates to** [37d8fd74-5338-4c0c-8ab3-936832336e62](../../SIGN/SIGN-recipients-verify-message-signatures-on-receive-wai--37d8fd74/task.md)
- **relates to** [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md) — CRYPTO-4: Key-distribution endpoint -- server-attested messaging key bundles (done)
- [PLUGIN-40](../PLUGIN-40--9e189cd5/task.md) — PLUGIN-40: whoami/flag to print a project scope's store path (done)
- [PLUGIN-50](../PLUGIN-50--aaeb964a/task.md) — PLUGIN-50: DECISIONS.md: record the sender-trust user consent (done)
- [RELAY-13](../../RELAY/RELAY-13--97f3f1b4/task.md) — RELAY-13: Enrolment registers the agent's messaging public key (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [PLUGIN-56](../PLUGIN-56--5b33242b/task.md) — PLUGIN-56: agent-busctl trust list / show &lt;id&gt; / remove &lt;id&gt; (done)
- [PLUGIN-60](../PLUGIN-60--2b223004/task.md) — PLUGIN-60: Read: new-sender fingerprint and key-changed detection from the CRYPTO-4 bundle (done)
- [PLUGIN-62](../PLUGIN-62--feb6590b/task.md) — PLUGIN-62: agent-busctl trust add &lt;id&gt; --fingerprint &lt;hex&gt; (user-approved TOFU) (done)
- [PLUGIN-70](../PLUGIN-70--ac4900b9/task.md) — PLUGIN-70: sender allowlist keyed to trusted keys, not bus-asserted ids (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
