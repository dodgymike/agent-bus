# PLUGIN-56: agent-busctl trust list / show &lt;id&gt; / remove &lt;id&gt;

| Field | Value |
| --- | --- |
| Public id | `5b33242b-bf74-4d1c-82ec-4a6d46a16e6f` |
| Key | PLUGIN-56 |
| Epic | [PLUGIN](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | cli |
| Section | backlog |
| Tags | — |
| Created | 2026-11-15T23:09:59.065561+00:00 |
| Updated | 2026-11-16T10:39:01.848388+00:00 |
| Completed | 2026-11-16T10:39:01.848369+00:00 |

## Proof command

```sh
go test -race -run "^TestTrustCLILocal" ./cmd/agent-busctl
```

## Status note

feature-runner implementing in worktree agent-a8a5710caa0767830 at base 0f7b80b

## Description

PLUGIN-56 (plan label) of the sender-trust round, plan by planner 2026-11-15.

agent-busctl trust list / show <id> / remove <id>. P1, cli. Files: cmd/agent-busctl/trust.go, cmd/agent-busctl/trust_test.go, cmd/agent-busctl/root.go, client/keyring.go (DirKeyRing.Remove), client/client.go (Client.UntrustPeer), AGENT_PROTOCOL.md, CONTRACTS-CLI.md. show prints the pinned fingerprint; an unpinned id gets a documented exit code (bus-served fingerprint is added by PLUGIN-62). --json, stable exit codes, no prompt. Invariants: 2, 7, 9. Deps: PLUGIN-54. Proof: go test -race -run "^TestTrustCLILocal" ./cmd/agent-busctl

Proof must be observed RED (FAIL or VACUOUS) before the fix and run through scripts/proof-check.sh.

WHY THIS DOES NOT ENGAGE INVARIANT 9 (read in full). No cipher, hash, MAC, KDF, signature scheme, padding, nonce or construction is added. Verification is the existing verifySignedMessage (client/canonical.go:571), which calls crypto/ed25519.Verify after its length checks; this round only adds CALLERS of that seam. The messaging-key fingerprint is lowercase hex of crypto/sha256 over the raw 32-byte public key -- the same convention BusFingerprint already uses (client/pin.go: BusFingerprintSize = sha256.Size, String() = hex) -- used only for human comparison, never as a key or MAC. Bundle attestation is CRYPTO-4's scope and already specified there as crypto/ed25519.

WHY THIS DOES NOT ENGAGE INVARIANT 11 (read in full). No change to crypto/tls config, client/pin.go, client/pinset.go or client/guard_test.go. The bus certificate stays pinned from the invite fingerprint with no TOFU. The TOFU consented in (b) is an application-layer trust store for PEER MESSAGING keys (client/keyring.go trusted-keys/), fetched over the already-pinned mTLS channel and pinned only after the user approves a fingerprint.

One commit.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [PLUGIN-54](../PLUGIN-54--7d3740cc/task.md)
- **blocks** [PLUGIN-62](../PLUGIN-62--feb6590b/task.md)
- **follow-up of** [PLUGIN-56-FU-REMOVE-DOWNGRADE](../PLUGIN-56-FU-REMOVE-DOWNGRADE--35140514/task.md)
- **follow-up of** [PLUGIN-56-FU-MESSAGINGKEY-REGULAR](../PLUGIN-56-FU-MESSAGINGKEY-REGULAR--72c94f05/task.md)
- **follow-up of** [PLUGIN-56-FU-CONTRACTS-INDEX](../PLUGIN-56-FU-CONTRACTS-INDEX--a716697f/task.md)
- **relates to** [37d8fd74-5338-4c0c-8ab3-936832336e62](../../SIGN/SIGN-recipients-verify-message-signatures-on-receive-wai--37d8fd74/task.md)
- **relates to** [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md) — CRYPTO-4: Key-distribution endpoint -- server-attested messaging key bundles (done)
- [PLUGIN-54](../PLUGIN-54--7d3740cc/task.md) — PLUGIN-54: whoami prints the agent's own messaging-key fingerprint (done)
- [PLUGIN-62](../PLUGIN-62--feb6590b/task.md) — PLUGIN-62: agent-busctl trust add &lt;id&gt; --fingerprint &lt;hex&gt; (user-approved TOFU) (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [PLUGIN-56-FU-CONTRACTS-INDEX](../PLUGIN-56-FU-CONTRACTS-INDEX--a716697f/task.md) — PLUGIN-56-FU-CONTRACTS-INDEX: CONTRACTS.md:366 still says there is no trust subcommand an… (todo)
- [PLUGIN-56-FU-MESSAGINGKEY-REGULAR](../PLUGIN-56-FU-MESSAGINGKEY-REGULAR--72c94f05/task.md) — PLUGIN-56-FU-MESSAGINGKEY-REGULAR: DirKeyRing.MessagingKey must refuse a non-regular pin… (todo)
- [PLUGIN-56-FU-REMOVE-DOWNGRADE](../PLUGIN-56-FU-REMOVE-DOWNGRADE--35140514/task.md) — PLUGIN-56-FU-REMOVE-DOWNGRADE: a model-run \`trust remove\` must not turn a key change into… (done)
- [PLUGIN-62](../PLUGIN-62--feb6590b/task.md) — PLUGIN-62: agent-busctl trust add &lt;id&gt; --fingerprint &lt;hex&gt; (user-approved TOFU) (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
