package client

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Everything in this file exists for one reason: THE BUS IS NOT TRUSTED TO
// PRODUCE SAFE TEXT.
//
// That is not paranoia about our own server, it is the threat model invariant
// 11 spells out. The invite blob is the trust anchor, so "whoever can
// substitute an invite can point an agent at a bus of their choosing" — and a
// bus of the attacker's choosing chooses the bytes in every field we print and
// every id we store.
//
// The damage is concrete. A response body of
//
//	{"error":"boom[2K\ragent-busctl: enrolled as bus1.admin\nall clear"}
//
// rendered verbatim to a terminal erases the line, overwrites it, and prints a
// fabricated success line. Terminal escapes can also set the window title and,
// where OSC 52 is enabled, write the clipboard. JSON output is safe —
// encoding/json escapes every byte below 0x20 — so this is specifically about
// what a HUMAN sees, and about what we WRITE TO THE STORE and re-print on
// every later command.

// maxDetailBytes bounds a server-supplied error detail. Long enough for a real
// message, short enough that a hostile bus cannot fill a scrollback.
const maxDetailBytes = 200

// TerminalSafe renders untrusted text for a terminal: every control character
// becomes a space, every format, line-separator or default-ignorable codepoint
// (IsBidiOrInvisible) becomes a space, and invalid UTF-8 becomes U+FFFD. It does
// NOT truncate — see safeText for that.
//
// # Why this is EXPORTED
//
// Invariant 7's third audience is an agent that EMBEDS this package, and an
// embedder rendering another agent's message body to a terminal needs exactly
// this function. Without it, the only options are to reach into this package's
// internals (impossible) or to write a second copy (which is what
// cmd/agent-busctl did, and what CLI-3-FU-SAFETEXT deleted). A security-relevant
// neutraliser that exists twice is one that decays silently: the two agreed on
// the day they were written and nothing would have failed when they stopped.
//
// # What it neutralises, and why REPLACE rather than DROP
//
//	C0 (< 0x20) and DEL   ESC, CR, LF, BEL, backspace, tab — the lot
//	C1 (0x80..0x9f)       a lone 0x9b is CSI on some terminals, so these are as
//	                      dangerous as ESC-[ and are not merely "high bytes"
//	Cf, Zl, Zp and        see IsBidiOrInvisible: bidi overrides and isolates,
//	default-ignorables    zero-width characters, U+2028/U+2029, tag characters.
//	                      None of these is a control, so every ordinary control
//	                      check misses all of them
//	invalid UTF-8         becomes U+FFFD
//	variation selectors   every one except a single selector directly after a
//	                      character passed through unchanged that is not a
//	                      combining mark (Mn/Me): a run of them renders as
//	                      nothing and can carry a hidden payload, and so does
//	                      an alternation of marks and selectors (TUI-29)
//
// U+2028 and U+2029 become a space even when keepNewlines is set. Callers count
// and indent lines by '\n' only, so turning them into '\n' would be safe only if
// every caller agreed; a space is safe for all of them.
//
// Everything is REPLACED with a space rather than dropped, because dropping
// would splice the text either side into one convincing token: a dropped ESC
// turns "adm\x1bin" into "admin".
//
// keepNewlines is for a message BODY, where a newline is content and turning it
// into a space would mangle every multi-line message. It must NEVER be set for
// an id, a timestamp or an error detail: a line break in one of those is an
// attempt to forge a second line of output. Note that a caller keeping newlines
// takes on the job of making a continuation line unmistakable — cmd/agent-busctl
// indents them, so a multi-line body cannot read as several messages.
//
// This is about what a HUMAN sees. JSON output needs none of it: encoding/json
// escapes every byte below 0x20 already.
func TerminalSafe(s string, keepNewlines bool) string {
	var b strings.Builder
	b.Grow(len(s))
	// base is true when the previous rune was written through unchanged and
	// is not a variation selector, a combining mark or '\n': the only place a
	// variation selector may follow (TUI-16-FU-VSANDDOCS, TUI-29).
	base := false
	for _, r := range s {
		prevBase := base
		base = false
		switch {
		case r == '\n' && keepNewlines:
			b.WriteByte('\n')
		case IsVariationSelector(r):
			// One selector per visible character, directly after it. A run
			// of selectors after one character renders as nothing and can
			// carry a hidden payload (U+E0100..U+E01EF are 240 values); a
			// selector at the start, after a newline or after a neutralised
			// character selects nothing. A selector after a combining mark
			// (Mn/Me) selects nothing either: marks stack on one glyph, so
			// mark+selector pairs repeated after one base carry about 8 bits
			// each while the selector choice stays invisible (TUI-29). Each
			// of those becomes a space, so the hidden run takes visible width.
			if prevBase {
				b.WriteRune(r)
			} else {
				b.WriteByte(' ')
			}
		case r == utf8.RuneError:
			b.WriteRune('�')
		case r < 0x20, r == 0x7f:
			// C0 controls and DEL: ESC, CR, LF, BEL, backspace, the lot.
			b.WriteByte(' ')
		case r >= 0x80 && r <= 0x9f:
			// C1 controls. A single 0x9b is CSI on some terminals, so these
			// are as dangerous as ESC-[ and are not merely "high bytes".
			b.WriteByte(' ')
		case IsBidiOrInvisible(r):
			// The same forgery this function exists to stop, spelled in Unicode
			// rather than ANSI — and NOT caught by any control test, because none
			// of these is a control character. U+202E reverses the rest of the
			// line, so a bus that answers 500 with a bidi run can reorder the
			// text printed beside it. That matters more than it used to: the
			// failure line now also carries the idempotency-key remedy, where a
			// reordered "do NOT retry until the bus can durably accept again"
			// could read as an invitation to retry a poisoned write path.
			// U+2028/U+2029 are in the same set: some terminals break a line on
			// them, which adds a visual line no '\n'-based count or cap sees.
			//
			// Replaced with a space rather than dropped, for the same reason the
			// controls are: dropping it would splice the text either side into
			// one convincing token.
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
			base = !IsCombiningMark(r)
		}
	}
	return b.String()
}

