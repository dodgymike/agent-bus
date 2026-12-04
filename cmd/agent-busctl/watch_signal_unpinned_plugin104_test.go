package main

import (
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-104: on 2026-12-04 a session running binary ed65596 was woken with
// "agent-bus: 1 new message(s) from <sender>. Run agent-busctl inbox
// --wake-read to read them." for a sender that was neither pinned nor on the
// wake allowlist, and the wake read then printed nothing and exited 8.
//
// These tests pin, through the real CLI against a stub bus, that
// `watch --signal` prints a wake line only for messages that
// SenderPolicy.Decide wakes for, which is the gate `inbox --wake-read` prints
// by. A message from a sender with no pinned key never reaches Decide: Read
// quarantines it, so it is not in Batch.Messages. A pinned sender that is not
// on the allowlist reaches Decide and gets SenderReasonNotAllowed. In both
// cases stdout must stay empty and the wake budget must not be spent.
func TestWatchSignalUnpinnedSenderNeverWakes(t *testing.T) {
	want := "agent-bus: 1 new message(s) from " + sigAllowed + ". Run agent-busctl inbox --wake-read to read them."
	cases := []struct {
		name      string
		noAutoPin bool // true: the stub pins no sender, so sigStranger stays unpinned
		batch     []client.Message
		wantLine  string // "" means stdout must be empty
		// wantCode is the exit code. A bounded watch (--for) that delivered
		// no verified message exits 8 (ExitEmpty), with or without --signal;
		// the plugin monitor runs unbounded, so only stdout matters to it.
		wantCode int
	}{
		{
			name:      "unpinned and not allowlisted",
			noAutoPin: true,
			batch:     []client.Message{sigMessage(1, sigStranger)},
			wantCode:  client.ExitEmpty,
		},
		{
			name:  "pinned but not allowlisted",
			batch: []client.Message{sigMessage(1, sigStranger)},
		},
		{
			name:      "unpinned stranger beside an allowlisted sender",
			noAutoPin: true,
			batch:     []client.Message{sigMessage(1, sigAllowed), sigMessage(2, sigStranger)},
			wantLine:  want,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			bus := signalBus(t, tc.batch)
			bus.mu.Lock()
			bus.NoAutoPin = tc.noAutoPin
			bus.mu.Unlock()
			// The allowlist is NOT empty: sigAllowed is pinned and listed, so
			// the empty-allowlist short cut in Decide is not what keeps
			// sigStranger from waking.
			s := seedSignalStore(t, bus.Dir, true)

			res := bus.run(t, "", false, false, "watch", "--signal", "--for", "2s", "--poll-timeout", "5s")
			if res.Code != tc.wantCode {
				t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", res.Code, tc.wantCode, res.Stdout, res.Stderr)
			}
			lines := stdoutLines(res.Stdout)
			if tc.wantLine == "" {
				if len(lines) != 0 {
					t.Fatalf("stdout = %q; a sender the wake read cannot show must not wake the session", res.Stdout)
				}
			} else if len(lines) != 1 || lines[0] != tc.wantLine {
				t.Fatalf("stdout = %q, want exactly one line %q", res.Stdout, tc.wantLine)
			}
			// Neither stream names the stranger: it is not on the allowlist,
			// and --signal names no sender of an unverified message.
			for _, leak := range []string{sigStranger, sigSecret} {
				if strings.Contains(res.Stdout, leak) || strings.Contains(res.Stderr, leak) {
					t.Fatalf("output contains %q\nstdout=%q\nstderr=%q", leak, res.Stdout, res.Stderr)
				}
			}
			if tc.noAutoPin && !strings.Contains(res.Stderr, "1 quarantined") {
				t.Fatalf("stderr = %q; want the count-only quarantine notice for the unpinned sender's message", res.Stderr)
			}

			// What the wake read would decide for the stranger's message, on
			// the same store after the run: not a wake, and the reason is the
			// allowlist, which Decide checks before the pin.
			policy, err := s.LoadSenderPolicy()
			if err != nil {
				t.Fatalf("LoadSenderPolicy: %v", err)
			}
			if d := policy.Decide(sigMessage(9, sigStranger)); d.Wake || d.Reason != client.SenderReasonNotAllowed {
				t.Fatalf("Decide(stranger) = %+v; want Wake=false, Reason=%q", d, client.SenderReasonNotAllowed)
			}

			r, err := s.ConsumeWake(sigBudgetKey, client.WakeLimits{}, time.Now())
			if err != nil || !r.Allowed {
				t.Fatalf("budget after the run: %+v, %v", r, err)
			}
			wantUsed := 1 // this probe is the first wake spent
			if tc.wantLine != "" {
				wantUsed = 2
			}
			if r.Used != wantUsed {
				t.Fatalf("budget Used after the run and one probe = %d, want %d", r.Used, wantUsed)
			}
			assertNoAck(t, bus)
		})
	}
}
