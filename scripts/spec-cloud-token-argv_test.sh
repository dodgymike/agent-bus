#!/usr/bin/env bash
# scripts/spec-cloud-token-argv_test.sh — pins that scripts/spec-cloud.sh never
# puts the Cognito bearer token on curl's command line (PLUGIN-132).
#
# Anything in argv is readable by every local user through `ps` or
# /proc/<pid>/cmdline for the life of the call. The wrapper must hand the
# Authorization header to curl some other way, and the request must still carry
# it.
#
# The test runs the real wrapper (SPEC_CLOUD under test, overridable) with a
# fake `curl` and a fake `aws` first on PATH, fake credentials, a throwaway
# token cache and a throwaway TMPDIR. The fake curl records its argv, its stdin
# and the content of every file it was handed (-H @file, -K/--config file). The
# token values are random per run and are never real credentials.
#
# Cases:
#   1. GET: token absent from argv; the header reaches curl through a file.
#   2. POST with a piped body (-d @-): body reaches curl's stdin unchanged.
#   3. POST with -d @/path body file: still works, still no token in argv.
#   4. 401 refresh: the wrapper re-mints (fake aws), retries with the new
#      token, and neither token appears in argv; the cache is rewritten 0600.
#   5. No header file is left behind in TMPDIR after any of the runs.
# PLUGIN-133 cases:
#   6. umask: under a caller umask of 022, a 401 retry that has to RECREATE the
#      header file (the fake curl deletes it) still hands curl a 0600 file.
#   7. TMPDIR world-writable without the sticky bit is refused before any file
#      is created or curl runs; the same directory with the sticky bit works.
#   8. TERM exits 143 and HUP exits 129, and the header file is still removed.
#   9. A 401 retry after `-d @-` resends the piped body (stdin is buffered to a
#      0600 temp file), and that temp file is removed.
#  10. Startup removes stale (>60 min) .spec-cloud-hdr.* files owned by the
#      user, and leaves fresh ones and unrelated files alone.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd)"
SPEC_CLOUD="${SPEC_CLOUD:-${SCRIPT_DIR}/spec-cloud.sh}"

fail() { echo "FAIL: $*" >&2; exit 1; }

WORK="$(mktemp -d "${TMPDIR:-/tmp}/spec-cloud-argv.XXXXXX")" || fail "mktemp"
trap 'rm -rf "$WORK"' EXIT
mkdir -p "$WORK/bin" "$WORK/rec" "$WORK/tmp"

OLD_TOK="oldtok-$RANDOM$RANDOM-$$"
NEW_TOK="newtok-$RANDOM$RANDOM-$$"

# Fake credentials: the wrapper sources this file. Dummy values only.
cat >"$WORK/creds.env" <<'EOF'
SPEC_CLOUD_CLIENT_ID=fake-client
SPEC_CLOUD_USERNAME=fake-user
SPEC_CLOUD_PASSWORD=fake-password
SPEC_CLOUD_REGION=us-east-1
EOF

# Fake aws: `initiate-auth` prints the NEW token (used only by the 401 case).
cat >"$WORK/bin/aws" <<EOF
#!/usr/bin/env bash
printf '%s\n' '$NEW_TOK'
EOF