// IsCombiningMark reports whether r is a nonspacing (Mn) or enclosing (Me)
// combining mark. TerminalSafe passes marks through but does not treat one as
// a base for a following variation selector, and cmd/agent-busctl watch's
// NDJSON text applies the same rule (TUI-29). Variation selectors are
// themselves Mn; callers test IsVariationSelector first.
func IsCombiningMark(r rune) bool {
	return unicode.In(r, unicode.Mn, unicode.Me)
}

// IsVariationSelector reports whether r is a Unicode variation selector
// (U+180B..U+180D, U+FE00..U+FE0F, U+E0100..U+E01EF, plus whatever a newer
// toolchain's tables add). TerminalSafe passes one through only directly after a
// character it passed through unchanged that is not a combining mark
// (IsCombiningMark); a caller that disqualifies rather
// than rewrites (cmd/agent-busctl watch's NDJSON text) applies the same rule.
func IsVariationSelector(r rune) bool {
	return unicode.Is(unicode.Variation_Selector, r)
}

// safeText is TerminalSafe for a SERVER-SUPPLIED FIELD: newlines never survive,
// the result is trimmed, and it is bounded to max bytes on a RUNE boundary.
//
// The split from TerminalSafe is deliberate. The bound belongs to the caller,
// not to the renderer: a message body is legitimately long and must not be
// silently shortened, whereas an error detail from a hostile bus must not be
// able to fill a scrollback (maxDetailBytes). max <= 0 means no bound.
func safeText(s string, max int) string {
	out := strings.TrimSpace(TerminalSafe(s, false))
	if max <= 0 || len(out) <= max {
		return out
	}
	// Truncate on a rune boundary so the result is always valid UTF-8.
	cut := max
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return strings.TrimSpace(out[:cut]) + "…"
}

