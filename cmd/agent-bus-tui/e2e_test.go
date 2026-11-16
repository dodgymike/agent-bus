package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/buscert"
)

// lockedBuffer is written by os/exec's copier goroutine while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// e2eBus is a real agent-bus server process on a loopback port.
type e2eBus struct {
	bin, addr, dataDir string
}

// startE2EBus builds cmd/agent-bus, primes its data directory so it has a
// certificate, mints n invites with the bus stopped (invite mint takes the
// directory lock a running bus holds), then starts the bus. The same sequence
// as cmd/agent-busctl's TestCLIEnrolEndToEnd.
func startE2EBus(t *testing.T, n int) (bus e2eBus, invites []string) {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	bus.bin = filepath.Join(t.TempDir(), "agent-bus-test-server")
	build := exec.Command("go", "build", "-o", bus.bin, "./cmd/agent-bus")
	build.Dir = repoRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("building ./cmd/agent-bus: %v\n%s", err, out)
	}
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	bus.addr = probe.Addr().String()
	_ = probe.Close()
	bus.dataDir = t.TempDir()

	prime, primeErr := bus.start(t)
	_ = prime.Process.Signal(syscall.SIGTERM)
	if err := prime.Wait(); err != nil {
		t.Fatalf("priming server exited badly: %v\n%s", err, primeErr.String())
	}

	for i := 0; i < n; i++ {
		out, err := exec.Command(bus.bin, "invite", "mint", "-data-dir", bus.dataDir,
			"-bus-address", "https://"+bus.addr, "-ttl", "1h", "-label", "tui e2e", "-json").Output()
		if err != nil {
			t.Fatalf("invite mint: %v\n%s", err, out)
		}
		p := filepath.Join(t.TempDir(), "invite.json")
		if err := os.WriteFile(p, out, 0o600); err != nil {
			t.Fatal(err)
		}
		invites = append(invites, p)
	}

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
	return bus, invites
}

// start runs the server and waits until /healthz answers over TLS verified
// against the certificate the bus wrote to its data directory.
func (b e2eBus) start(t *testing.T) (*exec.Cmd, *lockedBuffer) {
	t.Helper()
	cmd := exec.Command(b.bin, "-listen", b.addr, "-data-dir", b.dataDir, "-log-level", "error")
	stderr := &lockedBuffer{}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if ok := b.healthy(); ok {
			return cmd, stderr
		}
		time.Sleep(50 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	t.Fatalf("bus never became healthy; stderr:\n%s", stderr.String())
	return nil, nil
}

func (b e2eBus) healthy() bool {
	pemBytes, err := os.ReadFile(filepath.Join(b.dataDir, buscert.CertFileName))
	if err != nil {
		return false
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return false
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return false
	}
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	hc := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
	}}
	resp, err := hc.Get("https://" + b.addr + "/healthz")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func enrolE2E(t *testing.T, invitePath, name string) (*client.Client, client.Identity, string) {
	t.Helper()
	dir := t.TempDir()
	c, err := client.New(client.Config{IdentityDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := client.LoadInviteFile(invitePath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Enrol(context.Background(), client.EnrolOptions{Name: name, Invite: inv, Save: true, MakeCurrent: true})
	if err != nil {
		t.Fatalf("enrol %s: %v", name, err)
	}
	return c, res.Identity, dir
}

// pinE2EPeer pins sender's messaging key in the trust store under readerDir
// (SIGN-9: only a pinned sender's messages are delivered). The key comes from
// the sender's own client, the test's out-of-band channel.
func pinE2EPeer(t *testing.T, readerDir string, sender *client.Client, senderID client.Identity) {
	t.Helper()
	_, enc, err := sender.MessagingPublicKey()
	if err != nil {
		t.Fatalf("messaging key of %s: %v", senderID.AgentID, err)
	}
	pub, err := base64.StdEncoding.DecodeString(enc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.NewDirKeyRing(filepath.Join(readerDir, client.TrustedKeysDirName)).PinIfAbsent(senderID.AgentID, pub); err != nil {
		t.Fatalf("pinning %s: %v", senderID.AgentID, err)
	}
}

// TestTUIEndToEndParticipant drives the participant model against a real
// agent-bus process: an agent DMs the TUI's identity and the message appears
// in the inbox through client.Watch; the human replies from the composer and
// the agent reads the reply off the bus; the TUI's read cursor is persisted in
// its identity store.
func TestTUIEndToEndParticipant(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a real bus; skipped under -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	_, invites := startE2EBus(t, 2)
	agent, agentID, agentDir := enrolE2E(t, invites[0], "agent")
	human, humanID, humanDir := enrolE2E(t, invites[1], "human")
	pinE2EPeer(t, humanDir, agent, agentID)
	pinE2EPeer(t, agentDir, human, humanID)

	m, err := newModel(func(k string) (string, bool) {
		if k == client.EnvIdentityDir {
			return humanDir, true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("newModel: %v", err)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })
	h.exec(h.m.Init())

	ctx := context.Background()
	if _, err := agent.Send(ctx, client.SendOptions{To: humanID.AgentID, Body: []byte("status please")}); err != nil {
		t.Fatalf("agent send: %v", err)
	}
	h.until("the agent's DM in the TUI inbox", func(m model) bool {
		for _, e := range m.p.inbox {
			if e.from == agentID.AgentID && string(e.body) == "status please" {
				return true
			}
		}
		return false
	})
	if !strings.Contains(h.m.View(), "status please") {
		t.Fatalf("inbox view does not show the message:\n%s", h.m.View())
	}

	// Reply from the inbox selection (the newest message).
	h.press(tea.KeyEnter)
	if h.m.p.draft.to.id != agentID.AgentID {
		t.Fatalf("reply target %q, want %q", h.m.p.draft.to.id, agentID.AgentID)
	}
	h.typ("all green")
	h.press(tea.KeyEnter)
	h.until("the reply to be accepted", func(m model) bool { return !m.p.sending && m.p.status != "sending…" })
	if !strings.HasPrefix(h.m.p.status, "sent ") {
		t.Fatalf("reply failed: %s", h.m.p.status)
	}

	got := false
	cursor := ""
	for deadline := time.Now().Add(15 * time.Second); !got && time.Now().Before(deadline); {
		b, err := agent.Read(ctx, client.ReadOptions{Cursor: cursor, Wait: 2 * time.Second})
		if err != nil {
			t.Fatalf("agent read: %v", err)
		}
		cursor = b.Cursor
		for _, msg := range b.Messages {
			if msg.From == humanID.AgentID && string(msg.Body) == "all green" {
				got = true
			}
		}
	}
	if !got {
		t.Fatalf("the agent never received the TUI's reply")
	}

	hc, err := client.New(client.Config{IdentityDir: humanDir})
	if err != nil {
		t.Fatal(err)
	}
	// Polled, not driven by model messages: the watch persists the cursor
	// after the handler returns, and no further message need follow.
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		c, err := hc.Store().Cursor(humanID.AgentID, humanID.BusID)
		if err == nil && c != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the TUI's watch never persisted a read cursor in its identity store (err %v)", err)
		}
	}
}
