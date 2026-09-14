#!/usr/bin/env bash
# scripts/proof-check.sh — run a task's `proof_cmd` and refuse to call it a pass
# unless it actually demonstrated something.
#
# ---------------------------------------------------------------------------
# WHY THIS EXISTS
# ---------------------------------------------------------------------------
# `go test -race -run TestThatDoesNotExist ./internal/wal` prints
#
#     ok  	github.com/dodgymike/agent-bus/internal/wal	0.025s [no tests to run]
#
# and EXITS 0. Almost every proof_cmd in this backlog has that shape, so a task
# could be flipped to `done` behind a proof command that proves literally
# nothing — the test it names need never have been written. This script closes
# that hole: it classifies the proof, applies the check that shape deserves,
# and reports one of PASS / FAIL / VACUOUS / UNVERIFIABLE.
#
# A THIRD variant, and the reason exit status alone is never enough: `A ; B`
# exits with B's status, and `|| true` swallows failure outright. So a proof
# can exit 0 with a RED test suite behind it. This script counts `--- FAIL`
# and reports FAIL regardless of the command's exit code.
#
# The boundary is the whole job. A guard that false-POSITIVES is worse than no
# guard (it launders vacuous proofs as evidence). A guard that false-NEGATIVES
# blocks every completion and gets switched off within a day. So:
#   * the ONLY things enforced on a Go proof are "at least one test actually
#     ran", "not every one of them skipped", and "none of them failed" — the
#     minimum that makes the proof mean anything at all;
#   * non-Go proofs (`test -s FILE`, `grep -q ...`, `scripts/bus-*.sh ...`,
#     `docker compose ...`) are LEGITIMATE and are judged purely on their exit
#     status. They are never forced through a test-count check;
#   * anything this script cannot honestly evaluate is reported UNVERIFIABLE
#     (exit 3) and never silently passed.
#
# ---------------------------------------------------------------------------
# POLICY: should `complete` REQUIRE proof-check.sh rather than a bare command?
# ---------------------------------------------------------------------------
# RECOMMENDATION: yes for the test-based proofs, which are ~75% of this
# backlog — but as a *gate the completing agent must run and quote*, not as a
# rewrite of the stored proof_cmd.
#
# Concretely: keep `proof_cmd` stored as the bare command (it stays readable,
# copy-pasteable, and tool-independent — a proof that only runs inside our
# harness is a worse artifact than one anybody can paste into a shell), and
# require that spec-keeper run `scripts/proof-check.sh --task <id>` before
# POSTing `/complete`, pasting the verdict line into `test_summary`.
#
# The tradeoff, stated honestly:
#   FOR: the failure this prevents is silent and self-congratulatory. A vacuous
#     proof does not merely fail to catch a bug, it manufactures evidence that
#     none exists, and it is invisible in review because the command looks
#     exactly like a real one. Exit-0 is precisely the signal a reviewer trusts.
#   AGAINST: it puts a bash script in the completion path. If proof-check.sh is
#     itself wrong, it blocks correct work — and an agent under pressure will
#     route around a gate it does not trust. That is why the default check is
#     deliberately the weakest useful one (>=1 non-skipped test), why --strict
#     is opt-in rather than default, and why UNVERIFIABLE is a distinct exit
#     code (3) instead of a failure: "I cannot check this" must never read as
#     "this is broken", or the gate becomes noise.
#   ALSO: this cannot be enforced by the tool itself. Nothing stops an agent
#     from skipping the script, so its real value is that the verdict line is
#     quotable and auditable after the fact. Treat it as a norm with an audit
#     trail, not as a lock.
#
# NOT recommended: making proof-check.sh mandatory for file-assertion and
# wrapper proofs. It adds no signal there — it just runs the command and
# forwards the exit code — so mandating it buys nothing but ceremony.
#
# ---------------------------------------------------------------------------
# DECIDED: a -run pattern that matches tests in ONE listed package but not
# another (e.g. `go test -race -run TestEnrolMessagingKey ./internal/auth
# ./internal/httpapi`) is a **PASS**, with a warning naming the empty packages.
#
# Rationale: listing several packages is how a proof says "the behaviour is
# demonstrated somewhere across these" — and `./internal/...` (used by SIGN-1,
# IDEM-14, RATCHET-6 and others) expands to a dozen packages of which two will
# ever match. Requiring every listed package to contribute a test would fail
# almost every legitimate proof in this backlog, which is the false-negative
# mode that gets guards disabled. The trap being closed is ZERO tests anywhere,
# and that is what the default enforces. Use --strict to require every listed
# package to contribute at least one test; it is opt-in for exactly the proofs
# whose author meant "each of these packages must cover it".
#
# ---------------------------------------------------------------------------
# TRUST BOUNDARY — read before using --task
# ---------------------------------------------------------------------------
# A proof_cmd is EXECUTABLE INPUT. This script runs it verbatim, with your
# privileges and your full environment, in the repo root — exactly as if you
# had pasted it into a shell. With --task the string comes from the Spec
# Server, so anyone who can edit that backlog can choose a command that runs on
# your machine. Only use --task against a project whose backlog you trust, and
# read the `proof:` line this script echoes before it executes (non-printable
# bytes are replaced with '?' there, so the line cannot be repainted by ANSI
# escapes to hide what will actually run). Use --classify to inspect a command
# statically — it executes no part of the proof command.
#
# The proof's own output is written to STDERR. stdout carries only this
# script's single verdict line, so a proof cannot print a convincing forgery of
# it. Even so: the EXIT CODE is authoritative, not the text.
#
# ---------------------------------------------------------------------------
# Usage:
#   scripts/proof-check.sh 'go test -race -run TestWALReplay ./internal/wal'
#   scripts/proof-check.sh --task DUR-3
#   scripts/proof-check.sh --classify 'test -s PROTOCOL.md'
#   scripts/proof-check.sh --strict 'go test -race -run TestX ./internal/a ./internal/b'
#
# Options:
#   --task <id>   fetch proof_cmd from the Spec Server (task key or public_id)
#                 via scripts/spec-cloud.sh, then check it. Needs jq. NOTE this
#                 does make a network call (and mints a bearer) before it
#                 classifies — it just never executes the proof.
#   --classify    static classification only; executes no part of the proof
#                 command. Always exits 0 unless the command is UNVERIFIABLE
#                 (3) or usage is bad (2).
#   --strict      additionally require every package listed in a `go test`
#                 invocation to contribute at least one test.
#   --quiet       suppress the proof command's own output; print only the verdict.
#   -h, --help    this text.
#
# Output: human lines AND the proof's own output on stderr; one
# machine-readable verdict line on stdout:
#   proof-check: verdict=<PASS|FAIL|VACUOUS|UNVERIFIABLE> class=<...> exit=<n> tests_run=<n> top_level=<n> skipped=<n> failed=<n> empty_pkgs=<n>
#
# Exit codes:
#   0  PASS          — ran, exited 0, and (if it ran Go tests) >=1 test really
#                      ran and none failed
#   1  FAIL          — ran and exited non-zero, OR >=1 test failed behind an
#                      exit code that masked it
#   2  usage error
#   3  UNVERIFIABLE  — cannot be checked: n/a, unfilled <placeholder>, not valid
#                      shell, a segment whose command does not exist, or a proof
#                      that names `go test` but whose test output we never saw
#                      (invoked by absolute path / with a scrubbed PATH). NOT a
#                      claim that the underlying work is broken.
#   4  VACUOUS       — exited 0 but proved nothing: zero tests ran (the trap
#                      above), or every test that ran was skipped
#
# Known limitations:
#  * To count tests, `go test` invocations inside the proof run through a shim
#    that adds `-v` and merges stderr into stdout (`go build`/`vet`/`list` pass
#    through untouched). A proof that parses non-verbose `go test` output, or
#    that redirects the two streams separately, will see different text than it
#    would standalone. Nothing in this backlog does; if yours does, run it
#    directly and say so in test_summary.
#  * The empty-package warning is per output line, not per listed package, so a
#    package that ran tests in one invocation and none in a second within the
#    same proof is still named. Read the warning, do not just read the verdict.
#  * The multi-package allowance generalises from one invocation to the whole
#    proof: `go test -run TestOld ./a && go test -run TestNew ./b` PASSES with a
#    warning even when TestNew does not exist. If the test THIS task adds is in
#    a warned package, the proof did not exercise it.

