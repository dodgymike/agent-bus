#!/usr/bin/env bash
# scripts/release-plugin_test.sh — PLUGIN-138 (D6 revised: GitHub Release zip).
#
# 1. The refusal cases of release-plugin.sh, run against a small throwaway "agent-bus" git repo
#    that holds only the scripts, a plugin.json and a marketplace.json. Every refusal happens
#    before the build, so these need no Go toolchain.
# 2. `release-plugin.sh --check`, which copies this working tree into a throwaway repo on main,
#    releases into a throwaway out dir, and asserts the zip (file list, root at the top, exec
#    bits, stamped version, committed content only), the .sha256, and the rewritten
#    marketplace.json (archive source, pinned digest, per-release version, accepted by the
#    tests/plugin allow-list), then releases a second commit and asserts a new version.
#
# Everything is under a mktemp dir in ${TMPDIR:-/tmp}; nothing touches the network and this
# repository's git state is not touched.
set -uo pipefail
# --ci reads these; a value inherited from a CI runner must not satisfy a refusal case.
unset GITHUB_ACTIONS GITHUB_REF GITHUB_SHA GITHUB_OUTPUT

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd -P)"
REL="${SCRIPT_DIR}/release-plugin.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok: $*"; }

[ -f "$REL" ] || fail "missing $REL"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/abrel-test.XXXXXX")" || fail "mktemp"
trap 'rm -rf "$WORK"' EXIT

g() { git -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false -c core.hooksPath=/dev/null "$@"; }

AB="$WORK/ab"
mkdir -p "$AB/scripts" "$AB/plugins/agent-bus/.claude-plugin" "$AB/.claude-plugin"
g -C "$AB" init -q && g -C "$AB" symbolic-ref HEAD refs/heads/main
cp -p "$REL" "$SCRIPT_DIR/build-plugin-release.sh" "$AB/scripts/"
printf '{\n  "name": "agent-bus",\n  "version": "0.1.0"\n}\n' >"$AB/plugins/agent-bus/.claude-plugin/plugin.json"
GOOD_MJ='{"name": "agent-bus", "plugins": [{"name": "agent-bus", "source": "./plugins/agent-bus"}]}'
echo "$GOOD_MJ" >"$AB/.claude-plugin/marketplace.json"
g -C "$AB" add -A && g -C "$AB" commit -q -m init || fail "fake agent-bus commit"
mj_before=$(cat "$AB/.claude-plugin/marketplace.json")

# expect_refusal NAME WANT-SUBSTRING ARGS... — non-zero exit, message matches, no build started,
# marketplace.json unchanged, tree status unchanged.
expect_refusal() {
	local name=$1 want=$2 out rc st
	shift 2
	st=$(git -C "$AB" status --porcelain --untracked-files=all)
	out=$(bash "$AB/scripts/release-plugin.sh" "$@" 2>&1)
	rc=$?
	[ "$rc" -ne 0 ] || fail "$name: exited 0: $out"
	case $out in
	*"$want"*) ;;
	*) fail "$name: want message containing '$want', got: $out" ;;
	esac
	case $out in *"building "*) fail "$name: refused only after starting the build: $out" ;; esac
	[ "$(cat "$AB/.claude-plugin/marketplace.json")" = "$mj_before" ] || fail "$name: marketplace.json changed"
	[ "$(git -C "$AB" status --porcelain --untracked-files=all)" = "$st" ] || fail "$name: tree status changed"
	pass "$name"
}

OUT="$WORK/out"
expect_refusal "no arguments" "usage"
expect_refusal "--out without a value" "usage" --out
expect_refusal "unknown flag" "usage" --out "$OUT" --push

# --github-repo must be OWNER/REPO in GitHub's character set: nothing that can change the host,
# the path depth or the scheme of the URL.
for bad in "evil.example/x" "a/b/c" "-x/y" "x/.." "x/." "x/y?z" "x/y#z" "https://evil.example/x" \
	"x y/z" "x/y z" "" "x" "/y" "x/" "x@evil.example/y" "x/y%2F" "x/y
