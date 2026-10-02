# LIVE-1 — liveness contract and status state machine — RULED

Task: `354e378c-4bd1-426f-8793-099a6ea88b89` (LIVE-1). Prepared 2026-10-02 by `deep-diver` as a
draft for the operator to rule on. **RULED 2026-10-02** by the operator via `AskUserQuestion`,
verbatim choices recorded in §7 below. The backlog change in §5 has been APPLIED by spec-keeper
(task relations, descriptions, statuses on the Spec Server) and the `DECISIONS.md` section text
lands in the same commit as this file. Format follows `docs/art/ART-1-DECISION.md`: one
machine-readable ruling line per decision, then the reasoning.

**Erratum (added on re-review, 2026-10-02):** every citation below of the invariant-11 certificate
cross-check call site is corrected to `internal/httpapi/authmw.go:431` (the `enforceCertBinding`
call itself) — `:432` is its `return` statement, one line later. This correction applies wherever
`authmw.go:432` appears below (§0, §2 table, §3 D0); the sections themselves are left as drafted
per the note above, so the fix is recorded here rather than by silently rewriting §§0-6.

This file was renamed from `LIVE-1-DECISION-DRAFT.md` on ruling. Nothing in §§0-6 below was
rewritten — the evidence, decisions and reasoning the operator ruled ON are left exactly as
drafted. Only §7 (the operator's answers) and this header were touched, so the recommendation
each question's "(a)" option carries is distinguishable from the fact that it was AS WRITTEN,
rather than a re-justification applied after the fact.

## 0. Summary

The epic defines liveness as "an authenticated heartbeat response was observed strictly less than N
seconds ago" and plans a new bus-initiated heartbeat (LIVE-3) before anything else can ship. The
evidence below says that heartbeat would detect almost nothing the bus cannot already see, and it
costs the longest part of the critical path:

- The bus has **no server-to-agent channel**. Agents are HTTP clients. A bus-initiated challenge can
  only reach an agent inside the response to a request the agent already has open — in practice its
  `/v1/wait` long-poll. An agent that is not polling cannot receive a heartbeat, and an agent that is
  polling is already observed.
- **Every authenticated request is already an authenticated observation.** It passes the session
  token check (`internal/httpapi/authmw.go:401`) and the invariant-11 certificate cross-check
  (`authmw.go:432`) before the principal is attached (`authmw.go:441`). The session itself was
  obtained by signing a server-chosen token with the agent's Ed25519 key (invariant 3), which is a
  challenge/response, and it is re-run at 75% of a one-hour lifetime
  (`internal/auth/session.go:24`, `:64`).
- Agents drive the bus through one-shot CLI calls. A heartbeat that must be answered needs a resident
  responder process on every agent. A Claude Code agent that runs `agent-busctl send` and later
  `agent-busctl watch` has no such process.

**Recommended scope: two phases.**

- **Phase 1 (single bus, in-memory, no new durable state).** An agent is `alive` iff an
  authenticated request from it is in progress, or one started or finished strictly less than N
  seconds ago. Observations are recorded in memory at the auth middleware, timed on the monotonic
  clock, and never persisted. A restart makes every agent `unknown` until it authenticates again.
  The read surface is a snapshot route plus a separate long-poll that returns latest state per
  agent (no event log, no durable cursor), the `client/` accessors, and `agent-busctl liveness
  [--watch] [--json]`. That is exactly what TUI-21 needs.
- **Phase 2 (deferred).** Federation (owner-reported liveness carried on the existing peer roster
  sync, partition reported as `unknown`, never `stale`), version negotiation, and, only if the
  operator still wants it, an opt-in signed key-possession heartbeat.

Phase 1 critical path: **LIVE-1 → LIVE-2 → LIVE-6 → LIVE-15 (single-bus)**, 4 deep, with LIVE-7 in
parallel to LIVE-2 and TUI-21 unblocked after LIVE-6. The current graph is 7 deep to LIVE-15 plus an
open external dependency (DEPLOY-3), and 6 deep to TUI-21 (§5).

## 1. Rulings (machine-readable, one per line) — PROPOSED

```
RULING_DEFINITION:   alive iff (an authenticated request from the agent is IN PROGRESS) or (now - last_observed) < N, strict; observed = passed bearer auth AND the cert cross-check, or completed session-complete; NO new heartbeat in Phase 1
RULING_STATES:       unknown | alive | stale (three states); "removed" is a terminal EVENT, not a state; no suspect; recovered is an event (stale->alive), not a state; "dead" is not used
RULING_THRESHOLD:    N default 90s, min 10s, max 3600s (= auth.SessionLifetime), one bus-wide server flag; out of range refuses to start; clients may apply a stricter threshold to the age they are given
RULING_CLOCK:        monotonic only (time.Time from time.Now, compared with Sub); no wall-clock timestamp is exposed; age is reported in whole seconds, floored
RULING_RESTART:      observations are IN MEMORY ONLY; after restart every agent is unknown until it authenticates; nothing persisted, no WAL record kind, no on-disk change
RULING_WATCH:        separate long-poll route with its own waiter registry (never /v1/wait); level-triggered latest-state per agent; cursor = opaque (boot_id, version); boot_id mismatch => full snapshot with reset=true
RULING_GUARANTEE:    latest-state, at-least-once per change of latest state; intermediate transitions inside one poll gap may be coalesced; no durable event log, no cursor retention, no compaction
RULING_CAPS:         one parked liveness poll per agent (second => 409, refuse-and-respond, no disconnect), max poll timeout = hub.MaxPollTimeout; waker coalesces (cap-1 channel, as hub.waiter)
RULING_FLAP:         N is the only hysteresis; no extra debounce; the watch coalesces
RULING_VISIBILITY:   any enrolled agent on the bus sees state + age of every agent on THIS bus's roster (same audience as GET /v1/agents); no reason field; no per-id lookup route; foreign ids are absent, not refused
RULING_REMOVAL:      self-leave (AUTH-4) or future revocation deletes the entry and emits one terminal "removed" event; it never reads as stale; left vs revoked is not disclosed
RULING_FEDERATION:   Phase 2; the home bus (bus-id prefix) is the only truth owner; a bus never infers a foreign agent's liveness from local traffic; partition => foreign agents unknown, never stale
RULING_CLI:          agent-busctl liveness [--watch] [--json]; NOT "status" (owned by ADMIN-2 for bus info/health)
```

## 2. What exists today (evidence)

| Fact | Value | Where |
| --- | --- | --- |
| Authenticated request path | token → `Authenticate` → cert cross-check → principal attached | `internal/httpapi/authmw.go:298`, `:401`, `:432`, `:441` |
| `Authenticate` records nothing | no last-used time, no per-agent activity | `internal/auth/session.go:482-501` |
| Per-agent activity tracking | **none** in `internal/`, `client/`, `cmd/`; the only "last activity" is per conversation | `internal/store/conversationstore.go:106-119` |
| Session lifetime / refresh | 1h, refresh at 75% (45 min) with a new Ed25519 signature over a server-chosen token | `internal/auth/session.go:24`, `:64`; INVARIANTS.md inv. 3 |
| Sessions vs restart | do not survive a restart | INVARIANTS.md inv. 3 |
| Session per agent cap | 32 active | `internal/auth/service.go:61` |
| Client persists its session | one session file per agent; one-shot CLI calls reuse it | `client/sessionstore.go:56-111` |
| Unauthenticated allow-list | `/healthz`, `/v1/info`, discovery, enroll, session begin, session complete | `internal/httpapi/authmw.go:76-83` |
| Rate limiting | only the three credential routes, per source | `internal/httpapi/ratelimit.go:57` |
| Long-poll timeout | default 30s, max 5 min (server and client agree) | `internal/hub/hub.go:82`, `:88`; `client/messages.go:82-86` |
| Parked polls per agent | exactly 1; a second is refused 409, not disconnected | `internal/hub/hub.go:108`; `internal/hub/wait.go:277-280` |
| Waiter design | no goroutine per waiter; cap-1 channel coalesces wakes; deferred deregistration | `internal/hub/wait.go:42-78`, `:104-120`, `:288-300` |
| HTTP server bounds | ReadTimeout/WriteTimeout deliberately unset for long-poll; ReadHeaderTimeout 15s, IdleTimeout 120s | `cmd/agent-bus/main.go:154`, `:183`, `:2258-2290` |
| Client watch loop | re-polls immediately after a timed-out poll; backoff only on errors / instant empty answers | `client/watch.go:153`, `:296-321` |
| Roster read | any authenticated agent gets the full local roster (id, name, enrolled_at) | `internal/httpapi/messages.go:373-391`; `internal/hub/roster.go:268` |
| Roster is local only | `hub.Agents()` lists this bus's roster; foreign agents route via `RemoteRouter` | `internal/hub/roster.go:77-153`, `:268` |
| Self-leave | durable tombstone, drops sessions; self only | `internal/httpapi/leave.go`; `internal/auth/service.go:1008` |
| Peer roster sync | mounted, idempotent, per-peer version | `internal/httpapi/peermount.go:356`; `internal/relay/rosterhttp.go:22-60` |
| Relay peer health | `/v1/readyz` reports whether the peer surface is mounted, not per-peer reachability; no per-peer reachability state found in `internal/relay` | `internal/httpapi/server.go:960-987` |
| TUI placeholder | monitor renders "unavailable: no liveness/status subscription in client/ (LIVE-6)" | `cmd/agent-bus-tui/monitor.go:80`; TUI-21 (`e443884a`) |
| `status` subcommand name | claimed by ADMIN-2 (bus info/health) | ADMIN-2 (`786e0de1`) description |
| LIVE-7 `blocked` | only on its LIVE-1 and LIVE-3 edges; claimed 2026-09-08, stored proof VACUOUS (no test exists) | LIVE-7 notes, `live7-plan`, `live7-reconcile` |

Search bounds: I grepped `internal/`, `client/`, `cmd/` for `lastActivity|lastSeen|LastUsed` and
`internal/relay` for reachability/peer-state names. I did not read the relay forwarder's retry code
line by line, so a per-peer health signal under a different name is possible but was not found.

## 3. Decisions

Each entry: options, recommendation, reasoning against the invariants, and whether it needs the
operator ("OPERATOR") or is a safe default ("DEFAULT", vetoable but not blocking).

### D0. Heartbeat versus derived activity — OPERATOR (Q1)

Options:
(a) Phase 1 derives liveness from authenticated activity the bus already observes; a signed
heartbeat is deferred to Phase 2 as opt-in.
(b) Derived liveness only; cancel the heartbeat.
(c) Build the bus-initiated signed heartbeat (LIVE-3 as written) before anything ships.

**Recommend (a).**

What a heartbeat would have to look like here. The bus cannot open a connection to an agent. The
challenge must ride in the response to a request the agent already holds open, which means
`/v1/wait` (or a new long-poll), and the agent must answer with a new authenticated route carrying an
Ed25519 signature over the server nonce. That is the session-complete construction again
(INVARIANTS.md inv. 3) on a timer.

What each option detects, for an agent whose process stopped:

| Failure | Derived (a) | Heartbeat (c) |
| --- | --- | --- |
| Process exits; TCP closes cleanly | Parked poll released at once (request context cancelled); stale after N | Same: the next challenge has no poll to ride on |
| Host loses power / half-open TCP while parked | Counted alive until the poll's own timeout fires (default 30s, max 5 min), then stale after N. Worst case `poll_timeout + N` | Challenge written into a dead socket; stale after the response deadline. Faster only if the deadline is shorter than the poll timeout |
| Agent working, not calling the bus for ≥ N | `stale` (correct: no bus presence) | Cannot reach it either; also stale |
| Wedged LLM loop, healthy client process (e.g. background `watch`) | Looks alive | Looks alive, because invariant 7 puts the responder in the client library, not the agent's reasoning loop |
| Stolen bearer token used by another process | Looks alive for up to 1h (session lifetime), **only** for agents with no certificate binding | Not alive unless the thief also has the private key |

So the only thing (c) adds is the last row: proof of private-key possession per beat, for agents
that have no client-certificate binding. For agents that have one, every new TLS connection already
carries a fresh signature by the client key (stdlib `crypto/tls`), and the cross-check binds it to
the token (`authmw.go:432`). A thief holding a bearer token can already send messages as that agent,
which is a larger harm than a false `alive`, so liveness cannot sensibly be held to a stronger
standard than message authenticity.

Cost of (c): a new signed format (needs a `signing-format-version` reservation and an invariant-9
review), a nonce table with replay state (invariant 10), a scheduler with jitter and fanout limits
(LIVE-4), a wire field on `/v1/wait` or a new long-poll that conflicts with `MaxWaitersPerAgent = 1`
(`hub.go:108`), a resident responder on every agent, and LIVE-3/LIVE-4 on the critical path. It also
fails the common case: a one-shot CLI agent never answers and reads as dead while it is working.

Cost of (a): one in-memory map keyed by agent id, a hook after the cross-check in the auth
middleware, and one hook on successful session-complete. No new route on the allow-list, no signed
format, no durable record.

**The epic's definition changes** from "authenticated heartbeat response" to "authenticated request
in progress or observed". That is why this is an operator question.

### D1. States, transitions, ordering and truth owner — DEFAULT

States, computed at read time from `(in_flight, last_observed, now)`:

- `unknown` — not observed since this bus process started (new enrolment, or any agent after a
  restart). No age is reported.
- `alive` — `in_flight > 0` or `now − last_observed < N`. Strict: at exactly N the agent is not
  alive (matches `Authenticate`'s boundary rule, `session.go:496`, `!now.Before(deadline)`).
- `stale` — observed earlier in this process lifetime, nothing in progress, and age ≥ N.

Events emitted on the watch: a change of state for an agent (`unknown→alive`, `alive→stale`,
`stale→alive`), and `removed`. "Recovered" is the `stale→alive` event, not a state. There is no
transition back to `unknown` except by restart.

Why not `suspect`: N already absorbs the gap between two polls (milliseconds, `client/watch.go:296`)
and a parked poll counts as in progress, so there is no reconnect window for a grace band to cover.
A second threshold doubles the boundary tests and gives subscribers a state with no action attached.

Why not `dead`: the bus only knows there has been no authenticated request. An agent working on a
task for 20 minutes is not dead. `stale` states what was measured.

Truth owner: the bus whose id prefixes the agent id (invariant 2). Ordering: one bus-wide in-memory
version counter, incremented on each emitted event; a watch response is ordered by version. The
version is not a durable id (see D3).

What counts as an observation: any request that passes `Authenticate` and `enforceCertBinding`,
regardless of what the handler then answers (a 409 or 400 still proves presence), and a successful
session-complete (the Ed25519 proof; after a restart this is the first signed act of every agent).
Operator principals are not on the agent roster and are not tracked. Requests that fail
authentication record nothing, so an unauthenticated caller cannot move any agent's state.

### D2. Threshold N — DEFAULT

Options: 30s, 90s, 300s default.

**Recommend default 90s, min 10s, max 3600s, one bus-wide server flag** (e.g. `-liveness-threshold`;
exact name for LIVE-2). Reasoning:

- An agent running `watch` re-polls continuously and is `alive` while parked, so N matters only for
  agents between one-shot calls and for the half-open case. 90s is three default poll timeouts.
- Min 10s keeps the threshold well above the 1s sweeper resolution (D4) and timer jitter.
- Max 3600s = `auth.SessionLifetime`: an agent silent for longer has no valid session and cannot be
  observed without re-authenticating, so a longer N would report `alive` for an agent that cannot act.
- Out of range refuses to start, with a message naming the range (same posture as other startup
  flags; never clamp silently).
- Per-subscriber N is not offered. The watch returns the age, so a client wanting 30s can compute it.

### D3. Monotonic versus wall clock; restart treatment — OPERATOR (Q3)

Options for what survives a restart:
(a) Nothing. Observations live in memory; every agent is `unknown` after restart.
(b) Persist each agent's last observation (LIVE-5) so the bus can say "last seen before restart".
(c) Persist every transition as a durable event log with cursors (LIVE-8 as written).

**Recommend (a).**

- Sessions do not survive a restart (inv. 3), so after a restart no agent can be observed until it
  runs session begin/complete. The first post-restart `alive` is therefore always backed by a fresh
  Ed25519 signature. A persisted pre-restart observation adds nothing an agent can act on.
- (b) and (c) need a WAL record kind (`wal-entry-kind` reservation, currently at 5), crash-injection
  tests, recovery rules for wall-clock timestamps across a restart of unknown length (a monotonic
  reading does not survive a process), and an fsync per transition (c) or per observation (b) on the
  hottest path in the server. Invariant 4 does not require any of it: a liveness read acknowledges no
  mutation, so there is nothing to make durable before acknowledging.
- (a) has no on-disk effect, so invariants 4, 5 and 6 are untouched and there is nothing to recover.

Clock: `time.Now()` carries Go's monotonic reading and `Sub` uses it, so a wall-clock step does not
move ages. No wall-clock timestamp is exposed; the wire carries `age_s` (whole seconds, floored),
only for `alive` and `stale`.

Cursor and invariant 1: the watch cursor is `(boot_id, version)`, where `boot_id` is 16 random bytes
from `crypto/rand` chosen at process start (an identifier, not a cryptographic construction, so
invariant 9 is not engaged). The version restarts at 0 on each boot, but the pair never repeats, so
no cursor value is ever reused. The cursor is opaque to clients, like the message cursor
(`hub.EncodeCursor`). This should be stated in the `DECISIONS.md` entry so a reviewer does not read
the reset as an invariant-1 narrowing.

### D4. Push versus long-poll; reuse of `/v1/wait` — DEFAULT

Options:
(a) `GET /v1/liveness` (snapshot) and `GET /v1/liveness/wait?cursor=&timeout=` (long-poll), with
their own waiter registry modelled on `hub.waiter`.
(b) Deliver status changes as messages into each subscriber's `/v1/wait` inbox.
(c) Snapshot only; clients poll it.

**Recommend (a).** (b) is ruled out by the code: one parked `/v1/wait` per agent
(`hub.go:108`, `wait.go:277-280`). The TUI human already uses its own `/v1/wait` for its inbox
(TUI-5), and an agent's `watch` holds its slot, so liveness on the same route would either be refused
409 or split the inbox. It would also mix ephemeral state with durable, signed, acknowledged
messages, which would then need ids, signatures and ACK rows. (c) works for the CLI snapshot but
makes the TUI either lag or poll hard.

The long-poll reuses the waiter pattern: no goroutine per waiter, cap-1 wake channel that coalesces,
deferred deregistration (`wait.go:42-78`, `:288-300`). Time-driven transitions (`alive→stale` with no
request) need a wake source: one sweeper goroutine on a 1s tick that bumps the version and notifies
waiters when a computed state changes. The read itself always computes the state from the clock, so
the strict boundary is exact; the sweeper only bounds how late a watcher hears about it (≤ 1s).

### D5. Notification guarantee, cursor retention, compaction — OPERATOR (with Q3)

**Recommend latest-state semantics.** Each agent entry carries the version at which its state last
changed. A poll with `cursor=(b, v)` returns every entry whose change-version is above `v`, at its
current state. If `b` is not this process's `boot_id`, or the cursor is malformed, the response is
the full snapshot with `reset: true`. Consequences:

- A watcher always converges to the current state and never misses the latest change.
- Two transitions inside one poll gap (`alive→stale→alive`) may arrive as one entry. That is
  coalescing, and it is the stated guarantee, not a defect.
- There is no event log, so there is no retention window and nothing to compact. Memory is one entry
  per roster agent.
- No subscribe/unsubscribe mutation exists, so invariant 10's idempotency-key requirement has nothing
  to attach to, and "unsubscribe" is closing the poll.

This replaces LIVE-8's "durable transitions, exact vs at-least-once, retained cursor window" with a
weaker and simpler guarantee, which is why it rides on Q3.

### D6. Subscriber caps, fanout, backpressure — DEFAULT

- One parked liveness poll per agent; a second answers 409 with a distinct error, refuse-and-respond,
  no disconnect (invariant 10's two questions: a buggy client can reach it, so no disconnect). This
  bounds total liveness waiters by the roster size, which invites bound.
- Poll timeout capped at `hub.MaxPollTimeout` (5 min), same parameter parsing as `/v1/wait`
  (`internal/httpapi/messages.go:989-1003`).
- Fanout per event is O(parked liveness waiters) under one mutex, with non-blocking sends. A slow
  reader costs nothing: the server never queues per subscriber.
- Response size is bounded by the roster; no pagination in Phase 1. If the roster grows past a few
  thousand this needs a limit, which is a Phase 2 note, not a Phase 1 task.
- The observation hook is one map update under a mutex per authenticated request. Its cost is small
  next to the fsync on any write path; LIVE-2 should include a benchmark to show it.

### D7. Flap, debounce, coalescing — DEFAULT

N is the hysteresis. An agent that polls continuously never flaps, because a parked poll is in
progress. An agent making one-shot calls every 100s with N = 90s will flip `alive→stale→alive`; that
is an accurate report, and the watch's coalescing (D5) limits what a watcher receives to one entry per
agent per poll. No extra debounce.

### D8. Visibility, privacy and anti-enumeration (LIVE-7) — OPERATOR (Q2)

Options:
(a) Any enrolled agent on the bus sees state and `age_s` of every agent on that bus's roster.
(b) Same audience, state only, no age.
(c) An agent sees only itself; nobody sees anyone else.

**Recommend (a).**

- The roster is already visible to every authenticated agent (`messages.go:373-391`). Listing
  liveness for exactly those ids adds activity timing, not identities, so it creates no new
  enumeration. The LIVE-7 rule becomes "the liveness id set is exactly the `/v1/agents` id set for the
  same caller", which is testable.
- There is no per-id lookup route, so there is no oracle distinguishing "unknown id", "foreign id" and
  "left id": none of them appear. Foreign agents are absent in Phase 1, not refused.
- No reason field (no "session expired", "left", "revoked", "TLS reset"). The wire fields are
  `agent_id`, `state`, `age_s` (absent for `unknown`), and on the watch `removed: true`. LIVE-7 pins
  the exact field set the way ADMIN-8 does (`TestStatusFieldSetIsExhaustive`).
- Disclosure under (a): when each agent last made a request, to 1s precision, to every other agent on
  the bus. On a bus where every principal is invite-admitted by one operator this is low risk. (b)
  removes the timing detail but leaves the TUI unable to show "last seen 40s ago". (c) makes TUI-21
  impossible: the TUI human is an ordinary enrolled agent (DECISIONS.md 2026-10-01, TUI-1; TUI-6), so
  it would see only itself.

### D9. Roster removal versus revocation (LIVE-10) — DEFAULT

Self-leave already exists (`internal/httpapi/leave.go`, `internal/auth/service.go:1008`): a durable
tombstone, sessions dropped. On leave the liveness entry is deleted and one `removed` event is
emitted at the next version; the agent then disappears from snapshots, as it does from `/v1/agents`.
A future operator revocation (AUTH-7) uses the same event. The event does not say which, so a watcher
cannot learn whether an agent left or was removed. `removed` is terminal; a later enrolment under the
same name gets a different id (invariant 1) and appears as a new `unknown` entry.

The broadcast half of LIVE-10 has no subject: `POST /v1/broadcast` answers 501
(`messages.go:396`). Nothing in Phase 1 waits on broadcast.

A parked liveness poll must re-check that its caller is still on the roster before it answers, so a
caller that left mid-poll gets the ordinary refusal instead of fresh data.

### D10. Federation, partition and foreign-agent ownership (LIVE-11) — OPERATOR (Q4)

Options:
(a) Phase 1 single-bus; Phase 2 carries owner-reported liveness for the peer's own agents on the
existing peer roster sync (`peermount.go:356`), with partition shown as `unknown`.
(b) Include federation in Phase 1.
(c) Liveness is bus-local permanently; cancel LIVE-11 and LIVE-13.

**Recommend (a).** Rules for Phase 2, recorded now so Phase 1 does not foreclose them:

- Only the home bus reports an agent's liveness (invariant 2 prefix). A bus never infers a foreign
  agent's state from relayed traffic it happened to see.
- A remote entry is shown only while the peer link is healthy. When the peer is unreachable, every
  agent of that bus is `unknown`, never `stale`: a partition is not evidence about the agent.
- Remote state arrives over the peer plane under `RequirePeerPrincipal`, idempotent per
  (peer, version) like roster sync (invariant 10); never on the unauthenticated allow-list.
- A wire version is reserved (`relay-wire-version`) when the frame is designed; LIVE-13 merges into
  LIVE-11 for that reason.

The cost that keeps it out of Phase 1: `/v1/readyz` does not report per-peer reachability
(`server.go:960-987`), and I found no per-peer health state in `internal/relay`. Phase 2 has to
build that first.

### D11. CLI and client surface (LIVE-6) — DEFAULT

- `client.Liveness(ctx) (LivenessSnapshot, error)` and
  `client.WatchLiveness(ctx, opts, handle func(LivenessEntry) error)` in `client/` (invariant 7, third
  audience).
- `agent-busctl liveness [--json]` (snapshot) and `agent-busctl liveness --watch [--json]
  [--poll-timeout d] [--for d]` (NDJSON stream), stable exit codes reserved through
  `agentbusctl-exit-code`, never a prompt, an `AGENT_PROTOCOL.md` entry in the same task.
- **Not `status`.** ADMIN-2 already owns `agent-busctl status` for bus info/health. Two meanings under
  one name would be a contract collision. Not a new field on `agents` either: that changes a shipped
  response shape for every caller.
- TUI-21 renders from `client.WatchLiveness`; every bus-sourced string through `client.TerminalSafe`
  (as the TUI-21 description already requires).

## 4. Invariant check (read in full: 1, 2, 3, 4, 5, 6, 7, 9, 10, 11)

| Inv | Phase 1 | Phase 2 |
| --- | --- | --- |
| 1 | No new durable id. Cursor `(boot_id, version)` never repeats; version is not an id of any durable object | Remote entries keep the home bus's agent id; no new id minted |
| 2 | Entries are keyed by fully qualified agent id; never shortened (TUI-6 precedent) | Truth owner = id prefix |
| 3 | Only authenticated observations count; no route added to the allow-list; session-complete success counts as the signed observation | Peer frames under `RequirePeerPrincipal` |
| 4 | Nothing acknowledged: liveness is a read; no durable write | Same unless a heartbeat is added |
| 5 | Memory-only state; after restart the serving copy is empty (`unknown`), which is consistent with disk holding nothing | Same |
| 6 | No log record; liveness is never written to the audit log; no body involved | Same |
| 7 | `client/` accessors + `agent-busctl liveness` + `AGENT_PROTOCOL.md` in LIVE-6 | Same for any Phase 2 surface |
| 9 | No new construction; `crypto/rand` for an identifier only | An opt-in heartbeat would reuse the session-complete signature path and needs the security gate |
| 10 | No mutation, so no idempotency key; second parked poll 409, no disconnect | Peer frames idempotent per (peer, version) |
| 11 | Every observation is post-cross-check; no TLS change | Peer link health drives `unknown` |

## 5. Effect on the LIVE backlog (to be applied by spec-keeper after the operator rules)

### 5.1 Current graph (from `SPEC/LIVE/*/task.md`)

Longest chains, 7 deep: `LIVE-1 → LIVE-2 → LIVE-3 → LIVE-4 → LIVE-8 → LIVE-9 → LIVE-15`, and
equally `LIVE-1 → LIVE-2 → LIVE-3 → LIVE-5 → LIVE-8 → LIVE-14 → LIVE-15`. LIVE-15 also waits on
DEPLOY-3 (todo). TUI-21 waits on LIVE-6: `LIVE-1 → LIVE-2 → LIVE-3 → LIVE-7 → LIVE-6 → TUI-21`,
6 deep. Every path passes through LIVE-3.

### 5.2 Proposed changes

| Task | Proposal | Reason |
| --- | --- | --- |
| LIVE-1 | Close on the operator's ruling + `DECISIONS.md` entry. **Retarget its proof_cmd**: it currently names `TestLivenessStateMachine ./internal/hub`, a code test, on a decision task. Move that test to LIVE-2; give LIVE-1 a doc proof pinned to the `DECISIONS.md` heading | This doc |
| LIVE-2 | **Phase 1, keep, widen.** The observation tracker: hook after the cross-check and on session-complete, in-flight count, strict rule, monotonic clock, injected clock, sweeper, `(boot_id, version)`, threshold flag with range check, benchmark. Proofs: `TestLivenessStateMachine` and `TestLivenessStrictThresholdAndMonotonicClock`. Suggest a small `internal/liveness` package so `internal/hub` does not grow; spec-keeper updates proof paths if adopted | D0-D4, D7 |
| LIVE-7 | **Phase 1, unblock** (drop the LIVE-3 edge; it depends on LIVE-1 only). Visibility policy seam, exhaustive field-set pin, "id set equals `/v1/agents` id set" test, no reason field. Runs in parallel with LIVE-2 | D8 |
| LIVE-6 | **Phase 1, keep, absorb LIVE-9 and the removal half of LIVE-10.** Routes, separate waiter registry, 409 on second poll, re-check of roster on wake, `removed` event, `client/` accessors, `agent-busctl liveness`, `AGENT_PROTOCOL.md`, `CONTRACTS-HTTP.md`, `CONTRACTS-CLI.md`. Depends on LIVE-2 and LIVE-7; drop the LIVE-3 edge | D4-D6, D9, D11 |
| LIVE-9 | **Merge into LIVE-6** (`supersedes` edge). With a stateless long-poll, "unsubscribe" is closing the poll and cleanup is the deferred deregistration | D5 |
| LIVE-10 | **Merge into LIVE-6.** Removal is one event; broadcast is 501 | D9 |
| LIVE-15 | **Split.** LIVE-15 retargeted to Phase 1 single-bus acceptance on the existing `tests/e2e` harness (bus-serve.sh-based, as ART-18 did), **dropping the DEPLOY-3 edge**: strict boundary, restart → `unknown`, watch resume across restart (`reset`), leave → `removed`, privacy field set, through the CLI. A Phase 2 successor (new key from `task-key-LIVE`, currently at 15) covers multi-bus/partition and keeps DEPLOY-3 | D0, D10 |
| LIVE-14 | **Phase 1, keep, run in parallel; closes last.** Invariant 7 already puts each task's `AGENT_PROTOCOL.md` entry in that task; LIVE-14 is the consolidation. **Fix its proof_cmd**: it is stored as `bash scripts/proof-check.sh 'test -f PROTOCOL.md && grep -q strictly` with an unterminated quote, so it cannot run | — |
| LIVE-3 | **Defer to Phase 2 as an opt-in key-possession heartbeat** if Q1 = (a); cancel if Q1 = (b). Its proof is already listed as unverifiable by construction (PROCESS task `0fb4d032`) | D0 |
| LIVE-4 | **Merge into LIVE-3** (deferred). With no bus-initiated work there is no scheduler; the Phase 1 caps are in LIVE-6 | D0, D6 |
| LIVE-5 | **Cancel** (superseded by this decision) if Q3 = (a) | D3 |
| LIVE-8 | **Cancel** (superseded by this decision; guarantee defined in D5, implemented in LIVE-6) if Q3 = (a) | D3, D5 |
| LIVE-11 | **Defer to Phase 2.** Its RELAY-2 dependency is already done; drop the LIVE-3 edge | D10 |
| LIVE-13 | **Defer, merge into LIVE-11** | D10 |
| LIVE-12 | **Defer to Phase 2.** Phase 1 logging is the existing request logging; an `alive_agents` count belongs in ADMIN-8's `/v1/status` field set if wanted, not a second endpoint | — |
| TUI-21 | No change of scope; its LIVE-6 dependency becomes reachable at depth 3 | — |

### 5.3 Resulting critical path

Phase 1 (4 deep; LIVE-7 beside LIVE-2, LIVE-14 alongside):

```
LIVE-1 ──> LIVE-2 ──> LIVE-6 (+LIVE-9, +LIVE-10 removal) ──> LIVE-15 (single-bus)
  └─────> LIVE-7 ───────┘          └──> TUI-21
  └─────> LIVE-14 (docs, parallel; closes last)
```

Phase 2 (deferred until Phase 1 ships):

```
LIVE-6 ──> LIVE-11 (+LIVE-13) ──> LIVE-15-P2 (multi-bus; DEPLOY-3 or tests/e2e three-bus)
LIVE-3 (+LIVE-4)  opt-in heartbeat, only if the operator still wants key-possession proof
LIVE-12           metrics/audit
```

Task count: 15 before. After: LIVE-9, LIVE-10, LIVE-4, LIVE-13 merged away; LIVE-5 and LIVE-8
cancelled; one Phase 2 acceptance successor added → 10 open (6 Phase 1 counting LIVE-1, 4 Phase 2).

## 6. Risks, landmines and residual unknowns

- **Derived liveness reports bus presence, not agent health.** A background `watch` process keeps an
  agent `alive` after its reasoning loop has stopped. A heartbeat answered by the client library has
  the same limit (D0). The docs must say this in those words.
- **False `alive` after a half-open drop** lasts up to the poll's timeout plus N (default 30s + 90s,
  max 5 min + N). I did not measure the server's TCP keepalive behaviour; Go's listener default
  keepalive may end some half-open polls sooner. Hypothesis, not measured.
- **Token-only agents.** For an agent with no certificate binding, a stolen token keeps it `alive` for
  up to an hour. This matches what the same token already allows (sending as the agent).
- **Landmine — stale TOCTOU comment.** `internal/hub/roster.go:276-282` says "There is no way to leave
  today ... the window is empty", but AUTH-4 self-leave has shipped (`internal/httpapi/leave.go`).
  `hub.go:430-452` still documents the roster check as taken before `writeMu`. If so, a send racing a
  leave could be durably accepted from an agent that has just left. I did not test this; it is a
  hypothesis worth its own small task (the comment itself names the fix).
- **Landmine — parked requests outlive revocation.** Leave drops sessions, but a request already past
  the auth middleware (a parked `/v1/wait`) is not re-authenticated before it answers. Unverified for
  `/v1/wait`; D9 requires the liveness poll to re-check.
- **Landmine — two broken proof_cmds in this epic.** LIVE-14 (unterminated quote) and LIVE-1 (a code
  test on a decision task). LIVE-3's is already filed as unverifiable (PROCESS `0fb4d032`).
- **The epic text changes meaning.** "Heartbeat" in the epic description and in LIVE-14/LIVE-15
  wording must be updated by spec-keeper so later readers do not build LIVE-3 by default.
- Reading coverage: I read INVARIANTS.md in full, every `SPEC/LIVE/*/task.md`, the LIVE-1/LIVE-7
  notes, the TUI-1 and TUI-6 sections of `DECISIONS.md`, TUI-4/20/21/22 and ADMIN-2/5/8/11 from the
  Spec Server, and the code cited above. I did not read `PROTOCOL.md`, the AUTH-7 task, or the relay
  forwarder in full.
- Rollback: Phase 1 adds two authenticated routes, an in-memory map, a sweeper goroutine, client
  accessors and one subcommand. Removing them leaves no on-disk state and no peer-visible change.

## 7. Questions for the operator — RULED 2026-10-02 (`AskUserQuestion`)

**Q1. How the bus decides an agent is alive. — RULED: (a), verbatim "Activity now, heartbeat
later"**
- (a) **CHOSEN.** Phase 1 uses authenticated activity the bus already sees: an open long-poll, or
  any authenticated request in the last N seconds. A signed heartbeat is deferred to Phase 2 as
  opt-in — **recommended**
- (b) Authenticated activity only; cancel the heartbeat task
- (c) Build the bus-initiated signed heartbeat first (current plan; every agent needs a resident
  responder; 7 tasks deep before `liveness` ships)

As ruled: Phase 1 = an open authenticated request (long-poll) or an authenticated request observed
strictly less than N seconds ago. The value of N (90 s default, range 10-3600 s, one server flag)
is a draft default, not part of the ruling — see DECISIONS.md "Defaults adopted from the draft". The signed
bus-initiated heartbeat (LIVE-3 + LIVE-4) is deferred to Phase 2 as opt-in, not cancelled.

**Q2. Who can see an agent's liveness. — RULED: (a), verbatim "All enrolled, with last-seen"**
- (a) **CHOSEN.** Every enrolled agent on the bus sees every local agent's state and seconds since
  last seen (the same audience that can already list the roster) — **recommended**
- (b) Same audience, state only, no "seconds since last seen"
- (c) Each agent sees only itself (the TUI monitor could then show nothing about other agents)

As ruled: same audience as `GET /v1/agents`, state + seconds since last seen, no reason field.

**Q3. What survives a bus restart, and what a watcher is promised. — RULED: (a), verbatim "Nothing
stored"**
- (a) **CHOSEN.** Nothing is stored: after a restart every agent shows `unknown` until it
  reconnects; watchers always get the latest state per agent, and quick back-and-forth changes may
  be merged — cancels LIVE-5 and LIVE-8 — **recommended**
- (b) Store each agent's last-seen time so it can be shown after a restart (new WAL record, recovery
  tests)
- (c) Store every status change as a durable event log with resumable cursors (LIVE-8 as written)

As ruled: in-memory, monotonic clock; after restart all `unknown`; watchers get latest state per
agent with an opaque `(boot_id, version)` cursor; rapid flips may be merged; cancels LIVE-5 and
LIVE-8 (both superseded — LIVE-5 by LIVE-1, LIVE-8 by LIVE-6 — on the Spec Server, 2026-10-02).

**Q4. Liveness across federated buses. — RULED: (a), verbatim "Single bus first"**
- (a) **CHOSEN.** Single bus first; later, each bus reports its own agents to peers over the
  existing roster sync, and an unreachable peer's agents show `unknown`, never `stale` —
  **recommended**
- (b) Include federation in the first release
- (c) Never: liveness is only shown for agents on your own bus; cancel LIVE-11 and LIVE-13

As ruled: single bus first (Phase 1); later each bus reports its own agents to peers; an
unreachable peer's agents show `unknown`, never `stale` (Phase 2, LIVE-11, which absorbs LIVE-13).