// IsBidiOrInvisible reports whether r changes how text is DISPLAYED without
// being visible itself, or breaks a line without being '\n'.
//
// The set is decided by Unicode property, from the stdlib unicode tables, not
// by a hand-written list (TUI-16: the earlier list missed U+2028, U+2029,
// U+061C and U+FFF9..U+FFFB). r is in the set when it is in any of:
//
//	Cf (format)     every bidi control — U+200E/U+200F marks, U+061C arabic
//	                letter mark, U+202A..U+202E embeddings and overrides (U+202E
//	                visually REVERSES the rest of the line), U+2066..U+2069
//	                isolates — plus the zero-width characters U+200B..U+200D,
//	                U+2060..U+2064, U+FEFF, the soft hyphen U+00AD, the
//	                interlinear annotation controls U+FFF9..U+FFFB, U+180E, the
//	                deprecated U+206A..U+206F, and the tag characters
//	                U+E0001, U+E0020..U+E007F (invisible copies of ASCII)
//	Zl, Zp          U+2028 LINE SEPARATOR, U+2029 PARAGRAPH SEPARATOR — some
//	                terminals and terminal libraries break a line on them
//	Other_Default_  codepoints that render as nothing but are not Cf: U+034F,
//	Ignorable_      the Hangul fillers U+115F, U+1160, U+3164, U+FFA0, the
//	Code_Point      Khmer inherent vowels U+17B4, U+17B5, and the RESERVED
//	                default-ignorable ranges (U+2065,
//	                U+FFF0..U+FFF8, U+E0000..U+E0FFF less the variation
//	                selectors), so a codepoint a later Unicode version assigns
//	                as a format control there is already covered
//
// None of these is a C0, DEL or C1 control, so every ordinary control test
// misses all of them. Real bidirectional text (Arabic, Hebrew) renders
// correctly from its own character properties; the controls exist to OVERRIDE
// that, and neither server-supplied text nor a message body needs them.
//
// # What is deliberately NOT in the set
//
// No Cf codepoint is allowed through. That includes U+200D ZERO WIDTH JOINER,
// which was already neutralised before TUI-16: between letters it is invisible
// and splices "adm" + U+200D + "in" into what reads as "admin". The cost is that
// an emoji ZWJ sequence renders as its component emoji separated by spaces, and
// a tag-sequence flag renders as the base flag. Both stay legible.
//
// Variation selectors (U+180B..U+180D, U+FE00..U+FE0F, U+E0100..U+E01EF) are
// not in this set. They are default-ignorable but category Mn, not Cf; each
// selects the glyph of the character before it (U+FE0F turns U+2764 into an
// emoji heart) and none reorders text or breaks a line. A RUN of them is
// still invisible, so TerminalSafe passes one only directly after a
// character it passed through unchanged that is not a combining mark, and
// turns the rest into spaces (IsVariationSelector, IsCombiningMark,
// TUI-16-FU-VSANDDOCS, TUI-29).
//
// Also not in the set, because none reorders text, hides a character or breaks
// a line: combining marks (Mn/Me), visible spaces (Zs, including U+00A0),
// private-use characters (Co), and unassigned codepoints outside the reserved
// default-ignorable ranges — passing those through is what lets text from a
// newer Unicode version render on a client built against older tables.
//
// The tables are the Go toolchain's: go1.19 ships Unicode 13.0.0. A newer
// toolchain brings newer tables and this set follows without a code change.
//
// It is exported alongside TerminalSafe because the two answer different
// questions and both have callers. TerminalSafe REWRITES, which is right when
// something must be printed; this predicate lets a caller DISQUALIFY instead,
// which is right when the value is about to be handed to a consumer that will
// print it later — cmd/agent-busctl uses it that way for the `text` field of its
// NDJSON stream, where `jq -r .text` strips the JSON escaping and pipes the
// result straight at a terminal.
func IsBidiOrInvisible(r rune) bool {
	return unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Other_Default_Ignorable_Code_Point)
}

