package main

// INVMINT-3-FU-WIRE-FP: the online invite-mint route is MOUNTED in the shipped
// binary.
//
// httpapi mounts POST /v1/operator/invites/mint only when
// Options.BusCertFingerprint is non-zero; without it the route is left
// unmounted and the bus logs an ERROR at startup (internal/httpapi/
// operatorinvites.go mountOperatorInvites). The httpapi unit tests build their
// own Options, so they cannot tell whether main.go passes the fingerprint. This
// test can: it compiles the real binary, adds an operator with the binary's own
// offline subcommands while the bus is stopped, starts the binary, completes
// the operator handshake through client.NewOperator pinned to the bus
// certificate, and mints an invite.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// msgInviteMintNotMounted is the start of the ERROR httpapi logs when it is
// built without the bus certificate fingerprint.
const msgInviteMintNotMounted = "NOT mounting the online invite-mint route"

// startCompiledServer starts the COMPILED binary bin as a bus on an ephemeral
// loopback port over dataDir. The environment is minimal so no AGENT_BUS_TEST_*
// harness variable reaches it.
func startCompiledServer(t *testing.T, bin, dataDir string) *serverProc {
	t.Helper()
	cmd := exec.Command(bin, "-listen", "127.0.0.1:0", "-data-dir", dataDir, "-log-level", "debug")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatalf("StderrPipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting the compiled bus %q: %v", bin, err)
	}
	p := &serverProc{cmd: cmd, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for sc.Scan() {
			p.mu.Lock()
			p.lines = append(p.lines, sc.Text())
			p.mu.Unlock()
		}
		p.waitErr = cmd.Wait()
	}()
	t.Cleanup(func() {
		select {
		case <-p.done:
			return
		default:
		}
		_ = cmd.Process.Kill()
		select {
		case <-p.done:
		case <-time.After(shutdownTimeout):
			t.Errorf("compiled bus %d did not exit after Kill", cmd.Process.Pid)
		}
	})
	return p
}

// stopCompiledServer sends SIGTERM and requires a clean exit.
func stopCompiledServer(t *testing.T, p *serverProc) {
	t.Helper()
	p.signal(t, syscall.SIGTERM)
	if code := p.awaitExit(t, shutdownTimeout); code != 0 {
		t.Fatalf("compiled bus exit code after SIGTERM = %d, want 0\n%s", code, p.stderr())
	}
}

// requireNoMintUnmountedError fails if the startup ERROR for the unmounted
// mint route is in the log.
func requireNoMintUnmountedError(t *testing.T, p *serverProc, when string) {
	t.Helper()
	for _, l := range p.snapshot() {
		if strings.Contains(l, msgInviteMintNotMounted) {
			t.Fatalf("%s: the bus logged that the invite-mint route is NOT mounted; cmd/agent-bus/main.go does not pass httpapi.Options.BusCertFingerprint:\n%s", when, l)
		}
	}
}

// busCertFileFingerprint reads the bus certificate from dataDir and returns
// SHA-256 of its DER, computed here rather than taken from the bus.
func busCertFileFingerprint(t *testing.T, dataDir string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dataDir, buscert.CertFileName))
	if err != nil {
		t.Fatalf("reading the bus certificate: %v", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("%s holds no CERTIFICATE PEM block", buscert.CertFileName)
	}
	return buscert.FingerprintOfDER(block.Bytes).String()
}