set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." >/dev/null 2>&1 && pwd)"
# CALLER_CWD is the physical working directory of the process that invoked
# this script (captured before any `cd`), regardless of where the script
# itself lives. Relative-command resolution and the actual proof execution
# MUST happen relative to CALLER_CWD, not REPO_ROOT/SCRIPT_DIR — otherwise
# invoking proof-check.sh by absolute path from another tree silently runs
# the proof against this repo instead of the caller's tree.
CALLER_CWD="$(pwd -P)"
PROJECT_SLUG="${PROOF_CHECK_PROJECT:-agent-bus}"

EXIT_PASS=0
EXIT_FAIL=1
EXIT_USAGE=2
EXIT_UNVERIFIABLE=3
EXIT_VACUOUS=4

usage() {
  cat >&2 <<'EOF'
usage: proof-check.sh [--task <id>] [--classify] [--strict] [--quiet] '<proof command>'

  --task <id>  fetch proof_cmd from the Spec Server, then check it (needs jq)
  --classify   static classification only; executes no part of the proof command
  --strict     require EVERY package listed in a `go test` to contribute a test
  --quiet      suppress the proof's own output; print only the verdict

exit: 0 PASS · 1 FAIL · 2 usage · 3 UNVERIFIABLE · 4 VACUOUS
Full rationale, the trust boundary, and the completion policy are in the
comment block at the top of this file.
EOF
}

