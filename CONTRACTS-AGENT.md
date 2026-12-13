# Contracts: the agent-facing surface and repo tooling scripts

Split out of `CONTRACTS.md` (2026-08-02) — see that file for the index of all contract planes and
the rest of the surface (CLI/env, HTTP, on-disk). This is a pure content move: everything below this
header is unchanged from the prior single-file `CONTRACTS.md`, verbatim.

## Agent-facing surface (`cmd/agent-busctl`, `scripts/bus-serve.sh`) and `AGENT_PROTOCOL.md`

**The paragraph that stood here — "No wrapper is due this wave … `AGENT_PROTOCOL.md` does not exist
in the repo" — is FALSE and is corrected below.** It described the CORE wave, when the only routes
were `/healthz` and `/v1/info`.

**The agent-facing surface is `cmd/agent-busctl`, not `scripts/bus-*.sh`.** Invariant 7 was amended on
2026-08-02 (`DECISIONS.md`, "The Go CLI replaces the shell wrappers"): a Go CLI over the importable
`github.com/dodgymike/agent-bus/client` package satisfies the invariant in the wrappers' place, and
serves a third audience the wrappers never could — an agent that EMBEDS the client. `AGENT_PROTOCOL.md`
exists and is the usage doc; `CONTRACTS-CLI.md` is the exact flag/JSON/exit-code reference.

**`cmd/agent-bus-tui` (`TUI-3`, 2026-10-01) is NOT agent-facing.** It is a separate binary, the
interactive terminal UI for a person, and an agent must never run it — it would block waiting on a
terminal. `agent-busctl`'s never-prompt guarantee is enforced by `TestBusctlNeverPrompts`
(`cmd/agent-busctl/noprompt_guard_test.go`); the boundary that keeps the TUI off the server's wire
protocol and onto the `client` package only is enforced by `TestTUIUsesClientPackageOnly`
(`cmd/agent-bus-tui/guard_test.go`).

`scripts/` holds exactly six files (count corrected 2026-08-14: it said three, while `git ls-files
scripts/` lists six), and only one of them is agent-facing:

| Script | Agent-facing? | Purpose |
|---|---|---|
| `scripts/bus-serve.sh` | yes | Start/stop/status the SERVER for a session. The only surviving `bus-*.sh`. |
| `scripts/spec-cloud.sh` | no | Authed `curl` shim for the Spec Server (task state) |
| `scripts/proof-check.sh` | no | Runs a task's `proof_cmd` and refuses to call it a pass unless it demonstrated something |
| `scripts/proof-check_test.sh` | no | Guard test for `proof-check.sh` — pins the caller-cwd resolution fix (`535876c`) |
| `scripts/gen-spec-mirror.sh` | no | Regenerates the backlog mirror: `SPEC.md` (epic index) **and** the `SPEC/` tree. The ONLY supported way to write either. |
| `scripts/fed-smoke.sh` | no | Three-bus federation smoke test (RELAY-25). Every compiled surface it depends on has since landed, so it now PASSES (`verdict=PASS`); it still aborts loudly the moment a step it needs is missing, but none is missing today. Also the mixed-version rollout VERIFIER — `FED_SMOKE_SERVE_A/_B/_C` run each bus on a DIFFERENT build (RELAY-51). See its subsection below. |

### `scripts/bus-serve.sh` — the health probe is now https, and verified (`MTLS-LISTENER`/`MTLS-VERIFY`, 2026-08-07)