// TestOperatorInviteMintMounted is the INVMINT-3-FU-WIRE-FP proof.
func TestOperatorInviteMintMounted(t *testing.T) {
	bin := buildAgentBusBinary(t)
	dataDir := t.TempDir()
	identityDir := filepath.Join(t.TempDir(), "operator-identity")

	// First start on an empty data directory creates the bus id, certificate
	// and log. The operator service is wired on every start, so the ERROR (if
	// main.go omits the fingerprint) is logged here too.
	first := startCompiledServer(t, bin, dataDir)
	first.awaitServerStarted(t)
	requireNoMintUnmountedError(t, first, "first start")
	stopCompiledServer(t, first)

	// Offline, with the bus stopped: the operator's own keygen, then add.
	stdout, stderr, code := runBinary(t, bin, "operator", "keygen", "-identity-dir", identityDir, "-json")
	if code != 0 {
		t.Fatalf("operator keygen exit = %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	var kg struct {
		AuthPublicKey   string `json:"auth_pub"`
		CertFingerprint string `json:"cert_fingerprint"`
		CertPath        string `json:"cert_path"`
		CertKeyPath     string `json:"cert_key_path"`
	}
	if err := json.Unmarshal([]byte(stdout), &kg); err != nil || kg.AuthPublicKey == "" || kg.CertFingerprint == "" || kg.CertPath == "" || kg.CertKeyPath == "" {
		t.Fatalf("operator keygen --json: %v\n%s", err, stdout)
	}
	stdout, stderr, code = runBinary(t, bin, "operator", "add", "-data-dir", dataDir,
		"-name", "minter", "-auth-pub", kg.AuthPublicKey, "-cert-fingerprint", kg.CertFingerprint, "-json")
	if code != 0 {
		t.Fatalf("operator add exit = %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
	}
	operatorID := onlyOperatorID(t, stdout)

	proc := startCompiledServer(t, bin, dataDir)
	startLine := proc.awaitLine(t, msgServerStarted, startupTimeout)
	fields := parseLogfmt(startLine)
	addr := fields["addr"]
	if addr == "" {
		t.Fatalf("%q line has no addr= field: %s", msgServerStarted, startLine)
	}
	requireNoMintUnmountedError(t, proc, "second start")

	busFP := busCertFileFingerprint(t, dataDir)
	if got := fields["bus_cert_fingerprint"]; got != busFP {
		t.Fatalf("startup bus_cert_fingerprint = %q, certificate file says %q", got, busFP)
	}

	// The handshake through the client package, pinned to the bus certificate.
	op, err := client.NewOperator(client.OperatorConfig{
		BusURL:      busURL(addr, ""),
		BusPins:     []string{busFP},
		OperatorID:  operatorID,
		IdentityDir: identityDir,
	})
	if err != nil {
		t.Fatalf("client.NewOperator: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), busTestTimeout)
	defer cancel()
	me, err := op.WhoAmI(ctx)
	if err != nil {
		t.Fatalf("operator handshake + whoami: %v\n%s", err, proc.stderr())
	}
	if me.OperatorID != operatorID {
		t.Fatalf("whoami operator_id = %q, want %q", me.OperatorID, operatorID)
	}

	// client has no MintInvite method yet (INVMINT-4). The request is built
	// here over the client package's pinned TLS configuration, presenting the
	// operator's certificate, with the token the handshake cached.
	rawSession, err := os.ReadFile(filepath.Join(identityDir, client.OperatorSessionFileName))
	if err != nil {
		t.Fatalf("reading the operator session cache: %v", err)
	}
	var session struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rawSession, &session); err != nil || session.Token == "" {
		t.Fatalf("the operator session cache holds no token (err %v)", err)
	}
	opCert, err := tls.LoadX509KeyPair(kg.CertPath, kg.CertKeyPath)
	if err != nil {
		t.Fatalf("loading the operator's client certificate: %v", err)
	}
	pins, err := client.ParseBusPinSet([]string{busFP})
	if err != nil {
		t.Fatalf("client.ParseBusPinSet: %v", err)
	}
	tr := &http.Transport{TLSClientConfig: client.PinnedTLSConfig(pins, &opCert)}
	t.Cleanup(tr.CloseIdleConnections)
	hc := &http.Client{Transport: tr, Timeout: busTestTimeout}

	body, _ := json.Marshal(httpapi.OperatorInviteMintRequest{Label: "wire-fp", IdempotencyKey: "wire-fp-1"})
	req, err := http.NewRequest(http.MethodPost, busURL(addr, httpapi.RouteOperatorInviteMint), bytes.NewReader(body))
	if err != nil {
		t.Fatalf("building the mint request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+session.Token)
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v\n%s", httpapi.RouteOperatorInviteMint, err, proc.stderr())
	}
	respBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST %s = %d, want 201 (the route is not mounted in the shipped binary); body %s\n%s",
			httpapi.RouteOperatorInviteMint, resp.StatusCode, respBody, proc.stderr())
	}

	var minted map[string]interface{}
	if err := json.Unmarshal(respBody, &minted); err != nil {
		t.Fatalf("mint response is not JSON: %v", err)
	}
	for _, f := range []string{"invite_id", "bus_id", "bus_cert_fingerprint", "invite_secret", "created_at", "expires_at"} {
		if s, _ := minted[f].(string); s == "" {
			t.Fatalf("mint response field %q missing or empty; fields present: %v", f, keysOf(minted))
		}
	}
	if _, ok := minted["secret_unavailable"]; ok {
		t.Fatalf("a first mint carries secret_unavailable; fields present: %v", keysOf(minted))
	}
	if got := minted["bus_cert_fingerprint"]; got != busFP {
		t.Fatalf("mint bus_cert_fingerprint = %v, want the bus certificate's %s", got, busFP)
	}
	if got := minted["bus_id"]; got != fields["bus_id"] {
		t.Fatalf("mint bus_id = %v, want %s", got, fields["bus_id"])
	}

	stopCompiledServer(t, proc)
	secret, _ := minted["invite_secret"].(string)
	if strings.Contains(proc.stderr(), secret) {
		t.Fatal("the invite secret appears in the bus log")
	}
}

// keysOf lists a JSON object's field names for a failure message, never its
// values (one of them is a secret).
func keysOf(m map[string]interface{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
