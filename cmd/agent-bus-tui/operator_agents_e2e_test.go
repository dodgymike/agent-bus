package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// persistedSessionToken returns the token in the persisted session file of
// agentID under dir ("" when there is none). The file is client/sessionstore.go's
// session-<agent-id>.json; it is found by walking dir so this test does not
// depend on where in the identity directory the store keeps it.
func persistedSessionToken(t *testing.T, dir, agentID string) string {
	t.Helper()
	var tok string
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || info.Name() != "session-"+agentID+".json" {
			return nil
		}
		body, rerr := os.ReadFile(path)
		if rerr != nil {
			t.Fatalf("reading %s: %v", path, rerr)
		}
		var doc struct {
			Token string `json:"token"`
		}
		if jerr := json.Unmarshal(body, &doc); jerr != nil {
			t.Fatalf("%s is not a session file: %v", path, jerr)
		}
		tok = doc.Token
		return nil
	})
	return tok
}

// TestTUIOperatorClearSessionsEndToEnd is TUI-34's end-to-end proof against a
// RUNNING bus: an agent enrolled with a TUI-minted invite holds a session;
// the operator clears it from the TUI model (typed id, y); the bus reports the
// one session dropped; and the agent's OLD token is refused: a fresh client
// that loads it from the persisted session file has to handshake again, where
// the same step before the clear reused it. An unknown agent is refused with
// its reason.
//
// Why the token comparison proves the 401: client.authorizedRequest re-runs
// the handshake only when the bus answers KindAuth (401) or when the session
// is past its refresh point, and the control step shows the second does not
// apply. The TUI's package guard keeps this test on the client package rather
// than hand-written HTTP.
func TestTUIOperatorClearSessionsEndToEnd(t *testing.T) {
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
	if m.op.agentActions().clear == nil {
		t.Fatalf("the configured operator view has no clear-sessions action (problem %q)", m.op.problem)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })
	h.m.p.width, h.m.p.height = 200, 40

	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil || m.op.whoErr != "" })
	if h.m.op.whoErr != "" {
		t.Fatalf("whoami: %s", h.m.op.whoErr)
	}
	invitePath := filepath.Join(t.TempDir(), "invite.json")
	e2eMintFromTUI(h, "clear-sessions e2e", invitePath)

	// The agent: its own identity directory, sessions persisted so the
	// token can be observed between "processes".
	ctx := context.Background()
	agentDir := t.TempDir()
	newAgent := func() *client.Client {
		t.Helper()
		c, err := client.New(client.Config{IdentityDir: agentDir, PersistSession: true})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	inv, err := client.LoadInviteFile(invitePath)
	if err != nil {
		t.Fatal(err)
	}
	res, err := newAgent().Enrol(ctx, client.EnrolOptions{Name: "stuck", Invite: inv, Save: true, MakeCurrent: true})
	if err != nil {
		t.Fatalf("enrol: %v", err)
	}
	agentID := res.Identity.AgentID
	if _, err := newAgent().Agents(ctx); err != nil {
		t.Fatalf("the agent's first authenticated call: %v", err)
	}
	oldToken := persistedSessionToken(t, agentDir, agentID)
	if oldToken == "" {
		t.Fatal("the agent persisted no session; the token cannot be observed")
	}
	// Control: before the clear, a fresh client reuses the persisted token.
	if _, err := newAgent().Agents(ctx); err != nil {
		t.Fatalf("control call: %v", err)
	}
	if tok := persistedSessionToken(t, agentDir, agentID); tok != oldToken {
		t.Fatal("control: a fresh client replaced a live persisted token; the comparison below would prove nothing")
	}

	clear := func(id string) string {
		t.Helper()
		st := h.m.op.agentActions()
		if !st.onScreen() {
			h.key(runeKey(opClearSessionsKey))
		}
		for len(h.m.op.agentActions().id) > 0 {
			h.press(tea.KeyBackspace)
		}
		h.typ(id)
		h.press(tea.KeyEnter)
		if s := h.m.op.agentActions(); s.screen != opAgentConfirm {
			t.Fatalf("no confirmation for %s: %s", id, s.idErr)
		}
		h.key(runeKey("y"))
		h.until("the clear of "+id, func(m model) bool { return !m.op.agentActions().sending })
		return h.m.op.agentActions().outcome
	}

	out := clear(agentID)
	if !strings.Contains(out, "CLEARED") || !strings.Contains(out, agentID) || !strings.Contains(out, "1 active session(s)") {
		t.Fatalf("clear outcome: %q\n%s", out, h.m.View())
	}
	if modelHolds(h.m, oldToken) || strings.Contains(h.m.View(), oldToken) {
		t.Fatal("the agent's session token reached the TUI model or screen")
	}

	// The old token is refused: a fresh client presenting it must handshake
	// again, and then it is served.
	if _, err := newAgent().Agents(ctx); err != nil {
		t.Fatalf("the agent's call after the clear (it should re-handshake and be served): %v", err)
	}
	newToken := persistedSessionToken(t, agentDir, agentID)
	if newToken == "" || newToken == oldToken {
		t.Fatalf("after the clear the agent has no new token (empty: %v) or kept its old one: the bus did not refuse the old token", newToken == "")
	}

	// An agent the bus does not have: refused with the reason.
	ghost := strings.SplitN(agentID, ".", 2)[0] + ".ghost-77"
	if out := clear(ghost); !strings.Contains(out, ghost) || !strings.Contains(out, "no enrolled agent") {
		t.Fatalf("unknown-agent outcome: %q", out)
	}
}
