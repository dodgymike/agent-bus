#!/bin/sh
# agent-bus SessionStart hook: export this project's agent-bus identity to the
# session's Bash commands (PLUGIN-15).
#
# Usage (from hooks.json): /bin/sh <plugin>/hooks/env.sh <project dir>
#
# When the project's credential store has an enrolled identity, this appends
#   export AGENT_BUS_IDENTITY='<store dir>'
#   export AGENT_BUS_PERSIST_SESSION=1
# to "$CLAUDE_ENV_FILE", which Claude Code sources before each Bash command.
# Bash-run agent-busctl then uses the same store as the hooks, which select it
# with --project-scope. CLAUDE_PROJECT_DIR is not set in the Bash tool, so
# --project-scope cannot be used there.
#
# Claude Code passes the PATH of the env file and does NOT create it first: the
# hook is expected to create it. So a missing file is created (mode 0600,
# never through a symlink, never over a file that appeared meanwhile) once an
# identity is confirmed. Whether the file exists or not, its parent must be a
# directory (not a symlink) owned by this user that others cannot write and
# that group cannot write unless the group is this user's private group, so no
# other user can swap the file between the checks and the write (PLUGIN-92).
# It writes nothing when CLAUDE_ENV_FILE is unset, is a symlink or exists but
# is not a regular file, when its parent fails that check, when no project dir
# is given, when no identity is enrolled, or when the store directory cannot
# be confirmed. It always exits 0, never writes to stdout (SessionStart stdout
# becomes model context) and never reads stdin.
set -u
exec </dev/null >/dev/null 2>&1

envfile=${CLAUDE_ENV_FILE-}
proj=${1-}
[ -n "$envfile" ] || exit 0
[ -n "$proj" ] || exit 0
[ ! -L "$envfile" ] || exit 0
[ ! -e "$envfile" ] || [ -f "$envfile" ] || exit 0
parent=$(dirname -- "$envfile")
case $parent in
-*) parent=./$parent ;;
esac

# parent_ok: the parent is a directory, not a symlink, owned by this user, and
# others cannot write it. Group write is accepted only when the parent's group
# is this user's private group (primary group, named like the user): with
# umask 002 Claude Code creates its session-env directories 0775. find prints
# the parent only when the condition holds, so a find or id error refuses.
parent_ok() {
	[ -d "$parent" ] && [ ! -L "$parent" ] && [ -O "$parent" ] || return 1
	[ -z "$(find "$parent" -prune ! -perm -020 ! -perm -002 -print)" ] || return 0
	pu=$(id -un) && pg=$(id -gn) && gid=$(id -g) || return 1
	[ -n "$pu" ] && [ "$pu" = "$pg" ] || return 1
	[ -n "$(find "$parent" -prune ! -perm -002 -group "$gid" -print)" ]
}
parent_ok || exit 0

case $0 in
*/*) self=$0 ;;
*) exit 0 ;;
esac
dir=$(CDPATH= cd -P -- "$(dirname -- "$self")" && pwd -P) || exit 0
ctl=$dir/../bin/agent-busctl
[ -f "$ctl" ] || exit 0

# whoami exits 0 only when an identity is enrolled in the selected store. Its
# human output has one "  store    <dir>" line.
out=$("$ctl" whoami --project-scope "$proj") || exit 0
store=$(printf '%s\n' "$out" | sed -n 's/^  store    //p')
case $store in
/*) ;;
*) exit 0 ;;
esac
case $store in
*"
"*) exit 0 ;;
esac
[ -d "$store" ] || exit 0

# Confirm the parsed path is the same store: --project-scope refuses an
# AGENT_BUS_IDENTITY that names a different directory (exit 2).
AGENT_BUS_IDENTITY=$store "$ctl" whoami --project-scope "$proj" || exit 0

# Single-quote the value for sh: each ' becomes '\''.
q=$(printf '%s' "$store" | sed "s/'/'\\\\''/g")
line1="export AGENT_BUS_IDENTITY='$q'"
line2="export AGENT_BUS_PERSIST_SESSION=1"

# Create the env file if Claude Code has not (it normally does not). The
# parent is checked again right before the create. noclobber makes the create
# fail rather than follow or truncate anything that appeared since the check
# above; a file that appeared is then judged by the check below like any other.
parent_ok || exit 0
if [ ! -e "$envfile" ]; then
	(umask 077 && set -C && : >"$envfile") || :
fi
[ -f "$envfile" ] && [ ! -L "$envfile" ] || exit 0

# SessionStart fires again on resume, clear and compact: do not repeat lines.
if grep -qxF -- "$line1" "$envfile" && grep -qxF -- "$line2" "$envfile"; then
	exit 0
fi

# Start on a new line if the file does not end with one.
sep=
if [ -s "$envfile" ] && [ -n "$(tail -c 1 -- "$envfile")" ]; then
	sep='
'
fi
printf '%s%s\n%s\n' "$sep" "$line1" "$line2" >>"$envfile"
exit 0
