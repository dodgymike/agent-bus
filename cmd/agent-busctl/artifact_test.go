package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/client/artifact"
)

// artifactBus is a real agent-bus server subprocess with invites minted for
// it, started the way TestCLIEnrolEndToEnd starts one.
type artifactBus struct {
	url, fingerprint string
	invites          []string
	stderr           *syncBuffer
}

// startArtifactBus builds and starts the real server and mints n single-use
// invites while it is stopped (invite mint takes the data-dir lock).
func startArtifactBus(t *testing.T, n int) artifactBus {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not available on PATH")
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "agent-bus-test-server")
	build := exec.Command("go", "build", "-o", bin, "./cmd/agent-bus")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building ./cmd/agent-bus: %v\n%s", err, out)
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()
	dataDir := t.TempDir()

	prime := exec.Command(bin, "-listen", addr, "-data-dir", dataDir, "-log-level", "error")
	primeErr := &syncBuffer{}
	prime.Stderr = primeErr
	if err := prime.Start(); err != nil {
		t.Fatal(err)
	}
	pool, _ := waitForBusCertificate(t, dataDir, primeErr)
	waitForHealthz(t, "https://"+addr, pool, primeErr)
	_ = prime.Process.Signal(syscall.SIGTERM)
	if err := prime.Wait(); err != nil {
		t.Fatalf("priming server exited badly: %v\n%s", err, primeErr.String())
	}

	b := artifactBus{url: "https://" + addr, stderr: &syncBuffer{}}
	for i := 0; i < n; i++ {
		out, err := exec.Command(bin, "invite", "mint", "-data-dir", dataDir,
			"-bus-address", b.url, "-ttl", "1h", "-label", fmt.Sprintf("artifact e2e %d", i), "-json").Output()
		if err != nil {
			t.Fatalf("invite mint: %v\n%s", err, out)
		}
		p := filepath.Join(t.TempDir(), "invite.json")
		if err := os.WriteFile(p, out, 0o600); err != nil {
			t.Fatal(err)
		}
		b.invites = append(b.invites, p)
	}

	srv := exec.Command(bin, "-listen", addr, "-data-dir", dataDir, "-log-level", "error")
	srv.Stderr = b.stderr
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = srv.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = srv.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = srv.Process.Kill()
		}
	})
	pool, fp := waitForBusCertificate(t, dataDir, b.stderr)
	waitForHealthz(t, b.url, pool, b.stderr)
	b.fingerprint = fp
	return b
}

// artifactAgent is one enrolled identity, driven through run() exactly as an
// agent shelling out to agent-busctl would.
type artifactAgent struct {
	t   *testing.T
	dir string
	id  string
}

func (b artifactBus) enrol(t *testing.T, i int, name string) artifactAgent {
	t.Helper()
	a := artifactAgent{t: t, dir: t.TempDir()}
	code, out, errOut := a.run("--bus", b.url, "--bus-fingerprint", b.fingerprint,
		"enrol", "--name", name, "--invite-file", b.invites[i], "--json")
	if code != 0 {
		t.Fatalf("enrol %s: exit %d stdout=%s stderr=%s server=%s", name, code, out, errOut, b.stderr.String())
	}
	var r map[string]interface{}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("enrol output: %v %q", err, out)
	}
	a.id, _ = r["agent_id"].(string)
	if a.id == "" {
		t.Fatalf("enrol gave no agent_id: %s", out)
	}
	return a
}

// trust pins sender's messaging key in a's trust store the way a user does:
// the fingerprint comes from the sender's own `whoami --json` (the
// out-of-band channel in a test), and a runs `trust add` with it. Since
// SIGN-9 a recipient delivers only messages from a pinned sender.
func (a artifactAgent) trust(sender artifactAgent) {
	a.t.Helper()
	code, out, errOut := sender.run("whoami", "--json")
	if code != 0 {
		a.t.Fatalf("whoami %s: exit %d stdout=%s stderr=%s", sender.id, code, out, errOut)
	}
	var who struct {
		Fingerprint string `json:"messaging_key_fingerprint"`
	}
	if err := json.Unmarshal([]byte(out), &who); err != nil || who.Fingerprint == "" {
		a.t.Fatalf("whoami %s: no messaging key fingerprint (err %v): %s", sender.id, err, out)
	}
	code, out, errOut = a.run("trust", "add", sender.id, "--fingerprint", who.Fingerprint, "--json")
	if code != 0 {
		a.t.Fatalf("trust add %s: exit %d stdout=%s stderr=%s", sender.id, code, out, errOut)
	}
}

