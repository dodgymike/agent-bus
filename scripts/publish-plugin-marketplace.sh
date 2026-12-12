#!/usr/bin/env bash
# scripts/publish-plugin-marketplace.sh — publish the agent-bus Claude Code plugin into a local
# clone of the separate public marketplace repo (PLUGIN-134, decision D6).
#
#   publish-plugin-marketplace.sh --repo DIR   build, verify, replace DIR/plugins/agent-bus,
#                                              write marketplace.json + SHA256SUMS, commit, tag
#   publish-plugin-marketplace.sh --check      run the same end to end against throwaway repos
#                                              under ${TMPDIR:-/tmp} and assert the result
#
# DIR is a local clone of the marketplace repo (for example dodgymike/agent-bus-plugins). The
# script commits in DIR with an explicit pathspec and creates an annotated tag. It never pushes,
# never fetches, and never writes to this repository's git state: the maintainer reviews DIR and
# pushes by hand. The script itself makes no network call; `go build` (inside
# build-plugin-release.sh) can download modules into the module cache when it is cold, and those
# are checked against go.sum.
#
# Refuses (exit 1, before building) when: DIR is not the top level of a git work tree; DIR is
# inside this repository, contains it, or shares its git directory (another worktree of
# agent-bus); this tree is dirty or not on branch main; DIR is dirty; DIR has a symlink at
# plugins, plugins/agent-bus, .claude-plugin, .claude-plugin/marketplace.json or SHA256SUMS (writes
# would follow it out of DIR); the release tag already exists.
#
# The build runs in a `git clone --shared` of this repository checked out at HEAD's commit, so
# ignored, skip-worktree or assume-unchanged files in this working tree cannot reach the binaries,
# and a `go.work` above this tree is not used (GOWORK=off).
#
# The published plugin.json carries version "<source version>+<12-char commit>", so every
# release from a new commit has a new version. Claude Code detects an update only when that
# computed version changes, and plugin.json's version wins over the marketplace entry's
# (code.claude.com/docs/en/plugins/loading.md, "How Claude Code computes the version"). The
# source plugin.json in this repo is not edited. marketplace.json sets no version, so the two
# cannot disagree.
#
# The binaries are built by scripts/build-plugin-release.sh. They are committed in DIR only and
# stay untracked here (DECISIONS.md 2026-11-15 PLUGIN-17).
set -euo pipefail
unset CDPATH

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
targets="linux/amd64 linux/arm64 darwin/arm64 darwin/amd64"
me=publish-plugin-marketplace

die() { echo "$me: REFUSED: $*" >&2; exit 1; }
usage() { echo "usage: $0 --repo DIR | --check" >&2; exit 2; }
sum() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

mode=
repo=
while [ $# -gt 0 ]; do
	case $1 in
	--check) mode=check ;;
	--repo)
		[ $# -ge 2 ] || usage
		mode=publish
		repo=$2
		shift
		;;
	*) usage ;;
	esac
	shift
done
[ -n "$mode" ] || usage

