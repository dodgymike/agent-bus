package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-86: `agent-busctl adopt --from <store> --project-scope <dir>`.
//
// These tests set XDG_CONFIG_HOME with t.Setenv (the project store's base is
// client.DefaultIdentityDir), so they are not parallel.

// Distinctive secret values, so a leak into any output is detectable.
var (
	adoptAuthSeed = base64.StdEncoding.EncodeToString([]byte("ADOPTAUTHSEED-0123456789abcdefgh"))
	adoptMsgSeed  = base64.StdEncoding.EncodeToString([]byte("ADOPTMSGSEED--0123456789abcdefgh"))
	adoptKeyPEM   = "-----BEGIN PRIVATE KEY-----\nADOPTCLIENTKEYMATERIAL\n-----END PRIVATE KEY-----\n"
	adoptPin      = strings.Repeat("ab", 32)
)

func adoptRun(t *testing.T, args ...string) cliResult {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, &stdout, &stderr, emptyEnv)
	return cliResult{Code: code, Stdout: stdout.String(), Stderr: stderr.String()}
}

func adoptCred(agentID string) client.Credential {
	bus := strings.SplitN(agentID, ".", 2)[0]
	return client.Credential{
		Identity: client.Identity{
			AgentID: agentID, BusID: bus, Name: "p", BusURL: "https://127.0.0.1:1",
			BusFingerprints: []string{adoptPin},
			PublicKey:       "cHVi", EnrolledAt: "2026-12-04T00:00:00Z",
		},
		PrivateKeySeed:   adoptAuthSeed,
		MessagingKeySeed: adoptMsgSeed,
	}
}

func adoptWrite(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

// adoptSource builds a source store holding the given identities and the
// side files a real store has.
func adoptSource(t *testing.T, ids ...string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "src-store")
	s, err := client.OpenStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if err := s.PromotePending("", adoptCred(id), true); err != nil {
			t.Fatalf("PromotePending: %v", err)
		}
	}
	adoptWrite(t, filepath.Join(dir, client.ClientTLSDirName, client.ClientKeyFileName), adoptKeyPEM, 0o600)
	adoptWrite(t, filepath.Join(dir, client.ClientTLSDirName, client.ClientCertFileName), "CERT\n", 0o600)
	adoptWrite(t, filepath.Join(dir, client.TrustedKeysDirName, "bus-y.peer.key"), "PEERPIN\n", 0o600)
	adoptWrite(t, filepath.Join(dir, "cursors.json"), `{"version":1}`+"\n", 0o600)
	// Not copied: a cached session token, a lock, a temp file, and the
	// projects/ tree of a default store.
	adoptWrite(t, filepath.Join(dir, "session-bus-x.p-1.json"), "SESSIONTOKEN\n", 0o600)
	adoptWrite(t, filepath.Join(dir, "identities.lock"), "1 x\n", 0o600)
	adoptWrite(t, filepath.Join(dir, client.TrustedKeysDirName, ".tmp-0011"), "partial\n", 0o600)
	adoptWrite(t, filepath.Join(dir, client.ProjectScopesSubdir, "deadbeef", "identities.json"), "{}\n", 0o600)
	return dir
}

