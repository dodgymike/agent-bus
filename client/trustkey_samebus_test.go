package client

import "testing"

// TestSameBusIgnoringCase pins the SIGN-9-FU-XBUS-PIN MEDIUM fix: the
// same-bus refusal in TrustPeerByKey compares bus ids ignoring case. Since
// task 3620e131 a wrong-case own bus is refused earlier by
// CheckTrustPeerIDCase, so TestCrossBusPinOutcomes no longer reaches this
// comparison with mixed case; this test does.
func TestSameBusIgnoringCase(t *testing.T) {
	for _, tc := range []struct {
		subject, own string
		want         bool
	}{
		{"bus-x", "bus-x", true},
		{"BUS-X", "bus-x", true},
		{"Bus-X", "bus-x", true},
		{"bus-X", "bus-x", true},
		{"bus-x", "BUS-X", true},
		{"bus-o", "bus-x", false},
		{"bus-xx", "bus-x", false},
	} {
		if got := sameBusIgnoringCase(tc.subject, tc.own); got != tc.want {
			t.Errorf("sameBusIgnoringCase(%q, %q) = %v, want %v", tc.subject, tc.own, got, tc.want)
		}
	}
}
