#!/usr/bin/env bash
# scripts/release-plugin.sh — build the agent-bus Claude Code plugin as a GitHub Release zip and
# point .claude-plugin/marketplace.json at it (PLUGIN-138, decision D6 revised 2026-12-13).
#
#   release-plugin.sh --out DIR [--github-repo OWNER/REPO] [--marketplace-out FILE] [--ci]
#       build, verify, write DIR/<asset>.zip and DIR/<asset>.zip.sha256, rewrite
#       .claude-plugin/marketplace.json in this working tree (or write the rewritten copy to FILE
#       and leave the tree's copy alone), print the release steps
#       --ci: for .github/workflows/plugin-release.yml only. Accepted only when GITHUB_ACTIONS=true,
#       GITHUB_REF=refs/heads/main and HEAD is GITHUB_SHA; then a detached HEAD is allowed instead
#       of branch main, --marketplace-out is required, GITHUB_OUTPUT must name an existing
#       regular file, and tag, asset, sha256, url, version and commit are appended to it
#       (PLUGIN-139; the GITHUB_OUTPUT check is PLUGIN-139-FU-HARDENING).
#   release-plugin.sh --check
#       run the same end to end against a throwaway copy of this tree under ${TMPDIR:-/tmp}
#
# The marketplace entry uses the `archive` plugin source:
#   {"source":"archive","url":"https://github.com/OWNER/REPO/releases/download/<tag>/<asset>",
#    "sha256":"<64 lowercase hex>"}
# Claude Code accepts only a zip for that source, with the plugin root at the top of the zip or
# one directory down; this zip has it at the top (.claude-plugin/plugin.json is a top-level entry).
# code.claude.com/docs/en/plugins/marketplace-reference.md#archive-plugin-source
#
# Version (PLUGIN-141 scheme, DECISIONS.md 2026-12-13): the source plugin.json holds a plain
# X.Y.Z; a release of commit C is X.Y.(Z + `git rev-list --count C`), a plain semver with no build
# metadata. The count is every commit reachable from C, so a descendant of C always gets a greater
# version (its ancestor set is a strict superset), whichever parent a merge puts main on, and the
# same commit always gets the same version. The zipped plugin.json, the rewritten marketplace
# entry's "version", the tag (plugin-v<version>) and the asset name (agent-bus-plugin-<version>.zip)
# carry the same string; the commit sha is in the release title and notes. The count needs the
# full history, so a shallow repository is refused. Claude Code computes a plugin's version from
# plugin.json first, then the marketplace entry, and caches by it
# (code.claude.com/docs/en/plugins/loading.md, "How Claude Code computes the version"). The source
# plugin.json in this repo is not edited.
#
# This script makes no network call, and it never commits, tags, pushes or uploads. `go build`
# (inside build-plugin-release.sh) can download modules into the module cache when it is cold;
# they are checked against go.sum. The asset must be uploaded BEFORE marketplace.json is pushed:
# the script prints the order.
#
# Refuses (exit 1, before building) when: --github-repo is not OWNER/REPO in GitHub's character
# set; --out is inside this tree; this tree is dirty or not on branch main; marketplace.json is a
# symlink or does not list exactly one plugin named agent-bus; the asset already exists in --out;
# `zip`, `unzip` or `python3` is missing; the repository is shallow; the source plugin.json version
# is not a plain X.Y.Z; --marketplace-out is inside this tree, already exists or
# its parent does not exist; --ci is given outside the GitHub Actions environment stated above,
# without --marketplace-out, or with GITHUB_OUTPUT unset or not an existing regular file.
#
# The zip is reproducible for a given commit and Go toolchain: every file's mtime is set to the
# commit time and zip runs with TZ=UTC and -X, so the CI workflow can rebuild a commit and compare
# the digest with an asset it already uploaded.
#
# The build runs in a `git clone --shared --no-tags` of this repository checked out at HEAD's
# commit, with core.abbrev=12 and git hooks disabled. build-plugin-release.sh stamps the binaries
# with `git describe --tags --always`; with no tags in the clone that is always the commit's
# 12-character sha, so a tag fetched into this tree (actions/checkout with fetch-depth 0, or the
# release tag itself on a re-run) cannot change the zip's bytes (PLUGIN-139-FU-HARDENING). Because
# the build reads the clone and not this working tree, ignored, skip-worktree or assume-unchanged files in this working tree
# cannot reach the archive, and a `go.work` above this tree is not used (GOWORK=off). No binary is
# written into this tree (DECISIONS.md 2026-11-15 PLUGIN-17).
set -euo pipefail
unset CDPATH

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
targets="linux/amd64 linux/arm64 darwin/arm64 darwin/amd64"
me=release-plugin

