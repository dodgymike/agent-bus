package client

import (
	"path/filepath"
	"strings"
	"testing"
)

// PLUGIN-131: saveJSON's temp-file create error must say where the temp file
// is. A quarantined message is written under quarantine/<sender>/, not in the
// credential store directory itself, so the text names that subdirectory
// (relative to the store directory) and still names no absolute path.
func TestSaveJSONTempCreateNamesSubdirectory(t *testing.T) {
	s, _ := pfStore(t)
	const sender = "bus-x.sender-tmp"
	// The sender directory does not exist, so the temp-file create fails
	// with ENOENT.
	f := storeFile{
		op:   "quarantine",
		name: filepath.Join(QuarantineDirName, sender, "m-1"+quarantineFileSuffix),
		what: "quarantined message m-1",
	}
	err := s.saveJSON(f, map[string]string{"k": "v"})
	if err == nil {
		t.Fatal("saveJSON into a missing sender directory succeeded, want an error")
	}
	ce := pfErr(t, err)
	if ce.Op != "quarantine" || KindOf(err) != KindConfig {
		t.Fatalf("op %q kind %q, want quarantine and %q", ce.Op, KindOf(err), KindConfig)
	}
	wantDir := filepath.Join(QuarantineDirName, sender)
	if !strings.Contains(ce.Message, "cannot create a temporary file for quarantined message m-1") ||
		!strings.Contains(ce.Message, wantDir+"/") {
		t.Fatalf("message %q does not name the temp file's directory %q", ce.Message, wantDir)
	}
}
