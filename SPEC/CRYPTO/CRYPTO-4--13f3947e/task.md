# CRYPTO-4: Key-distribution endpoint -- server-attested messaging key bundles

| Field | Value |
| --- | --- |
| Public id | `13f3947e-6959-4c57-9a42-f3786cc57d6f` |
| Key | CRYPTO-4 |
| Epic | [CRYPTO](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | auth |
| Section | backlog |
| Tags | — |
| Created | 2026-08-02T09:41:20.267201+00:00 |
| Updated | 2026-11-16T09:07:37.697422+00:00 |
| Completed | 2026-11-16T09:07:37.697404+00:00 |

## Proof command

```sh
go test -race -run TestKeyBundle ./internal/httpapi
```

## Status note

unblocked 2026-11-16: user chose option A — bus signing public key travels in the invite blob; implementation in progress (feature-runner)

## Description

RESCOPED 2026-08-02 per user instruction ("keep it simple, standard sign/verify; encryption later"): this is now a bundle of SIGNING material, not X3DH session-establishment material. GOVERNED BY INVARIANT 9 -- the bus attests bundles by signing them with its own Ed25519 signing key (crypto/ed25519, stdlib, audited); no custom attestation construction. Add the authenticated route that lets an enrolled agent fetch another agent's messaging (signing) key bundle: {fully-qualified <bus-id>.<agent-id>, messaging public key, key_epoch, issued_at}, signed by a bus signing key so the caller can verify the bus is vouching for this binding. Route is keyed by the fully-qualified id (invariant 2). Requires auth (invariant 3): an unenrolled caller gets 401; consider whether roster enumeration via this route needs rate-limiting or scoping. PLUS mandatory TOFU pinning: a recipient pins a peer's messaging public key on first use, in a local pin file; if the bus later serves a DIFFERENT key for a peer whose key is already pinned, that is a hard failure (never an auto-accept, never a silent re-pin) -- this is the actual defence against a malicious bus MITM-ing an established relationship, since attestation alone only protects first contact. Re-pinning requires an explicit human-driven trust command with an out-of-band comparison. key_epoch is bumped by the server on AUTH-4 leave/revocation and invalidates outstanding bundles. Any on-disk record type number or wire protocol version this needs MUST be reserved via POST /api/v1/projects/agent-bus/reservations -- never hand-picked. NOT NEEDED under this rescope (drop if present in any earlier draft): signed prekeys, one-time prekeys, prekey replenishment/exhaustion policy -- those were X3DH-specific and there is no X3DH; this bundle carries exactly one long-lived signing public key per agent.

CORRECTION 2026-11-15 (user decision recorded on PLUGIN-50, aaeb964a-8186-442c-abb1-e17f0834bf9f). The original TOFU text above is superseded in one respect: the client NEVER pins automatically. CRYPTO-4 serves and verifies the bus-attested bundle only. Pinning happens only through the user-run `agent-busctl trust add <id> --fingerprint <hex>` (PLUGIN-62). A served key that differs from an already-pinned key is still a hard failure.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocks** [CRYPTO-10](../CRYPTO-10--68ff679d/task.md)
- **blocks** [PLUGIN-60](../../PLUGIN/PLUGIN-60--2b223004/task.md)
- **blocks** [PLUGIN-62](../../PLUGIN/PLUGIN-62--feb6590b/task.md)
- **follow-up** [CRYPTO-4-FU-SIGNKEY-BACKFILL](../CRYPTO-4-FU-SIGNKEY-BACKFILL--1fa43f9f/task.md)
- **follow-up** [CRYPTO-4-FU-MIRROR-REASONS](../CRYPTO-4-FU-MIRROR-REASONS--62c6da19/task.md)
- **follow-up** [CRYPTO-4-FU-CLASSIFY-STATUS](../CRYPTO-4-FU-CLASSIFY-STATUS--7298998b/task.md)
- **follow-up** [CRYPTO-4-FU-ROUTE-AUTH-FIXTURE](../../AUTH/CRYPTO-4-FU-ROUTE-AUTH-FIXTURE--9dcb344b/task.md)
- **follow-up** [CRYPTO-4-FU-TRANSPORT-404-COMMENT](../CRYPTO-4-FU-TRANSPORT-404-COMMENT--b40fad56/task.md)
- **relates to** [PLUGIN-54](../../PLUGIN/PLUGIN-54--7d3740cc/task.md)
- **relates to** [PLUGIN-56](../../PLUGIN/PLUGIN-56--5b33242b/task.md)
- **relates to** [PLUGIN-68](../../PLUGIN/PLUGIN-68--69d409e5/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-4](../../AUTH/AUTH-4--a853261d/task.md) — AUTH-4: POST /v1/leave -- leave / revocation (done)
- [PLUGIN-50](../../PLUGIN/PLUGIN-50--aaeb964a/task.md) — PLUGIN-50: DECISIONS.md: record the sender-trust user consent (done)
- [PLUGIN-62](../../PLUGIN/PLUGIN-62--feb6590b/task.md) — PLUGIN-62: agent-busctl trust add &lt;id&gt; --fingerprint &lt;hex&gt; (user-approved TOFU) (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [37d8fd74-5338-4c0c-8ab3-936832336e62](../../SIGN/SIGN-recipients-verify-message-signatures-on-receive-wai--37d8fd74/task.md) — SIGN: recipients verify message signatures on receive (wait/history/conversation), refusi… (done)
- [CRYPTO-10](../CRYPTO-10--68ff679d/task.md) — CRYPTO-10: \`agent-bus verify\` helper + scripts/bus-*.sh validate-before-accept + AGENT_PR… (done)
- [CRYPTO-12](../CRYPTO-12--eb1827ff/task.md) — CRYPTO-12: PROTOCOL.md wire format + CONTRACTS.md for the crypto surface (todo)
- [CRYPTO-3](../CRYPTO-3--dd1066af/task.md) — CRYPTO-3: Enrolment mints and registers the second (messaging) keypair, bound to the serv… (todo)
- [CRYPTO-4-FU-CLASSIFY-STATUS](../CRYPTO-4-FU-CLASSIFY-STATUS--7298998b/task.md) — CRYPTO-4-FU-CLASSIFY-STATUS: limit classifyKeyBundleError rewrite to 404/409 (todo)
- [CRYPTO-4-FU-MIRROR-REASONS](../CRYPTO-4-FU-MIRROR-REASONS--62c6da19/task.md) — CRYPTO-4-FU-MIRROR-REASONS: assert refusal reasons in TestKeyBundleMirrorMatchesAttest (todo)
- [CRYPTO-4-FU-ROUTE-AUTH-FIXTURE](../../AUTH/CRYPTO-4-FU-ROUTE-AUTH-FIXTURE--9dcb344b/task.md) — CRYPTO-4-FU-ROUTE-AUTH-FIXTURE: TestEveryRouteRequiresAuth fixture does not mount optiona… (todo)
- [CRYPTO-4-FU-SIGNKEY-BACKFILL](../CRYPTO-4-FU-SIGNKEY-BACKFILL--1fa43f9f/task.md) — CRYPTO-4-FU-SIGNKEY-BACKFILL: let already-enrolled agents obtain the bus signing key with… (todo)
- [CRYPTO-4-FU-TRANSPORT-404-COMMENT](../CRYPTO-4-FU-TRANSPORT-404-COMMENT--b40fad56/task.md) — CRYPTO-4-FU-TRANSPORT-404-COMMENT: point perResourceNotFoundRoutes comment at classifyKey… (todo)
- [CRYPTO-5](../CRYPTO-5--9f3f8065/task.md) — CRYPTO-5: X3DH session establishment between two agents (deferred)
- [DISCOVERY-DOC](../../CORE/DISCOVERY-DOC--2d7ce37b/task.md) — DISCOVERY-DOC: self-describing unauthenticated discovery document so an agent with only a… (in_progress)
- [IDEM-13](../../IDEM/IDEM-13--a869264d/task.md) — IDEM-13: Idempotent enrol / leave / peer-enrol (todo)
- [IDEM-6](../../IDEM/IDEM-6--208c4fb5/task.md) — IDEM-6: Idempotent enrol, leave, and peer-enrol (superseded)
- [PLUGIN-50](../../PLUGIN/PLUGIN-50--aaeb964a/task.md) — PLUGIN-50: DECISIONS.md: record the sender-trust user consent (done)
- [PLUGIN-52](../../PLUGIN/PLUGIN-52--c399125b/task.md) — PLUGIN-52: client: quarantine store for bodies from senders with no trusted key (done)
- [PLUGIN-54](../../PLUGIN/PLUGIN-54--7d3740cc/task.md) — PLUGIN-54: whoami prints the agent's own messaging-key fingerprint (done)
- [PLUGIN-56](../../PLUGIN/PLUGIN-56--5b33242b/task.md) — PLUGIN-56: agent-busctl trust list / show &lt;id&gt; / remove &lt;id&gt; (done)
- [PLUGIN-56-FU-CONTRACTS-INDEX](../../PLUGIN/PLUGIN-56-FU-CONTRACTS-INDEX--a716697f/task.md) — PLUGIN-56-FU-CONTRACTS-INDEX: CONTRACTS.md:366 still says there is no trust subcommand an… (todo)
- [PLUGIN-58](../../PLUGIN/PLUGIN-58--1e2c05be/task.md) — PLUGIN-58: inbox releases quarantined messages once their sender is trusted (done)
- [PLUGIN-60](../../PLUGIN/PLUGIN-60--2b223004/task.md) — PLUGIN-60: Read: new-sender fingerprint and key-changed detection from the CRYPTO-4 bundle (done)
- [PLUGIN-62](../../PLUGIN/PLUGIN-62--feb6590b/task.md) — PLUGIN-62: agent-busctl trust add &lt;id&gt; --fingerprint &lt;hex&gt; (user-approved TOFU) (done)
- [PLUGIN-64](../../PLUGIN/PLUGIN-64--f663f3fa/task.md) — PLUGIN-64: inbox --json and --hook-context label each message verified / new_sender / key… (done)
- [PLUGIN-66](../../PLUGIN/PLUGIN-66--69a259e8/task.md) — PLUGIN-66: protocol skill: report a new sender to the user, never run trust add (done)
- [PLUGIN-68](../../PLUGIN/PLUGIN-68--69d409e5/task.md) — PLUGIN-68: user-only skill /agent-bus:trust &lt;id&gt; (done)
- [PLUGIN-70](../../PLUGIN/PLUGIN-70--ac4900b9/task.md) — PLUGIN-70: sender allowlist keyed to trusted keys, not bus-asserted ids (done)
- [RATCHET-2](../../RATCHET/RATCHET-2--ade31a62/task.md) — RATCHET-2: Threat model -- what Ed25519 signing defends against, and explicitly what it d… (todo)
- [RATCHET-7](../../RATCHET/RATCHET-7--aaa7cddc/task.md) — RATCHET-7: Choose and supply-chain-review the Ed25519 implementation (stdlib crypto/ed255… (done)
- [RELAY-13-FU-DOCS](../../RELAY/RELAY-13-FU-DOCS--7f3a4b80/task.md) — RELAY-13-FU-DOCS: three docs/comments assert the opposite of shipped RELAY-13 behaviour -… (done)
- [RELAY-13-FU-MSGKEYPOP](../../RELAY/RELAY-13-FU-MSGKEYPOP--59db5455/task.md) — RELAY-13-FU-MSGKEYPOP: no proof-of-possession of the messaging private key at enrolment,… (todo)
- [SIGN-6](../../SIGN/SIGN-6--c9e4aea1/task.md) — SIGN-6: A signature is MANDATORY on the wire -- ingest policy and fail-closed handling of… (done)
- [SIGN-7](../../SIGN/SIGN-7--aeb90793/task.md) — SIGN-7: Cross-bus relay preserves the signed envelope byte-exact -- an intermediate bus c… (done)
- [SIGN-8](../../SIGN/SIGN-8--71ef73d5/task.md) — SIGN-8: Agent-side messaging key material -- \`agent-bus keygen\`, key file location/permis… (blocked)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
