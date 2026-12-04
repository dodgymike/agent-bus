package client

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Enrolment is invite-only (invariant 3), so no remedy may tell the user to run
// a bare `enrol --bus <url> --name <name>`: it fails on every bus. PLUGIN-79,
// PLUGIN-97 (every changed string is named here, not a sample of them).
//
// store.go EnsureMessagingKey's "identity is not in the credential store"
// remedy is not reachable through the API (resolveIn and findCredential read
// the same data), so TestNoBareEnrolBusInRemedySource covers it by source.
func TestEnrolRemediesNameInviteNotBareBus(t *testing.T) {
	cases := []struct {
		name   string
		remedy func(t *testing.T) string
	}{
		{"store.noIdentity", func(t *testing.T) string { return noIdentityError(storeData{}).Remedy }},
		{"store.resolveNoMatch", resolveErrRemedy},
		{"store.damagedMessagingSeed", func(t *testing.T) string { return damagedMessagingSeedRemedy }},
		{"store.privateKeyBadBase64", badKeyRemedy},
		{"store.privateKeyWrongLength", wrongLengthKeyRemedy},
		{"store.noMessagingKey", noMessagingKeyRemedy},
		{"store.plaintextPin", plaintextPinRemedy},
		{"pin.certificateChanged", pinMismatchRemedy},
		{"session.unknownAgent404", func(t *testing.T) string { return sessionRemedy(t, http.StatusNotFound) }},
		{"session.badSignature401", func(t *testing.T) string { return sessionRemedy(t, http.StatusUnauthorized) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.remedy(t)
			if r == "" {
				t.Fatalf("remedy is empty")
			}
			if strings.Contains(r, "enrol --bus") {
				t.Errorf("remedy still names a bare `enrol --bus`: %q", r)
			}
			if !strings.Contains(r, "--invite-file") {
				t.Errorf("remedy does not name --invite-file: %q", r)
			}
		})
	}
}

// TestNoBareEnrolBusInRemedySource covers the strings the table cannot reach
// (store.go EnsureMessagingKey "not in the credential store", and the CLI
// leave/logout lines in cmd/agent-busctl, which have no client-level entry
// point). No non-test file under client/ or the two CLI files may carry
// `enrol --bus` or `enrol --name` in text shown to a user.
func TestNoBareEnrolBusInRemedySource(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"leave.go", "logout.go"} {
		files = append(files, filepath.Join("..", "cmd", "agent-busctl", f))
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if strings.Contains(line, "enrol --bus") || strings.Contains(line, "enrol --name") {
				t.Errorf("%s:%d names a bare enrol form: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}

func errRemedy(t *testing.T, err error) string {
	t.Helper()
	e, ok := err.(*Error)
	if !ok {
		t.Fatalf("error = %v, want *Error", err)
	}
	return e.Remedy
}

func resolveErrRemedy(t *testing.T) string {
	t.Helper()
	_, err := resolveIn(storeData{}, "nobody")
	return errRemedy(t, err)
}

func badKeyRemedy(t *testing.T) string {
	t.Helper()
	_, err := Credential{Identity: Identity{AgentID: "bus-x.a"}, PrivateKeySeed: "!!"}.PrivateKey()
	return errRemedy(t, err)
}

func wrongLengthKeyRemedy(t *testing.T) string {
	t.Helper()
	_, err := Credential{Identity: Identity{AgentID: "bus-x.a"}, PrivateKeySeed: "c2VlZA=="}.PrivateKey()
	return errRemedy(t, err)
}

func noMessagingKeyRemedy(t *testing.T) string {
	t.Helper()
	_, err := Credential{Identity: Identity{AgentID: "bus-x.a"}}.MessagingPrivateKey()
	return errRemedy(t, err)
}

func plaintextPinRemedy(t *testing.T) string {
	t.Helper()
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	cred := Credential{
		Identity: Identity{AgentID: "bus-x.a", BusID: "bus-x", Name: "a", BusURL: "http://127.0.0.1:1",
			PublicKey: "cHVi", EnrolledAt: "2026-08-02T00:00:00Z"},
		PrivateKeySeed: "c2VlZA==",
	}
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
	pin, err := ParseBusFingerprint(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatalf("ParseBusFingerprint: %v", err)
	}
	_, err = s.AddBusPin("", pin)
	return errRemedy(t, err)
}

func pinMismatchRemedy(t *testing.T) string {
	t.Helper()
	pinned, err := ParseBusPinSet([]string{strings.Repeat("ab", 32)})
	if err != nil {
		t.Fatalf("ParseBusPinSet: %v", err)
	}
	presented, err := ParseBusFingerprint(strings.Repeat("cd", 32))
	if err != nil {
		t.Fatalf("ParseBusFingerprint: %v", err)
	}
	return errRemedy(t, pinError("test", "https://127.0.0.1:1", &BusFingerprintError{Pinned: pinned, Presented: presented}))
}

func sessionRemedy(t *testing.T, status int) string {
	t.Helper()
	return errRemedy(t, annotateSessionError(&Error{Kind: KindAuth, Status: status}, "bus-x.a"))
}
