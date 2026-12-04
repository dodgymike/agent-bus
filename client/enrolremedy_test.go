package client

import (
	"strings"
	"testing"
)

// Enrolment is invite-only (invariant 3), so no remedy may tell the user to run
// a bare `enrol --bus <url> --name <name>`: it fails on every bus. PLUGIN-79.
func TestEnrolRemediesNameInviteNotBareBus(t *testing.T) {
	cases := map[string]string{
		"noIdentity":    noIdentityError(storeData{}).Remedy,
		"noMatch":       resolveErrRemedy(t),
		"damagedSeed":   damagedMessagingSeedRemedy,
		"badPrivateKey": badKeyRemedy(t),
	}
	for name, r := range cases {
		if strings.Contains(r, "enrol --bus") {
			t.Errorf("%s remedy still names a bare `enrol --bus`: %q", name, r)
		}
		if !strings.Contains(r, "--invite-file") {
			t.Errorf("%s remedy does not name --invite-file: %q", name, r)
		}
	}
}

func resolveErrRemedy(t *testing.T) string {
	t.Helper()
	_, err := resolveIn(storeData{}, "nobody")
	e, ok := err.(*Error)
	if !ok {
		t.Fatalf("resolveIn error = %v, want *Error", err)
	}
	return e.Remedy
}

func badKeyRemedy(t *testing.T) string {
	t.Helper()
	_, err := Credential{Identity: Identity{AgentID: "bus-x.a"}, PrivateKeySeed: "!!"}.PrivateKey()
	e, ok := err.(*Error)
	if !ok {
		t.Fatalf("PrivateKey error = %v, want *Error", err)
	}
	return e.Remedy
}