# ---------------------------------------------------------------------------------------------
# --check: copy this tree (tracked plus untracked-not-ignored files, working-tree content) into a
# throwaway repo on main, publish into a throwaway marketplace repo, assert, publish again.
# ---------------------------------------------------------------------------------------------
if [ "$mode" = check ]; then
	work=$(mktemp -d "${TMPDIR:-/tmp}/abpub-check.XXXXXX")
	trap 'rm -rf "$work"' EXIT
	g() { git -c user.name=agent-bus-check -c user.email=check@example.invalid \
		-c commit.gpgsign=false -c tag.gpgsign=false "$@"; }
	newrepo() { mkdir -p "$1" && g -C "$1" init -q && g -C "$1" symbolic-ref HEAD refs/heads/main; }
	fail() { echo "$me: CHECK FAILED: $*" >&2; exit 1; }

	ab="$work/agent-bus"
	newrepo "$ab"
	if git -C "$root" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
		(cd "$root" && git ls-files -z --cached --others --exclude-standard | while IFS= read -r -d '' f; do
			[ -e "$f" ] || continue # deleted in the working tree
			mkdir -p "$ab/$(dirname -- "$f")"
			cp -p -- "$f" "$ab/$f"
		done)
	else
		cp -Rp "$root/." "$ab/"
	fi
	g -C "$ab" add -A
	g -C "$ab" commit -q -m "check copy"
	# Working-tree content that is not the commit must not reach the build: a nested ignored
	# worktree-like directory, a skip-worktree .go file changed so it no longer compiles, and a
	# skip-worktree plugin file changed in place. `git status` reports none of them, so the clean
	# check passes. (This repo's .gitignore re-includes *.go, so a plain ignored .go file is not
	# possible here; skip-worktree is the case that reaches the compiler.)
	mkdir -p "$ab/.claude/worktrees/x/cmd" && echo "package x" >"$ab/.claude/worktrees/x/cmd/x.go"
	printf '\n%s\n' /.claude/worktrees/ >>"$ab/.git/info/exclude"
	git -C "$ab" update-index --skip-worktree cmd/agent-busctl/main.go
	echo "this line does not compile" >>"$ab/cmd/agent-busctl/main.go"
	skipf=plugins/agent-bus/hooks/env.sh
	git -C "$ab" update-index --skip-worktree "$skipf"
	echo "# not committed" >>"$ab/$skipf"
	st=$(git -C "$ab" status --porcelain --untracked-files=all)
	[ -z "$st" ] || fail "check copy is not clean: $st"
	m="$work/market"
	newrepo "$m"
	echo "# agent-bus plugin marketplace (check)" >"$m/README.md"
	g -C "$m" add README.md
	g -C "$m" commit -q -m init
	# Identity and no signing for the throwaway marketplace commits and tag.
	g -C "$m" config user.name agent-bus-check
	g -C "$m" config user.email check@example.invalid
	g -C "$m" config commit.gpgsign false
	g -C "$m" config tag.gpgsign false

	bash "$ab/scripts/publish-plugin-marketplace.sh" --repo "$m" || fail "publish exited non-zero"

	base=$(sed -n 's/^[[:space:]]*"version":[[:space:]]*"\([^"]*\)".*/\1/p' "$ab/plugins/agent-bus/.claude-plugin/plugin.json")
	want_ver="$base+$(git -C "$ab" rev-parse --short=12 HEAD)"
	tag="agent-bus-v$want_ver"
	[ "$(git -C "$m" cat-file -t "refs/tags/$tag" 2>/dev/null)" = tag ] || fail "no annotated tag $tag"
	[ "$(git -C "$m" rev-parse "$tag^{commit}")" = "$(git -C "$m" rev-parse HEAD)" ] || fail "tag is not HEAD"
	[ -z "$(git -C "$m" status --porcelain --untracked-files=all)" ] || fail "marketplace repo left dirty"

	want_list=$(
		cd "$ab" && {
			echo .claude-plugin/marketplace.json
			echo README.md
			echo SHA256SUMS
			git ls-files -- plugins/agent-bus
			for t in $targets; do echo "plugins/agent-bus/libexec/agent-busctl-${t%/*}-${t#*/}"; done
		} | LC_ALL=C sort
	)
	got_list=$(git -C "$m" ls-tree -r --name-only HEAD | LC_ALL=C sort)
	[ "$got_list" = "$want_list" ] || fail "published file list differs:
--- want
$want_list
--- got
$got_list"
	(cd "$m" && sum -c SHA256SUMS >/dev/null) || fail "SHA256SUMS does not verify"
	[ "$(wc -l <"$m/SHA256SUMS" | tr -d ' ')" = 4 ] || fail "SHA256SUMS is not four lines"
	grep -q "\"version\": \"$want_ver\"" "$m/plugins/agent-bus/.claude-plugin/plugin.json" ||
		fail "published plugin.json version is not $want_ver"
	grep -q '"version"' "$m/.claude-plugin/marketplace.json" && fail "marketplace.json sets a version"
	grep -q '"source": "./plugins/agent-bus"' "$m/.claude-plugin/marketplace.json" || fail "marketplace.json source"
	cmp -s <(git -C "$ab" show "HEAD:$skipf") "$m/$skipf" || fail "published $skipf is not the committed content"
	help=$("$m/plugins/agent-bus/bin/agent-busctl" status --help 2>&1) || fail "shim status --help: $help"
	case $help in *"agent-busctl status"*) ;; *) fail "unexpected status --help output: $help" ;; esac

	# Same commit again: the tag exists, so it is refused and nothing moves.
	head=$(git -C "$m" rev-parse HEAD)
	if out2=$(bash "$ab/scripts/publish-plugin-marketplace.sh" --repo "$m" 2>&1); then
		fail "second publish of the same commit succeeded"
	fi
	case $out2 in *"already exists"*) ;; *) fail "second publish not refused for the existing tag: $out2" ;; esac
	case $out2 in *"building "*) fail "second publish started a build before refusing: $out2" ;; esac
	[ "$(git -C "$m" rev-parse HEAD)" = "$head" ] || fail "second publish moved HEAD"

	# A new agent-bus commit publishes as a new version and replaces, not merges, the plugin dir.
	echo "check" >"$ab/plugins/agent-bus/skills/agent-bus/CHECK.md"
	g -C "$ab" add -A && g -C "$ab" commit -q -m "check: add a file"
	git -C "$ab" rm -q -- plugins/agent-bus/skills/agent-bus/CHECK.md
	g -C "$ab" commit -q -m "check: remove it"
	bash "$ab/scripts/publish-plugin-marketplace.sh" --repo "$m" >/dev/null || fail "second release failed"
	ver2="$base+$(git -C "$ab" rev-parse --short=12 HEAD)"
	[ "$ver2" != "$want_ver" ] || fail "version did not change between releases"
	git -C "$m" rev-parse -q --verify "refs/tags/agent-bus-v$ver2" >/dev/null || fail "no tag for $ver2"
	[ "$(git -C "$m" ls-tree -r --name-only HEAD | LC_ALL=C sort)" = "$want_list" ] ||
		fail "second release file list differs"

	echo "$me: CHECK OK ($want_ver, $ver2)"
	exit 0