die() { echo "$me: REFUSED: $*" >&2; exit 1; }
usage() { echo "usage: $0 --out DIR [--github-repo OWNER/REPO] [--marketplace-out FILE] [--ci] | --check" >&2; exit 2; }
sum() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

mode=
out=
ghrepo=dodgymike/agent-bus
ci=
mpout=
while [ $# -gt 0 ]; do
	case $1 in
	--check) [ -z "$mode" ] || usage; mode=check ;;
	--ci) ci=1 ;;
	--marketplace-out)
		[ $# -ge 2 ] || usage
		mpout=$2
		[ -n "$mpout" ] || usage
		shift
		;;
	--out)
		[ $# -ge 2 ] || usage
		[ "$mode" != check ] || usage
		mode=release
		out=$2
		shift
		;;
	--github-repo)
		[ $# -ge 2 ] || usage
		ghrepo=$2
		shift
		;;
	*) usage ;;
	esac
	shift
done
[ -n "$mode" ] || usage
[ "$mode" = release ] || [ -z "$ci$mpout" ] || usage

# ---------------------------------------------------------------------------------------------
# --check: copy this tree (tracked plus untracked-not-ignored files, working-tree content) into a
# throwaway repo on main, release into a throwaway out dir, assert, then release a second commit.
# ---------------------------------------------------------------------------------------------
if [ "$mode" = check ]; then
	work=$(mktemp -d "${TMPDIR:-/tmp}/abrel-check.XXXXXX")
	trap 'rm -rf "$work"' EXIT
	g() { git -c user.name=agent-bus-check -c user.email=check@example.invalid \
		-c commit.gpgsign=false -c core.hooksPath=/dev/null "$@"; }
	fail() { echo "$me: CHECK FAILED: $*" >&2; exit 1; }

	ab="$work/agent-bus"
	mkdir -p "$ab" && g -C "$ab" init -q && g -C "$ab" symbolic-ref HEAD refs/heads/main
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
	# Working-tree content that is not the commit must not reach the archive: a nested ignored
	# directory, a skip-worktree .go file changed so it no longer compiles, and a skip-worktree
	# plugin file changed in place. `git status` reports none of them.
	mkdir -p "$ab/.claude/worktrees/x/cmd" && echo "package x" >"$ab/.claude/worktrees/x/cmd/x.go"
	printf '\n%s\n' /.claude/worktrees/ >>"$ab/.git/info/exclude"
	git -C "$ab" update-index --skip-worktree cmd/agent-busctl/main.go
	echo "this line does not compile" >>"$ab/cmd/agent-busctl/main.go"
	skipf=plugins/agent-bus/hooks/env.sh
	git -C "$ab" update-index --skip-worktree "$skipf"
	echo "# not committed" >>"$ab/$skipf"
	[ -z "$(git -C "$ab" status --porcelain --untracked-files=all)" ] || fail "check copy is not clean"

	o="$work/out dir"
	relout=$(bash "$ab/scripts/release-plugin.sh" --out "$o" 2>&1) || fail "release exited non-zero: $relout"

	base=$(sed -n 's/^[[:space:]]*"version":[[:space:]]*"\([^"]*\)".*/\1/p' "$ab/plugins/agent-bus/.claude-plugin/plugin.json")
	# X.Y.(Z + commit count); the check copy is one commit, so the count is 1.
	relver() { echo "${base%.*}.$((${base##*.} + $(git -C "$ab" rev-list --count "$1")))"; }
	ver=$(relver HEAD)
	case $ver in *+*) fail "version $ver has build metadata" ;; esac
	tag="plugin-v$ver"
	asset="agent-bus-plugin-$ver.zip"
	url="https://github.com/dodgymike/agent-bus/releases/download/$tag/$asset"
	[ -f "$o/$asset" ] && [ -f "$o/$asset.sha256" ] || fail "no $asset and .sha256 in the out dir"
	[ "$(find "$o" -mindepth 1 | wc -l | tr -d ' ')" = 2 ] || fail "out dir holds more than the zip and .sha256"
	(cd "$o" && sum -c "$asset.sha256" >/dev/null) || fail ".sha256 does not verify against the zip"
	hex=$(sum "$o/$asset" | cut -d' ' -f1)
	[ "$(cat "$o/$asset.sha256")" = "$hex  $asset" ] || fail ".sha256 line is not '<hex>  $asset'"

	# The zip: plugin root at the top, exactly the tracked plugin files plus the four binaries,
	# exec bits kept on the shim and the binaries, plugin.json stamped, committed content only.
	unp="$work/unzipped"
	mkdir -p "$unp" && unzip -q "$o/$asset" -d "$unp" || fail "unzip failed"
	want=$(
		cd "$ab" && {
			git ls-files -- plugins/agent-bus | sed 's#^plugins/agent-bus/##'
			for t in $targets; do echo "libexec/agent-busctl-${t%/*}-${t#*/}"; done
		} | LC_ALL=C sort
	)
	got=$(cd "$unp" && find . -type f | sed 's#^\./##' | LC_ALL=C sort)
	[ "$got" = "$want" ] || fail "zip file list differs:
