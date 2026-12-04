#!/usr/bin/env bash
# scripts/bus-serve-start-output_test.sh — pins what `bus-serve.sh start`
# tells the operator to do next.
#
# Enrolment is invite-only (invariant 3), so the bare
# `agent-busctl enrol --bus ... --bus-fingerprint ... --name ...` form gets a
# 403. `start` must print the invite form instead. This runs the real script
# (BUS_SERVE overrides the path under test) against a throwaway run dir and a
# free loopback port, and asserts on the printed text.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd)"
BUS_SERVE="${BUS_SERVE:-${SCRIPT_DIR}/bus-serve.sh}"

fail() { echo "FAIL: $*" >&2; exit 1; }

command -v openssl >/dev/null 2>&1 || { echo "UNVERIFIABLE: openssl missing, start would not print the enrol lines" >&2; exit 3; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/bus-serve-out.XXXXXX")" || fail "mktemp"
export AGENT_BUS_RUN_DIR="${WORK}/run"
port=$((20000 + RANDOM % 20000))
export AGENT_BUS_LISTEN="127.0.0.1:${port}"
cleanup() { "$BUS_SERVE" stop >/dev/null 2>&1; rm -rf "$WORK"; }
trap cleanup EXIT

out="$("$BUS_SERVE" start 2>&1)" || fail "start exited non-zero: ${out}"

echo "$out" | grep -qF 'agent-busctl enrol --invite-file invite.json --name <name>' \
  || fail "start output has no invite-form enrol line: ${out}"
echo "$out" | grep -qF 'enrolling requires an invite' \
  || fail "start output does not say enrolment requires an invite: ${out}"
echo "$out" | grep -qF 'invite mint -data-dir' \
  || fail "start output does not show how to mint an invite: ${out}"
echo "$out" | grep -qE '\( umask 077; .* invite mint .* > invite\.json \)' \
  || fail "start output does not mint invite.json under umask 077: ${out}"
if echo "$out" | grep -q 'chmod 0600 invite.json'; then
  fail "start output still creates invite.json before a chmod: ${out}"
fi
if echo "$out" | grep -qE 'enrol --bus|--bus-fingerprint'; then
  fail "start output still prints the bare enrol --bus form: ${out}"
fi
echo "PASS: bus-serve.sh start prints the invite-form enrol guidance"