// TestAdoptCopiesTmpNamedPeerAndSkipsDotNames (security finding 1, reviewer
// finding 1): a peer whose agent name starts with "tmp-" keeps its pin,
// tombstone and quarantine; the trust lock and staging files are skipped and
// listed.
func TestAdoptCopiesTmpNamedPeerAndSkipsDotNames(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	src := adoptSource(t, "bus-x.p-1")
	tk := client.TrustedKeysDirName
	keep := []string{
		filepath.Join(tk, "bus-y.tmp-worker-1.pub"),
		filepath.Join(tk, client.TrustTombstoneDirName, "bus-y.tmp-gone-2.fpr"),
		filepath.Join(client.QuarantineDirName, "bus-y.tmp-worker-1", "m1"),
	}
	for _, p := range keep {
		adoptWrite(t, filepath.Join(src, p), "PIN "+p+"\n", 0o600)
	}
	skip := []string{tk + "/.trust.lock", tk + "/.removing-00112233aabbccdd"}
	for _, p := range skip {
		adoptWrite(t, filepath.Join(src, filepath.FromSlash(p)), "x\n", 0o600)
	}

	proj := t.TempDir()
	res := adoptRun(t, "adopt", "--json", "--from", src, "--project-scope", proj)
	if res.Code != client.ExitOK {
		t.Fatalf("adopt exited %d: %s %s", res.Code, res.Stdout, res.Stderr)
	}
	target, _ := client.ProjectScopeDir(proj)
	for _, p := range keep {
		if b, err := os.ReadFile(filepath.Join(target, p)); err != nil || string(b) != "PIN "+p+"\n" {
			t.Errorf("%s not copied (err %v)", p, err)
		}
	}
	for _, p := range append(skip, tk+"/.tmp-0011") {
		if _, err := os.Lstat(filepath.Join(target, filepath.FromSlash(p))); err == nil {
			t.Errorf("%s was copied; it must be skipped", p)
		}
		if !strings.Contains(res.Stdout, `"`+p+`"`) {
			t.Errorf("skipped list does not name %s: %s", p, res.Stdout)
		}
	}
}

// TestAdoptTargetRefusalsAndModes: a pending enrolment in the target refuses;
// a conflict refuses before copying anything else; an identical existing file
// with a loose mode is tightened to 0600 with a warning.
func TestAdoptTargetRefusalsAndModes(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	src := adoptSource(t, "bus-x.p-1")

	t.Run("pending enrolment in the target", func(t *testing.T) {
		proj := t.TempDir()
		target, _ := client.ProjectScopeDir(proj)
		adoptWrite(t, filepath.Join(target, "identities.json"),
			`{"version":1,"current":"","identities":[],"pending":[{"idempotency_key":"k","bus_url":"https://127.0.0.1:1","name":"p","private_key_seed":"`+adoptAuthSeed+`"}]}`+"\n", 0o600)
		res := adoptRun(t, "adopt", "--json", "--from", src, "--project-scope", proj)
		if res.Code != client.ExitConfig || !strings.Contains(res.Stdout, "already holds a pending enrolment") {
			t.Fatalf("exit %d stdout %q, want 3 naming the pending enrolment", res.Code, res.Stdout)
		}
		adoptNoSecrets(t, "refusal", res.Stdout+res.Stderr)
	})

	t.Run("conflict copies nothing", func(t *testing.T) {
		proj := t.TempDir()
		target, _ := client.ProjectScopeDir(proj)
		adoptWrite(t, filepath.Join(target, "cursors.json"), "OTHER\n", 0o600)
		res := adoptRun(t, "adopt", "--json", "--from", src, "--project-scope", proj)
		if res.Code != client.ExitConfig || !strings.Contains(res.Stdout, "cursors.json") {
			t.Fatalf("exit %d stdout %q, want 3 naming cursors.json", res.Code, res.Stdout)
		}
		for _, p := range []string{client.ClientTLSDirName, client.TrustedKeysDirName, "identities.json"} {
			if _, err := os.Lstat(filepath.Join(target, p)); err == nil {
				t.Errorf("%s was written before the conflict refusal", p)
			}
		}
	})

	t.Run("identical loose file is tightened", func(t *testing.T) {
		proj := t.TempDir()
		target, _ := client.ProjectScopeDir(proj)
		key := filepath.Join(target, client.ClientTLSDirName, client.ClientKeyFileName)
		adoptWrite(t, key, adoptKeyPEM, 0o600)
		if err := os.Chmod(key, 0o644); err != nil {
			t.Fatal(err)
		}
		res := adoptRun(t, "adopt", "--json", "--from", src, "--project-scope", proj)
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d: %s", res.Code, res.Stdout)
		}
		if got := adoptMode(t, key); got != 0o600 {
			t.Fatalf("key mode %#o, want 0600", got)
		}
		if !strings.Contains(res.Stderr, "tightened to 0600") {
			t.Fatalf("no warning on stderr: %q", res.Stderr)
		}
	})
}

