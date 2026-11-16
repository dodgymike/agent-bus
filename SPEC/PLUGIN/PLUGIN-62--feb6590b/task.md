# PLUGIN-62: agent-busctl trust add &lt;id&gt; --fingerprint &lt;hex&gt; (user-approved TOFU)

| Field | Value |
| --- | --- |
| Public id | `feb6590b-171f-4ee3-883e-55e6da961700` |
| Key | PLUGIN-62 |
| Epic | [PLUGIN](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | cli |
| Section | backlog |
| Tags | — |
| Created | 2026-11-15T23:10:02.304895+00:00 |
| Updated | 2026-11-16T12:41:22.487565+00:00 |
| Completed | 2026-11-16T12:41:22.487548+00:00 |

## Proof command

```sh
go test -race -run "^TestTrustAddRequiresMatchingFingerprint$" ./cmd/agent-busctl
```

## Status note

in progress (feature-runner): trust add <id> --fingerprint; S1 resolved (CRYPTO-4 never auto-pins; bus signing key from invite); pins via DirKeyRing.PinIfAbsent (PLUGIN-76)

## Description

PLUGIN-62 (plan label) of the sender-trust round, plan by planner 2026-11-15.

agent-busctl trust add <id> --fingerprint <hex> (user-approved TOFU). P1, cli. Files: cmd/agent-busctl/trust.go, cmd/agent-busctl/trust_test.go, client/client.go (Client.TrustPeerByFingerprint), client/keyring.go (rewrite the "DO NOT INVENT A FALLBACK" file comment to the consented rule, citing PLUGIN-50), AGENT_PROTOCOL.md, CONTRACTS-CLI.md. Fetch the bundle (CRYPTO-4), compute the fingerprint, require an exact match with --fingerprint (64 lowercase hex, parsed like ParseBusFingerprint; no prefix match, no default, no --yes). Same key already pinned -> idempotent success; different key pinned -> refuse, tell the user to `trust remove` first. `trust show` gains the bus-served fingerprint for an unpinned id. Invariants: 2, 3, 7, 9, 10, 11. Deps: PLUGIN-50, PLUGIN-54, PLUGIN-56, CRYPTO-4. BLOCKED ON DECISION S1. Proof: go test -race -run "^TestTrustAddRequiresMatchingFingerprint$" ./cmd/agent-busctl

Proof must be observed RED (FAIL or VACUOUS) before the fix and run through scripts/proof-check.sh.

WHY THIS DOES NOT ENGAGE INVARIANT 9 (read in full). No cipher, hash, MAC, KDF, signature scheme, padding, nonce or construction is added. Verification is the existing verifySignedMessage (client/canonical.go:571), which calls crypto/ed25519.Verify after its length checks; this round only adds CALLERS of that seam. The messaging-key fingerprint is lowercase hex of crypto/sha256 over the raw 32-byte public key -- the same convention BusFingerprint already uses (client/pin.go: BusFingerprintSize = sha256.Size, String() = hex) -- used only for human comparison, never as a key or MAC. Bundle attestation is CRYPTO-4's scope and already specified there as crypto/ed25519.

WHY THIS DOES NOT ENGAGE INVARIANT 11 (read in full). No change to crypto/tls config, client/pin.go, client/pinset.go or client/guard_test.go. The bus certificate stays pinned from the invite fingerprint with no TOFU. The TOFU consented in (b) is an application-layer trust store for PEER MESSAGING keys (client/keyring.go trusted-keys/), fetched over the already-pinned mTLS channel and pinned only after the user approves a fingerprint.

One commit.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [PLUGIN-56-FU-REMOVE-DOWNGRADE](../PLUGIN-56-FU-REMOVE-DOWNGRADE--35140514/task.md)
- **blocked by** [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md)
- **blocked by** [PLUGIN-50](../PLUGIN-50--aaeb964a/task.md)
- **blocked by** [PLUGIN-54](../PLUGIN-54--7d3740cc/task.md)
- **blocked by** [PLUGIN-56](../PLUGIN-56--5b33242b/task.md)
- **blocked by** [ea6f3a3a-5306-46b5-94c4-efe5b195ec7c](../PLUGIN-76-MEDIUM-DirKeyRing.Trust-overwrites-any-pinned--ea6f3a3a/task.md)
- **blocks** [37d8fd74-5338-4c0c-8ab3-936832336e62](../../SIGN/SIGN-recipients-verify-message-signatures-on-receive-wai--37d8fd74/task.md)
- **blocks** [PLUGIN-68](../PLUGIN-68--69d409e5/task.md)
- **relates to** [37d8fd74-5338-4c0c-8ab3-936832336e62](../../SIGN/SIGN-recipients-verify-message-signatures-on-receive-wai--37d8fd74/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md) — CRYPTO-4: Key-distribution endpoint -- server-attested messaging key bundles (done)
- [PLUGIN-50](../PLUGIN-50--aaeb964a/task.md) — PLUGIN-50: DECISIONS.md: record the sender-trust user consent (done)
- [PLUGIN-54](../PLUGIN-54--7d3740cc/task.md) — PLUGIN-54: whoami prints the agent's own messaging-key fingerprint (done)
- [PLUGIN-56](../PLUGIN-56--5b33242b/task.md) — PLUGIN-56: agent-busctl trust list / show &lt;id&gt; / remove &lt;id&gt; (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md) — CRYPTO-4: Key-distribution endpoint -- server-attested messaging key bundles (done)
- [PLUGIN-56](../PLUGIN-56--5b33242b/task.md) — PLUGIN-56: agent-busctl trust list / show &lt;id&gt; / remove &lt;id&gt; (done)
- [PLUGIN-56-FU-REMOVE-DOWNGRADE](../PLUGIN-56-FU-REMOVE-DOWNGRADE--35140514/task.md) — PLUGIN-56-FU-REMOVE-DOWNGRADE: a model-run \`trust remove\` must not turn a key change into… (done)
- [PLUGIN-68](../PLUGIN-68--69d409e5/task.md) — PLUGIN-68: user-only skill /agent-bus:trust &lt;id&gt; (done)
- [SIGN-9-FU-XBUS-PIN](../../SIGN/SIGN-9-FU-XBUS-PIN--9f5b6894/task.md) — SIGN-9-FU-XBUS-PIN: CLI way to pin a sender on another bus (done)
- [ea6f3a3a-5306-46b5-94c4-efe5b195ec7c](../PLUGIN-76-MEDIUM-DirKeyRing.Trust-overwrites-any-pinned--ea6f3a3a/task.md) — PLUGIN-76 \[MEDIUM\]: DirKeyRing.Trust overwrites any pinned key and races on a fixed temp… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
