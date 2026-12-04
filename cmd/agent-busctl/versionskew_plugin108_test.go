package main

import (
	"strconv"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestPlugin108SessionStartSkewNote pins when the SessionStart status shows a
// version note (PLUGIN-108). It warns only when the bus's compat_version
// differs from the client's; a build-only difference with an equal
// compat_version shows nothing; a bus that sent no compat_version (0) keeps the
// PLUGIN-91 informational note.
func TestPlugin108SessionStartSkewNote(t *testing.T) {
	other := client.CompatVersion + 1
	for _, tc := range []struct {
		name          string
		busVersion    string
		busCompat     int
		clientVersion string
		want          string // "warn", "info" or ""
	}{
		{"same compat, different builds: no note", "v1-abc", client.CompatVersion, "v1-def", ""},
		{"same compat, same build: no note", "v1-abc", client.CompatVersion, "v1-abc", ""},
		{"different compat, different builds: warning", "v2-abc", other, "v1-def", "warn"},
		{"different compat, same build string: warning", "v1-abc", other, "v1-abc", "warn"},
		{"different compat, unversioned client: warning", "v2-abc", other, "unversioned", "warn"},
		{"old bus (no compat), different builds: informational", "4897a3b", 0, "v1-def", "info"},
		{"old bus (no compat), same build: no note", "4897a3b", 0, "4897a3b", ""},
		{"old bus (no compat), unversioned client: no note", "4897a3b", 0, "unversioned", ""},
		{"info failed (no version, no compat): no note", "", 0, "v1-def", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := sessionStartSkewNote(tc.busVersion, tc.busCompat, tc.clientVersion)
			switch tc.want {
			case "":
				if got != "" {
					t.Fatalf("note = %q, want none", got)
				}
			case "info":
				if got != versionSkewNote {
					t.Fatalf("note = %q, want the informational versionSkewNote %q", got, versionSkewNote)
				}
			case "warn":
				if !strings.HasPrefix(got, "WARNING:") {
					t.Fatalf("note = %q, want a WARNING", got)
				}
				for _, n := range []int{tc.busCompat, client.CompatVersion} {
					if !strings.Contains(got, "version "+strconv.Itoa(n)) {
						t.Fatalf("note = %q does not name compatibility version %d", got, n)
					}
				}
				if strings.Contains(got, "%") {
					t.Fatalf("note = %q carries an unexpanded format verb", got)
				}
			}
		})
	}
}
