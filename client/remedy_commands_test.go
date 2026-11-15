package client

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestNoRemedyNamesMissingSubcommand fails when any client/*.go file tells the
// reader to run `agent-busctl <word>` and <word> is not a command registered in
// cmd/agent-busctl. `keygen` and `trust` were named in remedies and never existed.
func TestNoRemedyNamesMissingSubcommand(t *testing.T) {
	real := map[string]bool{}
	nameRE := regexp.MustCompile(`(?m)^\s*name:\s+"([a-z][a-z0-9-]*)"`)
	cmdFiles, err := filepath.Glob("../cmd/agent-busctl/*.go")
	if err != nil || len(cmdFiles) == 0 {
		t.Fatalf("cannot read cmd/agent-busctl sources: %v (%d files)", err, len(cmdFiles))
	}
	for _, f := range cmdFiles {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range nameRE.FindAllStringSubmatch(string(b), -1) {
			real[m[1]] = true
		}
	}
	if !real["enrol"] {
		t.Fatalf("command extraction found no `enrol` (got %v); the extractor is broken", real)
	}
	refRE := regexp.MustCompile("[`\"]agent-busctl ([a-z][a-z0-9-]*)")
	files, _ := filepath.Glob("*.go")
	for _, f := range files {
		if f == "remedy_commands_test.go" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			for _, m := range refRE.FindAllStringSubmatch(line, -1) {
				if !real[m[1]] {
					t.Errorf("%s:%d names `agent-busctl %s`, which is not a registered subcommand", f, i+1, m[1])
				}
			}
		}
	}
}