func adoptNoSecrets(t *testing.T, what, s string) {
	t.Helper()
	for _, secret := range []string{adoptAuthSeed, adoptMsgSeed, "ADOPTCLIENTKEYMATERIAL", "SESSIONTOKEN"} {
		if strings.Contains(s, secret) {
			t.Fatalf("%s contains secret material %q: %s", what, secret, s)
		}
	}
}

func adoptMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

func TestAdoptThenWhoamiShowsSameAgent(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	proj := t.TempDir()
	src := adoptSource(t, "bus-x.p-1")
	before, err := os.ReadFile(filepath.Join(src, "identities.json"))
	if err != nil {
		t.Fatal(err)
	}

	res := adoptRun(t, "adopt", "--from", src, "--project-scope", proj, "--json")
	if res.Code != client.ExitOK {
		t.Fatalf("adopt exited %d; stdout=%q stderr=%q", res.Code, res.Stdout, res.Stderr)
	}
	adoptNoSecrets(t, "adopt --json stdout", res.Stdout)
	adoptNoSecrets(t, "adopt --json stderr", res.Stderr)
	var doc struct {
		OK       bool            `json:"ok"`
		Identity client.Identity `json:"identity"`
		StoreDir string          `json:"store_dir"`
		Copied   []string        `json:"copied"`
		Skipped  []string        `json:"skipped"`
		Kept     bool            `json:"source_kept"`
	}
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("stdout not JSON: %v (%q)", err, res.Stdout)
	}
	want, _ := client.ProjectScopeDir(proj)
	if !doc.OK || doc.Identity.AgentID != "bus-x.p-1" || doc.StoreDir != want || !doc.Kept {
		t.Fatalf("doc = %+v, want ok, bus-x.p-1, store %s, source_kept", doc, want)
	}
	joined := "," + strings.Join(doc.Skipped, ",") + ","
	for _, s := range []string{",session-bus-x.p-1.json,", ",identities.lock,", ",projects,"} {
		if !strings.Contains(joined, s) {
			t.Errorf("skipped = %v, want it to include %s", doc.Skipped, strings.Trim(s, ","))
		}
	}

	// whoami in the project store shows the same agent and the bus pin.
	who := adoptRun(t, "whoami", "--json", "--project-scope", proj)
	if who.Code != client.ExitOK {
		t.Fatalf("whoami exited %d: %s %s", who.Code, who.Stdout, who.Stderr)
	}
	var w map[string]interface{}
	if err := json.Unmarshal([]byte(who.Stdout), &w); err != nil {
		t.Fatal(err)
	}
	if w["agent_id"] != "bus-x.p-1" || !strings.Contains(who.Stdout, adoptPin) {
		t.Fatalf("whoami --project-scope = %s, want agent bus-x.p-1 with its bus pin", who.Stdout)
	}

	// Modes and content: 0700 directories, 0600 files, key pair and pins copied.
	for path, mode := range map[string]os.FileMode{
		want:                                   0o700,
		filepath.Join(want, "identities.json"): 0o600,
		filepath.Join(want, client.ClientTLSDirName):                            0o700,
		filepath.Join(want, client.ClientTLSDirName, client.ClientKeyFileName):  0o600,
		filepath.Join(want, client.ClientTLSDirName, client.ClientCertFileName): 0o600,
		filepath.Join(want, client.TrustedKeysDirName, "bus-y.peer.key"):        0o600,
		filepath.Join(want, "cursors.json"):                                     0o600,
	} {
		if got := adoptMode(t, path); got != mode {
			t.Errorf("%s mode %#o, want %#o", path, got, mode)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(want, client.ClientTLSDirName, client.ClientKeyFileName)); string(b) != adoptKeyPEM {
		t.Errorf("client key not copied byte-for-byte")
	}
	for _, absent := range []string{"session-bus-x.p-1.json", "identities.lock", client.ProjectScopesSubdir, filepath.Join(client.TrustedKeysDirName, ".tmp-0011")} {
		if _, err := os.Lstat(filepath.Join(want, absent)); err == nil {
			t.Errorf("%s was copied; it must not be", absent)
		}
	}

	// The source is unchanged.
	after, err := os.ReadFile(filepath.Join(src, "identities.json"))
	if err != nil || !bytes.Equal(before, after) {
		t.Fatalf("source identities.json changed (err %v)", err)
	}

	// Human output: no secrets either.
	proj2 := t.TempDir()
	h := adoptRun(t, "adopt", "--from", src, "--project-scope", proj2)
	if h.Code != client.ExitOK || !strings.Contains(h.Stdout, "adopted bus-x.p-1") {
		t.Fatalf("human adopt = %d %q %q", h.Code, h.Stdout, h.Stderr)
	}
	adoptNoSecrets(t, "adopt stdout", h.Stdout)
	adoptNoSecrets(t, "adopt stderr", h.Stderr)
}