--- want
$want
--- got
$got"
	[ -z "$(cd "$unp" && find . ! -type f ! -type d)" ] || fail "zip holds a non-regular file"
	# Modes as stored in the zip's unix external attributes (what an extractor that honours them
	# restores): 0755 for the shim and binaries, 0644 for every other file.
	badmodes=$(zipinfo "$o/$asset" | awk '$1 ~ /^-/ {
		f = $NF; want = (f == "bin/agent-busctl" || f ~ /^libexec\//) ? "-rwxr-xr-x" : "-rw-r--r--"
		if ($1 != want) print f " " $1 " want " want }')
	[ -z "$badmodes" ] || fail "zip entry modes: $badmodes"
	[ -x "$unp/bin/agent-busctl" ] || fail "bin/agent-busctl lost its exec bit"
	for t in $targets; do
		[ -x "$unp/libexec/agent-busctl-${t%/*}-${t#*/}" ] || fail "libexec binary for $t lost its exec bit"
	done
	grep -q "\"version\": \"$ver\"" "$unp/.claude-plugin/plugin.json" || fail "zipped plugin.json version is not $ver"
	cmp -s <(git -C "$ab" show "HEAD:$skipf") "$unp/hooks/env.sh" || fail "zipped $skipf is not the committed content"
	help=$("$unp/bin/agent-busctl" status --help 2>&1) || fail "shim status --help: $help"
	case $help in *"agent-busctl status"*) ;; *) fail "unexpected status --help output: $help" ;; esac

	# marketplace.json: rewritten in the working tree only, archive source, pinned digest.
	[ "$(git -C "$ab" status --porcelain --untracked-files=all)" = " M .claude-plugin/marketplace.json" ] ||
		fail "release changed more than marketplace.json: $(git -C "$ab" status --porcelain --untracked-files=all)"
	python3 -I - "$ab/.claude-plugin/marketplace.json" "$url" "$hex" "$ver" <<'PY' || fail "marketplace.json content"
