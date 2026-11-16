# PLUGIN-68: user-only skill /agent-bus:trust &lt;id&gt;

| Field | Value |
| --- | --- |
| Public id | `69d409e5-5158-4097-a855-683ae5057874` |
| Key | PLUGIN-68 |
| Epic | [PLUGIN](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | plugin |
| Section | backlog |
| Tags | — |
| Created | 2026-11-15T23:10:05.984751+00:00 |
| Updated | 2026-11-16T13:25:08.584315+00:00 |
| Completed | 2026-11-16T13:25:08.584294+00:00 |

## Proof command

```sh
go test -race -run "^TestPluginTrustSkill$" ./tests/plugin
```

## Description

PLUGIN-68 (plan label) of the sender-trust round, plan by planner 2026-11-15.

user-only skill /agent-bus:trust <id>. P1, plugin. Files: plugins/agent-bus/skills/trust/SKILL.md, tests/plugin/trustskill_test.go. Frontmatter disable-model-invocation: true, NO allowed-tools (PLUGIN-16 decision: no pre-approvals). Runs `trust show <id>`, shows the fingerprint, asks the user to compare out of band, and only on an explicit yes runs `trust add <id> --fingerprint <hex>` so the user sees the Bash prompt. Invariants: 3, 7. Deps: PLUGIN-62, PLUGIN-16; relates PLUGIN-66. Proof: go test -race -run "^TestPluginTrustSkill$" ./tests/plugin

Proof must be observed RED (FAIL or VACUOUS) before the fix and run through scripts/proof-check.sh.

WHY THIS DOES NOT ENGAGE INVARIANT 9 (read in full). No cipher, hash, MAC, KDF, signature scheme, padding, nonce or construction is added. Verification is the existing verifySignedMessage (client/canonical.go:571), which calls crypto/ed25519.Verify after its length checks; this round only adds CALLERS of that seam. The messaging-key fingerprint is lowercase hex of crypto/sha256 over the raw 32-byte public key -- the same convention BusFingerprint already uses (client/pin.go: BusFingerprintSize = sha256.Size, String() = hex) -- used only for human comparison, never as a key or MAC. Bundle attestation is CRYPTO-4's scope and already specified there as crypto/ed25519.

WHY THIS DOES NOT ENGAGE INVARIANT 11 (read in full). No change to crypto/tls config, client/pin.go, client/pinset.go or client/guard_test.go. The bus certificate stays pinned from the invite fingerprint with no TOFU. The TOFU consented in (b) is an application-layer trust store for PEER MESSAGING keys (client/keyring.go trusted-keys/), fetched over the already-pinned mTLS channel and pinned only after the user approves a fingerprint.

One commit.

CORRECTION 2026-11-16 (orchestrator decision): step 3 changes. The skill never runs `trust add`. It runs only `agent-busctl trust show <id> --json --project-scope ...`, shows the bus-attested fingerprint and any previous or removed fingerprint, asks the user to compare it out of band with the peer's `agent-busctl whoami` messaging-key fingerprint, and then prints the exact `agent-busctl trust add '<id>' --fingerprint '<hex>' --project-scope '...'` command for the user to run themselves with the `!` prefix. Reason: the PLUGIN-27 PreToolUse guard (plugins/agent-bus/hooks/store-guard.sh) denies any model-run `trust add` with exit 2 before permission rules, and a user-invoked skill still runs commands through the model's Bash tool, so the planned Bash prompt would never appear; the guard is not weakened. This follows DECISIONS 2026-11-15 'Sender trust' residual-risk constraint 'approval is a human act'. Tests assert the skill contains no runnable `trust add` tool step, only the printed instruction. Test file: tests/plugin/userskills_test.go (not trustskill_test.go). Proof unchanged.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocked by** [PLUGIN-16](../PLUGIN-16--f8d25cb7/task.md)
- **blocked by** [PLUGIN-62](../PLUGIN-62--feb6590b/task.md)
- **relates to** [37d8fd74-5338-4c0c-8ab3-936832336e62](../../SIGN/SIGN-recipients-verify-message-signatures-on-receive-wai--37d8fd74/task.md)
- **relates to** [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md)
- **relates to** [PLUGIN-66](../PLUGIN-66--69a259e8/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CRYPTO-4](../../CRYPTO/CRYPTO-4--13f3947e/task.md) — CRYPTO-4: Key-distribution endpoint -- server-attested messaging key bundles (done)
- [PLUGIN-16](../PLUGIN-16--f8d25cb7/task.md) — PLUGIN-16: Plan W2-C: Wave 2: user skills join, send, inbox (done)
- [PLUGIN-27](../PLUGIN-27--c25c181c/task.md) — PLUGIN-27: Plan W4-E: Phase 2: PreToolUse guard for the identity store (done)
- [PLUGIN-62](../PLUGIN-62--feb6590b/task.md) — PLUGIN-62: agent-busctl trust add &lt;id&gt; --fingerprint &lt;hex&gt; (user-approved TOFU) (done)
- [PLUGIN-66](../PLUGIN-66--69a259e8/task.md) — PLUGIN-66: protocol skill: report a new sender to the user, never run trust add (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