func TestAdoptRefusesEnrolledTarget(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	proj := t.TempDir()
	target, _ := client.ProjectScopeDir(proj)
	ts, err := client.OpenStore(target)
	if err != nil {
		t.Fatal(err)
	}
	if err := ts.PromotePending("", adoptCred("bus-z.already-1"), true); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(target, "identities.json"))

	res := adoptRun(t, "adopt", "--from", adoptSource(t, "bus-x.p-1"), "--project-scope", proj, "--json")
	if res.Code != client.ExitConfig {
		t.Fatalf("adopt into an enrolled store exited %d, want 3; stdout=%q", res.Code, res.Stdout)
	}
	if !strings.Contains(res.Stdout, "already holds an enrolled identity (bus-z.already-1)") {
		t.Fatalf("refusal does not say why: %s", res.Stdout)
	}
	adoptNoSecrets(t, "refusal", res.Stdout+res.Stderr)
	after, _ := os.ReadFile(filepath.Join(target, "identities.json"))
	if !bytes.Equal(before, after) {
		t.Fatalf("the target identity was changed")
	}
	if _, err := os.Lstat(filepath.Join(target, client.ClientTLSDirName)); err == nil {
		t.Fatalf("files were copied into the target before the refusal")
	}
}

func TestAdoptSourceEdgeCases(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	missing := filepath.Join(t.TempDir(), "nope")

	link := filepath.Join(t.TempDir(), "store-link")
	if err := os.Symlink(adoptSource(t, "bus-x.p-1"), link); err != nil {
		t.Fatal(err)
	}

	emptyDir := t.TempDir()

	noCreds := t.TempDir()
	adoptWrite(t, filepath.Join(noCreds, "identities.json"), `{"version":1,"current":"","identities":[]}`+"\n", 0o600)

	file := filepath.Join(t.TempDir(), "afile")
	adoptWrite(t, file, "x", 0o600)

	innerLink := adoptSource(t, "bus-x.p-1")
	if err := os.Remove(filepath.Join(innerLink, client.ClientTLSDirName, client.ClientKeyFileName)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hostname", filepath.Join(innerLink, client.ClientTLSDirName, client.ClientKeyFileName)); err != nil {
		t.Fatal(err)
	}

	credLink := t.TempDir()
	if err := os.Symlink(filepath.Join(adoptSource(t, "bus-x.p-1"), "identities.json"), filepath.Join(credLink, "identities.json")); err != nil {
		t.Fatal(err)
	}

	two := adoptSource(t, "bus-x.p-1", "bus-x.q-2")

	cases := []struct {
		name string
		args []string
		code int
		msg  string
	}{
		{"missing source", []string{"--from", missing}, client.ExitUsage, "does not exist"},
		{"source is a symlink", []string{"--from", link}, client.ExitUsage, "is a symlink"},
		{"source is a file", []string{"--from", file}, client.ExitUsage, "is not a directory"},
		{"source has no identities.json", []string{"--from", emptyDir}, client.ExitConfig, "holds no enrolled identity"},
		{"source has no credential", []string{"--from", noCreds}, client.ExitConfig, "holds no enrolled identity"},
		{"symlink inside the source", []string{"--from", innerLink}, client.ExitConfig, "is a symlink"},
		{"identities.json is a symlink", []string{"--from", credLink}, client.ExitConfig, "is not a regular file"},
		{"two identities, no --as", []string{"--from", two}, client.ExitUsage, "holds 2 identities"},
		{"--as names none of them", []string{"--from", two, "--as", "bus-x.r-3"}, client.ExitConfig, "holds no identity bus-x.r-3"},
		{"no --from", nil, client.ExitUsage, "--from is required"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			proj := t.TempDir()
			args := append([]string{"adopt", "--json", "--project-scope", proj}, c.args...)
			res := adoptRun(t, args...)
			if res.Code != c.code || !strings.Contains(res.Stdout, c.msg) {
				t.Fatalf("exit %d stdout %q, want exit %d and %q", res.Code, res.Stdout, c.code, c.msg)
			}
			adoptNoSecrets(t, "refusal", res.Stdout+res.Stderr)
			target, _ := client.ProjectScopeDir(proj)
			if _, err := os.Lstat(filepath.Join(target, "identities.json")); err == nil {
				t.Fatalf("a refused adopt wrote %s", filepath.Join(target, "identities.json"))
			}
		})
	}

	t.Run("no --project-scope", func(t *testing.T) {
		res := adoptRun(t, "adopt", "--json", "--from", two)
		if res.Code != client.ExitUsage || !strings.Contains(res.Stdout, "--project-scope is required") {
			t.Fatalf("exit %d stdout %q, want 2", res.Code, res.Stdout)
		}
	})

	t.Run("source is the target store", func(t *testing.T) {
		proj := t.TempDir()
		target, _ := client.ProjectScopeDir(proj)
		s, err := client.OpenStore(target)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.PromotePending("", adoptCred("bus-x.p-1"), true); err != nil {
			t.Fatal(err)
		}
		res := adoptRun(t, "adopt", "--json", "--from", target, "--project-scope", proj)
		if res.Code != client.ExitUsage || !strings.Contains(res.Stdout, "same store") {
			t.Fatalf("exit %d stdout %q, want 2 same store", res.Code, res.Stdout)
		}
	})

	t.Run("two identities, --as picks one", func(t *testing.T) {
		proj := t.TempDir()
		res := adoptRun(t, "adopt", "--json", "--from", two, "--as", "bus-x.q-2", "--project-scope", proj)
		if res.Code != client.ExitOK {
			t.Fatalf("exit %d: %s", res.Code, res.Stdout)
		}
		who := adoptRun(t, "whoami", "--all", "--json", "--project-scope", proj)
		if !strings.Contains(who.Stdout, "bus-x.q-2") || strings.Contains(who.Stdout, "bus-x.p-1") {
			t.Fatalf("target store = %s, want only bus-x.q-2", who.Stdout)
		}
	})
}

