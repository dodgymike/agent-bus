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

// e2eMintFromTUI mints one invite from the operator view, saves the blob at
// path, dismisses the panel and returns the invite id.
func e2eMintFromTUI(h *harness, label, path string) string {
	h.t.Helper()
	h.key(runeKey("m"))
	h.typ(label)
	h.press(tea.KeyTab)
	h.typ("1h")
	h.press(tea.KeyEnter)
	h.until("the mint of "+label, func(m model) bool { return !m.op.minting && (m.op.mode == opSecret || m.op.formErr != "") })
	if h.m.op.mode != opSecret {
		h.t.Fatalf("mint %q failed: %s", label, h.m.op.formErr)
	}
	var blob struct {
		InviteID string `json:"invite_id"`
	}
	if err := json.Unmarshal(h.m.op.opSecret, &blob); err != nil || blob.InviteID == "" {
		h.t.Fatalf("the panel's blob is not an invite: %v", err)
	}
	h.key(runeKey("s"))
	h.typ(path)
	h.press(tea.KeyEnter)
	if h.m.op.saveErr != "" {
		h.t.Fatalf("save: %s", h.m.op.saveErr)
	}
	h.key(runeKey("x"))
	return blob.InviteID
}

// TestTUIOperatorInvitesEndToEnd is INVMINT-11's end-to-end proof against a
// RUNNING bus: two invites are minted from the TUI; one is redeemed with the
// compiled agent-busctl; the list shows both with their states; the open one
// is revoked from the list (reason + y) and then refuses redemption; revoking
// it again reports "already revoked"; revoking the redeemed one reports that
// it cannot be revoked and changes nothing.
func TestTUIOperatorInvitesEndToEnd(t *testing.T) {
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
	if m.op.list == nil || m.op.revoke == nil {
		t.Fatalf("the configured operator view has no list/revoke action (problem %q)", m.op.problem)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })
	h.m.p.width, h.m.p.height = 200, 40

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
	enrol := func(path, name string) (string, error) {
		c := exec.Command(ctl, "enrol", "--invite-file", path, "--name", name, "--json")
		c.Env = append(os.Environ(), client.EnvIdentityDir+"="+t.TempDir())
		out, err := c.CombinedOutput()
		return string(out), err
	}

	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil || m.op.whoErr != "" })
	if h.m.op.whoErr != "" {
		t.Fatalf("whoami: %s", h.m.op.whoErr)
	}
	dir := t.TempDir()
	revokePath, redeemPath := filepath.Join(dir, "revoke-me.json"), filepath.Join(dir, "redeem-me.json")
	revokeID := e2eMintFromTUI(h, "to revoke", revokePath)
	redeemID := e2eMintFromTUI(h, "to redeem", redeemPath)
	if out, err := enrol(redeemPath, "redeemed-agent"); err != nil {
		t.Fatalf("enrol with the invite to redeem: %v\n%s", err, out)
	}

	// The list shows both, with their states.
	h.key(runeKey("i"))
	h.until("the invite list", func(m model) bool { return m.op.inv.loaded && !m.op.inv.loading })
	if h.m.op.inv.listErr != "" {
		t.Fatalf("list: %s", h.m.op.inv.listErr)
	}
	stateOf := func(id string) string {
		for _, r := range h.m.op.inv.rows {
			if r.id == id {
				return r.state
			}
		}
		return "(absent)"
	}
	if s := stateOf(revokeID); s != "open" {
		t.Fatalf("invite %s state %q, want open\n%s", revokeID, s, h.m.View())
	}
	if s := stateOf(redeemID); s != "redeemed" {
		t.Fatalf("invite %s state %q, want redeemed\n%s", redeemID, s, h.m.View())
	}
	if v := h.m.View(); !strings.Contains(v, revokeID) || !strings.Contains(v, "to revoke") || !strings.Contains(v, redeemID) {
		t.Fatalf("list view does not show the minted invites:\n%s", v)
	}

	revoke := func(id, reason string) string {
		t.Helper()
		selectInvite(h, id)
		h.key(runeKey("d"))
		h.m.op.inv.revReason = nil
		h.typ(reason)
		h.press(tea.KeyEnter)
		if h.m.op.mode != opRevokeConfirm {
			t.Fatalf("no confirmation step for %s: %s", id, h.m.op.inv.revErr)
		}
		h.key(runeKey("y"))
		h.until("the revoke of "+id, func(m model) bool { return !m.op.inv.revoking && !m.op.inv.loading })
		return h.m.op.inv.outcome
	}

	if out := revoke(revokeID, "e2e revoke"); !strings.Contains(out, "REVOKED invite "+revokeID) {
		t.Fatalf("revoke outcome: %q", out)
	}
	if s := stateOf(revokeID); s != "revoked" {
		t.Fatalf("after revoke the list shows %s as %q, want revoked", revokeID, s)
	}
	if out := revoke(revokeID, "again"); !strings.Contains(out, "ALREADY revoked") || !strings.Contains(out, "e2e revoke") {
		t.Fatalf("second revoke outcome: %q", out)
	}
	if out := revoke(redeemID, "too late"); !strings.Contains(out, "already REDEEMED") || !strings.Contains(out, "keeps its access") {
		t.Fatalf("revoke of a redeemed invite: %q", out)
	}
	if s := stateOf(redeemID); s != "redeemed" {
		t.Fatalf("a refused revoke changed the redeemed invite to %q", s)
	}

	// The revoked invite no longer admits an agent; the bus refuses it as an
	// invite, not for some other reason.
	out, err := enrol(revokePath, "should-not-enrol")
	if err == nil {
		t.Fatalf("enrol with a revoked invite succeeded:\n%s", out)
	}
	if !strings.Contains(out, "refused invite "+revokeID) {
		t.Fatalf("enrol with the revoked invite failed for another reason:\n%s", out)
	}
}
