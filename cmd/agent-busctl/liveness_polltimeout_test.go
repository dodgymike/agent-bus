package main

import (
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestLivenessPollTimeoutFloorMatchesErrorText pins the --poll-timeout bound
// check of `agent-busctl liveness --watch` against its own error text
// (LIVE-21).
//
// The check rejects a value <= 0 or above client.MaxPollTimeout. A positive
// sub-second value is accepted (the client rounds it up to one second on the
// wire), so the error must not claim a "1s to ..." floor; it must say the
// value has to be positive, matching `watch --poll-timeout`.
func TestLivenessPollTimeoutFloorMatchesErrorText(t *testing.T) {
	noEnv := func(string) (string, bool) { return "", false }

	cases := []struct {
		name  string
		value string
		check func(t *testing.T, res cliResult)
	}{
		{"zero", "0s", wantNonPositiveRefusal},
		{"negative", "-1s", wantNonPositiveRefusal},
		{"sub-second accepted", "500ms", func(t *testing.T, res cliResult) {
			out := res.Stdout + res.Stderr
			if res.Code == client.ExitUsage && strings.Contains(out, "--poll-timeout") {
				t.Fatalf("a positive sub-second --poll-timeout was refused as a usage error (exit %d):\n%s", res.Code, out)
			}
			// With an empty identity directory the command gets past flag
			// validation and fails for having no identity, which is a
			// config failure, not a usage failure.
			if res.Code != client.ExitConfig {
				t.Fatalf("exit = %d, want %d (no identity, after --poll-timeout was accepted):\n%s", res.Code, client.ExitConfig, out)
			}
		}},
		{"above max", "6m", func(t *testing.T, res cliResult) {
			out := res.Stdout + res.Stderr
			if res.Code != client.ExitUsage {
				t.Fatalf("exit = %d, want %d (usage):\n%s", res.Code, client.ExitUsage, out)
			}
			if !strings.Contains(out, client.MaxPollTimeout.String()) {
				t.Fatalf("output does not name the maximum %s:\n%s", client.MaxPollTimeout, out)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := runCLI(t, noEnv, "--identity", t.TempDir(), "--json",
				"liveness", "--watch", "--poll-timeout", tc.value)
			tc.check(t, res)
		})
	}
}

func wantNonPositiveRefusal(t *testing.T, res cliResult) {
	t.Helper()
	out := res.Stdout + res.Stderr
	if res.Code != client.ExitUsage {
		t.Fatalf("exit = %d, want %d (usage):\n%s", res.Code, client.ExitUsage, out)
	}
	if !strings.Contains(out, "--poll-timeout") {
		t.Fatalf("output does not name --poll-timeout:\n%s", out)
	}
	if strings.Contains(out, "1s to") {
		t.Fatalf("output claims a 1s floor the check does not enforce:\n%s", out)
	}
	if !strings.Contains(out, "positive") {
		t.Fatalf("output does not say the value must be positive:\n%s", out)
	}
}