say() { printf 'proof-check: %s\n' "$*" >&2; }

# verdict_line CLASS VERDICT EXIT TESTS TOP SKIPPED EMPTY FAILED — the one
# machine-readable line. It is the ONLY thing written to stdout (all human
# output, and all of the proof's own output, go to stderr), so a proof cannot
# forge a line that a caller reading stdout would mistake for this one.
verdict_line() {
  printf 'proof-check: verdict=%s class=%s exit=%s tests_run=%s top_level=%s skipped=%s failed=%s empty_pkgs=%s\n' \
    "$2" "$1" "$3" "$4" "$5" "$6" "${8:-0}" "$7"
}

# ---------------------------------------------------------------------------
# split_segments CMD — writes the command's top-level segments, one per line,
# with `&&`, `||`, `;`, `|` and newlines OUTSIDE quotes and outside $( ) / ``
# turned into separators. Quoting and command-substitution state are tracked so
# that `test -z "$(gofmt -l .)"` and `test $(go test ... | grep -c RUN) -gt 0`
# stay single segments.
# ---------------------------------------------------------------------------
split_segments() {
  printf '%s' "$1" | awk -v only_semi="${2:-0}" '
    BEGIN { RS = "\0"; q = ""; depth = 0; bt = 0 }
    {
      s = $0; n = length(s); i = 1; out = ""
      while (i <= n) {
        c = substr(s, i, 1)
        if (q != "") {
          if (q == "\"" && c == "\\") { out = out c substr(s, i+1, 1); i += 2; continue }
          if (c == q) { q = "" }
          out = out c; i++; continue
        }
        if (c == "\\")                    { out = out c substr(s, i+1, 1); i += 2; continue }
        if (c == "\047" || c == "\"")     { q = c; out = out c; i++; continue }
        if (c == "$" && substr(s, i+1, 1) == "(") { depth++; out = out "$("; i += 2; continue }
        # Backticks are their own toggle. Folding them into the $( ) depth
        # counter made a leading backtick DECREMENT it, mis-splitting
        # `echo $(foo ` + "`" + `bar && baz` + "`" + `) && ls`.
        if (c == "`")                     { bt = !bt; out = out c; i++; continue }
        if (c == ")" && depth > 0)        { depth--; out = out c; i++; continue }
        if (depth > 0 || bt)              { out = out c; i++; continue }
        if (c == ";")                             { out = out "\n"; i++; continue }
        if (c == "&" && substr(s, i+1, 1) == "&") { out = out (only_semi ? "&&" : "\n"); i += 2; continue }
        if (c == "|" && substr(s, i+1, 1) == "|") { out = out (only_semi ? "||" : "\n"); i += 2; continue }
        if (c == "|" || c == "\n")                { out = out (only_semi ? c : "\n"); i++; continue }
        out = out c; i++
      }
      printf "%s\n", out
    }'
}

# mask_quoted CMD — echoes CMD with the CONTENTS of every quoted region
# replaced by 'x', preserving length and the quotes themselves. Used so that
# lexical shape-matching sees only what the shell would treat as code.
mask_quoted() {
  printf '%s' "$1" | awk '
    BEGIN { RS = "\0"; q = "" }
    {
      s = $0; n = length(s); i = 1; out = ""
      while (i <= n) {
        c = substr(s, i, 1)
        if (q == "") {
          if (c == "\047" || c == "\"") { q = c; out = out c; i++; continue }
          if (c == "\\") { out = out c substr(s, i+1, 1); i += 2; continue }
          out = out c; i++; continue
        }
        if (q == "\"" && c == "\\") { out = out "xx"; i += 2; continue }
        if (c == q) { q = ""; out = out c; i++; continue }
        out = out "x"; i++
      }
      printf "%s", out
    }'
}

# sanitise_display S — S with non-printable bytes replaced by '?'. The trust
# boundary rests on the operator READING the echoed proof before it runs, so a
# proof_cmd containing CR / ANSI cursor-movement escapes must not be able to
# repaint that line and show something other than what will execute.
sanitise_display() {
  printf '%s' "$1" | LC_ALL=C tr -c '[:print:]\t' '?'
}