func (a artifactAgent) run(args ...string) (int, string, string) {
	var stdout, stderr bytes.Buffer
	full := append([]string{"--identity", a.dir, "--persist-session"}, args...)
	code := run(context.Background(), full, &stdout, &stderr, emptyEnv)
	return code, stdout.String(), stderr.String()
}

// runJSON runs a command with --json and decodes the single object.
func (a artifactAgent) runJSON(wantCode int, args ...string) map[string]interface{} {
	a.t.Helper()
	code, out, errOut := a.run(append(args, "--json")...)
	if code != wantCode {
		a.t.Fatalf("%v: exit %d, want %d\nstdout=%s\nstderr=%s", args, code, wantCode, out, errOut)
	}
	var r map[string]interface{}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		a.t.Fatalf("%v: stdout is not one JSON object: %v\n%s", args, err, out)
	}
	return r
}

func (a artifactAgent) sendArtifact(args ...string) string {
	a.t.Helper()
	r := a.runJSON(0, append([]string{"artifact", "send"}, args...)...)
	id, _ := r["message_id"].(string)
	if id == "" {
		a.t.Fatalf("artifact send returned no message_id: %v", r)
	}
	return id
}

// ackState is the sender's view of one message, through `ack-status`.
func (a artifactAgent) ackState(key string) (state, class string) {
	a.t.Helper()
	r := a.runJSON(0, "ack-status", key)
	rows, _ := r["rows"].([]interface{})
	if len(rows) != 1 {
		a.t.Fatalf("ack-status %s: want one row, got %v", key, r)
	}
	row := rows[0].(map[string]interface{})
	state, _ = row["state"].(string)
	class, _ = row["class"].(string)
	return state, class
}

// receive runs `artifact receive` and returns the result object.
func (a artifactAgent) receive(wantCode int, dir, cursor string, extra ...string) map[string]interface{} {
	a.t.Helper()
	args := []string{"artifact", "receive", "--dir", dir}
	if cursor != "" {
		args = append(args, "--cursor", cursor)
	}
	return a.runJSON(wantCode, append(args, extra...)...)
}

