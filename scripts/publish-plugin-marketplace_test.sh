#!/usr/bin/env bash
# scripts/publish-plugin-marketplace_test.sh — PLUGIN-134 (closes D6).
#
# 1. The refusal cases of publish-plugin-marketplace.sh, run against a small
#    throwaway "agent-bus" git repo that holds only the two scripts. Every
#    refusal happens before the build, so these need no Go toolchain.
# 2. `publish-plugin-marketplace.sh --check`, which copies this working tree
#    into a throwaway repo on `main`, publishes into a throwaway marketplace
#    repo, and asserts the commit, tag, file list, digests and version stamp,
#    and that ignored and skip-worktree files do not reach the build.
#
# Everything is under a mktemp dir in ${TMPDIR:-/tmp}; nothing is pushed and
# this repository's git state is not touched.
set -uo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" >/dev/null 2>&1 && pwd -P)"
PUB="${SCRIPT_DIR}/publish-plugin-marketplace.sh"

fail() { echo "FAIL: $*" >&2; exit 1; }
pass() { echo "ok: $*"; }

[ -f "$PUB" ] || fail "missing $PUB"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/abpub-test.XXXXXX")" || fail "mktemp"
trap 'rm -rf "$WORK"' EXIT

g() { git -c user.name=t -c user.email=t@example.invalid -c commit.gpgsign=false -c tag.gpgsign=false "$@"; }
newrepo() { # newrepo DIR — empty repo on branch main
	mkdir -p "$1" && g -C "$1" init -q && g -C "$1" symbolic-ref HEAD refs/heads/main
}

# Fake agent-bus: the two scripts plus a plugin dir, committed on main.
AB="$WORK/ab"
newrepo "$AB"
mkdir -p "$AB/scripts" "$AB/plugins/agent-bus/.claude-plugin"
cp -p "$PUB" "$AB/scripts/"
cp -p "$SCRIPT_DIR/build-plugin-release.sh" "$AB/scripts/"
printf '{\n  "name": "agent-bus",\n  "version": "0.1.0"\n}\n' >"$AB/plugins/agent-bus/.claude-plugin/plugin.json"
g -C "$AB" add -A && g -C "$AB" commit -q -m init || fail "fake agent-bus commit"

M="$WORK/market"
newrepo "$M"
echo "# marketplace" >"$M/README.md"
mkdir -p "$M/docs" && echo doc >"$M/docs/x.md"
g -C "$M" add README.md docs && g -C "$M" commit -q -m init || fail "market commit"
m_head=$(git -C "$M" rev-parse HEAD)
m_tags=

# expect_refusal NAME WANT-SUBSTRING ARGS... — exit non-zero, message matches,
# marketplace HEAD unchanged and no tag created.
expect_refusal() {
	local name=$1 want=$2 out rc
	shift 2
	out=$(bash "$AB/scripts/publish-plugin-marketplace.sh" "$@" 2>&1)
	rc=$?
	[ "$rc" -ne 0 ] || fail "$name: exited 0: $out"
	case $out in
	*"$want"*) ;;
	*) fail "$name: want message containing '$want', got: $out" ;;
	esac
	case $out in
	*"building "*) fail "$name: refused only after starting the build: $out" ;;
	esac
	[ "$(git -C "$M" rev-parse HEAD)" = "$m_head" ] || fail "$name: marketplace HEAD moved"
	[ "$(git -C "$M" tag)" = "$m_tags" ] || fail "$name: the tag list changed"
	pass "$name"
}

expect_refusal "no --repo" "usage"
expect_refusal "--repo not a git work tree" "not a git work tree" --repo "$WORK/nope"
mkdir -p "$WORK/plain" && expect_refusal "--repo plain dir" "not a git work tree" --repo "$WORK/plain"
expect_refusal "--repo is a subdirectory of a repo" "top level" --repo "$M/docs"
mkdir -p "$M/subdir" && touch "$M/subdir/.keep"
expect_refusal "--repo dirty (untracked file)" "--repo is dirty" --repo "$M"
rm -rf "$M/subdir"
echo change >>"$M/README.md"
expect_refusal "--repo dirty (modified file)" "--repo is dirty" --repo "$M"
git -C "$M" checkout -q -- README.md