fi

# ---------------------------------------------------------------------------------------------
# publish
# ---------------------------------------------------------------------------------------------

# The marketplace repo: the top level of a git work tree, outside this repo, and clean.
[ -d "$repo" ] || die "--repo $repo is not a git work tree"
repo=$(cd -- "$repo" && pwd -P)
[ "$(git -C "$repo" rev-parse --is-inside-work-tree 2>/dev/null || true)" = true ] ||
	die "--repo $repo is not a git work tree"
top=$(cd -- "$(git -C "$repo" rev-parse --show-toplevel)" && pwd -P)
[ "$top" = "$repo" ] || die "--repo $repo is not the top level of its git work tree ($top)"
case "$repo/" in "$root/"*) die "--repo $repo is inside the agent-bus tree $root" ;; esac
case "$root/" in "$repo/"*) die "--repo $repo contains the agent-bus tree $root" ;; esac
ab_common=$(cd "$root" && cd -- "$(git rev-parse --git-common-dir)" && pwd -P)
m_common=$(cd "$repo" && cd -- "$(git rev-parse --git-common-dir)" && pwd -P)
[ "$ab_common" != "$m_common" ] || die "--repo $repo is a worktree of the agent-bus repository"

# This tree: clean (untracked files count; ignored files such as dist/ do not) and on main.
# Checked after the --repo location, so a repo nested in this tree is reported as nested.
[ -z "$(git -C "$root" status --porcelain --untracked-files=all)" ] ||
	die "the agent-bus tree is dirty; commit or remove the changes first"
branch=$(git -C "$root" symbolic-ref -q --short HEAD || true)
[ "$branch" = main ] || die "the agent-bus tree is not on main (HEAD: ${branch:-detached})"

[ -z "$(git -C "$repo" status --porcelain --untracked-files=all)" ] ||
	die "--repo is dirty: $repo; commit or remove the changes first"
# A committed symlink at any path this script removes or writes would send the write outside DIR.
for p in plugins plugins/agent-bus .claude-plugin .claude-plugin/marketplace.json SHA256SUMS; do
	[ ! -L "$repo/$p" ] || die "--repo has a symlink at $p; refusing to write through it"
done

commit=$(git -C "$root" rev-parse HEAD)
src_json="plugins/agent-bus/.claude-plugin/plugin.json"
base=$(git -C "$root" show "$commit:$src_json" | sed -n 's/^[[:space:]]*"version":[[:space:]]*"\([^"]*\)".*/\1/p')
case $base in
"" | *[!0-9A-Za-z.-]*) die "cannot read a plain version from $src_json (got '$base')" ;;
esac
version="$base+$(git -C "$root" rev-parse --short=12 "$commit")"
tag="agent-bus-v$version"
git -C "$repo" check-ref-format "refs/tags/$tag" || die "invalid tag name $tag"
if git -C "$repo" rev-parse -q --verify "refs/tags/$tag" >/dev/null; then
	die "tag $tag already exists in $repo; this commit is already published"
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/abpub.XXXXXX")
trap 'rm -rf "$work"' EXIT

# Build from a clean checkout of $commit (a --shared clone reads this repository's objects and
# writes nothing to it), using that commit's release script, then verify the digest.
src="$work/src"
git clone -q --shared --no-checkout -- "$root" "$src"
git -C "$src" -c advice.detachedHead=false checkout -q --detach "$commit"
[ "$(git -C "$src" rev-parse HEAD)" = "$commit" ] || die "clone is not at $commit"
GOWORK=off GOFLAGS=-mod=readonly bash "$src/scripts/build-plugin-release.sh" --out "$work/out"
archives=("$work"/out/agent-bus-plugin-*.tar.gz)
[ "${#archives[@]}" = 1 ] && [ -f "${archives[0]}" ] || die "expected exactly one archive in $work/out"
archive=${archives[0]}
(cd "$work/out" && sum -c "$(basename "$archive").sha256" >/dev/null) || die "archive sha256 mismatch"
mkdir -p "$work/unp"
tar -C "$work/unp" -xzf "$archive"
pdir="$work/unp/agent-bus"

