#!/bin/sh
# agent-bus PreSkillShellCommand hook (PLUGIN-140): decide whether a skill's
# injected shell command may run.
#
# Usage (from hooks.json):
#   /bin/sh <plugin>/hooks/skill-guard.sh <plugin-root> <project-dir>
# Claude Code substitutes ${CLAUDE_PLUGIN_ROOT} and ${CLAUDE_PROJECT_DIR} in
# the args. stdin: the PreSkillShellCommand hook input JSON.
#
# The plugin's user-only skills /agent-bus:pin, /agent-bus:pin-key,
# /agent-bus:wake-allow and /agent-bus:adopt each inject ONE agent-busctl
# command built from the user's typed arguments. Claude Code substitutes
# those arguments into the command as typed, without shell escaping (seen on
# Claude Code 2.1.346; DECISIONS.md, PLUGIN-140). This hook is the check that
# an argument cannot turn that command into another one.
#
# Decision:
#   - command_name is one of the four skills above and command_source is
#     "plugin": ALLOW only when invoked_by is "user", tool_name is "Bash", and
#     tool_input.command is EXACTLY
#       "<root>/bin/agent-busctl" --json --project-scope "<project>" <tail> || true
#     where <root> and <project> are this hook's two arguments and <tail> is
#       agent-bus:pin         trust add '<id>' --fingerprint '<fp>'
#       agent-bus:pin-key     trust add '<id>' --fingerprint '<fp>' --public-key '<key>'
#       agent-bus:wake-allow  wake-senders add '<id>'
#       agent-bus:adopt       adopt --from '<dir>'
#     <id>  [a-z0-9][a-z0-9._-]*, at most 255 bytes, with a dot that is not
#           the last character (<bus-id>.<agent-id>)
#     <fp>  exactly 64 characters 0-9 a-f
#     <key> exactly 43 characters A-Z a-z 0-9 + / and then one =
#     <dir> starts with /, at most 4096 bytes, only A-Z a-z 0-9 space . _ / @ + , : ~ -
#     Everything else from these skills is DENIED.
#   - any other skill: DENY when the command names agent-busctl (any case),
#     so another skill cannot pin, unpin, add a wake sender or adopt through
#     an injected command; ALLOW otherwise.
#   - FAIL CLOSED: input that cannot be parsed, a missing field, a missing or
#     unsafe <root> or <project>, or any awk failure is a DENY, except that
#     input which names neither agent-busctl nor an agent-bus: skill and has
#     no \u escape (which could spell either) is allowed before parsing. hooks.json also sets
#     onFailure "block", so a crash or a timeout blocks the command.
#
# A deny is exit 2 with the reason on stderr: Claude Code does not run the
# command, and the skill loads with "[not run: blocked by hook: <reason>]" in
# its place. An allow is exit 0 with no output.
#
# This hook sees only injected commands. The model's own Bash calls go to
# store-guard.sh on PreToolUse, which denies trust add, wake-senders add and
# adopt --from whatever skill is active.
set -u

deny() {
	printf 'agent-bus: %s (skill-guard.sh, PLUGIN-140)\n' "$1" >&2
	exit 2
}

root=${1-}
proj=${2-}
input=$(cat) || deny "could not read the hook input"

# Fast path for other plugins' and the user's own skills: if the input names
# neither agent-busctl nor an agent-bus skill, and has no \u escape that could
# spell one, it is not this hook's business.
lc=$(printf '%s' "$input" | LC_ALL=C tr 'A-Z' 'a-z') || deny "could not read the hook input"
case $lc in
*agent-busctl* | *'"agent-bus:'* | *'\u'*) ;;
*) exit 0 ;;
esac

