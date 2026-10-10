package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// TestTUIOperatorRemoveAgentEndToEnd is TUI-33's end-to-end proof against a
// RUNNING bus: an agent enrolled with a TUI-minted invite is served; the
// operator removes it from the TUI model (typed id, reason, id typed again);
// the agent is then refused; removing it again reports it already left the
// roster; an unknown id is refused with its reason; and re-enrolling the same
// name with a new invite gets a DIFFERENT id (invariant 1: ids are never
// reissued). The TUI's package guard keeps this test on the client package
// rather than hand-written HTTP.
func TestTUIOperatorRemoveAgentEndToEnd(t *testing.T) {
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
	if m.op.agentActions().remove == nil {
		t.Fatalf("the configured operator view has no remove action (problem %q)", m.op.problem)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })
	h.m.p.width, h.m.p.height = 200, 40

	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil || m.op.whoErr != "" })
	if h.m.op.whoErr != "" {
		t.Fatalf("whoami: %s", h.m.op.whoErr)
	}

	ctx := context.Background()
	// enrol mints an invite from the TUI and enrols name with it in a fresh
	// identity directory; it returns the agent's id and a client factory.
	enrol := func(label, name string) (string, func() *client.Client) {
		t.Helper()
		invitePath := filepath.Join(t.TempDir(), "invite.json")
		e2eMintFromTUI(h, label, invitePath)
		dir := t.TempDir()
		newAgent := func() *client.Client {
			t.Helper()
			c, err := client.New(client.Config{IdentityDir: dir})
			if err != nil {
				t.Fatal(err)
			}
			return c
		}
		inv, err := client.LoadInviteFile(invitePath)
		if err != nil {
			t.Fatal(err)
		}
		res, err := newAgent().Enrol(ctx, client.EnrolOptions{Name: name, Invite: inv, Save: true, MakeCurrent: true})
		if err != nil {
			t.Fatalf("enrol %s: %v", name, err)
		}
		return res.Identity.AgentID, newAgent
	}

	agentID, agent := enrol("remove e2e", "doomed")
	live := agent() // holds a session across the removal
	if _, err := live.Agents(ctx); err != nil {
		t.Fatalf("the agent's first authenticated call: %v", err)
	}

	remove := func(id, reason string) string {
		t.Helper()
		if !h.m.op.agentActions().rm.onScreen() {
			h.key(runeKey(opRemoveAgentKey))
		}
		fillRemove(h, id, reason)
		if st := removePane(h.m); st.screen != opAgentConfirm {
			t.Fatalf("no confirmation for %s: %q %q", id, st.idErr, st.reasonErr)
		}
		h.typ(id)
		h.press(tea.KeyEnter)
		h.until("the removal of "+id, func(m model) bool { return !removePane(m).sending && removePane(m).screen == opAgentInput })
		return removePane(h.m).outcome
	}

	out := remove(agentID, "e2e: decommissioned")
	if !strings.Contains(out, "REMOVED") || !strings.Contains(out, agentID) || !strings.Contains(out, "never reused") {
		t.Fatalf("remove outcome: %q\n%s", out, h.m.View())
	}

	// The agent is refused as unauthenticated: on its live session (whose
	// token the removal dropped, so it re-handshakes) and on a fresh client.
	for name, c := range map[string]*client.Client{"live": live, "fresh": agent()} {
		_, err := c.Agents(ctx)
		if err == nil {
			t.Fatalf("%s client: the removed agent was still served", name)
		}
		if client.KindOf(err) != client.KindAuth {
			t.Fatalf("%s client: the removed agent was refused for another reason (kind %v): %v", name, client.KindOf(err), err)
		}
	}

	// Again: conclusive, nothing written.
	if out := remove(agentID, "e2e: decommissioned"); !strings.Contains(out, "already left the roster") {
		t.Fatalf("second removal outcome: %q", out)
	}

	// An agent the bus never had: refused with the reason.
	ghost := strings.SplitN(agentID, ".", 2)[0] + ".ghost-77"
	if out := remove(ghost, "e2e: typo"); !strings.Contains(out, ghost) || !strings.Contains(out, "never had an agent") {
		t.Fatalf("unknown-agent outcome: %q", out)
	}

	// Re-enrolling the same name needs a new invite and gets a new id.
	h.press(tea.KeyEsc) // back to the operator home screen for the mint
	newID, again := enrol("remove e2e again", "doomed")
	if newID == agentID {
		t.Fatalf("re-enrolling %q was given the removed id %s again", "doomed", agentID)
	}
	if _, err := again().Agents(ctx); err != nil {
		t.Fatalf("the re-enrolled agent %s is not served: %v", newID, err)
	}
}
