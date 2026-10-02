package client

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// TestSessionNotFoundRemedyNamesLeave pins the remedy annotateSessionError
// gives when the bus answers a session handshake with 404 (LIVE-20).
//
// An agent that ran `agent-busctl leave` gets the same 404 as one whose bus
// lost its state. The remedy must name leave as a possible cause, say that
// leaving is permanent and needs no repair, and point at invite-based
// enrolment, because enrolment is invite-only (invariant 3) and
// `enrol --bus <url>` alone cannot succeed.
func TestSessionNotFoundRemedyNamesLeave(t *testing.T) {
	const agentID = "bus-a.alice"

	t.Run("404", func(t *testing.T) {
		in := newError(KindServer, "session begin", "not found", "")
		in.Status = http.StatusNotFound
		got := annotateSessionError(in, agentID)
		var e *Error
		if !errors.As(got, &e) {
			t.Fatalf("annotateSessionError returned %T, want *Error", got)
		}
		if e.Kind != KindAuth {
			t.Errorf("Kind = %q, want %q", e.Kind, KindAuth)
		}
		if !strings.Contains(e.Message, agentID) {
			t.Errorf("Message %q does not name the agent id %q", e.Message, agentID)
		}
		for _, want := range []string{"agent-busctl leave", "left", "permanent", "--invite-file"} {
			if !strings.Contains(e.Remedy, want) {
				t.Errorf("Remedy %q does not contain %q", e.Remedy, want)
			}
		}
		if strings.Contains(e.Remedy, "--bus <url>") {
			t.Errorf("Remedy %q still tells the operator to `enrol --bus <url>`; enrolment needs an invite", e.Remedy)
		}
	})

	t.Run("401 unchanged", func(t *testing.T) {
		in := newError(KindServer, "session complete", "unauthorized", "")
		in.Status = http.StatusUnauthorized
		got := annotateSessionError(in, agentID)
		var e *Error
		if !errors.As(got, &e) {
			t.Fatalf("annotateSessionError returned %T, want *Error", got)
		}
		if e.Kind != KindAuth {
			t.Errorf("Kind = %q, want %q", e.Kind, KindAuth)
		}
		if !strings.Contains(e.Message, agentID) {
			t.Errorf("Message %q does not name the agent id %q", e.Message, agentID)
		}
		if !strings.Contains(e.Remedy, "the stored private key does not match") {
			t.Errorf("Remedy %q changed; want the 401 key-mismatch remedy", e.Remedy)
		}
	})
}
