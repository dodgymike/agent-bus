# INVMINT-8: operator ONLINE session plane, server side — /v1/operator/session/{begin,complete}, /v1/operator/whoami, the authmw operator arm, and main.go wiring of auth.OperatorService

| Field | Value |
| --- | --- |
| Public id | `6cf2f907-0a29-4085-b1f3-28d47d87b966` |
| Key | INVMINT-8 |
| Epic | [INVMINT](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | auth |
| Section | backlog |
| Tags | — |
| Created | 2026-10-04T11:57:19.079850+00:00 |
| Updated | 2026-10-04T12:55:39.638424+00:00 |
| Completed | 2026-10-04T12:55:39.638408+00:00 |

## Proof command

```sh
go test -race -count=1 -run 'TestOperatorSessionRoutes|TestOperatorAuthPlanesDisjoint|TestOperatorServiceWiredIntoServer' ./internal/httpapi ./cmd/agent-bus
```

## Description

CRITICAL PATH, step 1 of the INVMINT spine. Authority: DECISIONS.md 2026-10-04 "INVMINT-1: operator actions are authorised by the operator principal; scope is all operator actions" (operator ruling). This task builds the GENERIC operator plane; INVMINT-3/-5, AUTH-7 and CONV-AUTHZ-ADMIN are its consumers.

## What exists (verified 2026-10-04 at 701fecf)
- internal/auth: OperatorRegistry (durable, replayed at startup — cmd/agent-bus/main.go:840, applier map :924, Attach :1244), OperatorService with BeginSession(operatorID, certFP) (operatorsession.go:358), CompleteSession(token, sig, certFP) (:490), Authenticate(token, certFP) (:633), RevokeSessions (:721). Begin REQUIRES the client certificate (operatorsession.go header table).
- auth.NewOperatorService has NO non-test caller; nothing on the wire consumes an OperatorPrincipal (cmd/agent-bus/operator.go:40-45 says so).
- internal/httpapi/authmw.go: default-deny; unauthenticatedRoutes has exactly 6 entries (:76-83); the peer arm (:373) is the precedent for a credential authMiddleware does not read, with membership DERIVED by mountPeerRoute (peermount.go:467), not declared.

## Deliverable
1. internal/httpapi: an operator mount helper (mirror of mountPeerRoute) that is the ONLY writer of an s.operatorRoutes set; it refuses a pattern on unauthenticatedRoutes or in s.peerRoutes. Two route classes: HANDSHAKE (begin, complete — certificate-authenticated, no bearer read) and ACTION (whoami and every later operator route — bearer + certificate).
2. authMiddleware gains an operator arm BEFORE the agent bearer path: for an operator path it NEVER calls s.auth.Authenticate (agent); ACTION routes call OperatorService.Authenticate(token, certFP of THIS connection); the agent principal is never attached; an OperatorPrincipal is attached under its own context key with OperatorPrincipalFromContext. Agent routes NEVER consult OperatorService. No conversion between auth.Principal and auth.OperatorPrincipal.
3. Options.Operators (*auth.OperatorService). nil => operator routes are NOT mounted (fail closed, they fall to the agent arm and 401) and one Warn at startup if operators exist in the registry but no service is wired.
4. cmd/agent-bus/main.go: auth.NewOperatorService(operatorRegistry, ...) (which calls AttachSessions, so registry.Revoke drops live sessions synchronously) and pass it to httpapi.Options. Fix the now-false comment in cmd/agent-bus/operator.go:40-45 ("no non-test caller") in the same change.
5. CONTRACTS-HTTP.md: the three routes, their authentication, shapes, status codes. NOT added to the discovery document (an admin capability does not go on the agent surface; discovery is agent-facing) — a test asserts /v1/operator does not appear in it.

WIRE CONTRACT (pinned here so INVMINT-8 and INVMINT-9 can be built IN PARALLEL; change it only by updating BOTH tasks):
- POST /v1/operator/session/begin    body {"operator_id":"op:<bus>.<name>-<suffix>"}  -> 200 {"operator_id","token","challenge_expires_at"}. Authenticated by the TLS CLIENT CERTIFICATE (auth.OperatorService.BeginSession(operatorID, certFP)); no bearer is read.
- POST /v1/operator/session/complete body {"token","signature"}  (signature = Ed25519 over auth.OperatorSessionSigningContext + token, same encoding as /v1/session/complete's signature field) -> 200 {"operator_id","expires_at","lifetime_seconds","refresh_after_seconds"}. Authenticated by the signature AND the same client certificate (CompleteSession(token, sig, certFP)).
- GET  /v1/operator/whoami  Authorization: Bearer <operator token> -> 200 {"operator_id","expires_at"}. The minimal operator-authenticated route; it gives the arm a consumer and gives the CLI/TUI a connection check.
- Refusals on all three: one fixed body per status, no oracle distinguishing unknown operator / revoked / wrong certificate / expired / pending (auth.errOperatorBeginRefused's collapse carried to the wire). 401 for a credential that does not authenticate, 403 for a certificate cross-check failure, matching the agent plane's status split.
- Bodies decoded with DisallowUnknownFields. Exact-path matching, no subtree pattern ("/v1/operator/" must NOT be registered as a prefix).

## Acceptance (each a named assertion in the proof tests)
- TestOperatorAuthPlanesDisjoint: (a) a valid AGENT token on /v1/operator/whoami -> 401; (b) a valid OPERATOR token on an agent route (e.g. /v1/agents) -> 401; (c) operator token over a connection presenting a DIFFERENT certificate (another operator's, or an agent's) -> refused; (d) no client certificate -> refused on begin, complete and whoami; (e) the operator route set, the peer route set and unauthenticatedRoutes are pairwise disjoint and UnauthenticatedRoutes() is unchanged (6 entries, byte-identical).
- TestOperatorSessionRoutes: full begin -> sign -> complete -> whoami over real TLS (httptest TLS server with client certs); revoking the operator in the registry refuses the very next whoami with no restart; refusal bodies identical across unknown/revoked/wrong-cert; token never appears in any log line (capture the logger).
- TestOperatorServiceWiredIntoServer (cmd/agent-bus): the server built by main's wiring mounts the operator routes and answers begin for a registered operator.

## Constraints / review conditions
- Read INVARIANTS.md 1, 2, 3, 7, 10, 11 IN FULL; name them in kind=report.
- Invariant 11 cross-check UNNARROWED: the certificate fingerprint comes from the TLS connection state (the same helper enforceCertBinding uses), never from a header or body.
- The peer-arm comment (authmw.go:342-354) says the peer narrowing reverses when a BUS-SCOPED bearer credential exists. An operator token names an OPERATOR, not a peer bus, so this does NOT trigger that reversal — state it in the new arm's comment so a reviewer does not have to re-derive it.
- Invariant 10: a buggy client must never be disconnected by anything here; refusals only.
- Never log, echo or wrap the token. Log the operator id on success (operator actions are attributable).
- Capacity: begin/complete inherit DefaultMaxPendingOperatorSessionsPerOperator / DefaultMaxActiveOperatorSessionsPerOperator (8 each). INVMINT-9's client reuses a persisted session so that one-shot CLI invocations do not exhaust the active cap (AUTH-7's lockout shape).
- Latent, not a blocker: AUTH-10-FU-CHECKPOINT — main.go configures no WAL checkpoints today (verified: no Checkpoints wiring in main.go), so operator records are not dropped. Anyone enabling checkpointing must close that task first.
- GUARD content: the disjointness test is a guard (its removal disables an invariant-3 check) -> security gate is MANDATORY.

## File boundary (owned by this task)
internal/httpapi/operatormount.go (new), internal/httpapi/operatorsession.go (new: handlers + OperatorPrincipalFromContext), internal/httpapi/authmw.go, internal/httpapi/server.go (Options.Operators, mount call), internal/httpapi/operator*_test.go (new), cmd/agent-bus/main.go, cmd/agent-bus/operator.go (comment only), cmd/agent-bus/operatorwiring_test.go or a new cmd/agent-bus/operatorserver_test.go, CONTRACTS-HTTP.md. Must NOT touch client/ (INVMINT-9 owns it, in parallel).

## Proof status
The tests named in proof_cmd DO NOT EXIST YET; proof-check.sh reports VACUOUS until written, and that VACUOUS is the RED observation — record it before starting. If tests land under other names, have spec-keeper update proof_cmd; never complete behind a proof naming a test nobody wrote.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocks** [INVMINT-10](../INVMINT-10--741d43af/task.md)
- **blocks** [INVMINT-3](../INVMINT-3--8555e659/task.md)
- **follow-up** [INVMINT-12](../INVMINT-12--2c8bea3f/task.md)
- **follow-up** [INVMINT-13](../INVMINT-13--1101f093/task.md)
- **relates to** [AUTH-10](../../AUTH/AUTH-10--37993b49/task.md)
- **relates to** [AUTH-10-FU-CHECKPOINT](../../AUTH/AUTH-10-FU-CHECKPOINT--4a7289bb/task.md)
- **relates to** [AUTH-7](../../AUTH/AUTH-7--4ba67a7b/task.md)
- **relates to** [CONV-AUTHZ-ADMIN](../../CONV/CONV-AUTHZ-ADMIN--70dd573a/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-10-FU-CHECKPOINT](../../AUTH/AUTH-10-FU-CHECKPOINT--4a7289bb/task.md) — AUTH-10-FU-CHECKPOINT: OperatorRegistry is not a wal.CheckpointParticipant — operator rec… (todo)
- [AUTH-7](../../AUTH/AUTH-7--4ba67a7b/task.md) — AUTH-7: Operator/admin can clear one agent's active sessions without restarting the bus (todo)
- [CONV-AUTHZ-ADMIN](../../CONV/CONV-AUTHZ-ADMIN--70dd573a/task.md) — CONV-AUTHZ-ADMIN: the ADMIN arm of membership change -- BLOCKED, there is no admin princi… (blocked)
- [INVMINT-1](../INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)
- [INVMINT-3](../INVMINT-3--8555e659/task.md) — INVMINT-3: the invite-mint HTTP route on the running bus (NOT /v1/mint, which is message-… (done)
- [INVMINT-9](../INVMINT-9--a1b1adba/task.md) — INVMINT-9: operator ONLINE session plane, client side — exported operator handshake in pa… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [INVMINT-10](../INVMINT-10--741d43af/task.md) — INVMINT-10: \`agent-bus operator whoami\` — the CLI for the online operator plane; \`operato… (done)
- [INVMINT-12](../INVMINT-12--2c8bea3f/task.md) — INVMINT-12: operator session begin/complete are not covered by the per-source auth rate l… (done)
- [INVMINT-13](../INVMINT-13--1101f093/task.md) — INVMINT-13: auth.CompleteSession checks revocation before the certificate binding (401 vs… (done)
- [INVMINT-3](../INVMINT-3--8555e659/task.md) — INVMINT-3: the invite-mint HTTP route on the running bus (NOT /v1/mint, which is message-… (done)
- [INVMINT-5](../INVMINT-5--18f15aa9/task.md) — INVMINT-5: invite REVOCATION and LISTING over the same online operator surface (done)
- [INVMINT-9](../INVMINT-9--a1b1adba/task.md) — INVMINT-9: operator ONLINE session plane, client side — exported operator handshake in pa… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