# words SEGMENT — writes the segment's words, one per line, with quoting and
# $( ) / backtick grouping tracked. This keeps an env-prefix assignment whose
# value is a command substitution containing spaces (`G=$(go env GOROOT)`) as
# a single word instead of splitting it into `G=$(go`, `env`, `GOROOT)`.
# Without it, head_token would return `env` — a word from INSIDE the
# substitution — and wrongly declare the segment's command unrunnable.
words() {
  printf '%s' "$1" | awk '
    BEGIN { RS = "\0"; q = ""; depth = 0; bt = 0; w = ""; started = 0 }
    {
      s = $0; n = length(s); i = 1
      while (i <= n) {
        c = substr(s, i, 1)
        if (q != "") {
          if (q == "\"" && c == "\\") { w = w c substr(s, i+1, 1); started = 1; i += 2; continue }
          if (c == q) { q = "" }
          w = w c; started = 1; i++; continue
        }
        if (c == "\\")                    { w = w c substr(s, i+1, 1); started = 1; i += 2; continue }
        if (c == "\047" || c == "\"")     { q = c; w = w c; started = 1; i++; continue }
        if (c == "$" && substr(s, i+1, 1) == "(") { depth++; w = w "$("; started = 1; i += 2; continue }
        # Backticks are their own toggle, matching split_segments, so a leading
        # backtick cannot decrement the $( ) depth counter.
        if (c == "`")                     { bt = !bt; w = w c; started = 1; i++; continue }
        if (c == ")" && depth > 0)        { depth--; w = w c; started = 1; i++; continue }
        if (depth > 0 || bt)              { w = w c; started = 1; i++; continue }
        if (c == " " || c == "\t" || c == "\n") {
          if (started) { print w; w = ""; started = 0 }
          i++; continue
        }
        w = w c; started = 1; i++
      }
      if (started) print w
    }'
}

# head_token SEGMENT — first word, with `NAME=value` env prefixes, a leading
# `!`, and surrounding whitespace stripped. Empty if the segment is blank or a
# pure comment. Word-splitting goes through words() above so that a command
# substitution or backtick group is parsed as a unit and a word from inside it
# is never mistaken for the segment's command.
head_token() {
  local seg="$1" tok="" w
  while IFS= read -r w; do
    case "$w" in
      '!'|'(') continue ;;
      *=*) [[ "${w%%=*}" =~ ^[A-Za-z_][A-Za-z_0-9]*$ ]] && continue ;;
    esac
    tok="$w"
    break
  done < <(words "$seg")
  [[ "$tok" == '#'* ]] && tok=''
  printf '%s' "$tok"
}

