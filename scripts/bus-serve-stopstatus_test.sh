#!/usr/bin/env bash
# scripts/bus-serve-stopstatus_test.sh — pins that bus-serve.sh stop/status apply
# the same run-dir checks as start, and the extra start refusals (symlinked log
# or binary, bad bin/ subdir, sticky 1777 run dir, trailing-slash symlink).
# Throwaway dirs under /tmp only; never data/. No build or bus is started.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd)"
BUS_SERVE="${BUS_SERVE:-${SCRIPT_DIR}/bus-serve.sh}"

fail() { echo "FAIL: $*" >&2; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/bus-serve-stopstatus.XXXXXX")" || fail "mktemp"
VICTIM=""
cleanup() { [[ -n "$VICTIM" ]] && kill "$VICTIM" 2>/dev/null; chmod -R u+rwX "$WORK" 2>/dev/null; rm -rf "$WORK"; }
trap cleanup EXIT

# run SUB DIR — prints output, sets RC.
run() { OUT="$(AGENT_BUS_RUN_DIR="$2" AGENT_BUS_LISTEN="127.0.0.1:1" "$BUS_SERVE" "$1" 2>&1)"; RC=$?; }

# expect_refused SUB NAME DIR PATTERN
expect_refused() {
  run "$1" "$3"
  [[ $RC -ne 0 ]] || fail "$2 ($1): exited 0: ${OUT}"
  grep -qF "$4" <<<"$OUT" || fail "$2 ($1): output lacks '$4': ${OUT}"
  echo "PASS: $2 ($1)"
}

# A live process stands in for "another user's chosen pid".
sleep 300 & VICTIM=$!

# 1. forged pidfile in group-writable and other-writable dirs: stop/status refuse,
#    the process is not signalled, the pidfile is not removed.
for mode in 770 707 1777; do
  d="${WORK}/forged${mode}"
  mkdir "$d"; echo "$VICTIM" > "$d/agent-bus.pid"; chmod "$mode" "$d"
  for sub in stop status; do
    expect_refused "$sub" "forged pidfile, run dir mode ${mode}" "$d" "group/other writable"
  done
  kill -0 "$VICTIM" 2>/dev/null || fail "mode ${mode}: stop signalled the victim"
  [[ -f "$d/agent-bus.pid" ]] || fail "mode ${mode}: pidfile was removed"
done

# 2. forged pidfile in a foreign-owned dir (/usr is root-owned; no pidfile there,
#    so only the refusal itself is checked).
if [[ "$(id -u)" -ne 0 && "$(stat -c %u /usr 2>/dev/null)" == "0" ]]; then
  for sub in stop status; do expect_refused "$sub" "foreign-owned run dir" /usr "is owned by uid 0"; done
else
  echo "SKIP: foreign-owned run dir"
fi

# 3. symlinked run dir, with and without trailing slash; symlinked pidfile.
mkdir -m 700 "${WORK}/real"; ln -s "${WORK}/real" "${WORK}/link"
for sub in stop status start; do
  expect_refused "$sub" "symlinked run dir" "${WORK}/link" "it is a symlink"
  expect_refused "$sub" "symlinked run dir, trailing slash" "${WORK}/link/" "it is a symlink"
  expect_refused "$sub" "symlinked run dir, double trailing slash" "${WORK}/link//" "it is a symlink"
done
mkdir -m 700 "${WORK}/pl"; ln -s "${WORK}/real" "${WORK}/pl/agent-bus.pid"
for sub in stop status; do expect_refused "$sub" "symlinked pidfile" "${WORK}/pl" "it is a symlink"; done

# 4. bad bin/ subdir (group-writable, symlink).
mkdir -m 700 "${WORK}/b1"; mkdir -m 770 "${WORK}/b1/bin"; chmod 770 "${WORK}/b1/bin"
for sub in stop status start; do expect_refused "$sub" "group-writable bin dir" "${WORK}/b1" "group/other writable"; done
mkdir -m 700 "${WORK}/b2"; ln -s "${WORK}/real" "${WORK}/b2/bin"
for sub in stop status start; do expect_refused "$sub" "symlinked bin dir" "${WORK}/b2" "it is a symlink"; done

# 5. start: symlinked log, symlinked binary, sticky 1777 run dir.
mkdir -m 700 "${WORK}/l1"; echo keep > "${WORK}/victim"; ln -s "${WORK}/victim" "${WORK}/l1/agent-bus.log"
expect_refused start "symlinked log" "${WORK}/l1" "it is a symlink"
[[ "$(cat "${WORK}/victim")" == "keep" ]] || fail "log symlink target was modified"
mkdir -m 700 "${WORK}/x1"; mkdir -m 700 "${WORK}/x1/bin"; ln -s "${WORK}/victim" "${WORK}/x1/bin/agent-bus"
expect_refused start "symlinked binary" "${WORK}/x1" "it is a symlink"
mkdir "${WORK}/st"; chmod 1777 "${WORK}/st"
expect_refused start "sticky 1777 run dir" "${WORK}/st" "group/other writable"

# 6. a missing run dir is "not running", not an error, and is not created.
run stop "${WORK}/absent"
[[ $RC -eq 0 && ! -e "${WORK}/absent" ]] || fail "absent run dir: rc=${RC} out=${OUT}"
run status "${WORK}/absent"
[[ $RC -eq 3 && ! -e "${WORK}/absent" ]] || fail "absent run dir status: rc=${RC} out=${OUT}"
echo "PASS: absent run dir"
