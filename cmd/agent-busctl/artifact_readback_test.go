package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/client/artifact"
)

// TestArtifactReceiveReadBackIntegrityFailure is ART-25's proof. ART-15
// reviewer (2026-10-01, task b88c1c59, final kind=response) flagged one
// residual advisory: "the R1 read-back-mismatch branch is untested by
// injection" — artifact_receive.go's handle() routes a WriteFile size or
// digest mismatch (fs.go's post-write re-read, verifyFile) to notAcked with
// client.ExitArtifactIntegrity, but nothing had ever forced that branch; it
// was only read.
//
// The real failure needs a disk fault between WriteFile's own fsync and its
// own re-read (fs.go:192-197), which client/artifact (ART-21/22, a different
// task) owns and this task may not touch. The seam is artifactWriteFile
// (artifact_receive.go), a package-level var holding the function handle()
// calls instead of artifact.WriteFile directly. Swapping it to return
// exactly what WriteFile returns on that branch — path "", an error wrapping
// artifact.ErrDigestMismatch, nothing published — drives the SAME
// artifact_receive.go code (the `default:` case in handle(), feeding
// artifactErrorExit) that a real read-back failure would reach, without
// changing client/artifact.
//
// Asserts: the artifact is not_acknowledged at exit 12
// (client.ExitArtifactIntegrity); nothing is written to dest; the sender's
// ack-status stays unsettled (neither delivered nor refused); the printed
// cursor is the cursor receive was given, not advanced past the message; and
// a later run with the fault removed delivers the same message normally.
func TestArtifactReceiveReadBackIntegrityFailure(t *testing.T) {
	bus := startArtifactBus(t, 2)
	sender := bus.enrol(t, 0, "art25sender")
	recv := bus.enrol(t, 1, "art25recv")
	recv.trust(sender)
	dest := t.TempDir()
	// t.TempDir() is 0777 minus the umask (0775 under umask 002), and
	// WriteFile refuses a group-writable destination (ART-21).
	if err := os.Chmod(dest, 0o700); err != nil {
		t.Fatal(err)
	}

	content := []byte("read-back failure payload\n")
	src := filepath.Join(t.TempDir(), "payload.bin")
	if err := os.WriteFile(src, content, 0o644); err != nil {
		t.Fatal(err)
	}
	msgID := sender.sendArtifact("--to", recv.id, "--file", src, "--type", "application/octet-stream")

	real := artifactWriteFile
	injected := false
	artifactWriteFile = func(dir, name string, data []byte, wantSize int64, wantSHA256 [sha256.Size]byte) (string, error) {
		injected = true
		// WriteFile's own contract on this branch (fs.go verifyFile failing
		// after the temp file was written and fsynced): nothing published,
		// path "", an error wrapping the integrity sentinel — exactly the
		// sentinel artifactErrorExit (artifact.go) maps to
		// client.ExitArtifactIntegrity, so this exercises the real mapping,
		// not a hand-picked exit code.
		return "", fmt.Errorf("artifact: injected read-back failure (ART-25): %w: got %x, expected %x",
			artifact.ErrDigestMismatch, sha256.Sum256(nil), wantSHA256)
	}
	t.Cleanup(func() { artifactWriteFile = real })

	startCursor := ""
	r := recv.receive(client.ExitArtifactIntegrity, dest, startCursor)
	if !injected {
		t.Fatal("the injected artifactWriteFile hook was never called")
	}
	arts := receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "not_acknowledged" || arts[0]["exit_code"] != float64(client.ExitArtifactIntegrity) {
		t.Fatalf("read-back failure: %v", r)
	}
	if e, _ := arts[0]["error"].(string); !strings.Contains(e, "injected read-back failure") {
		t.Errorf("read-back failure: error %q does not name the injected cause", e)
	}
	if got, _ := r["cursor"].(string); got != startCursor {
		t.Errorf("read-back failure moved the cursor from %q to %q; must stop before the message", startCursor, got)
	}
	if r["complete"] != false {
		t.Errorf("read-back failure reported complete: %v", r)
	}
	if _, err := os.Lstat(filepath.Join(dest, "payload.bin")); !os.IsNotExist(err) {
		t.Errorf("read-back failure published a file: %v", err)
	}
	if state, _ := sender.ackState(msgID); state == client.AckDelivered || state == client.AckRefused {
		t.Errorf("read-back failure settled the message (%s); nothing may be acknowledged", state)
	}

	// Remove the fault: a re-run with the real WriteFile delivers normally.
	artifactWriteFile = real
	r = recv.receive(0, dest, startCursor)
	arts = receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "delivered" {
		t.Fatalf("re-run after removing the fault: %v", r)
	}
	if state, _ := sender.ackState(msgID); state != client.AckDelivered {
		t.Errorf("sender sees %s after the re-run, want delivered", state)
	}
	got, err := os.ReadFile(filepath.Join(dest, "payload.bin"))
	if err != nil || string(got) != string(content) {
		t.Fatalf("payload.bin = %q, %v; want the sent bytes", got, err)
	}
}
