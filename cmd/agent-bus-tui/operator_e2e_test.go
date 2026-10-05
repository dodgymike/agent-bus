package main

import (
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// e2eOperator is an operator registered on an e2eBus.
type e2eOperator struct {
	identityDir, operatorID, busFingerprint string
}

// startE2EOperatorBus is startE2EBus with an operator instead of invites:
// build, prime the data directory, then -- with the bus STOPPED, because
// `operator add` appends to the log the running bus owns -- `operator keygen`
// on the "operator's machine" and `operator add` on the bus host, then start
// the bus.
func startE2EOperatorBus(t *testing.T) (e2eBus, e2eOperator) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	var bus e2eBus
	bus.bin = filepath.Join(t.TempDir(), "agent-bus-test-server")
	build := exec.Command("go", "build", "-o", bus.bin, "./cmd/agent-bus")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building ./cmd/agent-bus: %v\n%s", err, out)
	}
	bus.addr = freeLoopbackAddr(t)
	bus.dataDir = t.TempDir()

	prime, primeErr := bus.start(t)
	_ = prime.Process.Signal(syscall.SIGTERM)
	if err := prime.Wait(); err != nil {
		t.Fatalf("priming server exited badly: %v\n%s", err, primeErr.String())
	}

	var op e2eOperator
	op.identityDir = filepath.Join(t.TempDir(), "operator-identity")
	out, err := exec.Command(bus.bin, "operator", "keygen", "-identity-dir", op.identityDir, "-json").Output()
	if err != nil {
		t.Fatalf("operator keygen: %v\n%s", err, out)
	}
	var kg struct {
		AuthPub         string `json:"auth_pub"`
		CertFingerprint string `json:"cert_fingerprint"`
	}
	if err := json.Unmarshal(out, &kg); err != nil {
		t.Fatalf("operator keygen --json: %v\n%s", err, out)
	}
	out, err = exec.Command(bus.bin, "operator", "add", "-data-dir", bus.dataDir, "-name", "tui",
		"-auth-pub", kg.AuthPub, "-cert-fingerprint", kg.CertFingerprint, "-json").Output()
	if err != nil {
		t.Fatalf("operator add: %v\n%s", err, out)
	}
	var added struct {
		BusCertFingerprint string `json:"bus_cert_fingerprint"`
		Operators          []struct {
			OperatorID string `json:"operator_id"`
		} `json:"operators"`
	}
	if err := json.Unmarshal(out, &added); err != nil || len(added.Operators) != 1 || added.BusCertFingerprint == "" {
		t.Fatalf("operator add --json: %v\n%s", err, out)
	}
	op.operatorID, op.busFingerprint = added.Operators[0].OperatorID, added.BusCertFingerprint

	srv, srvErr := bus.start(t)
	t.Cleanup(func() {
		_ = srv.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = srv.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = srv.Process.Kill()
			t.Logf("server stderr:\n%s", srvErr.String())
		}
	})
	return bus, op
}

func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	_ = probe.Close()
	return addr
}

// TestTUIOperatorWhoAmIEndToEnd configures the operator view through the
// AGENT_BUS_OPERATOR_* variables against a real bus and asserts the view
// reports the operator the bus authenticated.
func TestTUIOperatorWhoAmIEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a real bus; skipped under -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	bus, op := startE2EOperatorBus(t)
	env := map[string]string{
		client.EnvIdentityDir:  t.TempDir(), // the agent identity: separate, unenrolled
		envOperatorIdentityDir: op.identityDir,
		envOperatorURL:         "https://" + bus.addr,
		envOperatorFingerprint: op.busFingerprint,
		envOperatorID:          op.operatorID,
	}
	m, err := newModel(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatalf("newModel: %v", err)
	}
	if m.op.problem != "" || m.op.conn == nil {
		t.Fatalf("operator view not configured: %q", m.op.problem)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })

	h.key(runeKey("5"))
	h.until("whoami against the real bus", func(m model) bool { return m.op.who != nil || m.op.whoErr != "" })
	if h.m.op.whoErr != "" {
		t.Fatalf("whoami failed: %s -- %s", h.m.op.whoErr, h.m.op.whoRemedy)
	}
	want := "as operator " + op.operatorID
	if v := h.m.View(); !strings.Contains(v, want) {
		t.Fatalf("view does not show %q:\n%s", want, v)
	}
}

// TestTUIOperatorMintEndToEnd mints an invite from the TUI model against a
// RUNNING bus, saves the blob from the one-time panel, and enrols a new agent
// with the compiled agent-busctl from that 0600 file -- no bus restart.
func TestTUIOperatorMintEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a real bus; skipped under -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	bus, op := startE2EOperatorBus(t)
	env := map[string]string{
		client.EnvIdentityDir:  t.TempDir(),
		envOperatorIdentityDir: op.identityDir,
		envOperatorURL:         "https://" + bus.addr,
		envOperatorFingerprint: op.busFingerprint,
		envOperatorID:          op.operatorID,
	}
	m, err := newModel(func(k string) (string, bool) { v, ok := env[k]; return v, ok })
	if err != nil {
		t.Fatalf("newModel: %v", err)
	}
	if m.op.mint == nil {
		t.Fatalf("the configured operator view has no mint action (problem %q)", m.op.problem)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })

	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil || m.op.whoErr != "" })
	h.key(runeKey("m"))
	h.typ("tui e2e")
	h.press(tea.KeyTab)
	h.typ("1h")
	h.press(tea.KeyEnter)
	h.until("the mint", func(m model) bool { return !m.op.minting && (m.op.mode == opSecret || m.op.formErr != "") })
	if h.m.op.mode != opSecret {
		t.Fatalf("mint failed: %s", h.m.op.formErr)
	}
	var blob struct {
		InviteSecret string `json:"invite_secret"`
	}
	if err := json.Unmarshal(h.m.op.opSecret, &blob); err != nil || blob.InviteSecret == "" {
		t.Fatalf("the panel's blob is not an invite with a secret: %v", err)
	}
	secret := blob.InviteSecret

	path := filepath.Join(t.TempDir(), "invite.json")
	h.key(runeKey("s"))
	h.typ(path)
	h.press(tea.KeyEnter)
	if h.m.op.saveErr != "" {
		t.Fatalf("save: %s", h.m.op.saveErr)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("saved invite mode %v, want 0600", fi.Mode().Perm())
	}
	h.key(runeKey("x"))
	if modelHolds(h.m, secret) || strings.Contains(h.m.View(), secret) {
		t.Fatal("the secret survived dismiss")
	}

	// Enrol with the compiled CLI, the way an agent would.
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
	enrol := exec.Command(ctl, "enrol", "--invite-file", path, "--name", "minted-from-tui", "--json")
	enrol.Env = append(os.Environ(), client.EnvIdentityDir+"="+t.TempDir())
	out, err := enrol.CombinedOutput()
	if err != nil {
		t.Fatalf("agent-busctl enrol with the TUI-minted invite: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "minted-from-tui") {
		t.Fatalf("enrol output does not name the new agent:\n%s", out)
	}
	if strings.Contains(string(out), secret) {
		t.Fatalf("enrol printed the invite secret")
	}
}
