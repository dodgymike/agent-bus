# AUTH-6: Auth FAIL-OPEN risk -- wrap the mux with auth + an explicit unauthenticated allow-list

| Field | Value |
| --- | --- |
| Public id | `1640e0b4-f30a-4809-af13-da0ff241c5bd` |
| Key | AUTH-6 |
| Epic | [AUTH](../epic.md) |
| Status | superseded |
| Priority | P1 |
| Component | auth |
| Section | backlog |
| Tags | — |
| Created | 2026-08-02T09:43:21.829404+00:00 |
| Updated | 2026-08-02T21:14:03.115926+00:00 |
| Completed | — |

## Proof command

```sh
go test -race -run TestEveryRouteRequiresAuth ./internal/httpapi
```

## Status note

SUPERSEDED 2026-08-02: already implemented by AUTH-2 (4b45a6d8-708a-4381-82f1-aeb38bca6a83) -- authMiddleware wraps the whole mux default-deny (internal/httpapi/server.go:186), explicit five-path allow-list at internal/httpapi/authmw.go:57-63, deliverable test TestEveryRouteRequiresAuth at internal/httpapi/authmw_test.go:549 (plus TestEveryRouteRequiresAuthOnASyntheticRoute at internal/httpapi/authmw_internal_test.go:358). CONTRACTS-HTTP.md:39-44 records the fold-in. Not superseded by either new epic.

## Description

Origin: reviewer + security pass over CORE-1..CORE-4 (2026-08-02). Zero P0s; the three P1s are being fixed in-wave. SECURITY FINDING P1-3 and the most important of the follow-ups. Routes are registered INDIVIDUALLY on the mux, which means authentication will be applied per-route once the AUTH epic lands. That is a fail-OPEN design: when an implementer later adds `mux.HandleFunc("/v1/send", ...)` and forgets to wrap it in the auth middleware, the result is a fully unauthenticated route on a message bus, and NO TEST FAILS. The mistake is silent, it is the easy mistake to make, and nothing in the current structure catches it.

Fix -- invert the default so forgetting means 401, not open: wrap the WHOLE mux in the auth middleware and carry an EXPLICIT allow-list of unauthenticated paths (`/healthz`, `/v1/info`, `/v1/enrol`). Any path not on that list requires a credential; a newly-added route is therefore authenticated by default and an implementer must make a deliberate, visible, reviewable edit to the allow-list to open one up.

PIN IT WITH A TEST, or the property decays: enumerate the registered routes (keep a single registry/slice the mux is built from so the test can iterate it) and assert that each route is EITHER on the allow-list OR returns 401 when called without a credential. That test is the actual deliverable -- it fails the moment someone adds an unprotected route, which is precisely the event nothing currently detects.

Also assert the allow-list itself is minimal and intentional (a test that the allow-list contains exactly the expected three paths, so ADDING to it is also a visible diff). Coordinate with AUTH-2 (token verification middleware) -- this is the shape AUTH-2 should be built into rather than a later retrofit -- and with CORE-8 (JSON 404 catch-all): decide deliberately whether an unauthenticated request to an UNKNOWN path returns 401 or 404, since a catch-all registered outside the wrapper would itself be an unauthenticated route.

## Relations (authoritative)

> Authoritative, from the Spec Server's relations resource. `blocks` is inert
> metadata — it never changes a task's status, so the status shown is always the
> task's own field.


_None recorded._

## Referenced in description (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [AUTH-2](../AUTH-2--4b45a6d8/task.md) — AUTH-2: Token verification middleware (done)
- [CORE-1](../../CORE/CORE-1--eea035e4/task.md) — CORE-1: Repo skeleton: go.mod, internal/ package layout, .gitignore (done)
- [CORE-4](../../CORE/CORE-4--d9ffbf08/task.md) — CORE-4: Structured logging + request middleware (done)
- [CORE-8](../../CORE/CORE-8--1e9dae04/task.md) — CORE-8: Unmatched paths return ServeMux's text/plain 404, breaking the JSON error contract (done)

## Referenced by other tasks (derived, not authoritative)

> Derived by matching task keys, title prefixes and public-id fragments in free text.
> The export has NO dependency field, so this is best-effort and NOT authoritative;
> a real `depends_on` field is tracked by CONTEXT-SPEC-DEPS.


- [CORE-8](../../CORE/CORE-8--1e9dae04/task.md) — CORE-8: Unmatched paths return ServeMux's text/plain 404, breaking the JSON error contract (done)
- [IDEM-10](../../IDEM/IDEM-10--b28e5153/task.md) — IDEM-10: Idempotency key -- format, client-supplied untrusted validation, scoped per-agent (done)
- [LIVE-6-FU-REVOKE-TOMBSTONE](../../LIVE/LIVE-6-FU-REVOKE-TOMBSTONE--578091f8/task.md) — LIVE-6-FU-REVOKE-TOMBSTONE: operator revocation must tombstone liveness (call Liveness().… (done)
- [c9e89d5a-6f6f-475e-8c8e-24f663a060bc](../../PROCESS/Explicit-manifest-of-security-bearing-test-files-as-a-th--c9e89d5a/task.md) — Explicit manifest of security-bearing test files, as a third guard check alongside the tw… (cancelled)

---

_Generated by `scripts/gen-spec-mirror.sh` from the Spec Server. Never hand-edit; the server is the source of truth._
