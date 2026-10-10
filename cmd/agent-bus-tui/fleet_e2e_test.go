package main

import (
	"context"
	"net"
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
)

// hangListener accepts TCP connections on addr and never answers: no TLS
// ServerHello, no bytes at all, and the connection is held open. A refused
// connection is the easy case and fails fast; this one only ends at the
// caller's deadline, which is the path the fleet's per-bus timeout exists for.
func hangListener(t *testing.T, addr string) {
	t.Helper()
	var ln net.Listener
	var err error
	for deadline := time.Now().Add(10 * time.Second); ; {
		if ln, err = net.Listen("tcp", addr); err == nil || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("hang listener on %s: %v", addr, err)
	}
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	})
}

// enrolThenWedge starts a second real bus, enrols an identity on it, stops it
// and puts a hang listener on its address. The identity directory is a
// genuine one — URL and pinned certificate recorded at enrolment — so the
// fleet client dials exactly as it would a bus that has wedged.
func enrolThenWedge(t *testing.T, bin, extraDir string) (identityDir, pin string) {
	t.Helper()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := e2eBus{bin: bin, addr: probe.Addr().String(), dataDir: t.TempDir()}
	_ = probe.Close()

	prime, primeErr := b.start(t)
	_ = prime.Process.Signal(syscall.SIGTERM)
	if err := prime.Wait(); err != nil {
		t.Fatalf("priming server exited badly: %v\n%s", err, primeErr.String())
	}
	var invs []string
	for i := 0; i < 2; i++ {
		out, err := exec.Command(bin, "invite", "mint", "-data-dir", b.dataDir,
			"-bus-address", "https://"+b.addr, "-ttl", "1h", "-label", "fleet e2e", "-json").Output()
		if err != nil {
			t.Fatalf("invite mint: %v\n%s", err, out)
		}
		inv := filepath.Join(t.TempDir(), "invite.json")
		if err := os.WriteFile(inv, out, 0o600); err != nil {
			t.Fatal(err)
		}
		invs = append(invs, inv)
	}
	srv, _ := b.start(t)
	_, id, dir := enrolE2E(t, invs[0], "wedged")
	enrolInto(t, extraDir, invs[1], "second-bus")
	_ = srv.Process.Signal(syscall.SIGTERM)
	_ = srv.Wait()
	hangListener(t, b.addr)
	if len(id.BusFingerprints) != 1 {
		t.Fatalf("enrolled identity has pins %v", id.BusFingerprints)
	}
	return dir, id.BusFingerprints[0]
}