import json, sys
path, url, hex_, ver = sys.argv[1:5]
m = json.load(open(path))
assert m["name"] == "agent-bus", m["name"]
assert len(m["plugins"]) == 1, m["plugins"]
e = m["plugins"][0]
assert e["name"] == "agent-bus", e
assert e["source"] == {"source": "archive", "url": url, "sha256": hex_}, e["source"]
assert e.get("version") == ver, e.get("version")
PY
	# The committed form must pass the plugin contents allow-list test.
	(cd "$ab" && GOWORK=off go test -count=1 -v -run '^TestPluginSkillSafetyRules$/^plugin_contents_allow-list$' ./tests/plugin >"$work/gotest.log" 2>&1) ||
		{ cat "$work/gotest.log" >&2; fail "tests/plugin allow-list rejects the rewritten marketplace.json"; }
	grep -q -- '--- PASS: TestPluginSkillSafetyRules/plugin_contents_allow-list' "$work/gotest.log" ||
		{ cat "$work/gotest.log" >&2; fail "the allow-list subtest did not run"; }

	case $relout in *"gh release create $tag "*"--repo dodgymike/agent-bus"*) ;; *) fail "no gh release create step in output: $relout" ;; esac
	case $relout in *"BEFORE"*) ;; *) fail "output does not state the upload-before-push order" ;; esac

	# The same release again: the tree is dirty (marketplace.json), so it is refused.
	if o2=$(bash "$ab/scripts/release-plugin.sh" --out "$work/out2" 2>&1); then fail "release on a dirty tree succeeded"; fi
	case $o2 in *"dirty"*) ;; *) fail "release on a dirty tree not refused as dirty: $o2" ;; esac

	# Commit marketplace.json (the human step), then release again: new version, digest and URL.
	g -C "$ab" commit -q -m "check: point marketplace at release" -- .claude-plugin/marketplace.json
	bash "$ab/scripts/release-plugin.sh" --out "$work/out3" >/dev/null 2>&1 || fail "second release failed"
	ver2=$(relver HEAD)
	# The second release is of a descendant commit: its version is strictly greater as semver.
	python3 -I -c 'import sys; a, b = (tuple(map(int, v.split("."))) for v in sys.argv[1:3]); sys.exit(0 if b > a else 1)' "$ver" "$ver2" ||
		fail "version $ver2 of the descendant commit is not greater than $ver"
	pj2=$(unzip -p "$work/out3/agent-bus-plugin-$ver2.zip" .claude-plugin/plugin.json) || fail "second release zip"
	case $pj2 in *"\"version\": \"$ver2\""*) ;; *) fail "second release plugin.json version is not $ver2" ;; esac
	python3 -I - "$ab/.claude-plugin/marketplace.json" "$ver2" "$hex" <<'PY' || fail "second marketplace.json"
import json, sys
path, ver2, hex1 = sys.argv[1:4]
e = json.load(open(path))["plugins"][0]
assert e.get("version") == ver2, e.get("version")
assert e["source"]["sha256"] != hex1, "digest unchanged"
assert e["source"]["url"].endswith("/plugin-v" + ver2 + "/agent-bus-plugin-" + ver2 + ".zip"), e["source"]["url"]
PY

	# CI mode (PLUGIN-139) on the same commit, detached as actions/checkout leaves it, with the
	# rewritten marketplace.json written outside the tree: the zip is byte-identical to the one
	# built above (reproducible, so a workflow re-run can compare digests), the tree is not
	# touched, and $GITHUB_OUTPUT gets exactly the six values.
	g -C "$ab" checkout -q -- .claude-plugin/marketplace.json
	head2=$(git -C "$ab" rev-parse HEAD)
	# Tags in the tree, on HEAD and on its parent, must not reach the build (PLUGIN-139-FU-HARDENING):
	# the zip below must still be byte-identical to the one built before they existed.
	git -C "$ab" update-ref refs/tags/unrelated-v9.9.9 "$head2"
	git -C "$ab" update-ref refs/tags/plugin-v0-older "$head2~1"
	g -C "$ab" checkout -q --detach "$head2"
	ghout="$work/github_output"
	: >"$ghout"
	cimj="$work/ci-marketplace.json"
	GITHUB_ACTIONS=true GITHUB_REF=refs/heads/main GITHUB_SHA="$head2" GITHUB_OUTPUT="$ghout" \
		bash "$ab/scripts/release-plugin.sh" --ci --out "$work/out4" --marketplace-out "$cimj" >"$work/ci.log" 2>&1 ||
		fail "--ci release failed: $(cat "$work/ci.log")"
	asset2="agent-bus-plugin-$ver2.zip"
	cmp -s "$work/out3/$asset2" "$work/out4/$asset2" || fail "the zip is not reproducible: two builds of $head2 differ"
	[ -z "$(git -C "$ab" status --porcelain --untracked-files=all)" ] || fail "--ci changed the tree: $(git -C "$ab" status --porcelain)"
	hex2=$(sum "$work/out4/$asset2" | cut -d' ' -f1)
	tag2="plugin-v$ver2"
	url2="https://github.com/dodgymike/agent-bus/releases/download/$tag2/$asset2"
	wantout="tag=$tag2