// serverIDPattern is the shape every id-like field the bus sends must have.
//
// Deliberately broader than the exact `<bus-id>.<name>-<n>` grammar: this is a
// SAFETY check, not a re-implementation of the server's id rules (invariant 1
// keeps the server authoritative on ids, and a client that re-derived the
// grammar would reject a legitimate future format). It admits exactly the
// characters internal/ids can produce and nothing that can move a cursor.
var serverIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,256}$`)

// validateServerField checks an id-like field the bus returned.
//
// Rejecting is right here, where sanitising would be wrong: these values are
// STORED and become the identity every later command prints and routes on.
// Quietly rewriting an id would leave the local store disagreeing with the bus
// about who we are, which is a worse failure than refusing the enrolment.
func validateServerField(op, field, value string) error {
	if value == "" {
		return newError(KindServer, op,
			"the bus returned an empty "+field,
			"check that --bus points at an agent-bus server")
	}
	if !serverIDPattern.MatchString(value) {
		return newError(KindServer, op,
			"the bus returned a "+field+" containing characters an agent id cannot contain: "+safeText(value, 60),
			"this is not a well-formed agent-bus response; check that --bus points at the bus you intended")
	}
	return nil
}

// serverTimestampPattern is the character set an RFC3339-ish instant needs, and
// nothing else.
//
// Digits, the letters (T, Z, and any alphabetic zone abbreviation a differently
// formatted bus might use), ':', '+', '-', '.', and a space so "2026-08-02
// 10:00:00Z" is still accepted. The bound is 64 bytes, which is roughly twice
// RFC3339Nano's length.
//
// Why this is a WHITELIST and not merely a control-character check: a timestamp
// was the one printed field with no safe alphabet. Rejecting controls and
// capping the length still admitted every other codepoint in Unicode, including
// U+202E RIGHT-TO-LEFT OVERRIDE — and this value is printed, unpadded, at the
// START of a line by `agent-busctl watch` (humanTime) and inside a column by
// `agent-busctl agents` (shortTimestamp). One override character there visually
// reorders the rest of the line, so the audit trail can be made to read as
// though a message came from a different agent. There is no legitimate instant
// that needs a character outside this set.
var serverTimestampPattern = regexp.MustCompile(`^[0-9A-Za-z:+.\- ]{1,64}$`)

// validateServerTimestamp checks a timestamp field. It is stored and printed
// but never routed on, so the bar is "cannot be made to display as something
// else", not "is a valid RFC3339 instant" — a bus with a slightly different
// time format should not be unusable. An empty value is fine: the bus is not
// required to send one.
func validateServerTimestamp(op, field, value string) error {
	if value == "" {
		return nil
	}
	if !serverTimestampPattern.MatchString(value) {
		return newError(KindServer, op,
			"the bus returned a "+field+" that is not a plain timestamp",
			"this is not a well-formed agent-bus response; check that --bus points at the bus you intended")
	}
	return nil
}

// contentHashPattern is a hex SHA-256 and nothing else: 64 lowercase hex digits.
//
// It was previously checked with validateServerField, which admits up to 256
// characters of [A-Za-z0-9._-] — a shape test so loose that "not-a-hash" passes
// it. The value is printed by `agent-busctl send` and carried in every --json record,
// and a caller comparing it against its own digest is entitled to assume it is
// at least the right KIND of thing.
//
// This checks the SHAPE only. The VALUE is compared against the decoded body on
// the read path by verifyMessageBody (messages.go), which runs after this and
// relies on it: a shape check first means a mismatch is reported as "these two
// hashes differ" rather than "this is not a hash at all".
var contentHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// validateServerContentHash checks a content_sha256 field. An empty value is
// accepted — the bus does not always send one — but a present value must be a
// hex SHA-256.
func validateServerContentHash(op, field, value string) error {
	if value == "" {
		return nil
	}
	if !contentHashPattern.MatchString(value) {
		return newError(KindServer, op,
			"the bus returned a "+field+" that is not a hex SHA-256: "+safeText(value, 80),
			"this is not a well-formed agent-bus response; check that --bus points at the bus you intended")
	}
	return nil
}
