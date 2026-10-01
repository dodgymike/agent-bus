package e2e

// ART-18 — Phase-1 acceptance for INLINE artifacts (ART-1 Q1 ruling: inline
// now, chunked later). Everything below is driven through the COMPILED
// agent-busctl (`artifact send`, `artifact receive`, `send`, `ack-status`)
// against real buses started by scripts/bus-serve.sh, on the same three-bus
// fixture as TestThreeBusEndToEndAckNack (setup() in threebus_ack_test.go).
// There are no HTTP calls here (invariant 7).
//
// WHAT THIS DOES NOT ASSERT: message signatures. Recipients cannot verify
// signatures yet (SIGN task 37d8fd74), so "delivered" here means received,
// size- and sha256-checked, and durable on disk — not "provably from the
// named sender". Do not read a pass of this test as a signature check.
//
// Single-bus cases use two agents on bus C (f.local -> f.recipient). Three-bus
// cases use f.sender on bus A -> f.recipient on bus C, relayed through B.
//
// RELAY BODY LIMIT. A relayed body is bounded by store.MaxBodyBytes (64 KiB),
// enforced again by relay.ValidateRelayedMessage, and the encoded relay
// envelope by relay.MaxRelayBytes (256 KiB, sized to carry a maximum body
// base64-expanded). An inline artifact is at most 64512 content bytes plus a
// header of at most 1024, so it fits. The three-bus delivery below sends the
// MAXIMUM content size, with every byte value present, and compares the
// written file byte for byte: a relay that truncated or re-encoded the body
// would fail the recipient's sha256 check (refused, exit 12) or the byte
// comparison here.
//
// No -short guard, for the reason stated on TestThreeBusEndToEndAckNack.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// maxInlineContent is artifact.MaxContentBytes, restated as a literal so this
// harness does not validate the limit with the constant under test.
const maxInlineContent = 64512

type artifactSendDoc struct {
	OK        bool   `json:"ok"`
	MessageID string `json:"message_id"`
	ExitCode  int    `json:"exit_code"`
	Error     string `json:"error"`
	Artifact  struct {
		Source    string `json:"source"`
		Name      string `json:"name"`
		MediaType string `json:"media_type"`
		Size      int    `json:"size"`
		SHA256    string `json:"sha256"`
	} `json:"artifact"`
}

type artifactGitDoc struct {
	Kind                 string   `json:"kind"`
	OK                   bool     `json:"ok"`
	BaseCommit           string   `json:"base_commit"`
	BasePresent          bool     `json:"base_present"`
	MissingPrerequisites []string `json:"missing_prerequisites"`
}

type artifactEntryDoc struct {
	CorrelationKey string          `json:"correlation_key"`
	MessageID      string          `json:"message_id"`
	From           string          `json:"from"`
	Name           string          `json:"name"`
	MediaType      string          `json:"media_type"`
	Size           int             `json:"size"`
	SHA256         string          `json:"sha256"`
	Outcome        string          `json:"outcome"`
	Class          string          `json:"class"`
	Path           string          `json:"path"`
	AckAccepted    bool            `json:"ack_accepted"`
	AckState       string          `json:"ack_state"`
	ExitCode       int             `json:"exit_code"`
	Error          string          `json:"error"`
	Git            *artifactGitDoc `json:"git"`
}

type artifactReceiveDoc struct {
	Dir       string             `json:"dir"`
	Cursor    string             `json:"cursor"`
	Complete  bool               `json:"complete"`
	Skipped   int                `json:"skipped"`
	ExitCode  int                `json:"exit_code"`
	Error     string             `json:"error"`
	Artifacts []artifactEntryDoc `json:"artifacts"`
}

// artifactRecipient carries the recipient's receive position. Every receive
// resumes from the cursor the previous one printed, so each call handles the
// one new artifact and never re-acks an earlier one.
type artifactRecipient struct {
	who    agent
	cursor string
}

