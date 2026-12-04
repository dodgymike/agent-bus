package plugin

import (
	"os"
	"strings"
	"testing"
)

// TestContractsListsGuardDenies pins the store-guard deny list in
// CONTRACTS-CLI.md. It reads only the paragraph that starts at the guard
// heading, so a match elsewhere in the file does not count.
func TestContractsListsGuardDenies(t *testing.T) {
	b, err := os.ReadFile("../../CONTRACTS-CLI.md")
	if err != nil {
		t.Fatal(err)
	}
	const head = "**Store guard deny list (`store-guard.sh`"
	s := string(b)
	i := strings.Index(s, head)
	if i < 0 {
		t.Fatalf("heading %q not found", head)
	}
	sec := s[i:]
	if j := strings.Index(sec, "\n\n"); j >= 0 {
		sec = sec[:j]
	}
	for _, want := range []string{
		"- model-run `trust add`, including a quoted verb",
		"- model-run `trust remove`, including a quoted verb",
		"- model-run `wake-senders add`\n",
		"- model-run `wake-senders remove`\n",
		"- model-run `adopt` with `--from` or `-from` after it (`PLUGIN-86`",
		"- shell quoting, for all four above:",
		"- store path rules:",
		"- best-effort:",
		"Known gaps",
		"fails open",
	} {
		if !strings.Contains(sec, want) {
			t.Errorf("guard section lacks %q", want)
		}
	}
}