# Fake curl. Per call N it writes rec/argv.N (NUL-separated argv), rec/stdin.N,
# rec/handed.N (contents of every file handed via -H @f or -K f / --config f,
# '-' meaning stdin) and rec/modes.N (octal mode of each handed file). It
# answers 401 when the handed header carries the OLD token and the test asked
# for a 401 (FAKE_401=1), else 200. FAKE_DELHDR=1 makes it delete the -H @file
# when it answers 401 (so the retry must recreate it); FAKE_SLEEP=N makes it
# sleep N seconds after recording argv.
cat >"$WORK/bin/curl" <<'EOF'
#!/usr/bin/env bash
rec="$FAKE_REC"
n=$(( $(cat "$rec/count" 2>/dev/null || echo 0) + 1 )); echo "$n" >"$rec/count"
printf '%s\0' "$@" >"$rec/argv.$n"
: >"$rec/handed.$n"; : >"$rec/modes.$n"
stdin_used=0
prev=""
hfile=""
for a in "$@"; do
  f=""
  case "$prev" in
    -H|--header) case "$a" in @*) f="${a#@}"; hfile="$f" ;; esac ;;
    -K|--config) f="$a" ;;
  esac
  case "$a" in --config=*) f="${a#--config=}" ;; esac
  if [ -n "$f" ]; then
    if [ "$f" = "-" ]; then cat >>"$rec/handed.$n"; stdin_used=1
    elif [ -f "$f" ]; then cat "$f" >>"$rec/handed.$n"; echo >>"$rec/handed.$n"; stat -c %a "$f" >>"$rec/modes.$n"
    fi
  fi
  case "$prev" in -d|--data|--data-binary|--data-raw)
    case "$a" in @-) [ "$stdin_used" = 1 ] || { cat >"$rec/stdin.$n"; stdin_used=1; } ;; esac ;;
  esac
  prev="$a"
done
[ -f "$rec/stdin.$n" ] || : >"$rec/stdin.$n"
[ -n "${FAKE_SLEEP:-}" ] && sleep "$FAKE_SLEEP"
if [ "${FAKE_401:-0}" = 1 ] && grep -qF "Bearer $FAKE_OLD" "$rec/handed.$n"; then
  [ "${FAKE_DELHDR:-0}" = 1 ] && [ -n "$hfile" ] && rm -f "$hfile"
  printf '{"err":"expired"}\n401'
else
  printf '{"ok":true}\n200'
fi
EOF
chmod 755 "$WORK/bin/curl" "$WORK/bin/aws"

export PATH="$WORK/bin:$PATH"
export SPEC_CLOUD_CREDS="$WORK/creds.env"
export SPEC_CLOUD_TOKENCACHE="$WORK/cache"
export SPEC_CLOUD_HOST="https://spec.invalid"
export TMPDIR="$WORK/tmp"
export FAKE_REC="$WORK/rec"
export FAKE_OLD="$OLD_TOK"

seed_cache() { ( umask 077; printf '%s' "$OLD_TOK" >"$WORK/cache" ); }
reset_rec() { rm -f "$WORK/rec/"*; }

# argv_has N STRING — true if any argv element of call N contains STRING.
argv_has() { tr '\0' '\n' <"$WORK/rec/argv.$1" | grep -qF -- "$2"; }

# check_call N TOKEN LABEL — the shared assertions for one curl invocation.
check_call() {
  local n="$1" tok="$2" label="$3"
  [ -f "$WORK/rec/argv.$n" ] || fail "$label: curl call $n never happened"
  if argv_has "$n" "$OLD_TOK" || argv_has "$n" "$NEW_TOK"; then
    fail "$label: a bearer token appears in curl argv (visible in ps): $(tr '\0' ' ' <"$WORK/rec/argv.$n" | sed "s/$OLD_TOK/<OLD_TOKEN>/g; s/$NEW_TOK/<NEW_TOKEN>/g")"
  fi
  grep -qE "^(Authorization: Bearer ${tok}|header *= *\"Authorization: Bearer ${tok}\")\$" "$WORK/rec/handed.$n" \
    || fail "$label: request does not carry 'Authorization: Bearer <token>' in any file or config handed to curl"
  if [ -s "$WORK/rec/modes.$n" ] && grep -qv '^600$' "$WORK/rec/modes.$n"; then
    fail "$label: a file handed to curl is not mode 600: $(tr '\n' ' ' <"$WORK/rec/modes.$n")"
  fi
}

no_leftovers() {
  local left
  left="$(find "$WORK/tmp" -mindepth 1 2>/dev/null)"
  [ -z "$left" ] || fail "$1: files left behind in TMPDIR: $left"
}