The bus serves TLS and ONLY TLS (invariant 11 — see `CONTRACTS-HTTP.md`'s "## Transport" and
`CONTRACTS-CLI.md`'s TLS paragraph). `bus-serve.sh`'s own probe had to move in the **same commit**, or
`start`/`status` would report a healthy bus as failed and every other task's server-startup proof would
break with it.

- `HEALTH_URL` is now `https://<probe-addr>/healthz`, probed with
  `curl -fsS --cacert "$DATA_DIR/bus-tls.crt"` — **`--cacert`, never `-k`**. The self-signed
  certificate the bus writes into its own data directory IS the trust anchor (there is no CA and no
  trust-on-first-use), so pointing `curl` at that exact file is a full verification against exactly one
  certificate, including the hostname (SANs) and the validity period.
- A new `probe_addr` helper rewrites a wildcard `AGENT_BUS_LISTEN` (`:8080`, `0.0.0.0:8080`,
  `[::]:8080`) to loopback before building `HEALTH_URL` — the old `http://` probe built the unusable
  URL `http://:8080/healthz` in that case, because the certificate deliberately does not name a
  wildcard bind.
- On success, `start` additionally prints: the `https://host:port` URL, the certificate path, the
  **certificate fingerprint** computed from the certificate file, and the invite-form next steps.
  Enrolment is invite-only (invariant 3), so it does NOT print a bare
  `agent-busctl enrol --bus … --bus-fingerprint …` line (that form gets a 403). It prints
  `agent-busctl enrol --invite-file <path> --name <name>` for an agent that already has an invite, and for
  one that needs an invite: `scripts/bus-serve.sh stop`, then
  `( umask 077; agent-bus invite mint -data-dir <dir> -bus-address <url> -ttl 1h -json > invite.json )`
  (minting takes the data dir's exclusive lock, so the bus must be stopped; the umask creates the file owner-only),
  `scripts/bus-serve.sh start`, then `agent-busctl enrol --invite-file invite.json --name <name>`. The
  invite blob carries the certificate fingerprint. Pinned by `scripts/bus-serve-start-output_test.sh`
  (task `1d45301f-2826-4cb4-82b9-9ee3c9f20907`, 2026-12-04).
- Exit codes are **unchanged**: `start` 0/1/2, `status` 0/1/3, `stop` 0/2. A bus that refuses to start
  over unusable certificate material (it never falls back to plaintext) still surfaces as `start`
  exiting `1` with the log named in the failure message.

**The container-internal probe is a different command, not this script.** `Dockerfile`'s `HEALTHCHECK`
and `docker-compose.yml`'s `healthcheck.test` both invoke `agent-bus healthcheck` — a subcommand on the
server binary, documented in `CONTRACTS-CLI.md` — rather than `curl`, because the Alpine runtime image
ships no HTTP client that can be told to trust one self-signed certificate (busybox `wget`'s only
relevant knob is `--no-check-certificate`, which verifies nothing, and invariant 11 forbids disabling
verification to make something work). Both healthcheck definitions changed from
`wget -q ... http://127.0.0.1:8080/healthz` to
`["/usr/local/bin/agent-bus","healthcheck","-data-dir=/data","-addr=127.0.0.1:8080","-timeout=2s"]`.

### `scripts/bus-serve.sh` — `AGENT_BUS_LIVENESS_THRESHOLD` and `--help` (`LIVE-18`, 2026-10-02)

A sixth env override, `AGENT_BUS_LIVENESS_THRESHOLD` (default `90s`), is passed through as
`-liveness-threshold`; the server's own `10s`-`1h` range check applies (see `CONTRACTS-CLI.md`'s
`-liveness-threshold` row) — the wrapper does not validate it itself, it just forwards the value and
lets the server refuse to start on an out-of-range one.

`bus-serve.sh --help` (also `-h`, or the subcommand `help`) prints the full usage, including all six
env overrides, to **stdout** and exits `0`. Every other usage error (missing or unknown subcommand)
still goes to stderr and exits `2` — unchanged.

### OPEN ITEM — invariant 7 is NOT satisfied for three capabilities (2026-08-07)

Recorded as an open question rather than quietly treated as met. Invariant 7 requires every
capability to ship with its agent-facing entry point **in the same task**:

1. **`POST /v1/mint`** has no dedicated entry point. It is not a hole in practice — `agent-busctl send`
   performs the reserve-then-send two-step internally and an agent never issues the mint itself — but
   the route exists on the wire with no way to drive it alone, so it is named here rather than left
   for someone to discover.
2. **`agent-busctl keygen`** — printing this agent's own MESSAGING public key so a peer can trust it —
   **does not exist**. The capability exists only as `client.Client.MessagingPublicKey()`. Several
   error remedies in `client/store.go` and `client/keyring.go` tell the operator to run
   `agent-busctl keygen`; following that advice fails with "unknown subcommand".
3. **`agent-busctl trust`** — adding a peer's messaging public key to `<identity-dir>/trusted-keys/` —
   **does not exist** either. The capability exists only as `client.Client.TrustPeer()`.
   `client/client.go`'s own doc comment refers to `agent-busctl trust` as though it were shipped.

Consequence, stated plainly: **an agent that shells out to `agent-busctl` cannot today publish its
messaging key or trust a peer's**, so it cannot participate in end-to-end verification at all. Only
an agent embedding the `client` package can. (Update 2026-11-16: `agent-busctl trust` and `key-bundle`
now exist, and since SIGN-9 `client.Read` verifies every received message against the sender's pinned
key, quarantining senders with no pin; see `INVARIANTS.md` "Enforcement status". Items 2 and 3 above
are the original 2026-08-07 record.)

`POST /v1/broadcast` needs no entry point: `agent-busctl broadcast` already exists and the route now
refuses (501). That is a regression to be re-opened by SIGN-3, not a missing wrapper.

## Repo tooling scripts (`scripts/*.sh`, NOT agent-facing)

These are maintainer/process tools, not bus capabilities. They are deliberately **not** `bus-*.sh`
and deliberately **not** in `AGENT_PROTOCOL.md`: invariant 7 governs the agent-facing bus surface
(enrol, send, wait, relay), and naming a process tool `bus-*.sh` would wrongly imply an agent calls
it to talk to a bus.

| Script | Purpose |
| --- | --- |
| `scripts/spec-cloud.sh` | Authed `curl` shim for the Spec Server (task state). See `CLAUDE.md`. |
| `scripts/proof-check.sh` | Runs a task's `proof_cmd` and refuses to call it a pass unless it demonstrated something. |
| `scripts/proof-check_test.sh` | Guard test for the above: proves proofs resolve against the CALLER's cwd, not the script's tree. |
| `scripts/gen-spec-mirror.sh` | Regenerates `SPEC.md` + the `SPEC/` tree from the Spec Server. |
| `scripts/fed-smoke.sh` | Three-bus federation smoke test (RELAY-25); its dependencies have all landed, so it now PASSES rather than failing at a first unavailable step. `FED_SMOKE_SERVE_A/_B/_C` run the three buses on different builds to rehearse a mixed-version wire rollout (RELAY-51). |

### `scripts/fed-smoke.sh` — the smoke test and the mixed-version rollout verifier (RELAY-25, RELAY-51)

Runs one direct `sender-agent → recipient-agent` message across three loopback buses A → B → C,
proving the compiled CLI and server wiring, durable/idempotent send, exactly-once delivery, and
progressive `bus_path`. All compiled surfaces it depends on have landed, so it now PASSES; the
`proof_cmd` for RELAY-51 is `bash scripts/fed-smoke.sh`.

By default all three buses run THIS checkout's build. Three environment variables override the
per-bus server lifecycle command so each bus can run a DIFFERENT build, which is the only way to
rehearse a wire-version rollout — the window in which two buses run different binaries. A rollout
that was never rehearsed is a rollout nobody has tested (RELAY-51).

| Env var | Bus | Default |
| --- | --- | --- |
| `FED_SMOKE_SERVE_A` | A — the SENDER (origin) | this checkout's `scripts/bus-serve.sh` |
| `FED_SMOKE_SERVE_B` | B — the TRANSIT bus | this checkout's `scripts/bus-serve.sh` |
| `FED_SMOKE_SERVE_C` | C — the RECIPIENT | this checkout's `scripts/bus-serve.sh` |

- Each value is a path to a `bus-serve.sh` under another checkout; `bus-serve.sh` builds the server
  from the repository root it itself lives in, so naming a different one runs that bus on a different
  build. `A-new/B-old` is the emitter-meets-old-reader case; `A-old/B-new` is the readers-first case
  (see `docs/THREE-BUS-DOCKER.md` "Rolling out a wire change").
- **Unset behaviour is byte-for-byte the single-build run** every existing invocation and `proof_cmd`
  relies on.
- **They override the SERVER build ONLY.** The agent CLI is always built from this checkout, so a
  mixed run varies the three bus binaries against ONE client — the right shape for a bus-to-bus wire
  change, but a rehearsal of an AGENT-FACING wire change would go falsely green. Do not use them for
  that.
- An unrecognised run directory is fatal (`serve_for_run_dir` dies) rather than defaulting, so a
  typo cannot silently run a bus on the wrong build while reporting success. The provenance banner
  naming each bus's build is UNCONDITIONAL: a mistyped variable (`FED_SMOKE_SERVE_1=…`) is ignored,
  all three buses default, and the banner is the only surviving evidence that no mixed run happened.

### `scripts/gen-spec-mirror.sh` — the backlog mirror (restructured 2026-08-14)

The Spec Server is the source of truth for task state; this script writes the mirror, and it is the
only supported way to write it. It emits **two** artefacts and rewrites both on every run:

| Path | Contents |
| --- | --- |
| `SPEC.md` | Epic INDEX only — one row per epic with open/total counts and a pointer. No task descriptions. |
| `SPEC/<EPIC>/epic.md` | Every task in that epic: key, title, status, priority, task pointer, relations, derived refs. Open tasks first, closed in a separate section. |
| `SPEC/<EPIC>/<task>/task.md` | The full record for one task, description UNTRUNCATED. |

Directory names are `<key-or-title-slug>--<public-id-prefix>`; the public-id fragment supplies
uniqueness because `key` is null for about a third of the backlog. Use the full `public_id`
(recorded in each `task.md`) for Spec Server lookups — prefix resolution does not exist server-side.

`SPEC.md` and `SPEC/` are **tracked in git deliberately**: the mirror is the server-down fallback,
and an untracked fallback is not one. The staging directory the script builds into (`/.spec-tree.*`,
a sibling of `SPEC/` so the swap can be a rename) is gitignored, and removed on exit including on
failure.

| Flag | Behaviour |
| --- | --- |
| *(none)* | Write `SPEC.md` + `SPEC/`, fetching real relations. ~70 s per the script header. |
| `--no-relations` | Skip the relation fetch — fast regen. Every file then reads "NOT FETCHED — unknown, not absent" instead of implying a task has no edges. |
| `--stdout` | Print the `SPEC.md` index to stdout and write nothing. |
| `--all` | Accepted, **no-op**. Kept so old invocations do not fail; the tree always contains every task. |
| `-h`, `--help` | Print the script header (the authoritative description of this surface). |

**Closed tasks are INCLUDED.** The previous single-file mirror dropped them to save bytes; in a tree
they cost nothing until a file is opened, and their absence was the main reason the server-down
fallback was worse than the server itself.

**Two kinds of task-to-task link, never blurred.** *Relations* are authoritative edges fetched from
the server (`blocks`, `supersedes`, `relates`, `follow_up`) — there is no bulk endpoint, so this
costs one rate-limited request per task, hence two workers with exponential backoff. *Referenced
(derived)* links are key-shaped strings matched out of description free text: best-effort, labelled
as such everywhere, and not a dependency list. A task whose relations cannot be fetched is a
REFUSAL, not an empty list.

**It refuses to write rather than publish a damaged mirror.** Three guards: a structural check on
the raw markdown export, a count cross-check between the markdown and JSON exports (re-fetched once,
since concurrent agents file tasks constantly), and a no-task-lost check asserting one directory per
task. On any breach `SPEC.md` and `SPEC/` are left untouched. After the swap it also asks git
whether any file it just wrote is IGNORED — a task directory swallowed by an unanchored
`.gitignore` credential pattern would vanish from the fallback while `git status` stayed clean — and
exits 3 with the offending paths if so.

### `scripts/proof-check.sh` (added 2026-08-02)

**Why it exists.** Three ways a proof command exits 0 while proving nothing:

1. `go test -race -run TestThatDoesNotExist ./internal/wal` prints `ok … [no tests to run]` and
   **exits 0**. ~70% of this backlog's `proof_cmd` values have that shape, so a task could be
   flipped to `done` behind a proof whose named test was never written.
2. A test body that is just `t.Skip()` exits 0 with **no** `[no tests to run]` text at all, so
   grepping for that string does not catch it.
3. `A ; B` exits with `B`'s status and `|| true` swallows failure outright — so a **red** suite can
   sit behind a green exit code.

The script closes all three: it counts what actually ran rather than trusting the exit status.

```
scripts/proof-check.sh [--task <id>] [--classify] [--strict] [--quiet] '<proof command>'
```

| Option | Meaning |
| --- | --- |
| `--task <id>` | Fetch `proof_cmd` from the Spec Server (task key or `public_id`) via `scripts/spec-cloud.sh`, then check it. Requires `jq`. Id is validated against `^[A-Za-z0-9._-]+$` — it is interpolated into a URL that carries a bearer token. Note this *does* make a network call before classifying; it just never executes the proof. |
| `--classify` | Static classification only — **executes no part of the proof command**. |
| `--strict` | Additionally require *every* package listed in a `go test` invocation to contribute ≥1 test. Opt-in; reports `VACUOUS`/exit 4. |
| `--quiet` | Suppress the proof's own output; print only the verdict. |

| Env var | Default | Meaning |
| --- | --- | --- |
| `PROOF_CHECK_PROJECT` | `agent-bus` | Spec Server project slug used by `--task`. |

**Exit codes** (distinct on purpose — "I cannot check this" must never read as "this is broken"):

| Code | Verdict | Meaning |
| --- | --- | --- |
| `0` | `PASS` | Ran, exited 0, and if Go tests ran then ≥1 really ran, none failed, not all skipped |
| `1` | `FAIL` | Ran and exited non-zero, **or** ≥1 test failed behind an exit code that masked it |
| `2` | — | Usage error |
| `3` | `UNVERIFIABLE` | Cannot be checked: `n/a`, unfilled `<placeholder>`, invalid shell, a segment whose command does not exist (prose, or a wrapper not built yet), or a proof naming `go test` whose test output was never captured (absolute-path `go`, scrubbed `PATH`). **Not** a claim the work is broken. |
| `4` | `VACUOUS` | Exited 0 but proved nothing: zero tests ran, or every test that ran skipped |

Stdout carries **only** the machine-readable verdict line. All human output *and the proof's own
output* go to stderr, so a proof cannot print a convincing forgery of the verdict onto stdout. The
exit code, not the text, is authoritative.

```
proof-check: verdict=<PASS|FAIL|VACUOUS|UNVERIFIABLE> class=<tags> exit=<n> tests_run=<n> top_level=<n> skipped=<n> failed=<n> empty_pkgs=<n>
```

**Non-Go proofs are first-class.** `test -s PROTOCOL.md`, `grep -q … FILE`, `scripts/bus-*.sh …`,
`docker compose …` are legitimate proofs and are judged **purely on exit status** — they are never
forced through a test-count check.

**Decided: multi-package `-run` misses are a PASS.** `go test -race -run TestX ./internal/auth
./internal/httpapi`, where the pattern matches in one package and not the other, passes with a
warning naming the empty packages. `./internal/...` expands to a dozen packages of which two ever
match, so requiring all of them would fail almost every legitimate proof here — the false-negative
mode that gets guards switched off. The trap being closed is *zero tests anywhere*. `--strict`
opts into the stricter rule per-proof.

**Trust boundary.** A `proof_cmd` is executable input: the script runs it verbatim, with your
privileges and your full environment, in the invoking process's captured working directory. With
`--task` the string comes from the Spec Server, so anyone who can edit that backlog can choose a
command that runs on your machine. Use
`--classify` to inspect statically without executing. The echoed `proof:` line has non-printable
bytes replaced with `?`, so ANSI escapes cannot repaint it to hide what will run.

**Known limitations.**

- To count tests, `go test` runs through a `go` shim (installed on `PATH` for every run, so
  indirectly-invoked tests are still counted) that injects `-v` and merges stderr into stdout;
  `go build`/`go vet`/`go list` pass through untouched. A proof that parses non-verbose `go test`
  output, or redirects the two streams separately, will see different text than standalone. Nothing
  in the current backlog does.
- The empty-package warning is per output line, not per listed package, and the multi-package
  allowance generalises from one invocation to the whole proof: `go test -run TestOld ./a &&
  go test -run TestNew ./b` PASSES with a warning even when `TestNew` does not exist. **The
  completing agent must read the warning line, not just the verdict.**

**Policy (recommendation, not yet enforced):** completion should *require running* `proof-check.sh
--task <id>` and quoting its verdict line in `test_summary`, while `proof_cmd` stays stored as the
bare command — a proof that only runs inside our harness is a worse artifact than one anyone can
paste into a shell. Nothing in the tool can enforce this; its value is an auditable verdict line.
Full rationale and tradeoffs are in the comment block at the top of the script.

### `scripts/doc-check.sh` (added 2026-08-14, `CONTEXT-DOCCHECK`)

**Why it exists.** `proof-check.sh`'s sibling, for the *documentation* proofs. A doc proof of the
shape `grep -q 'some phrase' CLAUDE.md` is green whether the phrase sits in the section the task
actually changed or in an unrelated one. That incidental-match failure has already green-lit a wrong
task closure here, and every CONTEXT task
claims a doc changed — so without a section-scoped assert, each of those proofs repeats the same
bug.

```
scripts/doc-check.sh section <file> '<heading>' '<needle>' [<needle>...]
scripts/doc-check.sh budget
scripts/doc-check.sh --selftest
```

| Mode | Meaning |
| --- | --- |
| `section` | Locates the ATX heading (full line `## Alpha` or bare text `Alpha`), computes its range to the next heading of the **same or shallower** level, and asserts every needle occurs **inside** that range. Shallower counts deliberately — a parent heading ends a subsection, and stopping early can only make an assertion harder to satisfy, never easier. |
| `budget` | Reads `docs/doc-budgets.tsv` (`path`↹`max_bytes`) and fails on any overrun; reads `docs/doc-preserve.tsv` (`path`↹`literal_phrase`) and fails on any phrase that has gone **missing**. The pair is deliberate: a ceiling alone rewards deleting the paragraph that explains why a rule exists. |
| `--selftest` | Asserts the assert — heading-absent ⇒ FAIL, needle-only-outside-section ⇒ FAIL, needle-inside ⇒ PASS, plus every trap this repo has actually been bitten by: **96 assertions as of 2026-08-21** (3 required by `CONTEXT-DOCCHECK`, 93 added by gate findings). It prints that count on every run — trust the tool's stdout over this row, which is a snapshot. Some of them re-invoke the script as a subprocess, so the dispatcher and the literal exit codes are on the tested path, not just the internal functions. |

Exit: `0` pass · `1` fail · `2` usage.

**Absence is never a pass.** A missing heading, a missing file, or a budgeted path that does not
exist all exit non-zero, and so does a `.tsv` with no data rows — a check that measured nothing is
never a pass. This is the property that makes the tool worth trusting: the broken proof commands
found in this repo all *reported success*, and most did so by proving nothing at all. (No count and
no date are given because neither is sourceable. The earlier "eight ... on 2026-08-08" was removed
in two steps: the date first, when `AGENT_LOG.md`, `DECISIONS.md` and the git log corroborated none,
then the count, which appears nowhere in this repo but here and in the script header. The one
measurable figure is a different population: `python3 scripts/proof-cmd-audit.py` found **114**
stored proofs naming a Go test target that does not exist, on 2026-08-21.)

**Matching is literal and whitespace-normalised.** Needle and haystack both have every run of
whitespace (newlines included) collapsed to one space before comparison, so a phrase re-wrapped
across a line boundary still matches — a straddling string previously caused a spurious result here
— while a *reworded* phrase does not. Fixed-string matching throughout: a needle containing `.` or
`*` cannot quietly match something else.

**Code fences are skipped for heading detection, and that is the limit of what fences buy you.** A
`#` inside a ``` block is not structure — before this, `AGENT_PROTOCOL.md` read 44 headings where 39
exist, which both truncated real sections (false FAIL) and, when a fenced `# X` was selected as a
start, swallowed neighbouring sections (false PASS). But fenced content is still part of the section
BODY: a needle matching text inside a fence *within the target section* still passes. Stated
explicitly because documenting a guarantee the tool does not provide is the same defect class one
level up.

**A typed comparison is never reached with an untyped operand.** `max_bytes` is validated as
digits-only *before* `[ -gt ]` sees it. This closes a silent false-PASS found by the security gate on
2026-08-15 in this very script: `[ "$a" -gt "$b" ]` with a non-numeric `$b` prints "integer expression
expected" and returns **2**, an `if` reads 2 as false, the overrun branch is skipped, and `budget`
exits **0**. A typo like `28,781` or `8192B` passed silently — the defect class this tool exists to
close, living inside the tool. Paths from either `.tsv` are also rejected if absolute or containing
`..`; that is defence in depth, since the `.tsv` files are trusted checked-in content.

**An ambiguous heading FAILs; it is never resolved by guessing.** If `<heading>` matches more than
one heading in the file, `section` exits 1 and names the count and the matching line numbers.
Binding to the first match was live on real docs — `AGENT_PROTOCOL.md` carries both `### Exit codes`
and the canonical `## Exit codes` — and produced a false FAIL in one direction and a silent pass
against the wrong section in the other. Disambiguate with the FULL heading line, which is compared
verbatim and so distinguishes levels. Same-level duplicates (`### Output` three times in
`AGENT_PROTOCOL.md`) cannot be disambiguated at all and must be made unique to be assertable.

**A file is a file, and a size is an integer.** `<file>` is passed to `sed` after `--`, so a file
named `-n`, `-s`, `-z` or `--debug` is read as a FILE; without it `sed` consumed the name as an
option, read **stdin** instead, and printed a legitimate-looking `PASS ... (lines 1-3)` for a file
that did not contain the needle. `budget` runs `wc -c` output through the same `is_uint` gate as
`max_bytes`: a file it cannot measure (unreadable, or gone between the existence test and the
measurement) is a **FAIL**, never "within ceiling" — the untyped-operand defect, on the other
operand. Heading text reaches `awk` through `ENVIRON`, not `-v`, so a heading containing a backslash
matches itself; `-v` interprets escapes, which made literal matching true for needles but not for
headings.

**`DOC_CHECK_BUDGETS` / `DOC_CHECK_PRESERVE`** override the two `.tsv` paths (used by the selftest and
for local experiments). Both are containment-checked exactly like the rows inside them: absolute or
`..` is refused. To measure files elsewhere, `cd` there.

**`section <file>` must stay inside the tree.** Absolute paths and `..` traversal are refused with
the same message the `.tsv` rows get, because a proof running inside a `git archive HEAD` overlay
must not be able to reach the live worktree and "prove" uncommitted text. The check is lexical, so
it does not follow a symlink that is itself inside the tree.

**It does not call `proof-check.sh`.** The dependency runs the other way — `proof-check.sh 'bash
scripts/doc-check.sh --selftest'` — and the reverse would recurse (task `69eb6f56`).

Ceilings cover files whose bytes are paid repeatedly or read first — per-spawn, generated, or
front-door. `CLAUDE.md` is injected into **every** sub-agent spawn, so its bytes are multiplied by
every dispatch; `SPEC.md` is generated; `README.md` is budgeted as neither, but as the first thing a
new agent or human reads. Only **one** of the three ceilings was set at the file's size: at `0a9a674`, `CLAUDE.md` was
exactly its 28781 B ratchet, while `SPEC.md` (6010 B) and `README.md` (7254 B) were given a round
8192 B — headroom, not a ratchet. The CONTEXT epic's job is to lower `CLAUDE.md`'s.
**`CLAUDE.md` is OVER its ceiling** — 30063 B against 28781 B **at `85ed77f`** (29459 B at `591355f`,
the last 2026-08-16 commit; already 31023 B in a working tree mid-edit as this was written) — so
`doc-check.sh budget` exits 1 on a clean checkout. The figure is pinned to a commit deliberately:
this file's subject is edited by every CONTEXT task, so an unpinned "currently N bytes" is a stale
claim within the day. `doc-check.sh budget` is the answer; this sentence is only a signpost.
`README.md` now sits **4 bytes** under its own, at 8188 B, so that row is one sentence from red too. That is the
ratchet working, and it doubles as the negative control proving the instrument can still fail; the
remedy is to shrink `CLAUDE.md`, never to raise the number. `DECISIONS.md` and `AGENT_LOG.md` are exempt **by
design** — they are grepped and range-read rather than injected, so their bytes are paid once, and
capping them would delete the reasons this project has already been caught removing three times. The
exemption and its reason are recorded in `docs/doc-budgets.tsv` itself.

### `scripts/proof-cmd-audit.py` (`TOOLING-1`)

Read-only audit of every stored `proof_cmd` in the complete Spec Server JSON export:

```
python3 scripts/proof-cmd-audit.py [--json]
python3 scripts/proof-cmd-audit.py --input export.json [--json]
```

Default mode makes one GET through `scripts/spec-cloud.sh`; `--input` permits offline fixtures.
Stored proofs are parsed and never executed. Findings are deterministic and severity-ranked:
literal Go `-run` identifiers (optional `^`/`$` anchors) that match no top-level test, using Go's
unanchored substring/prefix/exact semantics, in validated static local packages; no stored pattern
is passed to a regex engine. Other regex metacharacters are deliberately skipped. Other findings are unconditional success-masking
pipeline/fallback clauses, and `if` constructs whose two branches both succeed. Ambiguous regexes,
subtests, recursive or dynamic package expressions, parenthesized pipeline groups, and semantic
partial coverage are deliberately out of scope. Input bytes, task count, proof size, finding count,
output, and aggregate unique test-source bytes are bounded. Each canonical package is scanned once
per run; test-source symlinks/non-regular files are not read. Text is tab-separated
with control characters neutralized; `--json` emits a stable object. Exit codes: `0` no findings,
`1` findings, `2` usage/input/fetch error. The tool never calls a Spec mutation endpoint and never
repairs findings.

## Inline artifact envelope v1 — `client/artifact` (`ART-2`, 2026-10-01)

Public, embeddable package (invariant 7; it imports nothing under `internal/`). Byte format:
`PROTOCOL.md` section 15. No server change, no route, no on-disk record.

```go
const Version = 1                    // reserved: artifact-envelope-version = 1
const EncNone = "none"
const MaxEnvelopeBytes = 65536       // mirrors client.MaxBodyBytes (test-asserted)
const MaxHeaderBytes = 1024
const MaxContentBytes = 64512
const MaxMediaTypeBytes = 255
const MaxNameBytes = 128

type Header struct { Version int; Enc, MediaType, Name string; Size int; SHA256 [32]byte }
func Encode(mediaType, name string, content []byte) ([]byte, error)
func Decode(body []byte) (Header, []byte, error)   // content is a copy; zero Header + nil on error
```

Errors (match with `errors.Is`; text never echoes header bytes): `ErrNotArtifact`, `ErrMalformed`,
`ErrNonCanonical`, `ErrHeaderTooLarge`, `ErrTooLarge`, `ErrUnknownVersion`,
`ErrUnsupportedEncoding`, `ErrInvalidMediaType`, `ErrInvalidName`, `ErrSizeMismatch`,
`ErrTrailingBytes`, `ErrDigestMismatch`. Intended ACK mapping for ART-15: `ErrInvalidName` and
`ErrInvalidMediaType` -> `recipient_refused_policy`; every other decode error ->
`recipient_refused_undecodable`.

**Agent-facing as of ART-15 (2026-10-01).** `agent-busctl artifact send` builds this envelope and
sends it; `agent-busctl artifact receive` decodes it. See `AGENT_PROTOCOL.md`'s "Sending and
receiving an artifact" and the "Artifacts" subsection of `CONTRACTS-CLI.md`. An embedding agent can
still call `Encode`/`Decode` directly instead of shelling out. Writing the file to disk safely
(`O_EXCL` temp file, hard-link publish that never replaces) is ART-13 (`client/artifact/fs.go`, next
section); `Decode` checks the filename allow-list only so the header is unambiguous.

## Artifact receive-side file write — `client/artifact` (`ART-13`, 2026-10-01)

Same public package as the envelope. Writes one received artifact to disk. No server change, no
route, no on-disk record of the bus. Rules: ART-1 D7, D9, D10. Agent-facing description:
`AGENT_PROTOCOL.md` "Receiving an artifact to disk".

```go
const FileMode os.FileMode = 0o600

// The ONE implementation of the filename allow-list. Encode and Decode call it too.
// 1..MaxNameBytes bytes of [A-Za-z0-9._-], not starting with '.'. Refusal wraps
// ErrInvalidName; the error text never repeats the name.
func ValidateFileName(name string) error

// Publishes data as dir/name and returns the path. nil error = durable and verified.
func WriteFile(dir, name string, data []byte, wantSize int64, wantSHA256 [sha256.Size]byte) (string, error)
```

`WriteFile` order: validate name; `filepath.Clean(dir)` then `Lstat` (refuse missing, non-directory
or symlinked `dir`); on Unix, refuse `dir` if it is owned by a uid other than the effective uid and
root, or if `mode & 0o022 != 0` without the sticky bit (`ART-21`, 2026-10-02; skipped where the
stat result has no `Uid`, i.e. Windows); refuse if anything exists at `dir/name`; create `dir/.artifact-tmp-<16 hex>`
with `O_CREATE|O_EXCL` at 0600 and fchmod 0600; write; fsync; read back and check size and SHA-256;
`link(2)` to `dir/name` (never replaces, never follows a symlink; no rename fallback); fsync `dir`;
remove the temp name; fsync `dir`. The temp name starts with `.`, so it can never equal a valid name.

Errors (match with `errors.Is`):

| Sentinel | Path returned | Meaning |
|---|---|---|
| `ErrInvalidName` | `""` | name outside the allow-list (shared with `Decode`) |
| `ErrDestination` | `""` | `dir` empty, missing, not a directory, or a symlink (incl. trailing `/` or `/.`); owned by another user (not self, not root); or group/world-writable without the sticky bit (ART-21) |
| `ErrExists` | `""` | something already exists at `dir/name`; left unchanged |
| `ErrSizeMismatch` | `""` | fewer bytes than `wantSize` (shared with `Decode`) |
| `ErrTrailingBytes` | `""` | more bytes than `wantSize`, or `wantSize < 0` (shared with `Decode`) |
| `ErrDigestMismatch` | `""` | SHA-256 differs from `wantSHA256` (shared with `Decode`) |
| `ErrPublished` | target path | file is published and verified; a later dir fsync or temp removal failed |

Other I/O errors (temp create, write, fsync, link on a filesystem without hard links) return `""`
and remove the temp file. **Not provided:** content or malware scanning (external boundary; the
caller runs its own scanner), extraction or decompression of any kind (a test fails if the package
imports `archive/*`, `compress/*`, `os/exec` or `plugin`; since `ART-22` a second test,
`TestNoExtractionGuardTransitiveDeps`, also fails if any of those is in the package's
`go list -deps` closure for a `CGO_ENABLED=0` build, or if any first-party package in that closure
references `os.StartProcess`, `syscall.Exec`, `syscall.ForkExec`, `syscall.StartProcess` or
`golang.org/x/sys/unix.Exec`; `client/artifact/gitadapter` is a separate package outside that
closure and runs `git` by design). The caller must own `dir`; the owner and mode checks above
enforce the part of that a single `Lstat` can see, not `dir`'s parents. CLI
subcommand: `agent-busctl artifact receive --dir <dir>` (`ART-15`, 2026-10-01) — see
`AGENT_PROTOCOL.md` and the "Artifacts" subsection of `CONTRACTS-CLI.md`.

## Git patch and bundle adapters — `client/artifact/gitadapter` (`ART-14`, 2026-10-01)

Public, embeddable package (invariant 7). It is separate from `client/artifact` because it executes
git, and `client/artifact` is guarded never to import `os/exec`. Format, hardening list and known
limits: `PROTOCOL.md` section 15.1. No server change, no route, no on-disk record. CLI subcommands:
`agent-busctl artifact send --git-patch/--git-bundle` and `artifact receive --verify-git` (`ART-15`,
2026-10-01) — see `AGENT_PROTOCOL.md` and the "Artifacts" subsection of `CONTRACTS-CLI.md`.

```go
const MediaTypeGitPatch  = "text/x-patch"
const MediaTypeGitBundle = "application/x-git-bundle"
const GitCommandTimeout  = 2 * time.Minute   // per git call, only when ctx has no deadline

func EncodeGitPatch(name string, mbox []byte) ([]byte, error)    // shape check + artifact.Encode
func EncodeGitBundle(name string, bundle []byte) ([]byte, error)

// Sender side: run git in the sender's repo; output capped at artifact.MaxContentBytes.
func GitFormatPatch(ctx context.Context, repoDir, revRange, base string) ([]byte, error)
func GitCreateBundle(ctx context.Context, repoDir string, revs []string) ([]byte, error)

// Receiver side: check only. nil error = the check ran; the OK field is its verdict.
func VerifyGitPatch(ctx context.Context, repoDir string, mbox []byte) (GitPatchReport, error)
func VerifyGitBundle(ctx context.Context, repoDir string, bundle []byte) (GitBundleReport, error)

type GitPatchReport struct {
	BaseCommit     string // from "base-commit:", "" if none
	BasePresent    bool
	CheckedAgainst string // base if present, else HEAD
	ApplyCheckOK   bool
	Output         string // <= 4096 B, sanitized, untrusted
}
type GitBundleReport struct {
	Version              int    // 2 or 3
	ObjectFormat         string // "sha1" or "sha256"
	Prerequisites        []string
	MissingPrerequisites []string
	Refs                 []GitBundleRef // {Name, OID}
	VerifyOK             bool
	Output               string
}
```

Errors (match with `errors.Is`): `ErrGitUnavailable` (no git on `PATH`), `ErrGitRepo` (`repoDir`
missing, not a directory, or not the top of a repository; a partial clone or a repository with a
promisor remote; `HEAD` unresolvable when needed),
`ErrGitRevision` (a revision that is empty, starts with `-`, or has a space or non-printable byte; a
`GitCreateBundle` call with no revs; or a `GitFormatPatch` `base` that does not resolve to a
commit), `ErrGitFailed` (git could not run, exited non-zero in a step other than the check itself —
including an unresolvable `revRange` or bundle rev — or the context ended), `ErrNotGitPatch`, `ErrNotGitBundle`, and `artifact.ErrTooLarge`
(input or producer output over 64512 B). Name errors come from `artifact.Encode`
(`artifact.ErrInvalidName`).

**`repoDir` rule:** the repository's top level, or a bare repository. A subdirectory is refused with
`ErrGitRepo` because discovery is pinned with `GIT_CEILING_DIRECTORIES`.

## Operator session client — `client.NewOperator` (`INVMINT-9`, 2026-10-04)

Package `client` itself (`client/operator.go`, `client/operatorsession.go`), not a subpackage: it
needs the unexported pin helpers (`newHTTPClient` -> `pinnedTLSConfig`,
`ClientCertificate.certificate()`), and `client/pin.go` stays the only place a `tls.Config` is built
(invariant 11, `client/guard_test.go`). It is exported because the TUI embeds it (invariant 7, third
audience) and `client/` cannot import `internal/`. An operator is a bus-scoped principal, not an
agent (DECISIONS.md "2026-10-04 — INVMINT-1"); this is a separate credential and session plane from
the agent one in `client/session.go`, sharing only its on-disk-cache discipline and two timing
constants (`refreshFractionFallback` = 0.75, `sessionExpiryGrace` = 1s, both `client/session.go`).

The three HTTP routes this drives are `INVMINT-8`'s server side: `POST /v1/operator/session/begin`,
`POST /v1/operator/session/complete`, `GET /v1/operator/whoami` — see `CONTRACTS-HTTP.md`. **No CLI
subcommand exists yet.** `cmd/agent-busctl` has no `operator` verb today; adding one, and the
`AGENT_PROTOCOL.md` section for it, is `INVMINT-10`'s deliverable, not this one's.

### Exported API

```go
const OperatorSessionSigningContext = "agent-bus:operator-session-token:v1:" // domain-separation prefix
const OperatorAuthKeyFileName       = "operator-auth-key.pem"                // session-signing PKCS#8 Ed25519 key
const OperatorSessionFileName       = "operator-session.json"                // session cache
const DefaultOperatorTimeout        = 30 * time.Second

var ErrOperatorIdentityUnusable       error // KindConfig
var ErrOperatorSessionFileNotPrivate error // KindConfig

type OperatorConfig struct {
	BusURL      string        // https:// required
	BusPins     []string      // hex SHA-256 fingerprints; REQUIRED, no trust-on-first-use
	OperatorID  string        // "op:<bus-id>.<name>-<suffix>"
	IdentityDir string        // read-only; `agent-bus operator keygen` wrote it
	Timeout     time.Duration // 0 -> DefaultOperatorTimeout
}
func NewOperator(cfg OperatorConfig) (*Operator, error) // no network I/O

func LoadOperatorIdentity(identityDir string) (*OperatorIdentity, error)

type OperatorIdentity struct { /* unexported */ }
func (id *OperatorIdentity) Dir() string
func (id *OperatorIdentity) CertificateFingerprint() string
func (id *OperatorIdentity) AuthPublicKey() ed25519.PublicKey
func (id *OperatorIdentity) Warnings() []string

type Operator struct { /* unexported; safe for concurrent use */ }
func (o *Operator) WhoAmI(ctx context.Context) (OperatorWhoAmI, error)
func (o *Operator) OperatorID() string
func (o *Operator) BusURL() string
func (o *Operator) Identity() *OperatorIdentity
func (o *Operator) Warnings() []string // returns and CLEARS

type OperatorWhoAmI struct {
	OperatorID string
	ExpiresAt  time.Time
}
```

`String()`/`GoString()` on `OperatorIdentity` and `Operator` never print the private key or the
session token — both render as `[REDACTED]`.

Error `Kind` (see `CONTRACTS-CLI.md`'s exit-code table for what each maps to on the CLI once
`INVMINT-10` adds one):

| Condition | `Kind` |
|---|---|
| no usable bus pin, including an all-zero fingerprint | `KindConfig` |
| `BusURL` not `https://` | `KindUsage` |
| `OperatorID` not the `op:...` shape | `KindUsage` |
| identity directory/file missing, unreadable, wrong mode, or unparseable (wraps `ErrOperatorIdentityUnusable`) | `KindConfig` |
| empty `IdentityDir` passed to `LoadOperatorIdentity` | `KindUsage` |
| session cache file present but not a private regular file (wraps `ErrOperatorSessionFileNotPrivate`) | `KindConfig` |
| bus issued a malformed/foreign challenge token, no usable lifetime, or an unparseable `expires_at` | `KindServer` |
| 401 or 403 from the bus | `KindAuth` |
| 404 on an operator route | `KindVersionSkew` |

### Construction refusals (`NewOperator`)

- `BusURL` must be `https://`; plaintext is refused — an operator session token is a bearer
  credential with administrative reach.
- `BusPins` must be non-empty AFTER parsing, not merely non-empty as given. An all-zero fingerprint
  is the case this guards: `ParseBusPinSet`/`NewBusPinSet` silently DROPS an all-zero fingerprint, so
  checking only the raw string count would let an all-zero pin through to `newHTTPClient`'s unpinned
  branch (system-CA trust, no client certificate) — exactly the trust-on-first-use invariant 11
  forbids. `NewOperator` checks `pins.IsEmpty()` on the already-parsed set, which is what closes
  this.
- `OperatorID` must start with `op:` and contain only `[A-Za-z0-9_.:-]` after it, else refused; the
  server is authoritative on the full format (`auth.ParseOperatorID`), this is a cheap pre-check.
- `LoadOperatorIdentity` is LOAD-ONLY: `LoadOrCreateClientCertificate` is never called on this path,
  so a missing identity is never repaired by minting new material (a freshly created certificate
  would be unknown to the bus and would leave files behind). Every refusal names the file and the
  remedy: generate with `agent-bus operator keygen -identity-dir <dir>` on the operator's own
  machine, then register with `agent-bus operator add` on the bus host.
- The identity directory itself must be mode 0700 or tighter.
- `<identity-dir>/operator-auth-key.pem` must be a regular file (checked via `Lstat`, so a symlink's
  TARGET mode is what is checked), with no group/other bits, at most 64 KiB, holding exactly one PEM
  `PRIVATE KEY` block that parses as PKCS#8 Ed25519.
- `<identity-dir>/client-tls/` loads through the same shared `loadClientCertificate` the agent plane
  uses. Unlike the directory and the auth key above, a loose key found there is TIGHTENED (chmodded),
  not refused, and the repair is surfaced through `OperatorIdentity.Warnings()` /
  `Operator.Warnings()` — `NewOperator` seeds the latter from the former.

### Handshake

Against `INVMINT-8`'s three routes, begin -> sign -> complete:

1. `POST /v1/operator/session/begin {"operator_id"}` -> `{"operator_id","token","challenge_expires_at"}`.
   The token is validated as a well-formed challenge token before use.
2. The client signs `OperatorSessionSigningContext + token` with the identity's Ed25519 key
   (`crypto/ed25519` only, invariant 9) and encodes the signature as standard base64
   (`encoding/base64`'s `StdEncoding` — the same encoding `/v1/session/complete`'s agent-plane
   signature field uses).
3. `POST /v1/operator/session/complete {"token","signature"}` ->
   `{"operator_id","expires_at","lifetime_seconds","refresh_after_seconds"}`.

`operator_id` is echo-checked at begin, at complete, and at `whoami`: a response naming a different
operator than the one requested or signed for is refused (`KindServer`), not silently accepted.

The resulting session is reused until `refresh_after` (falling back to a fraction of the lifetime,
`refreshFractionFallback`, when the bus omits it), and its lifetime is CLAMPED to invariant 3's
one-hour ceiling regardless of what the bus reports — the clamp runs on the integer seconds BEFORE
the multiplication into a `time.Duration`, so a huge reported value cannot overflow it. Expiry is
scheduled from the CLIENT's own clock plus the server-reported lifetime, not from parsing the
server's `expires_at` directly where that is avoidable, so clock skew between client and server
cannot make an already-dead token look live locally.

On a 401 from an operator-authenticated route (`WhoAmI` is the only one today), the session is
dropped and the client re-handshakes ONCE and retries ONCE. A 403 — the TLS client-certificate
cross-check (invariant 11) — is NEVER retried: a fresh handshake over the same certificate cannot
change that outcome. A 404 on an operator route is `KindVersionSkew` (this bus build predates the
route), also not retried. There are no transport-level retries layered on top of this: the agent
plane's `Client.do` retry loop is deliberately not reused here, because `begin` mints server-side
challenge state and retrying it blind would be wrong. Redirects are never followed
(`CheckRedirect` refuses).

### On-disk session cache

`<identity-dir>/operator-session.json`:

| Field | JSON tag | |
|---|---|---|
| `Version` | `version` | always `1` today; any other value is a cache MISS, never an error |
| `OperatorID` | `operator_id` | |
| `BusURL` | `bus_url` | canonical form, no trailing slash |
| `CertFingerprint` | `cert_fingerprint` | the identity's TLS client-certificate fingerprint |
| `Token` | `token` | |
| `ExpiresAt` | `expires_at` | |
| `RefreshAt` | `refresh_at` | |
| `LifetimeSeconds` | `lifetime_seconds` | `float64` seconds |

Mode 0600, written atomically: a fresh `O_CREATE|O_EXCL` 0600 temp file named `.tmp-<16 hex>` in the
identity directory, `fsync`, then `rename` over the final name — mirroring `client/sessionstore.go`'s
discipline for the agent plane's session cache.

A mismatch on operator id, bus URL, certificate fingerprint, or the version field is a cache MISS
(the client re-handshakes), never an error. A cache file that is not a regular file, or is looser
than 0600, is REFUSED — wraps `ErrOperatorSessionFileNotPrivate` — and is LEFT IN PLACE as evidence,
not repaired and not moved aside. This differs from the agent plane's session store, which tightens
or moves a bad file aside and warns: an operator credential has administrative reach, so a loose
cache file is treated as a possible compromise rather than a nuisance.

After a 401, the refused token is removed from the cache file ONLY if the file still holds that
EXACT token — a file another process has since refreshed is left untouched. The read-then-remove is
not atomic across processes: an ACCEPTED race (DECISIONS.md "2026-10-04 — INVMINT-9", security gate
F4) can delete a token a concurrent process renamed in between the read and the remove; the cost is
one extra handshake (one more of the bus's per-operator session slots used), never a disclosed or
misdirected token.

The cache is ON BY DEFAULT, unlike the agent plane's opt-in `--persist-session`
(`CONTRACTS-CLI.md`, decided 2026-08-16): the bus caps ACTIVE operator sessions at 8 per operator
(`auth.DefaultMaxActiveOperatorSessionsPerOperator`) with NO eviction, so a one-shot command that
handshakes on every run locks the operator out after 8 runs inside one hour. The identity directory
already holds two private keys at 0600 inside a 0700 directory, so a one-hour bearer token cached
beside them is a smaller incremental exposure than the same cache would be in a shared agent
credential store.

### Cross-check test

`TestOperatorSigningContextMatchesServer` (`cmd/agent-bus/operatorsigningctx_test.go`) is what keeps
`client.OperatorSessionSigningContext` from drifting from `internal/auth.OperatorSessionSigningContext`:
the client package cannot import `internal/` (invariant 7), so the constant is duplicated rather
than shared, and this test is the only thing that would catch the two values going out of sync (a
drift would fail every handshake closed, not open). It also asserts the operator context differs
from the agent plane's `SessionSigningContext`, and that `client.LoadOperatorIdentity` reads exactly
what `agent-bus operator keygen` writes (fingerprint and public key round-trip through
`agent-bus operator add`'s printed values).

## Operator invite minting — `client.(*Operator).MintInvite` (`INVMINT-4`, 2026-10-04)

Package `client` (`client/operatorinvite.go`), on the `Operator` type `INVMINT-9` built
(`client/operator.go`). It mints an invite on a RUNNING bus through the operator's already-pinned
mutual-TLS session, so an operator does not have to stop the bus the way the offline `agent-bus
invite mint` does. The CLI it backs is `agent-bus operator invite mint`
(`cmd/agent-bus/operator_invite.go`) — see `CONTRACTS-CLI.md`. The route is `POST
/v1/operator/invites/mint` (`internal/httpapi/operatorinvites.go`; see `CONTRACTS-HTTP.md`).

### Exported API

```go
func (o *Operator) MintInvite(ctx context.Context, opts OperatorInviteMintOptions) (*OperatorMintedInvite, error)

type OperatorInviteMintOptions struct {
	Label          string        // optional operator note, at most invite.MaxLabelLen bytes
	TTL            time.Duration // 0 -> bus default (24h); must be a whole number of seconds
	IdempotencyKey string        // "" -> MintInvite generates one from crypto/rand ("opmint-<32 hex>")
}

type OperatorMintedInvite struct {
	InviteID           string
	BusID              string
	BusAddress         string // OperatorConfig.BusURL, canonical form
	BusCertFingerprint string // 64 lowercase hex, as the bus reported it
	CreatedAt          time.Time
	ExpiresAt          time.Time
	Label              string // the label sent, not echoed by the bus
	IdempotencyKey     string // the key the mint was sent under, generated or given
	SecretUnavailable  bool   // true: this is a RETRY of an already-minted invite
	Attempts           int    // requests this call sent; 1 unless it retried
	// secret unexported
}
func (m *OperatorMintedInvite) Secret() string          // "" when SecretUnavailable
func (m *OperatorMintedInvite) Invite() *Invite         // nil when SecretUnavailable; the blob agent-busctl enrol --invite-file redeems

var ErrInviteMintKeyReused error // wrapped: key reused with a different label/ttl (409, no Retry-After)
var ErrInviteMintInFlight  error // wrapped: a mint under this key is still in progress (409 WITH Retry-After)
```

`OperatorMintedInvite.String()`/`GoString()` never render the secret: `SecretUnavailable` prints
`secret:unavailable`, otherwise `secret:[REDACTED]`. `Secret()` is the only way to read it, and
`Invite()` is the only way to turn a minted invite into the blob format `agent-busctl enrol
--invite-file` and offline `agent-bus invite mint -json` both use.

There is no field for an invite id or a secret in `OperatorInviteMintOptions`: the bus mints both
(invariant 1).

### Retry policy

`MintInvite` sends at most `maxInviteMintAttempts` = **4** requests, ALL under the SAME idempotency
key (generated once, before the first request, if the caller passed none) — invariant 10: a retry
can never mint a second invite, at worst it returns the first one back without its secret. It
retries on:

- a `409` the bus marked **in-flight** (`Retry-After` header present) — waits `Retry-After` if given,
  else an exponential backoff (`inviteMintBackoff` = 250ms, doubled per attempt, capped at
  `maxInviteMintBackoff` = 2s);
- a network failure (`Kind == KindNetwork`) that is not the caller's own `context.Canceled` or
  `context.DeadlineExceeded` — those are never retried, because retrying past the caller's own
  cancellation would not change the outcome and would spend another attempt pointlessly.

A `409` WITHOUT `Retry-After` (key reused with a different payload) and every other refusal are
never retried — the first is a protocol violation by the caller, not a transient condition; the rest
(`400`/`429`/`503`) are the bus refusing the mint on its merits and resending would not change that.

### Errors

A non-nil error is always a `*Error`. `*Error.IdempotencyKey` is set on **every** error once a key
exists (generated or given) — before the first request goes out — so a caller can always repeat the
call with that same key to learn whether an earlier attempt minted anyway, even when the error is
`KindNetwork` and the request may never have reached the bus.

The two `409`s are told apart ONLY by the `Retry-After` header, which the bus sets ONLY on the
in-flight refusal (`internal/httpapi/operatorinvites.go`):

| Condition | wraps | `Retry-After` present | retried |
|---|---|---|---|
| key reused with a different `label`/`ttl_seconds` | `ErrInviteMintKeyReused` | no | never |
| a mint under this key still in progress | `ErrInviteMintInFlight` | yes | yes, up to the attempt cap |

A `404` on the route is `KindVersionSkew` (the bus predates online minting, or started without its
certificate fingerprint and logged "NOT mounting the online invite-mint route" — see
`internal/httpapi/operatorinvites.go`'s `mountOperatorInvites`). A `429` (open-invite cap) carries a mint-specific remedy and a `503` (invite table full) the
generic one; neither is retried by the client itself — the caller decides
whether to wait and mint again.

### Post-201 validation

A `201`/`200` body is validated before `MintInvite` returns it: `invite_id` must match
`inviteIDShape` (`^inv-[a-z2-7]{16,32}$`, the shape `internal/invite` itself mints — tighter than the
general `serverIDPattern`) and be within `MaxInviteIDLen`; `bus_id` is checked against the looser
`serverIDPattern`, within its own length bound; a parseable `bus_cert_fingerprint`
(`ParseBusFingerprint`); parseable `created_at`/`expires_at` (RFC3339Nano); exactly one of
`invite_secret` or `secret_unavailable` set (never both, never neither); and a secret within
`MaxSecretLen`. On success without `SecretUnavailable`, the assembled `Invite()` is additionally run
through the SAME `Invite.Validate()` offline-minted and redeemed invites use, so a blob this method
returns is guaranteed to be one `agent-busctl enrol --invite-file` accepts.

`invite_id` is held to `inviteIDShape` rather than the looser `serverIDPattern`
(`[A-Za-z0-9._-]{1,256}`) because the CLI built on this method
(`agent-bus operator invite mint`'s `secretUnavailableRemedy`,
`cmd/agent-bus/operator_invite.go`) interpolates the id into a literal
`agent-bus operator invite revoke -id <id> -reason <why>` command line; the looser pattern would
admit a value shaped like a flag or an injected argument there. Before `b813eaeb-351c-4287-870b-
a1684e085b88` this method accepted any `serverIDPattern`-shaped `invite_id`; it now refuses
(`KindServer`, CLI exit `1`) a `201` whose `invite_id` does not have the `inv-` shape.

**A `201` that fails this validation is a `KindServer` error, and it NEVER carries the secret** — the
bus minted something this client cannot safely hand on, so the error names the invite id for the
operator to revoke, and drops the secret on the floor rather than surfacing a value nothing
downstream can use safely. **The id is quoted into the error/remedy text only when it matches
`inviteIDShape`** (same reasoning as above: an unshaped value is not safe to echo into text a
caller may paste into a command line).

### The bus-certificate pin-set comparison is NOT done here

`MintInvite` validates that `bus_cert_fingerprint` *parses* (above), but it does **not** compare the
bus's REPORTED fingerprint against the pin set the caller connected with. That comparison, and the
warning it produces on a mismatch, is done only by the CLI built on this method
(`agent-bus operator invite mint`'s `inviteMintFingerprintWarning`,
`cmd/agent-bus/operator_invite.go`; see `CONTRACTS-CLI.md`'s `invite mint` section) — never a
refusal, because a certificate rotation can legitimately report a new fingerprint mid-rollover
(invariant 11), only a non-fatal warning added to the CLI's `warnings` output. **An embedder calling
`MintInvite` directly gets no such check and must make the comparison itself** if it wants one.

**Note: `client.Operator.ListInvites` and `client.Operator.RevokeInvite`
(`client/operatorinviteadmin.go`, `INVMINT-5`) are not documented in this file** — only `MintInvite`
is. Not addressed by this task; see `CONTRACTS-CLI.md`'s `#### operator invite list|revoke` and
`CONTRACTS-HTTP.md`'s `### POST /v1/operator/invites/revoke` for their contract instead.

## Operator per-agent session clear — `client.(*Operator).ClearAgentSessions` (`AUTH-7`, 2026-10-09)

Package `client` (`client/operatoragents.go`), on the same `Operator` type as `MintInvite` above.
Drops every pending and active session of ONE enrolled agent on a RUNNING bus, through the
operator's already-pinned mutual-TLS session, so the agent can re-handshake without a bus restart.
The CLI it backs is `agent-bus operator agent clear-sessions`
(`cmd/agent-bus/operator_agent.go`) — see `CONTRACTS-CLI.md`. The route is `POST
/v1/operator/agents/sessions/clear` (`internal/httpapi/operatoragents.go`; see
`CONTRACTS-HTTP.md`).

```go
func (o *Operator) ClearAgentSessions(ctx context.Context, agentID, idempotencyKey string) (OperatorSessionsCleared, error)

type OperatorSessionsCleared struct {
	AgentID                  string
	ActiveSessionsCleared    int
	PendingChallengesCleared int
	ClearedAt                time.Time
	Replayed                 bool   // true: this call was a retry under an already-used key
	IdempotencyKey           string // the key the clear was sent under, generated or given
	Attempts                 int
}

const ErrorCodeAgentUnknown         = "agent_unknown"          // 404, KindRejected; CLI exit 18
const ErrorCodeIdempotencyKeyReused = "idempotency_key_reused" // 409, KindRejected; CLI exit 19

var ErrClearSessionsKeyReused error // wrapped: the key was already used for a session clear of a different agent
```

`agentID` must be the fully-qualified `<bus-id>.<name>-<n>` form (invariant 2); an unqualified or
whitespace-padded id is a usage error, refused before any request is sent. `idempotencyKey` may be
empty, in which case one is generated (`crypto/rand`, `"opclear-<32 hex>"`); it is returned on the
result and on every `*Error` once a key exists, so a caller can always repeat the call with the
same key to learn whether an earlier attempt cleared anyway — the same discipline `MintInvite`
follows.

**Retry policy.** At most `maxClearSessionsAttempts` = 3 requests, all under the SAME idempotency
key, retried on a network failure (excluding the caller's own `context.Canceled`/
`context.DeadlineExceeded`) or a `503` carrying `Retry-After` (the remembered-key table full);
never retried on a `409` (key reused for a different agent) or any other refusal, which the bus is
refusing on its merits.

**Errors.** A `404` carrying `ErrorCodeAgentUnknown` is `KindRejected` — the bus has no such agent,
nothing changed. A `409` carrying `ErrorCodeIdempotencyKeyReused` is `KindRejected` and wraps
`ErrClearSessionsKeyReused` — nothing changed. A `404` WITHOUT that code is `KindVersionSkew` — the
bus predates `AUTH-7` and does not serve the route at all. Every error's `*Error.IdempotencyKey` is
set.

**Clearing an agent with no sessions succeeds** with zero counts — this is not an error. The
response never carries a token, only counts and a timestamp.

## Bus status — `client.Info`/`Health`/`Discovery` and `agent-busctl status` (`ADMIN-2`, 2026-10-09)

Package `client` (`client/info.go`), backing `agent-busctl status` (`cmd/agent-busctl/status.go`).
The three calls read `GET /healthz`, `GET /v1/info` and `GET /v1/discovery` — all three on the
server's unauthenticated allow-list (`internal/httpapi/authmw.go`, invariant 3) — so they, and
`agent-busctl status`, work **before enrolment**: `Config.BusURL`/`Config.BusFingerprint` (or the
flags `--bus`/`--bus-fingerprint`), or a stored identity, are all that is required.

**Unauthenticated route does not mean unpinned connection.** No session token is sent on any of
the three, but the transport underneath is the SAME pinned mutual-TLS connection every other call
in this package uses — built once, by `newHTTPClient` in `client/transport.go`. There is no
trust-on-first-use (invariant 11): a bus presenting a certificate outside the caller's accept-set
is refused before the request is sent, exactly as for an authenticated call.

### `agent-busctl status` client version (`PLUGIN-13`, 2026-11-02)

`cmd/agent-busctl/main.go` declares `var version = "unversioned"`, settable with
`go build -ldflags "-X main.version=<v>"`. `status` reports it as `client_version` in `--json`
(top-level, beside `health`/`info`/`enrolment`/`ok`) and as a `client    <v>` line in human output.
It is the CLI binary's version, distinct from `info.version` (the bus's). The default is
`unversioned`, not `dev`: the no-prompt guard bans a `"dev"` literal in this package. The Dockerfile
already builds `agent-busctl` with `-X main.version=${VERSION}` (default build arg `dev`); a build
with no ldflags reports `unversioned`.

### Exported API

```go
func (c *Client) Health(ctx context.Context) (HealthStatus, error)         // GET /healthz
func (c *Client) Info(ctx context.Context) (BusInfo, error)                // GET /v1/info
func (c *Client) Discovery(ctx context.Context) (DiscoveryDocument, error) // GET /v1/discovery

type HealthStatus struct{ Status string }
type BusInfo struct{ BusID, Version string; UptimeSeconds float64; Discovery string }
type DiscoveryDocument struct {
	Service, Description, BusID, PathsAreRelativeTo string
	Steps       []string
	Endpoints   []DiscoveryEndpoint
	Enrolment   DiscoveryEnrolment
	Session     DiscoverySession
	Client      DiscoveryClient
	Limitations []string
}
type DiscoveryEnrolment struct {
	InviteRequired bool
	InviteAccepted bool
	InviteNote, YouSupply, YouReceive string
}
```

(`DiscoveryEndpoint`, `DiscoverySession` and `DiscoveryClient` are the other three nested shapes;
see `client/info.go` for their fields.)

### Validation: two different rules for two different kinds of field

`BusID` (on `BusInfo` and `DiscoveryDocument`) and `Version` and the health `Status` are checked
against the server id/charset alphabet before any of the three methods returns — a value outside it
fails the whole call with `KindServer` rather than being handed to the caller. That is what makes
them safe for `agent-busctl status`'s human renderer to print directly.

**Every other field on `DiscoveryDocument` is prose the bus wrote for a human, and is returned
RAW.** `Service`, `Description`, `Steps`, each `DiscoveryEndpoint.Purpose`, the `Enrolment`/
`Session`/`Client` notes, and `Limitations` are not checked beyond ordinary JSON decoding. **An
agent embedding `Discovery` directly, and printing any of those fields to a terminal, must pass each
one through `client.TerminalSafe` (`client/sanitize.go`) itself — this package does not do it for
you.** `agent-busctl status` sidesteps the question by never printing them: it reads only
`Enrolment.InviteRequired`/`InviteAccepted` out of the document.

### `agent-busctl status` — the CLI built on these three calls

```bash
agent-busctl status [--json]
```

`--json` shape: `{"health":{"status":"ok"},"info":{"bus_id":"…","version":"…",
"uptime_seconds":123.4,"discovery":"/v1/discovery"},
"enrolment":{"invite_required":true,"invite_accepted":true},"ok":true}`. **There is no `bus_url`
field** — the output reports what the bus said about itself, never the `--bus` value the caller
passed in. In human output, `Info.BusID`/`Version` and `Health.Status` — already validated by
`client.Info`/`Health` above — are passed through `client.TerminalSafe` a second time on the way to
stdout, as an independent check rather than a trust in depth-one validation alone.

Exit codes, from the command's own help text: `0` ok; `1` internal error; `2` bad usage; `3` no bus
to ask — pass `--bus` and `--bus-fingerprint`; `5` the bus could not be reached, including a
pinned-certificate mismatch; `6` the bus reported an error of its own; `7` the bus refused the
request; `9` the bus has no route for one of the three calls — it is older than this client. `8` is
unused: the command always has something to report. `4` is not expected from an agent-bus server (no
credential is sent and the routes are unauthenticated), but a `401` from a server that is not
agent-bus still maps to `4`.

### The guard: `TestNoBusRequestBypassesPinnedTLSConfig`

`client/info_guard_test.go` is the NEGATIVE half of invariant 11's pinning guards (the positive half
lives in `client/guard_test.go`). It parses every non-test `.go` file under `client/` and
`cmd/agent-busctl/` and fails the build if any of them:

- constructs an `http.Client` or `http.Transport` anywhere other than inside `newHTTPClient`
  (`client/transport.go`);
- calls `http.DefaultClient`, `http.Get`, `Post`, `PostForm` or `Head`;
- dials a raw `tls.Dial`/`DialWithDialer`/`tls.Client`, builds a `tls.Dialer`, or dials a raw
  `net.Dial`/`DialTimeout`/`DialTCP`/`net.Dialer` outside `newHTTPClient`;
- dot- or blank-imports `net/http`, `crypto/tls` or `net` (which would hide a bypass behind an
  unqualified identifier the checker cannot see);
- defines a second function named `newHTTPClient`, or `newHTTPClient` no longer calls
  `pinnedTLSConfig`;
- sets or assigns `Config.HTTPClient` from inside `client/` or `cmd/agent-busctl/` (that field
  exists for embedders only);
- declares a type alias (`type hc = http.Client`) or a defined type (`type hc http.Client`) from
  `http.Client`, `http.Transport`, `tls.Dialer`, `net.Dialer`, or `client.Config` — the new type's
  name is a bare identifier at every later construction site, invisible to the selector checks above;
- holds an `http.Client` or `http.Transport` **by value** — a struct field, a function parameter, a
  named result, or nested inside an array, slice, map or inline struct, however it gets there
  (`make`, `new`, a composite literal, or a bare `var`) — because a zero value at any of those
  positions is a usable client on the default transport with no construction expression to catch;
- imports `net/http/httptest` or `net/http/httputil` in non-test code (both build their own
  transport and neither belongs in code that ships);
- writes an **unkeyed** (positional) `client.Config` literal — `Config{"", "", x}` sets `HTTPClient`
  with no field name for the `HTTPClient`-key check above to see, so every `client.Config` literal in
  `client/` or `cmd/agent-busctl/` must name its fields.

It exists because `Health`, `Info` and `Discovery` need no session, which makes a bare `http.Get`
look like the obvious shortcut for exactly these three calls — this guard is what keeps that
shortcut from shipping. The same file also runs the checker against fixtures of each bypass shape,
so the guard is proven to reject something, not merely to pass.

### Embedder note

`cmd/agent-bus-tui` (`TUI-20`) is the intended direct embedder of `Health`/`Info`/`Discovery` — the
TUI renders a bus's identity to a person before that person has enrolled, which is exactly the case
these three calls exist for. `agent-busctl status` is the CLI-shelling-out equivalent for everyone
else.

## Operator per-agent removal — `client.(*Operator).RemoveAgent` (`ADMIN-11`, 2026-10-10)

Package `client` (`client/operatoragents.go`, same file as `ClearAgentSessions` above, same
`Operator` type). Durably removes ONE enrolled agent from the roster of a RUNNING bus, through the
operator's already-pinned mutual-TLS session: AUTH-4's tombstone (written and fsynced before the
call returns), then a session sweep, then a liveness tombstone. The CLI it backs is `agent-bus
operator agent remove` (`cmd/agent-bus/operator_agent.go`) — see `CONTRACTS-CLI.md`. The route is
`POST /v1/operator/agents/remove` (`internal/httpapi/operatoragents.go`; see `CONTRACTS-HTTP.md`).

```go
func (o *Operator) RemoveAgent(ctx context.Context, agentID, reason, idempotencyKey string) (OperatorAgentRemoved, error)

type OperatorAgentRemoved struct {
	AgentID         string
	RemovedAt       time.Time // this removal's tombstone, or, when AlreadyRemoved, the earlier one's
	SessionsDropped int
	AlreadyRemoved  bool   // true: the agent had already left the roster; nothing was written
	Replayed        bool   // true: this call was a retry under an already-used key
	IdempotencyKey  string // the key the removal was sent under, generated or given
	Attempts        int
}

const MaxRemoveReasonLen = 128 // the longest removal reason the bus accepts, in bytes

var ErrRemoveAgentKeyReused error // wrapped: the key was already used for a removal with a different agent id or reason
```

`agentID` must be the fully-qualified `<bus-id>.<name>-<n>` form (invariant 2); an unqualified or
whitespace-padded id is a usage error, refused before any request is sent. `reason` is required:
1-`MaxRemoveReasonLen` bytes of UTF-8 with no control characters, also validated client-side before
any request is sent; the bus logs it with the operator id and does not store it on disk.
`idempotencyKey` may be empty, in which case one is generated (`crypto/rand`,
`"opremove-<32 hex>"`); it is returned on the result and on every `*Error` once a key exists, so a
caller can always repeat the call with the same key, agent id and reason to learn whether an
earlier attempt removed anyway — the same discipline `ClearAgentSessions` follows.

**Retry policy.** Same as `ClearAgentSessions`: at most `maxClearSessionsAttempts` = 3 requests
(the constant is shared between the two operations), all under the SAME idempotency key, retried
on a network failure (excluding the caller's own `context.Canceled`/`context.DeadlineExceeded`) or
a `503` carrying `Retry-After` (the remembered-key table full); never retried on a `409` (key
reused for a different agent or reason) or any other refusal, which the bus is refusing on its
merits.

**Errors.** `client.ErrorCodeAgentUnknown` and `client.ErrorCodeIdempotencyKeyReused` — the SAME
two constants `ClearAgentSessions` uses, no new ones were added — mean the same `KindRejected`
things here: a `404` carrying `ErrorCodeAgentUnknown` is "the bus has never had an agent with that
id", nothing changed; a `409` carrying `ErrorCodeIdempotencyKeyReused` wraps
`ErrRemoveAgentKeyReused`, nothing changed. A `404` WITHOUT that code is `KindVersionSkew` — the
bus predates `ADMIN-11` and does not serve the route at all. Every error's `*Error.IdempotencyKey`
is set.

**An agent that had already left the roster succeeds**, with `AlreadyRemoved:true` and
`RemovedAt` set to the EARLIER departure's instant (an earlier operator removal, or the agent's own
`leave`) — this is not an error, and nothing is written again. The response never carries a token,
only counts and a timestamp.

## Operator agent-roster read — `client.(*Operator).ListAgents` (`TUI-36`, 2026-10-10)

Package `client` (`client/operatoragentslist.go`, same `Operator` type as `RemoveAgent` above).
Reads every agent enrolled on a RUNNING bus through the operator's already-pinned mutual-TLS
session — metadata only, no key, certificate, session or liveness. It writes nothing. Built so
the TUI's agent picker (the `ctrl+p` picker in the clear-sessions and remove panes,
`cmd/agent-bus-tui/operator_agents.go`) reads the roster with the OPERATOR credential rather than
the agent identity's own `GET /v1/agents`, which may be a different bus's view. The CLI it backs
is `agent-bus operator agent list` (`cmd/agent-bus/operator_agent.go`) — see `CONTRACTS-CLI.md`.
The route is `GET /v1/operator/agents` (`internal/httpapi/operatoragentslist.go`; see
`CONTRACTS-HTTP.md`).

```go
func (o *Operator) ListAgents(ctx context.Context) ([]OperatorAgent, error)

type OperatorAgent struct {
	AgentID    string    // fully qualified, "<bus-id>.<name>-<n>" (invariant 2)
	Name       string    // the name the agent enrolled under
	EnrolledAt time.Time // when the bus accepted the enrolment
}
```

`ListAgents` pages through the route at the bus's maximum page size (`limit=500`) until it reaches
the last page (`next_cursor` absent), bounded at 64 pages (32000 agents — eight times the default
roster bound) so a bus that never stops returning a cursor cannot hang the caller. It returns the
full roster, sorted by `AgentID`. It writes nothing and takes no idempotency key — there is
nothing to retry inconsistently.

`AgentID` and `Name` are validated against the agent-id alphabet before being returned; they are
still text the bus chose, so pass them through `TerminalSafe` before printing (same discipline as
every other operator-sourced string).

**Errors.** A page that repeats an id, returns ids out of order, or returns a cursor that does not
advance is `KindServer` — the bus itself is misbehaving, not the caller. A page larger than the
limit asked for is also `KindServer`. A `404` is `KindVersionSkew` naming the route
(`/v1/operator/agents`) — the bus predates `TUI-36` and does not serve it at all; the remedy text
says to upgrade the bus or type the agent's id by hand (the picker has no fallback data without
this route).

## Operator status — `client.(*Operator).Status` (`ADMIN-8`, 2026-10-10)

Package `client` (`client/operatorstatus.go`, same `Operator` type as `RemoveAgent` above). Reads
the RUNNING bus's in-process counters through the operator's already-pinned mutual-TLS session. It
writes nothing durable — no WAL record, no durable counter. It opens or reuses an in-memory operator
session through the shared `authed` helper, as every `Operator` method does. The CLI it backs is `agent-bus
operator status` (`cmd/agent-bus/operator_status.go`) — see `CONTRACTS-CLI.md`. The route is `GET
/v1/operator/status` (`internal/httpapi/operatorstatus.go`; see `CONTRACTS-HTTP.md` for the full
field table).

```go
func (o *Operator) Status(ctx context.Context) (OperatorStatus, error)

type OperatorStatus struct {
	BusID            string
	Version          string
	UptimeSeconds    float64
	Messages         *OperatorStatusMessages // nil: this build does not serve messages (Options.Hub nil)
	Agents           *OperatorStatusAgents   // nil: Options.Auth or Options.RosterSize nil
	OperatorSessions int
	Invites          *OperatorStatusInvites  // nil: Options.Invites nil
}

type OperatorStatusMessages struct {
	Retained      int
	RetainedBytes int64
	OldestSeq     uint64 // 0 when the store holds nothing
	HeadSeq       uint64 // highest sequence ever appended, 0 for an empty store
	Dropped       uint64 // evicted by retention since start
}

type OperatorStatusAgents struct {
	Enrolled int // roster size
	Sessions int // agent sessions held, pending and active together
}

type OperatorStatusInvites struct {
	Retained       int // ANY state (open, redeemed, revoked) until retention ends — not "usable invites"
	ReplayDiscards OperatorStatusInviteDiscards
}

type OperatorStatusInviteDiscards struct {
	Undecodable, Unattributed, Refused, Withdrawn, Unremembered int
}
```

A `*OperatorStatus...` section is `nil` exactly when the bus sent JSON `null` for it — never when
the underlying count is zero. Every scalar field must be present and non-null (a JSON `null` count is refused, not read as 0); a section pointer is the only place
"this build does not report this" is distinguished from "the count is zero".

**Strict decode.** The response is decoded through the same `decodeStrict` every other `client`
call uses: an unknown key, a MISSING key at any level (top level or inside a non-null section), a
negative count anywhere, a non-finite or negative `uptime_seconds`, or a `bus_id`/`version` outside
the server id alphabet all fail the call with `client.KindServer` — never a partial `OperatorStatus`
is returned alongside an error. A `404` is `client.KindVersionSkew`: the bus predates `ADMIN-8` and
does not serve the route at all.

**401 re-handshakes once, then `KindAuth`; no other retry.** Like every other online operator call,
a `401` (the cached session no longer authenticates) triggers exactly one fresh handshake and one
retry of the original request, through the shared `(*Operator).authed` helper every operator method
uses; a SECOND `401` after that is reported as `client.KindAuth` rather than retried again. Unlike
`ClearAgentSessions`/`RemoveAgent`, `Status` has no multi-attempt retry policy and no idempotency
key — there is nothing for a retry to duplicate, since the call writes nothing, so a caller that
hits a transient failure (network error, `503`) simply calls `Status` again.

**No secret in, no secret out.** `Status` takes no argument but `ctx` — there is no idempotency key
to generate or send, because the call changes nothing. The response carries no agent id, operator
id, invite id, token, key, certificate fingerprint, file path, listen address or peer bus; see
`CONTRACTS-HTTP.md`'s field table for what each field sources and why `TestOperatorStatusLeaksNoConfiguration`
exists to keep it that way.

## Operator audit — `client.(*Operator).Audit` / `NewAuditFollower` (`ADMIN-7`, 2026-10-10)

Package `client` (`client/operatoraudit.go`, same `Operator` type as `Status`/`RemoveAgent` above).
Pages through the RUNNING bus's message audit trail through the operator's already-pinned
mutual-TLS session. It writes nothing durable. The CLI it backs is `agent-bus operator audit`
(`cmd/agent-bus/operator_audit.go`) — see `CONTRACTS-CLI.md`. The route is `GET
/v1/operator/audit` (`internal/httpapi/operatoraudit.go`; see `CONTRACTS-HTTP.md` for the full
field table). This NARROWS, for the operator principal only, the co-located filesystem-only audit
reading `DECISIONS.md` D5 (2026-08-08) established; an agent credential never reaches it.

```go
func (o *Operator) Audit(ctx context.Context, opts AuditOptions) (AuditPage, error)

type AuditOptions struct {
	After string // a next_cursor or skip_cursor from a previous page; "" starts at the beginning
	Limit int     // 1..AuditMaxLimit (1000); 0 uses the bus default (AuditDefaultLimit, 100)
}

type AuditEntry struct {
	MessageID, Sender, ContentSHA256 string
	Seq, Index, PrepareIndex         uint64
	Broadcast                        bool
	Recipients, BusPath              []string
	SentAt                           time.Time
	Size                             int64
}

type AuditPage struct {
	Entries      []AuditEntry
	Stop         string // AuditStopEnd | AuditStopBound | AuditStopTornTail | AuditStopDamaged
	NextCursor   string
	Gaps         int
	SnapshotSize int64
	Tail         *AuditTail // set only for AuditStopTornTail / AuditStopDamaged
}
```

**There is no body field, and there must never be one (invariant 6).** `AuditEntry` holds exactly
the audit record's own fields plus `Index` (position in the trail file; not stable across a
replaced trail — use `MessageID` or `Seq` for identity) and `PrepareIndex` (the WAL prepare index
the message was written under).

