package main

import (
	"strings"
	"testing"
)

// TestPlainTextRejectsVariationSelectorAfterCombiningMark is TUI-29's proof
// for watch's NDJSON `text` field: plainText applies TerminalSafe's rule, so
// a body where a variation selector follows a combining mark (Mn or Me) gets
// no `text`. The bytes are still in `body`. A keycap sequence (selector
// before an enclosing mark) and a selector after a letter that follows a mark
// still qualify.
func TestPlainTextRejectsVariationSelectorAfterCombiningMark(t *testing.T) {
	vs17 := "\U000E0100"
	acute := "\u0301"
	circle := "\u20DD"
	for _, tc := range []struct {
		name, in string
		ok       bool
	}{
		{"VS16 after Mn", "e" + acute + "\uFE0F", false},
		{"VS17 after Mn", "e" + acute + vs17, false},
		{"VS after Me", "a" + circle + "\uFE0F", false},
		{"alternating Mn/VS payload", "a" + strings.Repeat(acute+vs17, 4), false},
		{"keycap sequence", "1\uFE0F\u20E3", true},
		{"VS after a letter that follows a mark", "e" + acute + "x\uFE0F", true},
		{"mark without a selector", "e" + acute, true},
	} {
		got, ok := plainText([]byte(tc.in))
		if ok != tc.ok {
			t.Errorf("%s: plainText(%+q) ok = %v, want %v", tc.name, tc.in, ok, tc.ok)
		}
		if ok && got != tc.in {
			t.Errorf("%s: plainText(%+q) = %+q, want it unchanged", tc.name, tc.in, got)
		}
	}
}
