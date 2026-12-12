# Contracts: server / CLI flags + env vars

Split out of `CONTRACTS.md` (2026-08-02) — see that file for the index of all contract planes and
the rest of the surface (HTTP, on-disk, agent-facing).

Three binaries live here:

- **`cmd/agent-bus`** — the SERVER.
- **`cmd/agent-busctl`** — the CLIENT, added 2026-08-02 by CLI-1/CLI-2. Per the amended invariant 7 it
  **replaces the `scripts/bus-*.sh` wrappers** as their subcommands land. Its flags, exit codes and
  JSON shapes are a contract with two consumers — a human and an agent shelling out — plus a third,
  an agent **embedding** the Go package it is a thin shell over.
- **`cmd/agent-bus-tui`** — added `TUI-3`, 2026-10-01. The interactive terminal UI, **for a person,
  not an agent**: it reaches the bus only through the `client` package (enforced by
  `TestTUIUsesClientPackageOnly`) and is never part of `agent-busctl`. Flags: `--version`, `--help`,
  and — since `ADMIN-10` (2026-10-04) — the operator view's four `-operator-*` flags (see below);
  any other argument is a usage error. Env vars are the same ones `agent-busctl` reads
  (`AGENT_BUS_URL`, `AGENT_BUS_IDENTITY`, etc. — see below) via `client.DefaultConfig().ApplyEnv`.
  **Requires a terminal** — it exits `1` if it cannot open one (e.g. `could not open a new TTY: open
  /dev/tty`). Exit codes: `0` clean quit, `1` the UI could not start, `2` bad usage or an unusable
  client configuration. `TUI-5` (2026-10-01) added the participant view: the human operating the TUI
  is an ordinary enrolled principal, using the same identity directory `agent-busctl enrol` sets up.
  Three views — inbox (live, via `client.Watch`), agents (roster), conversations — cycled with
  `Tab`/`Shift-Tab` or `1`/`2`/`3`; `up`/`down` or `j`/`k` select within a view. From the browse view,
  `q` or `Esc` quits; `Ctrl-C` always quits, from any view or mode. In the composer, `Esc` leaves the
  composer without discarding the draft (`c` resumes it) and `q` is typed text, not a quit key.
  `Enter` replies to the selected message's sender, DMs the selected agent, or sends to the selected
  conversation; `d` DMs a typed id, which must be fully qualified `<bus-id>.<agent-id>`; `b` opens a
  broadcast draft to every agent on the bus (`TUI-15`, 2026-10-02 — `client.Broadcast` existed but had
  no affordance; a broadcast has no recipient, so its composer footer reads `broadcast (everyone):`
  instead of `to <id>:`); `r` refreshes the roster and conversations and restarts a stopped inbox. The
  inbox persists its read cursor per identity and bus exactly as `agent-busctl watch` does by default.
  Sends go through `client.Send` / `client.SendToConversation` / `client.Broadcast`; a failed draft
  keeps its idempotency key so `Enter` retries the SAME message, and any edit to the text discards the
  key (invariant 10) — a broadcast draft follows the identical discipline, it is just another target.
  Opening another recipient parks the current draft with its key; re-opening that recipient restores
  both. Every bus-sourced string is rendered through `client.TerminalSafe`; the view is kept within the
  terminal height and draws at most 6 lines of any one body. Bus errors go to a status line and do not
  exit the UI. `TUI-4`
  (2026-10-01) added the monitor view: a read-only page of what `client/` can tell this principal
  about its bus today. From the browse view only, `4` opens it (in a composer `4` is typed text);
  `1`/`2`/`3` return to the browse view on that tab, `Tab` returns to the inbox view, `Shift-Tab`
  returns to the conversations view; `r` refreshes the roster; `q`/`Esc` quit, the same as elsewhere;
  every other key is ignored while the monitor is shown. Sources: the bus line (bus id, agent id, bus
  URL) comes from the local identity record, no network call; the roster comes from `client.Agents`,
  fetched on open (when a fetch is due) and every 15s while the view stays open, each call under its
  own 10s deadline, with at most one call outstanding at a time; the roster is marked STALE once 45s
  have passed since the last successful fetch; a call still outstanding past its 10s deadline is
  reported as "the bus is not responding" and the view keeps drawing from the last snapshot. The inbox
  flow pane is routing metadata only — time, sender, recipients, broadcast/conversation — of messages
  delivered to or sent by this principal in this session (last 1000 kept, same cap as the inbox
  itself), never a body (invariant 6). Status counters and telemetry remain unavailable and render
  as explicit "unavailable" rows naming the task that owns the datum (`ADMIN-8`, `ADMIN-C3`);
  follow-ups `TUI-22` (counters), `TUI-23` (telemetry) are expected to render them once those land.
  The health row no longer belongs to this group — `TUI-20` (2026-10-10, below) replaced it with a
  live reading of the bus. `TUI-21` (2026-10-02) implemented per-agent liveness: the monitor
  drives `client.WatchLiveness`, starting the watch at most once per program run — the bus allows only
  one liveness watch per identity (`AGENT_PROTOCOL.md`) — the first time the monitor view opens, and
  the watch keeps running after the view closes rather than restarting on a later open. Each roster row
  shows that agent's liveness as `"alive <N>s"`, `"stale <N>s"`, or `"unknown"`, with the age
  extrapolated between pushes using the monitor's own clock, because the feed only pushes on a state
  change. A fixed `"liveness"` row shows the feed's own health: `"not connected"` when the bus offers
  no liveness-capable watch, `"watching · threshold <N>s"` once a snapshot has landed, `"watching ·
  waiting for first snapshot"` before one has, a `"last retry: <err>"` suffix (a warning) on a
  transient failure, or `"feed stopped: <err> (r restarts it)"` (a warning) if the watch loop ended;
  `r` restarts a stopped feed the same way it restarts a stopped inbox watch. An agent present in a
  liveness update but absent from the roster is never rendered — the roster is authoritative for this
  view. Every bus-sourced string here (agent id, state, error text) goes through `client.TerminalSafe`,
  truncated and bounded by terminal height/width exactly like the rest of the monitor. No new flag, env
  var, route or on-disk file. `TUI-20` (2026-10-10) replaced the fixed "unavailable: client/ has no
  Info/Health accessor (ADMIN-2)" health row with the bus's own health status, bus id, version and
  uptime, from `client.Health` and `client.Info` (`ADMIN-2`). One check is `Health` then `Info` under
  one 10s deadline (`monitorCallTimeout`), with `Info` skipped when `Health` fails; the check runs
  when the view opens (if due), every 15s while it stays open, and on `r`, with at most one check
  outstanding at a time. The row reads "not connected" when the bus value offers no `Health`/`Info`
  accessor, "not checked yet" before the first check completes, or "`<status>` · bus `<id>` ·
  version `<v>` · up `<dur>` · checked `<age>` ago" on success — with an "info failed (`<kind>`):
  `<err>`" suffix (a warning) if `Info` failed on an otherwise-successful check. A failed check reads
  "UNREACHABLE since `<age>` (`<kind>`): `<err>`", where the age runs from the first failure of the
  current run of failures and `<kind>` is the `client.Error` `Kind`, "timeout", or "error", followed
  by "never reached" or "last ok `<age>` ago: `<last known values>`". A check still outstanding past
  its 10s deadline is reported "health check outstanding `<age>`, past its 10s deadline: the bus is
  not responding". Any status other than exactly "ok" is also a warning. Every bus-sourced string
  goes through `client.TerminalSafe`, error detail capped at `monitorErrMax` (200 characters); uptime is
  bounded against a huge, NaN, or negative value. No credential is shown and no session token is
  sent — the same pinned mTLS client and the same unauthenticated routes as `status` (below). The
  fixed block is still 5 rows: bus line, health, counters, telemetry, liveness. An agent must never
  invoke this binary (see
  `AGENT_PROTOCOL.md`). `TUI-6` (2026-10-01, `TestTUIMultiHumanIdentities`) confirms this holds for
  MULTIPLE humans, each running their own TUI process over their own identity directory: every id the
  MODEL carries (an inbox entry's sender, a draft's recipient, the string `View()` returns) is the
  full server-minted `<bus-id>.<agent-id>` with no shortening, including one enrolled with the
  longest requested name `AgentNamePattern` allows (64 bytes) — `render()`'s header and footer are
  drawn in full, only the scrollable list is clamped, so a long id cannot push the identity header
  off a terminal with enough rows for header+footer. **On a terminal too short even for header+footer
  (`TUI-17`, 2026-10-02), `render()` no longer forces the list budget to a minimum of 1 and overflows
  — it collapses to a single status line instead**, which is the one case the header is not drawn in
  full; that line is always at most `max(height-reserved, 1)` lines — `render()`'s own
  `maxTotal := height-reserved`, clamped to a minimum of 1 — because the collapsed fallback is
  always exactly one line, and one line never exceeds that clamped `maxTotal`, where `height` (real
  or the pre-`WindowSizeMsg` default, lowered from 40 to 24) is always `>= 1`. (It is NOT always
  `<= height-reserved` itself: once `reserved >= height`, `height-reserved` is zero or negative
  while the fallback still draws its one line.) This is a claim about the MODEL layer only:
  `View()`'s raw string is not what a real terminal paints — bubbletea's own renderer line-truncates
  to the terminal's column count at paint time, same as it would for any other long line, and this
  task did not change that.
  **`TUI-17-FU-MONITORBUDGET` (2026-10-02):** the monitor view (key `4`, `monitor.render()`) had the
  same defect — on a terminal too short for its own header+footer, the row budget floored to 1 and
  drew header+row+footer anyway, overflowing the real terminal. It now collapses the same way the
  participant view does: a single line, `"[4 monitor] terminal too short · 1-3/Tab back · q quit"`,
  fit to the terminal width.
  No new principal type, record kind or wire field: a human is an ordinary enrolled agent id (DECISIONS.md 2026-10-01,
  "Scope of 'other people'"), so getting several people onto one bus is several invites, documented
  in `AGENT_PROTOCOL.md`'s "Getting the binary" section. No local nickname map was added — judged not
  worth the extra local-file surface for what the task asked to prove; every id already renders in
  full, so a display alias would add risk without closing a gap.
  `TUI-19` (2026-10-02) changed how the conversations view groups messages: a delivered message now
  carries `client.Message.ConversationID` when the bus sent it to a conversation, and the view
  groups by that id first — an identity match, so two conversations sharing members stay apart and a
  message keeps its conversation across a membership change. **Superseding `TUI-5`'s note that a
  delivered message carries no conversation id on the wire** — it now can. Only a message with NO id
  (predates `TUI-19`, or a bus that predates the field) still falls back to the old membership match
  (sender and every recipient are members), and that line is marked "(matched by membership, no
  conversation id)" so it reads as a guess, not a thread. **`TUI-19-FU-NONMEMBERMARKER` (2026-10-02,
  a security finding on `TUI-19`):** `conversation_id` is unsigned and bus-asserted — relay ingest
  shape-checks it but never verifies the sender is a tracked member of the conversation it names
  (`internal/relay/message.go`, `internal/hub/relayingest.go`) — so a delivered message can carry a matching id
  from a sender who is NOT a current member (e.g. since removed, or never a member at all). That
  message is never hidden (a removed member's earlier messages legitimately carry the id) but is
  marked "(sender is not a current member; conversation id is set by the bus, unsigned)", distinct
  from the no-id membership-match marker above. The view's header above the message list was reworded
  to say the grouping id is bus-asserted and unsigned, not a verified identity. See
  `AGENT_PROTOCOL.md`'s conversations section and `CONTRACTS-HTTP.md`'s read-path section for
  `conversation_id` itself.
  `TUI-26`/`TUI-27` (2026-10-02) polished the monitor view: `q`/`Esc` quit the whole program while
  the monitor is the active view (not just while a participant view is shown — `updateMonitor`
  defers to the same global handling `main.go` uses elsewhere). Pressing `r` while a roster call is
  still outstanding (including one that has ignored its own deadline) is no longer a silent no-op:
  the roster header now also shows `"r had no effect <age> ago: a request is already outstanding"`
  until the hung call finally returns. A terminal too short to fit the roster/flow skeleton (headings,
  separators, bodies) after the fixed bus/unavailable/liveness rows now shows a one-line
  `"… N agent(s) and N message(s) not shown: terminal too short"` instead of silently losing the
  roster with no trace it exists; below that — when even the fixed rows do not fit — there is no room
  to say anything and the view still clips silently. Each roster row's column order is now a
  truncation PRIORITY, not just layout: agent id (never shortened, invariant 2), then the liveness
  cell, then the `(you)` self-marker, then the display name, then the enrolled timestamp last — so a
  narrow terminal drops the least essential column first instead of losing `(you)` or the liveness
  cell to the enrolled timestamp. The participant view's own tab line now also shows `4 monitor`
  (discoverability only; `4` is unchanged — it is a key, not a fourth tab, since the monitor replaces
  the whole body rather than sharing the inbox/agents/conversations selection state). `TUI-27`: a
  liveness entry for an id the roster no longer carries is now dropped from the monitor's own
  `liveness` map (not just hidden at render time) the next time the roster successfully refreshes —
  but ONLY an entry observed strictly before that roster call started, so an agent that enrols while
  the call is still outstanding is never pruned against a response that simply predates it
  (reviewer finding: the race is real because the liveness feed and the roster fetch are independent
  and the feed can win). Pruning alone cannot bound growth while the monitor view is inactive (roster
  fetches stop, but the feed keeps applying deltas regardless) or while a roster call keeps failing or
  is hung past its own deadline (TUI-26 L2's exact case — no call ever completes to trigger a prune),
  so `applyLiveness` also enforces a hard cap independent of refresh timing: a brand-new, off-roster
  id is refused once the map already holds `len(roster) + 1024` entries; an id already tracked, or one
  the current roster lists, is never refused regardless of the count (security finding: the
  per-refresh-only prune did not close the growth gap in those two windows). No new flag, env var,
  route or on-disk file.
  `ADMIN-10` (2026-10-04) added the operator view, key `5` — from the browse view, and from the
  monitor (the monitor does not change `m.p.mode`, which the key check reads), but not from a
  composer, where `5` is typed text like `1`-`4`. `1`-`3`, `Tab`, `Shift-Tab` and `4` leave it for
  their own view; `q`/`Esc` quit and `Ctrl-C` always quits, same as elsewhere. It authenticates as a
  separate OPERATOR principal (`AUTH-10`), never as the agent identity the rest of the TUI uses:
  invariant 11's pinned mutual TLS and the mTLS/session-token cross-check apply to it exactly as
  they do to `agent-bus operator whoami`, through the same `client.Operator` (never a hand-written
  request, invariant 7). From the configured operator view, `m` mints an invite, `i` lists invites,
  `d` (inside the list) revokes the selected one, `c` clears one agent's sessions, `s` shows the
  bus's status, and `x` removes one from the roster — see "Minting an invite is wired", "Listing and
  revoking invites", "Clearing one agent's sessions", "Bus status" and "Removing an agent" below. The
  `--help` text for key `5` (`cmd/agent-bus-tui/main.go`) still names only the first three: "mint
  (m), list (i) and revoke (d in the list, with a required reason and a y confirmation)" — it has
  not been updated for `c` (`TUI-34`).

  **`TUI-31` (2026-10-09):** the participant view's tab line and the monitor view's header legend
  now also show `5 operator`, the same discoverability fix `TUI-26` made for `4 monitor` — key `5`
  is not a view/tab in `viewNames` either, so without this an operator who does not already know the
  key had no on-screen way to discover it.

  Configuration is the same four values `agent-bus operator whoami` takes (`INVMINT-10`), each a
  flag or its `AGENT_BUS_OPERATOR_*` variable — deliberately not the agent client's
  `AGENT_BUS_URL`/`_FINGERPRINT`/`_IDENTITY`, so an operator identity is never picked up by accident
  from the agent's own environment — a flag wins when both are given:

  | Flag | Env |
  | --- | --- |
  | `-operator-identity-dir` | `AGENT_BUS_OPERATOR_IDENTITY_DIR` |
  | `-operator-bus-url` | `AGENT_BUS_OPERATOR_URL` |
  | `-operator-bus-fingerprint` (repeatable — one per certificate during a rotation) | `AGENT_BUS_OPERATOR_FINGERPRINT` (comma-separated) |
  | `-operator-id` | `AGENT_BUS_OPERATOR_ID` |

  Each flag takes one or two leading dashes and either `-flag value` or `-flag=value`; a flag given
  without its value is a usage error, exit `2`, same as a genuinely unknown argument. There is no
  `-timeout` flag here (unlike `agent-bus operator whoami`): every call the view makes is bounded by
  the fixed `client.DefaultOperatorTimeout` (30s).

  The view has three states. **Unconfigured** — none of the four values set — shows only the
  offline setup commands (`agent-bus operator keygen`, `agent-bus operator add`, then restart with
  the flags or env vars) and takes no action. **Problem** — some but not all four set, a value
  `client.NewOperator` rejects (an unusable identity directory, more than `client.MaxBusPins` (2)
  fingerprints), or the operator identity directory resolving to the SAME directory as the TUI's own
  agent identity directory (compared after symlink resolution and, as a fallback, `os.SameFile`) —
  refused because one certificate naming both an agent and an operator would let one key holder
  satisfy an admin check with an agent credential — shows the problem plus the same setup commands,
  and takes no action. **Configured** — all four set and usable — runs the WhoAmI connection check
  (`client.Operator.WhoAmI`, the same handshake `operator whoami` performs) once on first open and
  shows the connected operator id and session expiry, or the error and its remedy; `r` re-checks. A
  pinning failure shows an out-of-band remedy — confirm the fingerprint `agent-bus operator add`
  printed, never the fingerprint the connection just presented, which the agent-plane remedy would
  otherwise hand back as a command (invariant 11: no trust-on-first-use).

  **Minting an invite is wired** (second pass of `ADMIN-10`, 2026-10-04):
  `cmd/agent-bus-tui/operator_mint.go`'s `mintVia` calls `client.(*Operator).MintInvite` with
  `client.OperatorInviteMintOptions{Label, TTL, IdempotencyKey}`, the key the view itself generated
  and holds. `TestTUIOperatorMintEndToEnd` mints from the TUI model against a running bus, saves the
  result at `0600`, and enrols with the compiled `agent-busctl` from that file — no bus restart.

  `m` opens a form of two fields, label and TTL (`Tab`/`Shift-Tab`/`up`/`down` switch field); the
  label is capped at 128 bytes (the server's `invite.MaxLabelLen`) and the TTL is a Go duration in
  whole seconds (e.g. `1h`, `90m`), or empty for the bus default. Enter mints, carrying an
  idempotency key the view generates itself (32 hex characters) and keeps across a failed attempt,
  so Enter retries the SAME request rather than minting a second invite (invariant 10); editing the
  label or TTL discards that key, so the next Enter is a new request.

  A failed mint's text (`mintErrorText`) depends on which refusal it was, so Enter does the right
  thing without the operator having to know the taxonomy: the idempotency key was reused for a
  DIFFERENT label/TTL (`client.ErrInviteMintKeyReused`, 409) — nothing was minted, the key is
  dropped, and the next Enter uses a fresh one; a mint with this key is still in flight on the bus
  (`client.ErrInviteMintInFlight`, 409 + `Retry-After`, surfacing only after the client's own up to
  four retries) — Enter retries the SAME key; a network or server failure — Enter also retries the
  SAME key, since the bus may already have minted (`INVMINT-11`, 2026-10-05: the text now also says
  the retry may come back **without** its secret if the bus already delivered that answer, in which
  case revoke the invite — `i` then `d`, or `agent-bus operator invite revoke` — and mint again); any
  other refusal (bad label or TTL, capacity, auth, an old bus) — the message and remedy are shown
  with no same-request retry wording, because retrying unchanged would fail the same way. In every
  case the text is the failing `client.Error`'s Op, Message and Remedy, run through
  `client.TerminalSafe` and bounded; a failed mint carries no secret.

  A `secret_unavailable` answer — the bus already minted this exact request and no longer holds the
  secret — shows the invite id and its expiry, names revoking it (`i` lists invites, `d` revokes the
  selected one; or `agent-bus operator invite revoke` — `INVMINT-11` replaced the earlier "where that
  command is available" wording now that the TUI itself can revoke) as how to do so before it
  expires, and says `m` starts a new request with a new key. No second invite is minted and no
  secret is shown.

  **Editing after an inconclusive mint failure warns (`INVMINT-11`, 2026-10-05,
  `TestTUIOperatorMintRetryWarnings`).** A network failure, a server failure, or `ErrInviteMintInFlight`
  all leave `pendingMaybeMinted` set — the bus gave no conclusive answer, so it may have minted.
  Editing the label or TTL in that state (which, per invariant 10, starts a NEW request with a new
  key, abandoning the pending one) now shows a warning that the earlier attempt may already have
  minted and will not be retried; restoring the label and TTL to exactly what the abandoned attempt
  held clears the warning and keeps the original key, so Enter still retries that SAME request. A
  mint abandoned after a CONCLUSIVE refusal (a 400, for example) carries no such warning — there is
  nothing pending to lose.

  A successful mint replaces the whole view with a one-time panel: the invite id, its expiry, and
  the secret blob — `client.Invite` marshalled as JSON (`invite_id`, `bus_id`, `bus_address`,
  `bus_cert_fingerprint`, `invite_secret`, `expires_at`): exactly the fields
  `agent-busctl enrol --invite-file` reads — wrapped to the terminal width, never truncated. While
  it is open only `s` (save) and `x` (dismiss) act — `Ctrl-C` still quits globally — so the panel
  cannot be left by a stray key with the secret still resident. `s` prompts for a path and writes
  the secret there with `O_CREATE|O_WRONLY|O_EXCL` at mode `0600`; it refuses a path that already
  exists (including a symlink) and removes a partial file on a write failure. `x` zeroes the backing
  bytes in place (every copy of the model shares that array) and drops the slice; this is
  best-effort, since each render makes string copies that only the garbage collector reclaims. `Esc`
  does not leave the form while a mint is in flight, so the answer cannot arrive with the view
  closed. The secret lives in exactly one field (`opSecret`) and is rendered ONLY in this panel —
  never in the inbox, a status line, or an error string — and every bus-sourced string the operator
  view shows, this one included, goes through `client.TerminalSafe`. The program's FINAL model's
  secret is also cleared this way on exit: `runProgram` (which `startProgram` wraps) zeroes it after
  `tea.Program.Run` returns, best-effort for the same reason. No new HTTP route, record kind or wire
  field beyond what `INVMINT-10` and `INVMINT-4` already define.

  **Listing and revoking invites (`INVMINT-11`, 2026-10-05).** `i` in the configured operator view
  opens the invite list (`cmd/agent-bus-tui/operator_invites.go`). It is a thin shell over
  `client.(*Operator).ListInvites` (invariant 7: no request is built here) — the client itself pages
  `GET /v1/operator/invites`, documented in `CONTRACTS-HTTP.md` (`INVMINT-5`) — and renders the
  result newest first. Columns: id, state, expires, label. State is one of `open`, `expired`,
  `redeemed`, `revoked` (an unexpired-but-past-TTL invite is shown as `expired`, computed from the
  bus's own `Expired` flag, not recomputed client-side). The selected invite's detail line adds what
  the table does not: who minted it and when; for `open`/`expired`, how long it is (or was)
  redeemable; for `redeemed`, who redeemed it and when; for `revoked`, when and with what reason.
  Every bus-chosen string (label, `minted_by`, `redeemed_by`, `revoked_reason`, the id itself) is run
  through `client.TerminalSafe` before it is stored in a row, not only at render time. The list
  carries no invite secret and no digest — `client.OperatorInvite` has no field for either, so
  nothing on this screen is a credential.

  Keys in the list: `↑`/`↓` or `k`/`j` move one row, `PgUp`/`PgDn` move ten, `Home`/`g` and `End`/`G`
  jump to the ends; `r` reloads (a failed reload keeps the old rows on screen and shows the error,
  never blanks the list); `d` revokes the selected invite; `Esc` returns to the operator view; `q`
  quits (the global quit, same as elsewhere).

  Revoke is `client.(*Operator).RevokeInvite`. `d` opens a reason prompt — REQUIRED, 1 to
  `client.MaxInviteRevokeReasonLen` (128) bytes of valid UTF-8, no control characters including the
  C1 range, not all-blank — checked client-side (`revokeReasonProblem`) before any round trip, the
  same bound the bus itself enforces. `Esc` from the prompt discards what was typed. `Enter` with a
  valid reason shows a confirmation naming the invite and the reason; only `y` sends the revoke,
  `n`/`Esc` cancel back to the list with the reason kept (so a mis-pressed `n` does not lose it).

  Outcomes, each worded so the operator does not need to know the taxonomy: revoked — the invite can
  no longer be redeemed; already revoked — the bus's ORIGINAL revocation (time + reason) is shown,
  nothing changed, and this attempt's reason was not recorded (`invariant 10`: a retry of an
  already-accepted revoke is not re-applied); unknown (`invite_unknown`, 404) — the bus has no such
  invite; already redeemed (`invite_already_redeemed`, 409) — cannot be revoked, the agent it
  enrolled keeps its access, nothing changed; busy (`invite_busy`, 409) — a redemption or revocation
  of the same invite is already in flight, retry, the reason is kept; a network or server failure —
  the bus may or may not have applied the revoke, retrying is safe (a revoke it did apply answers as
  already-revoked on retry) and the reason is kept; any other refusal shows the message and remedy.
  After any answer — success or refusal — the list reloads so it reflects the bus's current state. If a
  list load is already in flight when that reload is asked for, its answer is applied and exactly one
  more load follows, so a list fetched before the revoke landed does not stay on screen. The reason
  prompt names the invite being revoked even if a reload moves the selection; the selected invite's
  detail line wraps to the terminal width.

  Proof: `TestTUIOperatorInvitesListRevoke` (model-level: rendering, terminal-safety, the reason
  bounds, every outcome told apart, scrolling, a failed reload keeping old rows) and
  `TestTUIOperatorInvitesEndToEnd` (against a REAL running bus: mints two invites from the TUI,
  redeems one with the compiled `agent-busctl`, the list shows `open`/`redeemed` correctly, revokes
  the open one, a second revoke of it reports "already revoked" with the original reason, revoking
  the redeemed one is refused and changes nothing, and enrolling with the revoked invite afterwards
  fails with `refused invite <id>`).

  **`ADMIN-4` (2026-10-10) added the fleet view, key `6`** (`cmd/agent-bus-tui/fleet.go`) — from the
  browse view only (`1`-`5` keep their own meaning in a composer or form, and the operator view's
  own keys take priority while it is open); read-only. It polls N buses listed in a config file
  concurrently, each through an ordinary `client.Client` (invariant 7: no second client package, no
  hand-built request).

  There is no default config path — the view is configured only when the operator names a file, and
  the flag wins over the variable:

  | Flag | Env |
  | --- | --- |
  | `-fleet-config <file>` | `AGENT_BUS_TUI_FLEET_CONFIG` |

  Same convention as the other flags here: one or two leading dashes, `-flag value` or
  `-flag=value`; a flag given without its value is a usage error, exit `2`.

  The file is JSON, version 1, at most 64 KiB:
  `{"version":1,"buses":[{"name":"prod-a","identity_dir":"/abs/dir-a","bus_fingerprint":"<64 hex>","agent_id":"<optional>"}, ...]}`.
  `name` is 1-64 characters of `[A-Za-z0-9._-]`, unique within the file. `identity_dir` is an
  absolute path to an ordinary agent credential store — written by
  `agent-busctl --identity <dir> enrol --invite-file <invite file> --name <name>` — enrolled on
  that bus and no other. `bus_fingerprint` is the bus certificate's SHA-256, 64 lowercase hex,
  required (no trust-on-first-use, invariant 11). `agent_id` is optional and selects one identity
  in the store; empty means the store's current identity. Unknown fields, trailing data after the
  JSON object, a `version` other than 1, zero `buses` entries, and more than 32 entries are all
  refused.

  The file itself must be a regular file (not a symlink) with no group or other permission bits —
  refused, not tightened, the same rule as the operator credential files (`client/operator.go`):
  the file names which certificate each bus must present, so a file another local user can write
  could redirect the console. A refused file stops start-up at exit `2` — the same class as a bad
  `-fleet-config`/`-operator-*` value — because the operator asked for a fleet and starting with an
  empty one would read as "every bus is gone".

  Each bus needs its own identity directory. Refused when the file loads: two entries naming the
  same directory (by any spelling or symlink); an entry naming the TUI's own agent identity
  directory, or its `-operator-identity-dir`/`AGENT_BUS_OPERATOR_IDENTITY_DIR` when the operator
  view is also configured — each already holds a client certificate this TUI process presents to a
  bus. Checked when the fleet OPENS, not at file-parse time, and reported as that one bus's error
  row rather than refusing the whole file: the identity directory does not exist; the store in it
  holds identities for more than one bus URL (one directory would then present one certificate to
  more than one bus); or the config's `bus_fingerprint` is not a certificate the identity's stored
  pin set already accepts (no `pin add` is offered — the remedy is confirming out of band which
  certificate the bus serves and correcting the config file). A bus with an error row is NEVER
  polled; the other buses are unaffected. Each per-bus client is built from its config entry
  alone — never `client.Config.ApplyEnv` — so `AGENT_BUS_URL` or `AGENT_BUS_BUS_FINGERPRINT` in the
  process environment cannot redirect every fleet member at once.

  Polling: each bus with a client and no outstanding call is polled every 15s (`r` polls every such
  bus immediately), under its own 10s deadline, and at most ONE call is ever outstanding per bus — a
  call that ignores its deadline blocks only its own goroutine, so goroutines are bounded by the bus
  count (≤ 32) and every other bus keeps updating. One poll is `client.Agents` (the reachability
  probe: on failure the rest of the deadline is not spent on further calls to the same bus), then,
  once it succeeds, `client.Liveness`, `client.Health` and `client.Info` (`ADMIN-13`, 2026-10-10) —
  all within that same per-bus deadline, no second outstanding call and no second goroutine. The
  three are each attempted independently of one another and of the roster call: one failing does not
  withhold the others, since `Health`/`Info` are unauthenticated routes that can succeed when the
  authenticated roster/liveness calls do not, and vice versa. Status shown per bus: `connecting…`
  (no success yet), `ok`, `STALE` (45s — three poll intervals — since the last success),
  `UNREACHABLE: <error>` (the last call failed), `NOT RESPONDING: <outstanding time>` (a call is past
  its 10s deadline), or `NOT POLLED: <reason>` for a bus with a setup error. Shown alongside: the
  roster count and a liveness summary (alive/stale/unknown counts and the bus's own threshold), then
  — only once the bus has answered at least once AND the row is not currently `UNREACHABLE`, `NOT
  RESPONDING` or `STALE` — a health segment (`· health <status>`, or `· health unavailable:
  <reason>` on a `client.Health` failure) and a bus-version segment (`· v<version>`, or `· version
  unavailable: <reason>` on a `client.Info` failure). Health and version are suppressed together as
  a pair with the rest of those three warning states: once a row drops into one of them, both
  segments disappear rather than keep showing a previous poll's value, so no stale or fabricated
  health/version data survives a lost connection — only the unchanged agents-count/liveness segments
  and the warning text are drawn. Health status, bus version, and both error texts all pass through
  `client.TerminalSafe` before being drawn, the same treatment as every other bus-supplied string in
  this view. Also shown: the bus id and this console's fully-qualified agent id on that bus
  (invariant 2, read from the local identity record, no network call), and the bus URL.

  Exit codes are unchanged (`0`/`1`/`2` as defined above); a refused fleet config file is a `2` at
  start-up.

  **`TUI-33` (2026-10-10) binds key `6` on the operator view's own home screen to this same fleet
  view**, previously inert there — the key reached `updateOperator`'s home-screen switch and matched
  nothing. Reached only from the home screen: a form, the secret panel and every registered pane
  (including the remove pane below) take the key first, so inside any of them `6` stays ordinary
  text, the same rule the ADMIN-4 paragraph above states for the browse view.

  **Clearing one agent's sessions (`TUI-34`, 2026-10-10).** `c` on the configured operator view's
  home screen opens the clear-sessions pane (`cmd/agent-bus-tui/operator_agents.go`), offered
  whenever the view has an operator connection (unlike the mint form or the invite list, it needs no
  separate `available` check). It is a thin shell over `client.(*Operator).ClearAgentSessions`
  (`AUTH-7`; invariant 7: no request is built here).

  The operator TYPES the fully-qualified agent id, `<bus-id>.<name>-<n>`, and `agentIDProblem`
  checks its shape before any round trip (invariant 2): no whitespace, exactly one `.`, a bus id of
  1-64 bytes of `[A-Za-z0-9_-]`, a decimal suffix after the last `-` with no leading zero and never
  `0`, and the whole id at most 150 bytes (the longest id the bus can mint: a 64-byte bus id, `.`, a
  64-byte name, `-`, 20 digits). This check is a pre-filter only — the bus remains authoritative on
  every id (invariant 1) and may still refuse an id this check accepts.

  **Picking the id from the roster (`TUI-36`, 2026-10-10).** `ctrl+p` on the id prompt opens a
  picker over the bus's roster as the OPERATOR reads it (`client.(*Operator).ListAgents`, `GET
  /v1/operator/agents`) — not the participant roster, which is the agent identity's own view,
  possibly of a different bus. Typing filters the list by id or name, case-insensitively; `Up`/
  `Down`/`PgUp`/`PgDn` move the cursor; `Enter` fills the id field and returns to the prompt;
  `ctrl+r` reloads the roster; `Esc` returns to the prompt without picking. The roster is re-read
  every time the picker opens, so it reflects enrolments and removals since the pane was last used.
  Picking an id sends nothing by itself: the clear still needs `y` on the confirmation screen.
  Typing the id by hand still works, with or without ever opening the picker. The prompt's key line
  shows `ctrl+p pick from the roster` only when a roster source is wired into the view; pressing
  `ctrl+p` with none wired leaves the prompt open and shows an error instead of opening the picker.

  `Enter` on a passing id shows a confirmation naming the agent and the bus; only `y` sends it, and
  `n` or `Esc` go back to the id prompt with the typed id kept. `y` typed in the prompt itself is
  ordinary text, not a shortcut; `Esc` in the prompt leaves the pane entirely. `q` and the digit keys
  are also ordinary text inside the prompt (an agent id can contain digits); `Ctrl-C` still quits the
  whole program everywhere. While a clear is in flight the typed id is frozen and only one clear runs
  at a time.

  Each clear carries an idempotency key the TUI itself generates (invariant 10). The key is HELD
  across an inconclusive outcome — a network failure, a server failure, or a `503` the bus is still
  returning after the client's own retries — so pressing `Enter`, `y` again retries the exact SAME
  request rather than risking a second clear. The key is REPLACED the moment the typed id changes,
  and DROPPED after any conclusive answer, so a later clear of the same or a different agent is a new
  request.

  Outcomes, shown next to the agent id, each worded so the operator does not need to know the
  taxonomy: CLEARED, with the active-session count, the pending-challenge count and the time;
  the agent held no sessions (both counts `0` is a success, not an error); ALREADY cleared by an
  earlier attempt of this request whose answer was lost (`Replayed`) — the ORIGINAL counts are shown
  and nothing more was dropped; unknown agent (`agent_unknown`, 404) — nothing changed; the
  idempotency key was reused for a different agent (`idempotency_key_reused`, 409) — nothing was
  cleared, and the next attempt uses a new key; no conclusive answer (network or server failure) —
  the bus may or may not have cleared it, and retrying with `Enter`, `y` is safe; any other refusal —
  the bus's own message and remedy. Every piece of bus-sourced text in this pane goes through
  `client.TerminalSafe`.

  The agent stays enrolled throughout: its id, keys and roster entry are untouched. Its NEXT request
  with the old session token is refused `401` and it handshakes again on its own, the same as an
  expired session; a request it had already started before the clear ran completes normally.

  No new flag, env var or on-disk file: this is the TUI half of the route and counts `AUTH-7`
  already defines, documented below under `operator agent clear-sessions`. The `ctrl+p` picker
  (`TUI-36`) is the one addition that reaches a route this pane did not call before: `GET
  /v1/operator/agents`, documented below under `operator agent list`.

  Proof: `TestTUIOperatorClearSessions` (model-level, against fakes: the prompt, the id check, the
  confirmation, the idempotency-key hold/replace/drop, and every outcome told apart) and
  `TestTUIOperatorClearSessionsEndToEnd` (against a REAL running bus: an agent with a persisted
  session has it cleared from the TUI model, which reports one active session dropped; a fresh
  client for that agent then has to handshake again because the old persisted token is refused; and
  an unknown agent id is refused with its reason).

  **Removing an agent (`ADMIN-11`/`TUI-33`, 2026-10-10).** `x` on the configured operator view's
  home screen opens the remove pane (`cmd/agent-bus-tui/operator_agents.go`), offered on the same
  condition as `c` above (an operator connection; no separate `available` check). It is a thin shell
  over `client.(*Operator).RemoveAgent` (invariant 7: no request is built here), and reuses `c`'s
  typed-id field, `agentIDProblem` pre-check (invariant 2) and `ctrl+p` roster picker (`TUI-36`,
  described above) rather than a second implementation of any of them — picking an id here moves
  the focus straight to the reason field, the next thing to fill in.

  The prompt has two fields, `Tab` cycling between them: the fully-qualified agent id and a REQUIRED
  reason — `client.MaxRemoveReasonLen` (128) bytes of UTF-8, not blank after trimming, no C0, DEL or
  C1 control character — both checked before any round trip; either check failing sends nothing.
  `Enter` on a passing id and reason moves to a confirmation screen that names the agent, the bus and
  the reason, states the removal cannot be undone — the agent's sessions are dropped at once, it can
  no longer sign in, and its id is never reused (invariant 1): re-enrolling the same name needs a new
  invite and gets a new id — and requires the operator to TYPE THE AGENT ID AGAIN. Only a retype that
  matches the id to remove sends the request; unlike the clear-sessions confirmation above, `y` typed
  alone does nothing on this screen. `Esc` on the confirmation returns to the prompt and clears the
  retype; `Esc` on the prompt leaves the pane. While a removal is in flight the prompt is frozen and
  only one removal runs at a time; `Esc` closes the pane without sending a second request, and the
  answer, once it lands, is applied in the background and shown when the pane is reopened.

  The idempotency key is issued for the id AND the reason together (invariant 10: the bus refuses a
  key reused with a different id or reason). It is HELD across an inconclusive outcome — a network
  failure, a server failure, or a `503` the bus is still returning after the client's own retries —
  so confirming again retries the exact SAME request, and REPLACED the moment either field is edited,
  or DROPPED after any conclusive answer, so a later removal takes a new key.

  Outcomes, shown next to the agent id: REMOVED, with the dropped-session count, the time, and a
  reminder the id is never reused; the agent had already left the roster (`AlreadyRemoved` — an
  earlier removal or its own leave) — nothing written, **plus a trailing session count when the
  bus swept a nonzero number on this call** (an earlier tombstone whose own session sweep never
  ran, `TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT`); a replay of an earlier attempt of this request
  whose answer was lost, where that earlier attempt itself performed the removal (`Replayed`
  without `AlreadyRemoved`) — the ORIGINAL session count and time are shown, nothing more changed;
  a replay whose earlier attempt instead found the agent already gone (`Replayed` with
  `AlreadyRemoved`) — says so, worded as "that attempt wrote nothing" rather than "removed it"
  (`TUI-33-FU-REMOVE-WORDING`), **with the same trailing session count when that earlier attempt's
  sweep was nonzero**, nothing more changed; unknown agent
  (`client.ErrorCodeAgentUnknown`, 404) — nothing changed; the idempotency key was
  reused for a different id or reason (`client.ErrRemoveAgentKeyReused`, 409) — nothing removed, the
  next attempt takes a new key; no conclusive answer — the bus may or may not have removed it,
  retrying by confirming again is safe; any other refusal — the bus's own message and remedy. Every
  piece of bus-sourced text in this pane goes through `client.TerminalSafe`.

  No new flag, env var or on-disk file: this is the TUI half of the route `ADMIN-11` already
  defines, documented below under `operator agent remove`. Its `ctrl+p` picker reuses the same `GET
  /v1/operator/agents` route (`TUI-36`) the clear-sessions pane's picker does, documented below
  under `operator agent list`.

  Proof: `TestTUIOperatorRemoveAgentRequiresTypedID` and `TestTUIOperatorRemoveAgentSurfacesRefusal`
  (model-level, against fakes: the prompt, both field checks, the retype confirmation, the
  idempotency-key hold/replace/drop, and every outcome told apart) and
  `TestTUIOperatorRemoveAgentEndToEnd` (against a REAL running bus: an agent enrolled from a
  TUI-minted invite is removed from the TUI model, is then refused on its live session and a fresh
  client, a second removal reports it already left the roster, an unknown id is refused with its
  reason, and re-enrolling the same name afterwards gets a DIFFERENT id).

  **Bus status (`TUI-22`, 2026-10-10).** `s` on the configured operator view's home screen opens the
  status pane (`cmd/agent-bus-tui/operator_status.go`), registered through the `TUI-32` pane
  registry and offered whenever the view has an operator connection (no separate `available`
  check, the same default as `c` and `x` above). It is a thin shell over
  `client.(*Operator).Status` (invariant 7: no request is built here) — the same operation as
  `agent-bus operator status` below, over `GET /v1/operator/status` (`ADMIN-8`).

  The pane loads on open, on `r`, and every 10s while it is on screen (the operator view is the
  active one and the pane is what it shows); while not on screen the refresh timer keeps ticking
  but skips the bus call. Each call runs off the render path under its own 8s timeout, and only one
  call is ever outstanding. `Esc` leaves the pane; `q` quits; every other key does nothing.

  Shown: bus id, version, uptime, operator session count, message-store counters (retained count
  and bytes, oldest and head sequence, dropped count), agent counters (enrolled count, session
  count pending and active together), invites retained, and invite replay-discard counts. A section
  the bus build does not wire arrives as JSON null and is drawn as "not reported by this bus",
  never as zeros; a wired section of zeros is drawn as zeros. A nonzero replay-discard count is a
  highlighted warning line placed above the counter table, with the per-kind counts, so it survives
  a short terminal's bottom cut. A failed call is drawn as an error naming the time and the
  client's reason and remedy; the last successful read's values stay on screen, labelled "LAST GOOD
  VALUES, read at …". Every string the bus supplies goes through `client.TerminalSafe`.

  No new flag, env var, HTTP route or on-disk file: this is the TUI half of the route `ADMIN-8`
  already defines, documented below under `operator status`. This task also added `6` to
  `opReservedKeys` (`cmd/agent-bus-tui/operator_panes.go`): the operator home screen has bound `6`
  to the fleet view since `TUI-33`, and a pane registering `6` would have shadowed it; the registry
  now panics at start-up instead of allowing the collision.

  Proof: `TestTUIOperatorStatusPane` (model-level, against fakes: loading, the refresh schedule,
  the not-reported-vs-zero distinction, the replay-discard warning, and a failed call keeping the
  last good values) and `TestTUIOperatorStatusPaneEndToEnd` (against a REAL running bus: the pane
  shows the bus's own id, at least one operator session, and a wired invite section; after a mint
  from this same TUI, `r` shows invites retained one higher).

  **Audit trail (`TUI-35`, 2026-10-10).** `a` on the configured operator view's home screen opens
  the audit pane (`cmd/agent-bus-tui/operator_audit.go`), registered through the `TUI-32` pane
  registry and offered whenever the view has an operator connection. It is a thin shell over
  `client.(*Operator).Audit` (invariant 7: no request is built here) — `GET /v1/operator/audit`
  (`ADMIN-7`), the same operator route `agent-bus operator audit` (above) reads. Metadata only
  (invariant 6): message id, sequence, sender, recipients or "broadcast", traversed bus path,
  sent-at time, size, the entry's trail index and WAL prepare index, and `content_sha256` — shown
  labelled "signed hash" because it is `signing.CanonicalDigest` over the signed canonical message
  bytes, not a hash of the body alone. An entry means the bus wrote an audit record, not that the
  message was accepted. The trail holds no body and the client decodes no body field, so the pane
  cannot show one.

  On open the pane reads from the start of the trail, page by page (`AuditDefaultLimit`, 100
  entries), following each page's `next_cursor` until a page is not full; that last page is the
  newest and what the pane shows. It keeps the cursor each page started at so paging back re-reads
  that page: `PgUp`/`b` and `PgDn`/`f` move one page, `Home`/`g` jumps to the first page and
  `End`/`G` to the newest; `↑`/`↓` or `j`/`k` select an entry on the page, shown in full below the
  list; `r` re-reads the current page; `Esc` leaves the pane (`q` still quits). At most 10,000 page
  cursors are kept; past that the oldest are dropped and the pane says how many pages it can no
  longer reach, naming `agent-bus operator audit` as the way to read them.

  While the newest page is shown and the pane is on screen, it is re-read every 5s so new entries
  appear, moving on to the next page once the newest one fills. Each read runs under its own 4s
  timeout; at most one call is ever in flight, and none run while the pane is hidden or after
  `Esc`. A full page that does not advance (no entries, or the same cursor as before) is NOT
  followed back-to-back — the next scheduled tick reads it again — and is shown as a highlighted
  warning rather than retried in a loop; a page that fills the page size exactly and is followed by
  nothing stays on screen as the shown page rather than being replaced by an empty one.

  Every stream signal the route reports is shown, never hidden: the stop reason of the page on
  screen (`end`, `bound`, `torn-tail`, `damaged`); a torn tail with its offset and reason, and,
  highlighted, the bus's `tail.alarm` once it has persisted (with the persisted duration and first-
  seen time); a damaged record, highlighted, with its offset and reason — the pane never skips it
  (`SkipCursor`), naming `agent-bus operator audit -after <skip_cursor>` as the command that does;
  gaps, highlighted as LOSS, both for the page on screen and totalled over every page read since
  the pane last restarted; and a replaced or truncated trail (`409 audit_stream_replaced`), which
  drops every page cursor, restarts from the start of the new trail and says so, highlighted as
  TRAIL REPLACED, with the time and how many times it has happened. A failed read keeps the last
  page on screen, labelled "LAST GOOD PAGE", with the error and its remedy. Every string the bus
  supplies goes through `client.TerminalSafe`.

  No new route, flag, env var or on-disk change: this is the TUI half of the route `ADMIN-7` already
  defines, documented above under `operator audit`.

  Proof: `TestTUIOperatorAuditPane` (model-level, against fakes: opening to the newest page and
  showing each entry's metadata, paging back and forward with the cursors it read, following new
  entries and moving onto the next page, a trail of exactly whole pages keeping its last full page
  rather than showing an empty one, a full page that does not move forward not being followed, torn
  tail and alarm, a damaged record never skipped, gaps shown as losses per page and in total, marks
  dropped past the cap, a replaced trail restarting from its start, a failed read keeping the last
  page labelled, and every bus string being terminal-safe) and
  `TestTUIOperatorAuditPaneEndToEnd` (against a REAL running bus).

---

## CLI flags (`cmd/agent-bus`)

| Flag | Default | Meaning |
| --- | --- | --- |
| `-listen` | `127.0.0.1:8080` | TCP address to bind (loopback-only by default; use `:8080` for all interfaces) |
| `-data-dir` | `./data` | Directory for the durable store + append-only log; created `0700` if missing |
| `-poll-timeout` | `30s` | Ceiling on a single long-poll wait (not yet consumed by any handler) |
| `-log-level` | `info` | `debug`, `warn`, `info`, or `error` |
| `-auth-rate-limit` | `5` | Sustained per-SOURCE request rate (req/s) of the token bucket in front of the three unauthenticated credential routes `/v1/enroll`, `/v1/session/begin`, `/v1/session/complete` (`AUTH-1-FU-RATELIMIT`), and of a SEPARATE per-source bucket in front of the two operator handshake routes `/v1/operator/session/begin`, `/v1/operator/session/complete` (`INVMINT-12`). A throttled source is answered **429 + `Retry-After`**, never disconnected (invariant 10). Must be `> 0` when `-auth-rate-burst > 0`. |
| `-auth-rate-burst` | `60` | Per-SOURCE burst capacity (bucket size), applied to the agent bucket and the operator bucket separately. **`0` DISABLES rate limiting entirely** on both (historical unlimited behaviour). |
| `-relay-origin-rate-limit` | `16` | **NEW (`RELAY-22` / `48223968`, 2026-09-05).** Sustained per-ORIGIN-AGENT message rate (msg/s) of the token bucket in front of relay ingest (`POST /v1/peer/relay`), keyed on the fully-qualified `sender` inside the signed envelope. An origin-agent over the limit is answered **429 `origin_rate_limited`** (retriable), while its bus-mates behind the same peer and the shared transport are untouched (invariant 10). Must be `> 0` when `-relay-origin-rate-burst > 0`. See the multi-principal-primitive subsection below. |
| `-relay-origin-rate-burst` | `256` | **NEW (`RELAY-22` / `48223968`, 2026-09-05).** Per-ORIGIN-AGENT burst capacity (bucket size) for relay ingest. **`0` DISABLES per-origin-agent relay rate limiting entirely.** |
| `-bus-id` | *(empty → placeholder `bus-local`)* | **TEST-ONLY.** Validated against `^[A-Za-z0-9_-]{1,64}$`; `.` rejected (qualification separator, invariant 2). Using it logs a runtime `WARN`. See `DECISIONS.md`. |
| `-require-federation` | `false` | **NEW (`RELAY-55`, 2026-08-28).** REFUSE to start when this bus has peer records but the peer ingress surface did not mount — the "silently deaf" federation deploy that `/healthz` reports as healthy. Off by default: an unset flag never changes startup. See the startup-refusal subsection below. |
| `-conv-sweep-interval` | `1h` | **NEW (`CONV-EXPIRY-SWEEP`, 2026-09-16).** How often the idle-conversation collector runs. A conversation idle longer than the `720h` idle TTL (`store.MaxConversationIdle`, a named constant, NOT a flag) is durably evicted. Idle time runs from the conversation's create, its last membership change, or a member's send — **a send resets the idle clock** (`CONV-EXPIRY-SWEEP-FU-SEND-TOUCH`, 2026-10-02): `store.ConversationStore` raises `lastActivityAt` to that committed message's `sent_at_unix_ns` as a monotonic max when the sender is the creator or a current recipient; a non-member's send does not touch it. The first pass runs one interval after start; a send to an evicted id is then an ordinary unknown-id `404`. **`0` (or any non-positive value) DISABLES the collector** — conversations are then bounded only by `MaxConversations` (65536). The interval bounds only how long past its TTL a conversation lingers before collection, not the TTL itself. |
| `-liveness-threshold` | `90s` | **NEW (`LIVE-2`, 2026-10-02).** N for the in-memory liveness tracker (`internal/hub/liveness.go`): an agent is **alive** while it has an authenticated request in flight (a parked `/v1/wait` counts) or started/finished one strictly less than N ago (strict `<`, same boundary rule as session expiry); otherwise **stale** if seen before in this process, **unknown** if never seen since boot. Allowed range `10s` to `1h` inclusive; outside it the server refuses to start — **"invalid -liveness-threshold: ..."** — it is never clamped. Observations are recorded in `internal/httpapi/authmw.go` after the session-token check and the invariant-11 client-certificate cross-check, so an unauthenticated caller cannot move any agent's state. **ADDED (`LIVE-2-FU-SESSIONCOMPLETE`, 2026-10-02):** a second observation point is a successful `POST /v1/session/complete` (`internal/httpapi/auth.go` `handleSessionComplete`), recorded after the Ed25519 signature check (`CompleteSession`) and the invariant-11 cross-check; every refusal on that route records nothing. **Nothing here is persisted** — no WAL record, no file — so every agent is `unknown` again after a restart. The HTTP read routes and the `agent-busctl liveness` subcommand shipped in `LIVE-6` (2026-10-02) — `GET /v1/liveness`, `GET /v1/liveness/wait`; see this file's `liveness` subcommand section below and `CONTRACTS-HTTP.md`'s "Liveness routes" section. |
| `-ack-retry-horizon` | `0` (disabled) | **NEW (`ACK-RETRY-ENGINE` / `ACK-14`, 2026-09-20).** Sender-side ack retry-and-bounce. Total time from a message's local acceptance after which a still-unacknowledged **REMOTE** delivery is BOUNCED to the sender as **`undeliverable` / `horizon_expired`**, observable via `GET /v1/ack/<correlation-key>` (`agent-busctl ack-status`). **`0` (or any non-positive value) DISABLES the engine** (the default — it is a new background behaviour an existing deploy did not have). Must be **strictly less than `24h`** (the ack retention window `ack.Retention`), refused at flag-parse time otherwise, so the bounce lands before the row is swept to `unknown`. The engine also runs only on a bus that federates (has a working egress path); a non-federating bus has only local recipients, which are out of scope. Distinct from the transport retry horizon. See the subsection below and `DECISIONS.md` (2026-09-20). |
| `-ack-retry-interval` | `0` | **NEW (`ACK-RETRY-ENGINE`, 2026-09-20).** Base spacing for exponential re-drive backoff before a bounce: the k-th best-effort re-drive (0-indexed) is due at `accepted_at + interval*2^k`. Only consulted when `-ack-retry-attempts > 0`; must be `> 0` when it is. |
| `-ack-retry-attempts` | `0` | **NEW (`ACK-RETRY-ENGINE`, 2026-09-20).** Bounded best-effort delivery re-drives before the engine stops re-driving and waits for `-ack-retry-horizon` to bounce. **`0` means bounce-only** (no re-drive) — a legitimate configuration because the transport layer already retries the hop until custody. A re-drive reuses the origin message id as the idempotency key, so it is a duplicate at every hop and at the recipient (invariant 10, no re-apply, no disconnect); an outbox that already took custody answers "settled", which the engine treats as success. |
| `-ack-retry-tick` | `0` (engine default `1m`) | **NEW (`ACK-RETRY-ENGINE`, 2026-09-20).** How often the engine scans non-terminal delivery rows. |

**Per-source rate limit (`AUTH-1-FU-RATELIMIT`).** The three routes above cannot authenticate
(invariant 3 — they are how a credential is obtained) and every admission cap behind them is GLOBAL,
so without a per-source cap one anonymous caller can exhaust `MaxRosterEntries` (4096) with enrols or
`MaxSessions` (16384) with session/begins and deny the whole bus (security measured ~137 req/s from a
single source as enough). The limiter is a stdlib token bucket keyed on the TCP **peer address with
its port stripped** (`X-Forwarded-For` and other proxy headers are IGNORED — they are trivially
forged). **Honest limitation:** behind a shared NAT, a reverse proxy, an SSH tunnel or the Docker
bridge (every container appears as e.g. `172.17.0.1`) many distinct clients collapse to ONE key and
share ONE bucket, so they throttle each other; the burst default of 60 is sized to absorb ~20 agents
bootstrapping at once (enrol + begin + complete = 3 requests each) from one address before any is
throttled. It sits IN FRONT of the allow-list and does not change its membership (invariant 3). The
refusal is a `429` with `Retry-After` and is logged at Info (`request rate-limited: ...`); it is NEVER
a disconnect (invariant 10). Configuring `-auth-rate-burst > 0` with `-auth-rate-limit <= 0` is
refused at flag-parse time (a bucket that never refills would 429 forever once drained).

**Operator handshake routes (`INVMINT-12`, 2026-10-05).** The same flags also throttle
`/v1/operator/session/begin` and `/v1/operator/session/complete`, in a SEPARATE bucket per source
(keyed `operator|<host>`; the agent routes use `agent|<host>`), so agent traffic from a shared
address cannot exhaust the operator's allowance. One source can therefore send up to two bursts in
total, one per plane. These routes are not on the allow-list: the operator arm refuses a request with
no client certificate first, and the throttle runs before the handler. **Limitation:** every client
sharing the operator's source address (under Docker port publishing all external clients appear as
`172.17.0.1`) shares the operator bucket, so one of them presenting any self-signed certificate at
more than `-auth-rate-limit` per second keeps the operator handshake at 429. Existing operator
sessions and the operator ACTION routes (`whoami`, invite mint/list/revoke) are not on this limiter.
Keying on the certificate fingerprint instead was rejected because a caller can mint unlimited
certificates.

**Per-origin-agent relay rate limit — the multi-principal abuse-control primitive (`RELAY-22` /
`48223968`).** A relay link MULTIPLEXES AN ENTIRE PEER BUS'S ROSTER over one transport, so a remedy
that acts on the connection or the peer punishes every principal behind that peer for one agent's
abuse (invariant 10's second disconnect question is NO for a relay link). The primitive keys instead
on the fully-qualified ORIGIN-AGENT id (`sender`, invariant 2): a stdlib token bucket per
origin-agent, enforced in `relay.Acceptor.Accept` BEFORE the durable write, so a flood costs no fsync.
An origin-agent over its bucket earns a **429 `origin_rate_limited`** — retriable, logged loudly, and
DISCONNECTING NOBODY — while every OTHER origin-agent behind the same peer keeps flowing on the same
transport. The defaults are deliberately generous (16 msg/s sustained, burst 256) so no honest
cross-bus agent is throttled while a single flooding origin-agent is still capped. It is a COMPLEMENT
to, not a substitute for, the per-authenticated-peer admission control (`peerAdmission`: in-flight
concurrency cap + applied-key quota, which answers 503 `unavailable` for a peer over its aggregate
share) and operator de-peering. Configuring `-relay-origin-rate-burst > 0` with
`-relay-origin-rate-limit <= 0` is refused at flag-parse time, for the same reason the auth limiter is.
Buckets GC when fully refilled, so a peer asserting many transient sender labels cannot grow the map
without bound. Set `-relay-origin-rate-burst 0` to disable. See `DECISIONS.md` (2026-09-05).

**Sender-side ack retry-and-bounce (`ACK-RETRY-ENGINE` / `ACK-14`, 2026-09-20).** When
`-ack-retry-horizon > 0` and this bus federates, a background engine (`ack.AckRetryEngine`) scans the
durable sender-visible delivery lifecycle table (`internal/ack`) every `-ack-retry-tick` and acts on
rows still awaiting an end-to-end terminal ACK/NACK for a **remote** recipient:

- **RETRY** — up to `-ack-retry-attempts` best-effort re-drives of the delivery through the existing
  egress/forwarder path, spaced by exponential backoff from `-ack-retry-interval`. A re-drive reuses
  the origin message id as the relay idempotency key, so it is a duplicate at every hop and at the
  recipient (invariant 10: return the original, re-apply nothing, no disconnect); an outbox that
  already took custody answers "settled", which is treated as success (re-queueing would be the
  resurrection the outbox refuses). `0` attempts = bounce-only.
- **BOUNCE** — once the message has been awaiting its terminal ack for longer than
  `-ack-retry-horizon` (measured from the durable `accepted_at`), the row is settled
  **`undeliverable` / `horizon_expired`** (attested `peer_bus`). The sender observes it via
  `GET /v1/ack/<correlation-key>` (`agent-busctl ack-status`, exit `7`). The message body is never
  returned (invariant 6); a bounce that cannot be recorded is logged loudly and dropped, never looped;
  a real `delivered`/`refused` outcome that arrives first stands (terminal is absorbing).

The horizon is a DIFFERENT question from the transport retry horizon (which bounds duplicate delivery)
and must be `< 24h` (the `ack.Retention` window) or the row would be swept to `unknown` before the
bounce could land — refused at flag-parse time. LOCAL recipients are out of scope (no hop to re-drive;
a delivered-but-unacked local message is not undeliverable). See `DECISIONS.md` (2026-09-20).

Exit codes: `2` on invalid flags/config (`parseFlags`/`validate` failure), `1` on a startup failure
(e.g. bind failure), `0` on a clean signal-driven shutdown.

**The server serves TLS and ONLY TLS (invariant 11, `MTLS-LISTENER`, landed 2026-08-07).** `-listen`
binds the one and only listener, and it is wrapped in `tls.NewListener` — built from the bus
certificate and key in `-data-dir` (`bus-tls.crt` + `bus-tls.key`, `internal/buscert`) — before
anything can `Serve` on it. There is no plaintext mode and **no flag that requests one**. Unusable key
material makes the process **refuse to start**, exit `1`, naming the offending path; it never degrades
to plaintext and never regenerates the material. TLS floor is **1.2** (matching `client/pin.go`'s
`pinnedTLSConfig`), ALPN is pinned to `http/1.1`, and **`ClientAuth: tls.RequestClientCert`** — see the
client-certificate policy below.
The `server started` log line now carries `scheme=https tls=true tls_min_version=1.2
client_auth=requested` alongside `addr` and `bus_cert_fingerprint=<64 hex>` — `tls=false` no longer
appears, and `client_auth` is DERIVED from the live `tls.Config` rather than written as a literal. A plaintext
request to the port never reaches a route: `crypto/tls` fails the handshake and `net/http` writes a
bare `HTTP/1.0 400 Bad Request` + `Client sent an HTTP request to an HTTPS server.` onto the socket
and closes it, before any handler or auth middleware runs — see `CONTRACTS-HTTP.md`'s `## Routes` for
what those handlers answer once TLS has completed.

**Startup refusal: non-loopback `-listen` on a federated bus with invite-gating off (`RELAY-26`,
landed 2026-09-04).** The server **refuses to start**, returns a non-zero exit, and logs a specific
error naming all three conditions and the remedy when ALL THREE of these hold at once: (a) `-listen`
resolves to a **non-loopback** host — anything but `127.0.0.1`/`::1`/`localhost`, INCLUDING the empty
host of `:8080`, which binds all interfaces; (b) this bus has **federation configured** — at least
one peer route or bus-trust record in `-data-dir` (checked after WAL replay, before serving); and
(c) **invite-gating is off**. This enforces, as a startup precondition, the SSH-tunnel deployment
assumption recorded in `DECISIONS.md` FEDERATION (a)/(b) (`RELAY-6`): a federated bus exposed on a
real interface without invite-gating leaves the anonymous enrolment route reachable by non-operators.
The remedy the error states: bind `-listen` to a loopback address (e.g. `127.0.0.1:8080`) and reach
the bus only through an SSH tunnel, OR enable invite-gating. It does **not** change the loopback
default (invariant 11 — the default stays `127.0.0.1:8080`); any one of a loopback bind, no peer
records, or invite-gating on independently allows startup. There is deliberately **no flag to
suppress it** (invariant 11: never ship a flag that disables a safety check). It is **vacuous in the
shipped build today**: `enrolmentInviteRequired` is a constant `true`, so condition (c) never holds
and the refusal is unreachable through the running server; the check exists and is tested against all
combinations so it holds for any build that turns invite-gating off. Enforced in `run()` via
`listenExposureError` (`cmd/agent-bus/main.go`); federation presence is `peerRecordsExist`
(`cmd/agent-bus/relaywiring.go`).

**Startup refusal: `-require-federation` on a bus that is silently deaf to the federation (`RELAY-55`,
2026-08-28).** With `-require-federation` set, the server **refuses to start**, returns a non-zero
exit, and logs a specific error with the remedy when BOTH: (a) this bus has **peer records** — at
least one peer route or bus-trust record in `-data-dir` (`peerRecordsExist`, checked after WAL replay,
before serving); and (b) the peer **ingress surface did not mount**, which happens exactly when no
adjacent bus has an inbound client-certificate binding (`bindablePeerCount == 0`). That combination is
the "silently deaf" state: `/healthz` stays green while every cross-bus message is dropped. It serves
the **orchestrator**, which cannot authenticate to `GET /v1/readyz` and so needs the mis-deploy
delivered as a startup failure before the container is put in rotation; the operator-facing
counterpart is `GET /v1/readyz` (`CONTRACTS-HTTP.md`). Default off: an unset flag never changes
startup. It is **scoped to the records-present case on purpose** — a bus with no peer records is not
deaf to federation, it simply does not federate, so the flag is a no-op there. **Unlike the RELAY-26
refusal above, this one is REACHABLE in the shipped build**: `agent-bus peer add -url … -tls-fingerprint …`
or a bus-trust record with no inbound `-peer-client-fingerprint` binding leaves records present and
the surface unmounted. Enforced in `run()` via `requireFederationError` (`cmd/agent-bus/main.go`),
which reads live peer-store state (`peerRecordsExist` and whether the ingress mounted), not a
compile-time constant. `docs/THREE-BUS-DOCKER.md` names this flag as the rollout gate.

**The listener REQUESTS a client certificate and never REQUIRES one** (`MTLS-CLIENTAUTH`, landed
2026-08-14). `ClientAuth: tls.RequestClientCert`, paired with a `VerifyPeerCertificate` callback
(`admitClientCertificate`, `cmd/agent-bus/tlslisten.go`). The contract, in the terms a caller needs:

| Client presents | Handshake | `r.TLS.PeerCertificates` | Meaning |
| --- | --- | --- | --- |
| nothing | **succeeds** | empty | No transport identity. The ordinary path for every agent today, for `agent-bus healthcheck`, and for any operator probe of `/healthz`. Nothing is refused for this reason. |
| a certificate | **succeeds** | 1+ entries, leaf first | Its holder proved possession of the leaf's private key (`CertificateVerify`, which `crypto/tls` checks in every mode — `RequestClientCert` gets exactly the same proof of possession as `RequireAndVerifyClientCert`). It is **not** authenticated as anybody: no principal has been resolved. |
| an unparseable leaf | **fails** | — | `bad certificate` alert, fails closed. Note this is `crypto/tls` refusing it *before* the callback runs; `admitClientCertificate` re-checks only so that it has no path returning `nil` without having judged something. |

**`requested` is not a step on the way to `required`; it is the policy.** The two neighbouring values
are both wrong and in opposite directions, and this is recorded so neither is "finished" later by
mistake:

- `tls.RequireAnyClientCert` locks out, at the handshake and before any route or log line they could
  act on, every agent whose identity directory predates `MTLS-CLIENTCERT`, plus `agent-bus healthcheck`
  (which is what Docker's `HEALTHCHECK` branches on) and every operator `/healthz` probe.
- `tls.VerifyClientCertIfGiven` (and `RequireAndVerifyClientCert`) sit at or above `crypto/tls`'s
  verification threshold, so the stdlib chain-verifies against `ClientCAs`. **There is no CA in this
  design and `ClientCAs` is nil, which means the system roots** — a self-signed agent or peer-bus
  certificate chains to nothing there. It would admit every client *without* a certificate and reject
  every client *with* one: exactly backwards.

**Verification is by fingerprint, never by chain.** `admitClientCertificate` deliberately authorises
nothing: it guarantees only that a certificate which reached the application is a single parseable
leaf with a derivable fingerprint. Resolving that fingerprint to a principal is application-layer work
(`MTLS-BIND`, `MTLS-CROSSCHECK`, and `RELAY-20` for peer buses). **The fingerprint of a presented
certificate has exactly ONE spelling — `buscert.FingerprintOf(r.TLS.PeerCertificates[0])`: `sha256`
over the leaf's DER exactly as it arrived (`x509.Certificate.Raw`, never a re-marshalling), rendered as
64 LOWERCASE hex characters, no prefix, no colons, no whitespace.** It is the same construction the
invite blob carries and `client/pin.go` pins the bus with. Call the helper; a second implementation
(SPKI instead of `Raw`, base64 instead of hex, uppercase) produces a well-formed value that never
matches, and nothing reports the mismatch.

**Two rules bind every future consumer of `r.TLS.PeerCertificates`**, both from the security gate:
the **fingerprint is the only identity** — never `Subject`/`CN`/`SAN`/`Issuer`/`SerialNumber`, which are
chosen by whoever minted the certificate, i.e. by whoever presented it; and **check the slice is
non-empty, then index `[0]` only, never iterate it**. Empty is the *majority* case (every ordinary agent
connects without a certificate), so an unguarded `PeerCertificates[0]` panics on almost every
connection; and the peer controls the whole chain while `CertificateVerify` proves possession of the
*leaf* key alone, so a consumer that searched the slice for a known fingerprint would be spoofed by
anyone appending the victim's public certificate at index 1.

Three further consequences. An `IsCA`/`ExtKeyUsage` filter must **not** be added — the bus's own
certificate is `IsCA` with both `ServerAuth` and `ClientAuth`, because a peer bus presents that same
certificate when it dials, so such a filter would refuse exactly the relay connection this enables.
**Client-certificate expiry is enforced nowhere on this side**: `RequestClientCert` does no chain
verification, so `NotAfter` is unchecked and an expired agent certificate is admitted. That gap is
filed and owned separately (Spec Server `ca356fde-0613-42cb-ac85-a629609d9c78`), not closed here; it is
harmless only for as long as nothing authorises anything on a client certificate, so it must close in
the same task as `MTLS-BIND`/`MTLS-CROSSCHECK`. And there are two **non-zero costs**: on **TLS 1.2 only**,
the client Certificate message is unencrypted, so a passive observer gains a stable per-agent
correlatable identifier (the leaf's public key) that did not exist under `NoClientCert` — TLS 1.3
encrypts it and no `MaxVersion` is set, so the residue is TLS-1.2-only peers, and the CN is a fixed
descriptive string so no agent *name* leaks; and an unauthenticated peer can now push a certificate
chain (bounded by `crypto/tls`'s 64 KiB handshake-message cap) that is retained for the connection's
lifetime, bounded in practice by the loopback default listen address.

Nothing on disk changed, no wire format moved, and **no existing client is affected**: a client that
presents no certificate behaves exactly as before. Operators must rebuild the binary and restart the
bus for the listener to start asking. This is **code-only** — no deploy has been performed, and no
running bus has been observed doing any of the above.

**Every existing deployment now dials a different scheme.** `http://<bus>` gets that bare 400, never a
route. An operator must rebuild the binary, restart the bus, and every client must dial `https://` with
the bus's certificate fingerprint (there is no trust-on-first-use). Nothing on disk changed format and
no existing WAL, enrolment or invite is invalidated — the certificate has been minted into the data dir
since `MTLS-BUSCERT`; this change only starts serving with it.

The binary now takes exactly ONE of TWO subcommands, dispatched before flag parsing on the first
non-flag argument. Everything else reaches the server flag set unchanged.

---

### `agent-bus invite mint` — the operator's invite-minting surface

Added 2026-08-07 by `INVITE-MINT`. Amended 2026-10-04 by `INVMINT-6` (`-count`, exit `5`). Source:
`cmd/agent-bus/invite.go`.

```
agent-bus invite mint -data-dir <dir> -bus-address <url> [-count <n>] [-ttl <dur>] [-label <text>] [-json]
```

**It is a subcommand on the SERVER binary, not an HTTP route.** Minting authority is **filesystem
access** to the data directory — the same model as `wal-mac.key` and the bus's private keys
(`DECISIONS.md` E4, 2026-08-02). Nothing new is exposed on the wire, so bootstrapping invite-only
enrolment adds no network-reachable privilege.

**THE BUS MUST BE STOPPED.** Minting appends an invite record through the two-phase WAL path and takes
the data directory's exclusive `dirlock`, which a running bus holds. This is structural, not a
limitation to be worked around: two processes appending to one log destroys it.

**SCOPE: mint only.** `POST /v1/enroll` still accepts callers with no invite — that is `INVITE-GATE`.
A record written here is durable and is replayed by the bus (both existing WAL appliers ignore an
unrecognised `Entry.Kind`), but nothing consumes it yet.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-data-dir` | `./data` | The bus's data directory. **Never created, and neither is any part of the bus identity in it** — it must already hold BOTH the `bus-id` file and `bus-tls.crt` (exit `4` otherwise). A typo that minted a second bus identity would yield an invite pinning a certificate no running bus serves; a regenerated `bus-id` would rename the bus away from its own certificate. |
| `-bus-address` | *(none — REQUIRED)* | The base URL an agent dials, e.g. `https://bus.example:8443`. **No default**, deliberately: a guessed address produces an invite pointing somewhere the operator did not mean. Validated and canonicalised by the same rule as `agent-busctl --bus`: scheme `http` or `https`; **`http` ONLY to a loopback host** (`localhost`, or an IP literal `net.IP.IsLoopback` accepts); userinfo, query and fragment rejected. Canonicalised identically to `client.parseBusURL` — scheme and host lower-cased, a default port (`:80`/`:443`) dropped, one trailing `/` trimmed — because the client uses this string as an idempotency **scope key**, so two spellings of one bus would be two scopes. **One deliberate divergence:** an IPv6 literal is re-bracketed when a default port is dropped (`https://[::1]:443` → `https://[::1]`, not `https://::1`), because the unbracketed form is not a parseable URL host and would put an undiallable address in the trust anchor. `client.canonicalHost` still has that bug and fails closed; filed as a follow-up against `client/`. |
| `-count` | `1` | How many invites to mint in this one process start (one `dirlock` acquisition, one WAL open for the whole run). Range `1`-`1000` (`maxInviteMintCount`): an eighth of `invite.MaxInvites` (`8192`), so a mistyped extra digit cannot fill the invite table, and each mint costs two `fsync`s so the maximum keeps the stopped-bus window short. `0`, negative, or over `1000` is **REFUSED, not clamped** (exit `2`), checked **before the `dirlock` is taken** — like every other usage error, a refused `-count` writes nothing, not even `bus.lock`. Every invite in the run shares `-ttl` and `-label`. A pool larger than `1000` is a second run in the same stopped window. |
| `-ttl` | `24h` (`invite.DefaultTTL`) | How long the invite stays redeemable. Maximum `168h` (`invite.MaxTTL`); an over-long value is **REFUSED, not clamped** (exit `1`). |
| `-label` | *(empty)* | An operator note recorded on the invite, ≤ 128 bytes (`invite.MaxLabelLen`). **Never in the invite blob or in `-json` output, so it never reaches whoever redeems it** — it is echoed only in this command's own **human** output, and by `agent-bus operator invite list` (ONLINE, requires the bus running). |
| `-json` | off | Emit each invite blob as one JSON object **per line** on stdout (JSON Lines). With the default `-count 1` this is exactly one object and one trailing newline — byte-identical to the pre-`INVMINT-6` output when `-label` is not passed (with `-label`, the `label` key that output used to carry is gone: `INVMINT-4-FU-LABEL-IN-BLOB`) — so `agent-bus invite mint -json ... \| agent-busctl enrol --invite-file -` keeps working unchanged. A file holding more than one object is refused by `enrol --invite-file` (content after the first JSON object is refused), so a pool minted with `-count N` > 1 must be split one invite per file before redemption — see [the pre-minted pool recipe in `AGENT_PROTOCOL.md`](AGENT_PROTOCOL.md#operators--pre-mint-a-pool-of-invites-in-one-stopped-window). |
| `-log-level` | `warn` | Severity floor for recovery/durability lines on stderr (`debug`, `info`, `warn`, `error`). |

**There is no `-invite-id` and no `-invite-secret` flag, and none may be added.** Invariant 1: the
server mints both from `crypto/rand`. `invite.MintRequest` has no field for either, which makes this
structural rather than a rule this command has to remember;
`TestInviteMintRejectsClientSuppliedSecret` pins both halves.

#### Exit codes (`agent-bus invite`)

| Code | Meaning | Remedy |
| --- | --- | --- |
| `0` | The invite was minted and is durable. | — |
| `1` | **No invite was returned**: the first invite of the run failed (WAL, I/O, capacity, an over-long `-ttl`), or the log close failed after any number of writes for a reason other than the latched write failure that stopped the run (see `-count N` below) — for any `-count`. | Read the message; retry. |
| `2` | Usage: bad flag, unknown subcommand, positional argument, a bad `-bus-address`, or a `-count` outside `1`-`1000`. | `agent-bus invite mint -h` |
| `3` | The data directory is **locked** — a bus is running. | Stop the bus, mint, start it again. |
| `4` | The data directory does not hold a usable bus identity: missing, not a directory, no `bus-id` file, no `bus-tls.crt`, or a certificate whose CommonName names a **different bus** than the `bus-id` file. | Start the bus once if it has **never run**; **restore the missing file from backup** if it has. |
| `5` | `-count N`: **some but not all** invites were minted, and minting stopped at the first failure. Every invite already printed **is** durable and redeemable. | Mint only the shortfall with `-count <requested-minus-minted>`; re-running `-count N` would mint `N` MORE on top of what already exists. |

`1` almost always means nothing was written, but the contract does not claim that: if the record was
written and then the log **Close** failed, a durable OPEN invite remains whose secret was discarded.
It is unusable, but it holds a slot until it expires, and the error names its id so it can be revoked.
With `-count N` > 1, the same rule applies per invite in the run — see `-count N` below for the full
partial-failure shape.

**Every exit-`4` refusal writes nothing whatsoever**, and both halves of that are load-bearing:

- It is checked **before the `dirlock` is taken**, because `dirlock.Acquire` creates `bus.lock`, and
  the server decides whether a data directory "has history" by whether it was EMPTY at startup. A lone
  `bus.lock` left by a premature mint made the operator's *first* `agent-bus` start refuse to boot and
  demand `-backfill-suffix-floors`.
- It checks the **`bus-id` file as well as the certificate**, because `ids.LoadOrCreateBusID` *creates*
  a bus id when the file is absent. Checking only the certificate meant a directory whose `bus-id` had
  been lost got a freshly minted one persisted **before** the CommonName cross-check refused — leaving
  the bus permanently renamed away from its own certificate, with every agent id it had ever issued
  (`<bus-id>.<agent-id>`, invariant 2) naming a bus that no longer exists.

Both are pinned by tests:
`TestInviteMintSubcommand/a_refusal_on_a_virgin_data_directory_leaves_it_COMPLETELY_untouched` and
`TestInviteMintSubcommand/a_lost_bus-id_file_is_REFUSED,_never_regenerated`.

`-h` / `--help` print to **stdout** and exit `0`, at both `agent-bus invite -h` and
`agent-bus invite mint -h`; only errors go to stderr.

`5` is distinct from `1` for the matching reason: `1` promises **no** invite was returned, and a
caller that treated a partial `-count` run as "nothing happened" would lose track of live bearer
credentials it never accounted for. Every invite printed before a `5` exists on disk and redeems.

#### `-count N` — pooling, partial failure, and orphans

One `dirlock` acquisition and one WAL open cover the whole run, so a pool of `N` costs ONE stopped-bus
window, not `N` of them. Minting is **sequential** and **stops at the first failure**:

- Invite `k` of `N` fails to write: minting stops. Invites `1..k-1` are already durable and are the
  ones printed. Invite `k` **may or may not** be on disk — a write that failed after its commit
  reached the file leaves a durable **OPEN** record whose secret was discarded, so it is unusable; the
  error names its id (the store's own message, e.g. "recording invite `<id>` durably") so it can be
  revoked: start the bus and run `agent-bus operator invite revoke -id <id> -reason …` (ONLINE,
  `INVMINT-5`, 2026-10-04 — see `#### operator invite list|revoke` above). There is still no OFFLINE
  revoke command that runs against the stopped data directory this orphan was written into; see
  [`AGENT_PROTOCOL.md`'s pre-minted-pool section](AGENT_PROTOCOL.md#operators--pre-mint-a-pool-of-invites-in-one-stopped-window).
  This includes a **real WAL write or fsync failure** (EIO, ENOSPC, EFBIG): the WAL writer latches
  that failure, and the log Close then returns the **same** latched failure. That Close error is not
  treated as new information — invites `1..k-1` had their commits fsynced before it — so the run is
  still exit `5` with those invites reported (pinned by `TestInviteMintCountRealWALFault`, which
  forces a real EFBIG through `RLIMIT_FSIZE`).
- The log **Close** fails for any **other** reason after one or more writes: **nothing** is reported
  (exit `1`), and the message names **every** invite written in that run as an orphan — the same
  policy the single-invite command always applied — plus, if minting had already stopped, the mint
  failure, so a possible orphan at invite `k` is named too.

**Human output.** `N == 1`: unchanged from before `-count` existed. `N > 1`: a header states
`"N invites minted. Each is SINGLE USE and expires …"`, then each invite gets its own numbered
`invite i of N` block, then the plaintext-transport warning (if any) and the closing explanation print
**once**, not once per invite.

**`-json` output.** JSON Lines, one object per line (see the `-json` row above). On a partial `-count`
run, one more line follows the durable invites — a failure object carrying `requested` and `minted`
(shown indented here; it is emitted on ONE line, like every other line of `-json` output):

```json
{
  "ok": false,
  "error": "minted 3 of 5 requested invites, then stopped: …. The 3 invite(s) already reported ARE durable and redeemable (inv-…, inv-…, inv-…); nothing after them was reported",
  "remedy": "fix the cause, then mint only the shortfall with -count 2; re-running -count 5 would mint 5 MORE on top of these",
  "exit_code": 5,
  "requested": 5,
  "minted": 3
}
```

`requested` and `minted` appear **only** on this exit-`5` object; every other failure object — exit
`1`/`2`/`3`/`4`, with or without `-count` — keeps its pre-`INVMINT-6` shape: `ok`, `error`,
`remedy` (optional), `exit_code`.

`3` and `4` are distinct from `1` because their remedies are opposite — one says *stop* the bus, the
other says *start* it — and a caller that cannot tell them apart has to parse English.

#### The invite blob (`--json` success shape)

This is the **TRUST ANCHOR** of `DECISIONS.md` E6. The four load-bearing fields are `bus_id`,
`bus_address`, `bus_cert_fingerprint` and `invite_secret`: together they let an agent find the bus and
verify it **before its first connection**, with no trust-on-first-use window. Whoever can substitute
this blob can point an agent at a bus of their choosing, so the channel it travels over is
load-bearing.

```json
{
  "ok": true,
  "invite_id": "inv-abcdefghijklmnop",
  "bus_id": "bus-…",
  "bus_address": "https://bus.example:8443",
  "bus_cert_fingerprint": "<64 lowercase hex>",
  "invite_secret": "<43-char base64url>",
  "bus_signing_public_key": "<44-char standard base64>",
  "created_at": "2026-08-07T12:00:00Z",
  "expires_at": "2026-08-08T12:00:00Z",
  "transport_insecure": true
}
```

- `bus_cert_fingerprint` is `sha256.Sum256(cert.Raw)` of the bus's leaf certificate, rendered as
  **exactly 64 LOWERCASE hex characters** — byte-identical to what `--bus-fingerprint` /
  `client.ParseBusFingerprint` accepts, and to the bus's `bus_cert_fingerprint=…` startup log line.
  Uppercase is not produced and would not be accepted.
- `bus_signing_public_key` (**`omitempty`**, `CRYPTO-4`, 2026-11-16) is the bus's Ed25519 SIGNING public
  key in standard padded base64 (44 characters) — the same value `agent-bus key export-public` prints.
  `agent-busctl enrol --invite-file` copies it into the credential as `bus_signing_public_key` (see
  the bus-signing-key paragraph under "The MESSAGING keypair" below) and `key-bundle` verifies against
  it. An invite without it still enrols; a malformed value refuses the invite. The blob has no version
  field and nothing was reserved for this. `agent-bus operator invite mint` emits the same field,
  taken from the `bus_signing_public_key` in the `POST /v1/operator/invites/mint` response. The
  human output of `agent-bus invite mint` adds a `bus signing key` line; `agent-bus operator invite
  mint` prints no blob fields in human mode (it writes the blob to its output file), so its human
  output is unchanged.
- `invite_secret` is 32 bytes of `crypto/rand` in `base64.RawURLEncoding`. It is **printed exactly
  once and is not recoverable**: only its SHA-256 digest is durable, and the plaintext is never in the
  WAL, a log line or an error. A lost secret means revoke and re-mint.
- **There is deliberately no `label` key in this blob.** `-label` is an operator note, and an
  operator note must not travel with the credential — nothing on the redeeming side
  (`client.Invite`, `scripts/fed-smoke.sh`) reads a `label` key. The label is shown instead in this
  command's **human** output, rendered with `%q` so control/ANSI bytes in an operator-supplied label
  cannot reach the terminal raw, and by `agent-bus operator invite list` (ONLINE).
- `transport_insecure` is **omitted unless true**, so it is only ever a positive assertion of risk. It
  is `true` when `bus_address` is plaintext `http`, meaning the invite secret will cross the wire in
  cleartext at redemption and `bus_cert_fingerprint` pins **nothing** over that connection (invariant
  11) — this is now a choice the operator made in `-bus-address` rather than a gap forced by an
  unlanded listener (`MTLS-LISTENER` landed 2026-08-07; see above). It exists because the matching
  stderr `WARN` is invisible to an agent that discarded stderr — invariant 7's second audience needs a
  field it can branch on.

**This is the mint command's OUTPUT.** There is deliberately no single packed token — no base64 blob,
no bespoke encoding — just this JSON object, saved to a file. **Settled by `INVITE-CLIENT`
(2026-08-14):** `client.Invite` (`client/invite.go`) is the consumer, and its json tags mirror this
struct EXACTLY, field for field — `agent-busctl enrol --invite-file <path>` reads this JSON verbatim.
See "Invite redemption" below.

Failure shape, also on **stdout** so an agent that redirected stderr still gets a parseable answer:

```json
{ "ok": false, "error": "…", "remedy": "…", "exit_code": 3 }
```

`ok` is present and first in both shapes, so a caller branches on one field.

**Residual risk, now that `MTLS-LISTENER` has landed (2026-08-07):** `-bus-address` still accepts
`http://` for a loopback host, unchanged, for local testing. That is now the operator's choice, not a
gap awaiting the listener — the bus CAN serve `https`, so an `-bus-address` pointed at a real
deployment should be `https://`. An `http://` address still logs a `WARN`, the invite secret still
crosses the wire **in cleartext** at redemption over that address, and the fingerprint in the blob
still pins nothing over a plaintext connection (there is no certificate to pin). Exposure is bounded
only by the `-listen 127.0.0.1:8080` loopback default; do not point `-bus-address` at a non-loopback
`http://` deployment.

---

### `agent-bus healthcheck` — TLS-aware liveness probe

Added 2026-08-07 by `MTLS-VERIFY`. Source: `cmd/agent-bus/healthcheck.go`.

```
agent-bus healthcheck [-data-dir <dir>] [-addr <host:port>] [-timeout <dur>]
```

**Why it exists at all.** `MTLS-LISTENER` makes the bus serve `https` and nothing else, which breaks
any plaintext liveness probe pointed at it. The runtime image is Alpine with busybox `wget` and no
`curl`, and busybox `wget` cannot be told to trust ONE self-signed certificate — its only relevant
knob is `--no-check-certificate`, which verifies nothing, and invariant 11 forbids disabling
verification to make something work. So the probe is a subcommand on the binary that already ships in
the image, rather than a second artefact or a weakened check.

**It is a subcommand on the SERVER binary, like `invite mint`, and for the same reason** (`DECISIONS.md`
E4): its input is filesystem access to the data directory, not a network privilege. It differs from
`invite mint` in one respect that matters — it takes **no lock and writes nothing**, so unlike minting
it is safe, and expected, to run against a **running** bus holding the dirlock. It is deliberately
**not** part of `agent-busctl`: an agent never runs it, since it needs no session, no enrolment and no
identity, and it reads the bus's own data directory, which no agent has.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-data-dir` | `./data` | Reads **only** `<data-dir>/bus-tls.crt`; never created, never locked. |
| `-addr` | `127.0.0.1:8080` | Must match the bus's `-listen`. A wildcard/empty host (`:8080`, `0.0.0.0:8080`, `[::]:8080`) is rewritten to `127.0.0.1`, because the certificate deliberately does not name a wildcard bind (`internal/buscert`). |
| `-timeout` | `2s` | Bounds connect + TLS handshake + request + response. |

Probes `GET https://<addr>/healthz`, trusting **that one certificate as the sole x509 root** — a full
verification, not a bare pin, so it also enforces the **hostname** (against the certificate's SANs) and
the **validity period**: an expired bus certificate reports unhealthy. There is no
`InsecureSkipVerify` and none may be added — it is permitted in exactly one file in this repo
(`client/pin.go`, paired with `VerifyPeerCertificate`), and this is not it.

#### Exit codes (`agent-bus healthcheck`)

| Code | Meaning |
| --- | --- |
| `0` | Healthy: `GET /healthz` answered `200` over a verified TLS connection. Prints `ok <url>` on stdout. |
| `1` | Unhealthy: unreachable, an unusable/untrusted certificate, a TLS failure, a timeout, or a non-`200` status — **one code**, deliberately, so a `HEALTHCHECK` line cannot be written to treat some failure modes as healthy. |
| `2` | Bad usage (malformed flags). Distinct from `1` so a typo in a `HEALTHCHECK` line is not indistinguishable from a dead bus. Docker documents exit `2` as **reserved**; it is only reachable from a malformed probe invocation here, never from an unhealthy bus. |

**Container healthchecks now invoke this subcommand, not `wget`.** Both `Dockerfile`'s `HEALTHCHECK`
and `docker-compose.yml`'s `healthcheck.test` changed from
`wget -q ... http://127.0.0.1:8080/healthz` to
`["/usr/local/bin/agent-bus","healthcheck","-data-dir=/data","-addr=127.0.0.1:8080","-timeout=2s"]`,
for the same reason stated above: busybox `wget` cannot trust one self-signed certificate without
disabling verification outright.

---

### Container image (`Dockerfile`) — CONTRACT (`DEPLOY-6`, 2026-08-15)

The image is a deployment surface with its own defaults, and **one of them deliberately differs from
the binary's**. Operator runbook: `docs/THREE-BUS-DOCKER.md`.

| Image property | Value | Notes |
| --- | --- | --- |
| `ENTRYPOINT` | `/usr/local/bin/agent-bus` | the server. Append flags on the `docker run` line to override `CMD`. |
| `CMD` | `["-listen=:8080","-data-dir=/data","-log-level=info"]` | **`-listen` is `:8080`, NOT the binary's `127.0.0.1:8080`.** See below. |
| binaries shipped | `/usr/local/bin/agent-bus`, `/usr/local/bin/agent-busctl` **and** `/usr/local/bin/agent-bus-tui` | invariant 7 — an image with no client ships a bus no agent can enrol with. Reach the client with `--entrypoint /usr/local/bin/agent-busctl`. The third binary (`TUI-3`, 2026-10-01) is for a person at a terminal: `docker run --rm -it --entrypoint /usr/local/bin/agent-bus-tui -v <named-vol>:/identity -e AGENT_BUS_IDENTITY=/identity agent-bus:<tag>` — needs `-t`; without a terminal it exits `1`. |
| build network | builder stage runs `go mod download` against `go.mod`/`go.sum` before copying source | **changed by `TUI-3`** — the module had zero third-party dependencies and no `go.sum` until `cmd/agent-bus-tui` added `github.com/charmbracelet/bubbletea v1.3.0` and `github.com/charmbracelet/lipgloss v1.0.0` (14 third-party modules compiled into the TUI). The build now needs outbound HTTPS to `proxy.golang.org`; `go mod download` fails on a `go.sum` mismatch rather than building with it. Only the TUI links these modules — `agent-bus` and `agent-busctl` link zero third-party modules today. `TestBusctlNeverPrompts` fails if any file in `cmd/agent-busctl` or `client/` imports a package that is neither stdlib nor this module (its allow-list is empty); a non-test file in either tree may import this module only via `client/...` — any other module package (an `internal/...` import) is unscanned and the guard treats it as a design change needing review, though a test file may still import `internal/` to stand up a server. `TestGoListDepsNoThirdParty` (`cmd/agent-busctl/deps_guard_test.go`) separately walks the full `go list -deps` closure of `cmd/agent-bus`, `cmd/agent-busctl` and `client/...` under `CGO_ENABLED=0`, matching this builder stage; it resolves for the host `GOOS`/`GOARCH` and does not see a third-party import confined to a `_test.go` file or another platform's build tag. |
| `/data` | `agentbus:agentbus`, `0700`, declared `VOLUME` | bus id, TLS cert + keys, signing key, WAL + MAC key, invite table, peer config. |
| `/identity` | `agentbus:agentbus`, `0700`, **not** a declared `VOLUME` | mount point for an *agent's* identity dir (`agent-busctl --identity`). Pre-created so a fresh named volume inherits non-root ownership; not declared `VOLUME` so a plain server run does not create a stray anonymous volume. |
| user | `USER agentbus:agentbus` — the account is created with a fixed `uid`/`gid` of `10001` | the NAMES are what the `USER` line and the image config record; the numbers are pinned at `adduser`/`addgroup` time so a volume's owner is stable and predictable across rebuilds. |
| `EXPOSE` | `8080` | documentation only; publishing is `docker run -p` / compose `ports:`. |

**`-listen=:8080` in the image is not a narrowing of invariant 11's loopback default.** The default in
`cmd/agent-bus/main.go` is unchanged and stays `127.0.0.1:8080`; a bare `agent-bus` on a host still
binds loopback. What differs is one image's `CMD`, because a container has a stronger isolation
primitive than the interface a process binds: the **network namespace**. `:8080` inside an
unpublished namespace is not reachable from off the host. It IS reachable from the host itself, at
the container's bridge address — `-p` governs off-host reach, not host-to-container reach — so on a
shared machine treat local users as able to reach the bus regardless of `-p`. The previous value made
`docker run -p 8080:8080` publish a port that forwarded into the namespace and found nothing
listening — the bus started, reported itself healthy to its own in-namespace probe, and was
reachable by no one. Full reasoning: `DECISIONS.md` 2026-08-15 (DEPLOY-6), and the comment block
above the `CMD` line itself.

**`docker-compose.yml` is unaffected**: its `command:` sets `-listen=127.0.0.1:8080` explicitly, so
that service stays deliberately unreachable from outside its container, as its own header documents.

---

### `agent-bus peer add|list|remove` — the operator's federation configuration

Added 2026-08-08 by `RELAY-12`. Source: `cmd/agent-bus/peer.go`. Durable records:
`internal/relay/peerstore.go` (see `CONTRACTS-ONDISK.md` for the `peer` / `bustrust` record shapes).

```
agent-bus peer add    -data-dir <dir> -bus-id <busID> [-url <https origin>]
                      [-tls-fingerprint <64 lowercase hex>]
                      [-peer-client-fingerprint <64 lowercase hex>]
                      [-signing-key <base64> ...] [-route-for <busID> ...] [-json]
agent-bus peer list   [-data-dir <dir>] [-json]
agent-bus peer remove -data-dir <dir> -bus-id <busID> (-route | -trust | -route -trust) [-json]
```

**It is a subcommand on the SERVER binary, not an HTTP route, and it adds NO new privilege tier.**
`DECISIONS.md`, 2026-08-08 FEDERATION **(e)**: peer configuration is offline under the dirlock,
following the `invite mint` / E4 precedent. What that costs is recorded in the same ruling — **online
re-peering is given up; a topology change needs a restart.**

**THE BUS MUST BE STOPPED — for `list` too.** `add` and `remove` append through the two-phase WAL path
and take the data directory's exclusive `dirlock`, which a running bus holds. `list` writes nothing
(it uses `wal.Replay`, the package's read-only fsck: no repair, no truncation, no file created) but
takes the same lock anyway, because a read racing an append can see a half-written tail record and
would then either report a peer that is not yet durable or fail with a corruption error against a
perfectly healthy bus.

#### A ROUTE and a TRUST PIN are independent records, and the flags keep them that way

This is the load-bearing property of the surface, and it comes from the topology the FEDERATION epic
exists for — `laptop(A) ↔ internet(B) ↔ this machine(C)`, where **C never peers with A** but must
still pin A's bus signing key, because a message *originating* at A is verified by C against that pin
and B is not allowed to vouch for it (`internal/relay/signed.go`: "presentation is not attestation").

| Invocation | Writes | Does **not** write |
| --- | --- | --- |
| `peer add -bus-id busA -signing-key <b64>` | one `bustrust` record — **trust with NO route** | any route |
| `peer add -bus-id busB -url https://b:8443` | one `peer` record — **a route with NO trust** | any pin |
| both flags together | **two** records, trust first | — |

`-url` never implies a pin and `-signing-key` never implies a route. A surface that required them
together would foreclose the case the epic turns on, and the mistake would surface only at `RELAY-17`.
`TestPeerAddListRemove/a_TRUST_entry_survives_with_NO_route` and `/a_ROUTE_survives_with_NO_trust`
assert both **on disk**.

**Write order is a safety property, not a style choice.** `add` writes **trust first**, then the
peer's own route, then the `-route-for` routes; `remove` withdraws the **route first**, then trust.
Each record is durable on its own, so a failure part-way leaves the earlier ones on disk — and of the
two possible half-states, "pinned but not routed" is inert while "routed but unverifiable" is not.
`TestPeerAddListRemove/both_together_write_TWO_independent_records` pins the ordering by `config_seq`.

#### `-route-for` — STATIC next-hop routing, and what it looks like on disk

`DECISIONS.md` FEDERATION **(f)**: static routes, not a routing protocol. **Given up: topology
discovery — a fourth bus needs its own `-route-for` entry on every bus that must reach it.**

The encoding is worth stating because nothing in the record says it: **a route record's bus id is the
DESTINATION, and its base URL is the address to DIAL to reach that destination.** For a directly
peered bus those are the same machine; for a non-adjacent one they are not.

```
agent-bus peer add -bus-id busB -url https://b.example:8443 -route-for busC
```

writes **two** `peer` records: `busB → https://b.example:8443` and `busC → https://b.example:8443`,
i.e. "traffic for busC leaves via the peer at that address". **The durable record does not remember
that the next hop is busB — only the address.** `peer add --json` reports `next_hop_bus_id` because it
knows it from the same command line; `peer list` does not, and says so in its output.

| Flag (`add`) | Default | Meaning |
| --- | --- | --- |
| `-data-dir` | `./data` | **Never created, and neither is the `bus-id` file in it** (exit `4` otherwise). Unlike `invite mint` the **certificate is NOT required**: peer configuration pins no certificate of ours. |
| `-bus-id` | *(REQUIRED)* | The peer bus this entry is about. Validated with `ids.ValidateBusID` behind a length guard (`relay.MaxPeerBusIDLen` = 64) so an oversized value cannot size the diagnostic. **May not be this bus's own id** (invariant 2) — refused before anything is written. |
| `-url` | *(none)* | A **BARE https origin**: scheme, host, optional port, and nothing else. No path, query (including a bare `?`), fragment, userinfo or opaque form; `https` only (invariant 11); ≤ `relay.MaxPeerBaseURLLen` (512). One trailing `/` is trimmed; **nothing else is rewritten**, so the address an operator typed is the address the bus will dial. |
| `-tls-fingerprint` | *(none)* | Pins the TLS certificate of the bus **at `-url`** — the **NEXT HOP** — as exactly **64 LOWERCASE hex** characters: `sha256` over the leaf certificate's DER, the value `buscert.FingerprintOf` returns (no `sha256:` prefix, no colons, no internal spaces; surrounding whitespace is trimmed as for `-signing-key`; uppercase is **refused**, not normalised, so one fingerprint has exactly one spelling). **Requires `-url`** — a pin belongs to an address, and a bus you only `-signing-key` is never dialled. **Written onto every route this invocation gives that address to, `-route-for` records included** (see the next-hop paragraph below). All-zero is refused, and so is an **empty value** (`-tls-fingerprint "$FP"` with `FP` unset is a *lost* value, not an absent flag — presence is detected with `fs.Visit`): both would otherwise store an unpinned hop while reporting success. Not repeatable — one address, one certificate. **It is a transport pin, not a signing key and not an idempotency fingerprint.** |
| `-signing-key` | *(none)* | A pinned Ed25519 **bus signing** key, standard base64 (44 chars). **Repeatable, at most 2** (`relay.MaxPinnedBusSigningKeys`) — two means a **rollover window**, the outgoing key and the incoming one, not a general-purpose accept list. Repeating the flag **REPLACES** the pin set; it never adds to it. Order is preserved and is part of the record. |
| `-peer-client-fingerprint` | *(none)* | Binds the certificate the bus **at `-bus-id`** PRESENTS AS A TLS CLIENT WHEN IT DIALS THIS BUS — the **INBOUND** transport credential — as exactly **64 LOWERCASE hex** characters: `sha256` over the leaf certificate's DER, the value `buscert.FingerprintOf` returns (no `sha256:` prefix, no colons, no internal spaces; surrounding whitespace trimmed; uppercase **refused**, not normalised). Parsed by `relay.ParsePeerClientTLSFingerprint` — the same validator the durable decode path uses. Written to `relay.BusTrustRecord.PeerClientTLSCertFingerprint` on the **trust** record, JSON key `peer_client_tls_cert_sha256`, and it is what lets this bus resolve an incoming peer connection to a bus principal (`PeerStore.InboundPeerPrincipal`). **Requires `-signing-key`** — an active trust record always carries at least one pinned signing key, and no trust record is written without one, so the flag alone would report success and bind nothing; the coupling is deliberate: a bus adjacent enough to open a TLS connection to us is a bus whose relay signatures we must be able to verify. All-zero is refused, and so is an **empty value** (`-peer-client-fingerprint "$FP"` with `FP` unset is a *lost* value, not an absent flag; presence is detected with `fs.Visit`, exactly as for `-tls-fingerprint`). **Keyed to a BUS PRINCIPAL and UNIQUE across the trust table** — the opposite of `-tls-fingerprint`, which is keyed to an address and deliberately duplicated. Binding a fingerprint another bus's trust record already holds is refused by the store with `relay.ErrPeerClientCertAlreadyBound` (exit `1`, atomically, nothing written — it cannot be decided from the command line). **A trust record is written WHOLE, so an omitted binding is an ERASED binding**: re-adding a trust record for an already-bound bus (e.g. a plain `-signing-key` rotation) without re-stating this flag is refused at exit `2` before any write, not silently unbound. See the contrast subsection below. |
| `-route-for` | *(none)* | Repeatable. Installs a static next-hop route for another bus through `-url`. **Requires `-url`**; may not name this bus, may not name `-bus-id` (that route is what `-url` installs), and may not repeat a destination (two spellings differing only by ASCII case are the same routing key). |
| `-json` | off | One JSON object on **stdout**. |
| `-log-level` | `warn` | Severity floor for recovery/durability lines on stderr. |

`remove` takes `-data-dir`, `-bus-id`, `-json`, `-log-level` plus `-route` and `-trust`. **At least
one of `-route`/`-trust` is REQUIRED and neither is implied by the other.** The two mistakes are not
symmetric: withdrawing a route you meant to keep breaks federation loudly and is repaired by re-adding
it, while leaving a key pinned that you meant to **revoke** fails silently and looks exactly like a
working bus. A default either way would make one of those easy, so the command will not guess.
Removal leaves a **tombstone** rather than deleting (that is what stops a duplicated older record
resurrecting a withdrawn configuration); `peer list` does not show tombstones.

**There is no flag that supplies a `config_seq`, and none may be added** (invariant 1): the store
mints it from its own replayed high-water mark. Operator input names *which* bus and *where* it lives
and never influences a minted number.

#### Exit codes (`agent-bus peer`)

`0`–`4` are deliberately **the same numbers with the same meanings as `agent-bus invite`**.

| Code | Meaning | Remedy |
| --- | --- | --- |
| `0` | Every requested change is durable — or was already the configuration on disk, which writes nothing and reports `"unchanged": true`. | — |
| `1` | A change failed. Anything already durable is listed under `applied` in `--json` (and after `ALREADY DURABLE:` on stderr otherwise). **Also the already-bound refusal**: `-peer-client-fingerprint` names a certificate another bus's trust record already binds (`relay.ErrPeerClientCertAlreadyBound`) — undecidable from the command line, so it is not a usage error. | Read the message; `peer list`; retry. |
| `2` | Usage: bad flag, unknown subcommand, positional argument, malformed bus id, bad `-url`/`-signing-key`/`-tls-fingerprint`/`-peer-client-fingerprint`, a self-peer, or a combination that would do nothing (`add` with neither `-url` nor `-signing-key`; `remove` with neither `-route` nor `-trust`; `-route-for` without `-url`; `-tls-fingerprint` without `-url` or with an empty value; `-peer-client-fingerprint` without `-signing-key` or with an empty value). **Also the pin-consistency refusals** — an `add` that would erase an existing next-hop TLS pin, leave one address with two pins, or erase an existing `-peer-client-fingerprint` binding on a trust record (e.g. a plain `-signing-key` rotation re-run without re-stating the binding); those are decided under the lock but **before any write**. Nothing is written. | `agent-bus peer -h` |
| `3` | The data directory is **locked** — a bus is running. | Stop the bus, configure peering, start it again. |
| `4` | The data directory is missing, is not a directory, or holds no `bus-id` file. **Nothing is written, not even `bus.lock`.** | Start the bus once if it has **never run**; restore `bus-id` from backup if it has. |
| `5` | `remove` found **none** of the record kinds it was asked to withdraw, so **nothing is written**. If one of `-route`/`-trust` existed and the other did not, the one that existed **is** withdrawn, the command exits `0`, and the absent kind is named in `not_found`. | `agent-bus peer list` and check the spelling — a bus id differing only by ASCII case is a **different** bus. |

`5` is separate from `1` because a provisioning script that removes-then-adds must be able to tell
"there was nothing to remove" (fine) from "the removal failed" (not fine). **It fires only when
nothing at all was withdrawn**, and that matters: an earlier version returned on the first absent
record, so `peer remove -bus-id busA -route -trust` against a bus that is pinned but not routed —
exactly the non-adjacent case above — aborted on the missing route and **left the trust anchor
pinned** while exiting with the code a script is told it may ignore. Both gates reproduced it. `-h`/`--help` print to
**stdout** and exit `0`; only errors go to stderr, and an unknown subcommand is **not echoed back**.

#### JSON shapes — CONTRACT

`add` / `remove` success, and `list`:

```json
{"ok":true,"bus_id":"<this bus>","changes":[
  {"kind":"trust","bus_id":"busA","state":"active","signing_keys":["<b64>"],"config_seq":1,"updated_at":"…"},
  {"kind":"route","bus_id":"busB","state":"active","base_url":"https://b.example:8443","next_hop_tls_cert_sha256":"<64 hex>","config_seq":2,"updated_at":"…"},
  {"kind":"route","bus_id":"busC","state":"active","base_url":"https://b.example:8443","next_hop_tls_cert_sha256":"<64 hex — busB's>","next_hop_bus_id":"busB","config_seq":3,"updated_at":"…"}]}

{"ok":true,"bus_id":"<this bus>","routes":[…],"trust":[…]}
```

`remove` may also carry `"not_found":["route"]` — the requested kinds this bus held nothing for,
reported rather than dropped so a partial withdrawal is visible. `kind` is `"route"` or `"trust"`;
`state` is `"active"` or `"removed"`. `unchanged: true` appears when
the store found that exact configuration already applied and therefore wrote **nothing** — `config_seq`
then names the **earlier** generation. `next_hop_bus_id` is **this command's knowledge, not a durable
field**; `next_hop_tls_cert_sha256` **is** durable and is the same key the on-disk record uses, so
`--json` and the record read alike. It is absent when the hop is unpinned — never 64 zeros, which
would read as a pin nobody set. **On a `-route-for` line it is the certificate of the bus at
`base_url`, NOT of `bus_id`**, and those are different buses. `list` reports ACTIVE records only, each
sorted by bus id, and its human output prints the pin (or `no certificate pinned for that address`)
indented under the address it belongs to.

Failure (`--json`, on **stdout**, so a caller that discarded stderr still gets a parseable answer):

```json
{"ok":false,"error":"…","remedy":"…","exit_code":2,"applied":[…]}
```

`applied` lists what became **durable before** the failure — a configuration change is several records,
and a partial failure leaves the earlier ones on disk.

#### Two things this does NOT do

- **Nothing serves this yet.** Records written here are durable and are replayed, but no running bus
  reads them: `relay.Handler` is registered on no listener and `relay.PeerStore` is not yet wired into
  server startup (`RELAY-24` is the composition root). This command configures a topology that is not
  yet served. **This is why `-peer-client-fingerprint` (below) matters even though nothing consumes it
  yet**: `bindablePeerCount` (`cmd/agent-bus/relaywiring.go`) counts ACTIVE trust records carrying that
  field, and the `/v1/peer/*` ingress that `RELAY-24` will register refuses to mount when the count is `0` —
  a registered-and-refusing route would advertise federation while serving nobody. Before this flag, no
  shipped command wrote the field, so the count was `0` for every operator-reachable configuration; this
  flag makes a bindable peer producible, which is **code-complete, not live** — nothing serves the peer
  routes until `RELAY-24`'s composition root is wired into a running server.
- **It does not fix `RELAY-36`.** `internal/relay/client.go`'s `peerURL` — the function that actually
  dials — still accepts a path. This command's `-url` check is **strictly tighter** than `peerURL`, so
  no value it writes can reach that gap, and `TestPeerAddURLRulesMatchTheDurableRecord` pins the CLI
  check against the durable record's own rule so the duplicate cannot drift in either direction.

**A `-route-for` record's address belongs to a DIFFERENT bus than its bus id.** Consequence for
`RELAY-20`/`RELAY-24`: anything that later keys a per-peer credential off the record's bus id — a TLS
certificate pin, a client certificate, a peer principal — would pin the *destination's* identity
against a connection that terminates at the *next hop*, and would break every non-adjacent hop. The
identity on the wire is the next hop's; the record's bus id is the destination.

> **RELAY-41 IS THE RESOLUTION OF THAT WARNING for the first such credential.** `-tls-fingerprint`
> and `PeerRecord.NextHopTLSCertFingerprint` are keyed to the record that carries `-url` — the next
> hop — and never to the record's bus id. Worked example:
>
> ```
> agent-bus peer add -bus-id busB -url https://b.example:8443 -tls-fingerprint <fpB> -route-for busC
> ```
>
> writes `fpB` — **busB's, the next hop's** — onto **both** records, so the `busC` route record
> carries `bus_id: busC` **and** `next_hop_tls_cert_sha256: <fpB>`. That mismatch between the bus id
> and the fingerprint is **correct, not a mix-up**: the handshake that record describes terminates at
> busB. Nothing on the command line can key a pin to a destination — the flag is refused without
> `-url`, and the value is written onto whatever records receive that address.
> `TestPeerAddTLSFingerprintRoundTripsOnDisk` (`cmd/agent-bus`) and
> `TestPeerRecordTLSFingerprintIsKeyedToTheNextHop` (`internal/relay`) are the anti-regression tests;
> both use two **different real certificates**, because with one certificate every assertion would
> pass under either keying.
>
> The warning above still stands **unresolved for the credentials RELAY-41 did not add** — a client
> certificate, a peer principal. Each must be keyed the same way.
>
> **WHICH CERTIFICATE, IN WHICH DIRECTION — and DO NOT INVERT THE PIN.** This pins the certificate
> presented **by the hop at `-url` when this bus DIALS it**: an **outbound, server-side** certificate
> keyed to an **address**. It is **not a source of inbound peer identity** — `RELAY-20`'s
> `r.TLS.PeerCertificates[0]` is the peer's **client** certificate on a connection *to* us, and
> nothing in this task or in `MTLS-CLIENTAUTH` establishes that the two certificates are the same.
> That binding needs its own record.
> Next-hop keying also puts **one fingerprint on several records with different bus ids** (`fpB` is
> on busB's route *and* on busC's, above), so a `fingerprint -> bus id` index is **ambiguous by
> construction** and would resolve an inbound busB connection to **busC** — a peer-principal spoof
> produced by reading correct data backwards. `base_url -> bus id` is the same trap in the other
> field. Resolve **address first, outbound only**, and read **each record's own pin** rather than
> caching one per address.
>
> **Still configuration only.** No connection is verified against this pin yet. Whatever eventually
> compares it must compute it with `buscert.FingerprintOf`, byte for byte — a mismatched pin does not
> report a mismatch, it reports an unknown peer.

> **`-peer-client-fingerprint` IS THE OTHER HALF the warning above named as still unresolved, and it
> pins in the OPPOSITE DIRECTION from `-tls-fingerprint`. Do not confuse the two; they name different
> certificates in the general case, and neither substitutes for the other.**
>
> | flag | direction | pins whose certificate | keyed to | lands on |
> | --- | --- | --- | --- | --- |
> | `-tls-fingerprint` | OUTBOUND | the bus at `-url` — the NEXT HOP — serving TLS to us when WE dial IT | an ADDRESS; deliberately duplicated across every route sharing it | the `peer` (route) record, `next_hop_tls_cert_sha256` |
> | `-peer-client-fingerprint` | INBOUND | the bus at `-bus-id`, acting as a TLS CLIENT, when IT dials US | a BUS PRINCIPAL; unique across the table | the `bustrust` record, `peer_client_tls_cert_sha256` |
>
> **Requires `-signing-key`, not `-url`** — the opposite requirement from `-tls-fingerprint`, and for
> the same reason stated on the flag row above: it lands on the trust record, and no trust record is
> written without at least one pinned signing key. **One certificate names exactly one bus**: binding a
> fingerprint another bus's trust record already holds is refused by the store with
> `relay.ErrPeerClientCertAlreadyBound` — exit `1`, atomically, nothing written, because it cannot be
> decided from the command line alone; it depends on what another record holds. `peer list --json`
> reports it on the trust entry under `peer_client_tls_cert_sha256`; the human `peer list` prints
> `inbound client certificate bound: <hex>` or, when there is none, states the absence explicitly
> (`no inbound client certificate bound`) — the same "state the absence, do not leave it blank"
> convention `-tls-fingerprint`'s route listing already uses.
>
> **This is inbound-only.** It says nothing about who this bus's own client certificate is presented as
> when IT dials out — that direction has no flag here at all, because `-tls-fingerprint` pins the far
> end's server certificate, not our own client identity.

**A route record is written WHOLE, so an omitted pin is an ERASED pin — `add` refuses two shapes of
that, before writing anything** (both found by RELAY-41's security gate; both exit `2`):

- **Re-adding a pinned route without `-tls-fingerprint`.** `peer add -bus-id busB -url X` against a
  busB that is already pinned would replace the record with an unpinned one and exit `0`. The
  realistic path is a colleague following a runbook written before the flag existed. Remedy: re-state
  the pin (`peer list` shows it), or — if you really mean to stop pinning that hop — `peer remove
  -bus-id busB -route` first, which withdraws the **route** entirely and leaves a tombstone, so you
  must then re-add it unpinned.
- **Leaving one address half-pinned.** Routes through one hop are separate records, so
  `-bus-id busB -url X -tls-fingerprint <new>` alone would update busB and leave every `-route-for`
  destination through busB on the OLD certificate (or unpinned) — a rotation reported as successful
  while half the routing table trusts the old key. Remedy: name every destination through that hop in
  the SAME invocation.

**A trust record is written WHOLE too, and gets the same refusal for the same reason.** Re-running
`peer add -bus-id busB -signing-key <b64>` — e.g. a plain key rotation — against a busB that already
has a `-peer-client-fingerprint` bound is refused at exit `2` before any write, rather than silently
unbinding busB while reporting `unchanged`. That was the live bug `RELAY-45-FU-CLI`; this task fixes it.
Remedy: re-state the binding (`peer list` shows it), or withdraw the trust record first with
`peer remove -bus-id busB -trust`. A **route-only** add (`-url` with no `-signing-key`) writes no trust
record and is **not** refused — there is nothing on that record to erase. Also fixed in this task:
`unchanged` reporting now compares the binding as well as the pinned keys, so re-binding a **rotated**
client certificate at an otherwise-unchanged key set is no longer reported as "already configured;
nothing written".

**What that costs, stated plainly: adopting pinning on an EXISTING federation means re-stating that
hop's `-route-for` destinations once**, in the invocation that first pins it — otherwise the
already-unpinned siblings trip the second refusal. An add that pins **nothing** is unaffected, so a
federation that never uses `-tls-fingerprint`/`-peer-client-fingerprint` behaves exactly as before.

**The scope of "one address, one certificate": it is a CLI check over the stored `base_url` STRING,
compared case-insensitively.** It resolves nothing, so all of these are *different addresses* as far
as it is concerned and may end up carrying divergent pins: `https://h` versus `https://h:443`, a
trailing-dot FQDN, and two DNS names for one machine. It is also **not enforced by the record** — a
hand-edited or externally-generated log can still hold a divergence. So a consumer must read **each
record's own pin** and never cache one pin per address.

**Dependency on `RELAY-34`.** `openPeerStore` passes `relay.PeerStoreOptions.Dir = <data-dir>` on
**both** the writable and the read-only path. Withdrawals are refused by the store without it (a
withdrawal recorded only in the log can be un-said by a discarded tail, and for the trust table that
means a revoked pinned key comes back), and `peer list` needs it so a revocation an operator just
made is not displayed as still pinned. **RELAY-12 therefore must not be committed before RELAY-34.**

**The replay precondition, and how this command satisfies it.**
`relay.PeerStoreOptions.Durable` requires the log to be replayed into the store **before the first
write**: `config_seq` rebuilds only from the records `Apply` sees, so an un-replayed store mints
`config_seq=1` over a log already holding `1..N` and the **superseded generation wins** on the next
replay (reproduced by a security gate during `RELAY-10`). The package cannot enforce it. This command
does so **structurally**: the store is constructed around `deferredLog` (`cmd/agent-bus/invite.go`),
whose `Write` **errors** while the log is nil, and the log is handed over only after `wal.Open` — which
replays into the `Applier` before returning — has succeeded. A write before replay is therefore
unreachable, and would fail loudly rather than silently mint `1`.
`TestPeerAddReplaysTheLogBeforeTheFirstWrite` asserts the `config_seq` sequence on disk across three
separate invocations and that a full replay reconstructs the **latest** configured address; it was
confirmed RED against a build with the `Applier` removed.

---

### `agent-bus key export-public` — export this bus's SIGNING PUBLIC KEY

Added 2026-08-14 by `CLI-11`. Source: `cmd/agent-bus/key.go`.

```
agent-bus key export-public -data-dir <dir> [-json]
```

It prints the **public half** of this bus's Ed25519 signing key — the value a **peer** bus pins with
`agent-bus peer add -signing-key`, and the thing that lets that peer verify a message which
**originated** here. Before this existed there was no compiled way to obtain the value at all: the key
lived only inside a `0600` PKCS#8 PEM in the data directory, so the federation smoke test
(`scripts/fed-smoke.sh`) could not take its first step, and the workaround anyone would otherwise
reach for — scraping the PEM with `openssl` — is exactly what invariant 7 forbids.

**It is a subcommand on the SERVER binary, not on `agent-busctl`,** and this was a deliberate move: the
task was specified against `agent-busctl`. The authority it needs is **filesystem access** to the data
directory (`DECISIONS.md` E4), not a network privilege, so it belongs beside `invite mint` and
`peer add`. `agent-busctl` is a pure HTTP client — it imports only `client/`, touches nothing under
`internal/`, and has no data-directory or `dirlock` plumbing; giving the network client filesystem and
lock access to satisfy a spelling would have been a real architectural change justified by nothing.

**THE BUS MUST BE STOPPED.** It takes the data directory's exclusive `dirlock`. Note the lock is *not*
protecting a write of ours — this command writes no key material, only the `bus.lock` the lock itself
creates. Holding it is what stops a bus **starting** against a virgin directory from minting key
material between the presence check and the load.
`healthcheck` is the deliberate contrast: it takes no lock, because it reads one file and asserts
nothing about the directory's shape.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-data-dir` | `./data` | The bus's data directory. **Never created, and neither is any part of the identity in it.** All four of `bus-id`, `bus-tls.crt`, `bus-tls.key` and `bus-signing.key` must already be present (exit `4` otherwise). |
| `-json` | off | Emit one JSON object on **stdout**. |

Both flag spellings work (`-json` and `--json`): Go's `flag` package treats them identically, so the
`--data-dir … --json` form `scripts/fed-smoke.sh` uses is accepted as-is.

**There is no flag that exports the private key, and none may be added.** The private half has exactly
one legitimate location — its own `0600` file — and a backup of that file is the only supported way to
copy it. A convenience flag would put it in a shell history and a CI log the first time anyone used it.

#### It NEVER mints an identity — the load-bearing property

`buscert.LoadOrCreate` **generates** a certificate and two private keys when the data directory holds
**none** of the three, and there is no load-only entry point in `internal/buscert`. An *export* command
that quietly minted would be a **federation-wide identity event triggered by a read**: the operator
would copy a signing key no bus has ever served, pin it on a peer, and discover the fault only when a
relayed message failed to verify — which at the peer is indistinguishable from the substitution the pin
exists to detect. It would also leave a half-built directory that the real first start then refuses.

So the material is checked **present** before it is loaded, **twice**, exactly as `invite mint` does it
and for the same two reasons: the **pre-lock** check keeps a refusal from writing so much as a
`bus.lock` into a mistyped directory, and the **post-lock** check is the one load-bearing for
correctness, because between the two a concurrent process could remove a file and turn the load into a
mint. `material.Generated()` is then refused as a last resort.

All four files are required, not just `bus-signing.key`: `ids.LoadOrCreateBusID` *creates* a bus id
when absent, and requiring the other three present is what makes `buscert`'s mint branch structurally
unreachable rather than merely unlikely.

`TestKeyExportRefusesADirectoryWithNoKeyMaterial` asserts the directory is still **empty** afterwards —
not merely that the exit code was nonzero, because a command that minted and then failed for some later
reason satisfies an exit-code-only test while having just created a bus identity nobody asked for.

#### The encoding is MATCHED, not chosen

**Standard base64 with padding — 44 characters for the 32-byte key.** That is precisely what
`agent-bus peer add -signing-key` parses (`base64.StdEncoding.DecodeString`, `cmd/agent-bus/peer.go`)
and what `internal/relay` writes into a `BusTrustRecord`, so the printed value pastes straight into the
command that consumes it. **It is NOT the 64-lowercase-hex encoding used for the TLS certificate
fingerprint.** Two 32-byte values live in this workflow and are distinguishable only by their encoding;
confusing them installs a pin that can never verify anything and reports no error until a relayed
message fails. `TestKeyExportBusSigningPublicKey/the_key_is_NOT_the_TLS_fingerprint_encoding` pins them
apart. No encoding, hash or KDF is implemented here (invariant 9) — this is stdlib base64 over a key
`crypto/ed25519` derived.

#### `--json` success shape

```json
{"ok":true,"bus_id":"bus-k53jl6eorczuwznc","public_key":"hvW9…8t0=","key_type":"ed25519"}
```

`bus_id` is reported **with** the key because a peer pins the two as a pair (`peer add -bus-id X
-signing-key Y`); a bare key invites pinning it against the wrong bus. `key_type` is `ed25519`, the only
value today, so a consumer never infers the algorithm from the length. **There is no field for the
private key** and the struct has none.

The failure shape is `{"ok":false,"error":…,"remedy":…,"exit_code":…}` on **stdout**, so an agent that
redirected stderr away still gets a parseable answer.

#### Exit codes (`agent-bus key`)

| Code | Meaning | Remedy |
| --- | --- | --- |
| `0` | The public key was printed. | — |
| `1` | The export failed — unreadable file, corrupt certificate, **or an expired one**. Nothing was written. | The bus refuses to start on the same error; fix it there. |
| `2` | Usage: bad flag, unknown subcommand, or a positional argument. | `agent-bus key export-public -h` |
| `3` | The data directory is **locked** — a bus is running. | Stop the bus, export, start it again. The signing key does not change across a restart. |
| `4` | No data directory, or it does not hold all four identity files, or the certificate's CommonName names a **different bus** than the `bus-id` file. **Nothing was created** — with the one carve-out below. | Start the bus once if it has **never run**; **restore the missing file from backup** if it has. |

**Two carve-outs on "nothing was created",** both being races this command lost under the lock, where a
library call wrote on the way to the refusal:

- The **`material.Generated()`** backstop exits `4` precisely *because* `buscert` minted. It does **not**
  delete what was minted (deleting key material is never this command's call), and `Generated()` is
  **false** on the next load — so a re-run would pass every check and export the freshly minted key with
  **exit 0 and no warning**. The operator would then pin, on a peer, a key no bus has ever served: at
  that peer, indistinguishable from the substitution the pin exists to detect. The remedy on that branch
  therefore says to **delete the three files by hand** before anything else.
- The **CommonName cross-check** exits `4` when `ids.LoadOrCreateBusID` minted a bus id in the same kind
  of window. That refusal is **persistent** — the new id disagrees with the certificate on every
  subsequent run — so unlike the first it cannot decay into a silent success, and its remedy is to
  **restore**, not to delete.

Every other path to `4` wrote nothing at all.

An unreadable-but-present **identity file** (EACCES, EIO) is exit **`1`**, not `4`, and its remedy says
*do not restore over it until you have looked* — "I could not look at the file" is not "the file is not
there", and telling an operator to restore a `bus-id` that is present and fine would rename the bus away
from its own certificate. **The data directory itself is the exception:** any `stat` failure on
`-data-dir` is exit `4`, whose message is "cannot read the data directory" and whose remedy tells nobody
to restore anything. Folded into `CLI-11-FU-STATERR`.

`-h` / `--help` print to **stdout** and exit `0`, at both `agent-bus key -h` and
`agent-bus key export-public -h`; only errors go to stderr. An unknown subcommand and an unexpected
positional argument are **not echoed back** — they are unvalidated argv on the way to a terminal.

**Known wart, recorded rather than hidden:** an **expired TLS certificate** makes this command exit `1`,
even though the signing key it would print is independent of the certificate. `buscert.LoadOrCreate`
validates the certificate's date window on the way to loading the signing key, and there is no
load-only accessor for the signing half — so an operator whose certificate has expired cannot export
the key a peer needs in order to keep verifying messages that originated here, which is exactly when
they need it. Fixing it means adding a load-only accessor to `internal/buscert`, which was outside this
task's file boundary: filed as **`CLI-11-FU-LOADONLY`**, together with the matching `internal/ids` gap —
`ids.LoadOrCreateBusID` has no `Generated()`-equivalent, so a `bus-id` file removed in the window
between the post-lock check and that call is **minted and persisted**. The export is still refused (the
CommonName cross-check catches it and no key is reported), but a command documented as read-only will
have written. That is why the usage text claims only that it does not create a bus *identity*.

**Private key material never reaches either stream.** There is no public-only file on disk — the public
half is *derived* from the private key — so this command necessarily loads the secret in order to print
the derived value. `Material.SigningPublicKey()` is the only accessor used; `SigningPrivateKey()` is
never called in `key.go`; nothing logs the material; and every failure path names **paths**, never
contents. `TestKeyExportNeverPrintsPrivateKeyMaterial` asserts it on **both** streams across every flag
combination including the failure paths, searching for the seed and the full 64-byte key in base64/hex
and for the on-disk PEM body lines. It is a test rather than a comment because a leak of this kind is
silent.

---

### `agent-bus log` — read the append-only MESSAGE AUDIT TRAIL (metadata only)

Added 2026-08-14 by `CLI-6`. Source: `cmd/agent-bus/auditlog.go`.

```
agent-bus log [-data-dir <dir>] [-json] [-sender <id>] [-recipient <id>]
              [-since <RFC3339>] [-until <RFC3339>] [-min-seq <n>] [-max-seq <n>]
```

An **offline, read-only** reader for `bus.audit`. It prints **metadata and routing only** — message
id, sequence, sender, broadcast flag or recipient list, the ordered bus path traversed, the time this
bus accepted the message, the body's size and its SHA-256. **Message bodies are not in the file and
cannot be recovered from it** by this command or any other (invariant 6); the content hash is what
preserves the ability to prove *what* was sent without retaining it. The `--json` record struct has no
body field, no `payload` and no catch-all, and the raw frame is never marshalled.

**It is a subcommand on the SERVER binary, not on `agent-busctl`,** for `invite mint`'s reason
(`DECISIONS.md` E4), restated by `peer add` and `key export-public`: the authority it needs is
**filesystem access** to the data directory, not a network privilege. **There is no HTTP route that
serves the audit trail and this command does not add one.**

**Known mismatch, recorded rather than hidden:** `scripts/fed-smoke.sh`'s `read_audit` (line 191)
invokes `"$CTL" log --data-dir … --json`, and `CTL` is `bin/agent-busctl` (line 55) — but the
subcommand landed on `agent-bus`, and `agent-busctl` registers no `log` command. That call therefore
takes its `die "BLOCKED: CLI-6 agent-busctl log is unavailable"` branch. This is a **static reading of
both files at `a8c367c`, not an observed run** — the smoke test asserts a three-hop `bus_path` that
nothing produces yet (below), so it does not reach that step regardless. The `jq` selectors match the
output shape documented here; only the binary name is wrong.

**THE BUS MUST BE STOPPED.** It takes the data directory's exclusive `dirlock`. It writes nothing and
repairs nothing — the lock is what stops a read from seeing a half-written tail record and then either
reporting a message that is not yet durable or reporting a healthy bus as damaged.

**There is deliberately no `--follow`.** While this command holds the exclusive lock no bus is running,
so nothing is appending; tailing a file nobody writes to is not a capability. A tail mode needs a
lock-free consistent read first, which is its own decision — deferred to **`CLI-6-FU-FOLLOW`**, not
omitted by oversight. Do not re-file it.

The trail is a **superset of committed history**: a crash between the audit write and the commit write
leaves a record for a message that never became accepted history. `prepare_index` names the WAL
transaction, so an audit record can be paired with the WAL entry that (may have) committed it.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-data-dir` | `./data` | The bus's data directory. It must already hold `bus.audit`; **this command never creates one** (exit `4` otherwise). Empty is a usage error. |
| `-json` | off | Emit **NDJSON** on stdout: one object per record, one per line. |
| `-sender <id>` | — | Only records whose sender is **exactly** this fully-qualified `<bus-id>.<agent-id>`. |
| `-recipient <id>` | — | Only records whose recipient list **contains** this id. **A broadcast never matches** — it records no recipient list, so matching one would be a guess about a roster the trail deliberately does not hold. |
| `-since <RFC3339>` | — | Only records with `sent_at` **>=** this instant (**inclusive**). |
| `-until <RFC3339>` | — | Only records with `sent_at` **<** this instant (**exclusive**), so consecutive windows tile the timeline with no gap and no double-count. |
| `-min-seq <n>` | `0` | Only records with `seq >= n` (**inclusive**). `0` means no bound. |
| `-max-seq <n>` | `0` | Only records with `seq <= n` (**inclusive**). `0` means no bound; sequences start at 1, so `0` can never exclude a real record. |

Both flag spellings work (`-json` and `--json`): Go's `flag` package treats them identically.

Filter flags are validated **before anything is opened and before the lock is taken**, so a mistyped
timestamp costs no I/O. An unparseable `-since`/`-until`, `-min-seq` above `-max-seq` (both non-zero),
or a `-until` that is not strictly after `-since` are each exit `2`.

**`bus_path` is the ORDERED traversal, oldest bus first.** Nothing sorts, dedupes or reorders it — the
reader displays exactly what was recorded. **A running bus DOES produce a multi-hop value, and has
since `RELAY-24` wired relay ingest (2026-08-15).** A locally-originated send or broadcast
still carries a single element — `hub.publish`'s `Send`/`Broadcast` callers set no path, so `publish`
substitutes `store.LocalBusPath(h.busID)` — but `hub.IngestRelayed` appends this bus's own hop to the
path the message arrived with (`internal/hub/relayingest.go`), so any relayed record's `bus_path`
carries every bus it has actually traversed, and — since `RELAY-47` wired onward forwarding — that can
now be more than one further hop beyond the sender's own bus. `internal/hub/buspath_test.go` covers
the shape directly.

**Damage is always reported, and filters never hide it.** A frame that is not a `TypeAuditMessage`, a
frame `wal.DecodeAudit` refuses, and a scan that stops early are each named on **stderr** with the
path, byte offset and reason; the remaining records are still read and printed; and the command exits
`1` — **even when a filter excluded every record**. Silence from this command therefore means the
trail really is intact. It uses `wal.ScanAll` (strict, read-only) rather than `RepairLog` or `Replay`:
it repairs nothing and truncates nothing.

#### Exit codes (`agent-bus log`)

| Code | Meaning | Remedy |
| --- | --- | --- |
| `0` | The **whole** trail was read and every record decoded. Still `0` when a filter matched nothing — an empty result is an answer. | — |
| `1` | The trail is **damaged**, or could not be examined. Every readable record was still printed and every discard was named on stderr. Also covers a **zero-length** `bus.audit` (`wal` reports `file is empty: it has no <N>-byte file header`) and a `bus.audit` that is present but cannot be `stat`ed (EACCES, EIO). | Keep the file; do not truncate it by hand. For the un-`stat`able case the message says explicitly that this is **not** evidence the trail is missing or damaged — check permissions and ownership. |
| `2` | Usage: bad flag, an unexpected positional argument, an empty `-data-dir`, or an unparseable/contradictory `-since`/`-until`/`-min-seq`/`-max-seq`. Nothing was read. | `agent-bus log -h` |
| `3` | The data directory is **locked** by a live process, almost certainly the bus. | Stop the bus, run this, start it again. The trail is append-only, so what you see after a restart is a superset of what you would have seen now. |
| `4` | This data directory holds **no `bus.audit`** at all — so any messages this bus routed have **no provenance record**. Also the code for a `-data-dir` that cannot be `stat`ed or is not a directory. | Expected if the bus has never accepted a message: start it, send one, stop it, retry. If it **has**, the trail is lost and must be restored from backup. This command will not create one — an empty trail written now would look exactly like a bus that never carried anything. |
| `5` | **The trail cannot be AUTHENTICATED. Nothing was read and nothing should be believed.** A refusal *before* the scan, so **no record is printed on this path**. | Below. |

`4` and `5` are deliberately distinct from `1`: "there is no trail", "the trail is broken" and "the
readable part carries no authority in the first place" must never be reported as the same thing. `-h` /
`--help` print the usage text to **stdout** and exit `0`; only errors go to stderr. An unexpected
positional argument is **not echoed back** — it is unvalidated argv on its way to a terminal.

**Exit `5` fires for four states, all saying the same thing — *this reader cannot vouch for these
bytes*:**

- **No `wal-mac.key` in the data directory.** Integrity here is a keyed MAC (invariant 6), so with no
  key not one record can be authenticated. It is also a **safety** check, and this is the bug the
  task's security gate found: `wal.ScanAll` resolves a codec, which resolves a MAC key, and `wal`'s
  `macKeyMayBeCreated` permits **creating** one for exactly the shapes a reader is most likely to be
  pointed at — silently, because `ScanAll` takes no logger. On a directory whose `bus.wal` is intact
  but whose key was lost, one run of this read-only command minted a key and thereby converted
  `wal.ErrMACKeyMissing` (remedy: restore a 64-byte file) into `wal.ErrMACKeyMismatch`, **whose
  documented remedy is to move `bus.wal` aside**. Requiring the key to exist closes the whole class:
  `macKeyFor` only reaches `createMACKey` when `loadMACKey` returns `ErrMACKeyMissing`.
- **`bus.audit` does not declare on-disk format version `2`.** Version-1 frames are authenticated by an
  **unkeyed CRC32C anyone can compute**, and `wal` will happily read a version-1 file, so records an
  attacker authored would print under a header promising provenance, with exit `0` and an empty stderr.
  The security gate did exactly that. Audit records have **only ever been written at version 2**
  (`internal/wal/audit.go`), so such a file was never written by this bus.
- **`bus.audit` does not begin with the audit magic** (`AGNTBUSA`) — not a trail this bus wrote.
- **`bus.audit` is non-empty but shorter than the 12-byte magic+version prefix** — it claims to be
  something and cannot be checked. (A **zero-length** file is deliberately *not* refused here: it
  carries no header to judge and no record to misbelieve, and `wal` already reports it loudly as
  damage — exit `1`.)

A `bus.audit` that **cannot be opened at all** — `EACCES`, `EIO`, a bad mount — is deliberately **not**
in this list: it is exit `1`, "could NOT BE EXAMINED", because exit `5` presupposes we could see the
bytes and judge them. That split is load-bearing and must not be collapsed; see the block comment on
`checkAuditFormatVersion` in `cmd/agent-bus/auditlog.go`.

The remedy on the last three is the same: keep the file, do **not** let the bus append to it, inspect it
out of band, and do not treat its contents as evidence.

#### `--json` shape — NDJSON, one object per line

One record object per line, so it streams and so a consumer can count:

```json
{"audit_index":1,"offset":12,"message_id":"bus-k53jl6eorczuwznc-42","seq":42,"sender":"bus-k53jl6eorczuwznc.agent-alpha","broadcast":false,"recipients":["bus-k53jl6eorczuwznc.agent-beta"],"bus_path":["bus-k53jl6eorczuwznc"],"sent_at":"2026-08-14T09:00:00.123456789Z","size":42,"content_sha256":"<hex>","prepare_index":7}
```

Keys, exactly: `audit_index`, `offset`, `message_id`, `seq`, `sender`, `broadcast`, `recipients`,
`bus_path`, `sent_at`, `size`, `content_sha256`, `prepare_index`. The payload field names mirror `wal`'s
`auditPayload` JSON tags, plus two frame-level locators the payload cannot carry: `audit_index` and
`offset`.

- `sent_at` is **RFC3339Nano, UTC**.
- **`recipients` and `bus_path` are ALWAYS present and are NEVER `null`** — a nil slice is normalised to
  `[]`, so a broadcast emits `"recipients":[]`. A missing key would read as "not recorded" when the
  truth is "recorded, and empty".
- `audit_index` is a **frame locator, not an identity**: a quarantined audit log restarts at `1`, so
  audit indices are not unique across the lifetime of a data directory. **Join on `message_id` or
  `seq`.**
- `offset` is the byte offset of the record's frame header, so a damage report and a record line up
  against the same file.

**CONTRACT: no object other than a record ever carries a `message_id` key.** `scripts/fed-smoke.sh`
(`assert_audit_path`) selects on `.message_id` and `.bus_path` and requires **exactly one** match per
message, so a consumer counting records by `message_id` must not be corruptible by a non-record line.
The two non-record shapes therefore omit it:

```json
{"damaged":true,"path":"./data/bus.audit","audit_index":3,"offset":512,"reason":"…","remedy":"…"}
{"ok":false,"error":"…","remedy":"…","exit_code":5}
```

`{"damaged":true,…}` is emitted **in addition to** the stderr report, never instead of it — a human
watching the terminal and a script parsing stdout must both learn about a discard. `audit_index` is
omitted when the framing scan itself found the damage and there is no record to name; `remedy` is
omitted when empty. `{"ok":false,…}` is the pre-read failure shape and goes to **stdout**, so an agent
that redirected stderr away still gets a parseable answer.

#### Human output

A header naming the file and stating that bodies are not in it, then two-to-four lines per record, then
a count. **Every client-derived string is printed `%q`-quoted** — sender, message id, each recipient and
each bus-path element — and each element of a list is quoted *individually*, never the joined string:
`wal` bounds these fields on emptiness and length only and imposes **no character restriction**, so a
newline in a sender would otherwise forge a whole record line, and an ANSI escape would reach the
terminal. The security gate produced both. An empty `bus_path` renders as `(none)` rather than as a
blank, and a broadcast renders as `broadcast (no recipient list is recorded)`. The footer repeats that
the trail is damaged when it is, and notes that the count covers only the records that could be read.

---

### `agent-bus operator keygen|add|list|revoke|whoami|invite mint|list|revoke|agent list|clear-sessions|remove|status|audit` — the OPERATOR/ADMIN principal (`AUTH-10`, 2026-08-16; `whoami` added by `INVMINT-10`, `invite mint` by `INVMINT-4`, `invite list|revoke` by `INVMINT-5` (all 2026-10-04), `agent clear-sessions` by `AUTH-7` (2026-10-09), `agent remove` by `ADMIN-11` (2026-10-10), `status` by `ADMIN-8` (2026-10-10), `audit` by `ADMIN-7` (2026-10-10), `agent list` by `TUI-36` (2026-10-10))

An **operator** is a bus-scoped identity that is **not an enrolled agent**. It exists so that
operator-only capabilities can be authorised against something an AGENT credential can never satisfy:
if an admin route reused agent authentication, an agent credential would authorise minting the
credentials that CREATE AGENTS, and any enrolled agent could mint itself an unlimited supply of new
identities — invariant 3, collapsed. The principal is therefore distinct **in KIND**: its own id
namespace, its own durable record, its own session table and its own Go principal type
(`auth.OperatorPrincipal`, which an `auth.Principal` cannot satisfy at compile time).

```
agent-bus operator keygen -identity-dir <dir> [-json]
agent-bus operator add    -data-dir <dir> -name <name> -auth-pub <base64>
                          -cert-fingerprint <64 hex> [-label <text>] [-json] [-log-level <lvl>]
agent-bus operator list   [-data-dir <dir>] [-all] [-json] [-log-level <lvl>]
agent-bus operator revoke -data-dir <dir> -id <operator-id> -reason <text> [-json] [-log-level <lvl>]
agent-bus operator whoami -bus-url <https-url> -bus-fingerprint <64 hex>
                          [-bus-fingerprint <64 hex>] -operator-id <operator-id>
                          -identity-dir <dir> [-timeout <dur>] [-json]
agent-bus operator invite mint -out <path|-> [-label <text>] [-ttl <dur>]
                          [-idempotency-key <key>] <whoami's connection flags> [-json]
agent-bus operator invite list   <whoami's connection flags> [-json]
agent-bus operator invite revoke <whoami's connection flags> -id <invite-id> -reason <text> [-json]
agent-bus operator agent list  <whoami's connection flags> [-json]
agent-bus operator agent clear-sessions -id <bus-id>.<name>-<n>
                          [-idempotency-key <key>] <whoami's connection flags> [-json]
agent-bus operator agent remove [-id] <bus-id>.<name>-<n> -reason <text>
                          [-idempotency-key <key>] <whoami's connection flags> [-json]
agent-bus operator status <whoami's connection flags> [-json]
agent-bus operator audit  <whoami's connection flags> [-after <cursor>] [-limit N] [-json]
agent-bus operator audit  <whoami's connection flags> -follow [-after <cursor>] [-limit N]
                          [-interval 2s] [-follow-for <dur>] [-json]
```

`keygen`, `add`, `list` and `revoke` are on the **server** binary, not `agent-busctl` — the minting
authority is filesystem access to the data directory (`DECISIONS.md` E4, the same model as `invite
mint` and `peer`), so no new network-reachable privilege is introduced, and an admin capability does
not go on the agent surface. **`whoami` (`INVMINT-10`) is also on `agent-bus`, not `agent-busctl`,
even though it is ONLINE and speaks HTTP** — `agent-busctl` is the AGENT's client (`AUTH-10`'s
ruling extends to the online commands: an admin capability does not move to the agent surface just
because it now dials out). `agent-bus` already links the exported `client` package, so this adds no
dependency and no new binary; see `cmd/agent-bus/operator_online.go`. **`invite mint` (`INVMINT-4`)
is the same way** — it is on `agent-bus`, never `agent-busctl`, for the identical reason, dialling
out through `client.Operator.MintInvite` (`cmd/agent-bus/operator_invite.go`).

**`add`, `list` and `revoke` require the bus to be STOPPED** — they take the data directory's exclusive
`dirlock`. `keygen` touches no data directory at all. **`whoami` and `invite mint` require the bus to
be RUNNING** — both are ONLINE operator commands: their authority is the operator credential
(`keygen` + `add`), not filesystem access, and both dial the bus over HTTPS (`client.NewOperator` /
`client.Operator.WhoAmI` / `client.Operator.MintInvite`, `client/operator.go`,
`client/operatorinvite.go`).
**`invite list` and `invite revoke` (`INVMINT-5`, 2026-10-04) are ONLINE too**, on the same
connection plumbing (`client.Operator.ListInvites` / `client.Operator.RevokeInvite`,
`client/operatorinviteadmin.go`) — see `#### operator invite list|revoke` below. **There is still no
offline `agent-bus invite revoke`**: revoking an invite minted offline requires starting the bus and
using `agent-bus operator invite revoke`; see `DECISIONS.md` 2026-10-04 "INVMINT-5".
**`agent clear-sessions` (`AUTH-7`, 2026-10-09) is ONLINE too**, same connection plumbing
(`client.Operator.ClearAgentSessions`, `client/operatoragents.go`) — see `#### operator agent
clear-sessions` below. There is no offline form: it exists to replace a bus restart, which needs
the bus stopped and would be no improvement.
**`agent remove` (`ADMIN-11`, 2026-10-10) is ONLINE too**, same connection plumbing and the same
`client.Operator` type (`client.Operator.RemoveAgent`, same `client/operatoragents.go`) — see
`#### operator agent remove` below. There is no offline form either: the removal must reach the
RUNNING roster, which an offline command cannot touch.
**`status` (`ADMIN-8`, 2026-10-10) is ONLINE too**, same connection plumbing and the same
`client.Operator` type (`client.Operator.Status`, `client/operatorstatus.go`) — see `#### operator
status` below. It writes nothing: there is no offline form because there is nothing offline to
read — the counters it reports exist only in the RUNNING bus's memory.
**`audit` (`ADMIN-7`, 2026-10-10) is ONLINE too**, same connection plumbing and the same
`client.Operator` type (`client.Operator.Audit`, `client/operatoraudit.go`) — see `#### operator
audit` below. It writes nothing. This NARROWS, for the operator principal only, the co-located
filesystem-only audit reading `DECISIONS.md` D5 (2026-08-08) established; agents still never get
it. **`audit` has no offline form, and none is needed**: reading a STOPPED bus's trail from the
data directory is already `agent-bus log` (above); `audit` is for the different case — an operator
reading a RUNNING bus's trail over HTTPS, without filesystem access to the data directory at all.
**`agent list` (`TUI-36`, 2026-10-10) is ONLINE too**, same connection plumbing and the same
`client.Operator` type (`client.Operator.ListAgents`, `client/operatoragentslist.go`) — see `####
operator agent list` below. It writes nothing. It reads the OPERATOR's view of the roster (`GET
/v1/operator/agents`), not an agent's own `agent-busctl agents` — built so the TUI's agent picker
(the `ctrl+p` picker in `agent-bus-tui`'s `c` and `x` panes; the CLI subcommands have no picker and
never prompt) can offer ids without an agent identity. There is no offline form: the roster it
lists exists only in the RUNNING bus's memory.

#### `keygen` and `add` are separate on purpose

`keygen` runs on the **operator's** machine. It writes a TLS client certificate through
`client.LoadOrCreateClientCertificate` (`<identity-dir>/client-tls/`) and an Ed25519 session-signing
keypair at `<identity-dir>/operator-auth-key.pem` (PKCS#8 PEM, **0600**, in a **0700** directory), and
prints only the two PUBLIC values `add` consumes: the base64 auth public key and the certificate
fingerprint. **The private keys never leave that machine and the bus never generates them.** Existing
material is **loaded, never overwritten** — regenerating either half would silently invalidate an
operator record the bus already holds while looking like a no-op. A damaged file is an error, not a
regeneration.

#### `-cert-fingerprint` is MANDATORY, unlike an agent's certificate binding

`RosterEntry.CertBindings` may legitimately be empty; an operator's fingerprint may not. Invariant 11's
session/certificate cross-check can only be applied **unnarrowed** if there is always a pair to
cross-check, and an operator with no fingerprint would silently degrade to a bearer token alone. `add`
also **refuses a fingerprint already live-bound to an enrolled AGENT** (and to another operator): one
certificate must never name both, or the collapse above is reachable through the transport instead of
through a permission flag.

#### `add` has no `-operator-id` flag, and none may be added to it

The server is authoritative on every id (invariant 1). Ids are `op:<bus-id>.<name>-<suffix>`, where the
suffix is 16 characters of lowercase base32 over 10 bytes of `crypto/rand` — the same construction
`ids.GenerateBusID` and `invite.GenerateInviteID` use. **Revoking does not free an id**; adding an
operator under a previously-used *name* mints a new suffix and is a **different principal**.
**`whoami`'s `-operator-id` (`INVMINT-10`) does not reopen this** — it never mints or chooses an id;
it only NAMES one `add` already minted, the same way a `--as` flag names an existing agent identity.

#### Revocation

`revoke` **appends** a record (invariant 6: no in-place edits, no deletions) and requires `-reason`
(invariant 6: an operator action must be attributable). **Re-revoking is a legitimate retry**
(invariant 10): it returns the ORIGINAL record, writes nothing, and reports `"unchanged":true`.
`list` hides revoked operators; `list -all` shows them with the instant and the reason.

> **Revocation reaches a RUNNING bus only after a restart, TODAY** — a property of this build, not of
> revocation. There is no online admin route yet, so this offline command is the only writer
> (`whoami`, `INVMINT-10`, changes nothing — it authenticates and reports, it never adds or revokes).
> *Inside* a running server a revocation is refused at the very next request with no restart, because
> `OperatorService.Authenticate` re-reads the registry on every call and `OperatorRegistry.Revoke` drops
> the operator's live sessions synchronously.

#### `whoami` — connect to a running bus as an operator (`INVMINT-10`, 2026-10-04)

`whoami` is the first ONLINE operator command and the connection check every later online command
reuses. `operator invite list|revoke` (`INVMINT-5`, below) now reuses it; `operator invite mint`
(`INVMINT-4`) has not yet landed. It opens (or reuses) an operator session on a RUNNING bus and
reports which operator the credential in `-identity-dir` authenticates as.

```
agent-bus operator whoami -bus-url https://bus.example:8443 \
  -bus-fingerprint <64 hex sha256 of the bus certificate> \
  -operator-id op:bus-….ops-abcdefghijklmnop \
  -identity-dir ~/.agent-bus-operator
```

Each flag has an env fallback (a flag, when given, wins): `-bus-url` / `AGENT_BUS_OPERATOR_URL`,
`-bus-fingerprint` / `AGENT_BUS_OPERATOR_FINGERPRINT` (comma-separated, at most two — one per
certificate during a rotation), `-operator-id` / `AGENT_BUS_OPERATOR_ID`, `-identity-dir` /
`AGENT_BUS_OPERATOR_IDENTITY_DIR`. These are deliberately separate env vars from the AGENT client's
`AGENT_BUS_URL` / `AGENT_BUS_FINGERPRINT` / `AGENT_BUS_IDENTITY` — an operator and an agent on one
machine hold different credentials, and `whoami` picking up an agent's identity directory by
accident would fail in a confusing place.

Transport and auth are both through `client.Operator` (`client/operator.go`), never hand-rolled:
pinned mutual TLS (`client/pin.go`, invariant 11) using the operator's own client certificate, then
the operator session handshake `POST /v1/operator/session/begin` → `POST
/v1/operator/session/complete` → `GET /v1/operator/whoami` (`internal/httpapi/operatorsession.go`,
mounted by `cmd/agent-bus/main.go` as of `INVMINT-8`, commit `ab943c0`). The session is cached in
`<identity-dir>/operator-session.json` (mode `0600`, `client.OperatorSessionFileName`) and reused by
a later run within its lifetime (at most one hour, matching invariant 3's session cap for agents);
sessions do not survive a bus restart, and the client re-handshakes once on a `401`. **`whoami` never
prompts and never does trust-on-first-use** — a missing `-bus-fingerprint` is a usage error (exit
`2`) raised before any network I/O (in `operatorConnFlags.connect`, ahead of `client.NewOperator`), and
a present-but-wrong one is exit `8` with nothing sent. More than two pins is also exit `2`. On exit `8`
the remedy is the OPERATOR's: confirm the fingerprint out of band (`add`'s `bus_cert_fingerprint`, or
the bus's `bus_cert_fingerprint=` startup line); the client's agent-plane remedy, which offers
`agent-busctl pin add <the presented fingerprint>`, is replaced and never shown. It never prints the
session token or any key, in `--json` or human output.

`--json` success: `{"ok":true,"operator_id":"op:…","bus_url":"https://…","session_expires_at":"<RFC3339Nano>","warnings":[…]}`
(`warnings` omitted when empty). Failure uses the same `{"ok":false,"error":…,"remedy":…,"exit_code":N}`
shape every other operator subcommand uses, plus `"warnings":[…]` (omitted when empty) when the client
hit a non-fatal condition before failing.

#### `invite mint` — mint an invite on a running bus (`INVMINT-4`, 2026-10-04)

`invite mint` is the second ONLINE operator command, built on the same `whoami` connection flags and
the same cached operator session. It mints an invite through the operator plane's
`client.(*Operator).MintInvite` (`client/operatorinvite.go`; full contract: `CONTRACTS-AGENT.md`)
against `POST /v1/operator/invites/mint` (`internal/httpapi/operatorinvites.go`), so an operator does
not have to stop the bus the way the offline `agent-bus invite mint` does.

```
agent-bus operator invite mint -out <path|-> [-label <text>] [-ttl <dur>]
                          [-idempotency-key <key>] -bus-url <https-url>
                          -bus-fingerprint <64 hex> -operator-id <operator-id>
                          -identity-dir <dir> [-timeout <dur>] [-json]
```

The invite secret is written **only** to `-out`: a **new** file created `O_EXCL` mode `0600` (an
existing path is refused, never overwritten) before the request is sent, or stdout when `-out` is
`-`. It is never in the `--json` result, the human output, an error, or a log line.

**The blob written to `-out` never carries `-label`**, the same rule as offline `agent-bus invite
mint`'s blob above and for the same reason: an operator note must not travel with the credential.
The `--json` **result** object (below) is a different thing from the blob and still carries
`label`, because that object is operator-facing and never reaches whoever redeems the invite.

**`-idempotency-key`** default: a fresh random key per run. Repeating a run with the key it reported
tells you whether that mint happened — the bus answers with the SAME invite, WITHOUT its secret
(exit `11`): the bus keeps only a digest of the secret, so it cannot be recovered. Two different
`409`s are told apart ONLY by whether the bus set `Retry-After` on them
(`client.ErrInviteMintKeyReused` vs `client.ErrInviteMintInFlight`): a key reused with a different
`-label`/`-ttl` has no `Retry-After` and maps to exit `12`, never retried; a mint still in progress
has `Retry-After` and maps to exit `13` after the client's own retries (up to `maxInviteMintAttempts`
= 4 requests, all under the ONE idempotency key — a retry can never mint a second invite, invariant
10). The bus refusing the mint on its merits (`400`/`429`/`503`) is exit `14`.

**`warnings` can carry more than a connection-level notice.** Since `INVMINT-4-FU-FP-PINSET-WARN`
this command also checks the bus's REPORTED `bus_cert_fingerprint` against the `-bus-fingerprint`
pin set it connected with (`inviteMintFingerprintWarning`, `cmd/agent-bus/operator_invite.go`), and
appends a warning when it is not one of them — because the invite blob carries the REPORTED
fingerprint, not the pin this command connected with, so a redeeming agent ends up pinning whatever
the bus just said. **This never refuses the mint**: the invite is already durable, a certificate
rotation can legitimately report a new fingerprint mid-rollover (invariant 11), and refusing here
would lose the secret for nothing. It applies on **both** exit `0` and exit `11` (both report
`bus_cert_fingerprint`), and the exit code is unchanged either way. **It is checked only by this CLI
command, not by the client library** — `client.Operator.MintInvite` does not compare; an embedder
calling it directly must make the comparison itself (see `CONTRACTS-AGENT.md`).

`-out -` behaviour: stdout IS the invite blob and nothing else — no banner, no trailing JSON object —
so it can be piped straight into `agent-busctl enrol --invite-file -` (the `-` form reads stdin;
`--invite-file /dev/stdin` is REFUSED, because `client.LoadInviteFile` accepts only a regular file).

`--json` success (`operatorInviteMintResult`, `cmd/agent-bus/operator_invite.go`) — **no `invite_secret`
field, ever**:

```json
{"ok":true,"invite_id":"inv-…","bus_id":"bus-…","bus_address":"https://…",
 "bus_cert_fingerprint":"<64 hex>","created_at":"<RFC3339Nano>","expires_at":"<RFC3339Nano>",
 "label":"…","out":"./invite.json","idempotency_key":"opmint-<32 hex>","warnings":["…"]}
```

`label` and `warnings` are omitted when empty. This object is printed only with `-out <path>`. With
`-out -`, stdout carries only the blob, with or without `-json`; without `-json` a one-line summary
naming the invite id (never the secret) goes to stderr. Warnings (including the pin-set warning above)
go to stderr as `agent-bus operator invite mint: warning: …` lines on that path **with or without
`-json`**, since no JSON result object exists there to carry them.

The exit-`11` shape (`secret_unavailable`, a RETRY naming the invite the key already minted):

```json
{"ok":false,"invite_id":"inv-…","bus_id":"bus-…","bus_address":"https://…",
 "bus_cert_fingerprint":"<64 hex>","created_at":"<RFC3339Nano>","expires_at":"<RFC3339Nano>",
 "idempotency_key":"opmint-<32 hex>","secret_unavailable":true,
 "error":"idempotency key … already minted invite …; the bus no longer has its secret, so no invite blob was written",
 "remedy":"…revoke invite … and mint a new invite: omit -idempotency-key, or pass a new one",
 "exit_code":11,"warnings":["…"]}
```

`warnings` is omitted here too when empty — the same field, and the same fingerprint-pin-mismatch
check described above, apply on this RETRY path as much as on a fresh mint.

Every other failure (exit `1`, `2`, `7`-`10`, `12`-`14`) uses the same `{"ok":false,"error":…,
"remedy":…,"exit_code":N}` shape as every other operator subcommand.

Offline `agent-bus invite mint` is unchanged by this and remains the bootstrap path: it is the only
way onto a bus with no operator credential yet, and the only way while the bus is stopped.

#### Flags — CONTRACT

| Flag | Default | Meaning |
| --- | --- | --- |
| `-data-dir` | `./data` | The bus's data directory, for `add`/`list`/`revoke`. **Never created**, and neither is any part of the bus identity in it — it must already hold the `bus-id` file (exit `4` otherwise, with nothing written, not even `bus.lock`). Takes the directory's exclusive `dirlock`, so **the bus must be stopped**. |
| `-identity-dir` | *(none — REQUIRED)* | `keygen`, `whoami` and `invite mint` (the last two read it identically). For `keygen` it is the **operator's own machine**, not the bus host: receives `client-tls/` (via `client.LoadOrCreateClientCertificate`) and `operator-auth-key.pem`, created `0700`; an existing directory looser than that is **tightened to `0700` and the change is warned about**, naming both modes; existing material is LOADED, never overwritten. For `whoami` (`INVMINT-10`) it is READ, never created: the directory `keygen` wrote, and the one place whoami writes is the session cache `operator-session.json` inside it (mode `0600`). An AGENT identity directory has no `operator-auth-key.pem` and is refused (exit `10`). |
| `-name` | *(none — REQUIRED)* | `add` only. Matches `^[a-z0-9][a-z0-9_-]{0,63}$`. It is the human half of the minted id, **not** the id: the same name added twice yields two different principals. |
| `-auth-pub` | *(none — REQUIRED)* | `add` only. The operator's Ed25519 **session-signing public key**, standard base64, exactly 32 bytes decoded. Printed by `keygen`. Distinct from the TLS key — see the two-keys note above. |
| `-cert-fingerprint` | *(none — REQUIRED)* | `add` only. 64 lowercase hex = SHA-256 over the operator's client-certificate DER. **Mandatory**, unlike an agent's binding; refused if already live on an enrolled agent or another operator. |
| `-id` | *(none — REQUIRED)* | `revoke` only. The full `op:<bus-id>.<name>-<suffix>`. An agent id is refused — the namespaces are structurally disjoint. |
| `-reason` | *(none — REQUIRED)* | `revoke` only. **Required, not optional**: invariant 6 wants an operator action attributable, and an unattributed revocation is the one an incident review cannot reconstruct. Durable, and rendered with `%q` in human output so a control-sequence-bearing reason cannot reach a terminal. |
| `-label` | *(empty)* | `add` only. An operator note recorded on the principal. Shown by `list`; it authorises nothing. |
| `-all` | off | `list` only. Include REVOKED operators, with the revocation instant and reason. |
| `-bus-url` | *(none — REQUIRED)* | `whoami` (`INVMINT-10`) and `invite mint` (`INVMINT-4`). The running bus's `https://` URL. Env `AGENT_BUS_OPERATOR_URL`. |
| `-bus-fingerprint` | *(none — REQUIRED)* | `whoami` and `invite mint`. SHA-256 of the bus certificate, 64 lowercase hex, as `add` printed it (`bus_cert_fingerprint`) or as the bus logs it at startup. Repeatable — give it twice during a certificate rotation (`client.MaxBusPins`). **No trust-on-first-use** (invariant 11): a missing value is exit `2`, a wrong one is exit `8` with nothing sent. Env `AGENT_BUS_OPERATOR_FINGERPRINT` (comma-separated, at most two). |
| `-operator-id` | *(none — REQUIRED)* | `whoami` and `invite mint`. NAMES the id `add` printed; it selects an id the bus already minted and can never choose one (contrast `add`, which has no `-operator-id` flag at all — see below). Env `AGENT_BUS_OPERATOR_ID`. |
| `-timeout` | `30s` (`client.DefaultOperatorTimeout`) | `whoami` and `invite mint`. Bound on the whole command, handshake and retries included. Must be positive (exit `2` otherwise). |
| `-out` | *(none — REQUIRED)* | `invite mint` only (`INVMINT-4`). Where the invite blob is written: a **new** file, `O_EXCL` mode `0600` (an existing path is refused, exit `2`), or `-` for stdout. Created BEFORE the mint request is sent. |
| `-label` | *(empty)* | `invite mint` only. An operator note recorded with the invite, at most 128 bytes; never in the `-out` blob or the invite itself, so it never reaches whoever redeems it — it is in the `--json` result (`label`, below) and shown by `agent-bus operator invite list`. Distinct from `add`'s `-label`, which labels an operator record instead. |
| `-ttl` | `0` = bus default (24h) | `invite mint` only. Invite lifetime, whole seconds (e.g. `30m`, `2h`); refused above the bus maximum (168h) rather than clamped. |
| `-idempotency-key` | generated per run | `invite mint` only. 1-128 bytes of `[A-Za-z0-9._-]`. Repeating a run with the key it reported answers whether that mint happened — exit `11`, naming the invite, with no secret. |
| `-json` | off | *(all six)* Emit one JSON object on **stdout** — for success **and** failure, so a caller that discarded stderr still gets a parseable answer. |
| `-log-level` | `warn` | *(`add`, `list`, `revoke` — NOT `keygen`, `whoami` or `invite mint`)* Severity floor for recovery/durability lines on stderr (`debug`, `info`, `warn`, `error`). `keygen` opens no log and has neither this nor `-data-dir`; `whoami` and `invite mint` open no durability log either. |

**`add` has no `-operator-id` flag and none may be added to it** — see above; `MintOperatorID` has no
parameter for one, which makes it structural rather than a rule this file has to remember. `whoami`'s
`-operator-id` is a different flag on a different, later-added command (`INVMINT-10`) that only
NAMES an id `add` already minted.

#### Exit codes (`agent-bus operator`) — CONTRACT

> **REACHABLE FROM `argv` since `AUTH-10-WIRING` (2026-08-21) — this caveat has been REVERSED.**
> It read "**NOT REACHABLE FROM `argv` TODAY (2026-08-16)**", said `cmd/agent-bus/main.go` "does not
> dispatch `os.Args[1] == "operator"`" so **every** surface in this section "falls through to the
> server's flag parser and is refused as an unexpected argument", and warned that the codes below
> "are not yet the codes a command run at a prompt returns, because the command does not run".
> **Every clause of that is now false.** `main.go` dispatches `operator` beside `invite`, `peer`,
> `key` and `log`, `agent-bus -h` announces the subcommand, and the table below IS what a command run
> at a prompt returns — including `operator revoke`, the only revocation mechanism in the design.
> `TestOperatorSubcommandIsReachableFromArgv` (`cmd/agent-bus/operatorwiring_test.go`) proves it by
> driving the **compiled binary** through `add`, `list` and `revoke`. `cmd/agent-bus/operator_test.go`
> calls `runOperatorCommand` directly and stayed green for the whole period the command could not be
> typed, which is exactly why it could not have caught this.
>
> **Not softened by any of that:** `add`, `list` and `revoke` take the data directory's exclusive
> lock, so **the bus must be stopped** (exit `3` otherwise). A revocation is therefore in effect from
> the next start rather than on a running bus. **Correction, `INVMINT-10` (2026-10-04): the clause
> that used to end this paragraph — "no HTTP route consumes an operator principal yet" — is now
> FALSE and is struck rather than silently removed.** `INVMINT-8` (commit `ab943c0`) mounted `POST
> /v1/operator/session/begin`, `POST /v1/operator/session/complete` and `GET /v1/operator/whoami`
> (`internal/httpapi/operatormount.go`, `internal/httpapi/operatorsession.go`), and `agent-bus
> operator whoami` (`INVMINT-10`, below) is a non-test caller of all three. What is still true: that
> route set only AUTHENTICATES and REPORTS — there is still no HTTP route that adds or revokes an
> operator, so revocation still reaches a running bus only after a restart.

Codes `0`–`6` are numbered to **match** `invite` and `peer`, so an operator scripting against all
three needs one table. Codes `7`–`10` are **appended** by `INVMINT-10` for the ONLINE commands
(`whoami`, and `invite mint` which shares the same connection path) and do not reuse or renumber
anything above. Codes `11`–`14` are **appended** by `INVMINT-4`, specific to `invite mint`, and
likewise do not renumber anything above.

| Code | Meaning | Remedy |
|---|---|---|
| `0` | Success. | — |
| `1` | The command failed. | Read the message. |
| `2` | Usage: bad flag, unknown subcommand, positional argument, invalid `-name`/`-auth-pub`/`-cert-fingerprint`/`-id`, or a missing required flag (including `-reason` on `revoke`). Nothing is written. | `agent-bus operator -h` |
| `3` | The data directory is locked — a bus is running. | Stop the bus, run the command, start it again. |
| `4` | The data directory does not hold a usable bus identity (missing, not a directory, or no `bus-id` file). **Nothing is written**, including no `bus.lock`. | Start the bus once if it has never run; restore `bus-id` from backup if it has. |
| `5` | The named operator is not registered. | `agent-bus operator list -all` |
| `6` | (`list` only) The data directory holds no `wal-mac.key`, so the write-ahead log cannot be authenticated (invariant 6); the operator registry was **NOT read** and **no key was created**. **Nothing is written**, including no `bus.lock` — the refusal is pre-lock. Deliberately not `5`: `log`/`outbox` use `5` for "unverifiable", but `5` is already "operator not registered" here, and one code with two meanings breaks a scripted caller. | Restore `wal-mac.key` from backup; do not start the bus or let anything mint a key here first (a fresh key turns a recoverable "missing" into an unrecoverable "mismatch"). |
| `7` | (`whoami` and `invite mint`; `INVMINT-10`) The bus could not be reached: connection refused, timeout, DNS failure, or a TLS failure that is NOT a pin mismatch. | Check `-bus-url` and that the bus is running. |
| `8` | (`whoami` and `invite mint`) The bus certificate failed the pin check — a different certificate from `-bus-fingerprint`, no certificate at all, or the pinned one outside its validity window. **Nothing was sent.** | Confirm the fingerprint out of band (`add`'s `bus_cert_fingerprint`, or the bus's startup log); never re-pin to whatever answered. |
| `9` | (`whoami` and `invite mint`) The bus refused the operator credential: HTTP `401`/`403` — unknown operator id, a revoked operator, or a client certificate that is not the one registered for this operator. **One code for all three, indistinguishable by design** (the same shape as invariant 10's `409 no-matching-reservation`). | Re-check `-operator-id` and the identity directory; re-run `operator add` if the operator was never registered. |
| `10` | (`whoami` and `invite mint`) `-identity-dir` is not a usable operator identity — missing, incomplete (an AGENT identity directory has no `operator-auth-key.pem` and is refused here), or its permissions expose a key or the session cache. **Refused before any network I/O.** | `agent-bus operator keygen` + `operator add`, or fix the directory's permissions. |
| `11` | (`invite mint` only, `INVMINT-4`) The idempotency key **already minted** an invite (a retry). The bus names that invite but no longer has its secret, so **no blob was written**. | Revoke that invite (`agent-bus operator invite revoke`, `INVMINT-5`, where available) and mint again with a new key. |
| `12` | (`invite mint` only) The idempotency key was used before with a **different** `-label` or `-ttl` (HTTP `409`, no `Retry-After`) — a protocol violation. **Nothing was minted, never retried.** | Use a new key (omit `-idempotency-key`), or resend with the ORIGINAL label and ttl. |
| `13` | (`invite mint` only) A mint with this idempotency key was still **in progress** on the bus after every retry (HTTP `409` WITH `Retry-After`). | Repeat the SAME command with the SAME key shortly. |
| `14` | (`invite mint` only) The bus refused the mint on its merits: an invalid `-label`/`-ttl` (`400`), the open-invite cap (`429`), or a full invite table (`503`). **Nothing was minted.** | Read the message; for `429`/`503`, revoke unused invites or retry later. |

Codes `7`-`10` — bus unreachable, pin mismatch, operator rejected, unusable identity directory —
also apply to `invite mint`: it shares `whoami`'s connection flags and its `operatorConnFlags.connect`
path, so the same four refusals are reachable before the mint request is ever sent.

#### `--json` shapes — CONTRACT

Success and failure **both** go to **stdout**, so an agent that redirected stderr away still gets a
parseable answer, and `ok` is the one field to branch on.

```json
{"ok":true,"identity_dir":"…","cert_path":"…","cert_key_path":"…","auth_key_path":"…",
 "auth_pub":"<base64 std>","cert_fingerprint":"<64 hex>","created_cert":true,"created_auth_key":true,
 "warnings":["…"]}

{"ok":true,"bus_id":"bus-…","operators":[
  {"operator_id":"op:bus-….ops-<16 base32>","name":"ops","auth_pub":"<base64 std>",
   "cert_fingerprint":"<64 hex>","label":"…","created_at":"<RFC3339Nano>",
   "revoked_at":"<RFC3339Nano>","revoked_reason":"…"}],"unchanged":false,
 "bus_cert_fingerprint":"<64 hex>","warnings":["…"]}

{"ok":false,"error":"…","remedy":"…","exit_code":3}
```

`label`, `revoked_at`, `revoked_reason`, `unchanged`, `bus_cert_fingerprint` and `warnings` are
omitted when empty/false. `bus_cert_fingerprint` (`INVMINT-10`, 2026-10-04) is set by `add` only: the
SHA-256 of the certificate at `<data-dir>/bus-tls.crt`, read read-only and never minted. It is empty
(with a warning explaining why) when that file is missing, unparseable, or its `CommonName` does not
match this data directory's bus id. This is the value to pass as `operator whoami -bus-fingerprint`
— how the operator pins the bus **without** trust-on-first-use (invariant 11), the same role the
fingerprint plays in an invite blob.

`whoami`'s own success shape (`--json`) is separate from the `add`/`list`/`revoke` shape above and
carries no `bus_id`/`operators` fields:

```json
{"ok":true,"operator_id":"op:bus-….ops-<16 base32>","bus_url":"https://…",
 "session_expires_at":"<RFC3339Nano>","warnings":["…"]}
```

`warnings` is omitted when empty; `whoami` failure uses the same `{"ok":false,"error":…,"remedy":…,
"exit_code":N}` shape as every other operator subcommand, with a code from the `7`–`10` range above
(or `2` for a usage/config error from the client, and `1` for anything else: a server error, or
version skew — a bus without the operator routes answers `404`).

**No secret is ever printed by any of these** — every value crossing the boundary is a public key or
a digest, and `whoami` additionally never prints the session token.

**`warnings` is a REQUIRED read, not decoration**, and it is in the JSON document rather than only on
stderr so an agent running with `2>/dev/null` still sees it (the rule `inviteBlob.TransportInsecure`
follows). What it carries today:

| Command | Warning |
|---|---|
| `keygen` | The identity directory was **loose** (any bit in `0o077`): it is tightened to `0700` and the mode it *was* is named, because directory **write** permission is enough for another local user to REPLACE `operator-auth-key.pem` — the file's `0600` protects its contents, not which key is there. If the chmod fails, the warning says so and the command still succeeds. |
| `keygen` | **Existing material was REUSED** (`created_cert:false`): nothing was regenerated. Check the directory belongs to an operator and to nobody else — pointing `-identity-dir` at an **agent's** directory binds one certificate to both planes, which `add` then refuses. |
| `keygen` | The certificate is outside its validity window. |
| `add` | The fingerprint was held by a **REVOKED** operator. A revoked binding constrains nothing, so the add SUCCEEDS and the new operator is live on the same certificate — right after an administrative revocation, wrong if the laptop was stolen. The warning names the revoked operator id, instant and reason. |
| `add` | (`INVMINT-10`) `<data-dir>/bus-tls.crt` is missing, unparseable, or its `CommonName` does not name this data directory's bus id. The add still SUCCEEDS and the record is durable; `bus_cert_fingerprint` is omitted and the warning says why, naming the path. |

**`add`'s human output (`INVMINT-10`)** prints the fingerprint and a ready-to-copy next command when
it has one:

```
  bus cert fingerprint  <64 hex>

  agent-bus operator whoami -bus-url https://<bus-host>:<port> -bus-fingerprint <64 hex> -operator-id op:bus-….ops-<16 base32> -identity-dir <operator identity dir>
```

The line is printed only when `bus_cert_fingerprint` is non-empty and exactly one operator was
added; `<bus-host>:<port>` and `<operator identity dir>` are left as placeholders for the operator to
fill in — `add` runs on the bus host and has no way to know the URL the operator will reach it on,
or which directory on the operator's own machine `keygen` wrote to.

#### `operator invite list|revoke` — invites on a RUNNING bus, as an operator (`INVMINT-5`, 2026-10-04)

```
agent-bus operator invite list   <connection flags> [-json]
agent-bus operator invite revoke <connection flags> -id <invite-id> -reason <text> [-json]
```

Source: `cmd/agent-bus/operator_invite_admin.go`, dispatched from `operator.go`'s `invite` case.
Both are ONLINE, like `whoami`, and share its connection plumbing and its session cache
(`client.Operator`, `client/operatorinviteadmin.go`) — there is no separate handshake. `list` calls
`GET /v1/operator/invites`, paging through every page the bus returns; `revoke` calls `POST
/v1/operator/invites/revoke`. Neither takes the data directory's `dirlock`: both go over HTTPS to a
RUNNING bus, and `list` writes nothing there either.

**Connection flags — identical to `whoami`'s, with identical env fallbacks:** `-bus-url` /
`AGENT_BUS_OPERATOR_URL`, `-bus-fingerprint` / `AGENT_BUS_OPERATOR_FINGERPRINT` (repeatable, at most
two), `-operator-id` / `AGENT_BUS_OPERATOR_ID`, `-identity-dir` / `AGENT_BUS_OPERATOR_IDENTITY_DIR`,
`-timeout` (default `30s`). See the `whoami` flags table above for each one's exact meaning; this
command adds only the two below.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-id` | *(none — REQUIRED for `revoke`)* | The invite id to revoke (`inv-<base32>`), as `operator invite list` prints it. A malformed id is exit `2`. |
| `-reason` | *(none — REQUIRED for `revoke`)* | Why it is revoked, 1-128 bytes of UTF-8 with no control characters. Recorded on the invite record itself (`revoked_reason`). WHO revoked it is NOT recorded on the invite — there is no revoker field on this record, for any invite — only the bus's own log line names the operator; see `CONTRACTS-ONDISK.md`'s invite-record entry for why. |
| `-json` | off | *(both)* Emit one JSON object on **stdout**, success or failure — the same discipline as every other operator subcommand. |

**`list`** prints every invite the bus retains, oldest first: id, state (`open`, `expired`,
`redeemed`, `revoked` — `expired` is `list`'s own rendering of `state=="open"` with `expired:true`,
never a fifth wire state), expiry, who redeemed it (an agent id) and when it was revoked and why
(never WHO revoked it — see below), and the label, if any. **It never prints a secret** — the bus
holds only a digest and sends none on this route either. Human output and every operator-text field
(label, reason, `minted_by`, `redeemed_by`) pass through `client.TerminalSafe` before reaching the
terminal (the same discipline every operator command text field gets).

**`revoke`** withdraws one UNREDEEMED invite, durably, before the command exits (invariant 4; the
HTTP 200 is not written until the revocation is fsynced). Revoking an **already-revoked** invite
succeeds again and reports the ORIGINAL revocation (`already_revoked:true` in `--json`, and the
original reason, never this call's); it is safe to retry (invariant 10), **and this is NOT a
409** — see `CONTRACTS-HTTP.md`'s revoke-route section for why re-revoking under a different reason
does not overwrite the record. **Neither the `list` nor the `revoke` response ever names WHO revoked
an invite** — there is no revoker field on the invite record at all (`CONTRACTS-ONDISK.md`); the
revoking operator's id is in the bus's own log, not in anything this command can read. A
**REDEEMED** invite is refused (exit `16`, `error_code:
"invite_already_redeemed"`) and nothing changes: revocation does not reach the agent that invite
already enrolled (`DECISIONS.md` E5) — remove that agent instead (`agent-bus operator revoke`, a
different command, offline, on the AGENT roster, unrelated to this one). An **unknown** id is exit
`15`, `error_code: "invite_unknown"`. A revocation or redemption of the same invite already in
flight is exit `17`, `error_code: "invite_busy"` — retry.

**Exit codes — the `agent-bus operator` table; `15`-`17` are APPENDED after `invite mint`'s
`11`-`14` and are used only by `invite revoke`:**

| Code | Meaning |
| --- | --- |
| `0` | Success — including a `revoke` of an already-revoked invite. |
| `1` | Failed for any other reason (an unexpected bus response, a 5xx, a 400 the client did not pre-check). |
| `2` | Usage: bad flag, missing `-id` or `-reason` on `revoke`, or a malformed invite id. Nothing is written. |
| `7` | The bus could not be reached. |
| `8` | The bus certificate failed the pin check; nothing was sent. |
| `9` | The bus refused the operator credential. |
| `10` | `-identity-dir` is not a usable operator identity. |
| `15` | (`revoke`) The bus has no invite with that id (never minted there, or past its retention window). Nothing changed. `-json` `error_code`: `invite_unknown`. |
| `16` | (`revoke`) The invite was already redeemed; revoking it would not reach the agent it enrolled (`DECISIONS.md` E5). Nothing changed. `error_code`: `invite_already_redeemed`. |
| `17` | (`revoke`) A redemption or revocation of that invite was in progress. Nothing changed by this call; retry. `error_code`: `invite_busy`. |

**`--json` shapes.** Success, both commands, on **stdout**:

```json
{"ok":true,"bus_url":"https://…","invites":[
  {"invite_id":"inv-…","bus_id":"bus-…","state":"open","expired":false,"label":"…",
   "created_at":"<RFC3339Nano>","expires_at":"<RFC3339Nano>","minted_by":"op:…",
   "redeemed_at":"<RFC3339Nano>","redeemed_by":"bus-….agent-…",
   "revoked_at":"<RFC3339Nano>","revoked_reason":"…"}],
 "warnings":["…"]}

{"ok":true,"already_revoked":false,
 "invite":{"invite_id":"inv-…", "...": "… same shape as one element of invites above …"},
 "warnings":["…"]}
```

Every field on an invite that does not apply to its current state is omitted (`omitempty`); `list`'s
`invites` is `[]`, never `null`, when the bus retains none. `warnings` is omitted when empty.
Failure, either command, uses the SAME `{"ok":false,"error":…,"remedy":…,"exit_code":N}` shape every
other operator subcommand uses, **plus `"error_code"`** when the refusal is one of the three stable
reasons above (`operatorInviteFailJSON`, `cmd/agent-bus/operator_invite_admin.go`) — omitted for a
connection-level failure (exit `7`-`10`) or a bare usage error, where there is no bus answer to carry
a reason code.

**No secret is ever printed by either command** — the bus holds only a digest and never sends one on
this surface, matching `whoami` and the mint route.

#### `operator agent list` — list every agent enrolled on a RUNNING bus, as an operator (`TUI-36`, 2026-10-10)

```
agent-bus operator agent list <connection flags> [-json]
```

Source: `cmd/agent-bus/operator_agent.go`'s `runOperatorAgentList`, dispatched from
`runOperatorAgent`'s `list` case, same file and dispatch as `clear-sessions`/`remove` below.
ONLINE, same connection plumbing and session cache as `whoami`/`invite list|revoke`
(`client.Operator.ListAgents`, `client/operatoragentslist.go`) — there is no separate handshake.
Calls `GET /v1/operator/agents`, paging at the client's maximum page size until the roster is
exhausted (bounded at 64 pages). Takes no data-directory lock: it goes over HTTPS to a RUNNING
bus. **It writes nothing.** Built mainly so the TUI's `ctrl+p` picker (in `agent-bus-tui`'s `c`
and `x` panes; `agent clear-sessions` and `agent remove` themselves have no picker and never prompt)
can offer ids read with the OPERATOR credential; it is also usable directly.

**Connection flags — identical to `whoami`'s, with identical env fallbacks:** `-bus-url` /
`AGENT_BUS_OPERATOR_URL`, `-bus-fingerprint` / `AGENT_BUS_OPERATOR_FINGERPRINT` (repeatable, at most
two), `-operator-id` / `AGENT_BUS_OPERATOR_ID`, `-identity-dir` / `AGENT_BUS_OPERATOR_IDENTITY_DIR`,
`-timeout` (default `30s`). `list` takes no other flag besides `-json`; a bare argument is a usage
error (exit `2`).

Metadata only: each agent's FULLY-QUALIFIED id, the name it enrolled under, and when the bus
accepted the enrolment — no key, certificate, session or liveness is sent. Human output, one line
per agent, sorted by id:

```
bus-….agent-1  name agent  enrolled 2026-10-10T12:00:00Z
bus-….agent-2  name agent  enrolled 2026-10-10T12:05:00Z
```

or, with no agent enrolled:

```
No agents are enrolled on https://127.0.0.1:8443.
```

**Exit codes — the shared `agent-bus operator` table; no new code was added:**

| Code | Meaning |
| --- | --- |
| `0` | Success — including an empty roster. |
| `1` | Failed for any other reason, including a bus that predates `TUI-36` (the route answers 404). |
| `2` | Usage: bad flag or an unexpected bare argument. |
| `7` | The bus could not be reached. |
| `8` | The bus certificate failed the pin check; nothing was sent. |
| `9` | The bus refused the operator credential. |
| `10` | `-identity-dir` is not a usable operator identity. |

**`--json` shape.** Success, on **stdout**:

```json
{"ok":true,"bus_url":"https://127.0.0.1:8443","count":2,
 "agents":[{"agent_id":"bus-….agent-1","name":"agent","enrolled_at":"<RFC3339Nano>"},
           {"agent_id":"bus-….agent-2","name":"agent","enrolled_at":"<RFC3339Nano>"}],
 "warnings":["…"]}
```

`warnings` is omitted when empty; `agents` is `[]`, never `null`, on an empty roster. Failure uses
the same `{"ok":false,"error":…,"remedy":…,"exit_code":N}` shape every other operator subcommand
uses.

**No secret is ever printed** — the bus answers with ids, names and timestamps only, never a
token, key or certificate, matching `whoami`/`status`.

**This command never prompts.**

#### `operator agent clear-sessions` — unstick ONE agent on a RUNNING bus, as an operator (`AUTH-7`, 2026-10-09)

```
agent-bus operator agent clear-sessions -id <bus-id>.<name>-<n>
                          [-idempotency-key <key>] <connection flags> [-json]
```

Source: `cmd/agent-bus/operator_agent.go`, dispatched from `operator.go`'s `agent` case. ONLINE,
like `whoami` and `invite list|revoke`, and shares their connection plumbing and session cache
(`client.Operator.ClearAgentSessions`, `client/operatoragents.go`) — there is no separate
handshake. Calls `POST /v1/operator/agents/sessions/clear`. Takes no data-directory lock: it goes
over HTTPS to a RUNNING bus. **There is no offline form** — an offline command needs the bus
stopped, which is exactly the restart this command replaces (`DECISIONS.md`, 2026-10-09 "AUTH-7").

Added after an agent reached its per-agent session cap of 32 on 2026-08-15 and the only remedy was
restarting the bus, which dropped every agent's sessions. This command drops ONE agent's sessions
instead; the agent stays enrolled and re-handshakes with its own key, and nobody else on the bus is
affected.

**Connection flags — identical to `whoami`'s, with identical env fallbacks:** `-bus-url` /
`AGENT_BUS_OPERATOR_URL`, `-bus-fingerprint` / `AGENT_BUS_OPERATOR_FINGERPRINT` (repeatable, at most
two), `-operator-id` / `AGENT_BUS_OPERATOR_ID`, `-identity-dir` / `AGENT_BUS_OPERATOR_IDENTITY_DIR`,
`-timeout` (default `30s`).

| Flag | Default | Meaning |
| --- | --- | --- |
| `-id` | *(none — REQUIRED)* | The target agent's FULLY-QUALIFIED id, `<bus-id>.<name>-<n>` (invariant 2). A bare name, or an id with surrounding whitespace, is exit `2`. |
| `-idempotency-key` | *(generated)* | The key to send the clear under — 1-128 bytes of `[A-Za-z0-9._-]`; generated with `crypto/rand` when omitted, and printed back either way. Repeating the command with the SAME key returns the original counts with `replayed:true` and clears nothing again. |
| `-json` | off | Emit one JSON object on **stdout**, success or failure — the same discipline as every other operator subcommand. |

Clearing an agent that holds no sessions succeeds and reports `0` for both counts. The bus logs the
operator id, the agent id and the counts; it never logs a token. A request the agent had already
started (a parked `watch`, say) runs to completion — the clear only affects the NEXT request. Human
output on success:

```
Cleared 2 active session(s) and 0 pending challenge(s) of bus-….agent-1 at 2026-10-09T12:00:00Z. The agent stays enrolled and must handshake again.
idempotency key: opclear-<32 hex>
```

and on a replay:

```
Sessions of bus-….agent-1 were already cleared at 2026-10-09T12:00:00Z under idempotency key opclear-<32 hex> (2 active, 0 pending); nothing more was cleared.
```

An unknown agent id is exit `18`, `error_code: "agent_unknown"`, and nothing changes. An
idempotency key already used for a DIFFERENT agent is exit `19`, `error_code:
"idempotency_key_reused"`, and nothing changes — use a new key, or re-send the ORIGINAL agent id
under the ORIGINAL key to learn what that clear did.

**Exit codes — `18`-`19` are APPENDED after `invite revoke`'s `17` and are used only by `agent
clear-sessions`:**

| Code | Meaning |
| --- | --- |
| `0` | Success — including `0` sessions cleared, and a replayed clear. |
| `1` | Failed for any other reason, including the bus refusing at capacity (`503`, the remembered-key table full): retry later. |
| `2` | Usage: bad flag, missing or unqualified `-id`, or a malformed idempotency key. Nothing is written. |
| `7` | The bus could not be reached. |
| `8` | The bus certificate failed the pin check; nothing was sent. |
| `9` | The bus refused the operator credential. |
| `10` | `-identity-dir` is not a usable operator identity. |
| `18` | The bus has no enrolled agent with that id. Nothing changed. `-json` `error_code`: `agent_unknown`. |
| `19` | The idempotency key was already used for a different agent. Nothing changed. `error_code`: `idempotency_key_reused`. |

**`--json` shapes.** Success, on **stdout**:

```json
{"ok":true,"bus_url":"https://…","agent_id":"bus-….agent-1","active_sessions_cleared":2,
 "pending_challenges_cleared":0,"cleared_at":"<RFC3339Nano>","replayed":false,
 "idempotency_key":"opclear-…","warnings":["…"]}
```

`warnings` is omitted when empty. Failure uses the same `{"ok":false,"error":…,"remedy":…,
"exit_code":N}` shape every other operator subcommand uses, **plus `"error_code"`** for the two
stable reasons above (omitted for a connection-level failure, exit `7`-`10`, or a bare usage
error) and **`"idempotency_key"`** — the key the clear was sent under, so a caller can repeat the
exact same request to learn what happened, present on every failure once a key exists (generated
or given), including a network failure where the request may never have reached the bus.

**No secret is ever printed** — the bus answers with session counts only, never a token, matching
`whoami` and `invite list|revoke`.

**This is not something an agent can do.** No agent credential reaches this route or the service
method behind it (`internal/auth/clearsessions.go`); there is no `agent-busctl` subcommand for it,
and no path lets one agent clear another agent's sessions.

#### `operator agent remove` — remove ONE agent from a RUNNING bus, as an operator (`ADMIN-11`, 2026-10-10)

```
agent-bus operator agent remove [-id] <bus-id>.<name>-<n> -reason <text>
                          [-idempotency-key <key>] <connection flags> [-json]
```

Source: `cmd/agent-bus/operator_agent.go`, dispatched from `operator.go`'s `agent` case, same file
and same dispatch as `clear-sessions` above. ONLINE, same connection plumbing and session cache as
`whoami`/`invite list|revoke`/`clear-sessions` (`client.Operator.RemoveAgent`,
`client/operatoragents.go`) — there is no separate handshake. Calls `POST
/v1/operator/agents/remove`. Takes no data-directory lock: it goes over HTTPS to a RUNNING bus.
**There is no offline form.**

`-id` may be given as the first bare argument instead of the flag: `operator agent remove
<fq-id> -reason "..."` and `operator agent remove -id <fq-id> -reason "..."` are equivalent; giving
it both ways is a usage error (exit `2`).

AUTH-4 (2026-08-22) shipped self-leave only and deferred removing ANOTHER agent to "a different
authority model" — the operator credential. This command durably removes the named agent from the
roster: the removal is written and fsynced BEFORE the command reports success, then the agent's
sessions are dropped at once and its liveness is tombstoned, in Leave's order. The agent can no
longer authenticate or handshake. **Its id is NEVER reissued** — bringing it back needs a new
invite and gets a new id, never the old one.

**Connection flags — identical to `clear-sessions`'s, with identical env fallbacks:** `-bus-url` /
`AGENT_BUS_OPERATOR_URL`, `-bus-fingerprint` / `AGENT_BUS_OPERATOR_FINGERPRINT` (repeatable, at most
two), `-operator-id` / `AGENT_BUS_OPERATOR_ID`, `-identity-dir` / `AGENT_BUS_OPERATOR_IDENTITY_DIR`,
`-timeout` (default `30s`).

| Flag | Default | Meaning |
| --- | --- | --- |
| `-id` | *(none — REQUIRED, or give it as the bare first argument)* | The target agent's FULLY-QUALIFIED id, `<bus-id>.<name>-<n>` (invariant 2). A bare name, or an id with surrounding whitespace, is exit `2`. |
| `-reason` | *(none — REQUIRED)* | Why the agent is removed: 1-128 bytes of UTF-8 with no control characters. The bus logs it with your operator id and the agent id; it is NEVER stored on disk. Missing or invalid is exit `2`. |
| `-idempotency-key` | *(generated)* | The key to send the removal under — 1-128 bytes of `[A-Za-z0-9._-]`; generated with `crypto/rand` when omitted, and printed back either way. Repeating the command with the SAME key, agent id and reason returns the original result with `replayed:true` and removes nothing again. |
| `-json` | off | Emit one JSON object on **stdout**, success or failure. |

This command **never prompts for confirmation** — confirmation belongs to the TUI (invariant 7;
`TUI-33`), not the CLI. Human output on success:

```
Removed bus-….agent-1 from the roster at 2026-10-10T12:00:00Z and dropped 2 session(s). Its id is never reissued; to return it needs a new invite and gets a new id.
idempotency key: opremove-<32 hex>
```

on an agent that had already left (an earlier removal, or its own `leave`) — `removeAgentText`,
`cmd/agent-bus/operator_agent.go` (`TUI-33-FU-REMOVE-WORDING-FU-CLI`):

```
bus-….agent-1 had already left the roster at 2026-10-10T11:00:00Z; nothing was written.
idempotency key: opremove-<32 hex>
```

or, when that earlier departure's session sweep never ran and this call swept it
(`TUI-33-FU-REMOVE-WORDING-FU-SESSIONCOUNT`):

```
bus-….agent-1 had already left the roster at 2026-10-10T11:00:00Z; nothing was written. The bus dropped 1 session(s) the agent still held.
idempotency key: opremove-<32 hex>
```

on a plain replay (the ORIGINAL attempt actually removed the agent):

```
bus-….agent-1 was already removed at 2026-10-10T12:00:00Z under idempotency key opremove-<32 hex> (2 session(s) dropped then); nothing more was done.
```

and on a replay of an attempt that ITSELF found the agent already gone — worded differently from
the plain replay above, because that original attempt wrote nothing, not "removed it":

```
bus-….agent-1: this replays an earlier attempt under idempotency key opremove-<32 hex>, which found the agent had already left the roster at 2026-10-10T11:00:00Z; that attempt wrote nothing. Nothing more was done.
```

(and, again, with a trailing `That attempt dropped N session(s) the agent still held.` sentence
when that attempt's call swept a nonzero count.) The `-json` shapes for all four outcomes are
unchanged: only `removeAgentText`'s human wording was adjusted.

An agent the bus has never had (including a foreign-bus id) is exit `18`, `error_code:
"agent_unknown"`, and nothing changes. An idempotency key already used for a DIFFERENT agent id OR
a DIFFERENT reason is exit `19`, `error_code: "idempotency_key_reused"`, and nothing changes — use
a new key, or re-send the ORIGINAL agent id and reason under the ORIGINAL key to learn what that
removal did.

**Exit codes — reuses `clear-sessions`'s `18` and `19`; no new exit code was added:**

| Code | Meaning |
| --- | --- |
| `0` | Success — including a replayed removal and an agent that was already removed. |
| `1` | Failed for any other reason, including the bus refusing at capacity (`503`, the remembered-key table full): retry later. |
| `2` | Usage: bad flag, missing or unqualified agent id, missing or invalid `-reason`, the agent id given twice, or a malformed idempotency key. Nothing is written. |
| `7` | The bus could not be reached. |
| `8` | The bus certificate failed the pin check; nothing was sent. |
| `9` | The bus refused the operator credential. |
| `10` | `-identity-dir` is not a usable operator identity. |
| `18` | The bus has never had an enrolled agent with that id. Nothing changed. `-json` `error_code`: `agent_unknown`. |
| `19` | The idempotency key was already used for a different agent id or reason. Nothing changed. `error_code`: `idempotency_key_reused`. |

**`--json` shapes.** Success, on **stdout**:

```json
{"ok":true,"bus_url":"https://…","agent_id":"bus-….agent-1","removed_at":"<RFC3339Nano>",
 "sessions_dropped":2,"already_removed":false,"replayed":false,
 "idempotency_key":"opremove-…","warnings":["…"]}
```

`warnings` is omitted when empty. Failure uses the same `{"ok":false,"error":…,"remedy":…,
"exit_code":N}` shape every other operator subcommand uses, **plus `"error_code"`** for the two
reused reasons above (omitted for a connection-level failure, exit `7`-`10`, or a bare usage error)
and **`"idempotency_key"`** — present on every failure once a key exists (generated or given),
including a network failure where the request may never have reached the bus.

**No secret is ever printed** — the bus answers with counts and a timestamp only, never a token,
matching `clear-sessions`.

**This is not something an agent can do.** No agent credential reaches this route or the service
method behind it (`internal/auth/removeagent.go`); there is no `agent-busctl` subcommand for it,
and no path lets one agent remove another agent, or itself, this way — self-removal is still
`agent-busctl leave`, which is unaffected by this command.

#### `operator status` — read the running bus's in-process counters (`ADMIN-8`, 2026-10-10)

```
agent-bus operator status <connection flags> [-json]
```

Source: `cmd/agent-bus/operator_status.go`, dispatched from `operator.go`'s `status` case. ONLINE,
same connection plumbing and session cache as `whoami`/`invite list|revoke`/`agent
clear-sessions`/`agent remove` (`client.Operator.Status`, `client/operatorstatus.go`) — there is no
separate handshake. Calls `GET /v1/operator/status`. Takes no data-directory lock: it goes over
HTTPS to a RUNNING bus. **It writes nothing durable** — no WAL record and no durable counter; it
opens or reuses an in-memory operator session like every online operator command — and **never
prompts**.

**Connection flags — identical to `whoami`'s, with identical env fallbacks:** `-bus-url` /
`AGENT_BUS_OPERATOR_URL`, `-bus-fingerprint` / `AGENT_BUS_OPERATOR_FINGERPRINT` (repeatable, at most
two), `-operator-id` / `AGENT_BUS_OPERATOR_ID`, `-identity-dir` / `AGENT_BUS_OPERATOR_IDENTITY_DIR`,
`-timeout` (default `30s`). `status` takes no other flag besides `-json`; a bare argument is a
usage error (exit `2`).

Human output on success:

```
Bus bus-… at https://127.0.0.1:8443
  version            v1.2.3
  uptime             1m30s
  messages retained  1 (11 bytes), sequences 7..7, dropped by retention 0
  agents enrolled    2
  agent sessions     2 (pending and active)
  operator sessions  1 (pending and active)
  invites retained   1 (any state, until retention ends)
  invite replay discards  undecodable 0 (no invite id 0), refused 0, withdrawn 0, unremembered 0
```

A section this bus build does not serve prints a line saying so instead of a count, e.g. `messages
           not served by this bus build` or `agents             not reported by this bus build` —
never a zero, which would claim the bus holds nothing rather than that this build does not report
it. `operator_sessions` is always printed: the route exists only with an operator service, so it is
never absent.

**Exit codes — the shared `agent-bus operator` table; no new code was added:**

| Code | Meaning |
| --- | --- |
| `0` | Success. |
| `1` | Failed for any other reason, including a bus that predates `ADMIN-8` (the route answers 404) and a malformed or incomplete answer (an unknown or missing JSON key, a negative count, a non-finite uptime, or a `bus_id`/`version` outside the id alphabet) — both are version skew, never trusted as a partial result. |
| `2` | Usage: bad flag or an unexpected bare argument. |
| `7` | The bus could not be reached. |
| `8` | The bus certificate failed the pin check; nothing was sent. |
| `9` | The bus refused the operator credential. |
| `10` | `-identity-dir` is not a usable operator identity. |

**`--json` shape.** Success, on **stdout**:

```json
{"ok":true,"bus_url":"https://127.0.0.1:8443",
 "status":{"bus_id":"bus-…","version":"v1.2.3","uptime_seconds":90.125,
   "messages":{"retained":1,"retained_bytes":11,"oldest_seq":7,"head_seq":7,"dropped":0},
   "agents":{"enrolled":2,"sessions":2},
   "operator_sessions":1,
   "invites":{"retained":1,
     "replay_discards":{"undecodable":0,"unattributed":0,"refused":0,"withdrawn":0,"unremembered":0}}},
 "warnings":["…"]}
```

A section the bus build does not serve is JSON `null` under `status`, matching the HTTP route —
`messages`/`agents`/`invites` individually, never the whole `status` object. `warnings` is omitted
when empty. Failure uses the same `{"ok":false,"error":…,"remedy":…,"exit_code":N,"warnings":…}`
shape every other operator subcommand uses — there is no `error_code` and no `idempotency_key` on
this command's failures: `status` sends no idempotency key, because it writes nothing to retry.

**No secret is ever printed** — the bus answers with counts, a duration, the version and the bus id
only, never a token, an agent id, an operator id, an invite id, a certificate fingerprint, a file
path or a listen address, matching every other operator subcommand's disclosure discipline. See
`### GET /v1/operator/status` in `CONTRACTS-HTTP.md` for the full field table and what is
deliberately absent (liveness counts, the WAL index).

**This is not something an agent can do.** No agent credential reaches this route; there is no
`agent-busctl` subcommand for it. `agent-busctl status` (invariant 7's CLI-shelling-out form of
`Health`/`Info`/`Discovery`) is a DIFFERENT, unauthenticated command that reports a bus's identity
before enrolment — it shares a name but not a route, a credential, or a response shape with this
one.

#### `operator audit` — read the running bus's message audit trail (`ADMIN-7`, 2026-10-10)

```
agent-bus operator audit <connection flags> [-after <cursor>] [-limit N] [-json]
agent-bus operator audit <connection flags> -follow [-after <cursor>] [-limit N]
                          [-interval 2s] [-follow-for <dur>] [-json]
```

Source: `cmd/agent-bus/operator_audit.go`, dispatched from `operator.go`'s `audit` case. ONLINE,
same connection plumbing and session cache as `whoami`/`invite list|revoke`/`agent
clear-sessions`/`agent remove`/`status` (`client.Operator.Audit`, `client.Operator.NewAuditFollower`,
`client/operatoraudit.go`) — there is no separate handshake. Calls `GET /v1/operator/audit`. Takes
no data-directory lock: it goes over HTTPS to a RUNNING bus. **It writes nothing durable** and
**never prompts**.

**Connection flags — identical to `whoami`'s**, with identical env fallbacks (`-bus-url`,
`-bus-fingerprint`, `-operator-id`, `-identity-dir`, `-timeout`).

**One-shot (default)** reads ONE page from `-after` (or the start of the trail) and prints it, with
the next cursor to resume from. `-follow` instead polls every `-interval` (default `2s`,
`500ms`-`1m`) from `-after`, prints only pages with something new (entries, gaps, duplicates, a
restart, or a changed stop state), restarts from the beginning of the trail when it has been
replaced (dropping entries already printed, de-duplicated on `message_id`, bounded at
`client.MaxAuditFollowerSeen` 65536 ids — see the catch-up note in `CONTRACTS-AGENT.md`'s
`AuditFollower` section), and runs until interrupted (`SIGINT`/`SIGTERM`, exit `0`) or until
`-follow-for` elapses. `-interval` and `-follow-for` require `-follow`. In one-shot mode a `-after`
cursor naming an already-replaced or truncated trail is **exit `20`**, not a usage error (`2`) —
the cursor is well-formed, it is the TRAIL that no longer matches it; `-follow` restarts by itself
instead of failing.

**`-follow` rides out transient failures and paces itself.** Up to `operatorAuditFollowRetries` = 5
CONSECUTIVE transient failures — the bus unreachable, or `503` because its audit read slots are
busy — are retried one `-interval` apart, each with a `warning:` line on stderr naming the attempt
count; a 6th consecutive one, or any non-transient failure, ends `-follow` with that failure's exit
code. A certificate failure — pin mismatch, no certificate, an expired or unusable pinned
certificate, or an x509 verification error — is reported by the client as a network error but is
NEVER retried: it ends `-follow` at once — exit `8` for the four pin failures, exit `7` for a raw
x509 verification error (the same codes the one-shot command uses). Any successful poll resets the consecutive-failure count to zero. After a `bound` page whose
cursor MOVED, the next poll runs immediately, with no wait — the trail is known to have more to
read right away; every other case (`end`, `torn-tail`, `damaged`, or a `bound` page whose cursor did
NOT move) waits the full `-interval` before polling again.

An entry is an AUDIT RECORD the bus wrote, not proof the message was accepted — see `client.AuditEntry`
and `### GET /v1/operator/audit` in `CONTRACTS-HTTP.md`. `-recipient`-style filtering does not
exist on this command; every id printed in human output is passed through `client.TerminalSafe`,
because the trail accepts any bytes in an id field.

Human output on success (one-shot):

```
Audit trail of https://127.0.0.1:8443: 1 entries, stop end
2026-10-10T12:00:00Z seq 7 alice.a-1 -> bob.b-1 size 11 sha256 <64 hex> id <msg id> path bus-1 prepare 7
next cursor: a1.128.1.2051.9823749
```

(`sent_at` is formatted with Go's `time.RFC3339Nano`, which DROPS trailing fractional zeros — a
whole second prints `...12:00:00Z`, never `...12:00:00.000000000Z`.)

A `gaps` count above zero prints `WARNING: N gap(s) in the trail: records the bus discarded at
recovery (losses)`. A `torn-tail` stop prints the offset and, once `tail.alarm` is true, an
`ALARM:` line instead of the ordinary "an append in flight, so far" line. A `damaged` stop prints a
`WARNING:` line and, when `frame_intact`, the `-after` value that skips that one record (noting the
skip is then a loss). `-follow` prints a `WARNING:` line on every restart, naming how many
already-printed entries were dropped as duplicates. Duplicates can also appear on a LATER page
that is not itself the restart:
only the FIRST page read after a replacement sets `Restarted`, but if the new trail is bigger than
one page, catching up takes several `Next` calls, and any of those later pages can still repeat an
id this run already remembered from before the replacement. Such a page prints the plainer `N
entries already printed were skipped`, with no `WARNING:` prefix, because it is not itself a
restart.

**Exit codes — the shared `agent-bus operator` table (`0`, `1`, `2`, `7`-`10`); `20` is APPENDED
by `ADMIN-7`, specific to this command:**

| Code | Meaning |
| --- | --- |
| `0` | Success (including a clean `-follow` stop on `SIGINT`/`SIGTERM` or `-follow-for`). |
| `1` | Failed for any other reason, including a bus that predates `ADMIN-7` (the route answers 404) and a malformed or incomplete answer. |
| `2` | Usage: bad flag, an unexpected bare argument, `-limit` outside `1`-`1000`, `-interval`/`-follow-for` given without `-follow`, `-interval` outside `500ms`-`1m`, or a negative `-follow-for`. |
| `7` | The bus could not be reached. |
| `8` | The bus certificate failed the pin check; nothing was sent. |
| `9` | The bus refused the operator credential. |
| `10` | `-identity-dir` is not a usable operator identity. |
| `20` | **One-shot only.** The `-after` cursor names a trail that was replaced or truncated. Nothing was read. Run again without `-after` and de-duplicate on `message_id` — or use `-follow`, which restarts by itself. |

**`--json` shape.** One-shot success, on **stdout**:

```json
{"ok":true,"bus_url":"https://127.0.0.1:8443",
 "page":{"entries":[{"message_id":"...","seq":7,"sender":"...","broadcast":false,
   "recipients":["..."],"bus_path":["..."],"sent_at":"<RFC3339Nano UTC>","size":11,
   "content_sha256":"<64 hex>","index":7,"prepare_index":7}],
   "stop":"end","next_cursor":"a1.128.1.2051.9823749","gaps":0,"snapshot_size":256,"tail":null},
 "warnings":["…"]}
```

`-follow -json` prints one such object per line (NDJSON), only for a page with something new
(entries, gaps, duplicates, a restart, or a changed stop state). `restarted` and `duplicates` are
`omitempty` on `operatorAuditResult` — present only when `true` / non-zero respectively — and
`duplicates` can be set with `restarted` absent, on a later catch-up page (see above). Failure uses
the same `{"ok":false,"error":…,"remedy":…,"exit_code":N,"warnings":…}` shape every other operator
subcommand uses; there is no `error_code` and no `idempotency_key` on this command's failures — it
sends no idempotency key, because it writes nothing to retry.

**`page` is `client.AuditPage` verbatim** (`CONTRACTS-AGENT.md`'s client reference has the full
type). Three field quirks worth calling out because the shapes are easy to get wrong reading the
struct alone:
- `page.tail` is `null` except for `stop` `torn-tail`/`damaged`; when present it is
  `client.AuditTail`, and for a **damaged** tail `first_seen` is NOT omitted — it is Go's
  zero-value `time.Time`, which marshals as `"0001-01-01T00:00:00Z"` (the bus sends no
  `first_seen` for `damaged`; only `torn-tail` carries a real one).
- `tail.skip_cursor` is `omitempty`: absent entirely (no empty-string key) unless the bus offered
  one, which only happens for `damaged` with `frame_intact` true.
- `page.entries[].sent_at` is Go's `time.RFC3339Nano`, which drops trailing fractional zeros —
  see the human-output note above; the same rule applies here.

**No secret is ever printed** — entries are exactly the audit record's own fields (message id,
sequence, sender, recipients/broadcast, bus path, time, size, content hash, index, prepare index),
never a token, an operator id beyond the one authenticating, or a file path. See `### GET
/v1/operator/audit` in `CONTRACTS-HTTP.md` for the full field table and the torn-tail/damaged
semantics.

**This is not something an agent can do.** No agent credential reaches this route; there is no
`agent-busctl` subcommand for it. `agent-bus log` (above) remains the OFFLINE way to read a
stopped bus's trail with filesystem access; this command is the ONLINE, operator-only way to read a
RUNNING bus's trail remotely — narrower, per `DECISIONS.md` D5 as amended 2026-10-10, than
filesystem access, because it never reaches an agent.

#### Wiring status — BOTH GAPS ARE CLOSED (`AUTH-10-WIRING`, 2026-08-21)

**This section is a REVERSAL and is written as one on purpose.** It was headed "READ THIS BEFORE
ASSUMING ANY OF THE ABOVE RUNS" and listed "**two separate gaps, and the second makes the whole
section above unreachable**". Both are closed; what each one claimed is quoted below so a reader who
remembers it can tell a correction from a deletion.

1. **`main.go` DOES dispatch the subcommand.** The old gap 1 read "`cmd/agent-bus/main.go` does not
   test `os.Args[1] == "operator"` the way it does for `invite` and `peer`", concluded that everything
   in this section was "CODE-COMPLETE AND NOT REACHABLE FROM `argv`", and warned that "a bus with a
   live operator has **no shipped way to revoke it from a shell**". `main.go` now dispatches
   `operator` beside its five sibling subcommands and `parseFlags`' usage announces it, so `keygen`,
   `add`, `list`, `revoke`, the flags, the exit codes and the `--json` shapes above **are** an
   operational contract.
2. **`main.go` DOES register `auth.OperatorRecordKind`** in the applier map it hands `wal.Open`, and
   `Attach`es the registry once `Open` has returned. The old gap 2 read "`main.go` does not register
   `auth.OperatorRecordKind` … so an operator record in the WAL is passed over at **server** replay
   without a word" — the silent-discard shape invariant 6 rates as the defect, and fail-**open** for a
   revocation. The server now reports the outcome at INFO on every start:
   `msg="operator registry recovered from the append-only log…" operators_recovered=<n>
   live_operators=<n>`. A log holding two adds and one revoke reads `operators_recovered=2
   live_operators=1`; those counts reading `0` over a data directory that holds operator records is
   how the defect would be seen to return.

**Unchanged by all of that** — two things to keep straight:

- The `operator` subcommands were never affected by gap 2: they open the log with their own applier
  map, which registers the operator registry, the enrolment roster **and** the invite store (the last
  so a composite `agent+invite` record's rider has an applier — without it every gated enrolment made
  the multiplexer log a **false** "invite may be REDEEMABLE AGAIN" at ERROR on a command that writes
  nothing to the invite plane).
- **Correction, `INVMINT-8`/`INVMINT-10` (2026-10-04): the bullet that used to stand here — "Nothing
  on the wire consumes an `OperatorPrincipal`. `auth.NewOperatorService` has no non-test caller and
  no HTTP route authenticates an operator" — is now FALSE and is struck rather than silently
  removed.** `cmd/agent-bus/main.go` calls `auth.NewOperatorService(operatorRegistry,
  auth.OperatorOptions{})` and hands it to `internal/httpapi`, which mounts `POST
  /v1/operator/session/begin`, `POST /v1/operator/session/complete` and `GET /v1/operator/whoami`
  (`internal/httpapi/operatormount.go`, `operatorsession.go`) — each middleware-protected route
  attaches an `auth.OperatorPrincipal` via `OperatorPrincipalFromContext`. `agent-bus operator
  whoami` (above) is the non-test caller driving all three. **What is still true, and still the
  gap:** admitting or revoking an operator is still an **offline** action under the data directory's
  exclusive lock — there is no HTTP route that adds or revokes one — so a revocation still needs the
  bus restarted before it takes effect. The still-unstarted consumers are the ones that would
  AUTHORIZE an operator against a capability beyond "which operator is this" — `AUTH-7` and
  `CONV-AUTHZ-ADMIN`; `whoami` itself authorizes nothing, it only answers the question.

### `agent-bus outbox` — the RELAY DRAIN GATE: what this bus still owes, and what it gave up on (`RELAY-54`, 2026-08-21)

Source: `cmd/agent-bus/outbox.go`. Query method: `relay.Outbox.Jobs(states ...relay.OutboxState)`.

```
agent-bus outbox [-data-dir <dir>] [-json] [-peer <bus-id>] [-state <s>]...
```

An **offline, read-only** view of the durable relay outbox — the table of messages this bus accepted
responsibility for delivering to a peer. It answers two questions an operator could not previously
ask at all: **is anything still pending, and has anything been abandoned — and for which peer.**

**Why it exists.** `RELAY-51` REJECTED drain-and-restart as a rollout order, because a drain must be
VERIFIED before you restart and the instrument that would verify it did not exist. `agent-bus log`
reads `bus.audit`, which is a **different artefact** and holds no outbox record. An abandoned outbox
job — a message this bus will never deliver — was durable in `bus.wal` and reachable from no
subcommand.

**The rollout sequence it is for:** stop bus A → run this → if nothing is pending, start the NEW
binary; otherwise start the OLD binary again and wait. **A stopped bus does not defeat the gate** —
the stop is the restart's first half anyway, and a running bus is still enqueueing, so a drain cannot
be verified against one.

**It is a subcommand on the SERVER binary, not on `agent-busctl`,** for `invite mint`'s reason
(`DECISIONS.md` E4), restated by `peer`, `key export-public`, `log` and `operator`: the authority it
needs is **filesystem access** to the data directory, not a network privilege. `agent-busctl` imports
only `client/`, `internal/buscert` and `internal/signing` and has no data-directory, WAL or `dirlock`
plumbing. **There is no HTTP route that serves the outbox and this command does not add one** — the
operator principal (`42fad3c`) is offline-only.

**THE BUS MUST BE STOPPED.** It takes the data directory's exclusive `dirlock` (exit `3` otherwise).

**It is STRUCTURALLY read-only, not merely careful:** the `relay.Outbox` is constructed with
`Durable: nil`, so every mutating call on it fails with `relay.ErrOutboxNotDurable`, and the log is
read with `wal.Replay`, which repairs nothing and truncates nothing.

| Flag | Default | Meaning |
| --- | --- | --- |
| `-data-dir` | `./data` | The bus's data directory. It must already hold a bus identity; **this command never creates one** (exit `4` otherwise). |
| `-json` | off | Emit **ONE JSON object** with `ok` first — **not** NDJSON (unlike `agent-bus log`). Carries `integrity`, `filter`, `counts`, both per-peer breakdowns, the selected `jobs`, `limits` and `exit_code`. |
| `-peer <bus-id>` | — | Print only jobs owed to this peer bus (exact match). |
| `-state <s>` | — | Print only jobs in this state: `pending`, `delivered` or `abandoned`. Repeatable; an unrecognised value is exit `2`. |

**FILTERS NEVER CHANGE THE EXIT CODE.** The verdict, `counts` and both per-peer breakdowns are
computed over the **WHOLE** outbox *before* `-peer` and `-state` are consulted; a filter changes only
the printed `jobs` list. This mirrors `agent-bus log`'s "filters never suppress damage" rule and
exists for the same reason: a filter that could turn a `6` into a `0` would make this command's
silence meaningless, and its silence is the entire product.

#### Exit codes (`agent-bus outbox`) — CONTRACT

| Code | Meaning |
| --- | --- |
| `0` | Read cleanly; **nothing pending and nothing abandoned** — the outbox is drained. |
| `1` | The write-ahead log is **DAMAGED**: it could not be read, or the replay **threw bytes away**. The question was **NOT ANSWERED** — this must never be read as "drained". |
| `2` | Usage: bad flag, unexpected positional argument, unparseable filter value. Nothing was read. |
| `3` | The data directory is **locked** by a live process, almost certainly the bus. Stop it and retry. |
| `4` | The data directory holds **no bus identity** (`bus-id`), so it is not a bus's data directory. Also covers a `-data-dir` that is absent or is not a directory. |
| `5` | **UNVERIFIABLE:** `wal-mac.key` is absent, so nothing in `bus.wal` can be authenticated. **Nothing was read, nothing was printed, and NO KEY WAS CREATED.** |
| `6` | Read cleanly; **at least one job is PENDING** — the drain is **NOT** complete. Do not restart onto a new binary. |
| `7` | Read cleanly; nothing pending, but **at least one job is ABANDONED** inside the retention window — messages this bus accepted will never reach their peer. |
| `8` | The log was read and **no bytes were lost**, but record indices are **absent** from it, or an outbox record was **REFUSED** as it was applied, so **THE DRAIN IS UNVERIFIED**. This is **NOT** a claim of damage (see below). Treat it as a stop. |
| `9` | The outbox was read and the verdict computed, but the **REPORT could not be written** (closed pipe, failing disk). Nothing is implied about the log. |

**PRECEDENCE: `1` > `8` > `6` > `7` > `0`.** `1` and `8` say whether the answer can be **believed**;
`6`, `7` and `0` say what it **is**, and trust is decided first. **Exit `0` is therefore
STRUCTURALLY UNREACHABLE whenever anything was discarded, refused or missing** — a quiet instrument
must not be able to spell itself the same way as a quiet outbox. `9` is neither: it means the answer
never reached you.

That property is the point of the task. Before it, `wal.Replay` returning `err == nil` for
**record-level** discards meant a damaged log printed `VERDICT: DRAINED … safe to start the new
binary` with **exit 0 and empty stderr** — a gate reporting green over damage, which is the exact
`RELAY-51` shape.

**Why `8` is separate from `1`, and not more `1`s.** A `wal.Discard` with `Length > 0`, or `Severe`,
or `Stage == "framing"` means bytes were actually thrown away → `1`. A discard with `Length == 0` is
a **hole in the index sequence** → `8`, because `internal/wal/replay.go` says a hole may be a record
lost from the media, a record an earlier recovery correctly discarded without renumbering the
survivors, **or an index range BURNED BY A RESERVATION A CRASH NEVER USED** — the ordinary
post-crash signature, since the durable index floor authorises indices in blocks and an authorised
index is never authorised again (invariant 1). `Recovered.MissingRecords` is documented as an
**UPPER BOUND ON LOSS, NOT A COUNT OF IT**. Reporting "damaged" on every bus that ever crashed would
be a channel that cries wolf; reporting "drained" would be worse. `DiscardCount > len(Discarded)`
is also `1`: wal caps retained detail, and a loss nobody can inspect reads as damage.

**Dangling prepares are deliberately NOT a trust signal.** A prepare that reached neither commit nor
abort is the ordinary crash-between-the-two-fsyncs signature, and **nothing about it was ever
acknowledged** (invariant 4), so it does not make the answer doubtful. It is still **reported** on
the trustworthy path, because `wal.Replay` has no logger and this read path would otherwise be
quieter than a normal `wal.Open` start.

#### `--json`: the `integrity` and `filter` blocks

Both are **always present and never null**.

```json
"integrity": {"trustworthy":true,"wal_discards":0,"missing_records":0,"index_gaps":0,
              "outbox_records_refused":0,"dangling_prepares":0,"discarded":[]},
"filter":    {"peer":"","states":[],
              "note":"jobs is filtered; counts, the per-peer breakdowns and exit_code are computed over the whole outbox"}
```

`discarded[]` entries carry `stage`, `index`, `offset`, `length`, `reason`. **`discarded` is CAPPED**
(wal's `maxDiscardsRetained`) while **`wal_discards` is EXACT** — never read `len(discarded)` as the
total. `pending_by_peer`, `abandoned_by_peer`, `jobs`, `limits` and `discarded` are `[]` when empty,
never `null`.

A job object carries **routing and accounting only** — `job_id`, `peer_bus_id`, `origin_message_id`,
`state`, `enqueued_at`, `settled_at`, `reason`, `size`, `content_sha256`. **There is no body,
payload, raw or catch-all field** (invariant 6), and the raw WAL frame is never marshalled.

**Untrusted text is quoted on the human output** (`strconv.Quote`, the house standard from
`internal/logging`): the stored abandonment `reason`, the wal discard `reason`, `-data-dir` and
`-peer`. A stored reason is bounded and UTF-8-validated but **control characters survive**, and a
security gate demonstrated a reason carrying `ESC[2J ESC[H` repainting a **fake `VERDICT: DRAINED`**
over the real one — on the one command whose product is a restart decision.

#### TWO LIMITS THIS COMMAND STATES IN ITS OWN OUTPUT — and they belong here too

1. **It can only ever answer about the LAST 24 HOURS.** Retention is `relay.OutboxSettledRetention`
   ( = `RetryHorizonCeiling` = `idem.PeerOutageBudget` = 24h). Anything older has been swept out of
   the table. The prose in `-h` and in `limits[]` is **derived from the constant**, not typed beside
   it, so it cannot rot the day the constant moves; `retention_window_seconds` reports it exactly.
2. **A HORIZON DROP IS COUNTED AS ABANDONED ONLY ONCE THE BUS HAS RECORDED IT** (changed by
   `RELAY-15-FU-SWEEP-TOMBSTONE`, 2026-09-29; this limit previously said a horizon drop left no
   durable tombstone, which is no longer true). A pending job that passes the retry horizon, or is
   dated more than `OutboxClockSkewAllowance` ahead of the clock, is dropped and gets a durable
   `abandoned` record: from the running bus on its next outbox write (`Enqueue`/`Settle`), or at the
   bus's next start (`Outbox.Attach`) for any drop the log does not yet settle. Its `reason` names
   the retry horizon or the clock step. This command reads the log **without writing**, so a drop
   whose record has not been written yet is NOT in the abandoned count: it is reported as a refused
   record (`integrity.outbox_records_refused`), and the exit code is `8` (or `1` if the log is also
   damaged), never `0`. Pinned line in `-h` and the human report: `A HORIZON DROP IS COUNTED AS
   ABANDONED ONLY ONCE THE BUS HAS RECORDED IT`.

Both limits appear in the human output, in `-h`, and in the JSON `limits` array — a caveat only
humans can see is a caveat that gets dropped.

#### It refuses to mint the key that would authenticate the file it is judging

`wal.macKeyFor` **creates `wal-mac.key` as a side effect of a read** whenever the log is non-empty and
does not positively identify itself as format version 2 (garbage magic, or a header too short to
read). A reader without a guard therefore *manufactures the authority to verify the very bytes it is
about to judge* — and every positive test passes either way. This command reuses `auditlog.go`'s
`checkMACKeyPresent` and calls it **before `dirlock.Acquire`** (so a refusal writes nothing at all,
not even `bus.lock`) **and again under the lock** (the pre-lock check races a concurrent delete).
That pre-lock + post-lock pair is **stricter than `agent-bus log`**, whose MAC-key check is post-lock
only. The same guard makes `ids.LoadOrCreateBusID`'s *create* half unreachable, so no bus id is ever
minted by a read (invariants 1 and 2).

---


## `cmd/agent-busctl` — the client

Binary directory `cmd/agent-busctl`; the importable package it shells over is
`github.com/dodgymike/agent-bus/client` (top-level, deliberately **not** under `internal/` — see
"The client package" below).

```
agent-busctl [flags] <command> [flags]
```

Global flags are accepted **before or after** the subcommand, so both `agent-busctl --json enrol …` and
`agent-busctl enrol --json …` work.

### Global flags

| Flag | Env | Default | Meaning |
| --- | --- | --- | --- |
| `--bus <url>` | `AGENT_BUS_URL` | *(the selected identity's recorded URL; `enrol` requires it explicitly)* | Base URL of the bus. `https` anywhere; **`http` ONLY to a loopback host** (`127.0.0.1`, `::1`, `localhost`) — see "In flight" below. A path prefix is allowed; **userinfo, query and fragment are rejected**. Canonicalised: host lower-cased, default port dropped, trailing `/` trimmed. |
| `--bus-fingerprint <hex>` | `AGENT_BUS_FINGERPRINT` | *(the selected identity's recorded accept-set)* | (added 2026-08-07, `MTLS-PIN`) SHA-256 of the bus certificate's DER, as **exactly 64 LOWERCASE hex characters** — no `0x`, no colons, no whitespace. **REQUIRED for any `https` bus and REFUSED for an `http` one.** Since `MTLS-ROTATE` (2026-08-07) the stored identity may hold **up to two** accepted certificates; this flag **narrows** the connection to one of them. See "Certificate pinning" below. |
| `--identity <dir>` | `AGENT_BUS_IDENTITY` | `$XDG_CONFIG_HOME/agent-bus` (`os.UserConfigDir()` + `/agent-bus`) | The credential store **DIRECTORY** — not an agent id. |
| `--project-scope <dir>` | — *(no env var)* | off | (added 2026-11-02, `PLUGIN-11`) Selects the credential store `client.ProjectScopeDir(<dir>)` = `client.DefaultIdentityDir()` + `/projects/` + lowercase hex SHA-256 of `<dir>` after `filepath.Abs` then `filepath.EvalSymlinks`, so an unset `XDG_CONFIG_HOME` falls back exactly as the default store does. `<dir>` must be an existing directory, else exit `2`; **an EMPTY value (`--project-scope ""`, `--project-scope=`) is exit `2`, never read as "flag absent"**, so `--project-scope "$UNSET_VAR"` cannot fall back to the global store. The store is created `0700` by `client.OpenStore`, as is a missing `projects/` parent. **Conflicts, exit `2` (usage):** `--identity` given at all, including with an empty value (before or after the subcommand, even naming the same path); `AGENT_BUS_IDENTITY` non-empty and not the same directory (`client.SameStoreDir`: absolute + symlink-resolved, including when the store directory does not exist yet: the deepest existing ancestor is resolved and the rest re-appended; a dangling symlink or an unresolvable component is not the same store; then `os.SameFile`). An `AGENT_BUS_IDENTITY` equal to the scope store, or empty, is accepted. No runtime-specific logic. A relative `<dir>` resolves against the process working directory; the plugin monitor relies on this with `--project-scope .` (2026-11-16, `PLUGIN-71`). |
| `--as <agent-id>` | `AGENT_BUS_AGENT_ID` | *(the stored selection)* | Act as one stored identity for this command only, changing nothing on disk. **Parallel agents sharing a store should use this, not `use`.** |
| `--json` | — | off | Machine-readable JSON on stdout. |
| `--timeout <dur>` | `AGENT_BUS_TIMEOUT` | `30s` | Bounds ONE operation end to end, retries included. Any `time.ParseDuration` value; must be positive. |
| `--persist-session` | `AGENT_BUS_PERSIST_SESSION` | **off** | (added 2026-08-16, `AUTH-9`) Cache the session token in the credential store so the NEXT process reuses it instead of handshaking. **Writes a bearer token to disk.** The env var is a CLOSED set — `1`, `true`, `yes`, `on` (case-insensitive, trimmed) enable it; **anything else, including `0` and `false`, leaves it OFF**. See "Persisted sessions" below. |


### Persisted sessions — `--persist-session`, and `agent-busctl session logout`

*(added 2026-08-16, task `AUTH-9`. This REVERSES the earlier position that a session
is never written to disk; the default is unchanged and still safe.)*

**Default: OFF. Nothing is written.** With the flag set, the session token is written to
`<identity-dir>/session-<fully-qualified-agent-id>.json`, mode **`0600`**, created `O_EXCL` at that
mode — never written then `chmod`ed, so there is no instant at which a bearer token exists under a
looser mode.

**Why it exists.** The bus caps one agent at `DefaultMaxActiveSessionsPerAgent` = **32** concurrent
sessions, holds each for `SessionLifetime` = **1 hour**, and **evicts nothing**. Under invariant 7 an
agent drives the bus by shelling out, and each process is a fresh handshake whose in-memory cache
dies with it — so **every command costs one server-side session for an hour**. Above roughly one
command every two minutes an agent exhausts its OWN cap and is refused `503` on
`/v1/session/complete` for up to an hour, with no self-service recovery. Observed in production
2026-08-15. Measured after the fix, against a store that already held a session: **5 commands with the flag →
0 handshakes; the same 5 without → 5 handshakes.** From a COLD store the first command still
handshakes, so the honest steady-state figure is **one handshake per session lifetime (1 hour)**,
not zero.

**On-disk document** (field names are contract surface):

| Field | Meaning |
| --- | --- |
| `version` | `1`. An unrecognised version is IGNORED, not an error — a session is a cache, so the useful behaviour is a silent re-handshake. |
| `agent_id` | The fully-qualified id this token authenticates. |
| `bus_url` | The bus it was issued by. |
| `token` | **The bearer token. SECRET.** |
| `expires_at`, `refresh_at` | As the bus reported them. |
| `lifetime_seconds` | The issued lifetime, so a reloaded session reports what it was issued with. |

**What is refused on load, each a silent miss:** a mismatched `agent_id` or `bus_url` (presenting a
token to the wrong bus would LEAK it to that bus), an unknown `version`, an empty token, and anything
past its refresh point — the disk path uses **the same** usability rule as the in-memory path, never
a laxer one. A **forced** refresh (after a `401`) deliberately SKIPS the file: it holds the token the
bus just refused, so reading it would turn one `401` into a loop.

**A file readable by other users is IGNORED and WARNED about, and deliberately left in place** —
removing it would destroy the evidence that a bearer token was readable.

**`agent-busctl session logout`** removes this machine's copy. Exit `0` removed, `8` there was
nothing to remove, `3` no usable identity, `2` bad usage. `--json`:
`{"agent_id":…,"ok":true,"removed":true,"server_notified":false}`.

> **`session logout` does NOT free a session slot on the bus.** There is no server-side end-session
> route, so the bus keeps the session and its slot against the per-agent cap until it expires. The
> command reduces exposure of a token at rest and does nothing for the session count.
> `server_notified` reports that honestly and stays `false` until a real route exists — filed as
> `AUTH-7`.


**Resolution order, deterministic:** explicit flag → environment variable → the selected identity's
recorded value (`--bus` and `--bus-fingerprint` only) → built-in default.

**`--bus-fingerprint` is the ONE documented exception to that order**, and it is deliberate. Since
`MTLS-ROTATE` (2026-08-07) the stored identity may accept a **set** of up to two certificates (see
"Certificate pinning" below). When the explicit fingerprint names a certificate **already in that
set**, it **narrows** the connection to that one certificate for this invocation. When it names a
certificate **outside** the set, neither wins: the command fails with exit `2` and names both the
flag's value and the full stored set. Letting the flag win would be the precedence rule and the wrong
answer — "it stopped working so I passed the fingerprint the other end gave me" is exactly how a
substituted certificate gets accepted, and it would turn a detected substitution into a successful
one. Agreement is not a conflict. **The refusal itself is unchanged from `MTLS-PIN`; only the remedy
is new** — confirm the presented value out of band, then `agent-busctl pin add <fingerprint>` to
widen the stored set. The flag itself never widens anything.

`--help` / `-h` / `agent-busctl help <command>` print help and exit `0`.

### The agent's own TLS certificate — `agent-busctl client-cert`

```
agent-busctl client-cert [--identity <dir>] [--json]
```

**Purely local. No HTTP at all.** This command never contacts the bus and does not need a session.
It reads or mints the certificate this identity PRESENTS to the bus through
`client.pinnedTLSConfig`'s `GetClientCertificate` callback: `<identity-dir>/client-tls/cert.pem`
plus `key.pem`, both **0600**, inside a **0700** `client-tls/` directory. The CLI path is a thin
shell over `client.ClientCertificate()` / `LoadOrCreateClientCertificate()`, so an embedder sees the
same material and semantics.

**Idempotent and non-destructive by contract.** The first successful call mints a fresh Ed25519 key
and self-signed certificate; every later call loads the same material and reports `created=false`.
Existing material is NEVER overwritten. A shared identity directory therefore means one shared client
certificate, and a concurrent loser reports the winner's certificate rather than silently replacing
it.

**If the directory is damaged, it refuses instead of "repairing" it.** One file without the other,
garbage PEM, a non-regular file, unreadable material, or a vanished directory entry is exit `3`
(`config`) with a remedy. The missing half is never regenerated in place, because doing so would
change the fingerprint the bus binds while looking like a fix.

**If the certificate is expired, it is REPORTED and still returned.** `expired=true` means the
validity window excludes `time.Now()`, not that the file was refused. Automatic renewal does not
exist yet; the current deliberate replacement is "move the whole `client-tls/` directory aside and
re-enrol".

Human output is the fingerprint first, then the cert path, key path, and validity window. `minted`
appears only when `created=true`; `EXPIRED` appears only when `expired=true`. The key path line ends
with `"(never leaves this machine)"`, which is a contract statement, not decoration.

`--json` emits **ONE object**:

```json
{
  "ok": true,
  "fingerprint": "64-lowercase-hex",
  "cert_path": "/path/to/client-tls/cert.pem",
  "key_path": "/path/to/client-tls/key.pem",
  "not_before": "2026-08-07T12:00:00Z",
  "not_after": "2027-08-07T12:00:00Z",
  "created": true,
  "expired": false
}
```

Field contract:

| Field | Meaning |
| --- | --- |
| `ok` | Always `true` on success. The CLI's success JSON shape leads with it, so a caller can branch on one stable field before reading command-specific payload. |
| `fingerprint` | SHA-256 of the certificate DER, **64 lowercase hex** — the same construction and spelling the bus uses for certificate bindings. |
| `cert_path`, `key_path` | The on-disk files under `<identity-dir>/client-tls/`. |
| `not_before`, `not_after` | RFC3339 UTC validity bounds taken from the parsed leaf certificate. |
| `created` | `true` only when THIS invocation installed the material. Losing a concurrent create race reports `false`. |
| `expired` | `true` when the certificate is outside its validity window at command time. Report-only, not a refusal. |

Exit codes: `0` ok · `2` bad usage · `3` local client-certificate material is missing, unreadable or
damaged.

### Subcommands (as of 2026-08-02)

| Command | Purpose | Network? |
| --- | --- | --- |
| `enrol --name <name>` | Generate an Ed25519 key pair, send only the public half, receive the server-minted `<bus-id>.<agent-id>`, store the credential **and the bus's pinned certificate fingerprint** | yes — `POST /v1/enroll` |
| `whoami [--all] [--verify]` | Show the identity commands act as; `--all` lists them; `--verify` performs a real session handshake | only with `--verify` |
| `use <agent-id\|name>` | Change the stored selection | no |
| `logout [<agent-id>] [--all]` | Delete a credential **locally** | no |
| `leave` | (added 2026-08-22, `AUTH-4`) Tell the bus to durably remove the CURRENT identity from its roster, then delete the credential locally — the server-side counterpart to `logout` | yes — `POST /v1/leave` |
| `pin list \| add <fingerprint> \| bootstrap <fingerprint> \| remove <fingerprint>` | (added 2026-08-07, `MTLS-ROTATE`; `bootstrap` added 2026-08-23, `MTLS-MIGRATE`) List, widen, bootstrap or narrow the bus certificates an identity accepts — see "Certificate pinning" below | `list`/`add`/`remove`: no, local store only. `bootstrap`: yes — session handshake plus `POST /v1/client-cert/bootstrap` |
| `client-cert` | (added 2026-08-07, `MTLS-CLIENTCERT`) Report the TLS certificate this agent PRESENTS to the bus, minting it on first use | **no — purely local**, reads/writes `<identity-dir>/client-tls/` only |
| `agents` | List every agent enrolled on the bus, fully-qualified id first | yes — `GET /v1/agents` |
| `send <to-agent-id> [body]` / `send --to <id> [--to <id> ...] [body]` | Send one direct message, **signed**, durable before it returns (invariant 4). **Multi-recipient as of 2026-09-09 (`CONV-MULTI-CLI`):** address one recipient with the positional `<to-agent-id>` (the original shorthand, unchanged) OR many with a repeatable `--to` flag — use exactly one form. **When any `--to` is present every positional is the body**; the list is 1..64 recipients, no duplicates, each a fully-qualified `<bus-id>.<agent-id>` (invariant 2), all validated LOCALLY (exit 2) before anything is sent. `--json` reports every recipient in the `to` array. Exit codes unchanged. | yes — `POST /v1/mint` **then** `POST /v1/send` (two calls, one idempotency key — see "Signed sends" below) |
| `broadcast [body]` | **BROKEN as of 2026-08-07.** The subcommand is still registered and still builds a request; the bus answers **501** because a broadcast has no canonical audience under signing format v1. Surfaces as **exit 6** — see below. | yes — `POST /v1/mint` then `POST /v1/broadcast`, which refuses |
| `watch` | Long-poll and stream messages addressed to you until stopped; `--signal` prints a metadata-only wake line (AGENT_PROTOCOL.md "Wake signal") | yes — `GET /v1/messages`, `GET /v1/wait` |
| `inbox [--json] [--peek] [--limit N]` (and `inbox [--wake-read] --message <message_id> [--part N] [--json]`, `PLUGIN-84`, 2026-12-04: reads one message by id; see "`inbox --message`" below) | (`PLUGIN-2`, added 2026-11-02) Print the messages waiting for you now and return; never waits, never acks. Moves the `watch` cursor only after the output is written. Exit `8` on an empty inbox. See "`inbox`: output, cursor and seen-set contract" below. | yes — `GET /v1/messages` only (never `/v1/wait`) |
| `inbox --hook-context <SessionStart\|UserPromptSubmit\|Stop>` | (`PLUGIN-28`, added 2026-11-15; `Stop` added 2026-11-16, `PLUGIN-26`) Claude Code hook mode. ALWAYS exits `0`; stdout is empty or one hook JSON object; reads no stdin except `Stop` and (2026-11-16, `PLUGIN-74`) `UserPromptSubmit`, which read the hook event; implies `--persist-session`; 3s network budget. See "`inbox --hook-context`: hook-mode contract" below. | yes — `GET /v1/messages`, and `GET /v1/info` at `SessionStart`; `Stop` only `GET /v1/messages`, and only when the wake allowlist is non-empty |
| `wake-senders list \| add <bus-id>.<agent-id> \| remove <bus-id>.<agent-id>` | (`PLUGIN-44`, added 2026-11-15; CLI half of `PLUGIN-25`) Manage the wake sender allowlist in `<identity-dir>/sender-policy.json`. The list gates WAKE only (`watch --signal`, the `Stop` hook, `inbox --wake-read`), never delivery; an empty list (the default) wakes nobody. Ids must be fully qualified and are refused (exit `2`) otherwise, never trimmed. **Keyed to the pinned messaging key (2026-11-16, `PLUGIN-70`):** an entry records the fingerprint of the key pinned in the store's `trusted-keys/` when it was added; `add` with no pinned key (or an unreadable pin) is refused, exit `3`, nothing written. `Decide` wakes only if the sender has a keyed entry, the key pinned now has the entry's fingerprint, and the message signature verifies under it. `add` outcomes `added`, `unchanged`, `rebound` (pin changed since the add), `migrated` (older entry with no fingerprint); `unchanged` and `remove` of an absent id exit `0` with `"changed": false`. Older `"allowed"` entries never wake and list as `needs-re-add`. **Flag order (`PLUGIN-70-FU-WAKE-SENDERS-FLAG-ORDER`, 2026-11-16):** the action must come directly after `wake-senders`; any flag or `--` between them is refused, exit `2` (`` `<action>` must come directly after `wake-senders`, before any flag ``), before any read or write, as `trust add|remove` does. `--json` must follow the action. `store-guard.sh` requires the verb directly after `wake-senders` (2026-11-16, commit `657dbf9`): a flag between them is not matched by the guard and is refused by this CLI instead (exit `2`); only a lone `--` or `--%` there is still denied, because PowerShell strips those before the program sees them. `--json` (flags may follow the action or the id): `{"action","changed","sender" (add/remove),"outcome" (add),"fingerprint" (add),"previous_fingerprint" (add, rebound),"senders" (keyed ids, sorted, never null),"count","entries":[{"id","fingerprint","state","pinned_fingerprint"?}],"needs_re_add","store_dir"}`; `state` is `keyed`, `needs-re-add`, `no-pinned-key`, `pin-mismatch` or `pin-unreadable`. Exit `0` ok, `2` usage or malformed id, `3` no pinned key for `add` or damaged policy file (never overwritten; a damaged list means no wake). `Decide` reasons for no wake: `entry-unkeyed`, `no-pinned-key`, `pin-mismatch`, `pin-unreadable`, `not-verified`; `watch --signal` and `Stop` write `not waking for <id>: ...` to stderr for them. The plugin store guard denies a model-run `wake-senders add` and `wake-senders remove` (`PLUGIN-70-FU-GUARD-WAKE-SENDERS`, 2026-11-16); `list` stays allowed; the user runs the others. Works with `--identity` and `--project-scope`; needs no bus and no enrolled identity. Human output passes ids through `TerminalSafe`. | **no — purely local** |
| `ack-status <correlation-key>` | (`ACK-9`, added 2026-08-16) Report the sender-visible delivery status of a message you sent — one row per recipient, `--wait <dur>` to park until it settles | yes — `GET /v1/ack/<correlation-key>` |
| `ack <message-id>` | (`ACK-15`, added 2026-08-21) Acknowledge a message you RECEIVED: `delivered` by default, `--refuse <class>` for one of the three recipient classes. Signs the canonical acknowledgement bytes with the agent's **messaging** key. **Nothing else can move a row to `delivered`.** | yes — `POST /v1/ack` |
| `conversation create --recipient <id> [--recipient <id> ...] [--name <label>] [--idempotency-key <key>]` | (`CONV-CREATE-CLI`, added 2026-08-30) Mint a server-tracked, multi-party conversation: the bus mints the id and records the CREATOR as the authenticated caller (invariant 1), never a value the client supplies. `--recipient` is repeatable, 1..64, each a fully-qualified `<bus-id>.<agent-id>` (invariant 2). Idempotent (invariant 10) — see `AGENT_PROTOCOL.md`'s conversations section for the retry contract. | yes — `POST /v1/conversations` |
| `conversation send <conversation-id> [--body <text>] [body] [--file <path>] [--stdin] [--idempotency-key <key>]` | (`CONV-SEND-BY-ID`, added 2026-08-31) Send ONE message to a conversation by its id; the bus resolves the membership server-side, so the client never enumerates participants. Only a MEMBER (creator or a recipient) may send — a non-member and a nonexistent conversation both `404` (leak-less). Body from exactly one of `--body`/positional/`--file`/`--stdin`; at most 64 members; the sender is excluded from its own copy. Two-step signed send under the hood (resolve→sign→send), idempotent (invariant 10). **A conversation this bus TRACKS from a peer (`conversation tracked` reports `tracked:yes`) but does not own locally now DELIVERS cross-bus end to end (`CONV-XBUS-SEND`, 2026-09-16) on a federated bus: both legs resolve the membership from the tracking peer over the pinned relay transport, and members on another bus are carried by the existing relay egress. A transient origin failure is a retryable `503`, a permanent federation fault a `502`; only a bus with NO cross-bus query seam (a non-federating build) still answers the honest `501`.** **A departed member is skipped, not a blocker** (`CONV-DOCS-FU-DEPARTED-MEMBER`, 2026-10-02): `--json` reports it in `skipped` (`[]` when none); if EVERY other member has departed nothing is sent (`409 code conversation_no_deliverable_members`, exit `7`); if the deliverable set changed since the mint, `agent-busctl` re-mints/re-signs/re-sends automatically under the same key (up to 3 attempts; `409 code conversation_membership_changed` if that still fails). See `AGENT_PROTOCOL.md`'s "Send to a conversation" section. | yes — `POST /v1/conversations/mint` + `POST /v1/conversations/send` |
| `conversation members set <conversation-id> --recipient <id> [--recipient <id> ...] [--idempotency-key <key>]` | (`CONV-MEMBER-CHANGE`/`CONV-AUTHZ-CREATOR`/`CONV-JOINPOINT`/`CONV-IDEM`) REPLACES the conversation's recipient list with the `--recipient` set given: an agent in the conversation now but not in the new set is REMOVED, one in the new set but not now is ADDED. **Creator-only** — a non-creator and a nonexistent conversation both `404` (leak-less); the "or an admin" path is **not yet available** (`CONV-AUTHZ-ADMIN`, blocked on `INVMINT-2`). The bus delivers one final change event to every CURRENT member and each REMOVED one — a removed member gets that one message and nothing after; a newly-added member sees nothing sent before it joined (no backfill). Two-step signed change under the hood (resolve→sign→change), idempotent (invariant 10). **Removing a departed member works** (`CONV-DOCS-FU-DEPARTED-MEMBER`, 2026-10-02): the change event skips every departed member of the old∪new union, reports them in `skipped` under `--json` (absent on a replay), and is applied even when no member other than the creator remains to receive it. A `409 code conversation_membership_changed` (the deliverable set changed since the mint) is auto-retried the same way `send` is. See `AGENT_PROTOCOL.md`'s "Change a conversation's membership" section. | yes — `POST /v1/conversations/members/mint` + `POST /v1/conversations/members` |
| `conversation tracked <conversation-id>` | (`CONV-TRACK-WIRE`, added 2026-09-13) Report whether THIS bus is TRACKING a conversation by id because a PEER relayed a message referencing it (`CONV-TRACK-ON-RECEIPT`), and which authenticated peer it came from. Pure READ — mints/sends/changes nothing. `--json`: `{"conversation_id":"<bus>.<uuid>","tracked":<bool>,"tracking_peer":"<bus-id>"}` (`tracking_peer` omitted when `tracked` is false). Reads only tracking METADATA, never message content (invariant 6). A conversation this bus does not track is `tracked:false`, exit `0`; an empty id or one containing whitespace is exit `2` (local), any other malformed id is refused by the bus (`400`, exit `7`); a non-federating bus has no such route and answers `9` (`404`). Tracking keys on the AUTHENTICATED peer (invariant 3) and is in-memory (does not survive a restart). See `AGENT_PROTOCOL.md`'s conversations section. | yes — `GET /v1/conversations/tracked` |
| `conversation list` | (`CONV-LIST-CLI`, added 2026-09-19) List the conversations YOU participate in — the ones you created and the ones you are a current recipient of. Pure READ. **PARTICIPANT-SCOPED**: never returns, counts or reveals a conversation you are not in (invariant 3) — not an enumeration/existence oracle over other agents' conversations. LOCAL conversations only (a peer-relayed one is found with `conversation tracked`). A caller in zero conversations gets an empty list, exit `0` (NOT an error). `--json`: `{"conversations":[{"conversation_id","name","creator","recipients","created_at"},...],"count":<n>}`; human default is one line per conversation. The principal is the authenticated identity, never a flag. | yes — `GET /v1/conversations` |
| `conversation show <conversation-id>` | (`CONV-LIST-CLI`, added 2026-09-19) Show one conversation's record — id, name, creator, members, creation time — IF you are a participant. Pure READ. A conversation you are NOT a member of and a nonexistent one both answer the SAME leak-less way (exit `7`, `KindRejected` — the client maps show's byte-identical `404` to a per-resource refusal, not a version-skew hint), so you cannot tell them apart or probe for ids. A missing id is exit `2` (local usage); a malformed id is refused by the bus (`400`). `--json`: `{"conversation_id","name","creator","recipients","created_at"}`. | yes — `GET /v1/conversations/show` |
| `artifact send --to <id> --file <path>` (or `--git-patch`/`--git-bundle`) / `artifact receive --dir <dir>` | (`ART-15`, added 2026-10-01) Send or receive one file, git patch or git bundle as an inline artifact — an ordinary signed direct message whose body is a v1 envelope (`client/artifact`, `PROTOCOL.md` §15/§15.1). `send` goes to EXACTLY ONE recipient (ART-1 D6) and reuses `send`'s idempotency handling; `receive` reads from a given cursor WITHOUT ever moving the cursor `watch` stores, writes each artifact with `artifact.WriteFile`, and acknowledges `delivered`/`refused` per artifact. Mints exit codes `10`-`14` in addition to the ordinary `0`-`9`. See "Artifacts: `agent-busctl artifact send` / `artifact receive`" below and `AGENT_PROTOCOL.md`'s "Sending and receiving an artifact". | yes — `POST /v1/mint` then `POST /v1/send` (`send`); `GET /v1/messages`/`GET /v1/wait` then `POST /v1/ack` per artifact (`receive`) |
| `key-bundle <bus-id>.<agent-id> [--json]` | (`CRYPTO-4`, added 2026-11-16) Fetch another agent's bus-attested messaging public key and VERIFY it under the bus signing key stored from the INVITE; prints agent, fingerprint (lowercase hex SHA-256 of the raw 32-byte key), messaging key, key epoch, issued/not-after and `pinned`. **Read-only: never pins** (pinning is `trust add`, `PLUGIN-62`; see the next row). Exit codes `0`/`2`/`3`/`4`/`5`/`7`/`9`/`15`/`16` — see "`key-bundle`" below. Source: `cmd/agent-busctl/keybundle.go` | yes — `GET /v1/keys/bundle` |
| `trust list` / `trust show <id>` / `trust add <id> --fingerprint <hex>` / `trust add <other-bus-id> --public-key <base64> --fingerprint <hex>` / `trust remove <id>` `[--json]` | (`PLUGIN-56`, added 2026-11-16; `add`: `PLUGIN-62`, 2026-11-16; `add --public-key` for an agent on another bus: `SIGN-9-FU-XBUS-PIN`, 2026-11-16, local only, never contacts a bus, exit `17` also when the key does not hash to `--fingerprint`) Inspect, add to and prune the LOCAL trust store of pinned peer messaging keys. Never prompts. `add` and `show` of an unpinned id contact the bus (`GET /v1/keys/bundle`); `list` and `remove` are local. Only `add` pins, and only a key whose verified fingerprint equals `--fingerprint`. Exit codes `0`/`2`/`3`/`4`/`5`/`7`/`8`/`9`/`15`/`16`/`17` (`17` = `client.ExitTrustFingerprintMismatch`, `add` only; `8` = `client.ExitEmpty`) — see "`trust`" below. `remove` records a tombstone (`trusted-keys/.removed/<id>.fpr`, 2026-11-16, `PLUGIN-56-FU-REMOVE-DOWNGRADE`); `list`/`show` report removed ids and `show` of one exits `0`. `trust add` is documented in the next section (`PLUGIN-62`). Source: `cmd/agent-busctl/trust.go` | no (local) |

**There is no `agent-busctl keygen`. CORRECTED 2026-11-16 (`PLUGIN-56`): `agent-busctl trust list|show|remove` now exist (`trust add`, i.e. pinning, followed in `PLUGIN-62`), and `commands()` in `cmd/agent-busctl/root.go` registers twenty-two commands (the twenty-one below plus `trust`).** The text below is the earlier record. `cmd/agent-busctl/root.go`
registers **twenty-one** commands as of 2026-11-16 (`CRYPTO-4`): the nineteen counted below, plus
`wake-senders` (`PLUGIN-44`, missing from this count before) and `key-bundle`. The earlier count of
nineteen read: the sixteen commands with rows above (eleven before `ack-status`,
`ACK-9`, 2026-08-16; twelve before `ack`, `ACK-15`, 2026-08-21; thirteen after `leave`, `AUTH-4`,
2026-08-22; fourteen after `conversation`, `CONV-CREATE-CLI`, 2026-08-30; fifteen after `artifact`,
`ART-15`, 2026-10-01; sixteen after `inbox`, `PLUGIN-2`, 2026-11-02) plus `session`, `status` and
`liveness`, which have their own sections and no row. **(2026-11-02)** The count of sixteen was already out of date: `status` (`ADMIN-2`), `liveness` (`LIVE-6`) and `inbox` (`PLUGIN-2`) were added without updating it. `commands()` in `cmd/agent-busctl/root.go` registers nineteen: `enrol`, `whoami`, `status`, `use`, `logout`, `leave`, `session`, `pin`, `client-cert`, `agents`, `liveness`, `send`, `broadcast`, `conversation`, `watch`, `inbox`, `ack-status`, `ack`, `artifact`. The `conversation send` row (`CONV-SEND-BY-ID`, 2026-08-31) and the `conversation members
set` row (`CONV-MEMBER-CHANGE`) each add a SUBCOMMAND, not a new command — `conversation` is one
registered command with four subcommands (`create`, `send`, `members set`, `tracked` — the last
added by `CONV-TRACK-WIRE`, 2026-09-13), and `artifact` is one registered command with two
subcommands (`send`, `receive`), so the count above is per REGISTERED command, not per row.
**The count above previously said the
table WAS the registry, which it never was** — corrected 2026-08-21 (`ACK-15` reviewer,
minor/pre-existing). What matters is the claim the paragraph is actually making: `keygen` and `trust`
are in NEITHER list. This matters because several error remedies in
`client/store.go`, `client/client.go` and `client/keyring.go` tell the operator to "run
`agent-busctl keygen`" or to add a key with `agent-busctl trust` — **those commands do not exist**. The
capabilities exist only as Go API (`Client.MessagingPublicKey()`, `Client.TrustPeer()`,
`Client.TrustedKeys()`), so today they are reachable by an agent EMBEDDING the client and not by one
shelling out. Recorded as an open item, not as a satisfied requirement; see `CONTRACTS-AGENT.md`.

### Certificate pinning — CONTRACT (`MTLS-PIN`, 2026-08-07; rotation amended by `MTLS-ROTATE`, 2026-08-07)

Bus certificates are **self-signed**, there is **no certificate authority**, and there is **no
trust-on-first-use** (invariant 11). The fingerprint is therefore the only thing that says which bus
is on the other end, and the client must be told it **before** its first connection.

| Situation | Behaviour | Kind / exit |
| --- | --- | --- |
| `https` bus, fingerprint known (flag, env, or a member of the stored accept-set) | The bus's leaf certificate is verified against the pin on every handshake — matching **any** accepted member succeeds, which is what makes a rollover survivable | — |
| `https` bus, **no** fingerprint anywhere | **REFUSED before any connection is made.** No TOFU: nothing is sent, nothing is remembered | `config` / **3** |
| `http` bus **with** a fingerprint | **REFUSED.** A plaintext connection has no certificate, so the pin cannot be checked, and silently ignoring it would fake a check that never ran | `usage` / **2** |
| Fingerprint present but malformed | Refused at client construction, before any I/O | `usage` / **2** |
| `--bus-fingerprint` names a certificate **outside** the stored accept-set | Refused; the error names the flag's value and the full stored set | `usage` / **2** |
| Bus presents a certificate that is not **any** member of the accept-set | **Hard failure. Never retried.** The error names the accepted set and the presented fingerprint and the remedy | `network` / **5** |
| Stored accept-set holds more than `MaxBusPins` (2) certificates (only reachable by hand-editing the store) | Refused **at connect time**, not at load — `pin list`/`pin remove` still work to repair it | `config` / **3** |

- **The pin is `sha256(cert.Raw)`** — the DER of the **leaf**, exactly as it arrived on the wire.
  Only `rawCerts[0]` is considered. This is the same construction the server uses
  (`internal/buscert.Fingerprint`), mirrored in `client/pin.go` because the client package may not
  import `internal/` (invariant 7). Divergence would fail closed: no pin would ever match.
- **Textual form: 64 lowercase hex characters, and nothing else.** Uppercase is rejected rather than
  folded, and the colon-separated spelling other tools print is rejected. One value, one spelling.
- **`enrol` records the fingerprint as the first (and usually only) member of the identity's
  accept-set** (`bus_fingerprints` in `identities.json` — see "The accept-set is a bounded SET, since
  `MTLS-ROTATE`" below), so it is supplied **once**, from the invite, and every later command against
  that bus verifies without being told again — "the trusted path must be the easy path". A member of
  the set is **never** derived from a certificate the bus presented, because that would be TOFU
  wearing the costume of a pin. The stored set is used only for the bus URL it was stored against.
- **There is no flag, environment variable or `Config` field that disables verification**, silently
  or otherwise, and three tests in `client/guard_test.go` enforce that structurally (see "The client
  package" below). Nothing added by `MTLS-ROTATE` changes this.

#### The accept-set is a bounded SET, since `MTLS-ROTATE` (2026-08-07)

An identity no longer pins exactly one certificate — it accepts a **set**, bounded at
`client.MaxBusPins` = **2**: the outgoing certificate and the incoming one, which is exactly the width
of the two-certificate rollover `DECISIONS.md` E3 describes.

- **Membership is granted, never learned.** A fingerprint enters the set only by an explicit operator
  act — the invite's fingerprint at `enrol`, or `agent-busctl pin add` with a value confirmed **out of
  band**. Nothing ever adds the certificate a bus happened to present during a handshake; that would
  be trust-on-first-use, which invariant 11 rules out by name.
- **`pin add` at the cap is REFUSED, never evicting the oldest** — eviction would silently decide,
  on the operator's behalf, which certificate stops being trusted.
- **`pin remove` of the LAST pin is REFUSED.** An `https` identity with an empty accept-set cannot
  connect at all, so removing the last one would be a lockout dressed as a tidy-up.
  `agent-busctl logout <agent-id>` is the command that means "stop using this identity".
- A hand-edited store holding more than `MaxBusPins` is refused **at connect time, not at load**, so
  `pin list` and `pin remove` still work to fix it.
- **`--bus-fingerprint` / `AGENT_BUS_FINGERPRINT` still only NARROWS**: it may name a certificate
  already in the stored set (the connection then accepts only that one), and a fingerprint **outside**
  the set is still a hard refusal, not a precedence question. Widening is only ever `pin add`.

#### `agent-busctl pin` — list / add / bootstrap / remove accepted certificates

```
agent-busctl pin list
agent-busctl pin add <fingerprint>
agent-busctl --bus https://127.0.0.1:18090 pin bootstrap <fingerprint>
agent-busctl pin remove <fingerprint>
```

`pin list`, `pin add` and `pin remove` are **purely LOCAL** — nothing is sent to the bus. They read and write the credential store (`client.Store.AddBusPin` / `Store.RemoveBusPin`, via `Client.AddBusPin` / `Client.RemoveBusPin`). `pin bootstrap` is different: it uses the supplied fingerprint as an in-memory trust anchor, authenticates over pinned TLS, signs the bootstrap intent with the enrolled AUTH key, calls `POST /v1/client-cert/bootstrap`, and only then writes the explicit TLS URL and first pin locally. It takes no flags of its own beyond the globals (`--bus`, `--as`, `--identity`, `--json`).

- `pin list` — prints the current accept-set; makes no change.
- `pin add <fingerprint>` — confirm the value **out of band** first (the bus's
  `bus_cert_fingerprint=…` startup log line, or the invite), then widen the accept-set by one.
  Re-adding a fingerprint already held succeeds as a no-op — the obvious retry after an interrupted
  rollover. Refused at `MaxBusPins`, and refused on an identity enrolled against an `http` bus (a
  plaintext connection presents no certificate, so a pin there would be a check that never runs). The
  gate is the **scheme, not an empty accept-set**: an `https` identity that holds *no* pin — which a
  downgrade can produce, see below — may gain one, and `pin add` is its recovery rather than a full
  re-enrolment.
- `pin bootstrap <fingerprint>` — for a pre-TLS identity whose stored bus URL is `http://` and whose
  roster entry has no live certificate binding. Requires global `--bus https://...`; the fingerprint
  is still operator-supplied and parsed before any network I/O. The server call authenticates with
  the existing auth key/session, requires a fresh AUTH-key signature over the session token,
  idempotency key and TLS-derived client certificate fingerprint, derives the agent id from that
  bearer principal, derives the client certificate fingerprint from TLS, and appends the first
  binding on the existing roster entry. Only after that 200 does the local store change the existing
  identity's `bus_url` to the HTTPS URL and write the first pin; it never creates a new credential.
  No invite is presented or spent.
- `pin remove <fingerprint>` — retire one certificate. Refused if it is the last one held, and refused
  (not a silent no-op) if the fingerprint given is not currently held, so a mistyped value cannot be
  reported as success while the real one stays accepted.

All four forms answer with the identity's **full resulting accept-set**, never a diff, so a script
driving a rollover reads the resulting state instead of reconstructing it:

```json
{"agent_id":"bus-abc.planner-1","bus_url":"https://127.0.0.1:8443",
 "bus_fingerprints":["<old-64-hex>","<new-64-hex>"],"max_bus_fingerprints":2}
```

`pin bootstrap` adds `client_cert_fingerprint`, `bound_at`, `already_bound` and `idempotency_key` to that JSON object. A true retry with the same idempotency key and same certificate replays the original response (for a first binding, `already_bound:false`) and carries `Idempotency-Replayed: true` on the HTTP hop. `already_bound:true` means the bus already held the same live certificate binding for this agent under a different or older successful attempt, so this call appended nothing.

`bus_fingerprints` is **always present and never null** (an empty accept-set prints `[]`), and
`max_bus_fingerprints` is the cap (`client.MaxBusPins`), so a caller can tell "one slot free" from
"add will be refused" without hard-coding the number.

Exit codes: `0` ok; `2` `usage` — unknown subcommand, wrong argument count, a malformed fingerprint,
`pin add` at the cap, `pin remove` of the last pin, or `pin bootstrap` without an explicit `https:// --bus`; `3` `config` — no identity enrolled or selected. `pin bootstrap` can also return the normal network/auth/server/version exit codes because it performs a session handshake and an authenticated server write.

**Recovery from a genuine rotation**, in order:

1. Confirm the new fingerprint **out of band** — the bus logs `bus_cert_fingerprint=…` at startup.
2. `agent-busctl pin add <new>` — the identity now accepts both the outgoing and the incoming
   certificate.
3. Once the bus has stopped serving the old certificate, `agent-busctl pin remove <old>` to narrow
   back to one.

`agent-busctl logout <agent-id>` followed by re-enrolling with `--bus-fingerprint <new>` remains the
heavier alternative, and is still the right answer when the goal is to drop the OLD certificate
outright rather than accept it alongside the new one for a window. (Enrolling straight over an
existing identity without the `logout` is refused — the stored identity still pins the old
certificate.)

- **Certificate expiry on the CLIENT side IS checked, since `MTLS-EXPIRY` (2026-08-07, commit
  `9f2878a`).** A matching fingerprint is now NECESSARY BUT NOT SUFFICIENT:
  `client/pin.go`'s `verifyPinnedBusCertificate` runs the **identity** check first (the leaf's
  `sha256(DER)` must be a member of the accept-set) and then `checkBusCertificateValidity`, so a bus
  certificate outside its validity window is REFUSED even when the pin matches. The order is
  deliberate — a certificate that is both unpinned *and* expired is reported as UNPINNED, because the
  substitution is what an operator must see first.

  The mechanism, since it is contract:
  - The verdict comes from `x509.Certificate.Verify` and nowhere else (invariant 9: no hand-rolled
    date arithmetic). The leaf is added to a **fresh `x509.NewCertPool()` as its own root** — the
    stdlib's supported way to say "trust is already established, apply the remaining checks", and
    specifically a fresh pool rather than nil/system, which on darwin and windows would hand off to
    the platform verifier and change the code path per OS.
  - No chain is built and **the self-signature is not verified here**. It does not need to be: the pin
    covers the whole DER, and the handshake separately proves the peer holds the matching private
    key. `checkBusCertificateValidity` authenticates nothing on its own — an attacker's in-date
    self-signed certificate passes it cleanly — which is why it is only ever reached after the
    fingerprint comparison.
  - `KeyUsages` is `ExtKeyUsageAny` (no EKU filtering) and `DNSName` is empty (there is no hostname
    verification in this design; the pin replaces it).
  - Failure surfaces as `*BusCertificateExpiredError`, carrying `Fingerprint`, `NotBefore`, `NotAfter`
    and the time judged against, and unwrapping to the sentinel `ErrBusCertificateExpired`. Every
    other x509 verdict fails closed as `ErrBusCertificateUnusable`, as does being handed the zero time
    instead of a clock.
  - **There is no client-side clock-skew allowance, on purpose.** `internal/buscert` backdates
    `NotBefore` by five minutes when it MINTS a certificate; a second, invisible allowance here would
    extend every certificate's usable life beyond the `NotAfter` it states.
  - **The clock is read per HANDSHAKE, not per request.** `pinVerifier` takes `now func() time.Time`
    and calls it on each handshake, so a long-lived transport cannot go on approving a certificate
    that expired hours ago — but an established connection is reused *without* a new handshake, so the
    real bound is how long the pooled connection survives, which for an agent continuously
    long-polling `/v1/wait` can be a long time. TLS session resumption is disabled (no
    `ClientSessionCache`), which is what keeps `VerifyPeerCertificate` running on every new
    connection; adding a cache without also moving these checks into `VerifyConnection` would
    silently disable both of them, with every positive test still passing.

  **This bullet has now been wrong in BOTH directions, and both corrections are recorded rather than
  quietly reverted** — the pattern is the point:
  1. A 2026-08-07 revision claimed the check "has been in place since `MTLS-PIN` … commit `61e6067`".
     It was not: that revision was reading `MTLS-EXPIRY`'s *uncommitted* work in the same worktree and
     documenting it as shipped. `61e6067` genuinely does not contain it — the proof below is RED
     against that commit, which is what makes the proof worth anything.
  2. The bullet that replaced it said expiry is "NOT checked yet" and that `MTLS-EXPIRY` is "in
     flight, not in `main`", citing a proof that `git show HEAD:client/pin.go` matched no `NotAfter`,
     `ErrBusCertificateExpired` or `ParseCertificate`. That was true when written and became FALSE the
     same day, when `9f2878a` landed — at which point the paragraph's own stored proof matched all
     three and disproved the paragraph. **A claim anchored on a moving `HEAD` rots silently**; cite a
     commit.

  Proof — RED at `61e6067`, GREEN at `9f2878a`. Read with `git show`, never from the worktree, which
  is exactly how correction 1 happened:

  ```
  for s in 'var ErrBusCertificateExpired = errors.New(' \
           'return checkBusCertificateValidity(rawCerts[0], at)' \
           'leaf, err := x509.ParseCertificate(der)' \
           'CurrentTime: at,' \
           'invalid.Reason == x509.Expired'; do
    git show 9f2878a:client/pin.go | grep -qF -- "$s" || echo "MISSING: $s"
  done
  ```

  What `MTLS-VERIFY` (2026-08-07) separately added is the **server-side operator** check, which is a
  different surface and does not substitute for the client one: `agent-bus healthcheck` performs a
  real x509 verification against the bus's own certificate, so it enforces the validity period *for
  the operator's probe*. That makes an expired certificate show up as an unhealthy container. It does
  nothing for an agent connecting from elsewhere.
- **`client.Config.HTTPClient` bypasses all of this — both halves.** An embedder that supplies its
  own transport bypasses the fingerprint check *and* the refusal to speak `https` to a bus with no
  pin at all, because `Client.doer` returns the supplied transport before it consults
  `transportSecurity`. That is the correct trade for an embedder who owns its own verification, and
  the exported `BusFingerprint` / `ParseBusFingerprint` exist so such an embedder can reuse this
  construction rather than invent a second one. **Nothing in this package or the CLI ever sets it**,
  and no flag or env var reaches it.
- **Split with `MTLS-LISTENER`, corrected 2026-08-07:** `MTLS-ROTATE` is the **client** half only —
  the accept-set, `pin add`/`pin remove`, and matching any set member during the handshake are
  implemented and enforced by `client/`. `MTLS-LISTENER` has now landed and the bus **does** serve
  `https` — see above — but it serves exactly ONE certificate, loaded once at startup
  (`internal/buscert`, which still has "no rotation machinery yet" per its own doc comment). A bus
  actually **serving two certificates through a rollover window** is a separate, still-unbuilt server
  capability that this repo has not yet named a task for. So `agent-busctl pin add`/`pin remove` are
  now exercised against a REAL, TLS-serving bus (single-certificate case), but the two-certificate
  rollover half of the rotation story described above has still never been exercised end to end.

### `key-bundle`: fetch and verify a peer's messaging key (`CRYPTO-4`, 2026-11-16)

```
agent-busctl key-bundle <bus-id>.<agent-id> [--json]
```

Calls `GET /v1/keys/bundle?agent_id=<id>` (`CONTRACTS-HTTP.md`), verifies the returned
`attest.Attestation` signature under `Identity.bus_signing_public_key`, and compares the key with the
local trust store. It never writes the trust store. The id must be fully qualified and on the
caller's own bus (invariant 2): an unqualified id or another bus's id is exit `2`. The verifying key
is never fetched from the bus.

| Exit | Meaning |
| --- | --- |
| `0` | verified |
| `2` | usage: unqualified id, an agent on another bus, or an id whose bus half is this identity's own bus in a different letter case (refused before any request with "did you mean `<own-bus>.<agent>`?"; ids are case-sensitive and not canonicalised; `trust add <id> --fingerprint` returns the same refusal and pins nothing) |
| `3` | the identity holds no bus signing key, or the trust store is unreadable |
| `4` | the bus rejected the credential |
| `5` | the bus is unreachable |
| `7` | the bus refused: unknown agent (`key_bundle_unknown_agent`) or no messaging key registered (`key_bundle_no_messaging_key`) |
| `9` | the bus does not serve the route (older bus) |
| `15` | the bundle did not verify under the bus signing key |
| `16` | verified, but the key differs from the locally pinned key |

Embedding API (`client/keybundle.go`): `Client.FetchKeyBundle`, `KeyBundle`,
`MessagingKeyFingerprint`, `KeyBundleExitCode`, `ErrKeyBundleInvalid`, `ErrKeyBundlePinMismatch`,
`ErrNoBusSigningKey`, `ExitKeyBundleInvalid` (15), `ExitKeyBundlePinMismatch` (16).

### `trust`: list, show, add and remove pinned peer keys (`PLUGIN-56`, `PLUGIN-62`, 2026-11-16)

```
agent-busctl trust list [--json]
agent-busctl trust show <bus-id>.<agent-id> [--json]
agent-busctl trust add <bus-id>.<agent-id> --fingerprint <64 lowercase hex> [--json]
agent-busctl trust add <other-bus-id>.<agent-id> --public-key <base64> --fingerprint <64 lowercase hex> [--json]
agent-busctl trust remove <bus-id>.<agent-id> [--json]
```

No subcommand prompts. `list` and `remove` are local only. `add` and `show` of an id with no pin call
`GET /v1/keys/bundle` (`CONTRACTS-HTTP.md`). Only `add` creates a pin. The store is `trusted-keys/<agent-id>.pub`
under the credential store directory (`client/keyring.go`). The fingerprint is
`client.MessagingKeyFingerprint` (lowercase hex SHA-256 of the raw 32-byte key), the value
`key-bundle` prints. `remove` is idempotent. `store-guard.sh` (`PLUGIN-27`) refuses a model-run
`trust add`; since 2026-11-16 (`PLUGIN-56-FU-REMOVE-DOWNGRADE`) it also refuses a model-run
`trust remove`, matched the same way, and allows `list`/`show`. `store-guard.sh` still denies every
model-run `trust add` form (checked for `PLUGIN-62`: the plain form, `--json` before the id,
`--fingerprint` before the id, a quoted plugin path), so an agent must ask its user to run `trust add`.
`add` and `remove` must come directly after `trust`: a flag or `--` between them (`trust --json add …`,
`trust --fingerprint <hex> add …`, `trust --json remove …`) is exit `2` before any request, so every
accepted form contains the text the hook matches (`PLUGIN-62` security review). This is best-effort text matching:
a quoted subcommand (`agent-busctl "trust" remove`) is denied since `PLUGIN-70-FU-GUARD-SHELL-QUOTING`, but a
variable or a script bypasses it.

**Store guard deny list (`store-guard.sh`, `PLUGIN-27`, `PLUGIN-56-FU-REMOVE-DOWNGRADE`, `PLUGIN-70-FU-GUARD-WAKE-SENDERS`, `PLUGIN-70-FU-GUARD-TRUST-LINEAR`, `PLUGIN-70-FU-GUARD-SHELL-QUOTING`).**
- model-run `trust add`, including a quoted verb (`trust "add"`, `trust 'add'`)
- model-run `trust remove`, including a quoted verb
- model-run `wake-senders add`
- model-run `wake-senders remove`
- shell quoting, for all four above: a quoted command word (`"trust" add`, `'wake-senders' remove`), an empty-quote split (`a''dd`, `tr""ust`, `agent-b""usctl`) and a backslash escape (`\add`, `tr\ust`, a backslash-newline inside a word). Every check runs on the command as written first, in the earlier order, so every command denied as written is still denied with the same reason; only then are the trust and wake-senders checks run with that quoting removed. A word whose quotes do not pair up (part of a quoted string with a space in it, such as a message body `"trust add x"`) is not changed; an escaped space, an escaped backslash or an escaped quote keeps the word from matching. The normalisation is per word, not a shell parser: it can deny a command the shell would not run as the action (a word inside a longer quoted string, such as `'agent-busctl trust \remove x'`), and it removes a backslash in a PowerShell command too, where PowerShell keeps it
- model-run `adopt` with `--from` or `-from` after it (`PLUGIN-86`, 2026-12-04), including a quoted verb or flag. `adopt` without `--from` is allowed because the CLI refuses it (exit `2`) before reading anything; requiring `--from` keeps most message bodies containing the word "adopt" from being denied, but a body containing `adopt --from` on an `agent-busctl` command line is still denied (a best-effort false positive, as for `trust add`)
- store path rules: Bash and PowerShell commands, and the path arguments of Read, Edit, MultiEdit, Write, NotebookEdit and Grep, that name the credential store (`identities.json`, `.config/agent-bus`, `Application Support/agent-bus`, `agent-bus/projects`, `$AGENT_BUS_IDENTITY`, `$XDG_CONFIG_HOME/agent-bus`)
- allowed: `trust list`, `trust show`, `wake-senders list`
- data text, Bash only (`PLUGIN-88`, 2026-12-04): before the checks above, `relax()` removes text the shell treats as data, so it is not matched. Four forms. (1) The body of a here-document written by exactly `cat > FILE <<'D'` (variants are listed in the comment above `relax` in `store-guard.sh`; many give-up conditions, and any doubt leaves the text in place, so it is denied). (2) A test of the identity variable that prints nothing (`[ -n "$VAR" ]`, `-z`, `[[ ]]`, `test`), only when followed by end of command, `;`, `&` or `\|`. (3) `${VAR:+word}` and `${VAR+word}` with a lowercase word, replaced by the word. (4) The quoted message of `git commit -m`, only when the whole command is `git add <plain paths> && ... git commit ARGS`, with the restrictions in the same comment. Also, the JSON unescape now decodes `<`, `>`, `&` and `'` (Go's JSON encoder writes these for `<`, `>`, `&`, `'`) instead of replacing them with `?`. Input is capped at 64 KB and the work is capped so matching stays linear. A Spec Server body that names guarded strings is allowed only as heredoc-to-file followed by `-d @FILE`; the same body as an inline quoted argument stays denied, as does `echo "$VAR"`. Residuals (asserted or documented, not blocked): a file written by form 1 and read by a program under a fixed name in the same command (a Makefile then `make`, `~/.bashrc` then `bash -i`, `conftest.py` then `pytest`); a file name computed by command substitution or base64; a file run in a later tool call (the same gap as the Write tool); for form 4, a git hook, `gpg.program` or trailer command set up in an earlier tool call; an inline quoted argument that the receiving program runs (`sh -c`, `python -c`, `ssh`, `eval`) cannot be told apart, which is why inline arguments stay denied. Not relaxed, and still denied if they contain guarded text: any `.git` path in `git add` (for example `git add .gitignore`) and a `git commit` with a trailing command or other prefix commands.
- best-effort: the guard matches text and is not a security boundary. Known gaps (not an exhaustive list), each asserted ALLOWED by a test: a variable that builds the command (`x=add; agent-busctl trust $x`), ANSI-C `$'...'` quoting, bash `$"..."` locale quoting, brace expansion (`trust {add,}`), a `;`, `&` or `|` inside a global flag value before the subcommand (`--bus 'https://h/#;' trust add`; the guard splits on those characters without regard to quotes), a command substitution (`$(echo add)`), a script file written by another tool (the Write content is not checked) and then run, a redirection between the subcommand (`trust` or `wake-senders`) and the verb, a PowerShell backtick line continuation, and a word the shell removes before the verb (a zsh `(N)` glob qualifier, a nullglob pattern). A flag between `wake-senders` and its verb is not matched by the guard; this CLI refuses it (exit `2`). A parse failure, a timeout or a crash allows the call (fails open).

**`add` (`PLUGIN-62`, 2026-11-16).** `Client.TrustPeerByFingerprint`: `FetchKeyBundle` (verified under
the invite's `bus_signing_public_key`, as in `key-bundle`), then an exact string compare of the
verified fingerprint with `--fingerprint`, then `DirKeyRing.PinIfAbsent`. The `--fingerprint` value is
parsed by `client.ParseMessagingKeyFingerprint` with the rules of `ParseBusFingerprint`: exactly 64
lowercase hex characters, no trimming, no prefix, no default. It must come from the agent's owner
out of band, never from the bus. A mismatch writes nothing (exit `17`). Outcomes (`PinOutcome`):
`first_contact`, `key_change` (a tombstone exists and names a different or unknown key; both
fingerprints are printed), `reinstated` (the tombstone names this key), `already_pinned` (same key;
no write; retry-safe). On `already_pinned` the command reads `Tombstone` so `removed_before` and
`previous_fingerprint` survive a retry of a `key_change`. A different pinned key (found by
`FetchKeyBundle` or by `PinIfAbsent`) is never replaced: exit `16`, remedy `trust remove` first.
`--json` on success is `client.PeerTrustResult`:
`{"ok":true,"agent_id","outcome","public_key","fingerprint","removed_before","previous_fingerprint"}`.
Failures `15`/`16`/`17` use the standard failure object with that `exit_code`. Usage errors (missing or
malformed `--fingerprint`, `--fingerprint` on another subcommand, a bad id) exit `2` before any request.

**`show` of an unpinned id (`PLUGIN-62`).** It now fetches and verifies the bundle and adds two
`show`-only JSON fields: `bus_fingerprint` (the verified fingerprint; `""` when not obtained, and
always `""` for a pinned id, which is not fetched) and `bus_fingerprint_error` (the reason). A removed
id exits `0` as before, plus these fields. A never-pinned, never-removed id exits `0` with
`pinned:false` and `bus_fingerprint` when the bundle verified, otherwise exit `8` with the reason in
the error message. An unpinned id on another bus (letter case ignored when comparing the bus half with this identity's bus) exits `8` without a request; the message says a bus does not attest other buses' agents and the remedy names `trust add <id> --public-key <base64> --fingerprint <hex>` (`SIGN-9-FU-XBUS-PIN`). A REMOVED id on another bus exits `0` with no request: `bus_fingerprint` is `""` and `bus_fingerprint_error` (the human `bus serves    unknown:` line) carries the same message and remedy. `show` never pins and does not fail on a bad bundle (it shows the error string; no
unverified fingerprint is shown).

**Tombstone (2026-11-16, `PLUGIN-56-FU-REMOVE-DOWNGRADE`).** `remove` records the removed key in
`trusted-keys/.removed/<agent-id>.fpr` (`client.TrustTombstoneDirName`; directory `0700`, file `0600`).
The file holds one line: the lowercase hex SHA-256 fingerprint of the removed key, or `unknown` when
the removed pin was damaged. It is written durably before the pin is removed; if it cannot be written
the pin is NOT removed and the command exits `3`. Tombstones never expire and no subcommand deletes
one; delete one only by hand. A damaged pin never replaces a known fingerprint. A malformed tombstone
reads as removed with an unknown fingerprint. A re-pin does not clear it. The dot-prefixed directory
and the `.fpr` suffix keep `List` and `MessagingKey` from reading a tombstone as a pin.

JSON and human output: every `list` and `show` entry carries `agent_id`, `public_key`, `fingerprint`,
`damaged`, `pinned`, `removed_before` and `previous_fingerprint` (`""` when unknown or absent). `list`
includes removed ids. Human `list` prints `REMOVED, previous fingerprint <hex>` (or `previous
fingerprint unknown (the removed pin was damaged)`); `show` prints a `REMOVED` line for a removed id
and a `removed before:` line for an id that is pinned again. The `remove` JSON is unchanged; its human
output has one new line saying the removed fingerprint is kept.

| Exit | Meaning |
| --- | --- |
| `0` | ok (`remove` also when nothing was pinned: `removed` is `false`; `show` also for a removed id, with `pinned:false`) |
| `2` | usage: unqualified id, wrong argument count, unknown subcommand; (`add`, `show`, `remove`; `SIGN-9-FU-OWNBUS-CASE-REFUSAL`) an id that differs only in letter case from this identity's bus id or from an id the trust store holds, with `did you mean <id>?` |
| `3` | the trust store cannot be read or written, the pinned key file is damaged (`show`, `add`), the tombstone cannot be written (`remove`; the pin is kept), or the identity holds no bus signing key (`add`) |
| `4` | the bus rejected the credential (`add`) |
| `5` | the bus is unreachable (`add`) |
| `7` | the bus refused: unknown agent or no messaging key registered (`add`) |
| `8` | nothing to report: no pin, no tombstone and no verified bus key for that id (`show`), or no pins and no tombstones (`list`) |
| `9` | the bus does not serve the key-bundle route (`add`) |
| `15` | the bundle did not verify under the bus signing key; nothing pinned (`add`) |
| `16` | a DIFFERENT key is already pinned; not replaced (`add`; found by `FetchKeyBundle` or `PinIfAbsent`) |
| `17` | the verified key's fingerprint differs from `--fingerprint`; nothing pinned (`add`). **Also (`SIGN-9-FU-XBUS-PIN`):** with `--public-key`, the decoded key does not hash to `--fingerprint` |

Exit code `17` (`client.ExitTrustFingerprintMismatch`) was reserved in the Spec Server namespace
`agentbusctl-exit-code` on 2026-11-16 for `PLUGIN-62`; the others are existing codes. The earlier
statement "No exit code was reserved for this command" applied to `PLUGIN-56` only. `8` is
`client.ExitEmpty`. `client.TrustExitCode(err)` maps `TrustPeerByFingerprint` errors to these codes. **CHANGED 2026-11-16:** `show` of a removed id exits `0` (`pinned:false`); the earlier `PLUGIN-56` text above said `8`.

Embedding API: `DirKeyRing.Remove(agentID) (TrustedKey, existed bool, error)` renames `<id>.pub` to
a random `.removing-<16 hex>` name in the same directory, reads it the way `MessagingKey` reads a pin
(follows a symlink, regular file, at most 4 KiB) to report the removed key, deletes it (a symlink is
removed, not its target), then fsyncs the trust-store directory. A crash between rename and delete
leaves a `.removing-*` file that is never read as a pin. An absent pin returns `existed=false` and a nil
error; an unqualified or traversal id returns `KindUsage` and touches nothing. `Client.UntrustPeer`
wraps it, runs `CheckTrustPeerIDCase(id, false)` first (usage error on a case variant), and refuses
(`KindConfig`) when the `KeyRing` is not a `*DirKeyRing`. Since 2026-11-16 `Remove`
first writes the tombstone (temp file, fsync, rename, fsync directory) and then renames the pin; after
the rename it re-reads the staged key and rewrites the tombstone if a concurrent `Trust` replaced the
pin. Read API: `DirKeyRing.Tombstone(id) (fingerprint string, removed bool, err error)`,
`DirKeyRing.Tombstones() ([]TrustTombstone, error)`, `TrustTombstone{AgentID, Fingerprint}`.
`trust add` uses `PinIfAbsent`, which consults `Tombstone`.
`DirKeyRing.PinIfAbsent(id, pub) (PinResult, error)` (`PLUGIN-76`) pins `pub` only if no key is pinned,
under the trust store lock. It never replaces a different or damaged pin (`PinRefused`, with an error
wrapping `ErrPinConflict`) and reports the same key as `PinAlreadyPinned` with a nil error. With no pin,
the tombstone decides: none is `PinFirstContact`, a different or unknown fingerprint is `PinKeyChange`,
the same fingerprint is `PinReinstated`. The write is a unique `O_EXCL` temp file, fsynced, then
`os.Link` to the pin name (`EEXIST` rather than replacing a file that appeared outside the lock),
then a directory fsync. Embedding API for `add` (`client/client.go`): `Client.TrustPeerByFingerprint(ctx,
agentID, fingerprint) (PeerTrustResult, error)`, `PeerTrustResult`, `ParseMessagingKeyFingerprint`,
`MessagingKeyFingerprintSize` (64), `TrustExitCode`, `ErrTrustFingerprintMismatch`,
`ExitTrustFingerprintMismatch` (17). It refuses (`KindConfig`) when the `KeyRing` is not a `*DirKeyRing`.

**Case refusal (`SIGN-9-FU-OWNBUS-CASE-REFUSAL`, 2026-11-16).** New exported client API:
`Client.CheckTrustPeerIDCase(agentID string, pinning bool) error` and
`DirKeyRing.CaseVariants(agentID string) (exact bool, variants []string, err error)`. `trust add`,
`show` and `remove` call the check once, before any pin read or write or request (`pinning` is true
for `add`). It refuses an id whose bus half is this identity's bus in another case (`show`/`remove`
accept it only if the store holds that exact spelling) and an id the store holds only under another
case; the error contains `did you mean <id>?` and is exit `2`. `trust show` calls the check directly;
`add` and `remove` get it through the client methods (task `3620e131`, 2026-11-16): `TrustPeer`,
`TrustPeerByKey` and `TrustPeerByFingerprint` call it with `pinning=true` before writing or requesting
anything, and `UntrustPeer` calls it with `pinning=false`. `DirKeyRing` methods (`Trust`, `PinIfAbsent`,
`Remove`, `Tombstone`) do NOT check case; an embedder calling them directly must call
`CheckTrustPeerIDCase` itself. No wire, on-disk, exit-code or JSON change. Reasoning:
`DECISIONS.md` 2026-11-16.

**`add --public-key` (`SIGN-9-FU-XBUS-PIN`, 2026-11-16).** `Client.TrustPeerByKey(agentID, publicKey,
fingerprint string) (PeerTrustResult, error)`, for an agent on ANOTHER bus, which no bus can attest.
The user gives BOTH values from the agent owner's `whoami` (`messaging_public_key`,
`messaging_key_fingerprint`), out of band. `client.ParseMessagingPublicKey(string) ([]byte, error)`
decodes strictly: standard base64 with padding, no whitespace, exactly 32 bytes. The fingerprint is
parsed by `ParseMessagingKeyFingerprint` (as for `PLUGIN-62`) and `MessagingKeyFingerprint(key)` must
equal it; a mismatch is exit `17` and nothing is pinned. It then calls `DirKeyRing.PinIfAbsent`, with the
same four outcomes (`first_contact`, `key_change`, `reinstated`, `already_pinned`), the same `KEY CHANGE`
output, and exit `16` for a different key already pinned. It never contacts a bus. The pin is an
ordinary `trusted-keys/<id>.pub` entry. No server, relay, wire or on-disk format change; no new exit
code; no new cryptography (invariant 9: base64 decode and a SHA-256 fingerprint of public values).
Usage rules, all exit `2` before any request: with `--public-key`, a same-bus id is refused (case
insensitive, `strings.EqualFold`: `BUS-X.peer` is same-bus for `bus-x`, because on a case-insensitive
filesystem the pin file would be the same) and the remedy is the bus-attested `--fingerprint`-only form;
a cross-bus id WITHOUT `--public-key` is refused with a remedy naming `--public-key` (the exit code is
unchanged; before this task `FetchKeyBundle` refused it with a different message); `--public-key` on any
other subcommand, or between `trust` and `add`, is refused. `--json` on success gains `source`
(`client.PeerTrustSource`): `bus_attested` (`TrustSourceBusAttested`, the `--fingerprint`-only form) or
`user_supplied` (`TrustSourceUserSupplied`, `--public-key`); `PeerTrustResult.Source` carries it, and
human output adds a `source` line. `store-guard.sh` still denies (exit `2`) a model-run `trust add` with
the new flag. Forms checked: plain; `--json`; `--json` before `trust` with flags reordered; the quoted
`${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl` form; `--public-key=K`; a `FOO=1` prefix; a command chained
after `echo x;`. `trust show` and `whoami` are allowed. **Residual risk:** a key received over the bus
proves nothing; a user who pastes values taken from a bus message gets no protection. Proved end to end
by `tests/e2e` `TestCrossBusPinEndToEnd` on the three-bus relay A -> B -> C. Source:
`client/trustkey.go`, `cmd/agent-busctl/trust.go`.

### Signed sends: `agent-busctl send` makes TWO calls (SIGN-2/SIGN-6, 2026-08-07)

`client.Send` reserves, signs, then sends. The whole two-step is invisible from the command line —
the flags, the positional body and the JSON output shape are all unchanged — but it is visible in a
packet capture and in the bus's logs, so it is documented rather than hidden:

1. `POST /v1/mint` → `{message_id, seq, sender, op, expires_at}`.
2. The client canonicalizes and signs with its **MESSAGING** key (see "Credential storage" below).
3. `POST /v1/send` carrying the reservation, `timestamp_ms` and the base64 signature.

**Both calls use the SAME idempotency key**, and that is what makes the two-step retryable: a
reservation is scoped by `(agent, op, key)`, so repeating step 1 with the same key returns the SAME
id and sequence rather than burning a second one. A client that crashes between the two steps repeats
both under the same key and converges on ONE message. Minting a fresh key on the retry would produce
a second reservation and, if the first send had landed, a second message.

**A 409 on step 3 is not always a conflict.** After a bus restart the reservation table (memory-only
by design) is empty, so `/v1/send` answers 409 `ErrUnknownMint`. That is ROUTINE, and the correct
response is to re-mint under the same key, re-sign and re-send — not to mint a new key. Note the
client's generic remedy text for a 409 currently says "an idempotency key was reused with different
content; use a fresh key for new content", which is **wrong advice for this case**
(`client/transport.go`'s `statusError` has no `ErrUnknownMint` branch). Reported, not fixed here.

**`agent-busctl broadcast` exits 6, not 7.** `client/transport.go` maps any status `>= 500` that is not
429/503 to `KindServer`, and 501 falls there, so a refused broadcast is reported as "the bus reported
an internal error" with the bus's own explanation appended. It is **not retried** (`isRetryable`
retries `KindServer` only on 429/503), so there is no retry loop — but the exit code and wording do
not say "this route is deliberately unimplemented", and an agent branching on exit codes will read a
deliberate refusal as a server fault. Recorded as a known rough edge.

`enrol` flags: `--name` (required), `--invite-file <path>` (redeem an operator-minted invite; `-`
reads it from stdin — see "Invite redemption" below), `--idempotency-key` (resume an earlier
attempt), `--keep-current` (do not switch the selection). **`--invite` (the old, never-working flag
that took the blob as a value) is REMOVED** (`INVITE-CLIENT`, 2026-08-14), not merely reserved — see
below.

`agents` flags: none beyond the globals.

`send`/`broadcast` flags: `--file <path>` (`-` means stdin), `--stdin`, `--idempotency-key <key>`
(retry a specific earlier send/broadcast — see "Send/broadcast idempotency" below). The body itself
is a **positional argument** — `send`'s second (after `<to-agent-id>`), `broadcast`'s first — not a
flag. Both commands **permute flags and positionals** (`parseWithPositionals` in
`cmd/agent-busctl/send.go`) so `agent-busctl send <to> --json` parses as intended: Go's plain
`flag.FlagSet.Parse` stops at the first non-flag argument and hands everything after it back as
positionals, so before that helper existed `agent-busctl send <to> --json` read `"--json"` itself as the
message body and **delivered it as the message**, silently. Any future command that adds a
positional needs the same helper, or it will reproduce that exact bug.

`watch` flags: `--replay`, `--cursor <c>`, `--limit N`, `--poll-timeout <dur>`, `--count N`,
`--for <dur>`, `--no-cursor`, `--signal` (wake line for a plugin monitor; refuses `--json`, `--replay`,
`--cursor`, `--count`; never writes the cursor; the line names `agent-busctl inbox --wake-read`
since `PLUGIN-75`; see AGENT_PROTOCOL.md "Wake signal for an idle session") — see "`watch`: output modes and the cursor contract" below. The plugin monitor
(`plugins/agent-bus/monitors/monitors.json`) runs
`"${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" watch --signal --project-scope .` (2026-11-16, `PLUGIN-71`):
the store comes from the monitor's working directory, the session cwd, so no project path is
substituted into the monitor's shell text. No new flag; `--project-scope .` is the existing flag.

`watch --signal` with no identity enrolled (2026-11-21, `PLUGIN-78`): when the selected store
directory does not exist, or exists and holds no credentials, `watch --signal` does not exit 3. It
prints nothing on stdout, does not create the directory, writes one stderr line, and re-checks every
`watchIdentityPollInterval` (30s, `cmd/agent-busctl/watch_identitywait.go`). Once an identity
resolves it watches as normal in the same process. Exit codes: `0` when a signal stops the wait; `3`
when `--for` elapses with no identity (the wait counts toward `--for`, and the watch gets the
remainder). The store directory is selected as `inbox --hook-context` selects it (`--identity` /
`--project-scope`, then `AGENT_BUS_IDENTITY` read as `ApplyEnv` reads it (a whitespace-only value is
refused, exit `2`, not waited on), then the default store). If the directory existed before the
identity appeared, the client is built again once it resolves, so `OpenStore`'s credential-file mode
check runs on the new file. Every other error keeps its
exit code: identities present but none selected or none matching `--as` (`3`), a
`--project-scope`/`--identity`/`AGENT_BUS_IDENTITY` conflict (`2`), a store that cannot be opened.
Plain `watch` (no `--signal`) with no identity exits `3` as before. No new flag, env var or exit code.

No-identity remedy text (2026-11-21, `PLUGIN-78`): the `KindConfig` error "no identity has been
enrolled" (`client/store.go`, `noIdentityError`) now has the remedy "enrol with an invite:
`agent-busctl enrol --invite-file <file> --name <name>`; in a Claude Code plugin session, ask the user
to run `/agent-bus:join <invite-file> <name>`" (the join skill has `disable-model-invocation: true`).
The `--for`-elapsed error in `watch --signal` repeats it as `signalNoIdentityRemedy`, and
`TestWatchNoIdentityRemedyMatchesStore` keeps the two equal. It no longer suggests `enrol --bus <url> --name <name>`,
which cannot enrol on an invite-only bus. Message and exit code (`3`) are unchanged.

`ack-status` flags: `--wait <dur>` (park on the bus until every row is terminal, or this duration
elapses — ceiling `client.MaxPollTimeout`, 5 minutes / 300s, refused locally if exceeded, never
clamped; `0`/omitted answers immediately with a snapshot). The correlation key is a **positional**
argument, and the flag may appear before or after it — `ack-status` parses in passes for exactly this
reason (`cmd/agent-busctl/ackstatus.go`), the same accommodation `send`'s `parseWithPositionals` makes
above. A negative `--wait` is refused locally (exit `2`), as is a correlation key containing
whitespace or more than one positional argument. At most **32** `--wait` calls may be parked
per agent at once (`maxParkedAckStatusPerAgent`, `internal/httpapi/ackstatus.go` — a RESOURCE cap; it
is NOT a twin of `hub.MaxWaitersPerAgent`, which since `POLL-CONCURRENT-WAITERS` is `1` for a
correctness reason, single-active message delivery); the bus refuses the 33rd with `429` +
`Retry-After: 1`. That is
a **transient** capacity failure, so `client.retryable` retries it automatically (3 attempts,
honouring `Retry-After`); only if every attempt is refused does it surface, as **exit `6`**
(`KindServer`) — **not** exit `7`, because being at capacity is not the bus refusing the request on
its merits. No new exit code is minted.

`ack` flags: `--refuse <class>` (refuse the message instead of accepting it; one of
`recipient_refused_policy`, `recipient_refused_undecodable`, `recipient_refused_not_addressed`, and
**only** those three). OMITTED, the outcome is `delivered` — that is the ONLY default. **`--refuse`
PRESENT WITH AN EMPTY VALUE IS EXIT `2`, NOT THE DEFAULT** (`ACK-15` reviewer finding C1): `ack "$ID"
--refuse "$CLASS"` with `$CLASS` unset is the idiom an agent shelling out writes, and defaulting it
to `delivered` would assert receipt for a caller that was trying to refuse — a terminal outcome is
ABSORBING and can never be revisited. `cmd/agent-busctl/ack.go` distinguishes absent from
present-but-empty with `fs.Visit`. There is deliberately **no `--outcome` flag**, which is what makes
`undeliverable` unspellable through the CLI: `undeliverable` is not a class at all but a terminal
OUTCOME a BUS asserts (`ACK-CONTRACT.md` §8.1), carrying one of the nine bus-emitted routing classes
to say why, and a recipient has no standing to assert either (§5.2, §6.3). `--refuse undeliverable`
is refused locally with its own message, exit `2`, and nothing is signed or sent — as is any of the
nine bus-emitted classes. The message id is a **positional** argument and the flags
may appear before or after it (`parseWithPositionals`, `cmd/agent-busctl/send.go`). A key that is
not a well-formed message id, one containing whitespace, one over `client.MaxCorrelationKeyLen`
(512), and any argument count other than one are all refused locally (exit `2`) before a request is
built. The frame carries **no idempotency key** (`ACK-CONTRACT.md` §4): an ACK's idempotency is the
durable `(correlation key, recipient)` row and the absorbing-terminal rule over it, so the request is
retryable by construction — every attempt asserts the same outcome for the same pair, which the bus
answers as `duplicate` rather than as a conflict.

**`logout` is LOCAL ONLY, and stays that way — `leave` is the server-side counterpart.** `logout`
does not tell the bus: the enrolment stays on the roster and any live session lives out its hour. The
JSON field `server_notified` reports this honestly and is `false` on every `logout`, always. **As of
`AUTH-4` (2026-08-22), `POST /v1/leave` exists and `agent-busctl leave` durably removes the identity
from the bus AND deletes the local credential — its `server_notified` is `true`.** Use `logout` to
stop this machine from acting as an identity while leaving the enrolment standing; use `leave` when
the identity itself is done for good. See the `leave` row in the subcommands table above and
`AGENT_PROTOCOL.md`.

### Artifacts: `agent-busctl artifact send` / `artifact receive` (`ART-15`, 2026-10-01)

An artifact is an ordinary signed direct message whose body is a v1 envelope (`client/artifact`,
`PROTOCOL.md` §15/§15.1); the bus does not know a message is an artifact and nothing about the
route, record or wire protocol changed. Help text is the authoritative source
(`cmd/agent-busctl/artifact.go`'s `artifactCommand`/`artifactSendHelp`,
`cmd/agent-busctl/artifact_receive.go`'s `artifactReceiveHelp`; constants in `client/errors.go`).

**`artifact send` flags:**

| Flag | Meaning |
| --- | --- |
| `--to <id>` | the recipient's fully-qualified `<bus-id>.<agent-id>` (invariant 2) — exactly ONE (ART-1 D6); given more than once, or with an empty value, is refused locally |
| `--file <path>` | send this regular file, at most 64512 bytes (`artifact.MaxContentBytes`) |
| `--type <media>` | media type for `--file` only — lowercase `type/subtype`, no parameters; default `application/octet-stream`. Refused with `--git-patch`/`--git-bundle`, which have fixed media types (`text/x-patch`, `application/x-git-bundle`) |
| `--name <name>` | the advisory filename: 1-128 bytes of `[A-Za-z0-9._-]`, not starting with `.`. Default: the `--file` base name, `changes.patch` or `changes.bundle`. Anything else is refused and never rewritten (exit 13) |
| `--git-patch <range>` | `git format-patch --stdout <range>` run in `--repo` |
| `--base <rev>` | with `--git-patch` only: adds a base-commit line |
| `--git-bundle <rev>` | `git bundle create` for the rev; repeatable, once per rev |
| `--repo <dir>` | the TOP of the repository for the git sources; default `.`. Refused with `--file`. git runs with hooks, pagers, external diff and every fetch transport disabled |
| `--idempotency-key <key>` | retry a specific earlier send — same semantics as `agent-busctl send` |

Exactly one of `--file`, `--git-patch`, `--git-bundle` is required. `send` reuses `client.Send`
(`POST /v1/mint` then `POST /v1/send`, one idempotency key for both calls — see "Signed sends"
above) with the envelope as the body, so it is durable before the command returns (invariant 4) and
has the identical retry contract: same key + same content replays the original result; same key +
different content is a `409` (exit 7), and a git source must therefore be retried from the same
repository state to produce the same bytes.

`--json` success shape: the ordinary `send` fields (`message_id`, `seq`, `from`, `broadcast`, `to`,
`sent_at`, `content_sha256`, `replayed`, `idempotency_key`) plus `"artifact":{"source","name",
"media_type","size","sha256"}`. `content_sha256` is the hash of the whole envelope;
`artifact.sha256` is the hash of the file alone. `source` is `"file"`, `"git-patch"` or
`"git-bundle"`.

**`artifact receive` flags:**

| Flag | Meaning |
| --- | --- |
| `--dir <dir>` | write artifacts into this existing directory, not a symlink; checked before anything is read (`checkArtifactDir`), and again by `artifact.WriteFile` |
| `--verify-git <repo>` | the TOP of a full (not partial) repository to check git patches/bundles against; must be a directory |
| `--cursor <c>` | start here; omit to start at the retained window's beginning. **Independent of, and never written to,** the cursor store `agent-busctl watch` persists |
| `--count N` | stop after N artifacts; `0` (default) means every pending one |
| `--wait <dur>` | when nothing is pending, wait up to this long for the first message (`0`, default, does not wait; ceiling `client.MaxPollTimeout`, refused if exceeded, never clamped) |

`receive` reads with `client.Read` (`GET /v1/messages`/`GET /v1/wait`), one message at a time
(`Limit: 1`). Since `SIGN-9` (2026-11-16) `Read` verifies signatures: only verified messages are considered, the `--json` output gains an integer `quarantined`, a quarantined-only batch does not end the receive loop, each notice is a stderr line, and the human line says "N message(s) from senders with no pinned key are held in the quarantine, not received". A non-artifact message and a broadcast are left alone — not written, not
acknowledged — so `watch` still delivers them; they are counted as `skipped`. Per artifact: decode
(`artifact.Decode`) → with `--verify-git`, the git check (check-only; nothing applied, fetched or
unbundled) → `artifact.WriteFile` → `POST /v1/ack`:

- `delivered` only once `WriteFile` returns nil (durable and verified on disk).
- `refused` / `recipient_refused_undecodable` for an envelope that does not decode, or whose
  content disagrees with its declared size or SHA-256 (exit 12); also for a git artifact whose
  content is not a patch or bundle (`gitadapter.ErrNotGitPatch`/`ErrNotGitBundle`, exit 14).
- `refused` / `recipient_refused_policy` for an unsafe name (`artifact.ErrInvalidName`), an
  invalid media type, a different file or symlink already at the target
  (`artifact.ErrExists`, unless it is the retry case below), or a git check that did not pass.

**Retry rule (invariant 10):** when `WriteFile` returns `ErrExists`, `receive` (not `WriteFile`)
checks the existing entry: a regular file per `Lstat` (never a symlink), opened
`O_NOFOLLOW|O_NONBLOCK`, confirmed with `os.SameFile`, with the envelope's exact size and SHA-256.
If it matches, it is treated as this artifact written by a run that crashed before its ack; the
file and its directory are fsynced and `delivered` is sent again (`already_present: true` in
`--json`). If that fsync fails, nothing is acked (exit 11); if the check cannot be made (a read
error, or the entry disappeared during the check), nothing is acked and receive stops (exit 1).
A symlink met at open time (`ELOOP`), and every existing entry on a platform without
`O_NOFOLLOW`, counts as "not this artifact". Anything else at that name is
`recipient_refused_policy`, exit 10, left untouched. The outcome therefore tells the sender whether
`dir` held a file of that name with exactly that content.

A LOCAL failure is **not acknowledged**: the directory is unusable; `WriteFile` reported a size or
digest mismatch on reading back its own temp file (exit 12; `Decode` had already matched them, so
the cause is the local disk); `artifact.ErrPublished` (file published and verified, but a later
directory fsync or temp-file removal failed, exit 11); git could not run; the `POST /v1/ack` call
failed; or the bus returned messages without advancing the cursor (exit 6). `receive` stops there
and the printed cursor is the position BEFORE that message, so a re-run with that cursor repeats it.
A later `delivered` for a message the bus already recorded as `refused` is answered `409` (exit 7),
never re-written to `delivered`; every re-run from an earlier cursor stops at that message, so
resume from a cursor printed after it.

`--json` success shape: `{"dir","cursor","complete","skipped","rejected","exit_code","error"
(when receive stopped early),"artifacts":[{"correlation_key","message_id","from","name",
"media_type","size","sha256","outcome" ("delivered"|"refused"|"not_acknowledged"),"class","path",
"already_present","ack_accepted","ack_duplicate","ack_state","exit_code","error","git"}]}`. `git`,
present only when `--verify-git` ran a check, is `{"kind","repo","ok","base_commit",
"base_present","checked_against","prerequisites","missing_prerequisites","refs",
"untrusted_output"}` — `untrusted_output` and any ref name in `refs` are **UNTRUSTED TEXT** taken
from the artifact or from git's own output on it, never sanitized server-side (there is no server
in this check; it runs locally). **(2026-10-02, `TUI-28`)** `untrusted_output` IS now neutralised by
the CLI itself before it reaches `--json`: `verifyGit` passes it through `client.TerminalSafe(…,
true)` — the same text the human form of `receive` prints — so a control character other than
newline, a tab, a bidi/invisible codepoint, and a stray variation selector all become a space;
`client/artifact/gitadapter` had already mapped control bytes other than LF/TAB and every
non-ASCII byte to `'?'` before this, so this does not rely on that staying so. It is still
sender-influenced diagnostic text — do not act on its content, only display or log it.
**(2026-10-09, `TUI-30`)** `artifacts[].error` and the top-level `error` go through
`receiveErrorText` before they reach `--json`: `strings.TrimSpace(client.TerminalSafe(s, false))`.
Both fields can carry git's stderr on a failed check (`gitadapter`'s `read-tree`, `rev-parse` and
`config` failures), a message from the bus, or a filesystem path, and git's stderr is often several
lines; the result is always one line, with no control character, tab, newline, bidi/invisible
codepoint or stray variation selector — the same text the human form of `receive` prints. This is
the `keepNewlines=false` form, unlike `untrusted_output` above (`true`): an error is one line, a
`git` check's diagnostic output is not. `"ok": true`
means the command produced this object, not that every artifact was delivered — branch on
`exit_code` and each artifact's `outcome`.

`receive`'s exit code is the code of the artifact that stopped it; failing that, the code of the
first artifact not delivered; failing that, `0`. `8` (`ExitEmpty`) when no artifact was pending.

### `liveness`: snapshot and watch (`LIVE-6`, 2026-10-02)

```bash
agent-busctl liveness [--json]
agent-busctl liveness --watch [--json] [--poll-timeout <dur>] [--for <dur>]
```

Reads `GET /v1/liveness` (snapshot) or long-polls `GET /v1/liveness/wait` (`--watch`) — see
`CONTRACTS-HTTP.md`'s "Liveness routes" and "Liveness visibility and privacy rule" sections for the
wire shapes and the authorization rule, and `AGENT_PROTOCOL.md`'s "Checking liveness" section for
the worked examples. Help text is the authoritative source
(`cmd/agent-busctl/liveness.go`'s `livenessCommand`).

**Flags:**

| Flag | Meaning |
| --- | --- |
| `--watch` | stream changes instead of printing one snapshot; refused together with `--poll-timeout`/`--for` unless also given |
| `--poll-timeout <dur>` | how long each poll parks (`--watch` only); default `client.DefaultPollTimeout` (30s), ceiling `client.MaxPollTimeout` (5m); outside that range is a local usage error (exit `2`), never clamped |
| `--for <dur>` | stop a watch after this much wall-clock time, exit `0`; negative is a local usage error |

`--poll-timeout`/`--for` without `--watch` is refused locally (exit `2`) before any request is
made. `liveness` takes no positional arguments.

**Snapshot output.** Human: a table of `AGENT ID`, `STATE`, `LAST SEEN`. `--json`: one object,
`client.LivenessSnapshot` plus the CLI's `"ok":true` envelope (`output.Emit`, keys sorted) —
`{"agents":[{"agent_id","state","age_s"}],"cursor":"...","ok":true,"threshold_s":N}`; `age_s` is
absent for `unknown`.

**Watch output.** NDJSON (one `client.LivenessUpdate` object per update, no envelope, flushed as it
arrives) under `--json` or whenever stdout is not a terminal; one human line per change on a
terminal. Field order on the wire follows `LivenessUpdate`'s struct declaration —
`cursor, reset, timed_out, threshold_s, agents, removed` — since `output.Stream` does not sort keys
the way `output.Emit` does. A timed-out poll is never emitted. The first record is always
`"reset":true`; a later one means the bus restarted or the held cursor is no longer recognised —
replace what you hold, do not merge.

**Exit codes** (from the command's own help text, `cmd/agent-busctl/liveness.go`): `0` ok, or a
watch stopped (Ctrl-C, SIGTERM, `--for`); `1` internal error; `2` bad usage; `3` no usable identity;
`4` credential rejected, including after you left; `5` the bus could not be reached; `6` the bus
reported an error of its own; `7` the bus refused the request, including a second liveness watch on
this identity (`409`/`hub.ErrLivenessPollActive`, `KindRejected`); `9` the bus has no liveness
route — it is older than this client (`KindVersionSkew`). `8` is not used by this command (no
"nothing to report" case: an empty roster is a valid, not empty, snapshot).

**Client package** (`github.com/dodgymike/agent-bus/client`, invariant 7 — the client cannot live
under `internal/`):

| Method | Signature | Notes |
| --- | --- | --- |
| `Liveness` | `func (c *Client) Liveness(ctx context.Context) (LivenessSnapshot, error)` | One read of `GET /v1/liveness`; retryable. Every field validated before return (strict agent ids, a known state, `age_s` present iff `alive`/`stale`, no duplicate id) — one malformed entry fails the whole call. |
| `LivenessWait` | `func (c *Client) LivenessWait(ctx context.Context, cursor string, wait time.Duration) (LivenessUpdate, error)` | One poll of `GET /v1/liveness/wait`. `cursor == ""` asks for a full snapshot (`Reset` true). A `409` is annotated to `KindRejected` with wording naming the one-poll-per-identity rule, and is not retried. |
| `WatchLiveness` | `func (c *Client) WatchLiveness(ctx context.Context, opts LivenessWatchOptions, handle func(LivenessUpdate) error) (LivenessWatchStats, error)` | Loops `LivenessWait`, handing every update that carries something (a reset, a changed entry, or a removed agent) to `handle`; timed-out polls are not handed over. `LivenessWatchOptions{Cursor, PollTimeout, For, OnRetry}`. Transient failures back off and retry indefinitely (reported through `OnRetry`); a refusal, `KindVersionSkew`, or `IsFatalUnavailable` stops the watch and returns the error; ctx cancellation or `For` elapsing stops cleanly (nil error). **Note:** an earlier design sketch (`docs/live/LIVE-1-DECISION.md` §D11) proposed `handle func(LivenessEntry)`; the shipped signature takes a whole `LivenessUpdate` instead, because `Reset` and `Removed` have no representation on a bare `LivenessEntry`. |

### `status`: bus health, id, version and enrolment policy, before you enrol (`ADMIN-2`, 2026-10-09)

```bash
agent-busctl status [--json]
```

Reads `GET /healthz`, `GET /v1/info` and `GET /v1/discovery` — all three on the server's
unauthenticated allow-list (`internal/httpapi/authmw.go`, invariant 3), so `status` works before
`enrol`: `--bus`/`--bus-fingerprint`, or a stored identity. **Unauthenticated route does not mean
unpinned connection** — these three calls go over the same pinned mutual-TLS transport as every
other `agent-busctl` command (invariant 11); there is no trust-on-first-use, and a bus presenting a
certificate outside the accept-set is refused before any request is sent. See
`AGENT_PROTOCOL.md`'s "Checking a bus before you enrol" section for the worked example. Help text
is the authoritative source (`cmd/agent-busctl/status.go`'s `statusCommand`).

**Which bus (`PLUGIN-90`, 2026-12-04).** `status` resolves its bus like every other subcommand
(`env.client()` -> `resolveBusURL`): `--bus` / `AGENT_BUS_URL` if given, else the bus URL recorded on the
selected identity (`--as`, `AGENT_BUS_AGENT_ID`, or the store's current one; store chosen by `--identity`,
`--project-scope` or `AGENT_BUS_IDENTITY`), pinned to that identity's recorded fingerprints. No identity
and no `--bus` is exit `3`, kind `config`. There is no built-in default URL. See "Failure" in the
`--json` section for the remedy text when the identity's bus is unreachable.

**Output.** Human: one line each for `bus`, `health`, `version`, `uptime`, `enrolment`. `--json`:
`{"health":{"status":"ok"},"info":{"bus_id":"…","version":"…","uptime_seconds":123.4,
"discovery":"/v1/discovery"},"enrolment":{"invite_required":true,"invite_accepted":true},"ok":true}`.
**There is no `bus_url` field** — the shape reports what the bus said about itself, not the value
the caller passed in.

**Client package** (`github.com/dodgymike/agent-bus/client`, invariant 7):

| Method | Signature | Notes |
| --- | --- | --- |
| `Health` | `func (c *Client) Health(ctx context.Context) (HealthStatus, error)` | `GET /healthz`. Sends no session token; retryable. `Status` validated against the id alphabet before return. |
| `Info` | `func (c *Client) Info(ctx context.Context) (BusInfo, error)` | `GET /v1/info`. `BusID` and `Version` validated the same way; `UptimeSeconds` and the `Discovery` path are passed through unchecked. |
| `Discovery` | `func (c *Client) Discovery(ctx context.Context) (DiscoveryDocument, error)` | `GET /v1/discovery`. Only `BusID` is validated. Every other field (service name, description, steps, endpoint purposes, enrolment/session/client notes, limitations) is prose the bus wrote and is returned RAW — an embedder printing any of it to a terminal must pass it through `client.TerminalSafe` itself. |

`agent-busctl status` prints only `Health.Status`, `Info.BusID`/`Version`/`UptimeSeconds`, and
`Discovery.Enrolment.InviteRequired`/`InviteAccepted` — never the rest of the discovery document —
and runs the first three of those through `client.TerminalSafe` a second time in the human
renderer, on top of the validation `Health`/`Info` already did.

**The guard.** `TestNoBusRequestBypassesPinnedTLSConfig` (`client/info_guard_test.go`) statically
walks every non-test file under `client/` and `cmd/agent-busctl/` and fails if anything builds an
`http.Client`/`http.Transport` outside `newHTTPClient` (`client/transport.go`), calls
`http.DefaultClient`/`Get`/`Post`/`PostForm`/`Head`, dials raw TLS or TCP outside that function, dot-
or blank-imports `net/http`/`crypto/tls`/`net`, defines a second `newHTTPClient`, or sets
`Config.HTTPClient` from inside the package or the CLI. It also fails if anything declares a type
alias or defined type from `http.Client`, `http.Transport`, `tls.Dialer`, `net.Dialer` or
`client.Config`; holds an `http.Client`/`http.Transport` by value anywhere — a struct field,
parameter, named result, or nested in an array, slice, map or inline struct, built via `make`,
`new`, a composite literal, or `var`; imports `net/http/httptest` or `net/http/httputil` in
non-test code; or writes an unkeyed (positional) `client.Config` literal. It is the negative half
of invariant 11's pinning guards, added because `Health`/`Info`/`Discovery` are exactly the calls a
later change might be tempted to make with a bare `http.Get` since they need no session.

**Embedder note.** `cmd/agent-bus-tui` was the intended direct embedder of `Health`/`Info`/
`Discovery`, rather than `agent-busctl status`. `TUI-20` (2026-10-10) now does so: the monitor
view's health row calls `Health` and `Info` directly (see the `TUI-4` entry above). `Discovery`
remains unembedded.

**Exit codes** (from the command's own help text, `cmd/agent-busctl/status.go`): `0` ok; `1`
internal error; `2` bad usage; `3` no bus to ask — pass `--bus` and `--bus-fingerprint`; `5` the bus
could not be reached, including a pinned-certificate mismatch; `6` the bus reported an error of its
own; `7` the bus refused the request; `9` the bus has no route for one of the three calls — it is
older than this client. `8` is not used: `status` always has something to report. `4` is not
expected from an agent-bus server (no credential is sent and the routes are unauthenticated), but a
`401` from a server that is not agent-bus still maps to `4`.

### Exit codes — CONTRACT

An agent branches on these, so a value never changes meaning and a retired value is never reused.
They are produced by `client.ExitCode(err)` in the importable package, so an embedder gets the same
codes without copying a switch.

| Code | Kind | Meaning |
| --- | --- | --- |
| `0` | — | Success |
| `1` | `internal` | Unclassified/internal failure |
| `2` | `usage` | Malformed invocation: bad flag, missing `--name`, unknown subcommand, the removed `--invite` flag |
| `3` | `config` | Local identity/config not ready: nothing enrolled, no selection, unreadable or damaged store, or (`INVITE-CLIENT`, 2026-08-14) an `enrol --invite-file` that cannot be used — missing, wrong permissions, not a regular file, malformed JSON, or larger than `client.MaxInviteFileBytes` (64 KiB) |
| `4` | `auth` | The bus rejected the credential (401/403), or the signature did not verify, or (`INVITE-CLIENT`, 2026-08-14) refused an invite presented to `enrol --invite-file` (403, `"kind":"auth"` — single-use/expiring/revocable, and the bus deliberately does not say which; retrying does not help) |
| `5` | `network` | The bus could not be reached: refused, DNS, timeout, or a certificate that does not verify |
| `6` | `server` | The bus reported a failure of its own (5xx), or a capacity refusal that survived retries |
| `7` | `rejected` | The bus understood the request and refused it (400/404/409/413/415/422) |
| `8` | `empty` | Succeeded with **nothing to report** (e.g. `whoami --all` on an empty store, or a bounded `watch` that delivered nothing — **unless it never completed a poll and saw an attempt fail: then it exits with the last failure's code instead, `5` or `6`** (`PLUGIN-3`, 2026-11-02); a certificate-pin mismatch ends any `watch` at once with `5` (`PLUGIN-34`, 2026-11-15)) |
| `9` | `version_skew` | A `404` the bus answers through its own catch-all on a fixed route this client depends on: the bus does not know the route at all, so it is **older than this client** (`client.ExitVersionSkew`, `client.KindVersionSkew`). Deliberately NOT `7` — that is the bus understanding the request and refusing it, which is the opposite claim. A `404` carrying a route's own reason (`isApplicationNotFound`, `client/transport.go`) on one of `perResourceNotFoundRoutes` — `/v1/send`, `/v1/conversations/show`, `/v1/conversations/{mint,send}`, `/v1/conversations/members{/mint,}` — is `7` instead (fixed by `CONV-DOCS-FU-CLIENT-404-SKEW`, 2026-10-02) |
| `10` | — | **`artifact` only** (`client.ExitArtifactExists`, `ART-15`, 2026-10-01): a different file, or a symlink, already exists at the target name (`artifact.ErrExists`); nothing was written |
| `11` | — | **`artifact` only** (`client.ExitArtifactPublished`): the verified file WAS published, but a step after publishing failed (`artifact.ErrPublished`); it was NOT acknowledged |
| `12` | — | **`artifact` only** (`client.ExitArtifactIntegrity`): the envelope does not decode, or its content does not match its declared size or SHA-256 (`artifact.ErrDigestMismatch`/`ErrSizeMismatch`/`ErrTrailingBytes`, or any other `Decode` failure except `ErrInvalidName`) |
| `13` | — | **`artifact` only** (`client.ExitArtifactUnsafeName`): the filename is outside the allow-list — `[A-Za-z0-9._-]`, 1-128 bytes, no leading `.` (`artifact.ErrInvalidName`) |
| `14` | — | **`artifact` only** (`client.ExitArtifactGitVerify`): a requested git check ran and did not pass, or the content is not the git patch/bundle its media type names |
| `15` | — | **`key-bundle` only** (`client.ExitKeyBundleInvalid`, `CRYPTO-4`, 2026-11-16): the bundle did not verify under the bus signing key stored from the invite (`client.ErrKeyBundleInvalid`) — do not trust the key |
| `16` | — | **`key-bundle` only** (`client.ExitKeyBundlePinMismatch`): the bundle verified, but the attested key differs from the key pinned locally for that agent (`client.ErrKeyBundlePinMismatch`) — possible substitution; never re-pin without an out-of-band check |
| `17` | — | **`trust add` only** (`client.ExitTrustFingerprintMismatch`, `PLUGIN-62`, 2026-11-16, reserved in `agentbusctl-exit-code`): the bus-attested key verified, but its fingerprint is not the `--fingerprint` the user passed (`client.ErrTrustFingerprintMismatch`); nothing was pinned. `trust add` also returns `15` and `16` with the `key-bundle` meanings, produced by `client.TrustExitCode(err)` |

`2` is usage rather than `1` to match Go's `flag` package and `cmd/agent-bus`.

**`15`-`16` (`key-bundle`, `CRYPTO-4`) are reserved the same way (`agentbusctl-exit-code`), live in `client/keybundle.go`, and are produced by `KeyBundleExitCode(err)` and the CLI's `keyBundleExit` carrier, not by `client.ExitCode(err)`.**

**`10`-`14` are mirrored from `client.Exit*` (`client/errors.go`) and are reserved in the Spec
Server's `agentbusctl-exit-code` namespace — never picked by eyeballing the list.** Unlike `0`-`9`,
no `Kind` maps to them, so `client.ExitCode(err)` itself never returns one; only
`agent-busctl artifact send`/`artifact receive`, through the CLI's own `artifactExit` carrier
(`cmd/agent-busctl/artifact.go`), produce them. They are kept apart from each other because a
caller decides something different on each — `ErrExists` wrote nothing, `ErrPublished` DID publish
the file, so "retry" means something different for the two. See "Artifacts" above.

**`9` was reachable and documented NOWHERE until `INVITE-CLIENT-FU-EXIT9` (2026-08-14).** It is
produced by the single `KindVersionSkew` assignment in `client/transport.go`, and the subcommands
that can return it are `enrol` (`POST /v1/enroll`), `agents` (`GET /v1/agents`), `liveness`
(`GET /v1/liveness`, `GET /v1/liveness/wait` — **added `LIVE-6`, 2026-10-02**), `watch`
(`POST /v1/wait`, `GET /v1/messages`), `send` (`POST /v1/mint` — the id reservation it signs),
`broadcast` (`POST /v1/broadcast`), `leave` (`POST /v1/leave`, a fixed non-session call, so a bus too
old to serve it 404s and that 404 is version skew like every other fixed route — **added `AUTH-4`,
2026-08-22**) and `conversation` (`conversation create`'s `POST /v1/conversations`, a fixed route
with no per-resource carve-out — **added `CONV`, 2026-09-08**) and `status` (`GET /healthz`,
`GET /v1/info`, `GET /v1/discovery` — fixed unauthenticated routes — **added `ADMIN-2`,
2026-10-09**); each of their `--help` EXIT CODES
tables now carries the row, and `TestEveryVersionSkewCommandDocumentsExitNine`
(`cmd/agent-busctl/cli_test.go`, `versionSkewCommands`) fails if one drops it. `conversation send`
and `conversation members set` can also return `9`, but only when the bus answers through its
catch-all (a route it does not serve); their own-route `404`s — "conversation not found", "unknown
recipient" — are `7` (fixed by `CONV-DOCS-FU-CLIENT-404-SKEW`, 2026-10-02). **Deliberately absent:
`send`'s own `/v1/send` 404**,
which is a per-resource "unknown recipient" carved out to `KindRejected`/`7`; `whoami`, whose only
remote calls are the session routes, where `annotateSessionError` overrides a 404 to `KindAuth`/`4`;
and the conversation send/membership routes' own `404`s, carved out to `KindRejected`/`7` the same
way `send`'s is.

No code changes meaning; some commands give one a more specific sense:

- `8` — `agents` on an empty roster, and a **bounded** `watch` (`--count`/`--for`) that delivered
  nothing before it finished, unless it never completed a poll and saw a failure (see the `5` / `6`
  bullet below). An unbounded `watch` stopped by a signal is always `0`, however many
  messages it saw.
- `5` / `6` — **a bounded `watch` that never completed a poll (changed 2026-11-02, `PLUGIN-3`).**
  If no poll completed (a timed-out poll counts as completed) and at least one attempt failed, the
  watch exits with the LAST failure's code — `5` for an unreachable bus, `6` for a transient
  bus-side error — not `8`. One completed poll keeps exit `8` even if the bus is lost afterwards;
  an attempt still in flight when `--for` elapses (a parked poll, or a hanging connect) is not a
  failure and also keeps `8`. Implemented in `cmd/agent-busctl/watch.go` (`neverPolledError`, fed
  by `WatchOptions.OnRetry`); `client.Watch`'s contract is unchanged — it still returns a nil error
  on a deadline stop. Proof: `TestBoundedWatchUnreachableExits5`.
- `5` — **a certificate failure ends every `watch`, bounded or unbounded, at once (changed
  2026-11-15, `PLUGIN-34`).** A pinned-fingerprint mismatch, no certificate presented, an expired or
  unusable pinned certificate, or an x509 verification error is `KindNetwork` (`client/pin.go`
  `pinError`, `client/transport.go` `networkError`) but is NOT retried: `client/watch.go`
  `watchShouldRetry` returns false for `isPinError || isCertificateError`, the same predicate the
  transport's `isRetryable` uses. Before this, an unbounded `watch` retried a pin mismatch for ever
  and exited `0` when stopped. The same rule covers `client.WatchLiveness` (`liveness --watch`),
  which shares `watchShouldRetry`. The code stays `5` rather than a new one: a pin failure is `5` on
  every other command, and a new Kind/exit code would be a compatibility change across all of them.
  An unbounded `watch` exits `5` only for a certificate failure; a bounded one can also exit `5` for
  an unreachable bus (bullet above), and the message text tells them apart (`REFUSING to talk to …`).
  Proof: `TestWatchPinMismatchIsFatal` (`cmd/agent-busctl/watch_pinmismatch_plugin34_test.go`).
- `7` — a 409 idempotency-key conflict on `send`/`broadcast` (same key, different payload — the bus
  **rejects and logs it and does NOT disconnect**; invariant 10, narrowed 2026-08-08), and an unknown
  recipient on `send`.
- `6` — a fatal 503 (the bus's write path cannot durably accept messages, signalled by **no**
  `Retry-After` header) is `KindServer`, so it is exit **6**, not `5`. `5` stays reserved for the bus
  being unreachable at all — refused, DNS, timeout, TLS. See "The 503 split" below. **Also `6`
  (2026-08-07): `agent-busctl broadcast`, because the bus's deliberate `501` falls into the generic
  `>= 500` branch.** Not retried, but not distinguishable from a real server fault by exit code alone
  — read the message text, which carries the bus's own explanation.
- `6` — **and, since `CLI-3-FU-HASHVERIFY` (2026-08-08), `watch` on a BODY-INTEGRITY failure: a
  message whose body disagrees with the `size` or `content_sha256` the bus sent beside it.** The
  whole batch fails, nothing reaches the caller, and the watch **STOPS — it does not retry.** Read
  the distinction precisely, because the two halves are separately load-bearing: the **cursor is left
  exactly where it was**, so nothing is skipped and a later run re-reads that position; but this run
  does not re-read it, because the bus is deterministic about what lives at a position and no number
  of attempts turns a body that disagrees with its digest into one that agrees.

  **This exit code REPLACES a previous exit `8`, and that is the point of the task.** Before the fix
  the error was an ordinary `KindServer`, which both the transport retry loop and `watchShouldRetry`
  treat as transient, so `watch` re-read the same cursor, got the same damaged message, looped until
  `--for` expired and exited **8** — "a bounded watch delivered nothing" — while messages were in
  fact arriving damaged. A caller branching on `8` was being told the opposite of the truth.

  What the check proves and does not: it proves the bytes and the metadata beside them AGREE, which
  catches corruption in transit, a proxy that mangled a body, and a bus internally inconsistent with
  itself. It is **not authenticity** — the BUS computes that hash, so a bus that wants to lie hashes
  the body it invented. Sender authenticity is the signature and nothing else. An **absent** field is
  not verified: `size` `0` or an omitted `content_sha256` is an older bus, and refusing to read from
  it would turn version skew into an outage for a check that is not an authenticity control anyway.

- `7`/`8` — **`ack-status` (`ACK-9`, added 2026-08-16) reuses both codes, and mints no new one**
  (`ACK-CONTRACT.md` §13.4). `--wait` that settles on `refused` or `undeliverable` is `7`
  (`ExitRejected`); `--wait` that ends with the state still `unknown` is `8` (`ExitEmpty`). Without
  `--wait`, EVERY state — `unknown` included — is a successful snapshot and exits `0`; a `--wait` that
  ends still `accepted`/`in_flight` is also `0` (nothing failed, the answer is "not yet"). The same
  reported state therefore exits differently depending on whether `--wait` was given: without it the
  caller asked for a snapshot and got one, with it the caller asked to be told the outcome, so the
  outcome becomes the exit status. The row data (and its `class`) is always printed **before** the
  exit code is decided, including under `--json`, so a script branching on `7` still has the one
  field — `class` — it needs.

- `7`/`8` — **`ack` (`ACK-15`, added 2026-08-21) reuses both codes too, and mints no new one**
  (`ACK-CONTRACT.md` §13.4). `7` (`ExitRejected`) is a `409`: the `(message, recipient)` pair is
  already terminal with a DIFFERENT outcome, the first terminal stands and NOTHING was written —
  the client replaces the transport's generic 409 remedy, which talks about idempotency keys this
  frame does not carry. `8` (`ExitEmpty`) is the uniform `accepted:false, state:"unknown"` answer,
  byte-identical for **five** facts (§13.3): a message that never existed, one swept past retention,
  one this agent was not addressed in, a malformed id, and — **NEW 2026-09-22
  (`ACK-5-FU-TRANSIT-503-IS-PERMANENT`)** — a **RELAYED** message whose backward hop was **FINALLY
  REFUSED upstream with a 409** (no obligation binds that recipient there, the row was swept, or a
  conflicting terminal already stands at the origin). It is NOT an error and NOT a permission
  failure, and in every one of the five it means **FINAL: stop retrying** — the bus sends no
  `Retry-After` and the answer cannot change. A duplicate of the SAME outcome is exit `0` (invariant
  10's legitimate retry). The result object is printed BEFORE the exit code is decided, including
  under `--json`.

  **The fifth fact used to be exit `6`, and that was the bug.** A permanent 409 from the hop above
  came back as a retriable `503` + `Retry-After: 1`, so the documented advice was to retry "a handful
  of times, then give up" — a documentation patch over a protocol gap. **That advice is withdrawn.**
  Exit `6` on `ack` now means only a genuinely TRANSIENT backward-hop failure (upstream down, busy,
  not peered, this bus at its in-flight limit, or an upstream that decided nothing about the frame —
  404/403/400, each fixed by an operator), and retrying it is correct. The fifth fact was folded into
  exit `8` rather than given a code of its own so it stays indistinguishable from the other four:
  telling them apart would tell a recipient whether the ORIGIN holds a row for it. **No exit code was
  minted** (`ACK-CONTRACT.md` §13.4 still holds).

- `7` — **`conversation create` (`CONV-CREATE-CLI`, added 2026-08-30) mints NO new code.** A `409`
  (the idempotency key was already used for a DIFFERENT recipient list or name) is `ExitRejected`;
  the bus does not disconnect (invariant 10), so the failure is ordinary and retryable under a fresh
  key. A retry under the SAME key with the SAME payload is a replayed success and exits `0` — the
  output says `replayed` and prints the ORIGINAL conversation, nothing is minted twice. There is no
  `8`: the route always either mints or replays, never returns an empty result.

- `7` — **`conversation members set` (`CONV-MEMBER-CHANGE`) mints NO new code either.** A `409` (the
  idempotency key was already used for a DIFFERENT recipient list) is `ExitRejected`; it does not
  disconnect (invariant 10), so it is ordinary and retryable under a fresh key. **The `404` (not the
  creator, or no such conversation — the two are byte-identical) is `7`, fixed by
  `CONV-DOCS-FU-CLIENT-404-SKEW` (2026-10-02):** `client/transport.go`'s `isApplicationNotFound` now
  recognises the four conversation send/membership routes (`/v1/conversations/{mint,send}`,
  `/v1/conversations/members{/mint,}`) the same way it already recognised `/v1/send` and
  `/v1/conversations/show` — a `404` carrying the bus's own JSON reason is `KindRejected`/`7`; only
  the catch-all `{"error":"not found"}` (a bus too old to serve the route) stays
  `KindVersionSkew`/`9`. The same applies to `conversation send`'s `404` (not a member, or an unknown
  or evicted id). **A departed member no longer produces a `404` at all**
  (`CONV-DOCS-FU-DEPARTED-MEMBER`, 2026-10-02): `send` and `members set` both skip it instead and
  report it in `skipped`; see the Subcommands table above. A retry under the SAME key with the SAME
  list is a replayed success and exits `0` — the output says `replayed` and prints the CURRENT
  membership, nothing is changed and the change event is not re-delivered. There is no `8`: the route
  always either changes or replays, never returns an empty result.

- `7` — **`conversation send` and `conversation members set` mint NO new exit code for the two
  `CONV-DOCS-FU-DEPARTED-MEMBER` (2026-10-02) refusals either** — both are `ExitRejected`, carried as
  `error.code` under `--json` so a caller can branch on WHICH `409` this is without parsing text:
  `conversation_no_deliverable_members` (`send` only — every other member has departed; nothing
  sent; `members set` is never refused by this case) and `conversation_membership_changed` (either
  route — the deliverable set changed since the mint; nothing applied). `agent-busctl` already
  retries the second one automatically (re-mint, re-sign, re-send/change under the same
  `--idempotency-key`, up to 3 attempts) before surfacing it, so a caller normally sees `7` only when
  that retry budget is exhausted.

### JSON shapes — CONTRACT

**Success** — exactly ONE JSON object on stdout, keys sorted, plus `"ok": true`:

```json
{"agent_id":"bus-abc.planner-1","bus_id":"bus-abc","bus_url":"https://127.0.0.1:8080",
 "enrolled_at":"2026-08-02T22:10:24.217971827Z","name":"planner","ok":true,
 "public_key":"KouoAWExNgv14Dh4sg/h/AnDXw/tn583vbvCCyO01Rs=","replayed":false,
 "store_path":"/home/u/.config/agent-bus/identities.json","stored":true}
```

| Command | Fields |
| --- | --- |
| `enrol` | `agent_id`, `bus_id`, `name`, `bus_url`, `bus_fingerprints` (array, **`omitempty`** — present only when at least one certificate was pinned, i.e. never for a plaintext loopback bus), `public_key`, `enrolled_at`, `replayed`, `idempotency_key`, `stored`, `store_path`, `invite_id` (**`omitempty`**, added `INVITE-CLIENT` 2026-08-14 — present only when `--invite-file` redeemed an invite; the invite's **id**, never its secret) |
| `whoami` | the identity fields above, plus `is_current` (bool), `store_dir` (string, the resolved credential store directory, added `PLUGIN-40` 2026-11-15), `messaging_key_error` (string, `omitempty`, set only when a stored key is damaged; whoami still exits 0), `messaging_public_key` (string, always present, `SIGN-9-FU-XBUS-PIN` 2026-11-16: standard base64 of the PUBLIC messaging key; `""` when there is no key; not `public_key`, which is the auth key; human line `  msg pub  <base64>`), `messaging_key_fingerprint` (string, always present, `PLUGIN-54`: lowercase hex SHA-256 of the raw 32-byte public messaging key in the credential; `""` when there is no key; whoami never mints one), and `session` (`agent_id`, `expires_at`, `refresh_at`, `lifetime_seconds`) with `--verify`. **With no identity (exit `3`) `--json` writes ONE failure object to stdout**: the standard `ok:false`/`error`/`kind`/`remedy`/`exit_code` fields plus `store_dir`; human mode prints the usual two stderr lines plus `  store: <dir>`. |
| `whoami --all` | `identities` (array), `current_agent_id` (string), `store_dir` (string, `PLUGIN-40`), and `pending` (array of `idempotency_key`/`name`/`bus_url`/`invite_id` (**`omitempty`**, added `INVITE-CLIENT-FU-PENDINGINVITE` 2026-08-14 — the invite's **id**, never its secret; absent when the attempt presented no invite AND when the record predates the field)/`created_at`) when any enrolment is unfinished |
| `use` | the identity fields, plus `is_current` (bool) |
| `logout` | `removed` (array of agent ids), `current_agent_id` (string), `server_notified` |
| `leave` | (added 2026-08-22, `AUTH-4`) `agent_id`, `server_notified` (always `true` — the opposite of `logout`'s), `already_left`, `sessions_dropped`, `locally_removed` (array of agent ids), `current_agent_id` |
| `pin` (`list`/`add`/`remove`) | `agent_id`, `bus_url`, `bus_fingerprints` (array, **never null** — an empty accept-set prints `[]`), `max_bus_fingerprints` (int, `client.MaxBusPins`). See "Certificate pinning" above. |
| `key-bundle` | (`CRYPTO-4`, 2026-11-16) `ok`, `agent_id`, `messaging_public_key` (base64), `fingerprint` (lowercase hex SHA-256 of the raw 32-byte key), `key_epoch` (enrolment epoch, Unix ms), `issued_at`, `not_after`, `pinned` (bool: the same key is already pinned locally). Failures 15/16 write the standard `{"ok":false,"error","remedy","exit_code"}` object to stdout with `exit_code` 15 or 16. |
| `trust` | (`PLUGIN-56`, 2026-11-16) `list`: `{"ok":true,"trusted":[{"agent_id","public_key","fingerprint","damaged","pinned","removed_before","previous_fingerprint"}]}` sorted by `agent_id`, removed ids included (`pinned:false`; fields added 2026-11-16). `show`: the same fields for one id. `remove`: `{"ok":true,"agent_id","removed","public_key","fingerprint","damaged"}` (`public_key`/`fingerprint` are `""` when nothing was pinned or the pin was damaged). Failures use the standard `{"ok":false,...,"kind","exit_code"}` object. |
| `pin bootstrap` | Same fields as `pin`, plus `client_cert_fingerprint`, `bound_at`, `already_bound`, `idempotency_key`. |
| `agents` | `agents` (array of `agent_id`/`bus_id`/`name`/`enrolled_at`), `count`, `ok` |
| `send`, `broadcast` | `message_id`, `seq`, `from`, `broadcast`, `to`, `sent_at`, `content_sha256`, `replayed`, `idempotency_key`, `ok` |

**BREAKING JSON CHANGE (`MTLS-ROTATE`, 2026-08-07): `Identity` no longer carries `bus_fingerprint`
(a single string).** It now carries `bus_fingerprints` — an array of strings, `omitempty` — and that
is the shape everywhere an `Identity` is emitted: `enrol`, `whoami`, `whoami --all`, `use`, and the new
`pin`. A consumer reading `.bus_fingerprint` must move to `.bus_fingerprints[]` (e.g. `.bus_fingerprints[0]`
for "the one I enrolled with", or iterate the array to check every accepted certificate). This surface
shipped the same day as `bus_fingerprint` itself (`MTLS-PIN`, commit `61e6067`), and **no bus served
TLS yet at that point in the day** (`MTLS-LISTENER` landed later the same day), so there was no
deployed consumer of the old field — which is the justification for changing the shape outright rather
than keeping both.

**`is_current` is a bool; `current_agent_id` is a string.** They are deliberately different keys: one
name that is a bool in one subcommand and a string in another makes `jq .current` unpredictable.

**Failure** — one JSON object on **stdout** in `--json` mode (so a consumer parses one stream), or
two human lines on **stderr** otherwise:

```json
{"ok":false,"error":"enrol: cannot reach the bus at http://127.0.0.1:8080","kind":"network",
 "remedy":"check --bus / AGENT_BUS_URL and that the bus is running","exit_code":5}
```

**Identity-sourced bus URL (`PLUGIN-90`, 2026-12-04).** The example above is the remedy when the caller
passed `--bus` / `AGENT_BUS_URL`. When the bus URL came from the selected identity (neither was given)
and the failure is an unreachable bus or a timeout, `client.Client.do` (`annotateIdentityBusRemedy`,
`client/transport.go`) changes the remedy: the unreachable remedy is replaced, the timeout remedy keeps
its text with `; ` and the clause appended. The clause:

```json
{"ok":false,"error":"health: cannot reach the bus at https://127.0.0.1:18080/healthz","kind":"network",
 "remedy":"the bus URL https://127.0.0.1:18080 came from identity bus-x.agent-y in the selected credential store, not from --bus / AGENT_BUS_URL; that bus may be gone or may have moved. Check it is running, or select another identity (`agent-busctl use <agent-id>`, --as <agent-id>, or the plugin's project store via --project-scope <dir>), or re-enrol with a fresh invite","exit_code":5}
```

This is a remedy-text change only: `kind` and `exit_code` are unchanged. The clause names no filesystem
path. Pin-mismatch, certificate and cancellation remedies are not rewritten. `*Error.Error()` does not
include the remedy, so `inbox --hook-context` output is unaffected. The example is what `status` prints
(its first call is `health`); `<agent-id>` and `<dir>` are literal placeholders in the remedy. Proof: `TestNetworkRemedyNamesTheIdentityThatSuppliedTheBusURL`
(`client/identitybusremedy_test.go`) and `TestStatusUsesTheSelectedIdentitysBus`.

`status` is added when the failure carried an HTTP status. `idempotency_key` (`omitempty`) is added
when the failed operation was a mutating one that had already minted a key — `send`/`broadcast` — and
is **omitted** when the failure never had one (a local usage error caught before a key existed, e.g.
a missing recipient). It matters because a network error or a 5xx on a send is genuinely ambiguous —
the message may or may not have been applied — and the key is the only handle that makes a later
retry the SAME logical send rather than a second message (invariant 10). In human mode the same key
is named on stderr alongside the `--idempotency-key` flag that resumes it. `code` (`omitempty`, added
`CONV-DOCS-FU-DEPARTED-MEMBER`, 2026-10-02) is added when the bus sent its own stable machine-readable
reason — today only `conversation_no_deliverable_members` and `conversation_membership_changed`, both
from `conversation send`/`conversation members set`; absent everywhere else.

**NDJSON — the streaming convention, now landed with `watch`.** A streaming subcommand writes **one
compact JSON object per line, flushed as it arrives**, with **no envelope, no `ok` field and no array
brackets**, so a consumer can act on each record incrementally instead of buffering to completion.
Diagnostics never go to stdout.

### `watch`: output modes and the NDJSON record shape

`watch` picks its output form for you, from stdout alone — there is no flag that forces the human
feed:

| Condition | Output |
| --- | --- |
| `--json` | NDJSON |
| no `--json`, stdout is **not** a terminal (a pipe or redirect) | NDJSON — a pipe is a machine |
| no `--json`, stdout **is** a terminal | a readable live feed, one line (or indented block) per message |

One NDJSON record per message, field by field:

| Field | Meaning |
| --- | --- |
| `message_id` | the server-minted id, the key to deduplicate on. **This bus's** id for the copy it handed you — for a relayed message it is NOT the id `ack` takes; see `correlation_key` |
| `correlation_key` | (added 2026-08-22) the **ORIGIN** bus's server-minted id — `ACK-CONTRACT.md` §3's correlation key, and the only id `agent-busctl ack` accepts. **Equal to `message_id` when this bus is the origin, DIFFERENT when the message was relayed in**, which is why acknowledging with `message_id` passes every same-bus test and then exits `8` `unknown` the first time a message crosses a relay. Computed by the BUS (`store.Message.OriginID()`), carried verbatim, never re-derived client-side; bus-namespaced (invariant 2) and not reconstructible from `bus_path[0]`. **Deduplicate on `message_id`; acknowledge with this.** Always present — see below |
| `seq` | the server-minted sequence — a unique, never-reused IDENTITY. Monotone in **allocation** order, NOT in delivery order: it is minted when a client *reserves*, so a message with a lower `seq` can arrive after one with a higher `seq`. Do not order, deduplicate or discard on it; key on `message_id`. |
| `from` | the fully-qualified sender id |
| `broadcast` | whether this went to every agent except the sender |
| `to` | the recipient list — one entry for a direct message, empty for a broadcast |
| `bus_path` | bus ids traversed, oldest first |
| `sent_at` | the **bus's** timestamp, verbatim. **NOT covered by the signature** |
| `size` | body length in bytes, as the bus recorded it |
| `content_sha256` | hex SHA-256 of the decoded body |
| `conversation_id` | (added 2026-10-02, `TUI-19`) `client.Message.ConversationID`, `"<bus-id>.<uuid-v4>"` — the conversation this message was sent to, the id `conversation send` takes and `conversation list` prints. **OMITTED** (never an empty string) on a directed send or broadcast, which belongs to no conversation. UNSIGNED and asserted by the bus (the origin bus, on a relayed message) — group on it, never authorise on it (invariant 1) |
| `timestamp_ms` | (added 2026-08-07) `int64` Unix milliseconds UTC — the **SENDER's** clock, and the one that **IS** covered by the signature |
| `signature` | (added 2026-08-07) the sender's detached Ed25519 signature, standard base64 of 64 bytes |
| `body` | the decoded body |
| `text` | the body as a string, present only under the conditions below |

**`sent_at` and `timestamp_ms` are different facts and are both on the stream on purpose.** Verifying
a signature against `sent_at` fails every time. The signed bytes are reconstructed from
`message_id`, `seq`, `from`, `to`, `timestamp_ms` and `body`; `bus_path` is deliberately not covered.

**On a RELAYED message the id pair in those bytes is the ORIGIN's: `correlation_key` and the sequence
half parsed out of it, NOT the `message_id`/`seq` on the same record.** The sender signed on the origin
bus before any hop existed, and every bus mints its own ids (invariant 1), so the local pair appears in
nobody's signature. The two ids are equal on the origin bus, so a verifier built on `message_id`/`seq`
passes every same-bus test and then refuses every relayed message — earlier than a signature mismatch,
because canonicalization requires `from`'s bus half and the message id's bus half to agree and on a
relayed record they do not. `client.Message.signingMessage` branches on exactly this as of 2026-09-26
(`ACK-12-FU-WATCH-CORRELATION-KEY-FU-RELAYVERIFY`), mirroring
`internal/relay/signed.go`'s `RelayedMessage.CanonicalBytes` field for field; a malformed
`correlation_key` is refused rather than defaulted to any sequence. **Nothing on the read path — the
CLI's included — verifies a signature today**, so `watch` and `read` hand you the body either way: if
you verify yourself, take the pair from `correlation_key` when it differs from `message_id`.

`correlation_key` is **always present and never `omitempty`**, so `jq -r .correlation_key` can never
print `null` against a current bus. That is the point of it: were it omitted on a same-bus message
every consumer would write `.correlation_key // .message_id`, re-spelling the bus's own origin/local
branch in shell — and in `jq` the empty string is truthy while `null` is not, so that idiom would
fall through to the **wrong** id silently instead of failing loudly. Against a bus old enough to
predate the field the CLI still emits the key, with the empty string as its value; treat an empty
`correlation_key` as "this stream cannot tell me what to acknowledge with", never as a key to hand
to `ack`.

In the **human** feed (no `--json`, stdout a terminal) it is printed on its own line after the body,
`  ack key: <value>`, and **only when it differs from `message_id`** — that is, only for a relayed
message, the one case where the reader could not otherwise name the id `ack` wants. For a same-bus
message the two strings are equal and the line would be noise on every message. Like every other
bus-supplied string on that render it goes through `client.TerminalSafe` with `keepNewlines=false`
first, so a line break inside an id cannot forge a second line of output.

`conversation_id` (`TUI-19`) is printed in the human feed as its own line after the body,
`  conversation: <value>`, and **only when the message carries one** — a directed send or
broadcast prints no such line. Neutralised through `client.TerminalSafe` like every other
bus-supplied string here. **Compatibility note:** `client.decodeStrict` rejects unknown JSON fields,
so a pre-`TUI-19` `agent-busctl` binary fails to decode any batch containing a conversation
message from an updated bus — see `CONTRACTS-HTTP.md`'s read-path section. Rebuild `agent-busctl`
alongside the server.

`body` is **always present**, standard base64 — the authoritative, lossless form, true for any bytes
at all. `text` is present **only** when the body is valid UTF-8, free of control characters other
than tab (`U+0009`) and newline (`U+000A`), and free of every codepoint `client.IsBidiOrInvisible`
covers — Unicode categories `Cf`, `Zl`, `Zp` and `Other_Default_Ignorable_Code_Point` (2026-10-02,
`TUI-16`; see below) — the same forgery class as an ANSI escape, spelled in Unicode. It is
**omitted, never rewritten**, otherwise: a lossily-rewritten body would be worse than no field at
all, since a consumer would have no way to tell what it read is not what was sent.

`text` is therefore omitted when the body contains any of: invalid UTF-8; any C0 control other than
tab and newline (`U+0000`–`U+0008`, `U+000B`–`U+001F`, so ESC, BEL, backspace and **carriage
return**); DEL (`U+007F`); any C1 control (`U+0080`–`U+009F`); or any `IsBidiOrInvisible` codepoint
(which includes `U+2028`/`U+2029`). **Carriage return is disqualified, including inside CRLF**
(2026-10-02, `TUI-16-FU-CRTEXT`; it was allowed before): a bare CR returns the cursor to the start of
the line, so `jq -r .text` on `"fake\rreal"` prints only `real` and the sender repaints a line it did
not write. The test is per character, so a CRLF body has no `text` either — decode `body` for it.
Tab and newline remain allowed because neither can move the cursor back over printed text. Pinned
by `TestCLIWatchNDJSONTextOmittedForControls` (`cmd/agent-busctl/watch_crtext_test.go`).

So: `jq -r .text` for text traffic, `jq -r .body | base64 -d` for anything (binary or otherwise
disqualified). Running diagnostics — retry notices, cursor-store warnings, the closing summary — go
to stderr and never appear inside the stream. The one exception: under `--json`, the FINAL failure
object (including the exit-8 "nothing arrived" outcome of a bounded watch) is emitted as the last
line of the stream on stdout, in the same shape every other subcommand's failure uses — branch on the
presence of an `"ok"` field, which a failure object always has and a message record never does.

**Verification notice records (`SIGN-9`, 2026-11-16).** `watch` verifies every message against the key pinned for its sender before printing it (`Client.Read`). Messages that do not verify are not message records. Each is one line on stderr in every mode and, in NDJSON, a NOTICE record on stdout (`cmd/agent-busctl/verifynotice.go`): an object with `notice` = `"rejected"`, `"quarantined"` or `"quarantine_pruned"` and NO `body`. A message record never has `notice`. Fields: `message_id`, `seq`, `from` (quarantine_pruned has no `seq`); `rejected` adds `reason` (including `not_addressed_to_reader`, `SIGN-9-FU-READ-RECIPIENT`, 2026-11-16), `detail` (and, for reason `key_changed` only, `pinned_fingerprint`, `attested_fingerprint`); `quarantined` adds `sent_at`, `size`, `fingerprint` (the key the bus attests for the sender; `""` when unavailable), `fingerprint_status` (`bus_asserted_unapproved` | `unavailable`), `fingerprint_error` (omitted unless unavailable; closed set `no_bus_signing_key`, `sender_on_other_bus`, `bundle_invalid`, `bus_refused`, `fetch_failed`, `fetch_budget_exhausted`), `already_held`; `quarantine_pruned` adds `received_at`, `prune_reason`. The cursor advances past rejected and quarantined messages. Notices do not count toward `--count`. Under `--signal` they go to stderr only. A bounded watch that delivered no message still exits `8`; when anything was rejected or quarantined the message reads "no verified message was delivered before the watch finished; N were rejected and M quarantined" with the `trust add` remedy. The human summary adds `(N rejected, M quarantined: not delivered)`. (`PLUGIN-60`, 2026-11-16) A `key_changed` rejection prints a distinct stderr line `KEY CHANGED for <sender>: ...` with both fingerprints and the remedy (confirm out of band, then a human runs `trust remove` and `trust add`); the quarantine stderr line shows the bus-asserted fingerprint labelled `UNAPPROVED`. Exit codes are unchanged and none is reserved. Bundle lookups are bounded: one per sender, at most 8, each at most 3s (or `Config.Timeout`), 5s in total and at most half the caller's remaining deadline. The bounds apply per read for `watch`, and to the whole call for `inbox` (all pages and the commit re-read share one budget and one per-sender cache; `PLUGIN-60-FU-INBOX-BUDGET`, 2026-11-16). `client.WatchStats` gains `Rejected` and `Quarantined`; a batch of only rejected or quarantined messages does not trigger the empty-poll backoff.

### `watch`: the cursor contract

This is the load-bearing part of `watch`, and it applies whether the output is human or NDJSON:

- the read position (the "cursor") is **persisted by default**, per (identity, bus), in the
  credential store directory;
- the cursor **advances only after a whole batch has been handed to the caller** — poll, hand every
  message in the batch to the caller, only then adopt and (if persisting) write the new cursor. A
  process killed mid-batch **re-delivers that whole batch** on the next run; it never advances past
  messages the caller was never given, and it never skips;
- delivery is **at-least-once**: duplicates are the normal steady state (a cyclic relay topology with
  at-least-once forwarding guarantees them, not just a crash), and a handler must be **idempotent on
  `message_id`**;
- a poll that times out with nothing is a `200` and a **normal** outcome, not an error — on a quiet
  bus it is the steady state;
- `--no-cursor` does **not persist** anything (a throwaway tail), but it still **starts from the
  stored position** — the run's own `--help` says so plainly, and this doc does not soften it: the
  next (persisting) run resumes wherever the stored cursor already was, unaffected by the throwaway
  run;
- `--replay` and `--cursor <c>` are **both start positions**; giving both is a usage error (exit `2`)
  rather than one silently winning over the other — the same "refuse an ambiguous instruction rather
  than guess" rule `send`/`broadcast` apply to a body given twice.
- **A watch is single-active per identity (`POLL-CONCURRENT-WAITERS`, 2026-09-01).** The bus allows
  only ONE `/v1/wait` long poll per agent id at a time (`hub.MaxWaitersPerAgent` = 1). If a watch is
  already running for this identity, a second concurrent `watch` gets a `409` from the bus, which the
  client surfaces as a non-retryable refusal (`KindRejected`, **exit `7`**) with a remedy explaining
  single-active delivery — it does **not** loop retrying, and it does **not** disturb the first
  watch. The refusal is not a network or server fault: it means another poller holds the slot. Run
  two identities if you need two independent streams. The slot frees the instant the holding watch
  returns, times out or disconnects.

### `inbox`: output, cursor and seen-set contract (PLUGIN-1, PLUGIN-2, 2026-11-02)

`agent-busctl inbox [--json] [--peek] [--limit N]` is a non-parking read of what is waiting
(`--wake-read`, 2026-11-16, `PLUGIN-75`, has its own contract below). The Go API is `Client.Inbox(ctx, InboxOptions) (InboxResult, error)` in `client/inbox.go`.

**Why it is not `watch` with a short timeout.** `watch` long-polls `GET /v1/wait`, and the bus allows
one parked poll per agent (see the single-active bullet above), so a one-shot reader built on it
fails with exit `7` whenever a `watch` is running on the same identity. `inbox` reads
`GET /v1/messages` (`Client.Read` with no wait), which never parks and does not take that slot. It
makes no `/v1/wait` call. On an empty inbox it returns at once.

**Never acks.** Reading a message is not receipt. An ack is a separate `agent-busctl ack`.

**`--json` shape** (`InboxResult`, with each message rendered as a `watch` record):

| Key | Type | Meaning |
| --- | --- | --- |
| `messages` | array of `watch` records | The delivered messages, in delivery order, duplicates removed. `[]` when none. |
| `count` | integer | `len(messages)`. |
| `rejected` | array of `RejectedMessage` | Messages the client discarded on read: metadata only, no body. `[]` when none. Non-empty means messages arrived and were discarded; it is not an empty inbox. Since `SIGN-9` (2026-11-16) `Client.Read` verifies every message against the key pinned for its sender; a pinned sender's message that fails is here (reasons: `no_signature`, `signature_not_base64`, `signature_length`, `not_canonicalizable`, `signature_does_not_verify`, `malformed_trusted_key`, and (`PLUGIN-60`) `key_changed`: the bus attests a different key than the pin; `no_trusted_key` only when a body could not be quarantined; (`SIGN-9-FU-READ-RECIPIENT`, 2026-11-16) `not_addressed_to_reader`: the message's `To` lacks the reader's exact fully-qualified id, for a pinned sender with a verified signature or for an unpinned sender with an unproven list, which is rejected instead of quarantined; a pinned sender's failing message keeps its original reason). Fields: `message_id`, `seq`, `from`, `reason`, `detail`; for `key_changed` only also `pinned_fingerprint`, `attested_fingerprint`. A `key_changed` body is discarded, the cursor advances, nothing is re-pinned. A run that printed only rejections exits `0`. |
| `quarantined` | array of `QuarantineNotice` | (`SIGN-9`) Messages whose sender has no pinned key: body held in `<identity-dir>/quarantine/`, metadata only here. Fields `message_id`, `seq`, `from`, `sent_at`, `size`, `fingerprint` (bus-asserted, unapproved; `""` when unavailable), `fingerprint_status` (`bus_asserted_unapproved` | `unavailable`), `fingerprint_error` (omitted unless unavailable; `no_bus_signing_key`, `sender_on_other_bus`, `bundle_invalid`, `bus_refused`, `fetch_failed`, `fetch_budget_exhausted`), `already_held`. Always present, `[]` when none. A run that read only quarantined or rejected messages exits `0`, not `8`. |
| `quarantine_pruned` | array of `QuarantinePruned` | (`SIGN-9`) Held messages the quarantine discarded to stay within its bounds (`sender`, `message_id`, `received_at`, `reason`). Always present, `[]` when none. |
| `released` | array | (`PLUGIN-58`, 2026-11-16) Held messages released from the quarantine by this run because their sender now has a pinned key and the signature verified. Each element is the `watch` message record plus `released_from_quarantine: true` and `verified: true`. Always present, `[]` when none. A run that printed only released messages exits `0`. Not produced under `--peek`. |
| `quarantine_unreleasable` | array | (`PLUGIN-58`) Held messages from a now-trusted sender that can never be released: each `{sender, message_id, received_at, reason}` with `reason` `"no_signature_held"` (held without a signature by an older client). Listed on every run until they expire (7 days). Always present, `[]` when none. |
| `release_pending` | integer | (`PLUGIN-58`) Held messages from trusted senders left for the next run because released messages count against `--limit`. `> 0` means another run returns more. |
| `trust` (on each entry) | string | (`PLUGIN-64`, 2026-11-16) A label on every entry of `messages`, `released`, `quarantined` and `rejected`: `"verified"` (`messages`, `released`), `"new_sender"` (`quarantined`), `"key_changed"` (`rejected` with `reason` `key_changed`), `"rejected"` (every other rejection). Constants `client.TrustVerified`, `TrustNewSender`, `TrustKeyChanged`, `TrustRejected`; `client.RejectionTrust` maps a rejection to its label. Set by the client from the list the entry is in, never read from the bus. Only `"verified"` entries carry a body. `quarantine_pruned` and `quarantine_unreleasable` entries have no label. The `watch` NDJSON stream is unchanged and has no `trust` key. |
| `duplicates` | integer | Messages read and not shown because their `message_id` OR their `Message.DedupeKey()` (the origin id, `correlation_key`, for a relayed message) is in the seen-set or appeared earlier in this call (`SIGN-9-FU-ORIGIN-DEDUPE`, 2026-11-16). Also counts a held (quarantined) copy removed without delivery because its origin id was already delivered. |
| `unread` | integer | Messages read but over `--limit`. They stay unread. |
| `more` | boolean | The bus has messages beyond what was read. `unread > 0` or `more` means another run returns something. |
| `cursor` | string | The stored position after this run; `""` is the start of the retained window. Unchanged under `--peek`. |
| `peek` | boolean | `true` under `--peek`. |

Human output is each message as `watch` prints it, then one `inbox: N message(s)` summary line.

**Limit.** `--limit N` is 1..`MaxInboxLimit` (256); the default is `DefaultInboxLimit` (64).
`--limit 0` given explicitly, a negative value and a value over 256 are exit `2`, checked before an
identity or session is opened. In the Go API `InboxOptions.Limit == 0` means the default.

**Exit codes** are the ordinary `0`-`9` set: `0` messages or rejections printed; `8` the inbox is
empty (nothing printed, no rejections); `2` bad usage; `7` the bus refused the request; `9` the bus
has no `/v1/messages` route. A run that read only duplicates prints nothing and exits `8`.

**The cursor rule is `watch`'s.** The cursor moves only AFTER the output has been written, and only
past the messages that were delivered. A write error, a cursor-store error or a crash leaves the
stored position unchanged and the next run reads the same messages: delivery is at-least-once. If
the output cannot be written, `inbox` exits `1` (`KindInternal`) and the cursor does not move. Under
`--peek` the cursor and the seen-set are not written; the output is rendered as for a read.

**Committing a cursor for k of n messages (re-read).** The cursor is an opaque server position
(invariants 1 and 10), so the client does not compute "the position after message k" from a batch
and does not parse the token or order on `Seq`. When `InboxOptions.Admit` admits fewer messages
than were read (`--limit` is applied by reading no more than the limit, so the CLI normally does not
hit this; an embedder can), `Inbox` re-reads from the start of the page holding the first
unadmitted message with `Limit` set to the number of messages before it, and commits the cursor the
bus returns for that read. It commits it only if the re-read returned a prefix of the messages
already delivered, in order, by `message_id`. Otherwise it falls back to the page start, which only
redelivers. One call makes at most 64 reads.

**No compare-and-set.** `Store.SetCursor` has none. A `watch` that persists its cursor and an
`inbox` (or two `inbox` runs) on the same identity and bus can each move the cursor back over the
other. That redelivers; it never skips. The seen-set suppresses most of those redeliveries.
`InboxOptions.Exclusive` (2026-11-16, `PLUGIN-28-FU-HOOK-CONCURRENT-SESSIONS`) serialises the callers
that set it: see "Exclusive delivery" in the hook-mode table below. Plain `inbox` does not set it.

**The seen-set** is `<identity-dir>/inbox-seen.json` (see "Credential storage"). Ids are recorded
only after the cursor commit succeeds, so a failed commit redelivers instead of being suppressed.
The one exception is `InboxOptions.PeekSeen` (2026-11-16, `PLUGIN-75`): under `Peek`, after
`Deliver` returned nil, the ids it returns that are among the call's delivered messages are recorded
with no cursor move; ids it returns that this call did not deliver are ignored. It is ignored
without `Peek`. A failure to record is a store warning.
**Origin-id dedupe (2026-11-16, `SIGN-9-FU-ORIGIN-DEDUPE`).** A message is a duplicate when its
`message_id` or its `Message.DedupeKey()` is in the seen-set or appeared earlier in the same call.
`DedupeKey()` is the id the signature covers: `correlation_key` when set and different from
`message_id` (a relayed message), otherwise `message_id`. Both ids are recorded for every delivered
message (normal reads, `--wake-read`/`PeekSeen`, released messages). A match on the origin id alone
writes a store warning naming the local id, sender and origin id; it is not a rejection, the cursor
moves past the copy and nothing is disconnected. A released-quarantine candidate (`PLUGIN-58`) whose
origin id was already delivered is removed from the quarantine without delivery, counted in
`duplicates` and logged; one whose origin id was also read from the bus in the same call, or is
shared with another held copy released in the same call, stays held until the next call. `watch`
does not deduplicate: a consumer of `watch --json` must key on `correlation_key` (`message_id` if it
is empty). A relayed message delivered before this change was recorded by local id only, so it can
be re-served under a new local id and delivered once more.
If recording the ids fails after the cursor moved, `inbox` warns and still succeeds. It fails open:
a missing file is empty; an unreadable, invalid or other-version file is treated as empty with a
store warning, which `agent-busctl` prints to stderr as `agent-busctl: WARNING: …`. The cost is a
duplicate the caller already has to tolerate.

**Printed messages are signature-verified (`SIGN-9`, 2026-11-16).** `Client.Read` verifies each message with `verifySignedMessage` against the key `Config.KeyRing` holds for the full `from` id (relayed messages: the ORIGIN sender's key). `Read` ignores any `rejected`, `quarantined` or `quarantine_pruned` field the bus puts in its own response. The `Client.Inbox` k-of-n commit re-read counts messages as the bus sent them, rejected and quarantined included. Exit codes are unchanged; no new code was reserved. Human output adds `quarantined <id> from <sender>, N bytes: no key is pinned for this sender` lines and `, N quarantined (...)` to the summary. Hook mode: the `UserPromptSubmit` `systemMessage` adds `; N held in quarantine (sender has no pinned key; run `agent-busctl inbox` to see them)`, a count only. Peek reads (`--peek`, `--wake-read`, hook peeks) still write quarantine files; this is idempotent (same id and body: `already_held`). Nothing releases a quarantined body yet (`PLUGIN-58`/`PLUGIN-64`).

**Release from quarantine (`PLUGIN-58`, 2026-11-16).** The sentence "Nothing releases a quarantined body yet" above is superseded for `inbox`. A cursor-moving `inbox` run (no `--peek`) and `inbox --hook-context UserPromptSubmit` in a body-delivering permission mode (`Client.Inbox` with `InboxOptions.ReleaseQuarantine`) release held messages from every sender that now has a pinned key (`trust add`). Each is verified again against that key; one that verifies is printed under `released` (hook: in the same framed context block as other messages), one that fails is in `rejected` with its body discarded. A message is released only to an identity named in its signed recipient list. Delivery is at most once by message id (marker `<id>.released`). The hook `systemMessage` adds `; N of them released from quarantine (the sender was trusted and the signature verified)` and `; N held message(s) cannot be released (held without a signature; run `agent-busctl inbox`)`. `--peek`, `--wake-read`, the `Stop` hook, `SessionStart` and a metadata-only `UserPromptSubmit` release nothing. `watch` does not release. Human output prints `released from quarantine: ...` before each released message, `quarantine cannot release <id> from <sender>: ...` lines, and adds `, N released from quarantine` and `, N more held message(s) from trusted senders to release` to the summary. Exit codes are unchanged: a run that printed only released messages exits `0`; with nothing to print the exit is still `8`.

### `inbox --wake-read`: the read a wake names (PLUGIN-75, 2026-11-16)

`agent-busctl inbox --wake-read [--json]`, implemented in `cmd/agent-busctl/inbox.go`
(`runInboxWakeRead`). Every wake line names it: `watch --signal` and the `Stop` hook both format
their line with `signalWakeLine`, and the budget-spent line with `signalBudgetSpentLine`; both end
with `wakeReadInstruction()`, `Run agent-busctl inbox --wake-read to read them.` The `UserPromptSubmit`
metadata-only line (`PLUGIN-82`) uses `wakeReadInstruction()` only for messages the sender policy
wakes for, and `notWakeReadInstruction()` (`A wake read does not show these: ... Tell the user they
are waiting; read them only if the user asks.`, no command named) for the rest.

| Property | Contract |
| --- | --- |
| Selection | Loads the wake allowlist (`Store.LoadSenderPolicy`); an unreadable one is an error. An empty one: exit `8`, no bus call. Reads up to 64 messages from the stored cursor (`Client.Inbox`, `GET /v1/messages`). Only messages for which `SenderPolicy.Decide(m).Wake` is true (keyed entry, matching current pin, signature verifies under it; `PLUGIN-70`) are rendered; every other message is counted, not printed. |
| Rendering | `client.RenderHookContext` with default caps (10 messages, 2,000 characters per encoded body, 8,000 per block) and no spill file (2026-12-04, `PLUGIN-84`): a body over the limit is not shown, its line names `agent-busctl inbox --wake-read --message <message_id>`, nothing is written. Human output is the framed block then one summary line: `` inbox --wake-read as <agent-id>: N message(s) from wake-allowlisted senders shown[; W more from them waiting, run `agent-busctl inbox --wake-read` again][; M message(s) from other senders not shown, they stay unread][; the bus holds more beyond this read] (the cursor did not move) ``. Counts only; no non-allowlisted id or text. (`PLUGIN-75-FU-WAKEREAD-IDENTITY`, 2026-11-16: the prefix was `inbox --wake-read:` before; see the Identity row.) |
| `--json` | (`SIGN-9`, 2026-11-16: also integer `rejected` and `quarantined` counts of messages that failed verification or are held in quarantine, not shown; the human summary adds `; N message(s) failed verification or are held in quarantine, not shown`. A wake-allowlisted sender with no pinned key is quarantined and does not wake.) One object: `context` (the framed block), `count` (messages in it), `waiting` (allowlisted messages over the caps), `other_unread` (messages from other senders in this read), `duplicates`, `more`, `cursor` (unchanged), plus `ok`. (`PLUGIN-75-FU-WAKEREAD-IDENTITY`, 2026-11-16: also string `agent_id`, additive; see the Identity row.) |
| Store | (`PLUGIN-75-FU-PROJECT-SCOPE`, 2026-11-16) The wake line names the bare command: no `--project-scope`, no `--identity`, no path. The store is the ordinary resolution (`--identity`, then `AGENT_BUS_IDENTITY`, then the default store). In a plugin session `hooks/env.sh` exports `AGENT_BUS_IDENTITY=<project store>` to every Bash command at `SessionStart`, so the command reads the store the hooks (`--project-scope ${CLAUDE_PROJECT_DIR}`) and the monitor (`--project-scope .`) use, independent of the Bash working directory. Gap: when `env.sh` exported nothing (identity enrolled after `SessionStart`, or no `CLAUDE_ENV_FILE`) it reads the default store. `--project-scope .` is deliberately not added: after a `cd` it selects a different store and is refused with exit `2` when `AGENT_BUS_IDENTITY` names another. Tests: `TestWakeLineSelectsWakingStore` (`cmd/agent-busctl/wakeline_scope_test.go`), `TestWakeLineReadsWakingStorePlugin` (`tests/plugin/wakescope_test.go`, real `env.sh`, `Stop` hook and `store-guard.sh`). The recommended allow rule `Bash(agent-busctl inbox --wake-read)` matches the line's command exactly. |
| Identity | (`PLUGIN-75-FU-WAKEREAD-IDENTITY`, 2026-11-16) The human summary, the `--json` `agent_id` field and both exit-`8` messages name the agent id the read used. It comes from the local credential the read resolved (`Client.Identity()`, store resolution as in the Store row), not from anything the bus sent. It is passed through `client.HookAgentID` (`client/hookcontext.go`), which returns the id only if it matches `^[A-Za-z0-9._-]{1,256}$`, is fully qualified (non-empty text on both sides of the first `.`) and `TerminalSafe` leaves it unchanged; otherwise it returns `client.HookAgentIDUnavailable` (`unavailable`). An unresolvable credential also gives `unavailable` (the read then fails as before). A path or the store directory is never printed by this field. Purpose: the model can compare it with the identity it expects (the `SessionStart` context) and see when the read used a different store than the one that woke it, the gap in the Store row. Tests: `TestWakeReadNamesIdentity` (`cmd/agent-busctl/inbox_wakeread_test.go`), `TestHookAgentID` (`client/hookcontext_test.go`), `TestInboxWakeReadAgentIDUnavailable` (`cmd/agent-busctl/inbox_wakeread_test.go`): only the empty-allowlist exit `8` can show `unavailable` through the CLI; other paths exit `3` at the cursor store. |
| Cursor | Never written (`Peek: true`). The cursor is one opaque position and cannot pass a message it leaves unread. |
| Seen-set | The ids of the rendered messages are recorded through `InboxOptions.PeekSeen` after the output was written. A later `--wake-read`, the `Stop` hook (which peeks and filters the seen-set) and plain `inbox`/`UserPromptSubmit` do not print them again; the next cursor-moving read passes them as `duplicates`. A failed write records nothing. |
| Locking | `Exclusive: true`: holds `<identity-dir>/inbox-deliver.lock` like `UserPromptSubmit`; a lock not obtained in 2s is an error wrapping `ErrInboxBusy`, nothing read. |
| stdin | Never read. Never acks. |
| Refused | `--limit` or `--peek` with it: exit `2`. With `--hook-context`, hook mode parses the arguments and `--wake-read` is an unknown flag there (no output, exit `0`). |
| Exit codes | `0` messages printed; `8` empty allowlist or nothing from an allowlisted sender (including all already in the seen-set); otherwise the ordinary set. When the 64-message read held only other senders' messages and the bus has more, the exit-`8` message says `no message from a wake-allowlisted sender in the first N unread message(s); more messages are waiting after them ...`. (`PLUGIN-75-FU-WAKEREAD-IDENTITY`, 2026-11-16) Both exit-`8` messages end with ` (read as <agent-id>)`. Every exit-`8` remedy is `wakeReadEmptyRemedy` ("messages from senders not on the wake allowlist are not shown by a wake read; leave them for the user"); it never names a plain `inbox` or `wake-senders`, because the woken model reads it. |

### `inbox --message`: read one message by id (PLUGIN-84, 2026-12-04)

`agent-busctl inbox [--wake-read] --message <message_id> [--part N] [--json]`, implemented in
`cmd/agent-busctl/inbox_message.go` (`runInboxMessage`). The body line of an over-limit message in a
hook block or a wake read names it. No file is written and no path is printed.

| Property | Contract |
| --- | --- |
| Id | Must match `hookPrintableID` (1-256 characters of letters, digits, `.`, `_`, `-`). Otherwise exit `2`, and the value is not echoed. |
| Lookup | `Client.Read` (signature verified again against the pinned key). Scan 1 starts at the stored cursor, scan 2 at the start of the retained window; each is at most `inboxMessageMaxReads` = 32 reads of `client.MaxBatchLimit` = 256 messages. |
| `--wake-read` | Loads the wake allowlist; prints only if `SenderPolicy.Decide(m).Wake`. Empty allowlist, not found, held in quarantine, rejected and sender not allowlisted give one identical exit `8` message. Without it any verified message addressed to the caller prints; held and rejected exit `8` with the reason. |
| Output | One part of at most `client.HookMaxPartChars` = 12,000 encoded runes in the framed block (`client.RenderHookMessagePart`), then `inbox --message <id> as <agent-id>: part P of N shown[; run `<command> <id> --part P+1` for the next] (the cursor and the seen list did not move)`. The decoded parts joined are the whole body. `--json`: `{"context","agent_id","message_id","part","parts"}`. |
| State | Never writes (moves) the cursor; reads it only to choose where the first scan starts. Never reads or writes the seen list, never acks, never releases from quarantine. It does not consult the seen list, so it works for a message a wake read already printed. |
| Refused | `--part` less than 1 or past the part count, `--part` without `--message`, `--message` with `--limit` or `--peek`: exit `2`. |
| Exit codes | `0` printed; `2` as above; `8` not found, held or rejected (under `--wake-read` also not allowlisted); otherwise the ordinary `1`, `3`, `4`, `5`, `6`, `7`, `9` from reading the bus. No new exit code was reserved. |
| Go API | `client.HookMessagePartCount(m) int`, `client.RenderHookMessagePart(m, part) (HookMessagePart, error)`, `client.HookMaxPartChars`. |

### `inbox --hook-context`: hook-mode contract (PLUGIN-28, 2026-11-15)

`agent-busctl inbox --hook-context <event> [--project-scope DIR]`, for a Claude Code `SessionStart`,
`UserPromptSubmit` or (2026-11-16, `PLUGIN-26`) `Stop` hook. Implemented in `cmd/agent-busctl/inbox.go` (`runInboxHook`) on top of
`Client.Inbox`, `client.RenderHookContext` and `client.HookJSON`.

| Property | Contract |
| --- | --- |
| Exit status | Always `0`, on every path: bus unreachable, certificate mismatch, `429`, bad response, no identity, bad flag, unsupported event, `-h`, a panic. Flags placed BEFORE the command name are parsed by the root and are outside this rule. |
| stdout | Empty, or exactly one hook JSON object on one line: `{"systemMessage":"…","hookSpecificOutput":{"hookEventName":"<event>","additionalContext":"…"}}`, either key omitted when empty. Diagnostics go to stderr. |
| stdin | `SessionStart`: never read. Hook stdin carries `session_id`; it is not used (see DECISIONS.md, PLUGIN-28). `Stop` (2026-11-16, `PLUGIN-26`) and `UserPromptSubmit` (2026-11-16, `PLUGIN-74`): read through `readHookInput` only (see those rows); any other event never reads. |
| Detection | Hook mode is chosen by scanning the arguments for `-hook-context`/`--hook-context` (with or without `=`) BEFORE flag parsing, so a parse failure is still handled by hook mode. |
| Refused combinations | `--limit`, `--peek`, a positional argument, an event other than `SessionStart`/`UserPromptSubmit`/`Stop`: no output, stderr diagnostic, exit `0`. `--json` is accepted and has no effect. |
| Session | Implies `--persist-session` for the process, so successive hooks reuse one cached session. |
| Budget | A 3s context bounds all network calls; `--timeout` is lowered to 3s if unset or larger. Store lock waits are bounded separately (2s each). |
| No identity | The store directory does not exist, or holds no selected identity: no output, no stderr, and the directory is NOT created. |
| `UserPromptSubmit` | Reads up to 64 messages from the stored cursor (`Client.Inbox`, `GET /v1/messages`, never `/v1/wait`). `RenderHookContext` runs inside `Admit`: at most 10 messages, 2,000 characters per encoded body, 8,000 per block; the rest stay unread and the block ends with `N more waiting`. The cursor commits for exactly the admitted messages, and only after the stdout write returned. Seen-set duplicates are not shown. Never acks. `systemMessage` states how many were delivered, how many are waiting, long bodies not shown inline (2026-12-04, `PLUGIN-84`: `; N long body(ies) not shown inline (`agent-busctl inbox --message <message_id>` prints one)`) and rejections — counts only. **Permission mode (2026-11-16, `PLUGIN-74`):** before any bus call the event is read through `readHookInput` (same bounds as `Stop`: terminal refused before any read, 64 KiB cap, 1s close) and `permission_mode` (a JSON string) is checked. Bodies only for exactly `default`, `acceptEdits`, `plan`. Anything else — `bypassPermissions`, `dontAsk`, `auto`, an unknown value, missing/null/non-string field, unparseable input, a read error — is METADATA ONLY: `Client.Inbox` with `Peek` (cursor and seen list not written, no lock, never acks); if anything is waiting, one line `{"systemMessage":"agent-bus: N message(s) waiting[; more waiting]; bodies not delivered because <fixed reason>","hookSpecificOutput":{"hookEventName":"UserPromptSubmit","additionalContext":"<the line(s) below>"}}`; the `additionalContext` is split by `policy.Decide(m).Wake` (`PLUGIN-82`, supersedes "all senders"): wake-group messages get `agent-bus: N new message(s) from <ids>. Run agent-busctl inbox --wake-read to read them.`; the others get `agent-bus: M new message(s) from <ids>. ` + `notWakeReadInstruction()`; both present: joined by one space in the one `additionalContext`, wake group first; each group sorted, `TerminalSafe`, at most 8 named then `and K more`. Unreadable allowlist: fail closed, all messages in the second group, stderr `UserPromptSubmit: the wake allowlist could not be read: ...`. `systemMessage` count is the total. Nothing waiting: no output. The reason never echoes input. Failures use the failure streak as above. Residual: `claude -p` without `--permission-mode` reports `default` regardless of allow rules and gets bodies. |
| Trust notice | (`PLUGIN-64`, 2026-11-16) In a body-delivering mode (`default`, `acceptEdits`, `plan`) a framed block `agent-bus trust notice <id>` ... `end agent-bus trust notice <id>` is put FIRST in `additionalContext`, before the message block. Rendered by `client.RenderTrustNotices` from `InboxResult.Quarantined` and the `key_changed` entries of `Rejected`; at most `client.HookMaxTrustNoticeChars` (1900) runes. One line per sender: `new sender: from=<id> fingerprint=<hex\|unavailable> [reason=<code>] messages=N` or `key changed: from=<id> pinned=<hex> attested=<hex> messages=N`; a `not listed:` line when senders were left out; then fixed action lines. New sender: ask the user, who compares the fingerprint with the sender's own `agent-busctl whoami` out of band and runs `/agent-bus:trust`; the model never runs `agent-busctl trust`. Key change: stated as a POSSIBLE ATTACK, tell the user. A sender id appears only if it is a valid fully-qualified id; fingerprints only as hex; never a body. Metadata-only modes (`bypassPermissions`, `dontAsk`, `auto`, unknown), `Stop`, `SessionStart` and `--wake-read` are unchanged (counts only); the `systemMessage` is unchanged. The `RenderHookContext` message-block header now reads `trust=verified: each signature verified against the key pinned for its sender, which proves the sender only if the user compared that key's fingerprint with the sender out of band.`; the old text "this client has not verified signatures" is removed. Exit codes unchanged. |
| Spill | (Superseded 2026-12-04, `PLUGIN-84`: nothing is spilled.) A body over 2,000 characters is not shown and not written; the body line is `not shown, N bytes, over the 2000-character limit; read it with `agent-busctl inbox --message <message_id>``. Go API: `HookContextOptions.Spill`, `HookContext.Spilled` and `HookContext.SpillErrors` are removed; `HookContextOptions.ReadCommand` names the command and `HookContext.OverLimit` lists the ids. Spill files from older clients stay in place and are never read. |
| `SessionStart` | `Client.Inbox` with `Peek`: nothing moves, no bodies. `additionalContext` states the agent id, the unread count (`N or more` when the bus has more than 64), the bus version from `GET /v1/info` (`unknown` if that fails) and the client version. When they differ it adds "(different builds; informational unless something fails)", because `/v1/info` carries no protocol or compatibility number to compare (PLUGIN-91). With `--project-scope` it ends with the clause `The plugin starts a wake watcher for this session; do not start another.` (`PLUGIN-87`; the plugin's monitor runs `watch --signal --project-scope .`); without it the clause is omitted. `systemMessage` only when there are unread messages or the versions differ. |
| Failure streak | Any error from the read: no context, cursor unchanged, error on stderr. A `systemMessage` is written when nothing was written to stdout yet and either `<identity-dir>/inbox-hook-failing` is newly created (`O_CREATE\|O_EXCL`, `0600`) or the event is `SessionStart` (always reported, so a lasting failure such as a certificate-pin mismatch is shown at every session start). The next successful read removes the file. If the file cannot be created, every failure shows the `systemMessage`. |
| `Stop` | (2026-11-16, `PLUGIN-26`) Plugin hook `${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl inbox --hook-context Stop --project-scope ${CLAUDE_PROJECT_DIR}`, timeout 5. **stdin:** read only through `readHookInput`: refused before any read when stdin is a terminal; at most 64 KiB (more is refused); stdin must close within 1s. **No output** (exit `0`) when `stop_hook_active` is `true` (silent), missing, not a boolean, or stdin is unparseable (stderr note for the last three). Otherwise: load the wake allowlist (`sender-policy.json`); empty -> no output and no bus call; unreadable -> no output, stderr note. Then `Client.Inbox` with `Peek` from the stored cursor (cursor and seen list never written; never acks). Non-wake key reasons (`PLUGIN-70`) are written to stderr as `not waking for <id>: ...`. If at least one message wakes (`Decide`: keyed entry, matching pin, verifying signature), one wake is spent from the SAME budget key `watch --signal` uses (`watch-signal`, state in `<identity-dir>/wake-budget.json`, default `client.DefaultWakeBudgetPerHour` = 60 per hour, per store) and one line is written: `{"hookSpecificOutput":{"hookEventName":"Stop","additionalContext":"agent-bus: N new message(s) from <ids>. Run agent-busctl inbox --wake-read to read them."}}`. Metadata only: the count and the allowlisted sender ids (at most 8 named); never a body, never `decision`/`reason`/`continue`/`systemMessage`. Spent or untrusted budget -> no output, stderr note. Bus failure -> no output, stderr only; `Stop` does not read or write the `inbox-hook-failing` streak marker. Any `Stop` hook output continues the turn (Claude Code); loops are bounded by `stop_hook_active`, the wake budget and Claude Code's per-turn cap on Stop continuations (`CLAUDE_CODE_STOP_HOOK_BLOCK_CAP`, 8). A monitor wake and a `Stop` continuation share one budget, so the same waiting messages can produce both, up to the budget. |
| Session claim | `Store.ClaimSession` is NOT called. `SessionStart` reads no stdin; `Stop` and `UserPromptSubmit` read the hook event, but only `stop_hook_active` / `permission_mode` are used, never `session_id`. |
| Exclusive delivery | (2026-11-16, `PLUGIN-28-FU-HOOK-CONCURRENT-SESSIONS`) `UserPromptSubmit` calls `Client.Inbox` with `Exclusive: true`. The process holds `<identity-dir>/inbox-deliver.lock` (the store's ordinary ownership-token lock) from before the cursor is read until after the seen-set is saved, so two sessions on one identity run one after the other and each message is delivered to one of them. One lock per credential store, not per identity. A waiter gives up after 2s. If the lock file is still there and 0-30s old (a live holder), the error wraps `client.ErrInboxBusy`: nothing was read or moved, stderr gets one line, no `systemMessage`, the failure streak is neither started nor cleared. A lock with a future mtime, a stale lock that could not be broken, or any other lock error (an unwritable store) is a failure as above. `SessionStart` (a peek) does not take the lock. The lock does not exclude a plain `inbox` or a persisting `watch`; those can still move the cursor back, which redelivers. |

### Credential storage

| Path | Mode | Contents |
| --- | --- | --- |
| `<identity-dir>/` | `0700` | The store. Tightened on open if it already exists looser. |
| `<identity-dir>/identities.json` | `0600` | Format version `1` (**not bumped by `MTLS-ROTATE`** — see below). Enrolled identities **including TWO Ed25519 private-key seeds each** (`private_key_seed` and, since 2026-08-07, `messaging_key_seed`), the pinned `bus_fingerprints` **array** (up to `MaxBusPins` = 2, `omitempty`; a single-pin `MTLS-PIN` store is migrated on load — see below), the current selection, and in-flight (`pending`) enrolments. |
| `<identity-dir>/identities.lock` | `0600` | Exclusive lock for read-modify-write; treated as abandoned after 30s. |
| `<identity-dir>/trusted-keys/` | `0700` | (added 2026-08-07) The local trust store — `client.TrustedKeysDirName`. One `0600` file per peer, **named `<fully-qualified-agent-id>.pub`**, holding the standard base64 of that peer's 32-byte Ed25519 **messaging** public key. Deliberately the dullest format that works: one key, one file, no index, so an operator can inspect/add/remove with `cat`/`cp`/`rm` during an incident and a damaged file costs trust in one peer rather than all. A file over `4 KiB` is refused unread. The `0600`/`0700` modes protect **INTEGRITY, not secrecy** — these are public keys; whoever can write this directory decides whose signatures this agent accepts. Since 2026-11-16 (`PLUGIN-56-FU-REMOVE-DOWNGRADE`) the directory also holds `.removed/` (`0700`, `client.TrustTombstoneDirName`): `<agent-id>.fpr` files (`0600`), one line each, the fingerprint of a key removed with `trust remove` or `unknown`. Never expires, never read as a pin; see "`trust`" above. Since `PLUGIN-76` the directory also holds `.trust.lock` (the trust store lock, taken through `Store.lockFile`; serialises `PinIfAbsent` and `Trust`) and transient `.tmp-<16 hex>` files (`O_EXCL` temp pin files, linked or renamed into place; never read as pins; a crash can leave one behind). |
| `<identity-dir>/cursors.json` | `0600` | Format version `1` — **unchanged, and deliberately so, even though every cursor it stores changed meaning on 2026-08-14** (`SIGN-1-FU-REORDER-WATERMARK`): the cursor is an OPAQUE server token, so the file's own schema is untouched and an older `agent-busctl` reading this file does not throw it away. The token inside moved from a sequence to a delivery position and its internal version moved `v1` → `v2`, so **every cursor written by an older build is remapped by the bus to the start of the retained window and replays once** — accepted and remapped, never rejected, because a rejected cursor would never be cleared and would be re-presented for ever. One `watch` read position per (`agent_id`, `bus_id`) pair — **`bus_id`, the server-minted one, NOT the bus URL, since `CLI-3-FU-URLKEY` (2026-08-08)**; see below. No key material. Capped at 256 records, and 512 bytes per stored cursor, so a bus cannot grow the file without bound. |
| `<identity-dir>/cursors.lock` | `0600` | A **separate** exclusive lock from `identities.lock` — a cursor advances far more often than a credential changes, and sharing one lock would put `watch` in needless contention with `enrol`/`use`/`logout`. |
| `<identity-dir>/inbox-seen.json` | `0600` | (added 2026-11-02, `PLUGIN-1`) Format version `1` (its own schema version, separate from `cursors.json`; a file with any other version is ignored with a store warning). The message ids `inbox` has printed (`SIGN-9-FU-ORIGIN-DEDUPE`, 2026-11-16: for a relayed message both its local id and its origin id; same JSON shape, no migration, old entries are local ids and still match), per (`agent_id`, `bus_id`): `{"version":1,"records":[{"agent_id","bus_id","message_ids","updated_at"}]}`. At most 1024 ids per record (oldest dropped first; when all traffic is relayed that covers the last 512 messages), 64 records (least recently updated evicted), 256 bytes per id. Written through the store's atomic save. No key material, no bodies. **Fails open**: a missing file is empty; an unreadable, non-JSON or other-version file is treated as empty with a store warning. |
| `<identity-dir>/quarantine/` | `0700` | (`PLUGIN-52`; documented here `SIGN-9`, 2026-11-16) Bodies from senders with no pinned key, written by `Client.Read` since `SIGN-9`. `quarantine/<sender-id>/` (`0700`, one per sender) holds `<message-id>.json` (`0600`, one per message, written through the store's atomic save). Both path components are validated before they reach a path. Bounds (defaults): 7 days, 64 per sender, 1024 total, 64 KiB per body; a prune is reported as `quarantine_pruned`. Bodies are untrusted opaque bytes and are never printed. Nothing releases them yet (`PLUGIN-58`/`PLUGIN-64`). (`PLUGIN-58`, 2026-11-16) `agent-busctl inbox` (without `--peek`) and the `UserPromptSubmit` hook in a body-delivering permission mode now release them once the sender has a pinned key. Files written since `PLUGIN-58` are format version 2: the document also carries `envelope`, the message minus its body, written by `QuarantineStore.PutMessage`; the signature check needs it. Version-1 files (written before `PLUGIN-58`, or by `Put`) have no signature and are unreleasable: each run lists them under `quarantine_unreleasable` and they are removed by the 7-day prune. `<message-id>.released` (same directory) is the at-most-once marker: a message is renamed to it, and the directory fsynced, before it is handed to the output; it is removed after the hand-off. A `.released` file older than 30s is removed by a later run with a store warning and never delivered, so a process killed between the mark and the output loses that message. |
| `<identity-dir>/inbox-seen.lock` | `0600` | A separate exclusive lock for `inbox-seen.json`, with its own file, like `cursors.lock` is for `cursors.json`. |
| `<identity-dir>/sender-policy.json` | `0600` | (added 2026-11-15, `PLUGIN-25`/`PLUGIN-44`) The wake sender allowlist: `{"entries":[{"id":"<bus-id>.<agent-id>","fingerprint":"<64 lowercase hex>"},...]}` (2026-11-16, `PLUGIN-70`; the fingerprint is `MessagingKeyFingerprint` of the key pinned when the entry was added), plus the older `"allowed":["<bus-id>.<agent-id>",...]` array, still read: those ids have no key, never wake, and are disjoint from `entries`. Sorted and unique, every id fully qualified. At most 1024 entries, 1 MiB file. No format-version field. An older binary refuses a file containing `entries` as damaged (unknown field), so it wakes nobody. Written through the store's atomic save by `agent-busctl wake-senders` (`client.Store.AddAllowedSender`/`RemoveAllowedSender`). A fingerprint that is not 64 lowercase hex characters, or an id in both lists, is damage. Per store, not per identity. A missing file is the default empty list (nobody wakes). **Fails closed**: a file that does not parse, has unknown fields or a malformed or duplicate entry, or is over the cap is a `KindConfig` error (exit `3`), is never read as empty, and is never overwritten by `add`/`remove`. |
| `<identity-dir>/sender-policy.json.lock` | `0600` | A separate exclusive lock for `sender-policy.json`, so editing the list does not contend with enrolment, the cursor or the session claim. |
| `<identity-dir>/inbox-spill/` | `0700` | (added 2026-11-15, `PLUGIN-28`) Over-long bodies from `inbox --hook-context`, one `<message_id>.body` file each, `0600`, raw body bytes. Named only from a validated message id. Not pruned. (2026-12-04, `PLUGIN-84`: no longer written; existing files are never read.) |
| `<identity-dir>/inbox-deliver.lock` | `0600` | (added 2026-11-16, `PLUGIN-28-FU-HOOK-CONCURRENT-SESSIONS`) Exclusive lock held by `inbox --hook-context UserPromptSubmit` (`InboxOptions.Exclusive`) across read, output, cursor save and seen-set save. Guards no file of its own. Treated as abandoned after 30s, like every store lock. |
| `<identity-dir>/inbox-hook-failing` | `0600` | (added 2026-11-15, `PLUGIN-28`) Present while `inbox --hook-context` is in a failure streak; holds the UTC time the streak began. Removed by the next successful read. |

**The `identities.json` accept-set field is migrated, one-way, on load (`MTLS-ROTATE`, 2026-08-07).**
A store written by the single-pin `MTLS-PIN` build carries a scalar `bus_fingerprint` per identity;
`(*Store).load` folds that into the new `bus_fingerprints` array the first time the file is read, and
the store format version (`1`) is **deliberately not bumped** for this — an additive field migration,
same reasoning as `messaging_key_seed`. The migration only happens **in memory**: nothing is written
back until something else writes the store for another reason, but from that point on the legacy
`bus_fingerprint` key is gone and only `bus_fingerprints` remains. This is intentionally **one-way**:
a **downgrade** to a single-pin binary reading a store that now only has `bus_fingerprints` sees **no**
pin for that identity and therefore **refuses** to speak `https` to the bus (`transportSecurity`)
rather than connecting unverified. That fail-closed direction — a downgrade loses a pin and stops,
never loses a pin and proceeds — is what makes the one-way migration acceptable.

A downgrade that **writes** the store has a second consequence, stated here because stating only the
read half reads as reassurance: the older binary re-marshals the credentials without a
`bus_fingerprints` field it does not know, and the accept-set is **permanently lost from the file**.
Trust is not silently downgraded — the identity is simply unpinned and `https` is refused — but it is
unrecoverable from disk, so the operator must re-pin. That is exactly why `pin add` is gated on the
URL **scheme** rather than on the set being empty: the recovery is `agent-busctl pin add <hex>`, not a
re-enrolment.

**`cursors.json` fails OPEN, unlike `identities.json`.** A damaged file, one that fails to parse, or
one written by an unknown format version is **not fatal**: it is ignored, a warning is printed to
stderr, and `watch` replays from the start of the retained window — the same outcome as an agent that
had simply never watched before. This is the deliberate opposite of `identities.json`, which refuses
outright on an unknown version (see `(*Store).load`): a credential misread is unrecoverable and
dangerous (a private key misparsed as public fails silently), so refusing to guess is the only safe
move there, while a cursor is a **position hint, not a credential** — losing it re-delivers messages,
which at-least-once delivery already permits and which a correct handler already tolerates by
deduplicating on `message_id`. Refusing to run because a position hint was damaged would trade a
harmless replay for an outage.

Written by atomic replace: an `O_EXCL` `0600` temp file in the same directory, fsynced, renamed, then
the directory fsynced. Abandoned temp files are swept on the next write — each is a complete copy of
every private key. **Never inside the repository.**

The lock carries an ownership token (pid + 16 random bytes); a stale break removes only the exact
file it observed as stale, and a release removes only a lock that is still its own. Without that,
two processes breaking one abandoned lock could both believe they held it and one whole-file
update — one private key — would be lost.

A store directory or credential file found at looser permissions is TIGHTENED **and a warning is
printed to stderr**: a key file that was ever readable by another local user must be assumed
compromised, and silently fixing the mode destroys the only evidence.

**Session tokens are never written to disk.** They are bearer credentials with at most an hour of
life that do not survive a bus restart, so persisting them would trade a stealable token at rest for
two saved round trips. Each `agent-busctl` process performs its own handshake.

### The cursor key is the BUS ID, not the bus URL (`CLI-3-FU-URLKEY`, 2026-08-08)

A `cursors.json` record is keyed on (`agent_id`, `bus_id`) — the **server-minted** bus id (invariants
1 and 2), read from the `<bus-id>.` prefix of the agent's own fully-qualified id. It was keyed on
`bus_url`, **scheme included**, until this change.

**This is a fix, not a preference.** A real agent migrated across a plaintext → TLS switch and ended
up with two records for one agent id:

```
{agent_id: …mic-array-1, bus_url: http://127.0.0.1:18080,  cursor: …|266}
{agent_id: …mic-array-1, bus_url: https://127.0.0.1:18080, cursor: …|266}
```

The `https` record started empty, so the first `watch` after the flip re-received the agent's entire
history. At-least-once delivery permits that and `message_id` dedup absorbs it; the SCOPE is what
made it worth fixing. It fires for **every agent on the bus at once**, the moment TLS is required,
and any handler that acts per-message rather than deduplicating re-acts on its whole history
simultaneously. A URL is not an identity for a bus — one bus is reachable at `http` and `https`
during a migration, and also across a port move, a DNS change or a reverse proxy appearing.

`bus_url` is deliberately **not** retained as a second field. A non-key field that looks like a key
is how this happened once.

#### BREAKING FOR EMBEDDERS — same Go signature, different meaning

`Store.Cursor`, `Store.SetCursor` and `Store.ClearCursor` all keep the signature they had. Their
**second parameter changed meaning**, from the bus URL to the bus id:

```go
// before CLI-3-FU-URLKEY
c, err := st.Cursor(agentID, "https://127.0.0.1:8080")  // bus URL
// after
c, err := st.Cursor(agentID, "bus-abc")                 // server-minted bus id
```

Both are `string`, so **an embedder that keeps passing a URL recompiles cleanly and silently
mis-keys every cursor**: the lookup matches nothing, `Cursor` returns `""` (it does not error on a
miss — see below), and the caller replays from the start of the retained window while `SetCursor`
writes records under a key nothing will ever read back. That is the worst shape a breaking change
takes, so it is called out here rather than left to a release note. The fix is to derive the id the
same way the client does — the prefix of `Credential.AgentID` up to the first `.` (invariant 2) — and
**not** from `Credential.BusURL`. The empty string is refused: all three return a `KindInternal`
error when either key is empty, so a caller that has no bus id gets an error rather than a wrong
answer.

`Credential.BusID` is used as a **cross-check**, not as the source. The client derives the bus id
from the agent id (checked against the bus-id grammar) and refuses when `Credential.BusID` is present
and disagrees, rather than picking a winner: the two disagreeing means the stored identity is
self-contradictory about whose sequence space the cursor belongs to.

#### Migration — REQUIRED READING even now the key is fixed

Existing installs already have the split records; the fix stops new ones appearing, it does not
retroactively unsplit what a flip already wrote. Three properties, all contract:

- **The format version stays `1`, deliberately.** No bump. The bus id is recoverable from the record
  itself (the `agent_id` prefix), so nothing is lost and nothing needs guessing — and `loadCursors`
  **refuses an unknown version outright**, so bumping would make an older binary discard the whole
  file and *guarantee* the full replay this change exists to prevent.
- **Migration happens on READ, in memory** (`migrateCursorRecords`), so a read never takes the write
  lock. The migrated shape reaches disk the next time anything calls `SetCursor`/`ClearCursor`, which
  on an active watch is every batch.
- **Mixing builds is safe in both directions.** An older build reading a new file finds no `bus_url`,
  matches nothing and replays. An older build *writing* strips `bus_id` from every record — but
  `agent_id`, which the id was derived FROM, is untouched, so the next new-build load re-derives them
  all and collapses whatever duplicates the old build appended. The file degrades to the old shape
  and is losslessly re-migrated; it never loses a position.

What the one-time migration does to the split pair, and both are ANNOUNCED on stderr rather than
done silently:

| Case | Outcome |
| --- | --- |
| Two records collapse onto one key (the `http`/`https` pair) | The **most recently updated** wins — a cursor is opaque, so the timestamp is the only ordering available, and choosing the newest replays at most the gap between the two rather than the whole history. A warning names the count and says it may replay the messages in between. |
| A record whose `agent_id` carries no bus prefix | **Dropped** — it can never be keyed or matched, and would otherwise hold one of the 256 slots for ever. A warning names the count. |

#### `enrol` now writes `cursors.json`

`Store.PromotePending` — the last step of a successful `enrol` — calls `ClearCursor` for the new
credential's (agent id, bus id), **unconditionally**, whether or not it replaced an existing
identity. Two consequences worth stating:

- `enrol` now touches a **second** file and takes a **second** lock (`cursors.lock`, after the
  identities lock is released — never nested).
- The direction of the risk is the opposite of the obvious guess. Re-keying removed the accidental
  separation the URL key gave, so an id enrolled by a *new* holder could inherit the *previous*
  holder's read position — and the bus's cursor is not bus-scoped, so a position from elsewhere is
  accepted and only later messages are returned. That is a **SKIP** — silent loss — where every other
  failure mode in this client is a replay. It is unconditional because `logout` removes a credential
  without touching `cursors.json`, so a logout-then-enrol lands on the append path with the old
  position still sitting under the identical key. A genuinely fresh identity has no record, so the
  clear is a no-op.
- A **failed** clear is a warning, not a failure: the credential is already durable, so failing the
  enrolment would report a success as a failure. The warning names `--replay` as the remedy, which is
  the one thing that reliably steps around a position that is too far ahead.

### The MESSAGING keypair — a second key, distinct from the AUTH key (added 2026-08-07)

An identity now holds **two** Ed25519 keypairs, and they are not interchangeable:

| Key | Store field | Proves | Minted |
| --- | --- | --- | --- |
| **AUTH** | `private_key_seed` | this agent **to the bus** — it signs `agent-bus:session-token:v1:<challenge>` at `POST /v1/session/complete` (invariant 3) | at `enrol`, before the request is sent |
| **MESSAGING** | `messaging_key_seed` | this agent **to its PEERS** — it signs the canonical bytes of every outgoing message | **at `enrol`, before the request is sent** (`RELAY-13`, 2026-08-08) — minted into the `pending` record alongside the AUTH key and promoted with it. **Legacy only:** a credential enrolled before `RELAY-13`, or resumed from a `pending` record written before the field existed, has no seed and still mints one **on first use**, lazily, under the store lock (`Store.EnsureMessagingKey`) |

Both private halves live in the same `0600` `identities.json` inside the `0700` store directory, and
**neither ever leaves the machine**. `Credential.String()` redacts both.

Splitting them is invariant 3's separation of concerns, not bookkeeping: the bus must be able to
authenticate an agent without being able to speak as it. **Both public keys are now registered with
the bus at enrolment** (`RELAY-13`, 2026-08-08) — only the private halves stay local — and the
remaining gap was that nothing served the MESSAGING one back. **CORRECTED 2026-11-16 (`CRYPTO-4`):** `GET /v1/keys/bundle` and `agent-busctl key-bundle` now serve it, attested by the bus signing key. Still true: nothing verifies message signatures automatically and there is no `trust add` (pinning). **CORRECTED 2026-11-16 (`PLUGIN-64`): that sentence is no longer true;** see the `PLUGIN-62`/`SIGN-9` correction below. **CORRECTED 2026-11-16 (`PLUGIN-56`):** `agent-busctl trust list|show|remove` now exist; pinning (`trust add`) is still `PLUGIN-62`. **CORRECTED 2026-11-16 (`PLUGIN-62`, `SIGN-9`):** `trust add` pins a key, and `Client.Read` verifies every received message against the pinned key (`client/verify.go`).

**Which field goes where.** The seed and the wire field are different values and are easy to
conflate:

| Name | Where it lives | What it is |
| --- | --- | --- |
| `messaging_key_seed` | `identities.json`, on the **`pending`** record (`pendingEnrolment.MessagingKeySeed`) | the PRIVATE 32-byte seed, minted before `/v1/enroll` is called so an interrupted enrolment cannot lose it |
| `messaging_key_seed` | `identities.json`, on the **promoted credential** (`Credential.MessagingKeySeed`) | the same seed, carried across when the pending record becomes a credential |
| `messaging_public_key` | the **wire**, in the `POST /v1/enroll` request body (client side `client.enrolRequestBody`, unexported; server side `httpapi.EnrolRequestBody`) | the base64 PUBLIC half, **derived** from the seed above via `Credential.MessagingPublicKey()` — never a second, independently generated value |

**The bus signing public key (`CRYPTO-4`, 2026-11-16).** `identities.json` (the credential file
is documented here, not in `CONTRACTS-ONDISK.md`) gains `Identity.bus_signing_public_key`: standard
padded base64, 44 characters, `omitempty`, a PUBLIC key. It is copied from the INVITE at `enrol`
only (`client/enrol.go`) — never fetched from the bus and never sent on the enrol request — because
the invite is the only trust anchor (user decision 2026-11-16). `storeFormatVersion` is not bumped.
`Identity` is embedded in the `whoami --json` output, so the field appears there. An identity
enrolled before `CRYPTO-4`, from an invite without the field, or with no invite has no value and
`key-bundle` refuses it (exit `3`) until it re-enrols from a new invite (follow-up
`CRYPTO-4-FU-SIGNKEY-BACKFILL`).

**A resumed pre-`RELAY-13` `pending` record sends NO messaging key**, deliberately: minting one at
that point would re-present the original idempotency key with different content, which the bus
answers with `409` (invariant 10), turning the retry of an interrupted enrolment into a permanent
failure. Such an identity keeps a locally-minted messaging key its bus cannot attest.

**KNOWN GAP — a messaging public key can be published to the bus, but not FETCHED from it.**
Enrolment registers it (`auth.RosterEntry.MessagingPublicKey`, durable as `msg_pub`), but no route
serves it to anyone: `GET /v1/agents` carries no key material, and CRYPTO-4 (the server-attested key
bundle) does not exist. `trusted-keys/` is therefore a **manually populated stopgap**: a peer's key reaches it out of
band, by a human or a deployment system. **CORRECTED 2026-11-16 (`CRYPTO-4`, `PLUGIN-62`): the bundle
now exists, and `agent-busctl trust add <id> --fingerprint <hex>` populates `trusted-keys/`. It pins
the bus-attested key only when its verified fingerprint equals the one the user got from the agent's
owner out of band. For peer MESSAGING keys the rule is user-approved TOFU (`PLUGIN-50`), not "trust
the bus"; the bus TLS certificate still has no TOFU.** The earlier text follows: there is deliberately **no TOFU, no "trust the key the bus
handed over", no verification-optional switch and no `--insecure`** — each would let a bus that can
choose the verification key forge any message from any sender, which is the exact property the
messaging key exists to deny it.

**CORRECTED 2026-11-16 (`SIGN-9`): verification IS performed on receive.** The paragraph that stood here said `client.Read` does not verify and `Batch.Rejected` is never populated. `Client.Read` now calls `verifyBatch` (`client/verify.go`) after `validateBatch`, using the existing `verifySignedMessage` (`client/canonical.go`); no new cryptography. Outcomes per message: verified (stays in `Batch.Messages`); sender pinned and the check failed (`Batch.Rejected`, body discarded); sender has no pinned key (`Batch.Quarantined`, body held in the PLUGIN-52 quarantine). The cursor advances past rejected and quarantined messages; nothing disconnects. **CORRECTED 2026-11-16 (`SIGN-9-FU-XBUS-PIN`): `trust add <id> --public-key <base64> --fingerprint <hex>` now pins a sender on another bus from the CLI (see the `trust` section); the next sentence describes the state before that. `key-bundle` still refuses a cross-bus id.** Gaps: the CLI cannot pin a sender on another bus (`trust add` and `key-bundle` refuse a cross-bus id; an embedder can use `Client.TrustPeer` or `DirKeyRing.PinIfAbsent`), so relayed cross-bus messages can only be quarantined from the CLI; nothing releases a quarantined body (**CORRECTED 2026-11-16 (`PLUGIN-64`):** plain `inbox` and the body-delivering `UserPromptSubmit` hook release held bodies once the sender is pinned, `PLUGIN-58`; `watch` does not); a pin is only as good as its approval; the TUI shows rejected counts but not quarantined.

### Invite redemption: `enrol --invite-file` (added 2026-08-14, `INVITE-CLIENT`)

`agent-busctl enrol` now redeems an operator-minted invite. Source: `cmd/agent-busctl/enrol.go`
(`loadInvite`), `client/invite.go` (`Invite`, `LoadInviteFile`, `ParseInvite`, `Validate`,
`MaxInviteFileBytes`), `client/enrol.go` (`EnrolOptions.Invite`, `EnrolResult.InviteID`).

```bash
agent-busctl enrol --invite-file invite.json --name planner
```

`--invite-file -` reads the blob from **stdin**; this is REFUSED (`KindUsage`, exit `2`) when stdin
is a terminal — invariant 7, never an interactive prompt.

**`--invite <blob>` is REMOVED, not deprecated.** It never worked — it always failed at exit `2` — so
nothing depends on it, and it is gone rather than kept accepting a value, because the value it would
have carried is a bearer credential: argv is world-readable via `/proc/*/cmdline` and is recorded in
shell history. **There is deliberately no flag of any name that takes the invite or its secret as a
value.**

**File requirements, checked against the OPEN file (`f.Stat`), not the path — no window between the
check and the read:**

- must be a regular file;
- must carry no group or world permission bit (any bit in `0o077` is refused, exit `3`, naming the
  exact `chmod 0600 <path>` to run) — the client refuses rather than silently repairing a file it does
  not own;
- at most `client.MaxInviteFileBytes` (64 KiB) — two orders of magnitude of headroom over a real
  blob (a few hundred bytes), refused rather than truncated;
- decodes as exactly one JSON object; content after it is refused (`ParseInvite`), because a file
  holding two concatenated blobs is ambiguous about which one is redeemed;
- unknown/extra JSON keys are **ignored on purpose** (`json.Decoder` without
  `DisallowUnknownFields`) — forward compatibility with `agent-bus invite mint -json`, which already
  emits operator-facing keys (`ok`, `created_at`, `transport_insecure`) this client does not need and
  may add more. (`label` was one such key until it was removed from the blob entirely — see the
  invite-blob section above; it never reached this client either way, since nothing on this path
  reads a `label` key.)

Any of the above failing is `KindConfig`, exit `3`. Malformed invite JSON is reported by offset and
type only — **no error from this path ever quotes the file's content**, because the content is a
bearer credential and errors are printed to terminals, piped into logs and pasted into tickets.

**The blob supplies the bus address AND the certificate fingerprint, so `--bus` and
`--bus-fingerprint` are unnecessary with `--invite-file`.** This is invariant 11: the invite is the
trust anchor, and there is no trust-on-first-use. A `--bus` or `--bus-fingerprint` that **disagrees**
with the invite is refused (`KindUsage`, exit `2`) rather than resolved by precedence — one of the two
is wrong about which bus this is, and the client will not silently prefer either. A value that
**agrees** is accepted as merely redundant.

**The bus refusing the invite** (already-redeemed, expired, revoked, or simply unknown — the bus
deliberately answers all four with the same terse `403`, so a caller cannot use the response to probe
which invites exist) surfaces as `KindAuth`, exit `4`. Retrying does not help; the remedy is a fresh
invite from the operator (`agent-bus invite mint`).

**Enrolling with NO invite at all still works, unchanged.** The bus's `httpapi.DiscoveryEnrolment.InviteRequired`
is deliberately `false` today (invariant 3 says that must eventually flip; it has not). Do not
document or build on invite-only enrolment as live.

**Output.** `--json` gains `invite_id` (`omitempty` — present only when an invite was redeemed); human
output gains an `invite <id>` line. The invite **id** is a name, safe to log and to quote in a ticket.
The invite **secret** is the credential and appears in **no** output, error or log line anywhere in
this path — not in `EnrolResult`, not in an `*Error`, not in the on-disk `pending` enrolment record,
and not in `Invite.String()`/`GoString()`, both of which redact it even under `%#v`.

**The `pending` record DOES carry the invite ID** since `INVITE-CLIENT-FU-PENDINGINVITE` (2026-08-14):
`pendingEnrolment.InviteID` (`json:"invite_id,omitempty"`), one optional additive field in
`identities.json`. The ID ONLY — the secret is not a field of that struct at all, which is a stronger
guarantee than redacting it would be. **Correcting the earlier wording here, which was wrong in both
directions:** it called the record "not carrying the invite at all" a KNOWN GAP, in a sentence whose
subject was the SECRET — but the secret's absence was never a gap, it is the guarantee, and the
record already carried the invite's *address* as `bus_url` on this path (`Enrol` resolves it via
`inviteEndpoint`). The real gap was the missing **id**, and that is what is now closed; see
"Enrolment idempotency" below for what the id is for.

### Enrolment idempotency (invariant 10)

The key pair is written to the store as a `pending` record **before** `/v1/enroll` is called, so a
process killed after the bus minted an id does not lose the private key. Records are scoped to
**(idempotency key, bus URL)** — the same scoping the server uses — so:

- re-running an enrolment with the same `--idempotency-key` and name is answered **from the store**,
  with `"replayed": true` and **no HTTP request**;
- the same key with a different name on the same bus is refused **locally**, exit `2`, because the
  bus's answer to that is a 409 it rejects and logs (invariant 10, narrowed 2026-08-08 — it does
  **not** disconnect), and the round trip would spend a redemption attempt against a single-use
  invite while teaching the caller nothing the local refusal does not;
- the same key with a **different invite** — or with none — is refused **locally** too, exit `2`
  (`inviteConflict`, `KindUsage`; `INVITE-CLIENT-FU-PENDINGINVITE`, 2026-08-14). **Nothing is sent and
  the stored key material is KEPT** — see the paragraph below, which is the point of the change.
  For a DIFFERENT invite the server would agree: `POST /v1/enroll`'s invited path fingerprints
  `(name, public_key, messaging_public_key, invite_id)` (`idem.ComputeFingerprint`,
  `internal/httpapi/auth.go`) and answers `409` on a mismatch, rejecting and logging it with the
  connection explicitly KEPT. For **no invite at all** the request would take the *un-invited* path,
  which never computes that fingerprint — so the bus's answer there is not the same 409, and this
  document does not claim to know which answer it is. The client refuses it either way: the stored
  attempt asserted an invite and this one does not, so it is not the same payload;
- the same key against a different bus is a fresh enrolment;
- a network failure keeps the record and the error names the exact `--idempotency-key <key>` that
  resumes it; `whoami --all` lists every unfinished enrolment with the command that resumes it — and,
  for an attempt that redeemed an invite, a `redeeming invite <id>` line plus a resume line built
  around `--invite-file` rather than `--bus` (the invite carries the address and the pin), so a
  process killed before it printed anything still leaves a recoverable identity;
- pending records are pruned 24h after creation, on the next store write, and are destroyed
  outright by `logout --all`.

**When a failed enrolment KEEPS its key material, and when it drops it** (`client.enrolFailed`,
tightened by `INVITE-CLIENT-FU-PENDINGINVITE`). A `KindNetwork`/`KindServer` failure has always kept
the record. It now also keeps it whenever the attempt was **RESUMED** (the seeds belong to an earlier
request that may already have reached the bus) and whenever the bus answered **409** even on a fresh
attempt (a 409 says a request under this key arrived — an in-call transport retry can achieve that
with no pending record having pre-existed). Both errors' remedies say so, naming the
`--idempotency-key` that reaches the material. What still drops: a fresh attempt refused on the
merits — a 400, a 403 on an invite, an unknown route. This matters because the record is the ONLY
copy of the attempt's two private key seeds, and the bus may already hold their public halves; the
pre-fix path routed the 409 through `KindRejected` and dropped them, making a minted identity
permanently unrecoverable.

**Reading an `invite_id` back is deliberately lenient in ONE direction.** A stored id that
*disagrees* with the presented one is refused; an *absent* stored id never is. Empty is ambiguous —
a genuinely un-invited attempt, or a record written by a build older than this field — and refusing
it would strand exactly the interrupted enrolment the record exists to rescue.

The claim decision — already applied / resume / start new — is made in ONE locked read-modify-write.
Two concurrent enrolments under one key would otherwise both generate a key pair, and one private key
would be lost while both sent conflicting payloads under the same key.

### Send/broadcast idempotency (invariant 10)

The idempotency key for `send`/`broadcast` is minted **once per invocation** — before the payload is
marshalled — and reused across every internal transport retry, so a send retried inside `agent-busctl` can
never become two messages. Omit `--idempotency-key` and one is minted for you; it is always printed
back (human output and `--json`'s `idempotency_key` field), because it is the only handle that makes
a *later* retry the same logical send rather than a second message.

- **Same key + byte-identical body** is a legitimate retry. The bus answers from its applied-key
  table, re-applies nothing, and returns the ORIGINAL result — `"replayed": true`, exit `0`.
- **Same key + different content** is a protocol violation. The bus answers `409`, **rejecting and
  logging it — it does NOT drop the connection** (invariant 10, narrowed 2026-08-08), so anything
  else in flight on that connection survives. Surfaced as its own loud `KindRejected` error, exit
  `7`. Retrying will not help; use a fresh key for new content.
- A key is remembered only as long as the message it produced is **retained** (1 day, or until 1 GiB
  of messages push it out). A "retry" that arrives after that produces a **second message** rather
  than being rejected — a key is a retry handle for minutes and hours, not for days.

### In flight — what will change

- ~~**`--invite` is RESERVED and currently rejected** (exit `2`) rather than guessed.~~ **PARTLY
  CLOSED by `INVITE-CLIENT` (2026-08-14):** `--invite` (the flag that took the blob as a value) is now
  REMOVED outright rather than reserved, and `enrol --invite-file <path>` redeems an invite for real —
  see "Invite redemption" above. The wire shape this bullet was waiting on (`invite_id`/`invite_secret`
  on `POST /v1/enroll`, `httpapi.EnrolRequestBody`) is the settled `ENROL-SHAPE` shape and is what this
  path sends. **Still open:** enrolment is not invite-only — `httpapi.DiscoveryEnrolment.InviteRequired`
  is still `false` (invariant 3 says that must eventually change) — and `AUTH-1-FU-POPKEY` (proof of
  possession of the AUTH key) has not landed; do not read this bullet's closure as either of those
  being done.
- **TLS** (invariant 11): **the bus now serves `https`, and only `https`** (`MTLS-LISTENER`, landed
  2026-08-07 — see the top of this file). `http://` is still accepted by the client, unchanged, but
  **only to a loopback host**; that allowance is a client-side affordance for local testing, not a
  restriction forced by an unlanded listener — it has **not** been deleted from `client/` by
  `MTLS-LISTENER` landing, and doing so (if it happens) is a separate follow-up, not automatic
  fallout of the server change. Plaintext to anything else is refused, because `/v1/session/begin`
  returns the session token — a bearer credential — in a response body. Redirects are never followed,
  because Go's default policy would forward the `Authorization` header across an `https`→`http`
  downgrade on the same port.
  **The client-side half of pinning is IMPLEMENTED AND ENFORCED BY THE CLIENT** (`MTLS-PIN`,
  2026-08-07, **rotation support added by `MTLS-ROTATE`, same day**) — it shipped deliberately ahead of
  the listener, because a fingerprint nobody checks defends nothing, and it is what a real TLS-serving
  bus is now verified against. **Corrected 2026-08-07:** a bus now DOES serve TLS
  (`MTLS-LISTENER`), so the earlier claim here — "no bus serves TLS yet, nothing exercises this end to
  end" — no longer holds for the basic single-certificate case: `agent-busctl enrol
  --bus-fingerprint` and the rest of the "Certificate pinning" behaviour above can now be run against a
  real, TLS-serving `agent-bus` started via `scripts/bus-serve.sh` (see `CONTRACTS-AGENT.md`). What is
  **still** unverified end to end is the **two-certificate rollover** specifically: the client can
  accept a set of two and `pin add`/`pin remove` manage it (`MTLS-ROTATE`, done), but the bus itself
  still serves exactly ONE certificate — `internal/buscert` has "no rotation machinery yet" — so no
  running deployment has ever presented a client with a second, incoming certificate to roll onto. The
  **client certificate** half of mutual TLS belongs in **`client.pinnedTLSConfig`** — *not* in
  `newHTTPClient`'s unpinned fallback literal, which the pinned branch replaces wholesale, so a client
  certificate put there would be silently dropped on every pinned (i.e. every real) connection.
  **Updated 2026-08-14 (`MTLS-CLIENTAUTH`).** This bullet previously said "`tls.Config.Certificates` is
  unset today"; that is **stale** — `client/pin.go` sets `GetClientCertificate` (deliberately not
  `Certificates`, which `crypto/tls` filters against the server's acceptable-CA list) in
  `pinnedTLSConfig`, fed with real material via `client/client.go`. Combined with the bus's `ClientAuth`
  now being `tls.RequestClientCert`, a client that HAS certificate material presents it and the bus can
  see it. Requested, never required, so a client with none is unaffected. See the client-certificate
  policy paragraph at the top of this file.
- ~~**The transport is built before the identity is resolved**~~ — **fixed by `MTLS-PIN`**
  (2026-08-07). The transport is now built **lazily**, on the first request, once the bus URL and its
  pin have been resolved together (`Client.endpoint` → `Client.doer`), and is rebuilt when the pin
  changes. `enrol`, `use` and `logout` drop it, so no connection verified under one identity's pin is
  reused under another's. The remaining half no longer stands: `MTLS-CLIENTCERT` gave the per-identity
  **client certificate** its home in `client/clientcert.go`, exposed it through
  `Client.ClientCertificate()`, and wired it into `client.pinnedTLSConfig`'s
  `GetClientCertificate` callback. `agent-busctl client-cert` is the local inspection surface.

### The client package (`github.com/dodgymike/agent-bus/client`)

Top-level, **not** under `internal/`: invariant 7's third audience is an agent that EMBEDS the
client, and Go forbids another module from importing an `internal/` path, so the requirement would be
silently foreclosed by a directory name. Its exported surface is a public API subject to
compatibility care, and it must **not** import anything under `internal/` — mechanically enforced by
CLI-1's proof clause `! go list -deps ./cmd/agent-busctl | grep -q 'agent-bus/internal/'`.

Constants shared with the server are **pinned literals** with a comment naming the server-side
definition they mirror (`client.SessionSigningContext`, `client.AgentNamePattern`, the route paths).
Divergence fails closed — a signature simply does not verify.

Exported surface as of 2026-08-02:

| Symbol | Purpose |
| --- | --- |
| `Config`, `DefaultConfig`, `Config.ApplyEnv`, `DefaultIdentityDir`, `RetryPolicy`, `HTTPDoer` | Configuration and the transport escape hatch |
| `EnvBusURL`, `EnvIdentityDir`, `EnvAgentID`, `EnvTimeout`, `EnvBusFingerprint` | The env var names above |
| `BusFingerprint`, `BusFingerprintSize`, `ParseBusFingerprint`, `BusFingerprintError`, `ErrBusFingerprintMismatch`, `ErrBusPresentedNoCertificate`, `Config.BusFingerprint` | (2026-08-07, `MTLS-PIN`) One certificate fingerprint. `BusFingerprint` is a comparable `[32]byte`, a **pinned mirror** of `internal/buscert.Fingerprint` under the same no-`internal/`-import rule as `SessionSigningContext`. `errors.Is(err, ErrBusFingerprintMismatch)` is how an embedder branches on "this is not a certificate I accept" without parsing a message; `BusFingerprintError` carries both the accepted set and the presented fingerprint. There is **no** exported (or unexported) way to turn the check off. |
| `BusPinSet`, `NewBusPinSet`, `ParseBusPinSet`, `MaxBusPins`, `Identity.BusFingerprints`, `Client.AddBusPin`, `Client.RemoveBusPin`, `Client.BootstrapClientCertificate` | (2026-08-07, `MTLS-ROTATE`; bootstrap added 2026-08-23, `MTLS-MIGRATE`) The accept-**set**. `BusPinSet` replaces a bare `BusFingerprint` wherever an identity's accepted certificates are resolved or verified against (`Client.doer`, `pinnedTLSConfig`); it is bounded at `MaxBusPins` = 2 and every membership change goes through `With`/`Without`, never direct mutation. **`Identity.BusFingerprint` (singular) no longer exists** — see the BREAKING JSON CHANGE note above. `Client.AddBusPin`/`RemoveBusPin` are the Go API the `pin add`/`pin remove` subcommands are a thin shell over. `Client.BootstrapClientCertificate` is the Go API for migrating a legacy HTTP identity to a pinned HTTPS bus and binding its first client certificate without changing agent id. |
| `ClientCertificate`, `LoadOrCreateClientCertificate`, `Client.ClientCertificate`, `ClientTLSDirName`, `ClientCertFileName`, `ClientKeyFileName`, `ClientCertValidity`, `ErrClientCertIncomplete` | (2026-08-07, `MTLS-CLIENTCERT`) The agent's own TLS client-certificate surface. `LoadOrCreateClientCertificate` is **idempotent and non-destructive**: it mints `<identity-dir>/client-tls/{cert.pem,key.pem}` once (both `0600` inside `0700`), later loads the same material, and refuses damaged or half-populated state instead of minting over it. `ClientCertificate.Created` reports whether THIS call installed the material; `Fingerprint()` is SHA-256 over the leaf DER in **64 lowercase hex**; `IsExpired()` reports without refusing. `Client.ClientCertificate()` is the cached wrapper the CLI and embedders call. |
| `DefaultTimeout`, `DefaultRetryAttempts`, `DefaultRetryBaseDelay`, `DefaultRetryMaxDelay` | Defaults |
| `New`, `Client` | The client; `Config()`, `Store()`, `Identity()`, `Identities()`, `Use()`, `Logout()`, `LogoutAll()`, `Leave()`, `Enrol()`, `EnsureSession()`, `Send()`, `Broadcast()`, `Agents()`, `Read()`, `Watch()`, plus (2026-08-07) `MessagingPublicKey()`, `TrustPeer()`, `TrustedKeys()`, and (2026-08-07, `MTLS-ROTATE`) `AddBusPin()`, `RemoveBusPin()` |
| `Identity`, `Credential`, `PendingEnrolment`, `Store` (`OpenStore`, `Dir`, `Path`, `Warnings`, `List`, `ListPending`, `Resolve`, `SetCurrent`, `Remove`, `RemoveAll`, `FindApplied`, `PromotePending`, `Cursor`, `SetCursor`, `ClearCursor`, `CursorPath`) | Credential storage, plus `watch`'s persisted read position (`cursors.json` — see above). The in-flight-enrolment methods that take the unexported record type (`ClaimEnrolment`, `FindPending`, `DropPending`) are effectively package-internal and are NOT part of the embeddable surface. |
| `EnrolOptions`, `EnrolResult`, `SessionInfo`, `LogoutResult`, `LeaveResult` | Operation inputs and results. `LeaveResult` (added 2026-08-22, `AUTH-4`) is `client.Leave`'s result — see the `leave` JSON shape above; it is the server-notified counterpart to `LogoutResult`. |
| `SendOptions`, `BroadcastOptions`, `SendResult`, `AgentSummary`, `AgentList`, `ReadOptions`, `Batch`, `Message`, `WatchOptions`, `WatchStats` | Messaging inputs, results and the wire-faithful `Message`/`Batch` types. `Message.DedupeKey()` (`SIGN-9-FU-ORIGIN-DEDUPE`, 2026-11-16) returns the id the signature covers: `correlation_key` when set and different from `message_id`, otherwise `message_id`; embedders that deduplicate `Watch`/`Read` output must key on it. (`SIGN-9`, 2026-11-16) `Batch` gains `Quarantined []QuarantineNotice` (json `message_id`, `seq`, `from`, `sent_at`, `size`, `fingerprint`, `already_held`) and `QuarantinePruned []QuarantinePruned` (`sender`, `message_id`, `received_at`, `reason`); `WatchStats` gains `Rejected` and `Quarantined` counts. `SendResult.Skipped` (`omitempty`, added `CONV-DOCS-FU-DEPARTED-MEMBER`, 2026-10-02) is set only by a conversation send: the departed members it did not reach. |
| `Client.Inbox`, `InboxOptions`, `InboxResult`, `DefaultInboxLimit`, `MaxInboxLimit` | (`PLUGIN-1`, added 2026-11-02) The non-parking read behind `agent-busctl inbox`. `Client.Inbox` reads `GET /v1/messages` from the stored cursor, hands the result to `InboxOptions.Deliver`, and commits the cursor only after `Deliver` returns nil (at-least-once; never acks). `InboxOptions` has `Limit` (0 = `DefaultInboxLimit` = 64; max `MaxInboxLimit` = 256, equal to `MaxBatchLimit`), `Peek`, `Admit`, `Deliver`, `Exclusive` and (2026-11-16, `PLUGIN-75`) `PeekSeen func(InboxResult) []string`, which under `Peek` records the named delivered ids in the seen-set without moving the cursor. `InboxResult` has `Messages`, `Rejected`, `Quarantined`, `QuarantinePruned` (`SIGN-9`), `Duplicates`, `Unread`, `More`, `Cursor`, `Peek`, json-tagged as in the `inbox --json` table. See "`inbox`: output, cursor and seen-set contract". |
| `InboxOptions.ReleaseQuarantine`, `InboxResult.Released`, `InboxResult.QuarantineUnreleasable`, `InboxResult.ReleasePending`, `QuarantineStore.PutMessage`, `QuarantineUnreleasable`, `QuarantineUnreleasableNoSignature` | (`PLUGIN-58`, 2026-11-16) Release of held messages once the sender is pinned. `ReleaseQuarantine bool`: after the bus read, `Client.Inbox` verifies held version-2 messages of pinned senders with `verifyReceivedMessage` (the check `Read` applies) and returns the ones that pass in `Released` (`[]Message`, json `released`). It is refused (error) together with `Peek`. `Admit` is offered the released messages before the bus's messages. A held message is released only to an identity named in its signed recipient list `To`. `QuarantineUnreleasable` (json `quarantine_unreleasable`) is `[]QuarantineUnreleasable{Sender, MessageID, ReceivedAt, Reason}` with `Reason == QuarantineUnreleasableNoSignature` (`"no_signature_held"`): a version-1 file, held without its signature. `ReleasePending int` (json `release_pending`) counts held messages left for a later call by the limit. `QuarantineStore.PutMessage(Message)` writes a version-2 file (the message minus its body, as `envelope`); `Put(sender, id, body)` still writes version 1. A message that failed verification on release is in `Rejected`. Delivery is at most once by message id (see the `<identity-dir>/quarantine/` row). Decisions: `DECISIONS.md`, "2026-11-16 — PLUGIN-58". |
| `Client.SendToConversation`, `ConversationSendOptions`, `Client.ChangeConversationMembership`, `ChangeMembershipOptions`, `MembershipChangeResult` | (`CONV-SEND-BY-ID`, `CONV-MEMBER-CHANGE`) The two-step conversation send and membership-change calls, each driving the mint+send (or mint+change) handshake under one idempotency key. Both gained a `Skipped []string` field on their result (`omitempty`; `MembershipChangeResult.Skipped` additionally absent on a replay) and an automatic re-mint/re-sign/re-send(/change) retry, bounded at `maxMembershipChangedAttempts` = 3, on a `conversation_membership_changed` refusal (`CONV-DOCS-FU-DEPARTED-MEMBER`, 2026-10-02) — see "Conversations" below. |
| `Error`, `Kind` (+ the `Kind*` constants), `KindOf`, `ExitCode`, `ErrorPayload`, `NewErrorPayload`, the `Exit*` constants, `IsFatalUnavailable`, `IdempotencyKeyOf` | Errors and the exit-code contract. `Error.Code` / `ErrorPayload.Code` (`omitempty`, added `CONV-DOCS-FU-DEPARTED-MEMBER`, 2026-10-02) carry the bus's stable `code` reason, when it sent one — `ErrorCodeConversationNoDeliverableMembers` / `ErrorCodeConversationMembershipChanged` (`client/errorcode.go`) are the only two values today, pinned as literals mirroring `internal/httpapi`'s `Code*` constants under the same no-`internal/`-import rule. A hostile bus's `code` is bounded to `^[a-z0-9_]{1,64}$` before it is accepted; anything else decodes as `""`. |
| `SessionSigningContext`, `AgentNamePattern` | Pinned protocol constants |
| `MessageSigningContext` (`"agent-bus/msg-sig/1"`), `MessageSigningFormatVersion` (`1`), `BusIDPattern` | (2026-08-07) The message-signing constants, **pinned literals mirroring `internal/signing/canonical.go` byte-for-byte in behaviour** — `client/` may not import `internal/`, so the canonical encoder is duplicated in `client/canonical.go` under the same rule as `SessionSigningContext` and the route paths. **Divergence FAILS CLOSED**: a signature simply does not verify. |
| `KeyRing`, `DirKeyRing` (`NewDirKeyRing`, `MessagingKey`, `Trust`, `List`, `PinIfAbsent` (`PLUGIN-76`), `Remove`, `Tombstone`, `Tombstones`), `PinResult`, `PinOutcome` (`PinFirstContact` `first_contact`, `PinKeyChange` `key_change`, `PinReinstated` `reinstated`, `PinAlreadyPinned` `already_pinned`, `PinRefused` `refused`), `ErrPinConflict`, `Client.TrustPeerByFingerprint`, `PeerTrustResult`, `ParseMessagingKeyFingerprint`, `MessagingKeyFingerprintSize`, `TrustExitCode`, `ErrTrustFingerprintMismatch`, `ExitTrustFingerprintMismatch` (`PLUGIN-62`), `TrustedKey`, `TrustedKeysDirName`, `ErrNoTrustedKey`, `Config.KeyRing` | (2026-08-07) The local trust store. A `nil` `Config.KeyRing` means a `DirKeyRing` under `<identity-dir>/trusted-keys`; it is **not** a way to turn verification off — a `KeyRing` holding nothing means "this agent trusts nobody" and every message is unverifiable. Fail closed. |
| `RejectionReason` (+ `RejectedNoTrustedKey`, `RejectedMalformedKey`, `RejectedNoSignature`, `RejectedSignatureEncoded`, `RejectedSignatureLength`, `RejectedNotCanonical`, `RejectedSignatureInvalid`, `RejectedKeyChanged`, `RejectedNotAddressedToReader`), `RejectedMessage`, `Batch.Rejected` | (2026-08-07) The verification-failure vocabulary. **Declared, json-tagged and stable, and PRODUCED since `SIGN-9` (2026-11-16)**: `Client.Read` verifies, and `Batch.Rejected` holds a pinned sender's failures. (`PLUGIN-60`, 2026-11-16) `RejectedKeyChanged` (`key_changed`) replaces the original reason when the pinned sender's message failed and the bus-verified bundle holds a different key; `RejectedMessage` gains `pinned_fingerprint` and `attested_fingerprint` (`omitempty`, `key_changed` only), and the original check is kept in `detail`. `QuarantineNotice.Fingerprint` is the bus-attested key's fingerprint, with `FingerprintStatus` and `FingerprintError` as in `watch`. (`SIGN-9-FU-READ-RECIPIENT`, 2026-11-16) `RejectedNotAddressedToReader` (`not_addressed_to_reader`): `Client.Read` rejects a message whose `To` does not contain `cred.AgentID` byte for byte (shared helper `releaseAddressedTo`); if the credential cannot be resolved every addressed message is rejected; an empty `To` is unchanged; nothing disconnects; trust label `rejected`; a store warning is logged (`SIGN-9-FU-READ-RECIPIENT-WARN-CAP`, 2026-11-16: once per message id, at most 255 per `QuarantineStore` then one suppression line, on a budget separate from the 256 quarantine warnings) and `Detail` names the reader and at most 3 recipients plus a count. A sender with no pinned key is not rejected but quarantined (`Batch.Quarantined`) unless the message is not addressed to the reader; `RejectedNoTrustedKey` is used only when that body could not be quarantined (id refused, body over 64 KiB, store write failure, a different body already held under the id). The policy these encode: on failure the **cursor ADVANCES**, the **body is DISCARDED** and never handed to the caller, and the event is **recorded loudly** (message id, sender, which check failed). Fail-closed applies to the BODY, not the CURSOR — blocking the cursor would hand anyone who can inject one bad message a permanent DoS against that agent. |
| `MaxBodyBytes`, `MaxBatchLimit`, `DefaultBatchLimit`, `MaxPollTimeout`, `DefaultPollTimeout` | Protocol limits, pinned literals mirroring the server's own (see `client/messages.go`) |
| `TerminalSafe(s string, keepNewlines bool) string`, `IsBidiOrInvisible(r rune) bool`, `IsVariationSelector(r rune) bool`, `IsCombiningMark(r rune) bool` | (2026-08-08, `CLI-3-FU-SAFETEXT`; `IsVariationSelector` added 2026-10-02, `TUI-16-FU-VSANDDOCS`; `IsCombiningMark` added 2026-10-09, `TUI-29`) The terminal-output neutralisers, **newly exported** — see below |

`Identity` is the redacted public half and `Credential` is `Identity` plus the secret seed; the split
is structural, so no rendering path can marshal a private key by forgetting a redaction step.
`Credential.String()` redacts. `SessionInfo` has **no token field at all**, not even a `json:"-"` one.

**`TerminalSafe` and `IsBidiOrInvisible` — two functions, two jobs** (`CLI-3-FU-SAFETEXT`,
2026-08-08). Both are in `client/sanitize.go`, both are now part of the compatibility surface.

```go
func TerminalSafe(s string, keepNewlines bool) string
func IsBidiOrInvisible(r rune) bool
func IsVariationSelector(r rune) bool
func IsCombiningMark(r rune) bool
```

`TerminalSafe` **REWRITES**, which is right when something must be printed: every C0 control and
`DEL`, every **C1** control (`0x80`–`0x9f` — a lone `0x9b` is `CSI` on some terminals, so these are
as dangerous as `ESC [` and are not merely "high bytes"), and every codepoint `IsBidiOrInvisible`
covers (category `Cf`, `Zl`, `Zp`, or `Other_Default_Ignorable_Code_Point` — see below) becomes
a **space**; invalid UTF-8 becomes `U+FFFD`. It does **not** truncate — a bound belongs to the
caller, since a message body is legitimately long. Replacement rather than deletion is contract, not
taste: dropping a codepoint splices the text either side into one convincing token, turning
`adm\x1bin` into `admin`.

`IsBidiOrInvisible` is the **predicate**, so a caller can **DISQUALIFY** instead of rewrite. That is
the right move when a value is being handed to a consumer that will print it *later* — `watch`'s
NDJSON `text` field is omitted rather than rewritten on this test, because `jq -r .text` strips the
JSON escaping and pipes the result straight at a terminal, and a lossily-rewritten body would be
worse than no field at all. Its set is decided by Unicode general category, from the Go stdlib
`unicode` tables, not a hand-written range list: a rune is in it when `unicode.In(r, unicode.Cf,
unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point)` is true — every bidi/format
control (`Cf`), the two Unicode line/paragraph separators (`Zl`, `Zp`), and the remaining
default-ignorable codepoints that are not `Cf` (`Other_Default_Ignorable_Code_Point`). **None of
these is a control character**, so every ordinary control check misses all of them.

**(2026-10-02, `TUI-16`)** `IsBidiOrInvisible` (and therefore `TerminalSafe`'s bidi/invisible
handling) moved from a hand-written range list to the category-based `unicode.In` test now in
`client/sanitize.go`; the doc comment on `IsBidiOrInvisible` there is the authoritative, fully
enumerated statement of the set. Newly covered by the move: `U+2028`/`U+2029` (line/paragraph
separator), `U+061C` (Arabic letter mark), `U+FFF9`–`U+FFFB` (interlinear annotation controls),
`U+00AD` (soft hyphen), `U+2060`–`U+2064`, `U+206A`–`U+206F`, `U+180E`, the tag characters `U+E0001`
and `U+E0020`–`U+E007F`, the Hangul filler codepoints, and the reserved default-ignorable ranges.
Combining marks, ordinary Unicode spaces (`Zs`, including `U+00A0`), private-use codepoints (`Co`),
and unassigned codepoints outside the reserved default-ignorable ranges are not in this set.
`U+200D` (zero-width joiner) was already neutralised before this change and still is, so an emoji
ZWJ sequence renders as its component emoji separated by spaces rather than as the combined glyph
(unchanged by this task). `U+2028` and `U+2029` become a space even when `TerminalSafe` is called
with `keepNewlines=true` — they are not `'\n'`, and a caller that counts or indents lines by `'\n'`
only would otherwise see an extra visual line break it cannot account for.
Side effect: because `cmd/agent-busctl/watch.go`'s NDJSON `text`-field test calls
`client.IsBidiOrInvisible` directly, `agent-busctl watch --json` now omits `text` (falling back to
`body`-only) for any message body containing one of the newly covered codepoints, where it
previously would have included `text` unchanged.

**Variation selectors (`TUI-16-FU-VSANDDOCS`, 2026-10-02).** Variation selectors
(`U+180B`–`U+180D`, `U+FE00`–`U+FE0F`, `U+E0100`–`U+E01EF`; category `Mn`, not `Cf`, so
`IsBidiOrInvisible` never covered them) are **no longer unconditionally allowed through**.
`TerminalSafe` passes through exactly ONE variation selector, and only directly after a character
it just passed through unchanged — never after `'\n'`, a tab, a character it neutralised to a
space, `U+FFFD`, or another variation selector. Every other variation selector becomes a space.
Reason: one selector legitimately selects the glyph of the character before it (`U+FE0F` turns
`U+2764` into an emoji heart), but a RUN of them is still invisible on screen and can carry a
hidden payload (`U+E0100`–`U+E01EF` alone is 240 values). `IsVariationSelector(r rune) bool` is the
predicate (`unicode.Is(unicode.Variation_Selector, r)`), exported for the same embedding reason as
`IsBidiOrInvisible`. `cmd/agent-busctl/watch.go`'s NDJSON `text`-field test applies the same rule by
disqualifying rather than rewriting — see "When `text` is omitted" below and `AGENT_PROTOCOL.md`.

**The "character passed through unchanged" base also excludes a combining mark (`TUI-29`,
2026-10-09).** A nonspacing (`Mn`) or enclosing (`Me`) combining mark is passed through by
`TerminalSafe` like any other visible rune, but it does not count as a base for a variation selector
that follows it: a selector directly after a mark becomes a space, same as a selector after a
second selector. Reason: marks stack on one glyph, so an alternation of mark and selector repeated
after a single base character (e.g. a letter, then `U+0301` and `U+E0100` repeated N times) carries
roughly 8 bits per pair while every selector choice stays invisible — the same hidden-payload shape
the rule above already closes for a bare run of selectors, just reachable through marks instead. A
selector after a character that is itself not a mark, even if that character follows a mark (a
letter, `U+0301`, a second letter, `U+FE0F`), still qualifies — the base resets on the previous
rune, not on the whole run. `IsCombiningMark(r rune) bool` (`unicode.In(r, unicode.Mn, unicode.Me)`)
is the predicate, exported for the same embedding reason as `IsVariationSelector`; callers test
`IsVariationSelector` first; a variation selector is itself `Mn`, so the two predicates are not
mutually exclusive without that ordering. `cmd/agent-busctl/watch.go`'s NDJSON `text`-field test
applies the same rule — see "When `text` is omitted" below and `AGENT_PROTOCOL.md`. A keycap
sequence (digit + `U+FE0F` + `U+20E3`, the enclosing-mark keycap) is unaffected: the selector there
follows the digit, not a mark, so `text` still passes it through.

`keepNewlines` is for a message **BODY**, where a newline is content. It must **never** be set for an
id, a timestamp or an error detail, where a line break is an attempt to forge a second line of
output — and a caller that keeps newlines takes on the job of making a continuation line
unmistakable (`cmd/agent-busctl` indents them, so a multi-line body cannot read as several messages).

They are exported because invariant 7's third audience — an agent EMBEDDING this package — needs
exactly this when rendering another agent's message body, and its only alternatives were reaching
into the package (impossible) or writing a second copy. `cmd/agent-busctl` had written that second
copy; this change **deleted it**. A security-relevant neutraliser that exists twice decays silently:
the two agreed the day they were written, and nothing would have failed on the day they stopped.
None of this applies to `--json` output, where `encoding/json` already escapes every byte below
`0x20`.

**The 503 split.** A `503` with a `Retry-After` header is a transient capacity refusal and is retried
with jittered backoff (`Watch`, and the transport's own retry loop, both honour it). A `503` with
**no** `Retry-After` means the bus's write path cannot durably accept messages at all — not
transient — and is **not** retried: it stops a `Watch` outright and is reported through
`client.IsFatalUnavailable`, which every long-running caller (a supervisor, a `watch`) must check and
stop on rather than back off forever, or an operator-visible fault becomes a silent one.

**`IsFatalUnavailable` now reports TWO conditions, not one** (`CLI-3-FU-HASHVERIFY`, 2026-08-08).
Read it as "fatal, bus-side"; the NAME is narrower than the condition and is kept unchanged for
compatibility. Both conditions are `KindServer`, so both are exit `6`, and both must stop a loop:

| Condition | Why retrying cannot help |
| --- | --- |
| A `503` with **no** `Retry-After` (`hub.ErrNotDurable` / `hub.ErrPoisoned`) | Every capacity refusal on every route carries the header, so its absence is the bus stating this is not transient — invariant 4, refusing rather than acknowledging what it cannot make durable. |
| A message whose body disagrees with the `size` or `content_sha256` beside it (`verifyMessageBody`) | A retry re-reads the same cursor and gets the same damaged message. |

The bit is unexported and read only through this function, deliberately: `Kind` is a **closed**
vocabulary a caller branches on and the CLI maps to an exit code, so this stays `KindServer` to
everything that switches on `Kind`, with one extra bit for the two places that must not loop on it —
the transport's retry loop and a long-running watch. `watchShouldRetry` therefore checks
`IsFatalUnavailable` **first and separately**, before its `KindNetwork, KindServer` retry branch,
which would otherwise sweep both conditions straight back into retrying.

---

## Env vars

| Var | Consumed by | Meaning |
| --- | --- | --- |
| `AGENT_BUS_URL` | `agent-busctl` | Bus base URL (`--bus`) |
| `AGENT_BUS_IDENTITY` | `agent-busctl` | Credential store directory (`--identity`). With `--project-scope`, a non-empty value must name the scope's own store; a different directory is exit `2` (`PLUGIN-11`) |
| `AGENT_BUS_AGENT_ID` | `agent-busctl` | Act as this stored identity (`--as`) |
| `AGENT_BUS_TIMEOUT` | `agent-busctl` | Per-operation timeout (`--timeout`) |
| `AGENT_BUS_PERSIST_SESSION` | `agent-busctl` | Cache the session token on disk (`--persist-session`). **Closed set**: `1`/`true`/`yes`/`on` enable; everything else, including `0` and `false` and any unrecognised value, leaves it off. It is deliberately NOT "non-empty means true" — an operator setting `=0` to DISABLE it must not thereby enable writing a bearer token to disk. |
| `AGENT_BUS_FINGERPRINT` | `agent-busctl` | The bus certificate to accept, 64 lowercase hex (`--bus-fingerprint`). Surrounding whitespace is trimmed, as for `AGENT_BUS_TIMEOUT`; nothing else about the value is repaired. **Not a secret** — a certificate fingerprint is published in the bus's startup log and derivable from any handshake — so an env var is a fit carrier for it, unlike a key. |
| `COLUMNS` | `agent-busctl agents` | (2026-08-08) Terminal width budget for the human-readable roster table. **The only env var here that is not `AGENT_BUS_`-prefixed**, because it is not ours — it is the conventional one, read rather than defined. See below. |
| `AGENT_BUS_OPERATOR_URL` | `agent-bus operator whoami` | (`INVMINT-10`, 2026-10-04) Fallback for `-bus-url`; a flag, when given, wins. |
| `AGENT_BUS_OPERATOR_FINGERPRINT` | `agent-bus operator whoami` | Fallback for `-bus-fingerprint`, **comma-separated**, at most two (`client.MaxBusPins`) — one per certificate during a rotation. |
| `AGENT_BUS_OPERATOR_ID` | `agent-bus operator whoami` | Fallback for `-operator-id`. |
| `AGENT_BUS_OPERATOR_IDENTITY_DIR` | `agent-bus operator whoami` | Fallback for `-identity-dir`. |

**`COLUMNS` — `agent-busctl agents` only, and `--json` is unaffected.** When the table would not fit
the budget, `agents` drops a **COLUMN** (`ENROLLED` first, then `BUS`, which is only the id's own
prefix restated) rather than cutting an id — a truncated fully-qualified id is not a thing a reader
can act on.

The contract, which is deliberately dull:

- The budget is `$COLUMNS`, falling back to **100** (`maxAgentTableWidth`) when it is unset.
- **The fallback is the common case, not a consolation prize.** `COLUMNS` is usually unset in a
  non-interactive shell — which is exactly when the output is piped into something that does not care
  about width, and exactly when an agent is reading it. "Unset" therefore behaves precisely as it did
  before this existed.
- **A value that is not a positive integer is NOT BELIEVED** and falls back to 100. `COLUMNS` is
  ordinary environment, so `0`, `-1`, `""` and `wide` are all reachable, and each would otherwise
  collapse the table to its narrowest form for a reason invisible to the reader. There is
  deliberately **no upper clamp**: an implausibly large value only ever means "never drop a column".
- It is read from the environment, not probed. An `ioctl(TIOCGWINSZ)` would give a sharper answer
  than a table that only ever drops two columns needs, at the cost of a dependency or per-platform
  `unsafe`/`syscall` plumbing (invariant 8, stdlib first).

**Correction, `INVMINT-10` (2026-10-04):** this used to read "`cmd/agent-bus` still reads no
environment variables; every server knob is a flag." That is now false for the four
`AGENT_BUS_OPERATOR_*` vars above — struck rather than silently removed. The narrower claim still
holds: no flag that **starts the bus** (`-listen`, `-data-dir`, every flag `agent-bus` with no
subcommand takes) has an env fallback, and none of the four new vars configures the server — they
are consumed only by the ONLINE operator subcommand `agent-bus operator whoami`, which dials OUT to
an already-running bus the same way `agent-busctl` does, and are deliberately a separate namespace
from `agent-busctl`'s `AGENT_BUS_URL`/`AGENT_BUS_FINGERPRINT`/`AGENT_BUS_IDENTITY` so an operator and
an agent credential on the same machine cannot be picked up by the wrong command.
(`scripts/bus-serve.sh` has its own `AGENT_BUS_RUN_DIR` / `AGENT_BUS_DATA_DIR` / `AGENT_BUS_LISTEN`
/ `AGENT_BUS_LOG_LEVEL` / `AGENT_BUS_POLL_TIMEOUT` / `AGENT_BUS_LIVENESS_THRESHOLD` (`LIVE-18`,
2026-10-02) — those are the wrapper's, not the binary's, and are documented in
`CONTRACTS-AGENT.md`.)

**Amendment 2026-09-22, same task — why exit `8` on the fifth fact is FINAL.** Not because every
upstream 409 is provably permanent, but because no bus can separate a 409's causes without disclosing
whether the origin holds a row for that recipient. A small operator-recoverable minority (an upstream
mid-re-peering; a build with no back-propagation seam) is swept into the same final answer as an
accepted cost — recorded in `DECISIONS.md`, 2026-09-22. The client-visible contract is unaffected:
exit `8` means stop, and escalation to the bus operators is the remedy when the outcome mattered.

## Trust store: a pin must be a regular file (2026-12-04, `PLUGIN-56-FU-MESSAGINGKEY-REGULAR`)

`client.DirKeyRing.MessagingKey` (used by `trust show`, `trust list`, message verification) and the
pin reads behind `PinIfAbsent` and `Remove` now read a `trusted-keys/<agent-id>.pub` only when it
is a regular file of at most 4 KiB. A symlink is still followed, so a pin symlinked to a regular file
still works. A pin that is, or links to, a FIFO, device, socket or directory is refused without being
read: `MessagingKey` returns an error naming the agent id and the file kind (it does not wrap
`client.ErrNoTrustedKey`; a missing pin still does), `trust list` shows the entry with an empty key,
and verification treats it as a damaged pin. The file is checked with a path stat, then opened
`O_RDONLY|O_NONBLOCK|O_NOCTTY` and checked again on the open descriptor, and read through a
4 KiB + 1 limit. No exit code, flag or on-disk format changed.
## `agent-busctl adopt` (`PLUGIN-86`, 2026-12-04)

`agent-busctl adopt --from <store-dir> --project-scope <project-dir> [--as <agent-id>] [--json]`.
Source: `cmd/agent-busctl/adopt.go`, `client/adopt.go` (`client.Adopt(from, to, agentID string)
(AdoptResult, []string, error)`). Purely local: no bus request. Never prompts.

- Copies ONE enrolled identity from the credential store directory `--from` into the store that
  `--project-scope` selects (`client.ProjectScopeDir`). `--project-scope` is required; `--identity`
  is refused with it (exit `2`, as for every command). `--as` (flag only) chooses the identity when
  the source holds several.
- Writes a new `identities.json` holding only that credential, selected as current. The bus
  certificate pins (`bus_fingerprints`) and the bus signing key move with it. Also copies, when
  present: `client-tls/`, `trusted-keys/` (with `.removed/`), `sender-policy.json`, `cursors.json`,
  `inbox-seen.json`, `quarantine/`. Every other top-level entry is skipped and listed in `skipped`
  (lock files, temp files, `session-*.json`, `session-claim.json`, `wake-budget.json`, operator files,
  `projects/`). Below the top level, every dot-name except `trusted-keys/.removed` is skipped and
  listed by store-relative path (`.tmp-*`, `.removing-*`, `.trust.lock`). The source is read without
  its locks: no file is torn (all are written by rename), but a concurrent write can leave a mixed
  snapshot. An existing identical target file with a looser mode is set to `0600` with a warning. Files are written `0600` and directories `0700`, each through a temp file, fsync and
  rename; `identities.json` is written last, under the target store's lock. The source is never
  written.
- A re-run after an interrupted adopt completes it: a target file with the same bytes as its source
  counts as copied.
- `--json`: `{"ok":true,"identity":{<public Identity fields>},"from","store_dir","copied":[...],"skipped":[...],"source_kept":true}`.
  `copied` holds store-relative paths with `identities.json` last. No field holds key material.
  Warnings (a source directory or credential file readable by other users) go to stderr.
- Exit `0` adopted. Exit `2`: no `--from`, no `--project-scope`, a positional argument, the source
  is missing, a symlink, or not a directory, the source is the target store, or the source holds
  several identities and `--as` is not given. Exit `3`: the source holds no identity (or not the
  `--as` one), its `identities.json` is not a regular file, the source tree holds a symlink, a
  special file, a file over 16 MiB, more than 10000 entries or nesting deeper than 4; the target
  store already holds an identity or a pending enrolment, or a file adopt would replace with
  different content. Every refusal writes nothing to the target (the target directory itself may be
  created).
- The plugin store guard denies a model-run `adopt` with `--from` (see the deny list above).

## `--project-scope` against a different `AGENT_BUS_IDENTITY`: how each entry point reports it (`PLUGIN-85`, 2026-12-04)

The refusal is unchanged: `--project-scope` with `AGENT_BUS_IDENTITY` set (non-blank) to a different
store is a usage error, exit `2`, and neither store is used. `--identity` with `--project-scope` is a
separate refusal and is not reported this way.

- **Plain commands.** Error text: `AGENT_BUS_IDENTITY names a different store than --project-scope selects`
  (path-free, PLUGIN-107). Remedy: remove `AGENT_BUS_IDENTITY` from the `env` block of the
  project's Claude Code settings (`.claude/settings.local.json` or `.claude/settings.json`) or unset
  it and restart the session; or the user runs `agent-busctl adopt --from <that-store>
  --project-scope <project-dir>` in a terminal where the variable is not set, then removes it; or
  drop `--project-scope`.
- **`inbox --hook-context SessionStart`.** Exit `0`. Stdout: one hook JSON object with
  `systemMessage` (`agent-bus: not delivering messages in this session. AGENT_BUS_IDENTITY names a
  different store …` plus the remedy) and `hookSpecificOutput.additionalContext` for the model.
  Neither contains a path. Nothing is read; no store directory is created.
- **`inbox --hook-context UserPromptSubmit|Stop`.** Exit `0`. Stdout empty. One stderr line with no
  path.
- **`watch --signal`.** Exit `2`. Stdout empty. Stderr exactly one line, `agent-busctl watch: not
  watching: AGENT_BUS_IDENTITY names a different store … .`, with no path. No wait, no retry. With
  `--json` the standard JSON error object is written to stdout instead (unchanged).
- Tests: `cmd/agent-busctl/identityconflict_plugin85_test.go` (`TestPlugin85*`).

### 2026-12-04 PLUGIN-107: plain identity-conflict refusal text

Supersedes the PLUGIN-85 line "Error text unchanged" above for this refusal. The message is now
`AGENT_BUS_IDENTITY names a different store than --project-scope selects` with no path and no variable value, in
text and `--json` output. Exit 2, kind `usage`, and the remedy are unchanged.
## `agent-busctl enrol`: one identity per bus per store (`PLUGIN-100`, 2026-12-04)

No new flags or env vars. Contract changes:

- **Local refusal, exit `2` (`KindUsage`).** A FRESH enrolment (`client.Enrol` with Save, or the CLI) is
  refused before any request, with nothing written and the invite unused, when the store already holds
  an identity on the target bus. Same bus: if the stored identity has pinned fingerprints, a shared
  fingerprint (matches the same bus at another address; does not match a bus replaced at the same
  address with a new certificate); if it has no stored pins, the canonical bus URL. It applies only on
  pinned (https) connections; a plaintext loopback bus is not refused. A local replay or a resume
  (`--idempotency-key` with a pending record) is never refused. Remedy text: enrol from another project
  directory or store (`--identity <dir>`), or `agent-busctl use <id>`, or `agent-busctl logout <id>` if
  the bus is gone.
- **409 "this client certificate is already bound to an agent" (exit `7`).** The pending enrolment
  record for that (idempotency key, bus URL) is removed, and the remedy says nothing was applied and the
  invite was not spent, only when ALL of: the attempt was fresh (not resumed), exactly one round trip
  was sent under the key, and the connection was pinned. Otherwise the material is kept and the remedy
  says so. Stored credentials, the current selection and the client-tls directory are never removed.
  The remedy names the one-identity-per-bus cause; it no longer says an idempotency key was reused.
- The 409 is matched on the bus's error text because the bus sends no machine-readable code for it. If
  the text changes, the match fails and the material is kept.
- Code: `client/enrol.go`, `client/store.go`; `client/transport.go` `request.sent` (optional `*int`
  counting round trips `do()` starts; nil for other requests). Tests: `client/enrol_samebus_test.go`,
  `tests/plugin/joinoneidentity_test.go`.

### 2026-12-04 PLUGIN-110: path-free --project-scope refusals

`resolveProjectDir` (`client/projectscope.go`) refusals no longer contain the `--project-scope` argument:
`cannot make the --project-scope directory absolute`, `the --project-scope directory cannot be resolved`,
`cannot stat the --project-scope directory`, `the --project-scope path is not a directory`. The empty-argument
text `--project-scope needs a directory` is unchanged. Exit 2, kind `usage`, op `project-scope`, remedies and the
wrapped fs cause (`errors.Is(err, fs.ErrNotExist)`) are unchanged; `client.Error.Error()` renders only Op and
Message, so the cause is not printed. A whitespace-only identity-directory variable is refused with
`no credential store directory` (path-free, tested). `OpenStore` errors and store Warnings still embed the
store directory; tracked as a follow-up.
- Tests: `client/projectscope_plugin110_test.go`, `cmd/agent-busctl/projectscope_plugin110_test.go`
  (`TestPlugin110*`).

### `inbox --message` scan budget and `Client.FindMessage` (PLUGIN-103, 2026-12-04)

Supplements the "`inbox --message`" section above (PLUGIN-84); that section is unchanged. The scan
moved from `cmd/agent-busctl/inbox_message.go` into the exported client method
`client/findmessage.go`:

```go
func (c *Client) FindMessage(ctx context.Context, id string) (FoundMessage, error)

type FoundMessage struct {
    Message                          *Message
    Quarantined, Rejected, Truncated bool
}

const FindMessageMaxReads = 32
```

- **Budget.** Before this change the CLI made up to 64 `Client.Read` calls (two scans of at most 32
  reads of 256 messages each: from the stored cursor, then from the start of the retained window).
  Each `Read` had its own sender-key-check budget (at most 8 key-bundle fetches, 5s), so one run could
  make up to 512 bundle fetches (security LOW-1 on 4897a3b). Now all `Read` calls of both scans share
  ONE budget (`withSharedSenderKeyChecks`, the same mechanism as `Client.Inbox`, PLUGIN-60-FU-INBOX-BUDGET):
  at most 8 bundle fetches, 5s in total and half the caller's remaining deadline, and one per-sender
  cache, for the whole call.
- **Side effects.** `FindMessage` moves no cursor, does not read or write the seen list, never acks and
  never releases a message from the quarantine. As with any `Read`, a message from a new sender may be
  held in the quarantine.
- **Cursor fallback.** If the stored cursor cannot be read (including a credential whose bus id
  contradicts its agent id), `FindMessage` scans from the start of the retained window only.
- **CLI surface unchanged.** Output, exit codes, the `--wake-read` gate, `--part` paging and hints are
  the same as before. `AGENT_PROTOCOL.md` is not affected.
### 2026-12-04 Store-open errors and warnings are path-free (task a484af39)

`client.OpenStore` (`client/store.go`) errors and warnings no longer contain the store directory or a path
under it: `cannot create the credential store directory`, `cannot stat the credential store directory`,
`the credential store path exists and is not a directory`, `the credential store directory is mode M and
could not be tightened to 0700`, `the credential file <fixed name> is mode M and could not be tightened to
0600`. The chmod remedies name the directory by its source (`--identity`, else the identity-directory
variable, else the default store). The two tightening warnings keep their wording without the path. Exit 3,
kind `config`, op `store` and the wrapped fs cause are unchanged. The text is the same in human, `--json` and
hook output.
- Tests: `client/store_open_pathfree_test.go` (`TestStoreOpen*`).

## SessionStart version note uses `compat_version` (`PLUGIN-108`, 2026-12-04)

Supersedes the version-note sentence in the PLUGIN-91 `SessionStart` row of the hook table. The note after
the "Bus version X, client version Y." line is chosen by `sessionStartSkewNote` (`cmd/agent-busctl/inbox.go`)
from `/v1/info`'s `compat_version`:

| bus `compat_version` | builds | note (in `additionalContext`, and in `systemMessage`, which is then sent) |
|---|---|---|
| present, differs from `client.CompatVersion` | any | `WARNING: the bus speaks client-API compatibility version B and this client speaks version C; requests may fail until the older side is rebuilt.` |
| present, equal | differ | none; no `systemMessage` on account of versions. The version line still names both builds. |
| absent (bus built before PLUGIN-108) | differ | `(different builds; informational unless something fails)` (PLUGIN-91, unchanged) |
| absent, or `/v1/info` failed | same, or bus version unknown, or client `unversioned` | none |

`agent-busctl status --json` now includes `info.compat_version` when the bus sends it (it is omitted against
an older bus). The human `status` output is unchanged.

### 2026-12-04 Cursor, seen-set, quarantine and client TLS texts are path-free (task e73b6c0d)

Follow-up to a484af39. These texts no longer contain the store directory or a path under it, in human, `--json`
and hook output and in Store warnings: the cursor-clear warning after enrol, the `cursors.json` warnings
(unreadable, not JSON, wrong version, dropped and collapsed records), the `inbox-seen.json` warnings and the
"could not record ... message ids" warnings, every quarantine warning and error (entries are named relative to the
store, e.g. `quarantine/<sender>/<id>.json`), and every client TLS error and warning (files are named `cert.pem` /
`key.pem` in "the client-tls directory in" the store, named by its source as for store-open). A filesystem cause
shown in parentheses keeps the operation and system error only, e.g. `cursor store: open: permission denied`;
the wrapping error's message is dropped with the path. Exit codes, kinds, ops, `ErrClientCertIncomplete` and
wrapped causes are unchanged. `agent-busctl adopt` keeps the `--from` and `--project-scope` store paths in its
messages (user-run; see DECISIONS.md).

**Exception (still names paths, follow-up).** Errors produced by the shared store write and lock code in
`client/store.go` (`saveJSON`, `lockFile`, and `load` of the credential file) are not covered. Quarantine Put,
Prune, List and Release, cursor writes and seen-set writes return them unchanged, so a `--json` error from a
failed write or lock can still name the store directory or a file in it. Inside the warnings above, such an error
is shown through the cause rendering, which removes the path when it wraps a filesystem error; the lock timeout
("timed out waiting for ...") has no filesystem cause and still names the lock path there too. Pin and keyring
errors in the "the pinned key cannot be used" quarantine warning were not audited.

- Tests: `client/store_paths_pathfree_test.go` (`TestStorePaths*`), `client/pathfree_test.go`.

### 2026-12-04 Store load, parse, save and lock texts are path-free (PLUGIN-126)

Closes the "Exception (still names paths, follow-up)" paragraph above for `client/store.go`. No `load`, `parse`,
`saveJSON` or `lockFile` message names the store directory or a path under it. `storeDirWhere` is "the credential
store directory (the --identity directory, else the one the identity-directory variable names, else the default
store)". `<store file>` below is the fixed store file name (`storeFileName` in `client/store.go`).

| Source | Text |
|---|---|
| `load` | "cannot read the credential store <store file> in <storeDirWhere>" |
| `parse` | "the credential store <store file> is not valid JSON"; "... is format version N, but this build understands version M" |
| `saveJSON` | "cannot create a temporary file for <what> in <storeDirWhere>"; "cannot replace <what> (<file name> in <storeDirWhere>)" |
| `lockFile` | "cannot write <lock what> (<lock file name>)"; "cannot create <lock what> (<lock file name>)"; "timed out waiting for <lock what> (<lock file name>)" |

The lock timeout remedy is "... retry, or remove <lock file name> if no other process is running". `parse` and
`lockFile` carry no directory phrase (see `DECISIONS.md`, PLUGIN-126). The lock timeout has no filesystem cause, so
`causeText` now shows it without a path in the inbox and quarantine warnings. Exit codes, kinds, ops, sentinels
(`ErrInboxBusy` and others) and wrapped causes are unchanged.

Remaining gaps: the comment above `causeText` in `client/pathfree.go` still describes the old behaviour
(follow-up). The "the pinned key cannot be used" keyring path is handled by PLUGIN-127.

- Test: `client/store_loadsavelock_pathfree_test.go` (`TestStoreLoadSaveLockPathFree`, 7 subtests).

## PLUGIN-130 (2026-12-04): DirKeyRing error texts name no path

`DirKeyRing` error texts reach CLI `--json` through `Error()`. They no longer name a path. Two phrases replace the
directory path:

- `trustDirWhere` = "the trust store directory (by default trusted-keys in <storeDirWhere>)". "By default" is
  there because a ring built by `NewDirKeyRing` on another directory is not under the credential store.
- `trustTombstoneDirWhere` = "the trust store tombstone directory (.removed in <trustDirWhere>)".

| Source | Text |
|---|---|
| `MessagingKey` read error | "cannot read the trusted messaging key for <peer id>: <op>: <system error>" |
| `Trust`, `PinIfAbsent` | "cannot create <trustDirWhere>" |
| `List`, `CaseVariants` | "cannot read <trustDirWhere>" |
| `Tombstones`, `CaseVariants` | "cannot read <trustTombstoneDirWhere>" |
| `Remove` | "... was moved aside to .removing-<hex> in <trustDirWhere> but its tombstone could not be written"; "... was moved aside but could not be deleted: .removing-<hex> in <trustDirWhere>" |

The `MessagingKey` cause is rendered through `causeText`, so the system error carries no path. The error still
wraps the `*fs.PathError` (`Unwrap`), and `ErrNotExist` still maps to `ErrNoTrustedKey` first. It is not a
`*client.Error`, so its kind is still "internal" and the exit code is unchanged. The tombstone-directory "is not a
directory" cause also names no path. Exit codes, kinds and ops are unchanged.

This closes the "Remaining gaps" mention of the keyring path in the PLUGIN-126 section above and the matching
"Not yet covered" mention in `AGENT_PROTOCOL.md` (the PLUGIN-127 pinned-key case).

## PLUGIN-131 (2026-12-04): saveJSON temp-file create text names the file

The `saveJSON` temp-file create text is now "cannot create a temporary file for <what> beside <file name> in
<storeDirWhere>". `<file name>` is relative to the store directory and can be a subdirectory path, such as
`quarantine/<sender>/<message id>.json`. This supersedes the row "cannot create a temporary file for <what> in
<storeDirWhere>" in the PLUGIN-126 section above, which was inaccurate for quarantined messages. Kind, op, exit code
and cause are unchanged.

## PLUGIN-129 (2026-12-04): causeText comment matches PLUGIN-126

The comment above `causeText` in `client/pathfree.go` now describes the PLUGIN-126 behaviour: the `client/store.go`
messages name no path, `causeText` still drops an `*Error` Message when the cause is a filesystem error, and the lock
timeout names the lock by file name only. This closes the follow-up in the PLUGIN-126 section above ("the comment
above `causeText` ... still describes the old behaviour"). Comment only; no behaviour change.

## 2026-12-12: `--project-scope` implies `--persist-session` (task 8cf8d221)

`cliEnv.client()` in `cmd/agent-busctl/root.go` now sets `cfg.PersistSession = e.g.persistSession || e.g.projectScope.set`.
With `--project-scope <dir>` the session token is cached in the project store
(`session-<fully-qualified-agent-id>.json`, `0600`, see "Persisted sessions" above) and reused by the next process.
This is the same store `inbox --hook-context` already persists to. Unchanged: `--identity`, `AGENT_BUS_IDENTITY` and the
default store keep the opt-in default (`--persist-session` / `AGENT_BUS_PERSIST_SESSION`). Under `--project-scope`,
`AGENT_BUS_PERSIST_SESSION=0` does not turn persistence off. The `--project-scope` help text says so.

Reason: on 2026-12-12 a session enrolled mid-session; the plugin's SessionStart `env.sh` had run with no identity and
exported neither `AGENT_BUS_IDENTITY` nor `AGENT_BUS_PERSIST_SESSION`. Every later `--project-scope` call handshook
afresh, and a 27-call `inbox --wake-read --message` loop reached the 32-session per-agent cap (503). Measured with
persistence on: 20 calls of `inbox --wake-read --message` opened 1 session; `inbox --wake-read`, `inbox --message`,
`whoami` and `agents` also reuse it. Test: `cmd/agent-busctl/projectscope_session_test.go`.
## Error code `agent_session_limit`, exit 7 (AUTH-1-FU-ACTIVECAP-RETRYAFTER, 2026-12-12)

When `POST /v1/session/complete` answers 429 with `code` `agent_session_limit` (this identity already holds
its per-agent maximum, 32, of active sessions), every `agent-busctl` subcommand that opens a session fails
with kind `rejected`, exit **`7`** (`client.ExitRejected`), and the `--json` failure object carries
`"code":"agent_session_limit"` and `"status":429`. No new exit code was added: an agent tells this refusal
apart from other exit-7 refusals by `code`. (Exit code 18 was reserved in `agentbusctl-exit-code` for this
and then not used; see `DECISIONS.md` 2026-12-12.) The transport retry loop, the `watch` loop and the
`authorizedRequest` re-handshake all leave this error alone. It clears when the identity's oldest session
expires.

A 429 without `code` `agent_session_limit` (the per-source auth rate limit, `rate limit exceeded`) is still
kind `server`, exit `6`, and is retried.

`--json` failure object (from the e2e test `tests/e2e/sessioncap_e2e_test.go`):

```json
{"ok":false,"error":"session complete: the bus refused a new session for this identity: this agent holds 32 active sessions, its per-agent limit of 32; its oldest session expires in 3599 seconds (at 2026-12-12T12:23:30Z)","kind":"rejected","remedy":"this is THIS identity's own count of active sessions, not a bus outage; it clears when this identity's oldest session expires, in about 60 minutes (at 12:23:30 UTC). Do not retry in a loop: each attempt opens another pending session and is refused the same way. Set AGENT_BUS_PERSIST_SESSION=1 (or --persist-session) so each agent-busctl call reuses one session instead of opening a new one. An operator can clear this identity's sessions at once with `agent-bus operator agent clear-sessions -id <agent-id>`","status":429,"exit_code":7,"code":"agent_session_limit"}
```

`code` is `agent_session_limit`; `status` is 429. The global-cap 503 still reports kind `server`, exit 6.