# The archive must hold exactly the tracked plugin files plus the four binaries: no other file,
# and nothing that is not a regular file or directory (no symlink, device or fifo).
[ -z "$(cd "$work/unp" && find . ! -type f ! -type d)" ] || die "archive holds a non-regular file"
want=$(
	cd "$src" && {
		git ls-files -- plugins/agent-bus | sed 's#^plugins/##'
		for t in $targets; do echo "agent-bus/libexec/agent-busctl-${t%/*}-${t#*/}"; done
	} | LC_ALL=C sort
)
got=$(cd "$work/unp" && find agent-bus -type f | LC_ALL=C sort)
[ "$got" = "$want" ] || die "archive file list differs from tracked plugin files plus binaries:
--- want
$want
--- got
$got"

# Stamp the published plugin.json only.
grep -q '^[[:space:]]*"version":' "$pdir/.claude-plugin/plugin.json" || die "no version line in plugin.json"
sed "s/^\([[:space:]]*\"version\":[[:space:]]*\"\)[^\"]*\"/\1$version\"/" \
	"$pdir/.claude-plugin/plugin.json" >"$work/plugin.json"
grep -q "\"version\": \"$version\"" "$work/plugin.json" || die "version stamp failed"
cat "$work/plugin.json" >"$pdir/.claude-plugin/plugin.json"

# Replace the plugin directory in the marketplace repo.
rm -rf -- "$repo/plugins/agent-bus"
mkdir -p -- "$repo/plugins/agent-bus" "$repo/.claude-plugin"
cp -Rp -- "$pdir/." "$repo/plugins/agent-bus/"

desc='Read, send and acknowledge agent-bus messages through the agent-busctl CLI, with rules for handling content from other agents.'
cat >"$work/marketplace.json" <<EOF
{
  "name": "agent-bus",
  "description": "Claude Code plugins for the agent-bus inter-agent message bus.",
  "owner": {
    "name": "Mike Davis"
  },
  "plugins": [
    {
      "name": "agent-bus",
      "description": "$desc",
      "source": "./plugins/agent-bus",
      "category": "development"
    }
  ]
}
EOF

(cd "$repo" && for t in $targets; do
	sum "plugins/agent-bus/libexec/agent-busctl-${t%/*}-${t#*/}"
done) >"$work/SHA256SUMS"
# mv replaces the directory entry; it does not write through an existing symlink.
mv -f -- "$work/marketplace.json" "$repo/.claude-plugin/marketplace.json"
mv -f -- "$work/SHA256SUMS" "$repo/SHA256SUMS"

# Stage with an explicit pathspec (-f: a .gitignore in the marketplace repo must not drop a
# binary), then check that every added or modified path is one we wrote.
paths=(plugins/agent-bus .claude-plugin/marketplace.json SHA256SUMS)
git -C "$repo" add -A -f -- "${paths[@]}"
allowed=$(
	{
		echo .claude-plugin/marketplace.json
		echo SHA256SUMS
		echo "$want" | sed 's#^#plugins/#'
	} | LC_ALL=C sort
)
staged=$(git -C "$repo" diff --cached --name-only --diff-filter=d | LC_ALL=C sort)
extra=$(LC_ALL=C comm -13 <(echo "$allowed") <(echo "$staged"))
[ -z "$extra" ] || die "unexpected staged paths in $repo:
$extra"
deleted=$(git -C "$repo" diff --cached --name-only --diff-filter=D | grep -v '^plugins/agent-bus/' || true)
[ -z "$deleted" ] || die "unexpected staged deletions in $repo:
$deleted"

msg="agent-bus plugin $version

Built from agent-bus commit $commit by scripts/publish-plugin-marketplace.sh."
git -C "$repo" commit -q -m "$msg" -- "${paths[@]}"
git -C "$repo" tag -a -m "agent-bus plugin $version (agent-bus $commit)" "$tag"

echo "$me: committed $(git -C "$repo" rev-parse --short HEAD) and tagged $tag in $repo"
printf '%s: review with: git -C %q show --stat HEAD\n' "$me" "$repo"
echo "$me: nothing was pushed"
