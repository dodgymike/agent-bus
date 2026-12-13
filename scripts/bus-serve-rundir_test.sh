#!/usr/bin/env bash
# scripts/bus-serve-rundir_test.sh — pins the RUN_DIR ownership/mode/symlink
# checks in bus-serve.sh start. Throwaway dirs under /tmp only; never data/.
# Refusal cases fail before the build, so they are fast. The fresh-dir case
# runs a real start/stop on a free loopback port.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd)"
BUS_SERVE="${BUS_SERVE:-${SCRIPT_DIR}/bus-serve.sh}"

fail() { echo "FAIL: $*" >&2; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/bus-serve-rundir.XXXXXX")" || fail "mktemp"
cleanup() { AGENT_BUS_RUN_DIR="${WORK}/fresh" "$BUS_SERVE" stop >/dev/null 2>&1; chmod -R u+rwX "$WORK" 2>/dev/null; rm -rf "$WORK"; }
trap cleanup EXIT

# expect_refused NAME RUN_DIR PATTERN — start must exit non-zero, print PATTERN,
# and not have gone on to build (no binary).
expect_refused() {
  local name="$1" dir="$2" pat="$3" out rc
  out="$(AGENT_BUS_RUN_DIR="$dir" AGENT_BUS_LISTEN="127.0.0.1:1" "$BUS_SERVE" start 2>&1)"; rc=$?
  [[ $rc -ne 0 ]] || fail "${name}: start exited 0: ${out}"
  echo "$out" | grep -qF "$pat" || fail "${name}: output lacks '${pat}': ${out}"
  [[ ! -e "$dir/bin/agent-bus" ]] || fail "${name}: start went on to write into the dir"
  echo "PASS: ${name}"
}

# 1. symlinked RUN_DIR
mkdir -m 700 "${WORK}/real"
ln -s "${WORK}/real" "${WORK}/link"
expect_refused "symlinked run dir" "${WORK}/link" "it is a symlink"

# 2. group-writable and other-writable RUN_DIR
mkdir "${WORK}/gw"; chmod 770 "${WORK}/gw"
expect_refused "group-writable run dir" "${WORK}/gw" "group/other writable"
mkdir "${WORK}/ow"; chmod 707 "${WORK}/ow"
expect_refused "other-writable run dir" "${WORK}/ow" "group/other writable"

# 3. foreign-owned RUN_DIR: chown needs root, so use an existing root-owned dir.
if [[ "$(id -u)" -ne 0 && -d /usr && "$(stat -c %u /usr 2>/dev/null)" == "0" ]]; then
  out="$(AGENT_BUS_RUN_DIR=/usr AGENT_BUS_LISTEN="127.0.0.1:1" "$BUS_SERVE" start 2>&1)"; rc=$?
  [[ $rc -ne 0 ]] || fail "foreign-owned run dir: start exited 0"
  echo "$out" | grep -qF "is owned by uid 0" || fail "foreign-owned run dir: ${out}"
  echo "PASS: foreign-owned run dir (/usr)"
else
  echo "SKIP: foreign-owned run dir (running as root, or /usr not root-owned)"
fi

# 4. pidfile symlink in an otherwise valid dir
mkdir -m 700 "${WORK}/pl"
echo victim > "${WORK}/victim"
ln -s "${WORK}/victim" "${WORK}/pl/agent-bus.pid"
expect_refused "pidfile symlink" "${WORK}/pl" "it is a symlink"
[[ "$(cat "${WORK}/victim")" == "victim" ]] || fail "pidfile symlink target was modified"

# 5. fresh run dir is created 0700 and a real start works
port=$((20000 + RANDOM % 20000))
command -v openssl >/dev/null 2>&1 || { echo "UNVERIFIABLE: openssl missing" >&2; exit 3; }
out="$(AGENT_BUS_RUN_DIR="${WORK}/fresh" AGENT_BUS_LISTEN="127.0.0.1:${port}" "$BUS_SERVE" start 2>&1)" || fail "fresh dir: start failed: ${out}"
[[ "$(stat -c %a "${WORK}/fresh")" == "700" ]] || fail "fresh run dir mode is $(stat -c %a "${WORK}/fresh"), want 700"
[[ -f "${WORK}/fresh/agent-bus.pid" && ! -L "${WORK}/fresh/agent-bus.pid" ]] || fail "fresh dir: pidfile not a regular file"
echo "PASS: fresh run dir created 0700, start succeeds"