# --repo inside the agent-bus tree, and the agent-bus tree inside --repo.
newrepo "$AB/inner"
expect_refusal "--repo inside agent-bus" "inside the agent-bus" --repo "$AB/inner"
rm -rf "$AB/inner"
OUTER="$WORK/outer"
newrepo "$OUTER"
cp -Rp "$AB" "$OUTER/ab"
echo "/ab/" >"$OUTER/.gitignore"
g -C "$OUTER" add .gitignore && g -C "$OUTER" commit -q -m init
outer_head=$(git -C "$OUTER" rev-parse HEAD)
out=$(bash "$OUTER/ab/scripts/publish-plugin-marketplace.sh" --repo "$OUTER" 2>&1) &&
	fail "agent-bus inside --repo: exited 0: $out"
case $out in *"contains the agent-bus"*) ;; *) fail "agent-bus inside --repo: $out" ;; esac
case $out in *"building "*) fail "agent-bus inside --repo: build started: $out" ;; esac
[ "$(git -C "$OUTER" rev-parse HEAD)" = "$outer_head" ] || fail "agent-bus inside --repo: outer HEAD moved"
pass "agent-bus inside --repo"

# A second worktree of agent-bus itself.
g -C "$AB" worktree add -q "$WORK/abwt" -b other 2>/dev/null || fail "worktree add"
expect_refusal "--repo is a worktree of agent-bus" "agent-bus repository" --repo "$WORK/abwt"
g -C "$AB" worktree remove --force "$WORK/abwt"

# agent-bus tree dirty, then not on main.
echo x >"$AB/untracked.txt"
expect_refusal "agent-bus tree dirty" "agent-bus tree is dirty" --repo "$M"
rm -f "$AB/untracked.txt"
g -C "$AB" checkout -q -b feature
expect_refusal "agent-bus not on main" "not on main" --repo "$M"
g -C "$AB" checkout -q main

# The release tag for this commit already exists.
ver="0.1.0+$(git -C "$AB" rev-parse --short=12 HEAD)"
g -C "$M" tag -a -m pre "agent-bus-v$ver"
m_tags=$(git -C "$M" tag)
expect_refusal "release tag already exists" "already exists" --repo "$M"
git -C "$M" tag -d "agent-bus-v$ver" >/dev/null
m_tags=

# A committed symlink at a path the script removes or writes is refused, and the
# target outside the clone is left alone.
VICTIM="$WORK/victim"
mkdir -p "$VICTIM/agent-bus" && echo keep >"$VICTIM/agent-bus/keep" && echo keep >"$VICTIM/file"
for case in plugins plugins/agent-bus .claude-plugin .claude-plugin/marketplace.json SHA256SUMS; do
	S="$WORK/sym-$(echo "$case" | tr '/.' '__')"
	newrepo "$S"
	mkdir -p "$S/$(dirname "$case")"
	case $case in
	plugins | .claude-plugin) ln -s "$VICTIM" "$S/$case" ;;
	plugins/agent-bus) ln -s "$VICTIM/agent-bus" "$S/$case" ;;
	*) ln -s "$VICTIM/file" "$S/$case" ;;
	esac
	g -C "$S" add -A && g -C "$S" commit -q -m sym || fail "symlink repo commit ($case)"
	out=$(bash "$AB/scripts/publish-plugin-marketplace.sh" --repo "$S" 2>&1) &&
		fail "symlink at $case: exited 0: $out"
	case $out in *"symlink at $case"*) ;; *) fail "symlink at $case: wrong refusal: $out" ;; esac
	[ "$(cat "$VICTIM/agent-bus/keep")" = keep ] && [ "$(cat "$VICTIM/file")" = keep ] ||
		fail "symlink at $case: target outside the clone was changed"
	pass "--repo symlink at $case"
done

# A relative --repo with spaces and a leading dash is passed through intact (still refused
# here: it is dirty, which proves the path reached git).
SP="$WORK/-a dir with spaces"
newrepo "$SP"
touch "$SP/stray"
(cd "$WORK" && expect_refusal "--repo with spaces and a leading dash" "--repo is dirty" --repo "-a dir with spaces") ||
	exit 1

# End to end against throwaway repos.
out=$(bash "$PUB" --check 2>&1)
rc=$?
[ "$rc" -eq 0 ] || fail "--check exited $rc: $out"
case $out in *"publish-plugin-marketplace: CHECK OK"*) pass "--check end to end" ;; *) fail "--check: no CHECK OK line: $out" ;; esac
echo "PASS: publish-plugin-marketplace_test.sh"