z"; do
	expect_refusal "--github-repo '$bad'" "--github-repo" --out "$OUT" --github-repo "$bad"
done
[ ! -e "$OUT" ] || fail "a refused --github-repo created --out"

# --out inside the tree, including through a relative path and the tree root itself; nothing is
# created there.
expect_refusal "--out inside the tree" "inside the agent-bus tree" --out "$AB/dist"
[ ! -e "$AB/dist" ] || fail "--out inside the tree was created"
expect_refusal "--out is the tree root" "inside the agent-bus tree" --out "$AB"
(cd "$AB/scripts" && expect_refusal "relative --out inside the tree" "inside the agent-bus tree" --out ../x) || exit 1
ln -s "$AB/plugins" "$WORK/link-into-tree"
expect_refusal "--out through a symlink into the tree" "inside the agent-bus tree" --out "$WORK/link-into-tree/x"
expect_refusal "--out parent missing" "does not exist" --out "$WORK/no/such/dir"
echo x >"$WORK/afile"
expect_refusal "--out is a file" "not a directory" --out "$WORK/afile"

# Tree dirty, then not on main.
echo x >"$AB/untracked.txt"
expect_refusal "tree dirty (untracked)" "dirty" --out "$OUT"
rm -f "$AB/untracked.txt"
echo '{}' >"$AB/plugins/agent-bus/.claude-plugin/plugin.json.bak"
expect_refusal "tree dirty (untracked plugin file)" "dirty" --out "$OUT"
rm -f "$AB/plugins/agent-bus/.claude-plugin/plugin.json.bak"
g -C "$AB" checkout -q -b feature
expect_refusal "not on main" "not on main" --out "$OUT"
g -C "$AB" checkout -q main
g -C "$AB" checkout -q --detach
expect_refusal "detached HEAD" "not on main" --out "$OUT"
g -C "$AB" checkout -q main

# marketplace.json shape: a second plugin, a renamed marketplace, a symlink.
mj_case() { # mj_case NAME CONTENT WANT
	echo "$2" >"$AB/.claude-plugin/marketplace.json"
	g -C "$AB" commit -q -m "mj: $1" -- .claude-plugin/marketplace.json
	mj_before=$(cat "$AB/.claude-plugin/marketplace.json")
	expect_refusal "marketplace.json $1" "$3" --out "$OUT"
}
mj_case "two plugins" '{"name": "agent-bus", "plugins": [{"name": "agent-bus"}, {"name": "x"}]}' "exactly one plugin"
mj_case "other marketplace name" '{"name": "other", "plugins": [{"name": "agent-bus"}]}' "exactly one plugin"
mj_case "other plugin name" '{"name": "agent-bus", "plugins": [{"name": "x"}]}' "exactly one plugin"
mj_case "not JSON" 'not json' "exactly one plugin"
VICTIM="$WORK/victim.json"
echo "$GOOD_MJ" >"$VICTIM"
rm -f "$AB/.claude-plugin/marketplace.json"
ln -s "$VICTIM" "$AB/.claude-plugin/marketplace.json"
g -C "$AB" add -A && g -C "$AB" commit -q -m "mj: symlink"
mj_before=$(cat "$AB/.claude-plugin/marketplace.json")
expect_refusal "marketplace.json is a symlink" "symlink" --out "$OUT"
[ "$(cat "$VICTIM")" = "$GOOD_MJ" ] || fail "symlink target was changed"
rm -f "$AB/.claude-plugin/marketplace.json"
echo "$GOOD_MJ" >"$AB/.claude-plugin/marketplace.json"
g -C "$AB" add -A && g -C "$AB" commit -q -m "mj: restore"
mj_before=$(cat "$AB/.claude-plugin/marketplace.json")