func receivedArtifacts(t *testing.T, r map[string]interface{}) []map[string]interface{} {
	t.Helper()
	raw, ok := r["artifacts"].([]interface{})
	if !ok {
		t.Fatalf("no artifacts array: %v", r)
	}
	out := make([]map[string]interface{}, len(raw))
	for i, x := range raw {
		out[i] = x.(map[string]interface{})
	}
	return out
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestCLIArtifactSendReceiveAck is ART-15's proof. Two agents enrolled on a
// real bus, driven only through agent-busctl:
//
//   - a file, a git patch and a git bundle are sent, received into a
//     directory with --verify-git, and the SENDER sees `delivered` through
//     ack-status for each;
//   - a message that is not an artifact is skipped and not acknowledged;
//   - a tampered digest is refused as undecodable, exit 12;
//   - a different file at the target name is refused by policy, exit 10, and
//     left untouched; so is a symlink to identical content;
//   - an identical file already at the target name (a run killed between the
//     write and the ack) is acknowledged delivered, exit 0;
//   - re-running over everything repeats every outcome as a duplicate.
func TestCLIArtifactSendReceiveAck(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available on PATH")
	}
	bus := startArtifactBus(t, 2)
	sender := bus.enrol(t, 0, "artsender")
	recv := bus.enrol(t, 1, "artrecv")
	recv.trust(sender)
	dest := t.TempDir()
	// t.TempDir() is 0777 minus the umask (0775 under umask 002), and
	// WriteFile refuses a group-writable destination (ART-21).
	if err := os.Chmod(dest, 0o700); err != nil {
		t.Fatal(err)
	}
	cursor := ""

	// ---- a file, a git patch and a git bundle: all delivered ------------
	content := []byte("hello artifact\n\x00binary\xff")
	src := filepath.Join(t.TempDir(), "notes.bin")
	if err := os.WriteFile(src, content, 0o644); err != nil {
		t.Fatal(err)
	}
	fileID := sender.sendArtifact("--to", recv.id, "--file", src, "--type", "application/octet-stream")

	repo := t.TempDir()
	gitT(t, repo, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "add", "a.txt")
	gitT(t, repo, "commit", "-q", "-m", "base")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, repo, "commit", "-q", "-am", "change")
	patchID := sender.sendArtifact("--to", recv.id, "--git-patch", "HEAD~1..HEAD", "--base", "HEAD~1", "--repo", repo, "--name", "change.patch")
	bundleID := sender.sendArtifact("--to", recv.id, "--git-bundle", "HEAD~1..main", "--repo", repo, "--name", "change.bundle")

	// A plain message between them: receive must leave it alone.
	code, out, errOut := sender.run("send", recv.id, "not an artifact", "--json")
	if code != 0 {
		t.Fatalf("plain send: exit %d %s %s", code, out, errOut)
	}
	var plain map[string]interface{}
	_ = json.Unmarshal([]byte(out), &plain)
	plainID, _ := plain["message_id"].(string)

	r := recv.receive(0, dest, cursor, "--verify-git", repo)
	arts := receivedArtifacts(t, r)
	if len(arts) != 3 {
		t.Fatalf("want 3 artifacts, got %d: %v", len(arts), r)
	}
	if skipped, _ := r["skipped"].(float64); skipped != 1 {
		t.Errorf("skipped = %v, want 1 (the plain message)", r["skipped"])
	}
	for _, a := range arts {
		if a["outcome"] != "delivered" || a["ack_accepted"] != true {
			t.Errorf("artifact %v: want delivered and accepted", a)
		}
	}
	got, err := os.ReadFile(filepath.Join(dest, "notes.bin"))
	if err != nil || !bytes.Equal(got, content) {
		t.Fatalf("notes.bin = %q, %v; want the sent bytes", got, err)
	}
	if fi, _ := os.Stat(filepath.Join(dest, "notes.bin")); fi.Mode().Perm() != artifact.FileMode {
		t.Errorf("notes.bin mode %v, want %v", fi.Mode().Perm(), artifact.FileMode)
	}
	for _, a := range arts[1:] {
		g, _ := a["git"].(map[string]interface{})
		if g == nil || g["ok"] != true {
			t.Errorf("artifact %v: want a passing git check", a["name"])
		}
	}
	for _, id := range []string{fileID, patchID, bundleID} {
		if state, _ := sender.ackState(id); state != client.AckDelivered {
			t.Errorf("sender sees %s for %s, want delivered", state, id)
		}
	}
	if state, _ := sender.ackState(plainID); state == client.AckDelivered || state == client.AckRefused {
		t.Errorf("the plain message was settled (%s); receive must not acknowledge it", state)
	}
	cursor, _ = r["cursor"].(string)
	if cursor == "" {
		t.Fatalf("receive printed no cursor: %v", r)
	}

	// ---- nothing new: exit 8 ---------------------------------------------
	recv.receive(client.ExitEmpty, dest, cursor)

	// ---- a failure on THIS side: not acked, stop, cursor not advanced ----
	// --verify-git names a directory that is not a repository, so the git
	// check cannot run. That says nothing about the artifact.
	stopID := sender.sendArtifact("--to", recv.id, "--git-patch", "HEAD~1..HEAD", "--base", "HEAD~1", "--repo", repo, "--name", "stop.patch")
	notRepo := t.TempDir()
	r = recv.receive(client.ExitUsage, dest, cursor, "--verify-git", notRepo)
	arts = receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "not_acknowledged" || arts[0]["exit_code"] != float64(client.ExitUsage) {
		t.Fatalf("stop path: %v", r)
	}
	if e, _ := arts[0]["error"].(string); !strings.Contains(e, "repository") {
		t.Errorf("stop path error %q does not name the repository problem", e)
	}
	if got, _ := r["cursor"].(string); got != cursor {
		t.Errorf("stop path moved the cursor from %q to %q; the message must be re-read", cursor, got)
	}
	if r["complete"] != false {
		t.Errorf("stop path reported complete: %v", r)
	}
	if _, err := os.Lstat(filepath.Join(dest, "stop.patch")); !os.IsNotExist(err) {
		t.Errorf("stop path wrote the file: %v", err)
	}
	if state, _ := sender.ackState(stopID); state == client.AckDelivered || state == client.AckRefused {
		t.Errorf("stop path settled the message (%s); nothing may be acknowledged", state)
	}
	// The re-run with a usable repository delivers it.
	r = recv.receive(0, dest, cursor, "--verify-git", repo)
	arts = receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "delivered" {
		t.Fatalf("re-run after stop: %v", r)
	}
	if state, _ := sender.ackState(stopID); state != client.AckDelivered {
		t.Errorf("sender sees %s after the re-run, want delivered", state)
	}
	cursor, _ = r["cursor"].(string)

	// ---- tampered digest: refused undecodable, exit 12 -------------------
	env, err := artifact.Encode("text/plain", "tampered.txt", []byte("good bytes"))
	if err != nil {
		t.Fatal(err)
	}
	copy(env[len(env)-4:], "evil")
	badBody := filepath.Join(t.TempDir(), "bad.env")
	if err := os.WriteFile(badBody, env, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = sender.run("send", recv.id, "--file", badBody, "--json")
	if code != 0 {
		t.Fatalf("tampered send: exit %d %s %s", code, out, errOut)
	}
	var tam map[string]interface{}
	_ = json.Unmarshal([]byte(out), &tam)
	tamID, _ := tam["message_id"].(string)
	r = recv.receive(client.ExitArtifactIntegrity, dest, cursor)
	arts = receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "refused" || arts[0]["class"] != client.AckClassRecipientRefusedUndecodable ||
		arts[0]["exit_code"] != float64(client.ExitArtifactIntegrity) {
		t.Fatalf("tampered: %v", r)
	}
	if e, _ := arts[0]["error"].(string); !strings.Contains(e, "sha256") {
		t.Errorf("tampered: error %q does not name the digest", e)
	}
	if _, err := os.Lstat(filepath.Join(dest, "tampered.txt")); !os.IsNotExist(err) {
		t.Errorf("a tampered artifact was written: %v", err)
	}
	if state, class := sender.ackState(tamID); state != client.AckRefused || class != client.AckClassRecipientRefusedUndecodable {
		t.Errorf("sender sees %s/%s for the tampered artifact", state, class)
	}
	cursor, _ = r["cursor"].(string)

	// ---- a different file at the name: refused policy, exit 10 -----------
	clash := filepath.Join(dest, "clash.txt")
	if err := os.WriteFile(clash, []byte("someone else's"), 0o600); err != nil {
		t.Fatal(err)
	}
	clashSrc := filepath.Join(t.TempDir(), "clash.txt")
	_ = os.WriteFile(clashSrc, []byte("the sender's"), 0o600)
	clashID := sender.sendArtifact("--to", recv.id, "--file", clashSrc)
	r = recv.receive(client.ExitArtifactExists, dest, cursor)
	arts = receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "refused" || arts[0]["class"] != client.AckClassRecipientRefusedPolicy ||
		arts[0]["exit_code"] != float64(client.ExitArtifactExists) {
		t.Fatalf("clash: %v", r)
	}
	if e, _ := arts[0]["error"].(string); !strings.Contains(e, "already exists") {
		t.Errorf("clash: error %q does not say the name exists", e)
	}
	if b, _ := os.ReadFile(clash); string(b) != "someone else's" {
		t.Errorf("the existing file was changed to %q", b)
	}
	if state, class := sender.ackState(clashID); state != client.AckRefused || class != client.AckClassRecipientRefusedPolicy {
		t.Errorf("sender sees %s/%s for the clash", state, class)
	}
	cursor, _ = r["cursor"].(string)

	// ---- a symlink to identical content: refused, exit 10 ----------------
	linkContent := []byte("linked content")
	outside := filepath.Join(t.TempDir(), "elsewhere.txt")
	_ = os.WriteFile(outside, linkContent, 0o600)
	if err := os.Symlink(outside, filepath.Join(dest, "link.txt")); err != nil {
		t.Fatal(err)
	}
	linkSrc := filepath.Join(t.TempDir(), "link.txt")
	_ = os.WriteFile(linkSrc, linkContent, 0o600)
	linkID := sender.sendArtifact("--to", recv.id, "--file", linkSrc)
	r = recv.receive(client.ExitArtifactExists, dest, cursor)
	arts = receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "refused" || arts[0]["already_present"] == true ||
		arts[0]["class"] != client.AckClassRecipientRefusedPolicy || arts[0]["exit_code"] != float64(client.ExitArtifactExists) {
		t.Fatalf("symlink: %v", r)
	}
	if e, _ := arts[0]["error"].(string); !strings.Contains(e, "already exists") {
		t.Errorf("symlink: error %q does not say the name exists", e)
	}
	if fi, err := os.Lstat(filepath.Join(dest, "link.txt")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was replaced: %v %v", fi, err)
	}
	if state, _ := sender.ackState(linkID); state != client.AckRefused {
		t.Errorf("sender sees %s for the symlink case, want refused", state)
	}
	cursor, _ = r["cursor"].(string)

	// ---- killed between write and ack: identical file, delivered ---------
	preContent := []byte("written before the crash")
	preSrc := filepath.Join(t.TempDir(), "pre.txt")
	_ = os.WriteFile(preSrc, preContent, 0o600)
	preID := sender.sendArtifact("--to", recv.id, "--file", preSrc)
	if err := os.WriteFile(filepath.Join(dest, "pre.txt"), preContent, 0o600); err != nil {
		t.Fatal(err)
	}
	r = recv.receive(0, dest, cursor)
	arts = receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "delivered" || arts[0]["already_present"] != true {
		t.Fatalf("pre-placed identical file: %v", r)
	}
	if state, _ := sender.ackState(preID); state != client.AckDelivered {
		t.Errorf("sender sees %s for the pre-placed file, want delivered", state)
	}

	// ---- re-run over everything: every outcome repeats as a duplicate ---
	r = recv.receive(client.ExitArtifactIntegrity, dest, "", "--verify-git", repo)
	arts = receivedArtifacts(t, r)
	if len(arts) != 8 {
		t.Fatalf("re-run: want 8 artifacts, got %d: %v", len(arts), r)
	}
	for _, a := range arts {
		if a["ack_duplicate"] != true {
			t.Errorf("re-run: %v was not answered as a duplicate", a)
		}
	}

	// The written file's digest is what the sender declared.
	sum := sha256.Sum256(content)
	if arts[0]["sha256"] != hex.EncodeToString(sum[:]) {
		t.Errorf("sha256 %v, want %x", arts[0]["sha256"], sum)
	}
	cursor, _ = r["cursor"].(string)

	// ---- a git check that runs and fails: refused policy, exit 14 --------
	// The same patch, checked against a repository it does not apply to: no
	// base commit there, and HEAD has different content.
	other := t.TempDir()
	gitT(t, other, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(other, "a.txt"), []byte("unrelated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitT(t, other, "add", "a.txt")
	gitT(t, other, "commit", "-q", "-m", "other")
	badID := sender.sendArtifact("--to", recv.id, "--git-patch", "HEAD~1..HEAD", "--base", "HEAD~1", "--repo", repo, "--name", "nope.patch")
	r = recv.receive(client.ExitArtifactGitVerify, dest, cursor, "--verify-git", other)
	arts = receivedArtifacts(t, r)
	if len(arts) != 1 || arts[0]["outcome"] != "refused" || arts[0]["class"] != client.AckClassRecipientRefusedPolicy ||
		arts[0]["exit_code"] != float64(client.ExitArtifactGitVerify) {
		t.Fatalf("git check failure: %v", r)
	}
	g, _ := arts[0]["git"].(map[string]interface{})
	if g == nil || g["ok"] != false || g["kind"] != "patch" {
		t.Errorf("git check failure: git report %v, want kind patch and ok false", g)
	}
	if _, err := os.Lstat(filepath.Join(dest, "nope.patch")); !os.IsNotExist(err) {
		t.Errorf("a patch that failed its git check was written: %v", err)
	}
	if state, class := sender.ackState(badID); state != client.AckRefused || class != client.AckClassRecipientRefusedPolicy {
		t.Errorf("sender sees %s/%s for the failed git check", state, class)
	}
}

// TestArtifactExitMapping pins one exit code per artifact sentinel, whichever
// function returned it (ART-15 request: ErrExists and ErrPublished must not
// share a code).
func TestArtifactExitMapping(t *testing.T) {
	cases := []struct {
		err  error
		want int
	}{
		{fmt.Errorf("x: %w", artifact.ErrExists), client.ExitArtifactExists},
		{fmt.Errorf("x: %w", artifact.ErrPublished), client.ExitArtifactPublished},
		{fmt.Errorf("x: %w", artifact.ErrDigestMismatch), client.ExitArtifactIntegrity},
		{fmt.Errorf("x: %w", artifact.ErrSizeMismatch), client.ExitArtifactIntegrity},
		{fmt.Errorf("x: %w", artifact.ErrTrailingBytes), client.ExitArtifactIntegrity},
		{fmt.Errorf("x: %w", artifact.ErrInvalidName), client.ExitArtifactUnsafeName},
	}
	for _, c := range cases {
		got, ok := artifactErrorExit(c.err)
		if !ok || got != c.want {
			t.Errorf("%v: exit %d (ok %t), want %d", c.err, got, ok, c.want)
		}
	}
	if _, ok := artifactErrorExit(artifact.ErrMalformed); ok {
		t.Errorf("ErrMalformed mapped through artifactErrorExit; the receive path classifies it")
	}
	if client.ExitArtifactExists == client.ExitArtifactPublished {
		t.Fatal("ErrExists and ErrPublished share an exit code")
	}
}

// TestArtifactSendLocalRefusals covers the failures that happen before any
// bus call, so no server is needed.
func TestArtifactSendLocalRefusals(t *testing.T) {
	dir := t.TempDir()
	small := filepath.Join(dir, "ok.txt")
	_ = os.WriteFile(small, []byte("x"), 0o600)
	big := filepath.Join(dir, "big.bin")
	_ = os.WriteFile(big, make([]byte, artifact.MaxContentBytes+1), 0o600)
	to := "bus-abc.agent-1"

	cases := []struct {
		name string
		args []string
		want int
		in   string // a substring the failure must contain
	}{
		{"unsafe name", []string{"--to", to, "--file", small, "--name", ".hidden"}, client.ExitArtifactUnsafeName, "invalid filename"},
		{"no recipient", []string{"--file", small}, client.ExitUsage, "no recipient"},
		{"two recipients", []string{"--to", to, "--to", to, "--file", small}, client.ExitUsage, "exactly one recipient"},
		{"no source", []string{"--to", to}, client.ExitUsage, "exactly one of"},
		{"two sources", []string{"--to", to, "--file", small, "--git-patch", "HEAD"}, client.ExitUsage, "exactly one of"},
		{"too large", []string{"--to", to, "--file", big}, client.ExitUsage, "at most"},
		{"bad type", []string{"--to", to, "--file", small, "--type", "Text/Plain"}, client.ExitUsage, "media type"},
		{"type on git", []string{"--to", to, "--git-patch", "HEAD", "--type", "text/plain"}, client.ExitUsage, "--type applies only"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			args := append([]string{"--identity", t.TempDir(), "artifact", "send", "--json"}, c.args...)
			code := run(context.Background(), args, &stdout, &stderr, emptyEnv)
			if code != c.want {
				t.Fatalf("exit %d, want %d; stdout=%s stderr=%s", code, c.want, stdout.String(), stderr.String())
			}
			var p client.ErrorPayload
			if err := json.Unmarshal(stdout.Bytes(), &p); err != nil {
				t.Fatalf("stdout is not one failure object: %v %q", err, stdout.String())
			}
			if p.OK || p.ExitCode != c.want || !strings.Contains(p.Error, c.in) {
				t.Errorf("failure object %+v: want exit_code %d and %q in error", p, c.want, c.in)
			}
		})
	}
}