// enrolInto enrols one identity from invitePath into the store at dir.
func enrolInto(t *testing.T, dir, invitePath, name string) {
	t.Helper()
	c, err := client.New(client.Config{IdentityDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	inv, err := client.LoadInviteFile(invitePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Enrol(context.Background(), client.EnrolOptions{Name: name, Invite: inv, Save: true, MakeCurrent: true}); err != nil {
		t.Fatalf("enrol %s into %s: %v", name, dir, err)
	}
}

// TestTUIFleetRealBusAndHungEndpoint drives the fleet view, loaded from a real
// 0600 config file, against one real bus and one endpoint that accepts the
// connection and never answers. The real bus is polled and redrawn repeatedly
// while the hung bus's call is outstanding; the hung bus is then shown as
// unreachable at its deadline, not as an absence.
func TestTUIFleetRealBusAndHungEndpoint(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a real bus; skipped under -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	bus, invites := startE2EBus(t, 2)
	_, liveID, liveDir := enrolE2E(t, invites[0], "fleet-console")
	// multiDir ends up holding identities for two buses: one is enrolled
	// here, one on the second bus inside enrolThenWedge.
	multiDir := t.TempDir()
	enrolInto(t, multiDir, invites[1], "first-bus")
	hungDir, hungPin := enrolThenWedge(t, bus.bin, multiDir)
	if liveDir == hungDir {
		t.Fatal("test setup: identity directories coincide")
	}

	cfgPath := writeFleetConfig(t, t.TempDir(), `{"version":1,"buses":[`+
		`{"name":"wedged","identity_dir":"`+hungDir+`","bus_fingerprint":"`+hungPin+`"},`+
		`{"name":"live","identity_dir":"`+liveDir+`","bus_fingerprint":"`+liveID.BusFingerprints[0]+`"}]}`, 0o600)
	cfg, err := loadFleetConfig(cfgPath, filepath.Join(t.TempDir(), "own"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	// Environment that would redirect an ApplyEnv-built client. The fleet
	// builds each member from its config entry alone, so none of it applies.
	t.Setenv(client.EnvBusURL, "https://127.0.0.1:1")
	t.Setenv(client.EnvBusFingerprint, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	t.Setenv(client.EnvIdentityDir, hungDir)
	members := openFleetMembers(cfg)
	for _, m := range members {
		if m.setupErr != "" {
			t.Fatalf("member %s: %s", m.name, m.setupErr)
		}
	}
	// A config pin the identity does not accept is a setup error: the
	// member is never polled (DECISIONS ADMIN-4 items 3 and 5).
	wrong := openFleetMember(fleetConfigEntry{Name: "wrongpin", IdentityDir: liveDir, BusFingerprint: fleetTestPin})
	if wrong.bus != nil || !strings.Contains(wrong.setupErr, "bus_fingerprint in the fleet config") {
		t.Fatalf("a disagreeing config pin was not refused at setup: bus=%v setupErr=%q", wrong.bus, wrong.setupErr)
	}

	// A store holding identities for two buses shares one client
	// certificate between them, and is refused at setup.
	multi := openFleetMember(fleetConfigEntry{Name: "multi", IdentityDir: multiDir, BusFingerprint: liveID.BusFingerprints[0], AgentID: "first-bus"})
	if multi.bus != nil || !strings.Contains(multi.setupErr, "holds identities for 2 buses") {
		t.Fatalf("a store with identities for two buses was not refused: bus=%v setupErr=%q", multi.bus, multi.setupErr)
	}
	if members[1].busURL != liveID.BusURL || members[1].agentID != liveID.AgentID {
		t.Fatalf("environment reached a fleet member: url=%q agent=%q, want %q %q", members[1].busURL, members[1].agentID, liveID.BusURL, liveID.AgentID)
	}

	const hungDeadline = 3 * time.Second
	h := fleetHarness(t, members, hungDeadline, 200*time.Millisecond)
	start := time.Now()
	h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'6'}})

	h.until("the live bus to complete 3 polls", func(m model) bool { return m.fleet.members[1].polls >= 3 })
	if h.m.fleet.members[0].inFlight.IsZero() || h.m.fleet.members[0].errMsg != "" {
		t.Fatalf("the hung endpoint's call is not outstanding after %v: %+v", time.Since(start), h.m.fleet.members[0])
	}
	v := h.m.View()
	if !strings.Contains(v, "agents 2") || !strings.Contains(v, liveID.BusID) {
		t.Fatalf("the live bus is not shown with its roster and bus id:\n%s", v)
	}

	h.until("the hung endpoint to fail at its deadline", func(m model) bool { return m.fleet.members[0].errMsg != "" })
	if took := time.Since(start); took < hungDeadline-500*time.Millisecond || took > hungDeadline+5*time.Second {
		t.Fatalf("the hung call ended after %v; want about its %v deadline", took, hungDeadline)
	}
	if !strings.Contains(h.m.View(), "UNREACHABLE") {
		t.Fatalf("the hung bus is not shown as unreachable:\n%s", h.m.View())
	}
	before := h.m.fleet.members[1].polls
	h.until("the live bus to keep polling after the hung call failed", func(m model) bool { return m.fleet.members[1].polls > before })
}

// TestTUIFleetShowsHealthAndVersion drives the fleet view against a real
// client.Client/server pair and asserts a fleet row renders the real bus's
// actual advertised health status and version (ADMIN-13), not a fake. The
// locally built test binary (startE2EBus, no ldflags) reports health "ok"
// (internal/httpapi/server.go's healthz handler) and the "dev" default from
// cmd/agent-bus/main.go's unset version variable; both are asserted as the
// literal values observed, not assumed in advance.
func TestTUIFleetShowsHealthAndVersion(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a real bus; skipped under -short")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go toolchain not on PATH")
	}
	_, invites := startE2EBus(t, 1)
	liveClient, liveID, _ := enrolE2E(t, invites[0], "fleet-console")

	h := fleetHarness(t, []fleetMember{
		{name: "live", bus: liveClient, busID: liveID.BusID, agentID: liveID.AgentID},
	}, 5*time.Second, time.Hour)
	h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'6'}})
	h.until("the live bus to complete a poll", func(m model) bool { return m.fleet.members[0].polls >= 1 })

	v := h.m.View()
	if !strings.Contains(v, "health ok") {
		t.Fatalf("the real bus's health status is not shown:\n%s", v)
	}
	if !strings.Contains(v, "vdev") {
		t.Fatalf("the real bus's version is not shown:\n%s", v)
	}

	// An unreachable row must not keep showing this bus's last health/
	// version once it stops answering (ADMIN-13 fix 2): simulate that by
	// recording an error directly on the member and re-rendering, the same
	// path pollDone takes on a later Agents failure.
	h.m.fleet.members[0].errMsg = "simulated dial failure"
	h.m.fleet.members[0].errAt = time.Now()
	v = h.m.View()
	if !strings.Contains(v, "UNREACHABLE") {
		t.Fatalf("the row is not shown as unreachable once errMsg is set:\n%s", v)
	}
	if strings.Contains(v, "health ok") || strings.Contains(v, "vdev") {
		t.Fatalf("an unreachable row still shows the real bus's prior health/version:\n%s", v)
	}
}
