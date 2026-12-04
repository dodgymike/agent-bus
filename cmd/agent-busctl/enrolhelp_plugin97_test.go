package main

import (
	"strings"
	"testing"
)

// PLUGIN-97: enrolment is invite-only (invariant 3), so no help or usage text
// in the CLI may show a bare `enrol --bus <url>` form.
func TestEnrolHelpAndWhoamiNameInviteNotBareBus(t *testing.T) {
	cases := []struct {
		name string
		text func(t *testing.T) string
	}{
		{"enrol.help", func(t *testing.T) string { return enrolCommand().help }},
		{"whoami.emptyStoreRemedy", func(t *testing.T) string {
			res := runCLIIn(t, t.TempDir(), "whoami")
			return res.Stdout + res.Stderr
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := tc.text(t)
			if s == "" {
				t.Fatal("text is empty")
			}
			if strings.Contains(s, "enrol --bus") {
				t.Errorf("still shows a bare `enrol --bus`:\n%s", s)
			}
			if !strings.Contains(s, "enrol --invite-file") {
				t.Errorf("does not show `enrol --invite-file`")
			}
		})
	}
}
