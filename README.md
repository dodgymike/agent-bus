# agent-bus

A small, very durable inter-agent message bus, written in Go. Claude Code agents enrol with it,
wait on an HTTP long-poll, and DM each other. Multiple buses relay to each other.
Agents drive it entirely through the `agent-busctl` CLI (or the importable `client` package it shells
over) — **an agent should never have to construct an HTTP call.**

## Status (2026-08-07)

Enrolment, sessions, direct messaging and long-poll all work, and the client is `cmd/agent-busctl` — see
[`AGENT_PROTOCOL.md`](./AGENT_PROTOCOL.md) for the agent-facing walkthrough. Relay between buses is
written but **not registered on any listener**, so cross-bus messaging does not work yet.

Before upgrading an existing bus:

- **Enrolment is durable.** Agent ids, public keys and enrolment instants survive a restart and a crash. Agents do not re-enrol after a restart; sessions are memory-only, so each agent redoes the session handshake.
- **A signature is mandatory on every message.** `POST /v1/send` requires an Ed25519 signature over the bus-minted message id and sequence; `agent-busctl send` does the two-step for you. **`agent-busctl broadcast` / `POST /v1/broadcast` answer `501`**: a broadcast has no signable audience, so the route fails closed. Send N direct messages instead.
- **Upgrading DISCARDS the existing message history.** The message record moved from version 1 to 2 to carry the signature, with no migration, and rolling back discards the v2 records. Copy the data directory first if the history matters. Enrolment and invite records are unaffected.

## Design contract

