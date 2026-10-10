package main

import (
	"context"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// TestTUIOperatorAuditPaneEndToEnd is TUI-35's end-to-end proof against a
// RUNNING bus built from this tree: two agents enrolled from invites minted in
// the TUI send a direct message and a two-recipient message (the bus refuses
// broadcasts under signing format v1); the operator opens the audit pane,
// which reads GET /v1/operator/audit through client.(*Operator).Audit, and
// sees both messages' metadata (ids, sender, recipients, size). Neither body is on screen or anywhere in the model. A third message
// sent while the pane is open appears through following.
func TestTUIOperatorAuditPaneEndToEnd(t *testing.T) {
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
	if m.op.auditPane().fetch == nil {
		t.Fatalf("the configured operator view has no audit action (problem %q)", m.op.problem)
	}
	h := &harness{t: t, m: m, msgs: make(chan tea.Msg, 256), done: make(chan struct{})}
	t.Cleanup(func() { close(h.done); h.m.stop() })
	h.m.p.width, h.m.p.height = 240, 60

	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil || m.op.whoErr != "" })
	if h.m.op.whoErr != "" {
		t.Fatalf("whoami: %s", h.m.op.whoErr)
	}
	dir := t.TempDir()
	alicePath, bobPath, carolPath := filepath.Join(dir, "alice.json"), filepath.Join(dir, "bob.json"), filepath.Join(dir, "carol.json")
	e2eMintFromTUI(h, "audit e2e alice", alicePath)
	e2eMintFromTUI(h, "audit e2e bob", bobPath)
	e2eMintFromTUI(h, "audit e2e carol", carolPath)
	alice, aliceID, _ := enrolE2E(t, alicePath, "alice")
	_, bobID, _ := enrolE2E(t, bobPath, "bob")
	_, carolID, _ := enrolE2E(t, carolPath, "carol")

	ctx := context.Background()
	const dmBody, bcBody, laterBody = "AUDIT-E2E-BODY-direct-7c1f", "AUDIT-E2E-BODY-two-91aa", "AUDIT-E2E-BODY-later-3e0d"
	dm, err := alice.Send(ctx, client.SendOptions{To: bobID.AgentID, Body: []byte(dmBody)})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	bc, err := alice.Send(ctx, client.SendOptions{Recipients: []string{bobID.AgentID, carolID.AgentID}, Body: []byte(bcBody)})
	if err != nil {
		t.Fatalf("send to two: %v", err)
	}

	h.key(runeKey(opAuditKey))
	h.until("both messages in the pane", func(m model) bool {
		st := m.op.auditPane()
		if st.err != "" {
			t.Fatalf("the audit read failed: %s -- %s\n%s", st.err, st.remedy, m.View())
		}
		v := m.View()
		return !st.loading && strings.Contains(v, dm.MessageID) && strings.Contains(v, bc.MessageID)
	})
	v := h.m.View()
	for _, want := range []string{
		"audit trail of https://" + bus.addr,
		"#" + itoa(dm.Seq) + "  " + aliceID.AgentID + " -> " + bobID.AgentID + "  " + itoa(uint64(len(dmBody))) + "B  " + dm.MessageID,
		"#" + itoa(bc.Seq) + "  " + aliceID.AgentID + " -> " + bobID.AgentID + ", " + carolID.AgentID + "  " + itoa(uint64(len(bcBody))) + "B  " + bc.MessageID,
		"stop: end",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("view lacks %q:\n%s", want, v)
		}
	}
	// The selected (newest) entry in full: the two-recipient message, with
	// the audit record's content hash. That hash covers the bus's canonical
	// signed form (internal/hub/audit.go auditContentHash), not the raw body,
	// so it is checked for shape only.
	if !strings.Contains(v, "message id   "+bc.MessageID) || !regexp.MustCompile(`signed hash  [0-9a-f]{64}  \(SHA-256 of the signed canonical message bytes`).MatchString(v) {
		t.Errorf("the selected entry is not the two-recipient message in full:\n%s", v)
	}

	// Following: a message sent while the pane is open appears.
	// Reopen with a short interval, so the new tick chain uses it.
	h.press(tea.KeyEsc)
	h.m.op.auditPane().interval = 50 * time.Millisecond
	h.key(runeKey(opAuditKey))
	// The re-open's own read finishes before the send, so only a refresh
	// tick can bring the later message in.
	h.until("the re-open's read", func(m model) bool { st := m.op.auditPane(); return !st.loading && st.page != nil })
	later, err := alice.Send(ctx, client.SendOptions{To: bobID.AgentID, Body: []byte(laterBody)})
	if err != nil {
		t.Fatalf("send: %v", err)
	}
	h.until("the later message by following", func(m model) bool { return strings.Contains(m.View(), later.MessageID) })

	v = h.m.View()
	for _, body := range []string{dmBody, bcBody, laterBody} {
		if strings.Contains(v, body) {
			t.Fatalf("a message body is on screen: %q\n%s", body, v)
		}
		if modelHolds(h.m, body) {
			t.Fatalf("the model holds a message body: %q", body)
		}
	}
}

func itoa(n uint64) string { return strconv.FormatUint(n, 10) }