# 1. GET.
seed_cache; reset_rec
out="$(bash "$SPEC_CLOUD" -sf /readyz </dev/null)" || fail "case 1: wrapper exited non-zero"
[ "$out" = '{"ok":true}' ] || fail "case 1: body not passed through: $out"
check_call 1 "$OLD_TOK" "case 1 (GET)"
argv_has 1 "https://spec.invalid/readyz" || fail "case 1: request path not passed to curl"
no_leftovers "case 1"

# 2. POST with a piped body.
seed_cache; reset_rec
body='{"agent":"argv-test","n":1}'
printf '%s' "$body" | bash "$SPEC_CLOUD" -s -X POST /api/v1/projects/p/tasks/claim-next \
  -H 'Content-Type: application/json' -d @- >/dev/null || fail "case 2: wrapper exited non-zero"
check_call 1 "$OLD_TOK" "case 2 (POST -d @-)"
[ "$(cat "$WORK/rec/stdin.1")" = "$body" ] || fail "case 2: piped body did not reach curl stdin intact: $(cat "$WORK/rec/stdin.1")"
argv_has 1 "Content-Type: application/json" || fail "case 2: caller's -H was dropped"
no_leftovers "case 2"

# 3. POST with a body file.
seed_cache; reset_rec
printf '%s' "$body" >"$WORK/body.json"
bash "$SPEC_CLOUD" -s -X POST /api/v1/projects/p/tasks -H 'Content-Type: application/json' \
  -d "@$WORK/body.json" </dev/null >/dev/null || fail "case 3: wrapper exited non-zero"
check_call 1 "$OLD_TOK" "case 3 (POST -d @file)"
argv_has 1 "@$WORK/body.json" || fail "case 3: -d @file not passed through"
argv_has 1 "https://spec.invalid/api/v1/projects/p/tasks" || fail "case 3: wrong request path"
no_leftovers "case 3"

# 4. 401 -> re-mint -> retry with the new token.
seed_cache; reset_rec
FAKE_401=1 bash "$SPEC_CLOUD" -s /api/v1/projects/p/tasks </dev/null >/dev/null \
  || fail "case 4: wrapper exited non-zero after 401 refresh"
check_call 1 "$OLD_TOK" "case 4 (first call)"
check_call 2 "$NEW_TOK" "case 4 (retry after 401)"
[ "$(cat "$WORK/cache")" = "$NEW_TOK" ] || fail "case 4: token cache not rewritten with the re-minted token"
[ "$(stat -c %a "$WORK/cache")" = 600 ] || fail "case 4: token cache mode is $(stat -c %a "$WORK/cache"), want 600"
no_leftovers "case 4"

# 6. umask: the retry recreates a deleted header file; it must still be 0600
#    even though the caller's umask is 022.
seed_cache; reset_rec
( umask 022; FAKE_401=1 FAKE_DELHDR=1 bash "$SPEC_CLOUD" -s /api/v1/projects/p/tasks </dev/null >/dev/null ) \
  || fail "case 6: wrapper exited non-zero after 401 refresh"
[ -s "$WORK/rec/modes.2" ] || fail "case 6: retry handed curl no header file"
check_call 2 "$NEW_TOK" "case 6 (retry recreates header under umask 022)"
no_leftovers "case 6"