asset=$asset2
sha256=$hex2
url=$url2
version=$ver2
commit=$head2"
	[ "$(cat "$ghout")" = "$wantout" ] || fail "GITHUB_OUTPUT is not the six expected lines:
$(cat "$ghout")"
	python3 -I - "$cimj" "$url2" "$hex2" "$ver2" <<'PY2' || fail "--marketplace-out content"
import json, sys
path, url, hex_, ver = sys.argv[1:5]
m = json.load(open(path))
assert m["name"] == "agent-bus", m["name"]
e = m["plugins"][0]
assert e["source"] == {"source": "archive", "url": url, "sha256": hex_}, e["source"]
assert e.get("version") == ver, e.get("version")
PY2
	# The tag, the zipped plugin.json and the marketplace entry carry the same version.
	case $(unzip -p "$work/out4/$asset2" .claude-plugin/plugin.json) in *"\"version\": \"$ver2\""*) ;; *) fail "--ci zip plugin.json version is not $ver2" ;; esac
	case $(cat "$work/ci.log") in *"gh release create"* | *"Next steps"*) fail "--ci printed the manual release steps" ;; esac

	echo "$me: CHECK OK ($ver, $ver2)"
	exit 0
fi

# ---------------------------------------------------------------------------------------------
# release
# ---------------------------------------------------------------------------------------------
command -v zip >/dev/null 2>&1 && command -v unzip >/dev/null 2>&1 || die "zip or unzip is not installed"
command -v python3 >/dev/null 2>&1 || die "python3 is not installed"

# OWNER/REPO in GitHub's character set, so the URL host stays github.com.
owner=${ghrepo%%/*}
name=${ghrepo#*/}
[[ $ghrepo =~ ^[A-Za-z0-9][A-Za-z0-9-]{0,38}/[A-Za-z0-9._-]{1,100}$ ]] ||
	die "--github-repo '$ghrepo' is not OWNER/REPO (letters, digits, '-'; repo also '.' and '_')"
case $name in . | ..) die "--github-repo '$ghrepo' has an invalid repository name" ;; esac

# --out: an existing directory, or a new one whose parent exists; resolved physically before
# anything is created, so a path inside this tree is refused without leaving a directory behind.
[ -n "$out" ] || die "--out needs a directory"
if [ -d "$out" ]; then
	out=$(cd -- "$out" && pwd -P)
else
	oparent=$(dirname -- "$out")
	obase=$(basename -- "$out")
	[ -d "$oparent" ] || die "--out parent $oparent does not exist"
	case $obase in . | .. | /) die "--out $out is not a usable directory name" ;; esac
	out="$(cd -- "$oparent" && pwd -P)/$obase"
	[ ! -e "$out" ] && [ ! -L "$out" ] || die "--out $out exists and is not a directory"
fi
case "$out/" in "$root/"*) die "--out $out is inside the agent-bus tree $root" ;; esac

# --marketplace-out: a new file outside this tree whose parent exists (resolved physically).
if [ -n "$mpout" ]; then
	mparent=$(dirname -- "$mpout")
	mbase=$(basename -- "$mpout")
	[ -d "$mparent" ] || die "--marketplace-out parent $mparent does not exist"
	case $mbase in . | .. | /) die "--marketplace-out $mpout is not a usable file name" ;; esac
	mpout="$(cd -- "$mparent" && pwd -P)/$mbase"
	[ ! -e "$mpout" ] && [ ! -L "$mpout" ] || die "--marketplace-out $mpout already exists"
	case "$mpout" in "$root/"*) die "--marketplace-out $mpout is inside the agent-bus tree $root" ;; esac
fi

# --ci: only inside GitHub Actions, for a push to (or a dispatch on) main, at the commit the
# workflow was started for.
if [ -n "$ci" ]; then
	[ "${GITHUB_ACTIONS:-}" = true ] || die "--ci outside GitHub Actions (GITHUB_ACTIONS is not true)"
	[ "${GITHUB_REF:-}" = refs/heads/main ] || die "--ci needs GITHUB_REF=refs/heads/main (got '${GITHUB_REF:-}')"
	[[ ${GITHUB_SHA:-} =~ ^[0-9a-f]{40}$ ]] || die "--ci needs GITHUB_SHA as 40 lowercase hex (got '${GITHUB_SHA:-}')"
	[ -n "$mpout" ] || die "--ci needs --marketplace-out; CI never rewrites the tree's marketplace.json"
	# The outputs are the only way the release step learns the tag; without them it would run
	# with an empty tag. GitHub Actions creates this file before the step starts.
	[ -n "${GITHUB_OUTPUT:-}" ] || die "--ci needs GITHUB_OUTPUT (unset or empty)"
	[ -f "$GITHUB_OUTPUT" ] && [ ! -L "$GITHUB_OUTPUT" ] ||
		die "--ci: GITHUB_OUTPUT '$GITHUB_OUTPUT' is not an existing regular file"