// ctlPaced is ctlRun plus a bounded retry of ONE failure: a 429 from the bus's
// per-source limiter on the credential routes, met while the CLI was still
// establishing its session.
//
// Why it is needed: every agent-busctl invocation runs session begin and
// session complete, and those routes share a per-source token bucket with a
// burst of 60 and a refill of 5/s (cmd/agent-bus/main.go,
// defaultAuthRateLimitBurst / defaultAuthRateLimitPerSecond). This test makes
// more invocations against bus C, from one loopback source, than that burst
// allows. The bus answers 429 and the CLI exits 6 with "retry in a few
// seconds"; that is the documented behaviour, and retrying is what an agent is
// told to do.
//
// Why the retry is safe: the match requires status 429 AND an error that
// starts with "session ", so it fires only when the bus never accepted the
// command's main request: either the initial handshake was throttled, or the
// one re-handshake client/session.go's authorizedRequest makes after a 401/403
// was throttled, and that 401/403 means the main request was not applied. Any
// other failure is returned unchanged.
func (f *fixture) ctlPaced(t *testing.T, who agent, args ...string) runResult {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		res := f.ctlRun(t, who, args...)
		if res.code != 6 || time.Now().After(deadline) {
			return res
		}
		var e struct {
			Status int    `json:"status"`
			Error  string `json:"error"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &e) != nil ||
			e.Status != 429 || !strings.HasPrefix(e.Error, "session ") {
			return res
		}
		t.Logf("bus throttled session setup for %s (429: %s); retrying in 1s", who.id, e.Error)
		time.Sleep(time.Second)
	}
}

// ackStatusPaced is the shared ackStatus helper, run through ctlPaced.
func (f *fixture) ackStatusPaced(t *testing.T, who agent, key string) (runResult, ackStatusDoc) {
	t.Helper()
	res := f.ctlPaced(t, who, "--json", "ack-status", key)
	var doc ackStatusDoc
	if strings.TrimSpace(res.stdout) != "" {
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &doc); err != nil {
			t.Fatalf("ack-status %s printed undecodable JSON: %v\nstdout:\n%s", key, err, res.stdout)
		}
	}
	return res, doc
}

// artifactSend runs `artifact send --json` and returns the result, exit code
// and decoded document. It does not fail on a non-zero exit: several cases
// assert the code.
func (f *fixture) artifactSend(t *testing.T, from agent, args ...string) (runResult, artifactSendDoc) {
	t.Helper()
	full := append([]string{"--json", "artifact", "send"}, args...)
	res := f.ctlPaced(t, from, full...)
	var doc artifactSendDoc
	if s := strings.TrimSpace(res.stdout); s != "" {
		if err := json.Unmarshal([]byte(s), &doc); err != nil {
			t.Fatalf("artifact send printed undecodable JSON: %v\nstdout:\n%s\nstderr:\n%s", err, res.stdout, res.stderr)
		}
	}
	return res, doc
}

func (f *fixture) mustArtifactSend(t *testing.T, from agent, args ...string) artifactSendDoc {
	t.Helper()
	res, doc := f.artifactSend(t, from, args...)
	if res.code != 0 || !doc.OK || doc.MessageID == "" {
		t.Fatalf("artifact send %v: exit %d, doc %+v\nstdout:\n%s\nstderr:\n%s",
			args, res.code, doc, res.stdout, res.stderr)
	}
	return doc
}

// receiveOne runs `artifact receive --count 1` from the recipient's cursor
// until exactly one artifact is handled, and returns it with the run's exit
// code. Exit 8 (nothing pending yet) is retried until a 60s deadline; a relayed
// artifact can take a moment to arrive.
func (f *fixture) receiveOne(t *testing.T, r *artifactRecipient, dir string, extra ...string) (artifactEntryDoc, artifactReceiveDoc, runResult) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		args := []string{"--json", "artifact", "receive", "--dir", dir, "--count", "1", "--wait", "5s"}
		if r.cursor != "" {
			args = append(args, "--cursor", r.cursor)
		}
		args = append(args, extra...)
		res := f.ctlPaced(t, r.who, args...)
		var doc artifactReceiveDoc
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &doc); err != nil {
			t.Fatalf("artifact receive printed undecodable JSON (exit %d): %v\nstdout:\n%s\nstderr:\n%s",
				res.code, err, res.stdout, res.stderr)
		}
		if doc.Cursor != "" {
			r.cursor = doc.Cursor
		}
		switch {
		case len(doc.Artifacts) == 1:
			if doc.ExitCode != res.code {
				t.Fatalf("artifact receive: process exit %d but the document says exit_code %d: %+v", res.code, doc.ExitCode, doc)
			}
			return doc.Artifacts[0], doc, res
		case len(doc.Artifacts) > 1:
			t.Fatalf("artifact receive --count 1 handled %d artifacts: %+v", len(doc.Artifacts), doc)
		case res.code != 8:
			t.Fatalf("artifact receive handled no artifact and exited %d (want 8 = nothing pending)\nstdout:\n%s\nstderr:\n%s",
				res.code, res.stdout, res.stderr)
		}
		if time.Now().After(deadline) {
			t.Fatalf("DELIVERY GATE FAILED: no artifact reached %s within 60s (last cursor %q)", r.who.id, r.cursor)
		}
	}
}

// senderSees polls ack-status as the SENDER until the row is terminal, and
// asserts the state and class. The ack is synchronous end to end (ACK-5), so
// the first read should already be terminal; the poll only absorbs scheduling.
func (f *fixture) senderSees(t *testing.T, sender agent, key, wantState, wantClass, wantRecipient string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		res, doc := f.ackStatusPaced(t, sender, key)
		if res.code != 0 {
			t.Fatalf("ack-status %s as the sender exited %d\nstdout:\n%s\nstderr:\n%s", key, res.code, res.stdout, res.stderr)
		}
		row := soleRow(t, "sender ack-status "+key, doc)
		if row.State == "accepted" && time.Now().Before(deadline) {
			time.Sleep(250 * time.Millisecond)
			continue
		}
		if row.State != wantState || row.Class != wantClass {
			t.Fatalf("the sender sees %s as state=%q class=%q; want state=%q class=%q (row %+v)",
				key, row.State, row.Class, wantState, wantClass, row)
		}
		if row.Recipient != wantRecipient {
			t.Fatalf("ack-status recipient %q, want the fully-qualified %q (invariant 2)", row.Recipient, wantRecipient)
		}
		if row.SettledAt == "" {
			t.Fatalf("terminal row for %s carries no settled_at: %+v", key, row)
		}
		return
	}
}

func writeFile(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// assertWritten checks the receive entry says delivered, and that the file on
// disk is byte-identical to what was sent.
func assertWritten(t *testing.T, e artifactEntryDoc, dir, name string, want []byte) {
	t.Helper()
	if e.Outcome != "delivered" || e.ExitCode != 0 || !e.AckAccepted || e.AckState != "delivered" {
		t.Fatalf("artifact %s was not delivered: %+v", name, e)
	}
	path := filepath.Join(dir, name)
	if e.Path != path {
		t.Fatalf("artifact written to %q, want %q", e.Path, path)
	}
	got := readFile(t, path)
	if !bytes.Equal(got, want) {
		t.Fatalf("written %s differs from the sent bytes: got %d bytes sha256 %s, want %d bytes sha256 %s",
			name, len(got), sha256Hex(got), len(want), sha256Hex(want))
	}
	if e.SHA256 != sha256Hex(want) || e.Size != len(want) {
		t.Fatalf("receive reported size %d sha256 %s, want %d %s", e.Size, e.SHA256, len(want), sha256Hex(want))
	}
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%s is mode %v, want a regular 0600 file", path, fi.Mode())
	}
}

// assertDirHolds checks dir holds exactly names: nothing else was written and
// no temp file was left behind.
func assertDirHolds(t *testing.T, dir string, names ...string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	var got []string
	for _, e := range ents {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(names, ",") {
		t.Fatalf("%s holds %v, want exactly %v", dir, got, names)
	}
}

// envelope builds a v1 envelope header line by hand, independently of
// client/artifact, so a raw `agent-busctl send --file` can carry a crafted
// one. Format: PROTOCOL.md section 15.
func envelope(mediaType, name string, size int, digestHex string) string {
	return fmt.Sprintf("agent-bus-artifact v=1 enc=none type=%s name=%s size=%d sha256=%s\n",
		mediaType, name, size, digestHex)
}

// git runs git in dir with a fixed identity and no user/system config.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=e2e", "GIT_AUTHOR_EMAIL=e2e@example.invalid",
		"GIT_COMMITTER_NAME=e2e", "GIT_COMMITTER_EMAIL=e2e@example.invalid")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestArtifactInlineSingleAndThreeBusAcceptance is ART-18's proof.
func TestArtifactInlineSingleAndThreeBusAcceptance(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		// Fail, never skip: a skipped acceptance test is scored VACUOUS.
		t.Fatalf("BLOCKED: git is not on PATH; the git adapter cases need it: %v", err)
	}
	f := setup(t)
	work := t.TempDir()
	recv := &artifactRecipient{who: f.recipient}

	// Each case gets its own destination directory so assertDirHolds can
	// check the whole directory.
	newDir := func(name string) string {
		d := filepath.Join(work, "recv-"+name)
		mustMkdir(t, d)
		return d
	}

	// -------------------------------------------------------------------
	// SINGLE BUS (C): f.local -> f.recipient
	// -------------------------------------------------------------------

	t.Run("single_bus_file_round_trip_delivered", func(t *testing.T) {
		content := []byte("ART-18 single-bus file\nline two\n")
		src := filepath.Join(work, "notes.txt")
		writeFile(t, src, content)
		sent := f.mustArtifactSend(t, f.local, "--to", f.recipient.id, "--file", src, "--type", "text/plain")
		assertMessageIDShape(t, "artifact message id", sent.MessageID, f.c.busID)
		if sent.Artifact.Source != "file" || sent.Artifact.Name != "notes.txt" || sent.Artifact.MediaType != "text/plain" ||
			sent.Artifact.Size != len(content) || sent.Artifact.SHA256 != sha256Hex(content) {
			t.Fatalf("artifact send metadata %+v does not describe the file sent", sent.Artifact)
		}

		// Before the recipient acts the sender's row is accepted, not delivered.
		_, before := f.ackStatusPaced(t, f.local, sent.MessageID)
		if row := soleRow(t, "sender before receive", before); row.State != "accepted" {
			t.Fatalf("before receive the sender's row is %q, want accepted", row.State)
		}

		dir := newDir("file")
		e, _, _ := f.receiveOne(t, recv, dir)
		if e.CorrelationKey != sent.MessageID || e.From != f.local.id {
			t.Fatalf("received correlation_key %q from %q, want %q from %q", e.CorrelationKey, e.From, sent.MessageID, f.local.id)
		}
		assertWritten(t, e, dir, "notes.txt", content)
		assertDirHolds(t, dir, "notes.txt")
		f.senderSees(t, f.local, sent.MessageID, "delivered", "", f.recipient.id)
	})

	// A source repository with a base commit and one change on top, and a
	// verify repository cloned from it and reset to the base: the patch
	// applies there and the bundle's prerequisite is present.
	srcRepo := filepath.Join(work, "src-repo")
	verifyRepo := filepath.Join(work, "verify-repo")
	mustMkdir(t, srcRepo)
	gitIn(t, srcRepo, "init", "-q")
	writeFile(t, filepath.Join(srcRepo, "README"), []byte("base\n"))
	gitIn(t, srcRepo, "add", "README")
	gitIn(t, srcRepo, "commit", "-q", "-m", "base")
	base := gitIn(t, srcRepo, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(srcRepo, "README"), []byte("base\nchange from ART-18\n"))
	gitIn(t, srcRepo, "commit", "-q", "-a", "-m", "change")
	gitIn(t, work, "clone", "-q", srcRepo, verifyRepo)
	gitIn(t, verifyRepo, "reset", "-q", "--hard", base)
	// repoState is what a check-only git verification must leave unchanged:
	// HEAD, every ref, the object count and the working tree.
	repoState := func(repo string) string {
		return strings.Join([]string{
			gitIn(t, repo, "rev-parse", "HEAD"),
			gitIn(t, repo, "for-each-ref"),
			gitIn(t, repo, "count-objects", "-v"),
			gitIn(t, repo, "status", "--porcelain"),
		}, "\n--\n")
	}
	verifyBefore := repoState(verifyRepo)
	assertVerifyRepoUntouched := func(t *testing.T) {
		t.Helper()
		if after := repoState(verifyRepo); after != verifyBefore {
			t.Fatalf("the verify repository changed; the git check must not apply, fetch or unbundle anything\nbefore:\n%s\nafter:\n%s",
				verifyBefore, after)
		}
	}

	t.Run("single_bus_git_patch_round_trip_verified", func(t *testing.T) {
		sent := f.mustArtifactSend(t, f.local, "--to", f.recipient.id,
			"--git-patch", "HEAD~1..HEAD", "--base", base, "--repo", srcRepo)
		if sent.Artifact.Source != "git-patch" || sent.Artifact.MediaType != "text/x-patch" || sent.Artifact.Name != "changes.patch" {
			t.Fatalf("git patch send metadata: %+v", sent.Artifact)
		}
		dir := newDir("patch")
		e, _, _ := f.receiveOne(t, recv, dir, "--verify-git", verifyRepo)
		if e.Git == nil || e.Git.Kind != "patch" || !e.Git.OK || e.Git.BaseCommit != base || !e.Git.BasePresent {
			t.Fatalf("git patch check: %+v", e.Git)
		}
		written := readFile(t, filepath.Join(dir, "changes.patch"))
		if sha256Hex(written) != sent.Artifact.SHA256 || len(written) != sent.Artifact.Size {
			t.Fatalf("written patch does not match what was sent")
		}
		assertWritten(t, e, dir, "changes.patch", written)
		if !bytes.Contains(written, []byte("+change from ART-18")) || !bytes.Contains(written, []byte("base-commit: "+base)) {
			t.Fatalf("written patch is not the expected format-patch output:\n%s", written)
		}
		// The verify repository was only checked, never applied to.
		if head := gitIn(t, verifyRepo, "rev-parse", "HEAD"); head != base {
			t.Fatalf("verify repo HEAD moved to %s; the git check must not apply anything", head)
		}
		assertVerifyRepoUntouched(t)
		f.senderSees(t, f.local, sent.MessageID, "delivered", "", f.recipient.id)
	})

	t.Run("single_bus_git_bundle_round_trip_verified", func(t *testing.T) {
		sent := f.mustArtifactSend(t, f.local, "--to", f.recipient.id,
			"--git-bundle", "HEAD~1..HEAD", "--repo", srcRepo)
		if sent.Artifact.Source != "git-bundle" || sent.Artifact.MediaType != "application/x-git-bundle" {
			t.Fatalf("git bundle send metadata: %+v", sent.Artifact)
		}
		dir := newDir("bundle")
		e, _, _ := f.receiveOne(t, recv, dir, "--verify-git", verifyRepo)
		if e.Git == nil || e.Git.Kind != "bundle" || !e.Git.OK || len(e.Git.MissingPrerequisites) != 0 {
			t.Fatalf("git bundle check: %+v", e.Git)
		}
		written := readFile(t, filepath.Join(dir, "changes.bundle"))
		if sha256Hex(written) != sent.Artifact.SHA256 {
			t.Fatalf("written bundle does not match what was sent")
		}
		assertWritten(t, e, dir, "changes.bundle", written)
		// Independent check: git itself accepts the written bundle against
		// the verify repository.
		gitIn(t, verifyRepo, "bundle", "verify", filepath.Join(dir, "changes.bundle"))
		assertVerifyRepoUntouched(t)
		f.senderSees(t, f.local, sent.MessageID, "delivered", "", f.recipient.id)
	})

	t.Run("oversize_refused_locally_at_send", func(t *testing.T) {
		big := filepath.Join(work, "big.bin")
		writeFile(t, big, bytes.Repeat([]byte{'x'}, maxInlineContent+1))
		res, doc := f.artifactSend(t, f.local, "--to", f.recipient.id, "--file", big)
		// Exit 2 (bad usage): the artifact exit-code table's row for a file
		// the command cannot send. Nothing reaches the bus.
		if res.code != 2 || doc.OK || doc.ExitCode != 2 || doc.MessageID != "" {
			t.Fatalf("oversize send: exit %d doc %+v, want exit 2 and no message\nstdout:\n%s\nstderr:\n%s",
				res.code, doc, res.stdout, res.stderr)
		}
		if !strings.Contains(doc.Error, fmt.Sprint(maxInlineContent)) {
			t.Fatalf("oversize refusal does not name the %d-byte limit: %q", maxInlineContent, doc.Error)
		}
		// Nothing was sent: the recipient has no artifact pending.
		res2 := f.ctlPaced(t, f.recipient, "--json", "artifact", "receive", "--dir", newDir("oversize"), "--cursor", recv.cursor)
		if res2.code != 8 {
			t.Fatalf("after a refused oversize send, receive exited %d (want 8 = nothing pending)\n%s", res2.code, res2.stdout)
		}
	})

	t.Run("unsafe_filename_refused_at_send", func(t *testing.T) {
		src := filepath.Join(work, "ok.txt")
		writeFile(t, src, []byte("x"))
		for _, name := range []string{"../escape", ".hidden", "a b", "dir/file"} {
			res, doc := f.artifactSend(t, f.local, "--to", f.recipient.id, "--file", src, "--name", name)
			if res.code != 13 || doc.ExitCode != 13 || doc.OK || doc.MessageID != "" {
				t.Fatalf("send with --name %q: exit %d doc %+v, want exit 13 and no message", name, res.code, doc)
			}
			if !strings.Contains(doc.Error, "invalid filename") {
				t.Fatalf("send with --name %q refused for the wrong reason (want the filename rule): %q", name, doc.Error)
			}
		}
	})

	t.Run("integrity_failure_refused_undecodable_and_visible_to_sender", func(t *testing.T) {
		// A canonical header whose sha256 is for DIFFERENT content of the
		// same length, sent as a raw DM. The envelope decodes structurally
		// and fails the digest check.
		good := []byte("the real content")
		tampered := []byte("the fake content")
		raw := envelope("text/plain", "tampered.txt", len(tampered), sha256Hex(good)) + string(tampered)
		rawPath := filepath.Join(work, "tampered.env")
		writeFile(t, rawPath, []byte(raw))
		msgID := f.rawSend(t, f.local, f.recipient.id, rawPath, "art-18-tampered-v1")

		dir := newDir("tampered")
		e, _, res := f.receiveOne(t, recv, dir)
		if e.CorrelationKey != msgID || e.Outcome != "refused" || e.Class != "recipient_refused_undecodable" ||
			e.ExitCode != 12 || !e.AckAccepted || e.AckState != "refused" || res.code != 12 {
			t.Fatalf("tampered envelope: exit %d entry %+v, want refused/recipient_refused_undecodable, exit 12", res.code, e)
		}
		if !strings.Contains(e.Error, "sha256") {
			t.Fatalf("tampered envelope refused for the wrong reason (want a sha256 mismatch): %q", e.Error)
		}
		assertDirHolds(t, dir) // nothing written, no temp file left
		f.senderSees(t, f.local, msgID, "refused", "recipient_refused_undecodable", f.recipient.id)
	})

	t.Run("unsafe_filename_in_envelope_refused_by_recipient", func(t *testing.T) {
		// The sender's CLI refuses this name, so a crafted envelope is the
		// only way to put one on the wire. The recipient must refuse it as
		// policy and write nothing.
		for i, name := range []string{".bashrc", "../escaped", "sub/escaped"} {
			content := []byte("hidden")
			raw := envelope("text/plain", name, len(content), sha256Hex(content)) + string(content)
			rawPath := filepath.Join(work, fmt.Sprintf("unsafe-%d.env", i))
			writeFile(t, rawPath, []byte(raw))
			msgID := f.rawSend(t, f.local, f.recipient.id, rawPath, fmt.Sprintf("art-18-unsafe-name-%d-v1", i))

			dir := newDir(fmt.Sprintf("unsafe-%d", i))
			e, _, res := f.receiveOne(t, recv, dir)
			if e.CorrelationKey != msgID || e.Outcome != "refused" || e.Class != "recipient_refused_policy" ||
				e.ExitCode != 13 || res.code != 13 {
				t.Fatalf("envelope named %q: exit %d entry %+v, want refused/recipient_refused_policy, exit 13", name, res.code, e)
			}
			assertDirHolds(t, dir)
			for _, outside := range []string{filepath.Join(work, ".bashrc"), filepath.Join(work, "escaped")} {
				if _, err := os.Lstat(outside); !os.IsNotExist(err) {
					t.Fatalf("%s appeared outside the destination after the envelope named %q: %v", outside, name, err)
				}
			}
			f.senderSees(t, f.local, msgID, "refused", "recipient_refused_policy", f.recipient.id)
		}
	})

	t.Run("existing_file_refused_and_left_untouched", func(t *testing.T) {
		dir := newDir("exists")
		existing := []byte("the recipient's own file\n")
		writeFile(t, filepath.Join(dir, "report.txt"), existing)

		src := filepath.Join(work, "report.txt")
		writeFile(t, src, []byte("sender's different report\n"))
		sent := f.mustArtifactSend(t, f.local, "--to", f.recipient.id, "--file", src)

		e, _, res := f.receiveOne(t, recv, dir)
		if e.CorrelationKey != sent.MessageID || e.Outcome != "refused" || e.Class != "recipient_refused_policy" ||
			e.ExitCode != 10 || res.code != 10 {
			t.Fatalf("existing-file collision: exit %d entry %+v, want refused/recipient_refused_policy, exit 10", res.code, e)
		}
		if got := readFile(t, filepath.Join(dir, "report.txt")); !bytes.Equal(got, existing) {
			t.Fatalf("the existing file was modified: %q", got)
		}
		assertDirHolds(t, dir, "report.txt")
		f.senderSees(t, f.local, sent.MessageID, "refused", "recipient_refused_policy", f.recipient.id)
	})

	t.Run("symlink_at_target_refused_and_not_followed", func(t *testing.T) {
		dir := newDir("symlink")
		victim := filepath.Join(work, "symlink-victim.txt")
		victimBytes := []byte("must not be overwritten\n")
		writeFile(t, victim, victimBytes)
		if err := os.Symlink(victim, filepath.Join(dir, "linked.txt")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		src := filepath.Join(work, "linked.txt")
		writeFile(t, src, []byte("sender content\n"))
		sent := f.mustArtifactSend(t, f.local, "--to", f.recipient.id, "--file", src)

		e, _, res := f.receiveOne(t, recv, dir)
		if e.CorrelationKey != sent.MessageID || e.Outcome != "refused" || e.Class != "recipient_refused_policy" ||
			e.ExitCode != 10 || res.code != 10 {
			t.Fatalf("symlink at target: exit %d entry %+v, want refused/recipient_refused_policy, exit 10", res.code, e)
		}
		if got := readFile(t, victim); !bytes.Equal(got, victimBytes) {
			t.Fatalf("the symlink target was written through: %q", got)
		}
		if fi, err := os.Lstat(filepath.Join(dir, "linked.txt")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("the symlink at the target name was replaced: %v %v", fi, err)
		}
		assertDirHolds(t, dir, "linked.txt")
		f.senderSees(t, f.local, sent.MessageID, "refused", "recipient_refused_policy", f.recipient.id)
	})

	t.Run("git_check_failure_refused_policy_and_visible_to_sender", func(t *testing.T) {
		// A verify repository whose README has diverged from the patch's
		// preimage, and which does not hold the patch's base: git apply
		// --check runs against its HEAD and fails.
		conflictRepo := filepath.Join(work, "conflict-repo")
		mustMkdir(t, conflictRepo)
		gitIn(t, conflictRepo, "init", "-q")
		writeFile(t, filepath.Join(conflictRepo, "README"), []byte("entirely different\n"))
		gitIn(t, conflictRepo, "add", "README")
		gitIn(t, conflictRepo, "commit", "-q", "-m", "unrelated")

		sent := f.mustArtifactSend(t, f.local, "--to", f.recipient.id,
			"--git-patch", "HEAD~1..HEAD", "--repo", srcRepo, "--name", "conflict.patch")
		dir := newDir("conflict")
		e, _, res := f.receiveOne(t, recv, dir, "--verify-git", conflictRepo)
		if e.CorrelationKey != sent.MessageID || e.Outcome != "refused" || e.Class != "recipient_refused_policy" ||
			e.ExitCode != 14 || res.code != 14 || e.Git == nil || e.Git.OK {
			t.Fatalf("conflicting patch: exit %d entry %+v git %+v, want refused/recipient_refused_policy, exit 14", res.code, e, e.Git)
		}
		assertDirHolds(t, dir)
		f.senderSees(t, f.local, sent.MessageID, "refused", "recipient_refused_policy", f.recipient.id)
	})

	// -------------------------------------------------------------------
	// THREE BUSES: f.sender on A -> B -> f.recipient on C
	// -------------------------------------------------------------------

	t.Run("three_bus_max_size_artifact_delivered_and_visible_on_A", func(t *testing.T) {
		// Exactly the inline limit, every byte value present, so a relay hop
		// that truncated, re-encoded or text-normalised the body could not go
		// unnoticed.
		content := make([]byte, maxInlineContent)
		for i := range content {
			content[i] = byte((i*7 + i/256) % 256)
		}
		src := filepath.Join(work, "relayed.bin")
		writeFile(t, src, content)
		sent := f.mustArtifactSend(t, f.sender, "--to", f.recipient.id, "--file", src)
		assertMessageIDShape(t, "relayed artifact origin id", sent.MessageID, f.a.busID)
		if sent.Artifact.Size != maxInlineContent {
			t.Fatalf("sent size %d, want %d", sent.Artifact.Size, maxInlineContent)
		}

		dir := newDir("relayed")
		e, _, _ := f.receiveOne(t, recv, dir)
		// The recipient acks with the ORIGIN id (bus A's), which it reads off
		// its own read stream; the message id is bus C's own (invariant 1).
		if e.CorrelationKey != sent.MessageID {
			t.Fatalf("relayed artifact correlation_key %q, want the origin id %q", e.CorrelationKey, sent.MessageID)
		}
		assertMessageIDShape(t, "recipient-visible id of the relayed artifact", e.MessageID, f.c.busID)
		if e.From != f.sender.id {
			t.Fatalf("relayed artifact from %q, want %q", e.From, f.sender.id)
		}
		assertWritten(t, e, dir, "relayed.bin", content)
		f.senderSees(t, f.sender, sent.MessageID, "delivered", "", f.recipient.id)
	})

	t.Run("three_bus_refusal_on_C_visible_on_A", func(t *testing.T) {
		dir := newDir("relayed-refuse")
		existing := []byte("already here\n")
		writeFile(t, filepath.Join(dir, "clash.txt"), existing)
		src := filepath.Join(work, "clash.txt")
		writeFile(t, src, []byte("from bus A\n"))
		sent := f.mustArtifactSend(t, f.sender, "--to", f.recipient.id, "--file", src)

		e, _, res := f.receiveOne(t, recv, dir)
		if e.CorrelationKey != sent.MessageID || e.Outcome != "refused" || e.Class != "recipient_refused_policy" ||
			e.ExitCode != 10 || res.code != 10 || !e.AckAccepted {
			t.Fatalf("relayed collision: exit %d entry %+v, want refused/recipient_refused_policy, exit 10", res.code, e)
		}
		if got := readFile(t, filepath.Join(dir, "clash.txt")); !bytes.Equal(got, existing) {
			t.Fatalf("the existing file was modified: %q", got)
		}
		assertDirHolds(t, dir, "clash.txt")
		f.senderSees(t, f.sender, sent.MessageID, "refused", "recipient_refused_policy", f.recipient.id)
	})
}

// rawSend sends the bytes of a file as an ordinary direct message with
// `agent-busctl send --file`, and returns the id the bus minted.
func (f *fixture) rawSend(t *testing.T, from agent, to, path, idemKey string) string {
	t.Helper()
	res := f.ctlPaced(t, from, "--json", "send", "--idempotency-key", idemKey, "--file", path, to)
	if res.code != 0 {
		t.Fatalf("raw send %s failed (exit %d)\nstdout:\n%s\nstderr:\n%s", idemKey, res.code, res.stdout, res.stderr)
	}
	raw := res.stdout
	var doc sendDoc
	decode(t, "raw send "+idemKey, raw, &doc)
	if !doc.OK || doc.MessageID == "" || doc.Replayed {
		t.Fatalf("raw send %s returned an unusable document: %s", idemKey, raw)
	}
	return doc.MessageID
}
