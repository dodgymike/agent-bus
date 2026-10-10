package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// TestTUIOperatorStatusPaneEndToEnd is TUI-22's end-to-end proof against a
// RUNNING bus built from this tree: the operator opens the status pane from
// the TUI model, the bus answers GET /v1/operator/status through
// client.(*Operator).Status, and the pane shows the bus's own id, at least
// one operator session (its own), and a wired invite section. After an
// invite is minted from the TUI, r shows the invite count one higher. The
// TUI's package guard keeps this test on the client package rather than
// hand-written HTTP.
func TestTUIOperatorStatusPaneEndToEnd(t *testing.T) {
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
	if m.op.statusPane().fetch == nil {
		t.Fatalf("the configured operator view has no status action (problem %q)", m.op.problem)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })
	h.m.p.width, h.m.p.height = 200, 60

	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil || m.op.whoErr != "" })
	if h.m.op.whoErr != "" {
		t.Fatalf("whoami: %s", h.m.op.whoErr)
	}

	load := func(what string) *client.OperatorStatus {
		t.Helper()
		h.until(what, func(m model) bool {
			st := m.op.statusPane()
			return !st.loading && (st.status != nil || st.err != "")
		})
		st := h.m.op.statusPane()
		if st.err != "" {
			t.Fatalf("%s: the status call failed: %s -- %s\n%s", what, st.err, st.remedy, h.m.View())
		}
		return st.status
	}

	h.key(runeKey(opStatusKey))
	s := load("the first status read")
	busID := strings.SplitN(strings.TrimPrefix(op.operatorID, "op:"), ".", 2)[0]
	if s.BusID == "" || s.BusID != busID {
		t.Fatalf("status bus_id %q, want %q (from the operator id %q)", s.BusID, busID, op.operatorID)
	}
	if s.OperatorSessions < 1 {
		t.Fatalf("operator_sessions %d; the operator's own session should count", s.OperatorSessions)
	}
	if s.Invites == nil {
		t.Fatal("the bus did not report its invite section; this bus redeems invites")
	}
	v := h.m.View()
	for _, want := range []string{"bus status of https://" + bus.addr, "bus id             " + busID, "operator sessions", "no records discarded at startup"} {
		if !strings.Contains(v, want) {
			t.Errorf("view lacks %q:\n%s", want, v)
		}
	}
	before := s.Invites.Retained

	// Mint from the home screen, then refresh the pane with r.
	h.key(tea.KeyMsg{Type: tea.KeyEsc})
	e2eMintFromTUI(h, "status e2e", filepath.Join(t.TempDir(), "invite.json"))
	h.key(runeKey(opStatusKey))
	if !h.m.op.statusPane().shown {
		t.Fatalf("s did not reopen the status pane:\n%s", h.m.View())
	}
	load("the status read after a mint")
	h.key(runeKey("r"))
	s = load("the refresh")
	if s.Invites == nil || s.Invites.Retained != before+1 {
		t.Fatalf("invites retained after a mint: %+v, want %d", s.Invites, before+1)
	}
}