fi

# This tree: clean (untracked files count; ignored ones do not) and on main.
st=$(git -C "$root" --no-optional-locks status --porcelain --untracked-files=all) ||
	die "git status failed in $root"
[ -z "$st" ] || die "the agent-bus tree is dirty; commit or remove the changes first"
if [ -n "$ci" ]; then
	head=$(git -C "$root" rev-parse HEAD) || die "git rev-parse HEAD failed in $root"
	[ "$head" = "$GITHUB_SHA" ] || die "--ci: HEAD $head is not GITHUB_SHA $GITHUB_SHA"
else
	branch=$(git -C "$root" symbolic-ref -q --short HEAD || true)
	[ "$branch" = main ] || die "the agent-bus tree is not on main (HEAD: ${branch:-detached})"
fi

mj="$root/.claude-plugin/marketplace.json"
[ ! -L "$root/.claude-plugin" ] && [ ! -L "$mj" ] || die "marketplace.json or its directory is a symlink"
[ -f "$mj" ] || die "$mj is missing"
python3 -I - "$mj" <<'PY' || die "marketplace.json must be named agent-bus and list exactly one plugin named agent-bus"
import json, sys
m = json.load(open(sys.argv[1]))
ps = m.get("plugins")
sys.exit(0 if m.get("name") == "agent-bus" and isinstance(ps, list) and len(ps) == 1
         and isinstance(ps[0], dict) and ps[0].get("name") == "agent-bus" else 1)
PY

commit=$(git -C "$root" rev-parse HEAD)
ctime=$(git -C "$root" show -s --format=%ct "$commit")
[[ $ctime =~ ^[0-9]+$ ]] || die "cannot read the commit time of $commit"
sha12=$(git -C "$root" rev-parse --short=12 "$commit")
src_json="plugins/agent-bus/.claude-plugin/plugin.json"
base=$(git -C "$root" show "$commit:$src_json" | sed -n 's/^[[:space:]]*"version":[[:space:]]*"\([^"]*\)".*/\1/p')
[[ $base =~ ^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$ ]] ||
	die "cannot read a plain version X.Y.Z from $src_json (got '$base')"
# X.Y.(Z + commits reachable from $commit). A shallow repository would give a short count.
[ "$(git -C "$root" rev-parse --is-shallow-repository)" = false ] ||
	die "the repository is shallow; the version needs the full history (CI: actions/checkout fetch-depth: 0)"
count=$(git -C "$root" rev-list --count "$commit") || die "git rev-list --count failed in $root"
[[ $count =~ ^[1-9][0-9]{0,8}$ ]] || die "unexpected commit count '$count'"
version="${base%.*}.$((${base##*.} + count))"
tag="plugin-v$version"
asset="agent-bus-plugin-$version.zip"
url="https://github.com/$owner/$name/releases/download/$tag/$asset"
git check-ref-format "refs/tags/$tag" || die "invalid tag name $tag"
[ ! -e "$out/$asset" ] && [ ! -e "$out/$asset.sha256" ] && [ ! -L "$out/$asset" ] && [ ! -L "$out/$asset.sha256" ] ||
	die "$out/$asset or its .sha256 already exists"

mkdir -p -- "$out" || die "cannot create --out $out"
work=$(mktemp -d "${TMPDIR:-/tmp}/abrel.XXXXXX")
tmpmj=
trap 'rm -rf "$work"; [ -z "$tmpmj" ] || rm -f -- "$tmpmj"' EXIT