# A plugin.json version with characters outside [0-9A-Za-z.-] is refused (it reaches the tag,
# the asset name and a sed replacement).
printf '{\n  "name": "agent-bus",\n  "version": "0.1.0/../x"\n}\n' >"$AB/plugins/agent-bus/.claude-plugin/plugin.json"
g -C "$AB" commit -q -m "bad version" -- plugins/agent-bus/.claude-plugin/plugin.json
expect_refusal "plugin.json version with '/'" "plain version" --out "$OUT"
# PLUGIN-141: the release version is X.Y.(Z + commit count), so the source version must be a
# plain X.Y.Z; a pre-release or build suffix, or fewer parts, is refused.
for badver in "0.1.0+abc" "0.1.0-rc1" "0.1" "01.1.0" "0.1.0.1" "v0.1.0"; do
	printf '{\n  "name": "agent-bus",\n  "version": "%s"\n}\n' "$badver" >"$AB/plugins/agent-bus/.claude-plugin/plugin.json"
	g -C "$AB" commit -q -m "bad version $badver" -- plugins/agent-bus/.claude-plugin/plugin.json
	expect_refusal "plugin.json version '$badver'" "plain version X.Y.Z" --out "$OUT"
done
printf '{\n  "name": "agent-bus",\n  "version": "0.1.0"\n}\n' >"$AB/plugins/agent-bus/.claude-plugin/plugin.json"
g -C "$AB" commit -q -m "good version" -- plugins/agent-bus/.claude-plugin/plugin.json

# A committed symlink under plugins/agent-bus is refused after the clone and before the build,
# and the file it points at is not read into any output.
SECRET="$WORK/outside-secret.txt"
echo 'do-not-ship' >"$SECRET"
ln -s "$SECRET" "$AB/plugins/agent-bus/linked.json"
g -C "$AB" add -A && g -C "$AB" commit -q -m "symlink in plugin" || fail "symlink commit"
SOUT="$WORK/out-symlink"
expect_refusal "committed symlink under plugins/agent-bus" "not a regular file" --out "$SOUT"
if [ -e "$SOUT" ] && grep -rq do-not-ship "$SOUT"; then fail "symlink target content reached --out"; fi
g -C "$AB" rm -q plugins/agent-bus/linked.json && g -C "$AB" commit -q -m "drop symlink" || fail "symlink removal"

# PLUGIN-141: a shallow clone is refused before the build (the commit count would be short).
SHALLOW="$WORK/shallow"
g clone -q --depth 1 --branch main "file://$AB" "$SHALLOW" || fail "shallow clone"
[ "$(git -C "$SHALLOW" rev-parse --is-shallow-repository)" = true ] || fail "the clone is not shallow; the case would be vacuous"
sh_out=$(bash "$SHALLOW/scripts/release-plugin.sh" --out "$WORK/out-shallow" 2>&1) && fail "release in a shallow clone succeeded: $sh_out"
case $sh_out in *"REFUSED: the repository is shallow"*) pass "shallow clone refused" ;; *) fail "shallow clone not refused as shallow: $sh_out" ;; esac
case $sh_out in *"building "*) fail "shallow clone refused only after starting the build" ;; esac

# The asset (or its .sha256) already in --out is never overwritten. The out dir has spaces and a
# leading dash, which proves the path reached the check intact.
# The version is 0.1.<commits reachable from HEAD>, with no build metadata.
ver="0.1.$(git -C "$AB" rev-list --count HEAD)"
ODASH="$WORK/-out dir"
mkdir -p "$ODASH"
echo keep >"$ODASH/agent-bus-plugin-$ver.zip"
(cd "$WORK" && expect_refusal "asset exists in --out (spaces, leading dash)" "already exists" --out "-out dir") || exit 1
[ "$(cat "$ODASH/agent-bus-plugin-$ver.zip")" = keep ] || fail "existing asset was overwritten"
rm -f "$ODASH/agent-bus-plugin-$ver.zip"
echo keep >"$ODASH/agent-bus-plugin-$ver.zip.sha256"
expect_refusal "asset .sha256 exists in --out" "already exists" --out "$ODASH"
rm -f "$ODASH/agent-bus-plugin-$ver.zip.sha256"

