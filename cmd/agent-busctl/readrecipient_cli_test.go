package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestInboxReportsNotAddressedToReaderCompiledCLI is SIGN-9-FU-READ-RECIPIENT's
// invariant-7 check: the COMPILED agent-busctl, run as bus-x.agent-1 against a
// stub bus that serves one message alice signed for bus-x.carol-1 and one she
// signed for the reader. `inbox --json` delivers only the reader's message and
// lists the other under "rejected" with reason not_addressed_to_reader and
// trust "rejected", with no body anywhere in the output.
func TestInboxReportsNotAddressedToReaderCompiledCLI(t *testing.T) {
	const poison = "POISON body signed for carol"
	s := newInboxStub(t)
	s.msgs = []client.Message{
		stubMessage(1, "bus-x.alice-1", "bus-x.carol-1", poison),
		stubMessage(2, "bus-x.alice-1", "bus-x.agent-1", "for the reader"),
	}
	b := newStubBus(t, "bus-x.agent-1", s.handler)

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	ctl := filepath.Join(t.TempDir(), "agent-busctl-test")
	build := exec.Command("go", "build", "-o", ctl, "./cmd/agent-busctl")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building ./cmd/agent-busctl: %v\n%s", err, out)
	}
	cmd := exec.Command(ctl, b.args("inbox", "--json")...)
	cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + os.Getenv("PATH")}
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("inbox --json: %v\nstdout=%s\nstderr=%s", err, stdout.String(), stderr.String())
	}
	if strings.Contains(stdout.String(), poison) || strings.Contains(stderr.String(), poison) {
		t.Fatalf("the misaddressed body reached the output:\nstdout=%s\nstderr=%s", stdout.String(), stderr.String())
	}
	var doc struct {
		Messages []struct {
			MessageID string `json:"message_id"`
		} `json:"messages"`
		Rejected []struct {
			MessageID string `json:"message_id"`
			From      string `json:"from"`
			Reason    string `json:"reason"`
			Trust     string `json:"trust"`
			Detail    string `json:"detail"`
		} `json:"rejected"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &doc); err != nil {
		t.Fatalf("inbox --json stdout is not JSON: %v\n%s", err, stdout.String())
	}
	if len(doc.Messages) != 1 || doc.Messages[0].MessageID != "bus-x-2" {
		t.Fatalf("messages = %+v, want only bus-x-2\n%s", doc.Messages, stdout.String())
	}
	if len(doc.Rejected) != 1 {
		t.Fatalf("rejected = %+v, want exactly bus-x-1\n%s", doc.Rejected, stdout.String())
	}
	rj := doc.Rejected[0]
	if rj.MessageID != "bus-x-1" || rj.From != "bus-x.alice-1" || rj.Reason != string(client.RejectedNotAddressedToReader) ||
		rj.Trust != client.TrustRejected || !strings.Contains(rj.Detail, "bus-x.agent-1") {
		t.Fatalf("rejected entry = %+v, want bus-x-1 not_addressed_to_reader, trust rejected, detail naming the reader", rj)
	}
	if !strings.Contains(stderr.String(), "not addressed to this reader bus-x.agent-1") || !strings.Contains(stderr.String(), "bus-x-1") {
		t.Fatalf("stderr has no warning for the misaddressed message:\n%s", stderr.String())
	}
}