# Build from a clean checkout of $commit (a --shared clone reads this repository's objects and
# writes nothing to it), using that commit's build script.
src="$work/src"
git -c core.hooksPath=/dev/null clone -q --shared --no-tags --no-checkout -- "$root" "$src"
git -C "$src" config core.abbrev 12
[ -z "$(git -C "$src" for-each-ref --format="%(refname)" refs/tags)" ] || die "the build clone has tags; the stamped version would not be the commit's"
git -C "$src" -c core.hooksPath=/dev/null -c advice.detachedHead=false checkout -q --detach "$commit"
[ "$(git -C "$src" rev-parse HEAD)" = "$commit" ] || die "clone is not at $commit"
# Every committed plugin path must be a regular file (mode 100644 or 100755). The build stages
# with `cp`, which follows symlinks, so a committed symlink (120000) would ship the content of
# whatever it points at on the releasing machine; a gitlink (160000) is not plugin content.
badmode=$(git -C "$src" ls-files -s -- plugins/agent-bus | awk '$1 != "100644" && $1 != "100755"') ||
	die "git ls-files failed in the clone"
[ -z "$badmode" ] || die "plugins/agent-bus has a committed path that is not a regular file:
$badmode"
GOWORK=off GOFLAGS=-mod=readonly bash "$src/scripts/build-plugin-release.sh" --out "$work/out"
archives=("$work"/out/agent-bus-plugin-*.tar.gz)
[ "${#archives[@]}" = 1 ] && [ -f "${archives[0]}" ] || die "expected exactly one archive in $work/out"
(cd "$work/out" && sum -c "$(basename "${archives[0]}").sha256" >/dev/null) || die "build archive sha256 mismatch"
mkdir -p "$work/unp"
tar -C "$work/unp" -xzf "${archives[0]}"
pdir="$work/unp/agent-bus"

# Exactly the tracked plugin files plus the four binaries, nothing that is not a regular file or
# directory (no symlink, device or fifo), and the exec bits the shim and hooks need.
[ -z "$(cd "$work/unp" && find . ! -type f ! -type d)" ] || die "archive holds a non-regular file"
want=$(
	cd "$src" && {
		git ls-files -- plugins/agent-bus | sed 's#^plugins/agent-bus/##'
		for t in $targets; do echo "libexec/agent-busctl-${t%/*}-${t#*/}"; done
	} | LC_ALL=C sort
)
got=$(cd "$pdir" && find . -type f | sed 's#^\./##' | LC_ALL=C sort)
[ "$(cd "$work/unp" && find . -mindepth 1 -maxdepth 1)" = ./agent-bus ] || die "build archive has more than agent-bus/ at its top"
[ "$got" = "$want" ] || die "archive file list differs from tracked plugin files plus binaries:
--- want
$want
--- got
$got"
[ -x "$pdir/bin/agent-busctl" ] || die "bin/agent-busctl is not executable"
for t in $targets; do
	[ -x "$pdir/libexec/agent-busctl-${t%/*}-${t#*/}" ] || die "libexec binary for $t is not executable"
done

# Stamp the zipped plugin.json only.
grep -q '^[[:space:]]*"version":' "$pdir/.claude-plugin/plugin.json" || die "no version line in plugin.json"
sed "s/^\([[:space:]]*\"version\":[[:space:]]*\"\)[^\"]*\"/\1$version\"/" \
	"$pdir/.claude-plugin/plugin.json" >"$work/plugin.json"
grep -q "\"version\": \"$version\"" "$work/plugin.json" || die "version stamp failed"
cat "$work/plugin.json" >"$pdir/.claude-plugin/plugin.json"

# Fixed modes, whatever the builder's umask: 0755 for the shim and binaries, 0644 otherwise.
(cd "$pdir" && printf '%s\n' "$want" | while IFS= read -r f; do chmod 644 -- "$f"; done)
chmod 755 -- "$pdir/bin/agent-busctl" "$pdir"/libexec/agent-busctl-*