# resolvable TOKEN — true if the token names something we could actually run:
# a builtin, keyword, function, PATH executable, or an existing executable path.
resolvable() {
  local tok="$1"
  [[ -z "$tok" ]] && return 0
  if [[ "$tok" == */* ]]; then
    [[ -x "${CALLER_CWD}/${tok}" || -x "$tok" ]]
    return
  fi
  type -t "$tok" >/dev/null 2>&1
}

# ---------------------------------------------------------------------------
# classify CMD — sets CLASS (a comma-joined shape tag list) and, if the command
# cannot be checked, UNVERIFIABLE_REASON.
# ---------------------------------------------------------------------------
CLASS=""
UNVERIFIABLE_REASON=""
HAS_GO_TEST=0

classify() {
  local cmd="$1"
  CLASS=""; UNVERIFIABLE_REASON=""; HAS_GO_TEST=0

  local trimmed="${cmd#"${cmd%%[![:space:]]*}"}"
  trimmed="${trimmed%"${trimmed##*[![:space:]]}"}"

  # --- shape tags -----------------------------------------------------------
  # Matched against the command with QUOTED regions blanked out, so that a
  # documentation proof like `grep -q 'go test -race' CONTRACTS.md` is not
  # mistaken for one that RUNS go test (which would have it judged VACUOUS for
  # running no tests — a false negative on a perfectly good proof).
  local masked
  masked="$(mask_quoted "$trimmed")"
  local tags=()
  [[ "$masked" =~ (^|[^[:alnum:]_])go[[:space:]]+test([^[:alnum:]_]|$) ]] && { tags+=("test"); HAS_GO_TEST=1; }
  [[ "$masked" == *"scripts/"*".sh"* ]] && tags+=("wrapper")
  [[ "$masked" =~ (^|[^[:alnum:]_])(test[[:space:]]+-[sfdez]|grep[[:space:]]|git[[:space:]]+check-ignore) ]] && tags+=("file-assertion")
  [[ "$masked" =~ (^|[^[:alnum:]_])(docker|make)([^[:alnum:]_]|$) ]] && tags+=("build")
  [[ "$masked" =~ (^|[^[:alnum:]_])go[[:space:]]+(build|vet|list)([^[:alnum:]_]|$) ]] && tags+=("toolchain")
  [[ "$masked" == *"gofmt"* ]] && tags+=("toolchain")

  # --- unverifiable checks, cheapest and most decisive first ----------------
  if [[ -z "$trimmed" ]]; then
    CLASS="empty"; UNVERIFIABLE_REASON="proof command is empty (no proof_cmd recorded)"; return
  fi
  if [[ "$trimmed" =~ ^[Nn]/[Aa]([^[:alnum:]]|$) ]]; then
    CLASS="declared-n/a"
    UNVERIFIABLE_REASON="proof declares itself n/a: ${trimmed}"
    return
  fi
  # An unfilled placeholder: <word...> with no space before the closing '>'.
  # The no-trailing-space rule keeps real redirections (`cmd <in >out`) from
  # being flagged; the second alternative catches a single-char one like <n>.
  if [[ "$trimmed" =~ \<[A-Za-z][^\<\>]*[^[:space:]\<\>]\>|\<[A-Za-z]\> ]]; then
    CLASS="${CLASS:-}placeholder"
    UNVERIFIABLE_REASON="contains an unfilled <placeholder> — the proof is a template, not a command"
    return
  fi
  if ! bash -n -c "$trimmed" 2>/dev/null; then
    CLASS="prose"
    UNVERIFIABLE_REASON="not valid shell syntax — this is prose describing a proof, not a runnable one"
    return
  fi

  # Every top-level segment must begin with something runnable. This is what
  # catches prose spliced onto a real command with `;` or `&&` — e.g.
  # "...bus-send.sh forced to retry ...; grep -q 'idempotency' FILE", where the
  # prose half is silently discarded and grep's exit code passes the whole
  # proof. It also, correctly, refuses proofs naming a wrapper that does not
  # exist yet.
  local seg tok idx=0
  while IFS= read -r seg; do
    idx=$((idx + 1))
    tok="$(head_token "$seg")"
    [[ -z "$tok" ]] && continue
    if ! resolvable "$tok"; then
      CLASS="${CLASS:-unrunnable}"
      UNVERIFIABLE_REASON="segment ${idx} starts with '${tok}', which is not an executable command here (prose, or a wrapper that does not exist yet)"
      break
    fi
  done < <(split_segments "$trimmed")

  local joined=""
  local t
  for t in "${tags[@]+"${tags[@]}"}"; do
    [[ ",${joined}," == *",${t},"* ]] && continue
    joined="${joined:+${joined},}${t}"
  done
  if [[ -n "$UNVERIFIABLE_REASON" ]]; then
    CLASS="${joined:+${joined}+}${CLASS}"
  else
    CLASS="${joined:-other}"
  fi
}

# ---------------------------------------------------------------------------
# main
# ---------------------------------------------------------------------------
CLASSIFY_ONLY=0
STRICT=0
QUIET=0
TASK_ID=""
CMD=""

while (( $# > 0 )); do
  case "$1" in
    -h|--help) usage; exit "$EXIT_USAGE" ;;
    --classify) CLASSIFY_ONLY=1; shift ;;
    --strict) STRICT=1; shift ;;
    --quiet) QUIET=1; shift ;;
    --task) TASK_ID="${2:-}"; [[ -z "$TASK_ID" ]] && { say "--task needs a task id"; exit "$EXIT_USAGE"; }; shift 2 ;;
    --) shift; CMD="$*"; break ;;
    -*) say "unknown option: $1"; usage; exit "$EXIT_USAGE" ;;
    *) CMD="$*"; break ;;
  esac
done

if [[ -n "$TASK_ID" ]]; then
  if [[ -n "$CMD" ]]; then say "give --task OR a command, not both"; exit "$EXIT_USAGE"; fi
  if ! command -v jq >/dev/null 2>&1; then say "--task needs jq installed"; exit "$EXIT_USAGE"; fi
  # The id is interpolated into a URL carrying a bearer token. Without this,
  # `--task ../../../projects/other/export` is collapsed by curl and the token
  # is sent to a different endpoint than the one intended.
  if [[ ! "$TASK_ID" =~ ^[A-Za-z0-9._-]+$ ]]; then
    say "refusing task id '$(sanitise_display "$TASK_ID")' — expected [A-Za-z0-9._-]+"
    exit "$EXIT_USAGE"
  fi
  task_json="$(bash "${SCRIPT_DIR}/spec-cloud.sh" -s "/api/v1/projects/${PROJECT_SLUG}/tasks/${TASK_ID}" 2>/dev/null)"
  if [[ -z "$task_json" ]] || ! printf '%s' "$task_json" | jq -e . >/dev/null 2>&1; then
    say "could not fetch task ${TASK_ID} from the Spec Server"
    exit "$EXIT_UNVERIFIABLE"
  fi
  CMD="$(printf '%s' "$task_json" | jq -r '.proof_cmd // ""')"
  say "task ${TASK_ID} status=$(printf '%s' "$task_json" | jq -r '.status // "?"')"
fi

if [[ -z "$CMD" && -z "$TASK_ID" ]]; then usage; exit "$EXIT_USAGE"; fi

say "proof: $(sanitise_display "${CMD:-<empty>}")"
classify "$CMD"
say "class: ${CLASS}"

# A top-level `;` does NOT propagate failure: `A ; B` exits with B's status, so
# A can fail (or not exist at all) and the proof still reads green. Warn even
# when everything else checks out.
if (( $(split_segments "$CMD" 1 | grep -c '[^[:space:]]') > 1 )); then
  say "warning: the proof joins commands with ';', which DISCARDS the exit status of"
  say "  everything before the last one. Prefer '&&' so a failure actually fails."
fi

if [[ -n "$UNVERIFIABLE_REASON" ]]; then
  say "UNVERIFIABLE — ${UNVERIFIABLE_REASON}"
  say "refusing to run it; this is NOT a claim that the work is broken."
  verdict_line "$CLASS" UNVERIFIABLE - 0 0 0 0
  exit "$EXIT_UNVERIFIABLE"
fi

if (( CLASSIFY_ONLY )); then
  verdict_line "$CLASS" CLASSIFIED - 0 0 0 0
  exit "$EXIT_PASS"
fi

# If mktemp fails, WORK would be "" and every derived path would become
# ABSOLUTE: `mkdir -p "${WORK}/bin"` is `mkdir -p /bin` (which succeeds), and
# the shim would be written to /bin/go. There is no `set -e` here, so this must
# be checked explicitly rather than assumed.
WORK="$(mktemp -d "${TMPDIR:-/tmp}/proof-check.XXXXXX")" || WORK=""
if [[ -z "$WORK" || ! -d "$WORK" ]]; then
  say "UNVERIFIABLE — could not create a temp dir under ${TMPDIR:-/tmp}"
  verdict_line "$CLASS" UNVERIFIABLE - 0 0 0 0 0
  exit "$EXIT_UNVERIFIABLE"
fi
trap '[[ -n "${WORK:-}" && -d "${WORK:-}" ]] && rm -rf "$WORK"' EXIT INT TERM HUP

GOTEST_LOG="${WORK}/gotest.log"
: > "$GOTEST_LOG"

# A `go` shim ahead of the real one on PATH. It leaves every subcommand but
# `test` untouched (`go build`, `go vet`, `go list -m all` must behave
# normally), and for `test` it injects -v and tees the output so we can count
# what actually ran — no matter how deeply the invocation is buried in the
# proof's shell operators. Letting the real shell run the proof verbatim is
# what keeps `&&` short-circuiting, `$(...)`, and quoting exactly right; we do
# not reimplement shell semantics.
REAL_GO="$(command -v go 2>/dev/null || true)"
if [[ -z "$REAL_GO" ]]; then
  if (( HAS_GO_TEST )); then
    say "UNVERIFIABLE — proof runs 'go test' but no go toolchain is on PATH"
    verdict_line "$CLASS" UNVERIFIABLE - 0 0 0 0 0
    exit "$EXIT_UNVERIFIABLE"
  fi
else
  mkdir -p "${WORK}/bin"
  cat > "${WORK}/bin/go" <<'SHIM'
#!/usr/bin/env bash
set -uo pipefail
real="${PROOF_CHECK_REAL_GO:?}"
log="${PROOF_CHECK_GOTEST_LOG:?}"
if [[ "${1:-}" != "test" ]]; then exec "$real" "$@"; fi
shift
inject=(-v)
for a in "$@"; do
  case "$a" in
    -v|--v|-v=true|-test.v|-test.v=true|-json|--json) inject=() ;;
  esac
done
"$real" test "${inject[@]+"${inject[@]}"}" "$@" 2>&1 | tee -a "$log"
exit "${PIPESTATUS[0]}"
SHIM
  chmod 0700 "${WORK}/bin/go"
  export PROOF_CHECK_REAL_GO="$REAL_GO"
  export PROOF_CHECK_GOTEST_LOG="$GOTEST_LOG"
  export PATH="${WORK}/bin:${PATH}"
fi

# The proof's own output goes to STDERR, never stdout. stdout is reserved for
# the single verdict line, so a proof cannot print a forged
# `proof-check: verdict=PASS ...` that a caller doing `... | grep -m1 verdict=`
# would read instead of ours.
say "running (cwd ${CALLER_CWD})..."
if (( QUIET )); then
  ( cd "$CALLER_CWD" && bash -c "$CMD" ) >/dev/null 2>&1
else
  ( cd "$CALLER_CWD" && bash -c "$CMD" ) >&2
fi
RC=$?

TESTS_RUN=0; TOP_LEVEL=0; SKIPPED=0; PASSED=0; FAILED=0; EMPTY_PKGS=0
EMPTY_PKG_NAMES=""

# Decide on EVIDENCE, not on a lexical guess: the shim is installed
# unconditionally, so a non-empty log means Go tests really ran — however
# indirectly they were invoked (through a wrapper script, a Makefile, whatever).
# A lexical `go test` match is only used to notice the reverse case below,
# where the string names go test but nothing was captured.
SAW_GO_TESTS=0
if [[ -s "$GOTEST_LOG" ]]; then
  SAW_GO_TESTS=1
  if grep -q '"Action":"run"' "$GOTEST_LOG" 2>/dev/null; then
    # JSON events name their package. Keep it in the identity: two packages
    # may legitimately use the same test/subtest names. An explicit empty
    # package summary is authoritative over event-looking text from TestMain.
    read -r TESTS_RUN TOP_LEVEL PASSED SKIPPED FAILED < <(awk '
      function value(key, line, out) {
        out=line; sub("^.*\\\"" key "\\\":\\\"", "", out); sub("\\\".*$", "", out)
        return out
      }
      /"Package":"/ {
        pkg=value("Package", $0)
        if ($0 ~ /\[no test(s to run| files)\]/) empty[pkg]=1
        if ($0 !~ /"Test":"/) next
        name=value("Test", $0); action=value("Action", $0); key=pkg SUBSEP name
        if (action == "run") ran[key]=1
        if (action == "pass" || action == "skip" || action == "fail") status[key]=action
      }
      END {
        runs=top=pass=skip=fail=0
        for (key in ran) {
          split(key, part, SUBSEP)
          if (!empty[part[1]]) { runs++; if (part[2] !~ /\//) top++ }
        }
        for (key in status) {
          split(key, part, SUBSEP); if (empty[part[1]]) continue
          leaf=1
          for (other in status) {
            split(other, otherpart, SUBSEP)
            if (otherpart[1] == part[1] && index(otherpart[2], part[2] "/") == 1) { leaf=0; break }
          }
          if (status[key] == "fail") fail++
          if (leaf && status[key] == "pass") pass++
          if (leaf && status[key] == "skip") skip++
        }
        print runs, top, pass, skip, fail
      }' "$GOTEST_LOG")
  else
    # Verbose text is emitted in package-sized blocks ending in an ok/FAIL/?
    # summary. Finalise each block separately so identical names do not merge,
    # and discard alleged events when that summary says no tests ran.
    read -r TESTS_RUN TOP_LEVEL PASSED SKIPPED FAILED < <(awk '
      BEGIN { runs=top=pass=skip=fail=0 }
      function finish(empty, name, other, leaf) {
        if (!empty) {
          for (name in ran) { runs++; if (name !~ /\//) top++ }
          for (name in status) {
            leaf=1
            for (other in status)
              if (index(other, name "/") == 1) { leaf=0; break }
            if (status[name] == "FAIL") fail++
            if (leaf && status[name] == "PASS") pass++
            if (leaf && status[name] == "SKIP") skip++
          }
        }
        for (name in ran) delete ran[name]
        for (name in status) delete status[name]
      }
      /^=== RUN[[:space:]]+/ {
        name=$0; sub(/^=== RUN[[:space:]]+/, "", name); ran[name]=1
      }
      /^[[:space:]]*--- (PASS|SKIP):/ {
        status_name=$0
        sub(/^[[:space:]]*--- /, "", status_name)
        result=status_name; sub(/:.*/, "", result)
        sub(/^[^:]*:[[:space:]]*/, "", status_name)
        sub(/[[:space:]]+\([^)]*\)[[:space:]]*$/, "", status_name)
        status[status_name]=result
      }
      /^[[:space:]]*--- FAIL:/ {
        status_name=$0
        sub(/^[[:space:]]*--- FAIL:[[:space:]]*/, "", status_name)
        sub(/[[:space:]]+\([^)]*\)[[:space:]]*$/, "", status_name)
        status[status_name]="FAIL"
      }
      /^(ok|FAIL|\?)[[:space:]]+/ { finish($0 ~ /\[no test(s to run| files)\]/) }
      END {
        # Defensive fallback for an unusual stream with no package summary.
        if (length(ran) || length(status)) finish(0)
        print runs, top, pass, skip, fail
      }' "$GOTEST_LOG")
  fi
  # A test binary that produced result lines but no RUN lines (unusual, but
  # possible if output interleaved badly) still counts as having run tests.
  if (( TESTS_RUN == 0 )); then TESTS_RUN=$(( PASSED + FAILED + SKIPPED )); fi
  # Packages that compiled and reported success while running nothing. Covers
  # both `[no tests to run]` (pattern matched nothing) and `[no test files]`
  # (the package has no tests at all) — including the `(cached)` variants.
  EMPTY_PKG_NAMES="$(awk '
    /\[no test(s to run| files)\]/ {
      if ($0 ~ /^(ok|\?)[[:space:]]+/) { print $2; next }
      if ($0 ~ /"Package":"/) {
        pkg=$0; sub(/^.*"Package":"/, "", pkg); sub(/".*$/, "", pkg); print pkg
      }
    }' "$GOTEST_LOG" | sort -u | tr '\n' ' ')"
  EMPTY_PKGS="$(printf '%s' "$EMPTY_PKG_NAMES" | wc -w | tr -d ' ')"