verdict=$(printf '%s' "$input" | SG_ROOT=$root SG_PROJ=$proj LC_ALL=C awk '
BEGIN { RS = "\001"; bad = 0; root = ENVIRON["SG_ROOT"]; proj = ENVIRON["SG_PROJ"] }
{ s = s $0 }
END {
	n = length(s)
	# A raw SOH split the input into records; JSON never holds one.
	if (NR > 1) { print "deny\tthe hook input is not valid JSON"; exit }
	if (n == 0 || n > 262144) { print "deny\tthe hook input is empty or too large"; exit }
	pos = 1
	skipws()
	parse_object(1, "")
	skipws()
	if (bad || pos <= n) { print "deny\tthe hook input is not valid JSON"; exit }
	print decide()
}
function skipws() { while (pos <= n && substr(s, pos, 1) ~ /[ \t\r\n]/) pos++ }
# pstring reads a JSON string at pos and decodes it. \uXXXX below 0x80
# decodes to that character, so an escaped quote or letter is checked as
# what the shell will see; 0000 and anything from 0x80 up decode to SOH,
# which none of the allow-shapes accept. \b and \f also decode to SOH.
function pstring(   out, rest, i, c) {
	if (substr(s, pos, 1) != "\"") { bad = 1; return "" }
	pos++
	out = ""
	while (pos <= n) {
		rest = substr(s, pos)
		i = match(rest, /["\\]/)
		if (i == 0) { bad = 1; return "" }
		out = out substr(rest, 1, i - 1)
		pos += i - 1
		c = substr(s, pos, 1)
		if (c == "\"") { pos++; return out }
		c = substr(s, pos + 1, 1)
		if (c == "\"") out = out "\""
		else if (c == "/") out = out "/"
		else if (c == "\\") out = out "\\"
		else if (c == "n") out = out "\n"
		else if (c == "t") out = out "\t"
		else if (c == "r") out = out "\r"
		else if (c == "b" || c == "f") out = out "\001"
		else if (c == "u") {
			if (substr(s, pos + 2, 4) !~ /^[0-9A-Fa-f][0-9A-Fa-f][0-9A-Fa-f][0-9A-Fa-f]$/) { bad = 1; return "" }
			out = out uchar(substr(s, pos + 2, 4))
			pos += 4
		} else { bad = 1; return "" }
		pos += 2
	}
	bad = 1
	return ""
}
# parse_value reads any JSON value. path names the object it is in: "" for
# the top level, "tool_input" for that object. Strings at those two levels
# are recorded in val[]; a key seen twice makes the input bad.
function parse_value(depth, path, key,   c, v) {
	if (depth > 64) { bad = 1; return }
	skipws()
	c = substr(s, pos, 1)
	if (c == "\"") {
		v = pstring()
		if (bad) return
		if (path == "" || path == "tool_input") {
			if ((path SUBSEP key) in val) { bad = 1; return }
			val[path SUBSEP key] = v
		}
		return
	}
	if (c == "{") { parse_object(depth + 1, (path == "" && key == "tool_input") ? "tool_input" : "-"); return }
	if (c == "[") { parse_array(depth + 1); return }
	if (substr(s, pos) ~ /^(true|false|null)/) { pos += (substr(s, pos, 1) == "f") ? 5 : 4; return }
	if (match(substr(s, pos), /^-?[0-9]+(\.[0-9]+)?([eE][-+]?[0-9]+)?/)) { pos += RLENGTH; return }
	bad = 1
}
function parse_object(depth, path,   k, c) {
	if (substr(s, pos, 1) != "{") { bad = 1; return }
	pos++
	skipws()
	if (substr(s, pos, 1) == "}") { pos++; return }
	while (!bad) {
		skipws()
		k = pstring()
		if (bad) return
		skipws()
		if (substr(s, pos, 1) != ":") { bad = 1; return }
		pos++
		parse_value(depth, path, k)
		if (bad) return
		skipws()
		c = substr(s, pos, 1)
		pos++
		if (c == "}") return
		if (c != ",") { bad = 1; return }
	}
}
function parse_array(depth,   c) {
	pos++
	skipws()
	if (substr(s, pos, 1) == "]") { pos++; return }
	while (!bad) {
		parse_value(depth, "-", "")
		if (bad) return
		skipws()
		c = substr(s, pos, 1)
		pos++
		if (c == "]") return
		if (c != ",") { bad = 1; return }
	}
}
function uchar(h,   i, v) {
	h = tolower(h)
	v = 0
	for (i = 1; i <= 4; i++) v = v * 16 + index("0123456789abcdef", substr(h, i, 1)) - 1
	if (v < 1 || v > 127) return "\001"
	return sprintf("%c", v)
}
function get(path, key) { return ((path SUBSEP key) in val) ? val[path SUBSEP key] : "\001missing" }

# safe_dir: an absolute path that can sit inside double quotes in the
# command: no quote, $, backtick, backslash or control character.
function safe_dir(d) {
	if (d == "" || substr(d, 1, 1) != "/") return 0
	if (length(d) > 4096) return 0
	if (d ~ /["$`\\\047]/) return 0
	if (d ~ /[\001-\037\177]/) return 0
	return 1
}
function is_id(v) {
	if (length(v) == 0 || length(v) > 255) return 0
	if (v !~ /^[a-z0-9][a-z0-9._-]*$/) return 0
	if (index(v, ".") == 0 || substr(v, length(v), 1) == ".") return 0
	return 1
}
function is_fp(v) { return length(v) == 64 && v ~ /^[0-9a-f]+$/ }
function is_key(v) { return length(v) == 44 && v ~ /^[A-Za-z0-9+\/]+=$/ && substr(v, 1, 43) ~ /^[A-Za-z0-9+\/]+$/ }
function is_dir(v) {
	if (length(v) == 0 || length(v) > 4096 || substr(v, 1, 1) != "/") return 0
	return v ~ /^[A-Za-z0-9 ._\/@+,:~-]+$/
}
# take consumes the literal lit from the front of rest, or fails.
function take(lit) {
	if (substr(rest, 1, length(lit)) != lit) { fail = 1; return }
	rest = substr(rest, length(lit) + 1)
}
# quoted consumes a single-quoted value from the front of rest.
function quoted(   i, v) {
	if (fail || substr(rest, 1, 1) != "\047") { fail = 1; return "" }
	rest = substr(rest, 2)
	i = index(rest, "\047")
	if (i == 0) { fail = 1; return "" }
	v = substr(rest, 1, i - 1)
	rest = substr(rest, i + 1)
	return v
}
function decide(   name, src, by, tool, cmd, pfx, sfx, id, fp, key, dir) {
	name = get("", "command_name")
	src = get("", "command_source")
	cmd = get("tool_input", "command")
	if (get("", "hook_event_name") != "PreSkillShellCommand") return "deny\tnot a PreSkillShellCommand input"
	if (cmd == "\001missing") return "deny\tthe hook input has no tool_input.command"
	ours = (name == "agent-bus:pin" || name == "agent-bus:pin-key" || name == "agent-bus:wake-allow" || name == "agent-bus:adopt")
	if (!ours || src != "plugin") {
		if (tolower(cmd) ~ /agent-busctl/) return "deny\tonly the agent-bus plugin skills /agent-bus:pin, /agent-bus:pin-key, /agent-bus:wake-allow and /agent-bus:adopt may run agent-busctl from an injected command"
		return "allow"
	}
	by = get("", "invoked_by")
	tool = get("", "tool_name")
	if (by != "user") return "deny\t/" name " runs only when the user types it (invoked_by is not user)"
	if (tool != "Bash") return "deny\t/" name " runs only through Bash"
	if (!safe_dir(root) || !safe_dir(proj)) return "deny\tthe plugin directory or the project directory is not an absolute path usable inside double quotes"
	pfx = "\"" root "/bin/agent-busctl\" --json --project-scope \"" proj "\" "
	sfx = " || true"
	if (substr(cmd, 1, length(pfx)) != pfx) return "deny\tthe command does not start with this plugin'"'"'s agent-busctl and this project'"'"'s scope"
	if (length(cmd) < length(pfx) + length(sfx) || substr(cmd, length(cmd) - length(sfx) + 1) != sfx) return "deny\tthe command does not have the expected shape"
	rest = substr(cmd, length(pfx) + 1, length(cmd) - length(pfx) - length(sfx))
	fail = 0
	if (name == "agent-bus:pin" || name == "agent-bus:pin-key") {
		take("trust add ")
		id = quoted()
		take(" --fingerprint ")
		fp = quoted()
		if (name == "agent-bus:pin-key") { take(" --public-key "); key = quoted() }
		if (fail || rest != "") return "deny\tthe arguments are not in the expected form: /" name " takes the arguments shown in its hint, with no quotes, spaces or other characters"
		if (!is_id(id)) return "deny\tthe agent id must be <bus-id>.<agent-id>: lowercase letters, digits, . _ and -, starting with a letter or digit"
		if (!is_fp(fp)) return "deny\tthe fingerprint must be exactly 64 lowercase hex characters"
		if (name == "agent-bus:pin-key" && !is_key(key)) return "deny\tthe public key must be exactly 43 base64 characters and one ="
		return "allow"
	}
	if (name == "agent-bus:wake-allow") {
		take("wake-senders add ")
		id = quoted()
		if (fail || rest != "") return "deny\tthe arguments are not in the expected form: /agent-bus:wake-allow takes one agent id"
		if (!is_id(id)) return "deny\tthe agent id must be <bus-id>.<agent-id>: lowercase letters, digits, . _ and -, starting with a letter or digit"
		return "allow"
	}
	take("adopt --from ")
	dir = quoted()
	if (fail || rest != "") return "deny\tthe arguments are not in the expected form: /agent-bus:adopt takes one store directory"
	if (!is_dir(dir)) return "deny\tthe store directory must be an absolute path of letters, digits, spaces and . _ / @ + , : ~ -"
	return "allow"
}
') || deny "the hook could not check the command"

case $verdict in
allow) exit 0 ;;
deny"	"*) deny "${verdict#deny	}" ;;
*) deny "the hook could not check the command" ;;
esac