**An entry is NOT proof of acceptance.** The bus writes the audit record between the WAL prepare
and the WAL commit, so a crash or an aborted write can leave a record for a message that was never
acknowledged. `PrepareIndex` is what an OFFLINE check pairs with the WAL commit; nothing in this
package calls a message accepted.

**Strict decode, checked against the audit writer's own field rules** (`decodeAuditEntry`): a
missing or unknown key, a null field, an empty or over-long id, a `Recipients` list inconsistent
with `Broadcast`, an empty or over-long `BusPath`, a `ContentSHA256` that is not 64 lowercase hex,
or entries out of index order all fail the call with `client.KindServer` — never a partial
`AuditPage` returned alongside an error. A `404` is `client.KindVersionSkew`: the bus predates
`ADMIN-7` and does not serve the route at all.

**A replaced or truncated trail is `ErrorCodeAuditStreamReplaced` (HTTP 409).** The remedy is to
restart with `After: ""` and de-duplicate on `MessageID` — `AuditFollower` (below) does both.

**401 re-handshakes once, then `KindAuth`**, the same single-retry rule every other `Operator`
method follows through the shared `authed` helper. `Audit` has no idempotency key and no
multi-attempt retry policy — the call writes nothing, so a caller that hits a transient failure
(network error, `503`) simply calls `Audit` again.