fi

if (( RC != 0 )); then
  say "FAIL — proof command exited ${RC}"
  (( SAW_GO_TESTS )) && say "  (tests run: ${TESTS_RUN}, passed ${PASSED}, failed ${FAILED}, skipped ${SKIPPED})"
  verdict_line "$CLASS" FAIL "$RC" "$TESTS_RUN" "$TOP_LEVEL" "$SKIPPED" "$EMPTY_PKGS" "$FAILED"
  exit "$EXIT_FAIL"
fi

# A RED test suite behind a GREEN exit code. `;` does not propagate failure and
# `|| true` swallows it outright, so exit 0 is NOT evidence the tests passed —
# only that something after them did. Trusting RC alone here would certify a
# failing suite as proof, which is the same class of lie this script exists to
# stop, just louder.
if (( FAILED > 0 )); then
  say "FAIL — the proof exited 0 but ${FAILED} test(s) FAILED."
  say "  Something in the command masked the failure (a ';' or an '|| true')."
  verdict_line "$CLASS" FAIL "$RC" "$TESTS_RUN" "$TOP_LEVEL" "$SKIPPED" "$EMPTY_PKGS" "$FAILED"
  exit "$EXIT_FAIL"
fi

if (( SAW_GO_TESTS )); then
  if (( TESTS_RUN == 0 )); then
    say "VACUOUS — the proof exited 0 but ZERO tests ran."
    say "  The -run pattern matched nothing, so this command proves nothing."
    [[ -n "$EMPTY_PKG_NAMES" ]] && say "  empty packages: ${EMPTY_PKG_NAMES}"
    verdict_line "$CLASS" VACUOUS "$RC" 0 0 0 "$EMPTY_PKGS" 0
    exit "$EXIT_VACUOUS"
  fi
  if (( PASSED == 0 && SKIPPED > 0 )); then
    say "VACUOUS — all ${SKIPPED} leaf test result(s) skipped."
    say "  Exit 0 here means 'not exercised', not 'verified'."
    verdict_line "$CLASS" VACUOUS "$RC" "$TESTS_RUN" "$TOP_LEVEL" "$SKIPPED" "$EMPTY_PKGS" "$FAILED"
    exit "$EXIT_VACUOUS"
  fi
  if (( EMPTY_PKGS > 0 )); then
    if (( STRICT )); then
      say "VACUOUS (--strict) — these listed packages contributed no test: ${EMPTY_PKG_NAMES}"
      verdict_line "$CLASS" VACUOUS "$RC" "$TESTS_RUN" "$TOP_LEVEL" "$SKIPPED" "$EMPTY_PKGS" "$FAILED"
      exit "$EXIT_VACUOUS"
    fi
    say "warning: ${EMPTY_PKGS} listed package(s) ran no test: ${EMPTY_PKG_NAMES}"
    say "  (allowed by default — see the -run/multi-package note at the top of this script.)"
    say "  READ THIS LINE before completing: if the test THIS task claims to add is in one"
    say "  of those packages, the proof did not exercise it."
  fi
  say "PASS — ${TESTS_RUN} test(s) ran (${TOP_LEVEL} top-level), ${PASSED} passed, ${SKIPPED} skipped."
elif (( HAS_GO_TEST )); then
  # The string names `go test` (outside quotes) yet the shim captured nothing:
  # it was invoked by an absolute path, or through something that scrubbed PATH.
  # The vacuity check never applied, so this cannot be called a pass.
  say "UNVERIFIABLE — the proof names 'go test' but no test output was captured."
  say "  It was invoked by absolute path or with a scrubbed PATH, so the"
  say "  zero-tests-ran check could NOT be applied. Exit status was 0."
  verdict_line "$CLASS" UNVERIFIABLE "$RC" 0 0 0 0 0
  exit "$EXIT_UNVERIFIABLE"
else
  say "PASS — proof command exited 0."
  say "  Not a Go test proof (class=${CLASS}); its exit status IS the whole check."
fi

verdict_line "$CLASS" PASS "$RC" "$TESTS_RUN" "$TOP_LEVEL" "$SKIPPED" "$EMPTY_PKGS" "$FAILED"
exit "$EXIT_PASS"