# --marketplace-out (PLUGIN-139): outside the tree, parent exists, not already there; with --check
# it is a usage error.
expect_refusal "--marketplace-out inside the tree" "inside the agent-bus tree" --out "$OUT" --marketplace-out "$AB/mp.json"
[ ! -e "$AB/mp.json" ] || fail "--marketplace-out inside the tree was created"
expect_refusal "--marketplace-out parent missing" "does not exist" --out "$OUT" --marketplace-out "$WORK/no/such/mp.json"
echo keep >"$WORK/existing-mp.json"
expect_refusal "--marketplace-out exists" "already exists" --out "$OUT" --marketplace-out "$WORK/existing-mp.json"
[ "$(cat "$WORK/existing-mp.json")" = keep ] || fail "existing --marketplace-out was overwritten"
ln -s "$WORK/existing-mp.json" "$WORK/link-mp.json"
expect_refusal "--marketplace-out is a symlink" "already exists" --out "$OUT" --marketplace-out "$WORK/link-mp.json"
expect_refusal "--marketplace-out without a value" "usage" --out "$OUT" --marketplace-out
expect_refusal "--check with --marketplace-out" "usage" --check --marketplace-out "$WORK/mp.json"
expect_refusal "--check with --ci" "usage" --check --ci

# --ci is refused outside GitHub Actions on main at GITHUB_SHA, and without --marketplace-out.
head=$(git -C "$AB" rev-parse HEAD)
MPO="$WORK/ci-mp.json"
expect_refusal "--ci with no GitHub env" "outside GitHub Actions" --ci --out "$OUT" --marketplace-out "$MPO"
(export GITHUB_ACTIONS=false GITHUB_REF=refs/heads/main GITHUB_SHA="$head"
	expect_refusal "--ci with GITHUB_ACTIONS=false" "outside GitHub Actions" --ci --out "$OUT" --marketplace-out "$MPO") || exit 1
for ref in refs/heads/feature refs/heads/main2 refs/tags/main refs/pull/1/merge ""; do
	(export GITHUB_ACTIONS=true GITHUB_REF="$ref" GITHUB_SHA="$head"
		expect_refusal "--ci with GITHUB_REF='$ref'" "GITHUB_REF" --ci --out "$OUT" --marketplace-out "$MPO") || exit 1
done
for sha in "" "${head:0:12}" "${head^^}" "$head
x" "../$head"; do
	(export GITHUB_ACTIONS=true GITHUB_REF=refs/heads/main GITHUB_SHA="$sha"
		expect_refusal "--ci with GITHUB_SHA='$sha'" "GITHUB_SHA" --ci --out "$OUT" --marketplace-out "$MPO") || exit 1
done
(export GITHUB_ACTIONS=true GITHUB_REF=refs/heads/main GITHUB_SHA="$head"
	expect_refusal "--ci without --marketplace-out" "needs --marketplace-out" --ci --out "$OUT") || exit 1
# PLUGIN-139-FU-HARDENING: --ci with GITHUB_OUTPUT unset, empty, missing or not a regular file is
# refused before the build; before the fix it built and then exited 0 with no outputs.
GHO="$WORK/github_output"
: >"$GHO"
(export GITHUB_ACTIONS=true GITHUB_REF=refs/heads/main GITHUB_SHA="$head"
	unset GITHUB_OUTPUT
	expect_refusal "--ci with GITHUB_OUTPUT unset" "GITHUB_OUTPUT" --ci --out "$OUT" --marketplace-out "$MPO") || exit 1
for gho in "" "$WORK/no-such-output" "$WORK"; do
	(export GITHUB_ACTIONS=true GITHUB_REF=refs/heads/main GITHUB_SHA="$head" GITHUB_OUTPUT="$gho"
		expect_refusal "--ci with GITHUB_OUTPUT='$gho'" "GITHUB_OUTPUT" --ci --out "$OUT" --marketplace-out "$MPO") || exit 1
