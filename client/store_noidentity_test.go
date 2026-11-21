package client

import (
	"errors"
	"strings"
	"testing"
)

// TestNoIdentityRemedyNamesInvite: enrolment is invite-only (invariant 3), so
// the no-identity remedy names the invite, and the plugin's /agent-bus:join,
// and never a bare `enrol --bus <url> --name <name>`.
func TestNoIdentityRemedyNamesInvite(t *testing.T) {
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, rerr := s.Resolve("")
	var e *Error
	if !errors.As(rerr, &e) {
		t.Fatalf("Resolve on an empty store: %v, want *Error", rerr)
	}
	if e.Kind != KindConfig || e.Message != "no identity has been enrolled" {
		t.Fatalf("kind %v message %q, want KindConfig \"no identity has been enrolled\"", e.Kind, e.Message)
	}
	for _, want := range []string{"--invite-file", "/agent-bus:join <invite-file> <name>"} {
		if !strings.Contains(e.Remedy, want) {
			t.Errorf("remedy %q does not contain %q", e.Remedy, want)
		}
	}
	if strings.Contains(e.Remedy, "--bus <url> --name") {
		t.Errorf("remedy %q still tells the reader to enrol without an invite", e.Remedy)
	}
}
