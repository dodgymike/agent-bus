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
