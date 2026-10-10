package client

import (
	"strings"
	"testing"
)

// TestTerminalSafeVariationSelectorRun is TUI-16-FU-VSANDDOCS (b)'s proof: a
// variation selector passes through only directly after a character that was
// itself passed through and is not a variation selector. A run of selectors
// after one base character (a payload invisible in a terminal), a selector
// at the start of the text, after a newline, or after a neutralised
// character is a space, so the hidden run becomes visible width.
func TestTerminalSafeVariationSelectorRun(t *testing.T) {
	vs := "\U000E0100" // VARIATION SELECTOR-17
	for _, tc := range []struct {
		name, in, want string
		keep           bool
	}{
		{"one VS after a base", "a️", "a️", false},
		{"emoji heart", "❤️ ok", "❤️ ok", false},
		{"one VS per base", "a" + vs + "b" + vs, "a" + vs + "b" + vs, false},
		{"run after one base", "a" + strings.Repeat(vs, 5) + "b", "a" + vs + "    b", false},
		{"two BMP selectors", "a︎️b", "a︎ b", false},
		{"leading VS", vs + "a", " a", false},
		{"VS after a neutralised ESC", "a\x1b" + vs, "a  ", false},
		{"VS after a neutralised bidi override", "a‮" + vs, "a  ", false},
		{"VS after a kept newline", "a\n" + vs + "b", "a\n b", true},
		{"VS after a newline made a space", "a\n" + vs + "b", "a  b", false},
	} {
		if got := TerminalSafe(tc.in, tc.keep); got != tc.want {
			t.Errorf("%s: TerminalSafe(%+q, %v) = %+q, want %+q", tc.name, tc.in, tc.keep, got, tc.want)
		}
	}
	// safeText is TerminalSafe plus a trim and a bound; it inherits the rule.
	if got := safeText("x"+strings.Repeat(vs, 3)+"y", 0); got != "x"+vs+"  y" {
		t.Errorf("safeText: got %+q", got)
	}
}

// TestTerminalSafeRejectsVariationSelectorAfterCombiningMark is TUI-29's
// proof: a combining mark (Mn or Me) is not a base for a following variation
// selector. Marks stack on one glyph, so "a" followed by mark+selector pairs
// carries about 8 bits per pair in the selector choice while showing only a
// stacked glyph. The selector after a mark becomes a space; a selector before
// an enclosing mark (the keycap sequence) and a selector after a letter that
// follows a mark still pass.
func TestTerminalSafeRejectsVariationSelectorAfterCombiningMark(t *testing.T) {
	vs17 := "\U000E0100"      // VARIATION SELECTOR-17
	acute := "\u0301"         // COMBINING ACUTE ACCENT, Mn
	circle := "\u20DD"        // COMBINING ENCLOSING CIRCLE, Me
	keycap := "1\uFE0F\u20E3" // DIGIT ONE, VS16, COMBINING ENCLOSING KEYCAP
	for _, tc := range []struct {
		name, in, want string
	}{
		{"VS16 after Mn", "e" + acute + "\uFE0F", "e" + acute + " "},
		{"VS17 after Mn", "e" + acute + vs17 + "x", "e" + acute + " x"},
		{"VS after Me", "a" + circle + "\uFE0F", "a" + circle + " "},
		{"alternating Mn/VS payload", "a" + strings.Repeat(acute+vs17, 4) + "b", "a" + strings.Repeat(acute+" ", 4) + "b"},
		{"alternating Me/VS payload", "a" + strings.Repeat(circle+"\uFE0E", 3), "a" + strings.Repeat(circle+" ", 3)},
		{"keycap sequence unchanged", keycap, keycap},
		{"VS after a letter that follows a mark", "e" + acute + "x\uFE0F", "e" + acute + "x\uFE0F"},
		{"mark without a selector unchanged", "e" + acute, "e" + acute},
	} {
		if got := TerminalSafe(tc.in, false); got != tc.want {
			t.Errorf("%s: TerminalSafe(%+q) = %+q, want %+q", tc.name, tc.in, got, tc.want)
		}
	}
	for _, r := range []rune{0x0301, 0x20DD, 0x20E3, 0x0E31} {
		if !IsCombiningMark(r) {
			t.Errorf("IsCombiningMark(%U) = false, want true", r)
		}
	}
	for _, r := range []rune{'a', 0x2764, 0x00A0} {
		if IsCombiningMark(r) {
			t.Errorf("IsCombiningMark(%U) = true, want false", r)
		}
	}
}