done
[ ! -e "$WORK/no-such-output" ] || fail "a refused --ci run created GITHUB_OUTPUT"
(export GITHUB_ACTIONS=true GITHUB_REF=refs/heads/main GITHUB_SHA=0000000000000000000000000000000000000000 GITHUB_OUTPUT="$GHO"
	expect_refusal "--ci with HEAD not GITHUB_SHA" "is not GITHUB_SHA" --ci --out "$OUT" --marketplace-out "$MPO") || exit 1
# The CI env without --ci changes nothing: a detached HEAD is still refused.
g -C "$AB" checkout -q --detach
(export GITHUB_ACTIONS=true GITHUB_REF=refs/heads/main GITHUB_SHA="$head"
	expect_refusal "CI env without --ci, detached" "not on main" --out "$OUT" --marketplace-out "$MPO") || exit 1
# With --ci and the right env, a detached HEAD passes the branch check and reaches the next
# refusal (the asset already in --out), so no build starts.
CIO="$WORK/ci-out"
mkdir -p "$CIO"
echo keep >"$CIO/agent-bus-plugin-$ver.zip"
(export GITHUB_ACTIONS=true GITHUB_REF=refs/heads/main GITHUB_SHA="$head" GITHUB_OUTPUT="$GHO"
	expect_refusal "--ci detached passes the branch check" "already exists" --ci --out "$CIO" --marketplace-out "$MPO") || exit 1
g -C "$AB" checkout -q main
[ ! -e "$MPO" ] || fail "a refused --ci run wrote --marketplace-out"
[ ! -s "$GHO" ] || fail "a refused --ci run wrote GITHUB_OUTPUT: $(cat "$GHO")"

# End to end against throwaway repos, with gh, curl and wget replaced by stubs that record any
# call and fail, and git wrapped to record every argv. Afterwards: no network tool ran, and no git
# call pushed, fetched, pulled, tagged or touched a remote. (The --check harness itself commits
# marketplace.json in its throwaway copy to stand in for the human step; that is not a remote.)
SHIM="$WORK/shim"
mkdir -p "$SHIM"
real_git=$(command -v git) || fail "git not found"
export RELTEST_GITLOG="$WORK/git.log" RELTEST_NETLOG="$WORK/net.log"
: >"$RELTEST_GITLOG"
: >"$RELTEST_NETLOG"
printf '#!/bin/sh
printf "%%s\n" "$*" >>"$RELTEST_GITLOG"
exec %s "$@"
' "'$real_git'" >"$SHIM/git"
for c in gh curl wget; do
	printf '#!/bin/sh
echo "%s $*" >>"$RELTEST_NETLOG"
exit 99
' "$c" >"$SHIM/$c"
done
chmod 755 "$SHIM"/*
out=$(PATH="$SHIM:$PATH" bash "$REL" --check 2>&1)
rc=$?
[ "$rc" -eq 0 ] || fail "--check exited $rc: $out"
case $out in *"release-plugin: CHECK OK"*) pass "--check end to end" ;; *) fail "--check: no CHECK OK line: $out" ;; esac
[ -s "$RELTEST_GITLOG" ] || fail "the git wrapper recorded nothing; the no-remote check would be vacuous"
grep -q 'clone -q --shared' "$RELTEST_GITLOG" || fail "the git wrapper did not see the release's clone"
# PLUGIN-139-FU-HARDENING: the build clone takes no tags, so the version build-plugin-release.sh
# stamps (git describe --tags --always) is the commit's abbreviated sha whatever tags exist.
grep -q 'clone -q --shared --no-tags' "$RELTEST_GITLOG" || fail "the release's clone fetches tags"
[ ! -s "$RELTEST_NETLOG" ] || fail "a network tool ran: $(cat "$RELTEST_NETLOG")"
if grep -nE '(^| )(push|fetch|pull|ls-remote|remote|tag)( |$)' "$RELTEST_GITLOG"; then
	fail "a git call pushed, fetched, pulled, tagged or used a remote"
fi
pass "no network tool and no remote or tag git call during --check"
echo "PASS: release-plugin_test.sh"