# Fixed mtimes (the commit time), so the same commit zips to the same bytes.
(cd "$pdir" && printf '%s\n' "$want" | python3 -I -c '
import os, sys
t = int(sys.argv[1])
for line in sys.stdin:
    os.utime(line.rstrip("\n"), (t, t))
' "$ctime") || die "setting file times failed"

# Zip with the plugin root at the top. -X drops uid/gid and extended-time extra fields; the unix
# mode bits stay in the central directory's external attributes. -D: no directory entries. TZ=UTC
# fixes the DOS timestamp. Files are added from the verified list, so nothing else can enter the
# zip.
(cd "$pdir" && printf '%s\n' "$want" | TZ=UTC zip -q -X -D "$work/$asset" -@) || die "zip failed"
zlist=$(unzip -Z1 "$work/$asset" | LC_ALL=C sort)
[ "$zlist" = "$want" ] || die "zip entry list differs from the verified file list"
hex=$(sum "$work/$asset" | cut -d' ' -f1)
[[ $hex =~ ^[0-9a-f]{64}$ ]] || die "unexpected sha256 output '$hex'"

# Write the zip and digest to --out, then marketplace.json (temp file + mv in the same directory:
# mv replaces the entry and does not write through a symlink).
cp -- "$work/$asset" "$out/$asset"
printf '%s  %s\n' "$hex" "$asset" >"$out/$asset.sha256"
(cd "$out" && sum -c "$asset.sha256" >/dev/null) || die "sha256 of the written zip does not verify"

if [ -n "$mpout" ]; then
	mjdst=$mpout
	tmpmj=$(mktemp "$(dirname -- "$mpout")/.marketplace.json.XXXXXX")
else
	mjdst=$mj
	tmpmj=$(mktemp "$root/.claude-plugin/.marketplace.json.XXXXXX")
fi
python3 -I - "$mj" "$tmpmj" "$url" "$hex" "$version" <<'PY' || { rm -f -- "$tmpmj"; die "marketplace.json rewrite failed"; }
import json, sys
src, dst, url, hex_, ver = sys.argv[1:6]
m = json.load(open(src))
e = m["plugins"][0]
e["source"] = {"source": "archive", "url": url, "sha256": hex_}
e["version"] = ver
with open(dst, "w") as f:
    json.dump(m, f, indent=2, ensure_ascii=False)
    f.write("\n")
PY
chmod 644 -- "$tmpmj"
if [ -n "$mpout" ]; then
	# Refuse to replace anything that appeared since the check above.
	[ ! -e "$mpout" ] && [ ! -L "$mpout" ] || die "--marketplace-out $mpout appeared during the build"
fi
mv -f -- "$tmpmj" "$mjdst"
tmpmj=

notes="agent-bus Claude Code plugin $version, built from agent-bus commit $commit. sha256 $hex."
title="agent-bus plugin $version ($sha12)"
echo "$me: wrote $out/$asset"
echo "$me: wrote $out/$asset.sha256 ($hex)"
if [ -n "$mpout" ]; then
	echo "$me: wrote the rewritten marketplace.json to $mpout: url $url (version $version in the entry and the zipped plugin.json); this tree's copy is unchanged"
else
	echo "$me: rewrote .claude-plugin/marketplace.json: url $url (version $version in the entry and the zipped plugin.json)"
fi
echo "$me: nothing was committed, tagged, pushed or uploaded."
if [ -n "$ci" ]; then
	# Every value is from a fixed character set ([0-9A-Za-z./:_-]), so no line can be injected.
	# GITHUB_OUTPUT was checked before the build.
	printf '%s\n' "tag=$tag" "asset=$asset" "sha256=$hex" "url=$url" "version=$version" "commit=$commit" >>"$GITHUB_OUTPUT" ||
		die "writing the outputs to GITHUB_OUTPUT failed"
	exit 0
fi
echo
echo "Next steps, in this order. Upload the asset BEFORE pushing marketplace.json: until the asset"
echo "exists, installs and updates from the marketplace fail."
echo "  1. Publish the release (commit $commit must already be on GitHub):"
printf '     gh release create %q %q --repo %q --target %q --title %q --notes %q\n' \
	"$tag" "$out/$asset" "$owner/$name" "$commit" "$title" "$notes"
echo "     or in the web UI: https://github.com/$owner/$name/releases/new, tag $tag on $commit, attach $asset."
echo "  2. Check the uploaded asset: download $url and confirm its sha256 is $hex."
echo "  3. Commit and push marketplace.json on main:"
printf '     git -C %q commit -m %q -- .claude-plugin/marketplace.json && git -C %q push origin main\n' \
	"$root" "plugin: marketplace points at release $tag" "$root"
