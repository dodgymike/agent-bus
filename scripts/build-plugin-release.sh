#!/usr/bin/env bash
# scripts/build-plugin-release.sh — build the agent-bus Claude Code plugin release archive.
#
#   build-plugin-release.sh [--out DIR]   build, stage, archive (default DIR: dist/)
#   build-plugin-release.sh --check       do the same in a temp dir, then unpack the
#                                         archive and run `status --help` through the shim
#
# Builds agent-busctl for linux/amd64, linux/arm64, darwin/arm64, darwin/amd64 with
# CGO_ENABLED=0 and -trimpath, stamps main.version, stages the tracked plugin files plus the
# binaries (as libexec/ in the archive layout) in a temp dir, so nothing built is written into
# the tree or tracked, and writes agent-bus-plugin-<version>.tar.gz plus a .sha256 file. Nothing is uploaded and no
# archive source is added to marketplace.json (hosting decision D6 is open).
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
targets="linux/amd64 linux/arm64 darwin/arm64 darwin/amd64"
mode=build
out="$root/dist"

while [ $# -gt 0 ]; do
	case $1 in
	--check) mode=check ;;
	--out)
		[ $# -ge 2 ] || { echo "build-plugin-release: --out needs a directory" >&2; exit 2; }
		out=$2
		shift
		;;
	*) echo "usage: $0 [--check] [--out DIR]" >&2; exit 2 ;;
	esac
	shift
done

version=$(cd "$root" && { git describe --tags --always --dirty 2>/dev/null || git rev-parse --short HEAD 2>/dev/null || echo unversioned; })

# Always stage in a temp copy made from TRACKED files only: the working tree is never
# touched (tests/plugin allow-lists the plugin dir, so a libexec/ in-tree would fail it)
# and untracked files in plugins/agent-bus cannot ship in the archive.
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
stage_parent="$work/src"
mkdir -p "$stage_parent"
(cd "$root" && git ls-files -z -- plugins/agent-bus | while IFS= read -r -d '' f; do
	mkdir -p "$stage_parent/$(dirname -- "${f#plugins/}")"
	cp -p -- "$f" "$stage_parent/${f#plugins/}"
done)
if [ "$mode" = check ]; then
	out="$work/out"
fi
stage="$stage_parent/agent-bus"
mkdir -p "$out" "$stage/libexec"
rm -f "$stage"/libexec/agent-busctl-*

for t in $targets; do
	goos=${t%/*}
	goarch=${t#*/}
	echo "build-plugin-release: building $goos/$goarch ($version)"
	(cd "$root" && CGO_ENABLED=0 GOOS=$goos GOARCH=$goarch go build -trimpath \
		-ldflags "-X main.version=$version" \
		-o "$stage/libexec/agent-busctl-$goos-$goarch" ./cmd/agent-busctl)
done

archive="$out/agent-bus-plugin-$version.tar.gz"
tarflags=
if tar --version 2>/dev/null | grep -q 'GNU tar'; then tarflags="--owner=0 --group=0 --numeric-owner"; fi
# shellcheck disable=SC2086
tar $tarflags -C "$stage_parent" -czf "$archive" agent-bus
sum() {
	if command -v sha256sum >/dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}
(cd "$out" && sum "$(basename "$archive")" >"$(basename "$archive").sha256")
echo "build-plugin-release: wrote $archive"
echo "build-plugin-release: wrote $archive.sha256"

[ "$mode" = check ] || exit 0

# --check: verify the digest, unpack elsewhere, and run the shim.
(cd "$out" && sum -c "$(basename "$archive").sha256" >/dev/null) ||
	{ echo "build-plugin-release: CHECK FAILED: sha256 mismatch" >&2; exit 1; }

unp="$work/unpacked"
mkdir -p "$unp"
tar -C "$unp" -xzf "$archive"
shim="$unp/agent-bus/bin/agent-busctl"
[ -x "$shim" ] || { echo "build-plugin-release: CHECK FAILED: shim missing or not executable" >&2; exit 1; }
for t in $targets; do
	f="$unp/agent-bus/libexec/agent-busctl-${t%/*}-${t#*/}"
	[ -x "$f" ] || { echo "build-plugin-release: CHECK FAILED: missing $f" >&2; exit 1; }
done

help=$("$shim" status --help 2>&1) || {
	echo "build-plugin-release: CHECK FAILED: shim 'status --help' exited non-zero" >&2
	echo "$help" >&2
	exit 1
}
case $help in
*"agent-busctl status"*) ;;
*) echo "build-plugin-release: CHECK FAILED: unexpected 'status --help' output" >&2; echo "$help" >&2; exit 1 ;;
esac

# Unsupported platform: a stub uname must make the shim exit non-zero with a message.
mkdir -p "$work/fakebin"
printf '#!/bin/sh\necho Plan9\n' >"$work/fakebin/uname"
chmod 755 "$work/fakebin/uname"
if msg=$(PATH="$work/fakebin:$PATH" "$shim" status --help 2>&1); then
	echo "build-plugin-release: CHECK FAILED: shim succeeded on an unsupported platform" >&2
	exit 1
fi
case $msg in
*"unsupported platform"*) ;;
*) echo "build-plugin-release: CHECK FAILED: no clear unsupported-platform message: $msg" >&2; exit 1 ;;
esac

echo "build-plugin-release: CHECK OK ($version)"
