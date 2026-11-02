package client

import "testing"

func TestIsBidiOrInvisibleCoversFormatChars(t *testing.T) {
	for _, r := range []rune{0x2060, 0x2061, 0x2062, 0x2063, 0x2064, 0x00AD, 0x061C, 0x180E, 0xE0000, 0xE0001, 0xE0020, 0xE0041, 0xE007F, 0x200D, 0x200B, 0xFEFF, 0x202E, 0x2066, 0x2028, 0x2029} {
		if !IsBidiOrInvisible(r) {
			t.Errorf("IsBidiOrInvisible(U+%04X) = false, want true", r)
		}
		if got := TerminalSafe("a"+string(r)+"b", false); got != "a b" {
			t.Errorf("TerminalSafe with U+%04X = %q, want %q", r, got, "a b")
		}
	}
	// Ordinary text must pass through, including Zs and combining marks.
	for _, r := range []rune{'a', 'é', 0x00A0, 0x0301, 0x05D0, 0x0627, 0x1F600} {
		if IsBidiOrInvisible(r) {
			t.Errorf("IsBidiOrInvisible(U+%04X) = true, want false", r)
		}
	}
}
