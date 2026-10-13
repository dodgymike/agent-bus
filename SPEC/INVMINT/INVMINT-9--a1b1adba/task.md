# INVMINT-9: operator ONLINE session plane, client side — exported operator handshake in package client (load-only identity, pinned TLS, persisted 0600 session)

| Field | Value |
| --- | --- |
| Public id | `a1b1adba-a577-468d-b595-2fd2045329ed` |
| Key | INVMINT-9 |
| Epic | [INVMINT](../epic.md) |
| Status | done |
| Priority | P1 |
| Component | client |
| Section | backlog |
| Tags | — |
| Created | 2026-10-04T11:57:19.389729+00:00 |
| Updated | 2026-10-04T12:55:40.058720+00:00 |
| Completed | 2026-10-04T12:55:40.058703+00:00 |

## Proof command

```sh
go test -race -count=1 -run 'TestOperatorClient|TestOperatorSigningContextMatchesServer' ./client ./cmd/agent-bus
```

## Description

CRITICAL PATH, step 1b. Runs IN PARALLEL with INVMINT-8 (disjoint files; the wire contract below is the interface). Authority: DECISIONS.md 2026-10-04 INVMINT-1 ruling.

The client code that runs the operator handshake against a RUNNING bus using the identity directory `agent-bus operator keygen` produced. It must be EXPORTED (invariant 7's third audience: the TUI embeds it — cmd/agent-bus-tui may import only client/..., TestTUIUsesClientPackageOnly) and therefore cannot live under internal/.

## Placement decision (recorded here; reviewer confirms)
In package `client` itself, as new files client/operator*.go — NOT a subpackage. Reason: it needs the unexported TLS/pin helpers (pinnedTLSConfig, ClientCertificate.certificate()); a subpackage would force exporting a *tls.Certificate accessor and widen the client's API. client/pin.go stays the ONLY TLS configuration (client/guard_test.go, invariant 11) — no new tls.Config literal.

## Deliverable
- client.OperatorConfig {BusURL, BusPins (one or more hex fingerprints — rotation serves two certificates), OperatorID, IdentityDir, Timeout} and client.NewOperator(cfg) (*Operator, error). No TOFU: an empty pin set is a construction error.
- LOAD-ONLY identity: reads <identity-dir>/client-tls/ (client.ClientTLSDirName) and <identity-dir>/operator-auth-key.pem (PKCS#8 Ed25519, the file `operator keygen` writes, cmd/agent-bus/operator.go:110). It NEVER creates material: client.LoadOrCreateClientCertificate must not be called on this path (a freshly created certificate would be unknown to the bus and would leave files behind). Missing/unparseable material -> a typed error naming the file and the remedy (`agent-bus operator keygen` + `operator add`).
- Handshake: begin -> sign (auth.OperatorSessionSigningContext + token, pinned as a CLIENT constant, never learned from the wire) -> complete. (*Operator).WhoAmI(ctx).
- Session reuse: the active token is persisted in <identity-dir>/operator-session.json, mode 0600, written atomically (temp + rename), reused until refresh_after, re-handshake on a 401. Reason: the server caps ACTIVE sessions at 8 per operator with no eviction; a one-shot CLI that handshakes every run locks the operator out after 8 runs in an hour (AUTH-7's incident shape). Mirror client/sessionstore.go's existing discipline.
- The token and the private key never appear in an error, a String()/GoString(), or a log line.

WIRE CONTRACT (pinned here so INVMINT-8 and INVMINT-9 can be built IN PARALLEL; change it only by updating BOTH tasks):
- POST /v1/operator/session/begin    body {"operator_id":"op:<bus>.<name>-<suffix>"}  -> 200 {"operator_id","token","challenge_expires_at"}. Authenticated by the TLS CLIENT CERTIFICATE (auth.OperatorService.BeginSession(operatorID, certFP)); no bearer is read.
- POST /v1/operator/session/complete body {"token","signature"}  (signature = Ed25519 over auth.OperatorSessionSigningContext + token, same encoding as /v1/session/complete's signature field) -> 200 {"operator_id","expires_at","lifetime_seconds","refresh_after_seconds"}. Authenticated by the signature AND the same client certificate (CompleteSession(token, sig, certFP)).
- GET  /v1/operator/whoami  Authorization: Bearer <operator token> -> 200 {"operator_id","expires_at"}. The minimal operator-authenticated route; it gives the arm a consumer and gives the CLI/TUI a connection check.
- Refusals on all three: one fixed body per status, no oracle distinguishing unknown operator / revoked / wrong certificate / expired / pending (auth.errOperatorBeginRefused's collapse carried to the wire). 401 for a credential that does not authenticate, 403 for a certificate cross-check failure, matching the agent plane's status split.
- Bodies decoded with DisallowUnknownFields. Exact-path matching, no subtree pattern ("/v1/operator/" must NOT be registered as a prefix).

## Acceptance
- TestOperatorClientHandshake: against an httptest TLS stub bus that verifies the presented client certificate and the Ed25519 signature over the pinned context + token.
- TestOperatorClientRefusesUnpinnedBus: wrong fingerprint -> pin error, no request body sent.
- TestOperatorClientLoadOnlyIdentity: empty/missing identity dir -> error and the directory is unchanged afterwards (nothing created).
- TestOperatorClientSessionFileMode: persisted session file is 0600; a 401 triggers exactly one re-handshake.
- TestOperatorSigningContextMatchesServer (cmd/agent-bus, which may import both): client's constant == auth.OperatorSessionSigningContext, and a keygen-produced identity dir loads through the client loader.
- go vet clean; TUI-9 deps guard still green (no third-party import in client/).

## Constraints
- Read INVARIANTS.md 3, 7, 9, 11 IN FULL. Invariant 9: Ed25519 via crypto/ed25519 only; no construction of our own.
- Never prompt (client/ is covered by TestBusctlNeverPrompts' import rules).

## File boundary
client/operator.go, client/operatorsession.go, client/operator_test.go (all new), cmd/agent-bus/operatorsigningctx_test.go (new). Must NOT edit internal/httpapi or cmd/agent-bus/main.go/operator.go (INVMINT-8 owns them). If an existing client file must change, stop and report rather than widen the boundary.

## Proof status
Tests named in proof_cmd DO NOT EXIST YET; VACUOUS until written = the RED observation.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


- **blocks** [INVMINT-10](../INVMINT-10--741d43af/task.md)

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-7](../../AUTH/AUTH-7--4ba67a7b/task.md) — AUTH-7: Operator/admin can clear one agent's active sessions without restarting the bus (done)
- [INVMINT-1](../INVMINT-1--1bed65a8/task.md) — INVMINT-1: decide the invite-minting AUTHORITY MODEL and reconcile it with E4, FEDERATION… (done)
- [INVMINT-8](../INVMINT-8--6cf2f907/task.md) — INVMINT-8: operator ONLINE session plane, server side — /v1/operator/session/{begin,compl… (done)
- [TUI-9](../../TUI/TUI-9--c2986710/task.md) — TUI-9: GUARD — go list -deps test pinning agent-bus, agent-busctl and client link ZERO th… (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [INVMINT-10](../INVMINT-10--741d43af/task.md) — INVMINT-10: \`agent-bus operator whoami\` — the CLI for the online operator plane; \`operato… (done)
- [INVMINT-3](../INVMINT-3--8555e659/task.md) — INVMINT-3: the invite-mint HTTP route on the running bus (NOT /v1/mint, which is message-… (done)
- [INVMINT-8](../INVMINT-8--6cf2f907/task.md) — INVMINT-8: operator ONLINE session plane, server side — /v1/operator/session/{begin,compl… (done)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