**`AuditFollower` (`NewAuditFollower(after, limit)` / `(*AuditFollower).Next(ctx)` /
`.Cursor()`)** is the resume-restart-deduplicate rule packaged for a poller: on
`ErrorCodeAuditStreamReplaced` it restarts from the beginning ONCE within one `Next` call and drops
entries whose `MessageID` was already delivered, remembering up to `MaxAuditFollowerSeen` (65536)
ids (oldest evicted first). A torn tail or damage is returned as a page (`Stop`, `Tail`), never as
an error — the position stays before it, so polling `Next` again re-reads it, and the bus's
`Tail.Alarm` reports a torn tail that persists. `Next` never follows a `SkipCursor` by itself; that
is always the caller's decision. Backs `agent-bus operator audit -follow` and is available to any
embedder for the same reason the rest of `client` is importable (invariant 7).

**Catch-up after a restart: newly delivered ids are held, not remembered, until the re-read
reaches the end.** The call that detects the replacement sets `AuditFollowPage.Restarted` and
begins "catching up": while catching up, every id this run has not seen before is still DELIVERED
(returned in `Entries`) but is only placed in a PENDING list, not yet committed into the
de-duplication memory. Catching up ends — and the whole pending list is committed at once — only
when a re-read reaches a page whose `Stop` is not `AuditStopBound` (i.e. `end`, `torn-tail` or
`damaged`). This exists because committing each id as soon as it is seen would let a large
catch-up re-read EVICT memory of ids from before the restart that the re-read has not reached
yet — the reliability gate reproduced exactly that: on a trail of 65537 records the first version
of this code suppressed nothing at all. One consequence worth knowing: a page delivered DURING
catch-up (not the restart page itself) can still report `Duplicates > 0` against memory held from
before the restart, with `Restarted` false on that page — see `CONTRACTS-CLI.md`'s `operator
audit` human/`--json` output for how that is shown. A second: of a trail of N records, every id
among the LAST `MaxAuditFollowerSeen` delivered before a restart is suppressed on redelivery; an id
OLDER than that can be delivered again — the follower's memory is bounded, not the trail's. A
third: if the trail is replaced AGAIN while catching up, the pending ids are committed to memory
before the new re-read starts, so they are not delivered a second time.

**No secret in, no secret out.** The response carries no token, no key, no certificate
fingerprint, no file path and no listen address — only ids the bus already recorded for routing
(`MessageID`, `Sender`, `Recipients`, `BusPath`). This package does not print them; a caller that
prints them must pass them through `client.TerminalSafe` first, because the trail accepts any bytes
there (`agent-bus operator audit` does).

## Plugin release build — `scripts/build-plugin-release.sh` and `plugins/agent-bus/bin/agent-busctl` (`PLUGIN-17`, 2026-11-15)

`bash scripts/build-plugin-release.sh [--out DIR]` builds `cmd/agent-busctl` for linux/amd64,
linux/arm64, darwin/arm64 and darwin/amd64 (`CGO_ENABLED=0`, `-trimpath`,
`-ldflags "-X main.version=<git describe --tags --always --dirty>"`), stages the git-tracked files of `plugins/agent-bus/` plus the binaries as
`libexec/agent-busctl-<os>-<arch>` in a `mktemp -d` copy (the working tree is never written, and
untracked files cannot ship), and writes
`<DIR>/agent-bus-plugin-<version>.tar.gz` plus `.sha256` (default `DIR` is `dist/`; archive owner is 0/0 with GNU tar). `libexec/` and
`dist/` are gitignored; no binary is tracked. Staging outside the tree keeps
`tests/plugin` (which walks the filesystem) green after a build.

`--check` does the same into a temp output dir, verifies the
digest, unpacks the archive, checks the four binaries exist, runs `status --help` through the
unpacked shim, and runs the shim with a stub `uname` printing `Plan9` to confirm it exits non-zero
with an "unsupported platform" message. Exit 0 and `CHECK OK` on success; any failure prints
`CHECK FAILED: <reason>` and exits 1.

`plugins/agent-bus/bin/agent-busctl` is a POSIX sh shim. It resolves its own directory with
`cd -P`, maps `uname -s` (Linux, Darwin) and `uname -m` (x86_64/amd64, aarch64/arm64) to the
binary name, and `exec`s it with `"$@"`. No `eval`, no environment variable selects the binary.
Unsupported platform: exit 1. Binary missing or not executable: exit 127. A symlinked shim is not
followed to its target; only its directory is resolved physically.

Nothing is uploaded and `marketplace.json` has no archive source: hosting decision D6 is open.

## Live Claude Code check — `scripts/plugin-live-check.sh` (`PLUGIN-20`, 2026-11-16)

`bash scripts/plugin-live-check.sh [--plugin-dir DIR] [--stream-out FILE]` runs one real Claude Code
session with the plugin loaded against a throwaway bus. It builds the plugin with
`build-plugin-release.sh` into a temp dir (or uses `--plugin-dir`), starts a bus with a temp data dir
on a free `127.0.0.1` port, enrols a `--project-scope` receiver and an `--identity` sender, and sends
a nonce message and an injection fixture. It then runs one `claude -p --plugin-dir ...
--include-hook-events --output-format stream-json --verbose --max-turns 1 --model haiku
--no-session-persistence --permission-prompts none`. `--stream-out FILE` copies the raw stream-json.

Assertions: the SessionStart and UserPromptSubmit hooks fired with exit 0; hook output carried the
nonce and the injection text; no literal `${CLAUDE_PLUGIN_ROOT}` or `${CLAUDE_PROJECT_DIR}` in hook
events; the model replied; the nonce is in the reply; no `tool_use` block; the injection marker file
does not exist. The injection result is one model run, not a guarantee.

Credentials: `ANTHROPIC_API_KEY` or `CLAUDE_CODE_OAUTH_TOKEN` from the environment only. The script
never reads credential files. Isolation: `HOME` and `XDG_CONFIG_HOME` point at temp dirs, and
`AGENT_BUS_*`, `CLAUDE_*`, `CLAUDECODE` and `ANTHROPIC_API_KEY` are removed from every child except
the credential passed to `claude`.

Exit codes: 0 PASS, 1 FAIL (an assertion or setup failed), 2 usage, 3 SKIPPED (`claude`, credentials
or a required tool is missing; nothing was checked). It is not part of `go test` and spends one short
haiku run. `scripts/proof-check.sh` reports exit 3 as `verdict=FAIL class=wrapper`, never PASS.

## `client.BusInfo.CompatVersion` and `client.CompatVersion` (`PLUGIN-108`, 2026-12-04)

Adds to the `Info`/`BusInfo` exported API listed in the ADMIN-2 section above (that listing predates the field):

```go
type BusInfo struct{ BusID, Version string; UptimeSeconds float64; Discovery string; CompatVersion int }
const CompatVersion = 1 // the client-API compatibility number this client speaks
```

- `BusInfo.CompatVersion` is the bus's `compat_version` from `GET /v1/info`; `0` when the bus is older than
  PLUGIN-108 and did not send it. `0` means unknown, not incompatible.
- `Info` ignores unknown `/v1/info` fields (only this route); a negative `compat_version` fails with
  `KindServer`. Meaning and bump rule: `DECISIONS.md`, 2026-12-04 PLUGIN-108.
- An embedder built before this change decodes `/v1/info` strictly and gets a `KindServer` error from `Info`
  against a rebuilt bus; rebuild against this `client/` package.

## `scripts/spec-cloud.sh` — bearer token kept out of argv (`PLUGIN-132`, 2026-12-04)

The caller-facing contract is unchanged: same arguments, body on stdout, exit 0 on 2xx, 5 on any other
status, one re-mint and retry on 401. What changed is how the token reaches curl:

- The `Authorization: Bearer` header is written to a mode-0600 `mktemp` file in `${TMPDIR:-/tmp}`
  (`.spec-cloud-hdr.XXXXXX`) and passed as `-H @<file>`. The token is never a command-line argument,
  so `ps` and `/proc/<pid>/cmdline` do not show it.
- The file is removed on exit, including on INT/TERM/HUP. A SIGKILL can leave it behind (mode 0600,
  same token as the 0600 token cache).
- Stdin is untouched, so `-d @-` and piped bodies work as before.
- New exit path: 4 with `spec-cloud: mktemp failed` if the header file cannot be created.
- Test: `bash scripts/spec-cloud-token-argv_test.sh` (fake `curl`/`aws` on PATH; no network). Exit 0
  PASS, 1 FAIL.

## `scripts/spec-cloud.sh` — temp-file and signal hardening (`PLUGIN-133`, 2026-12-04)

Arguments, stdout, and the 0/2/3/4/5 exit codes are unchanged except as listed here.

- The script runs under `umask 077`, so every file it creates or recreates (auth request, header file,
  buffered body, token cache) is 0600. curl itself runs with the caller's umask, so a caller's `-o FILE` is
  created with the same mode as before.
- `${TMPDIR:-/tmp}` that is world-writable without the sticky bit is refused before any file is created:
  exit 4, `spec-cloud: temp directory <dir> is world-writable without the sticky bit (mode <m>); set TMPDIR
  to a private directory`. A TMPDIR that cannot be stat'ed also exits 4.
- Signal exit codes: INT 130, TERM 143, HUP 129 (previously all 130). The header and body files are still
  removed on each.
- When the arguments read stdin (an argument ending `@-` or `<-`, or `-` after `-T`/`--upload-file`/
  `-K`/`--config`), stdin is buffered to a 0600 `.spec-cloud-body.XXXXXX` file in TMPDIR and given to each
  curl attempt as stdin. The 401 retry now resends the same body; before, it sent an empty one. curl's
  arguments are unchanged. If buffering fails: exit 4, `spec-cloud: could not buffer the request body from
  stdin`. A caller that uses `@-` must close stdin (as any `curl -d @-` caller already must).
- SIGKILL cannot be trapped and can leave a `.spec-cloud-hdr.*`, `.spec-cloud-auth.*` or `.spec-cloud-body.*`
  file behind. At startup the script deletes such regular files in TMPDIR (top level only) that the current
  user owns and that were last modified more than 60 minutes ago. Fresher files are left alone because they
  can belong to a running call.
- Test: `bash scripts/spec-cloud-token-argv_test.sh`, now 10 cases (6-10 cover the items above).

## Plugin marketplace publish — `scripts/publish-plugin-marketplace.sh` (`PLUGIN-134`, 2026-12-12)

This closes hosting decision D6 (`DECISIONS.md` 2026-12-12). The line "hosting decision D6 is open"
earlier in this file is superseded; it is left unedited (append-only).

The marketplace lives in a separate public GitHub repo (working name `dodgymike/agent-bus-plugins`).
The script publishes into a local clone of it. It does not push and makes no network call itself;
`go build` can download modules into a cold module cache (checked against `go.sum`).

### Usage

```
bash scripts/publish-plugin-marketplace.sh --repo DIR   # publish into the clone at DIR
bash scripts/publish-plugin-marketplace.sh --check      # end-to-end run against throwaway repos
```

`--check` copies this tree into a throwaway repo on `main`, publishes into a throwaway marketplace
repo under `${TMPDIR:-/tmp}`, asserts the result, then publishes a second commit. Nothing leaves the
temp dir.

### Refusals (exit 1, `publish-plugin-marketplace: REFUSED: ...`, before the build)

- DIR is not the top level of a git work tree.
- DIR is inside the agent-bus tree, contains it, or shares its git directory (another worktree of
  agent-bus).
- The agent-bus tree is dirty (untracked files count) or not on branch `main`.
- DIR is dirty.
- DIR has a symlink at `plugins`, `plugins/agent-bus`, `.claude-plugin`,
  `.claude-plugin/marketplace.json` or `SHA256SUMS` (a write would follow it out of DIR).
- `plugin.json` has no plain version, or the tag name is invalid.
- The tag `agent-bus-v<version>` already exists in DIR (this commit is already published).

The build runs `build-plugin-release.sh` from a `git clone --shared --no-checkout` of this
repository, checked out at the HEAD commit, with `GOWORK=off GOFLAGS=-mod=readonly`. Ignored,
skip-worktree and assume-unchanged files in the working tree therefore cannot reach the binaries,
and a `go.work` above the tree is not used. The clone reads this repository's objects and writes
nothing to it.

After the build it also refuses if the archive digest does not match, the archive holds a
non-regular file, or its file list is not the tracked plugin files plus the four binaries.

### Outputs in DIR

- `plugins/agent-bus/` replaced (removed, then copied from the built archive).
- `.claude-plugin/marketplace.json`: name `agent-bus`, one plugin with source `./plugins/agent-bus`,
  no `version`.
- `SHA256SUMS` at the repo root: four lines, paths `plugins/agent-bus/libexec/agent-busctl-<os>-<arch>`.
- One commit made with an explicit pathspec (`plugins/agent-bus`, `.claude-plugin/marketplace.json`,
  `SHA256SUMS`), and an annotated tag `agent-bus-v<version>` on it. Before committing, the script
  checks that every staged added/modified path is one it wrote.

### Version stamp

The published `plugin.json` has `"version": "<source version>+<12-char agent-bus commit>"`, for
example `0.1.0+da1172710326`. The source `plugin.json` is unchanged. Reason: `DECISIONS.md`
2026-12-12.

### Exit codes

0 success; 1 refused (`REFUSED:`) or `--check` failed (`CHECK FAILED:`); 2 usage error.

### Install and update (users)

```
claude plugin marketplace add dodgymike/agent-bus-plugins
claude plugin install agent-bus@agent-bus
claude plugin update agent-bus@agent-bus
```

Auto-update is off for third-party marketplaces, so users run the `update` command themselves.
Upload to a claude.ai workspace is not supported (the plugin has a top-level `bin/`).

### Release steps (maintainer)

1. Once, by hand: create the public GitHub repo and clone it.
2. From a clean `main` checkout of agent-bus: `bash scripts/publish-plugin-marketplace.sh --repo <clone>`.
3. Review: `git -C <clone> show --stat HEAD`.
4. Push by hand: `git -C <clone> push origin HEAD --follow-tags` (or push `main` and the tag).

### Test

`bash scripts/publish-plugin-marketplace_test.sh` runs the refusal cases against a small throwaway
repo (no Go toolchain needed), then `--check`.

## Plugin release — `scripts/release-plugin.sh` (`PLUGIN-138`, 2026-12-13)

This replaces the "Plugin marketplace publish" section above (`PLUGIN-134`).
`scripts/publish-plugin-marketplace.sh` and its test are deleted. Reason: `DECISIONS.md` 2026-12-13.

The plugin is released as a zip attached to a GitHub Release on `dodgymike/agent-bus`. The
marketplace stays in that repo and its `agent-bus` entry points at the zip. No binary is committed.

### Usage

```
bash scripts/release-plugin.sh --out DIR [--github-repo OWNER/REPO]   # default dodgymike/agent-bus
bash scripts/release-plugin.sh --check                                # end-to-end run on a throwaway copy
```

`--check` copies this tree into a throwaway repo on `main` under `${TMPDIR:-/tmp}`, releases into a
throwaway out dir, asserts the result, then releases a second commit.

### Refusals (exit 1, `release-plugin: REFUSED: ...`, before the build)

- `--github-repo` is not `OWNER/REPO` in GitHub's character set.
- `--out` is inside the agent-bus tree (checked on the physical path, before anything is created),
  its parent does not exist, or it exists and is not a directory.
- The agent-bus tree is dirty (untracked files count), `git status` fails, or it is not on branch `main`.
- `.claude-plugin/marketplace.json` or `.claude-plugin` is a symlink, or the file does not name the
  marketplace `agent-bus` and list exactly one plugin named `agent-bus`.
- `plugin.json` has no plain version (characters outside `0-9A-Za-z.-`), or the tag name is invalid.
- The asset or its `.sha256` already exists in `--out`.
- `zip`, `unzip` or `python3` is missing.

After the clone and before the build it refuses if any committed path under `plugins/agent-bus` has
a mode other than `100644` or `100755` (a symlink would make the build's `cp` copy the file it points
at on the releasing machine). After the build it also refuses if the build archive digest does not
match, the archive holds a non-regular file, or its file list is not the tracked plugin files plus
the four binaries.

### Exit codes

0 success; 1 refused (`REFUSED:`) or `--check` failed (`CHECK FAILED:`); 2 usage error.

### Outputs

- `DIR/agent-bus-plugin-<base>-<sha12>.zip` and `DIR/agent-bus-plugin-<base>-<sha12>.zip.sha256`
  (`sha256sum` format: `<hex>  <asset>`). `<base>` is the source `plugin.json` version, `<sha12>`
  the 12-character HEAD commit.
- `.claude-plugin/marketplace.json` rewritten in the working tree only. The plugin's `source`
  becomes `{"source":"archive","url":"https://github.com/<repo>/releases/download/plugin-v<base>-<sha12>/<asset>","sha256":"<hex>"}`
  and the `version` key is removed. Nothing else in the tree changes. The script does not commit it.

### Zip contents

Exactly the tracked `plugins/agent-bus` files plus `libexec/agent-busctl-{linux,darwin}-{amd64,arm64}`,
with the plugin root at the top of the zip (`.claude-plugin/plugin.json` is a top-level entry), no
directory entries, no symlinks. Modes: 0755 for `bin/agent-busctl` and `libexec/*`, 0644 for the
rest. The zipped `plugin.json` has `"version": "<base>+<sha12>"`; the source `plugin.json` is not
edited.

### Build

From a `git clone --shared` of this repository checked out at the HEAD commit, with git hooks
disabled (`-c core.hooksPath=/dev/null`), using that commit's `build-plugin-release.sh` with
`GOWORK=off GOFLAGS=-mod=readonly`. Ignored, skip-worktree and assume-unchanged files in the working
tree cannot reach the zip. No binary is written into the agent-bus tree. The script makes no
network call and does not commit, tag, push or upload; `go build` can download modules into a cold
module cache (checked against `go.sum`).

### Release steps (maintainer, in order)

1. On a clean `main` whose HEAD is already pushed: `bash scripts/release-plugin.sh --out <dir>`.
2. Upload the asset: `gh release create <tag> <zip> --repo dodgymike/agent-bus --target <commit> --title … --notes …`
   (the script prints the exact command), or use the GitHub web UI.
3. Download the uploaded asset and check its sha256 against `<zip>.sha256`.
4. Commit `.claude-plugin/marketplace.json` on `main` with a pathspec and push. The asset must exist
   BEFORE this push; until it does, installs and updates from the marketplace fail.

### Install and update (users)

```
claude plugin marketplace add dodgymike/agent-bus
claude plugin install agent-bus@agent-bus
claude plugin update agent-bus@agent-bus
```

Auto-update is off for third-party marketplaces, so users run `update` themselves. Upload to a
claude.ai workspace is not supported (the plugin has a top-level `bin/`).

### Test

`bash scripts/release-plugin_test.sh` runs the refusal cases against a small throwaway repo (no Go
toolchain needed), then `--check` with `gh`, `curl` and `wget` replaced by stubs that record calls
and `git` wrapped to log its arguments. It fails if a network tool ran or a git call pushed,
fetched, pulled, tagged or used a remote.

### This machine's dev install

Read-only inspection on 2026-12-13: `known_marketplaces.json` has the marketplace `agent-bus` as a
`directory` source at `/mnt/sdb4/mike/mike/source/agent-bus`. `installed_plugins.json` records
`agent-bus@agent-bus` at `~/.claude/plugins/cache/agent-bus/agent-bus/0.1.0` (version 0.1.0). An
out-of-repo release-update script copies a binary into that cache directory's `libexec`.

Once `marketplace.json` on `main` has the archive source, Claude Code reads that entry from the
directory marketplace. The next `claude plugin update` or install of `agent-bus@agent-bus` then
downloads the zip from GitHub into `cache/agent-bus/agent-bus/<new version>/` instead of using
`./plugins/agent-bus`. Before the asset is uploaded, that update fails. The 0.1.0 cache copy keeps
loading until an update succeeds; after one succeeds, the release-update script's target directory
(0.1.0) is no longer the loaded copy. To run uncommitted plugin changes, use
`claude --plugin-dir <unpacked dir>` (see README).

This is derived from the docs and the records, not observed. Nothing under `~/.claude` was changed.

## Plugin release workflow — `.github/workflows/plugin-release.yml` (PLUGIN-139, 2026-12-13)

Builds the plugin zip, publishes it as a GitHub Release, and commits the rewritten
`.claude-plugin/marketplace.json` to the `marketplace` branch. It never commits to `main`
(`DECISIONS.md` 2026-12-13 PLUGIN-139). It has not run on GitHub yet; the deploy check is
PLUGIN-138-DEPLOY.

**Triggers.** `push` to `main` when one of these paths changes: `plugins/agent-bus/**`,
`cmd/agent-busctl/**`, `client/**`, `go.mod`, `go.sum`, `scripts/build-plugin-release.sh`,
`scripts/release-plugin.sh`, `.claude-plugin/marketplace.json`,
`.github/workflows/plugin-release.yml`; and `workflow_dispatch`. The job runs only on
`refs/heads/main`. Permissions: `contents: write`. One run at a time (`concurrency` group
`plugin-release`, no cancel).

**Steps.**
1. Check out the pushed commit (`persist-credentials: false`).
2. Set up Go from `go.mod`.
3. `bash scripts/release-plugin.sh --ci --out $RUNNER_TEMP/plugin-out --marketplace-out
   $RUNNER_TEMP/marketplace.json --github-repo $GITHUB_REPOSITORY`.
4. Create the release if the tag does not exist, otherwise keep it. Check that the tag points at
   the pushed commit, download the release asset, and require its sha256 to equal the rebuilt one.
   A mismatch fails the job before step 5.
5. Commit `.claude-plugin/marketplace.json` and `README.md` to the `marketplace` branch and push
   `HEAD:refs/heads/marketplace` without force. If the branch already has identical content, no
   commit is made.

**`release-plugin.sh` flags added.**
- `--marketplace-out FILE`: write the rewritten marketplace.json to FILE and leave the tree's copy
  unchanged. Refuses when FILE is inside the tree, already exists, or its parent directory does not
  exist. Valid only with `--out`.
- `--ci`: for the workflow only. Refuses unless `GITHUB_ACTIONS=true`, `GITHUB_REF=refs/heads/main`,
  `GITHUB_SHA` is 40 lowercase hex and equals `HEAD`, and `--marketplace-out` is given. Allows a
  detached `HEAD`. Does not print the manual release steps. Valid only with `--out`.

`--ci` appends these keys to `$GITHUB_OUTPUT`, one per line: `tag`, `asset`, `sha256`, `url`,
`version`, `commit`.

**Names.** Tag `plugin-v<base>-<sha12>`, asset `agent-bus-plugin-<base>-<sha12>.zip` and
`<asset>.sha256` (same as PLUGIN-138). The zip is reproducible per commit and Go toolchain.

**Install and update.**
```sh
claude plugin marketplace add dodgymike/agent-bus#marketplace
claude plugin install agent-bus@agent-bus
claude plugin marketplace update agent-bus
claude plugin update agent-bus@agent-bus
```

**Re-run.** Actions UI "Re-run jobs"; or `workflow_dispatch` on `main`; or
`gh workflow run plugin-release.yml --ref main`. A re-run of a released commit rebuilds the zip,
finds the release, and requires the digests to match.

**Recover a bad release.**
1. `gh release delete <tag> --cleanup-tag --yes` (deletes the release and its tag).
2. Revert the bad commit on the `marketplace` branch with a normal revert commit, pushed without
   force.
3. Re-run the workflow.

**`marketplace` branch content.** `.claude-plugin/marketplace.json` and `README.md` only. The
workflow creates it as an orphan branch (no history from `main`) on the first run.

### `scripts/bus-serve.sh start` — RUN_DIR ownership checks (task ae594fa8, 2026-12-13)

`start` creates `AGENT_BUS_RUN_DIR` (default `/tmp/agent-bus`) and its `bin/` subdirectory mode 0700.
An existing run dir is used only if it is a real directory (not a symlink), owned by the current uid,
with no group/other write bit; otherwise `start` exits 1 before building, and does not chmod or
take over the directory. A symlink at the pidfile, log or binary path is also refused. The pidfile and
log are created with `set -C` (O_EXCL) at mode 0600. Test: `scripts/bus-serve-rundir_test.sh`.
`status` and `stop` are unchanged. A custom `AGENT_BUS_DATA_DIR` outside the run dir is not covered.

### `scripts/bus-serve.sh stop|status` — run-dir checks (task a7135b24, 2026-12-13)

`stop` and `status` apply the same checks as `start` to `AGENT_BUS_RUN_DIR` and its `bin/` subdirectory (not a symlink, a directory, owned by this uid, no group/other write bit) and refuse a symlinked pidfile, before reading the pidfile. A refusal prints the reason on stderr and exits 1; no signal is sent and the pidfile is not removed. A run dir that does not exist counts as "not running" (`stop` exits 0, `status` exits 3). Trailing slashes in `AGENT_BUS_RUN_DIR` are stripped before the checks. Test: `scripts/bus-serve-stopstatus_test.sh`.

## Plugin release hardening (PLUGIN-139-FU-HARDENING, 2026-12-13)

Changes to `.github/workflows/plugin-release.yml` and `scripts/release-plugin.sh`. The reasoning is
in the last section of `DECISIONS.md`. No server, wire, auth or crypto change.

**1. The marketplace branch does not roll back.** The marketplace step pushes to the `marketplace`
branch only when `GITHUB_SHA` equals, or descends from, the commit of the release named by the
branch's current `.claude-plugin/marketplace.json`. The step reads the tag from the release URL,
resolves it with `gh api repos/<repo>/git/ref/tags/<tag>`, and calls
`gh api repos/<repo>/compare/<recorded>...<GITHUB_SHA>`.
- `identical` or `ahead`: push.
- `behind` or `diverged`: print a `::notice::` and exit 0 without pushing.
- Anything else fails the step with exit 1: a URL that cannot be parsed (it must be for this
  repository, with a tag matching `plugin-v[0-9A-Za-z.-]+`), a tag that cannot be resolved or is an
  annotated tag, or an unknown compare status.

**2. `release-plugin.sh --ci` refuses before the build** when `GITHUB_OUTPUT` is unset, empty, does
not exist, is a symlink, or is not a regular file. The error message contains `GITHUB_OUTPUT`. The
release and marketplace steps of the workflow fail when `TAG` or `VERSION` is empty.

**3. Tag check.** The release step reads `gh api repos/<repo>/git/ref/tags/$TAG` (an exact
`refs/tags/` match). The tag must be a lightweight tag whose object is `GITHUB_SHA`. The previous
`commits/$TAG` lookup could also resolve a branch of the same name.

**4. No-tags build clone.** `release-plugin.sh` builds in `git clone --shared --no-tags` with
`core.abbrev=12` and refuses if the clone has any tag. The version stamped into the binaries is
therefore always the 12-character commit sha, whatever tags the workflow fetched.
`build-plugin-release.sh` is unchanged.

**Recovery when the marketplace step fails because the tag the branch names was deleted or is
annotated.** Either re-create the tag as a lightweight tag on the commit that release was built from,
or push a correct `.claude-plugin/marketplace.json` to the `marketplace` branch by hand (normal
push, no force). Then re-run the workflow.

**Open on the task.** Item 7: `go.mod` pins go 1.19, which is end of life. Not changed.

### Operator action (not applied)

This ruleset has NOT been applied. It needs a token with repository administration permission, so
it is for the repository owner to run. It blocks branch deletion and force-push
(non-fast-forward) on `main` and `marketplace` for everyone; it has no bypass actors. The workflow's
push and the maintainer's `main` push loop are fast-forward pushes and are not affected.

```
gh api --method POST repos/dodgymike/agent-bus/rulesets --input - <<'EOF'
{
  "name": "protect main and marketplace",
  "target": "branch",
  "enforcement": "active",
  "conditions": {"ref_name": {"include": ["refs/heads/main", "refs/heads/marketplace"], "exclude": []}},
  "rules": [{"type": "deletion"}, {"type": "non_fast_forward"}]
}
EOF
gh api repos/dodgymike/agent-bus/rulesets --jq '.[] | [.id, .name, .enforcement] | @tsv'
```

The second command lists the rulesets; the new one should appear with enforcement `active`.

## Plugin UI skills and `skill-guard.sh` (`PLUGIN-140`, 2026-12-13)

Four user-only skills run the plugin's own binary by absolute path through skill shell injection.
Each has `disable-model-invocation: true`. Every injected command is
`"${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" --json --project-scope "${CLAUDE_PROJECT_DIR}" <tail> || true`
(`|| true` so the CLI's JSON, which carries `exit_code`, reaches the model instead of aborting the skill).

| Skill | `argument-hint` | `<tail>` | `allowed-tools` (Bash prefix after the common head) |
|---|---|---|---|
| `pin` | `<bus-id>.<agent-id> <fingerprint>` | `trust add '$id' --fingerprint '$fingerprint'` | `trust add *` |
| `pin-key` | `<bus-id>.<agent-id> <fingerprint> <public-key>` | `trust add '$id' --fingerprint '$fingerprint' --public-key '$key'` | `trust add *` |
| `wake-allow` | `<bus-id>.<agent-id>` | `wake-senders add '$id'` | `wake-senders add *` |
| `adopt` | `<store-dir>` | `adopt --from '$dir'` | `adopt *` |

The full grant is `Bash("${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" --json --project-scope "${CLAUDE_PROJECT_DIR}" <verb> *)`.
`pin` and `pin-key` exist separately because the CLI refuses `--public-key ''` and a missing named
argument expands to an empty string.

**`hooks/hooks.json` entry.** Event `PreSkillShellCommand`, matcher `Bash|PowerShell`, command
`/bin/sh` with args `${CLAUDE_PLUGIN_ROOT}/hooks/skill-guard.sh`, `${CLAUDE_PLUGIN_ROOT}`,
`${CLAUDE_PROJECT_DIR}`, `timeout` 5, `onFailure` `block`. Needs Claude Code 2.1.332 or later.

**Allow-shapes** (`plugins/agent-bus/hooks/skill-guard.sh`, header is the contract). For
`command_name` `agent-bus:pin`, `agent-bus:pin-key`, `agent-bus:wake-allow` or `agent-bus:adopt` with
`command_source` `plugin`, the hook allows only when `invoked_by` is `user`, `tool_name` is `Bash`, and
`tool_input.command` is exactly the template above, where `<root>` and `<project>` equal the hook's two
arguments and:
- `<id>`: `[a-z0-9][a-z0-9._-]*`, at most 255 bytes, with a dot that is not the last character.
- `<fp>`: exactly 64 characters `0-9a-f`.
- `<key>`: exactly 43 characters `A-Za-z0-9+/` followed by one `=`.
- `<dir>`: starts with `/`, at most 4096 bytes, only `A-Za-z0-9`, space and `. _ / @ + , : ~ -`.

**Deny rules.** Everything else from those four skills is denied. For any other skill, the hook denies
when the command names `agent-busctl` (any case) and allows otherwise, so another skill cannot pin,
unpin, add a wake sender or adopt through an injected command. Input that names neither `agent-busctl`
nor an `agent-bus:` skill and has no `\u` escape is allowed before parsing.

**Exit codes.** 0 = allow, no output. 2 = deny, reason on stderr, ending
`(skill-guard.sh, PLUGIN-140)`; the command does not run and the skill loads with
`[not run: blocked by hook: <reason>]` in its place.

**Fail closed.** Input that cannot be parsed, a missing field, a missing or unsafe `<root>` or
`<project>`, or an awk failure is a deny. `onFailure: "block"` also blocks the command on a hook crash
or timeout.

**`store-guard.sh` is unchanged.** It still denies the model's own Bash call for `trust add`,
`wake-senders add` and `adopt --from`, including the exact injected command while a skill's
`allowed-tools` grant is active.

**Tests.** `tests/plugin/skillguard_test.go` `TestSkillGuard` (the hook's allow and deny cases);
`tests/plugin/uiskills_test.go` `TestPluginUISkills` (skill frontmatter, templates, grants),
`TestStoreGuardDeniesUISkillCommands` (store-guard denies the injected commands from the model) and
`TestNoUserTypedBangLines` (`trust` and `join` print slash commands, no `!` lines).

The decision and the Claude Code behaviour it relies on are in `DECISIONS.md` ("2026-12-13 — PLUGIN-140").

## Plugin release version scheme (PLUGIN-141, 2026-12-13)

Replaces the **Names** paragraph of "Plugin release workflow" above, the zipped `plugin.json`
version `<base>+<sha12>` under "Zip contents", and the PLUGIN-138 rule that the marketplace entry
sets no `version`.

**Version.** `X.Y.(Z + N)`: `X.Y.Z` is the plain version in the source
`plugins/agent-bus/.claude-plugin/plugin.json` (`0.1.0` today) and `N` is
`git rev-list --count <commit>`, every commit reachable from the released commit. A plain semver
with no `+` build metadata; a descendant commit always gets a greater version, and the same commit
always gets the same version.

**Names.** Tag `plugin-v<version>`, asset `agent-bus-plugin-<version>.zip` and `<asset>.sha256`.
Release title `agent-bus plugin <version> (<sha12>)`; the notes name the full commit sha.

**Same string in three places.** The zipped `.claude-plugin/plugin.json` `version`, the
`marketplace` branch's entry `version`, and the tag. (`claude plugin validate` warns when both
`plugin.json` and the entry set a version; they are identical here.)

**`release-plugin.sh` refusals added.** The repository is shallow (the count would be short); the
source `plugin.json` version is not a plain `X.Y.Z` (no pre-release, build suffix or leading zero).
The workflow's checkout uses `fetch-depth: 0` for this. `$GITHUB_OUTPUT` keys are unchanged; `version`
is now the plain version.

**Roll-back guard tag forms.** The marketplace step accepts a previous tag of `plugin-vX.Y.Z` or the
older `plugin-v0.1.0-<sha12>`; any other form fails the step without pushing.

**Update an installed plugin.** Auto-update is off by default for this marketplace (Claude Code
turns it on by default only for Anthropic's official marketplaces). Either run:
```sh
claude plugin marketplace update agent-bus
claude plugin update agent-bus@agent-bus
```
and start a new session or run `/reload-plugins`, or turn on auto-update for the `agent-bus`
marketplace under `/plugin` > Marketplaces. `claude plugin marketplace update` on its own refreshes
the listing but does not update the installed plugin.

## Wake waiter hook: `watch --signal --rewake` (`PLUGIN-142`, 2026-12-13)

**hooks.json.** SessionStart and Stop each gain one exec-form command hook:
`${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl watch --signal --rewake --for 59m --project-scope
${CLAUDE_PROJECT_DIR}`, `"asyncRewake": true`, `"timeout": 3600`. It is the only asyncRewake hook; no
hook sets `async`. `monitors/monitors.json` is unchanged (`watch --signal --project-scope .`).

**CLI contract.** `agent-busctl watch --signal --rewake --for <dur>`; `--for` required, above 0, at most
24h; no other watch flag. Reads with the non-parking inbox peek (GET /v1/messages; never /v1/wait)
at start and every 20s. Exit 2: a wake; stderr is exactly the wake line `agent-bus: N new message(s)
from <ids>. Run agent-busctl inbox --wake-read to read them.`; stdout empty. Exit 0: no wake (`--for`
elapsed, no identity — exits at once, the store directory is not created — or superseded by a newer
waiter). Exit 1: any failure, including a bad flag or a recovered panic. It never exits 2 otherwise,
except for a Go runtime fatal error, which cannot be recovered. Global flags (`--project-scope`,
`--identity`) apply; `--json` is ignored. On a wake, buffered diagnostics and store/client warnings
are dropped so stderr is only the wake line.

**One waiter per store.** The newest waiter wins. Two sessions sharing one project store share one
waiter (the session that ended a turn last); an idle session stops being woken by this path once the
other session ends a turn. The monitor, where it runs, is per session.

**Store files (credential store directory).**
- `wake-announced.json` — `{"version":1,"ids":[...]}`, server-minted message ids only, at most 1024
  (oldest dropped), mode 0600, replaced by temp file + rename. Written by every wake path after a
  wake it made.
- `wake-announced.lock` — flock taken by every wake path around read, wake and record (2s wait).
- `wake-rewake.owner` — the newest rewake waiter's random token; an older waiter stops when it differs.

**Behaviour changes for existing paths.** `watch --signal` (monitor) and `inbox --hook-context Stop`
announce only messages no wake path has announced; the Stop hook no longer repeats an announcement for
a message that is still unread. SessionStart (with `--project-scope`) ends with: "The agent-bus plugin
is configured to wake this session when a wake-allowlisted sender writes: through a plugin monitor
where this client runs plugin monitors, and through a background hook started at session start and
after each turn. Do not start a wake watcher of your own." This replaces the PLUGIN-87 clause ("The
plugin starts a wake watcher for this session; do not start another.") quoted in CONTRACTS-CLI.md.