// TestAdoptRerunAfterPartialCopy: a target that already holds some of the
// copied files with the same content (an interrupted adopt) is completed;
// different content is refused.
func TestAdoptRerunAfterPartialCopy(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	src := adoptSource(t, "bus-x.p-1")

	proj := t.TempDir()
	target, _ := client.ProjectScopeDir(proj)
	adoptWrite(t, filepath.Join(target, client.ClientTLSDirName, client.ClientKeyFileName), adoptKeyPEM, 0o600)
	if res := adoptRun(t, "adopt", "--json", "--from", src, "--project-scope", proj); res.Code != client.ExitOK {
		t.Fatalf("re-run over an identical partial copy exited %d: %s", res.Code, res.Stdout)
	}

	proj2 := t.TempDir()
	target2, _ := client.ProjectScopeDir(proj2)
	adoptWrite(t, filepath.Join(target2, client.ClientTLSDirName, client.ClientKeyFileName), "OTHER KEY\n", 0o600)
	res := adoptRun(t, "adopt", "--json", "--from", src, "--project-scope", proj2)
	if res.Code != client.ExitConfig || !strings.Contains(res.Stdout, "client-tls/key.pem") {
		t.Fatalf("adopt over a different key exited %d: %s; want 3 naming client-tls/key.pem", res.Code, res.Stdout)
	}
	if b, _ := os.ReadFile(filepath.Join(target2, client.ClientTLSDirName, client.ClientKeyFileName)); string(b) != "OTHER KEY\n" {
		t.Fatalf("the existing key was replaced")
	}
}
