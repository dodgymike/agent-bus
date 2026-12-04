package main

import (
	"strings"
	"testing"
)

// PLUGIN-91: when /v1/info carries no compatibility number (a bus built before
// PLUGIN-108), a build difference between the bus and the client is reported
// as informational, not as a warning that the versions "differ".
func TestPlugin91VersionSkewNoteIsInformational(t *testing.T) {
	for _, want := range []string{"different builds", "informational unless something fails"} {
		if !strings.Contains(versionSkewNote, want) {
			t.Errorf("versionSkewNote %q lacks %q", versionSkewNote, want)
		}
	}
	if strings.Contains(versionSkewNote, "differ ") || strings.Contains(versionSkewNote, "versions") {
		t.Errorf("versionSkewNote %q still reads as a version-mismatch warning", versionSkewNote)
	}
	if len(versionSkewNote) > 80 {
		t.Errorf("versionSkewNote is %d bytes; keep the line short", len(versionSkewNote))
	}
}