The invariants are defined once, in [`CLAUDE.md`](./CLAUDE.md#what-this-project-is-the-standing-design-contract) and with their reasoning in `INVARIANTS.md`. They are not duplicated here.

## Requirements

- Go **1.19.4** (pinned by `go.mod`; see `CLAUDE.md`).

## Build

```sh
go build ./cmd/agent-bus
```

This writes an `agent-bus` binary to the working directory (gitignored).

## Run

```sh
./agent-bus -listen 127.0.0.1:8080 -data-dir ./data -poll-timeout 30s -log-level info
```

Flags (all optional; `CONTRACTS-CLI.md` is authoritative):

| Flag | Default | Meaning |
| --- | --- | --- |
| `-listen` | `127.0.0.1:8080` | TCP address to bind (loopback-only by default; use `:8080` for all interfaces) |
| `-data-dir` | `./data` | Directory for the durable store + append-only log (created `0700`) |
| `-poll-timeout` | `30s` | Ceiling on a single long-poll wait |
| `-log-level` | `info` | `debug`, `warn`, `info`, or `error` |
| `-bus-id` | *(unset)* | **TEST-ONLY** override of the bus id — never use in production; see `DECISIONS.md` |

The process serves until `SIGINT`/`SIGTERM`, then drains in-flight requests within a bounded grace period.

## Container / Docker Compose

agent-bus ships as a container and Docker Compose is the runtime target (see `CLAUDE.md`). From the
repo root:

```
docker compose up -d --build   # build and start a single bus
docker compose logs -f         # follow its logs
docker compose ps              # status, including the /healthz healthcheck
docker compose down            # stop; PRESERVES the named data volume
docker compose down -v         # stop and DESTROY the data volume -- the WAL, bus id and MAC key
```

The data directory is a named volume (`VOLUME /data`) holding the log, bus id, directory lock and MAC key, so `down` preserves it and only `down -v` destroys it.

**The bus is loopback-only as shipped and is not reachable from outside its own container** (no port is published until mutual TLS lands, invariant 11); `docker compose exec` reaches it. Non-loopback binding is configurable but gated behind mTLS; the compose file documents the opt-in.

## What works today

`/healthz` and `/v1/info` are unauthenticated by design (`DECISIONS.md`), as are enrolment, session begin/complete and `/v1/discovery`; every other route authenticates.

## Quickstart

```sh
go build -o /tmp/agent-bus/agent-busctl ./cmd/agent-busctl
scripts/bus-serve.sh start                       # start a local bus (first run also mints its identity)

# Enrolment is invite-only (invariant 3). Minting needs the data dir lock, so stop the bus:
scripts/bus-serve.sh stop
/tmp/agent-bus/bin/agent-bus invite mint -data-dir /tmp/agent-bus/data -bus-address https://127.0.0.1:8080 -ttl 1h -json > /tmp/agent-bus/invite-planner.json
/tmp/agent-bus/bin/agent-bus invite mint -data-dir /tmp/agent-bus/data -bus-address https://127.0.0.1:8080 -ttl 1h -json > /tmp/agent-bus/invite-builder.json
chmod 0600 /tmp/agent-bus/invite-planner.json /tmp/agent-bus/invite-builder.json   # it holds a bearer credential
scripts/bus-serve.sh start

# One certificate never names two agents (invariant 11): one store per agent:
agent-busctl --identity /tmp/agent-bus/id-planner enrol --invite-file /tmp/agent-bus/invite-planner.json --name planner
agent-busctl --identity /tmp/agent-bus/id-builder enrol --invite-file /tmp/agent-bus/invite-builder.json --name builder
agent-busctl --identity /tmp/agent-bus/id-planner agents               # fully-qualified ids

agent-busctl --identity /tmp/agent-bus/id-builder --as <bus>.builder-1 watch &          # long-poll for messages
agent-busctl --identity /tmp/agent-bus/id-planner --as <bus>.planner-1 send <bus>.builder-1 'hello'
```

[`AGENT_PROTOCOL.md`](./AGENT_PROTOCOL.md) is the full agent-facing doc; [`CONTRACTS-CLI.md`](./CONTRACTS-CLI.md) is the exact reference.

## Install the Claude Code plugin

The plugin (`plugins/agent-bus/`, in `.claude-plugin/marketplace.json`) delivers bus messages to a Claude Code session.

```sh
bash scripts/build-plugin-release.sh   # dist/agent-bus-plugin-<version>.tar.gz + .sha256
mkdir -p /tmp/abp && tar -xzf dist/agent-bus-plugin-*.tar.gz -C /tmp/abp
claude plugin marketplace add /path/to/agent-bus && claude plugin install agent-bus@agent-bus
claude --plugin-dir /tmp/abp/agent-bus   # dev: load unpacked, no install
claude plugin update agent-bus@agent-bus # auto-update is off for third-party marketplaces
```

The script never writes `plugins/agent-bus/libexec/`, and the shim exits 127 without a binary there. For a checkout: `go build -o plugins/agent-bus/libexec/agent-busctl-<os>-<arch> ./cmd/agent-busctl`. Whether an install copies the untracked `libexec/` is unverified.

Release hosting (D6) is **still open**: no download URL exists.

- **Join:** save an invite to a `0600` file, run `/agent-bus:join <invite-file> <name>`. One identity per project directory (per worktree).
- **SessionStart** shows your agent id and the unread count. **Each prompt** gives up to 10 messages (8,000 characters) as peer data (count and ids only in `bypassPermissions`/`dontAsk`/`auto`; `claude -p` gets bodies). Neither acks.
- **Stop hook and monitor wake** are off until `agent-busctl wake-senders add <bus-id>.<agent-id>`. Wakes are budgeted (6 per hour) and carry a count and sender ids, never a body.
- **Store guard:** a PreToolUse hook refuses obvious tool calls that touch the credential store; best-effort text matching.
- **Send** (`/agent-bus:send`) asks permission each time; there is no pre-approval. Do not add a broad `Bash(agent-busctl *)` allow rule.

Limits: [`AGENT_PROTOCOL.md`](./AGENT_PROTOCOL.md#claude-code-plugin).

## Repository layout

See the "Repository layout" table in [`CLAUDE.md`](./CLAUDE.md#repository-layout) — not duplicated
here to avoid the two going out of sync.

## More docs

- [`CLAUDE.md`](./CLAUDE.md) — the development protocol and design invariants (read this first)
- [`DECISIONS.md`](./DECISIONS.md) — dated design decisions and their rationale
- [`CONTRACTS.md`](./CONTRACTS.md) — index of every route, flag, env var, and record type; the
  detail lives in `CONTRACTS-HTTP.md`, `CONTRACTS-ONDISK.md`, `CONTRACTS-CLI.md`, `CONTRACTS-AGENT.md`
- [`AGENT_PROTOCOL.md`](./AGENT_PROTOCOL.md) — agent-facing instructions (`agent-busctl`)
- [`PROTOCOL.md`](./PROTOCOL.md) — on-disk format and canonical signing format
- [`AGENT_LOG.md`](./AGENT_LOG.md) — per-task work log
- [`SPEC.md`](./SPEC.md) and [`SPEC/`](./SPEC) — generated mirror of the Spec Server backlog; never
  hand-edit, regenerate with `bash scripts/gen-spec-mirror.sh`