# 7. TMPDIR world-writable without the sticky bit: refuse, create nothing,
#    never call curl. With the sticky bit set the same directory is accepted.
seed_cache; reset_rec
mkdir "$WORK/opentmp"; chmod 0777 "$WORK/opentmp"
err="$(TMPDIR="$WORK/opentmp" bash "$SPEC_CLOUD" -s /readyz </dev/null 2>&1 >/dev/null)"; rc=$?
[ "$rc" -ne 0 ] || fail "case 7: wrapper accepted a world-writable TMPDIR without the sticky bit"
printf '%s' "$err" | grep -q 'sticky' || fail "case 7: refusal does not explain the sticky-bit problem: $err"
[ ! -e "$WORK/rec/count" ] || fail "case 7: curl ran despite the unsafe TMPDIR"
[ -z "$(find "$WORK/opentmp" -mindepth 1)" ] || fail "case 7: files created in the unsafe TMPDIR: $(ls -A "$WORK/opentmp")"
chmod 1777 "$WORK/opentmp"
TMPDIR="$WORK/opentmp" bash "$SPEC_CLOUD" -s /readyz </dev/null >/dev/null \
  || fail "case 7: wrapper refused a sticky world-writable TMPDIR"
[ -z "$(find "$WORK/opentmp" -mindepth 1)" ] || fail "case 7: files left in sticky TMPDIR: $(ls -A "$WORK/opentmp")"
rmdir "$WORK/opentmp"

# 8. TERM -> 143, HUP -> 129 (INT stays 130; a background job cannot receive
#    INT in a non-interactive shell, so it is not exercised here).
for sig in TERM:143 HUP:129; do
  seed_cache; reset_rec
  FAKE_SLEEP=2 bash "$SPEC_CLOUD" -s /readyz </dev/null >/dev/null 2>&1 &
  pid=$!
  for _ in $(seq 1 100); do [ -f "$WORK/rec/argv.1" ] && break; sleep 0.05; done
  [ -f "$WORK/rec/argv.1" ] || fail "case 8 (${sig%%:*}): curl never started"
  kill -"${sig%%:*}" "$pid"
  wait "$pid"; rc=$?
  [ "$rc" = "${sig##*:}" ] || fail "case 8: SIG${sig%%:*} exit status $rc, want ${sig##*:}"
  no_leftovers "case 8 (${sig%%:*})"
done
sleep 2.2   # let the orphaned fake curl finish before the next case resets rec/

# 9. 401 retry after a piped body: the retry must resend the same body.
seed_cache; reset_rec
printf '%s' "$body" | FAKE_401=1 bash "$SPEC_CLOUD" -s -X POST /api/v1/projects/p/tasks/claim-next \
  -H 'Content-Type: application/json' -d @- >/dev/null || fail "case 9: wrapper exited non-zero"
check_call 2 "$NEW_TOK" "case 9 (retry after -d @-)"
[ "$(cat "$WORK/rec/stdin.1")" = "$body" ] || fail "case 9: first call body wrong: $(cat "$WORK/rec/stdin.1")"
[ "$(cat "$WORK/rec/stdin.2")" = "$body" ] || fail "case 9: retry sent body '$(cat "$WORK/rec/stdin.2")', want the piped body"
no_leftovers "case 9"

# 10. Stale header files left by a SIGKILL are cleaned at startup.
seed_cache; reset_rec
touch -d '2 hours ago' "$WORK/tmp/.spec-cloud-hdr.stale1" "$WORK/tmp/unrelated.old"
touch "$WORK/tmp/.spec-cloud-hdr.fresh1"
bash "$SPEC_CLOUD" -s /readyz </dev/null >/dev/null || fail "case 10: wrapper exited non-zero"
[ ! -e "$WORK/tmp/.spec-cloud-hdr.stale1" ] || fail "case 10: stale header file (2h old) not removed"
[ -e "$WORK/tmp/.spec-cloud-hdr.fresh1" ] || fail "case 10: fresh header file removed (may belong to a running call)"
[ -e "$WORK/tmp/unrelated.old" ] || fail "case 10: unrelated file removed"
rm -f "$WORK/tmp/.spec-cloud-hdr.fresh1" "$WORK/tmp/unrelated.old"
no_leftovers "case 10"

echo "PASS: spec-cloud.sh keeps the bearer token out of curl argv, and PLUGIN-133 hardening holds (10 cases)"
