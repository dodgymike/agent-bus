package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// fakeInviteAdmin stands in for client.(*Operator).ListInvites and
// RevokeInvite.
type fakeInviteAdmin struct {
	mu        sync.Mutex
	invites   []client.OperatorInvite
	listErr   error
	listCalls int
	revokes   []fakeRevokeCall
	answers   []fakeRevokeAnswer
}

type fakeRevokeCall struct{ id, reason string }

type fakeRevokeAnswer struct {
	rev client.OperatorInviteRevocation
	err error
}

func (f *fakeInviteAdmin) list(context.Context) ([]client.OperatorInvite, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return append([]client.OperatorInvite(nil), f.invites...), nil
}

func (f *fakeInviteAdmin) revoke(_ context.Context, id, reason string) (client.OperatorInviteRevocation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revokes = append(f.revokes, fakeRevokeCall{id, reason})
	if len(f.answers) == 0 {
		return client.OperatorInviteRevocation{}, errors.New("fakeInviteAdmin: no answer queued")
	}
	a := f.answers[0]
	f.answers = f.answers[1:]
	return a.rev, a.err
}

func (f *fakeInviteAdmin) counts() (lists, revokes int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls, len(f.revokes)
}

func (f *fakeInviteAdmin) lastRevoke() fakeRevokeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.revokes) == 0 {
		return fakeRevokeCall{}
	}
	return f.revokes[len(f.revokes)-1]
}

// invitesHarness is operatorHarness with the list and revoke actions wired to
// fa.
func invitesHarness(t *testing.T, fa *fakeInviteAdmin) *harness {
	t.Helper()
	h := operatorHarness(t, &fakeOpConn{me: client.OperatorWhoAmI{OperatorID: "op:bus-x.alice-1", ExpiresAt: time.Now().Add(time.Hour)}}, nil)
	h.m.op.list, h.m.op.revoke = fa.list, fa.revoke
	h.m.p.width, h.m.p.height = 200, 40
	return h
}

// openInvites opens the operator view and its invite list, and waits for the
// first load.
func openInvites(h *harness, fa *fakeInviteAdmin) {
	h.t.Helper()
	h.key(runeKey("5"))
	h.until("whoami", func(m model) bool { return m.op.who != nil })
	before, _ := fa.counts()
	h.key(runeKey("i"))
	h.until("the invite list to load", func(m model) bool {
		n, _ := fa.counts()
		return n > before && !m.op.inv.loading
	})
}

func testInvites() []client.OperatorInvite {
	t0 := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	return []client.OperatorInvite{
		{InviteID: "inv-aaaaaaaaaaaaaaaa", BusID: "bus-x", Label: "old one", State: "redeemed",
			CreatedAt: t0, ExpiresAt: t0.Add(24 * time.Hour), MintedBy: "op:bus-x.alice-1",
			RedeemedAt: t0.Add(time.Hour), RedeemedBy: "bus-x.worker-1\x1b[2J"},
		{InviteID: "inv-bbbbbbbbbbbbbbbb", BusID: "bus-x", Label: "gone\x1b[31m red", State: "revoked",
			CreatedAt: t0.Add(time.Minute), ExpiresAt: t0.Add(24 * time.Hour), MintedBy: "op:bus-x.mallory\x1b]0;x\x07",
			RevokedAt: t0.Add(2 * time.Hour), RevokedReason: "leaked\x1b]0;pwned\x07"},
		{InviteID: "inv-cccccccccccccccc", BusID: "bus-x", Label: "for ci", State: "open",
			CreatedAt: t0.Add(2 * time.Minute), ExpiresAt: t0.Add(48 * time.Hour), MintedBy: "op:bus-x.alice-1"},
	}
}

func revokedAnswer(inv client.OperatorInvite, reason string, already bool) fakeRevokeAnswer {
	inv.State, inv.RevokedReason, inv.RevokedAt = "revoked", reason, time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC)
	return fakeRevokeAnswer{rev: client.OperatorInviteRevocation{Invite: inv, AlreadyRevoked: already}}
}

// selectInvite moves the selection to id.
func selectInvite(h *harness, id string) {
	h.t.Helper()
	h.press(tea.KeyHome)
	for i := 0; i < len(h.m.op.inv.rows); i++ {
		if r, ok := h.m.op.selectedInvite(); ok && r.id == id {
			return
		}
		h.press(tea.KeyDown)
	}
	h.t.Fatalf("could not select %s", id)
}

// TestTUIOperatorInvitesListRevoke is INVMINT-11's model proof: the operator
// view lists the bus's invites (ids, labels, states; every bus-supplied string
// through client.TerminalSafe; nothing secret, because the client type has no
// secret field), and revokes the selected one only after a REQUIRED reason and
// an explicit y confirmation, telling each outcome apart.
func TestTUIOperatorInvitesListRevoke(t *testing.T) {
	t.Run("list renders ids labels and states, terminal-safe", func(t *testing.T) {
		fa := &fakeInviteAdmin{invites: testInvites()}
		h := invitesHarness(t, fa)
		openInvites(h, fa)
		if h.m.op.mode != opInvites {
			t.Fatalf("i did not open the invite list (mode %v)", h.m.op.mode)
		}
		v := h.m.View()
		for _, want := range []string{
			"inv-aaaaaaaaaaaaaaaa", "inv-bbbbbbbbbbbbbbbb", "inv-cccccccccccccccc",
			"redeemed", "revoked", "open", "old one", "for ci",
			"3 invites",
		} {
			if !strings.Contains(v, want) {
				t.Errorf("list view missing %q:\n%s", want, v)
			}
		}
		if strings.ContainsAny(v, "\x1b\x07") {
			t.Fatalf("a bus-supplied control character reached the screen:\n%q", v)
		}
		for _, banned := range []string{"secret", "digest"} {
			if strings.Contains(strings.ToLower(v), banned) {
				t.Errorf("the invite list mentions %q:\n%s", banned, v)
			}
		}
		// Newest first, so the invite just minted is at the top and selected.
		if r, ok := h.m.op.selectedInvite(); !ok || r.id != "inv-cccccccccccccccc" {
			t.Fatalf("selection after load = %+v, want the newest invite", r)
		}
		// The selected invite's details include who redeemed / why revoked.
		selectInvite(h, "inv-aaaaaaaaaaaaaaaa")
		if v := h.m.View(); !strings.Contains(v, "redeemed by bus-x.worker-1") || strings.ContainsAny(v, "\x1b\x07") {
			t.Fatalf("redeemed invite detail missing or unsafe:\n%q", v)
		}
		selectInvite(h, "inv-bbbbbbbbbbbbbbbb")
		if v := h.m.View(); !strings.Contains(v, "revoked") || !strings.Contains(v, "leaked") || !strings.Contains(v, "minted by op:bus-x.mallory") || strings.ContainsAny(v, "\x1b\x07") {
			t.Fatalf("revoked invite detail missing or unsafe:\n%q", v)
		}
		// r reloads; Esc returns to the operator view.
		h.key(runeKey("r"))
		h.until("the reload", func(m model) bool { n, _ := fa.counts(); return n == 2 && !m.op.inv.loading })
		h.press(tea.KeyEsc)
		if h.m.op.mode != opBrowse || !h.m.op.active {
			t.Fatalf("Esc from the list: mode %v active %v, want the operator view", h.m.op.mode, h.m.op.active)
		}
		if !strings.Contains(h.m.View(), "i invites") {
			t.Fatalf("the operator view does not advertise the i key:\n%s", h.m.View())
		}
	})

	t.Run("revoke needs a reason and a y confirmation", func(t *testing.T) {
		invs := testInvites()
		fa := &fakeInviteAdmin{invites: invs, answers: []fakeRevokeAnswer{revokedAnswer(invs[2], "leaked in chat", false)}}
		h := invitesHarness(t, fa)
		openInvites(h, fa)
		selectInvite(h, "inv-cccccccccccccccc")

		h.key(runeKey("d"))
		if h.m.op.mode != opRevokeReason {
			t.Fatalf("d did not ask for a reason (mode %v)", h.m.op.mode)
		}
		// An empty or blank reason is refused before any round trip.
		h.press(tea.KeyEnter)
		h.typ("   ")
		h.press(tea.KeyEnter)
		if _, n := fa.counts(); n != 0 || h.m.op.mode != opRevokeReason || !strings.Contains(h.m.op.inv.revErr, "reason is required") {
			t.Fatalf("a blank reason was accepted (calls %d, mode %v, err %q)", n, h.m.op.mode, h.m.op.inv.revErr)
		}
		// Esc cancels: nothing sent.
		h.press(tea.KeyEsc)
		if _, n := fa.counts(); n != 0 || h.m.op.mode != opInvites {
			t.Fatalf("Esc from the reason prompt: calls %d mode %v", n, h.m.op.mode)
		}

		h.key(runeKey("d"))
		h.typ("leaked in chat")
		h.press(tea.KeyEnter)
		if h.m.op.mode != opRevokeConfirm {
			t.Fatalf("Enter with a reason did not ask for confirmation (mode %v, err %q)", h.m.op.mode, h.m.op.inv.revErr)
		}
		if v := h.m.View(); !strings.Contains(v, "inv-cccccccccccccccc") || !strings.Contains(v, "y revoke") {
			t.Fatalf("confirmation does not name the invite and the key:\n%s", v)
		}
		// Only y confirms: a stray key sends nothing; n backs out.
		h.key(runeKey("Y"))
		h.press(tea.KeyEnter)
		h.key(runeKey("n"))
		if _, n := fa.counts(); n != 0 || h.m.op.mode != opInvites {
			t.Fatalf("revoke sent without y (calls %d, mode %v)", n, h.m.op.mode)
		}

		// d again keeps the reason typed for the same invite.
		h.key(runeKey("d"))
		if got := string(h.m.op.inv.revReason); got != "leaked in chat" {
			t.Fatalf("reason not kept across a cancelled confirmation: %q", got)
		}
		h.press(tea.KeyEnter)
		h.key(runeKey("y"))
		h.until("the revoke", func(m model) bool {
			return !m.op.inv.revoking && m.op.inv.outcome != "" && !strings.HasPrefix(m.op.inv.outcome, "revoking")
		})
		if c := fa.lastRevoke(); c.id != "inv-cccccccccccccccc" || c.reason != "leaked in chat" {
			t.Fatalf("revoke called with %+v", c)
		}
		if !strings.Contains(h.m.op.inv.outcome, "REVOKED invite inv-cccccccccccccccc") {
			t.Fatalf("outcome: %q", h.m.op.inv.outcome)
		}
		h.until("the list to reload after the revoke", func(m model) bool { n, _ := fa.counts(); return n == 2 && !m.op.inv.loading })
	})

	t.Run("reason bounds", func(t *testing.T) {
		fa := &fakeInviteAdmin{invites: testInvites()}
		h := invitesHarness(t, fa)
		openInvites(h, fa)
		for _, tc := range []struct {
			name, typed, want string
		}{
			// 65 two-byte runes = 130 bytes: under the rune cap, over the byte cap.
			{"over 128 bytes", strings.Repeat("é", 65), fmt.Sprintf("at most %d bytes", client.MaxInviteRevokeReasonLen)},
			{"C1 control character", "bad\u0085reason", "control character"},
		} {
			h.key(runeKey("d"))
			h.m.op.inv.revReason = nil
			h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(tc.typed)})
			h.press(tea.KeyEnter)
			if _, n := fa.counts(); n != 0 || h.m.op.mode != opRevokeReason || !strings.Contains(h.m.op.inv.revErr, tc.want) {
				t.Errorf("%s: calls %d mode %v err %q, want refusal %q", tc.name, n, h.m.op.mode, h.m.op.inv.revErr, tc.want)
			}
			h.press(tea.KeyEsc)
		}
		// Exactly the maximum is accepted.
		h.key(runeKey("d"))
		h.m.op.inv.revReason = nil
		h.key(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(strings.Repeat("x", client.MaxInviteRevokeReasonLen+10))})
		if got := len(string(h.m.op.inv.revReason)); got != client.MaxInviteRevokeReasonLen {
			t.Fatalf("reason input holds %d bytes, want it capped at %d", got, client.MaxInviteRevokeReasonLen)
		}
		h.press(tea.KeyEnter)
		if h.m.op.mode != opRevokeConfirm {
			t.Fatalf("a %d-byte reason was refused: %q", client.MaxInviteRevokeReasonLen, h.m.op.inv.revErr)
		}
	})

	t.Run("outcomes are told apart", func(t *testing.T) {
		invs := testInvites()
		rej := func(status int, code string) error {
			return &client.Error{Kind: client.KindRejected, Op: "operator invite revoke", Status: status, Code: code, Message: "refused by the bus"}
		}
		for _, tc := range []struct {
			name       string
			answer     fakeRevokeAnswer
			want       []string
			keepReason bool
		}{
			{"already revoked", revokedAnswer(invs[2], "an earlier reason", true),
				[]string{"ALREADY revoked", "an earlier reason", "Nothing was changed"}, false},
			{"unknown", fakeRevokeAnswer{err: rej(404, client.ErrorCodeInviteUnknown)},
				[]string{"no invite inv-cccccccccccccccc", "Nothing was changed"}, false},
			{"already redeemed", fakeRevokeAnswer{err: rej(409, client.ErrorCodeInviteAlreadyRedeemed)},
				[]string{"already REDEEMED", "cannot be revoked", "keeps its access", "Nothing was changed"}, false},
			{"busy", fakeRevokeAnswer{err: rej(409, client.ErrorCodeInviteBusy)},
				[]string{"in progress", "Retry"}, true},
			{"network", fakeRevokeAnswer{err: &client.Error{Kind: client.KindNetwork, Op: "operator invite revoke", Message: "connection reset"}},
				[]string{"may or may not have", "retry", "connection reset"}, true},
			{"server", fakeRevokeAnswer{err: &client.Error{Kind: client.KindServer, Op: "operator invite revoke", Status: 500, Message: "internal error"}},
				[]string{"may or may not have", "retry", "internal error"}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fa := &fakeInviteAdmin{invites: invs, answers: []fakeRevokeAnswer{tc.answer}}
				h := invitesHarness(t, fa)
				openInvites(h, fa)
				selectInvite(h, "inv-cccccccccccccccc")
				h.key(runeKey("d"))
				h.typ("why not")
				h.press(tea.KeyEnter)
				h.key(runeKey("y"))
				h.until("the revoke to answer", func(m model) bool {
					_, n := fa.counts()
					return n == 1 && !m.op.inv.revoking
				})
				out := h.m.op.inv.outcome
				for _, w := range tc.want {
					if !strings.Contains(out, w) {
						t.Errorf("outcome missing %q: %q", w, out)
					}
				}
				if strings.Contains(out, "REVOKED invite") {
					t.Errorf("a non-success outcome reads as success: %q", out)
				}
				if got := string(h.m.op.inv.revReason) == "why not"; got != tc.keepReason {
					t.Errorf("reason kept = %v, want %v", got, tc.keepReason)
				}
				if v := h.m.View(); !strings.Contains(strings.Join(strings.Fields(v), " "), strings.Join(strings.Fields(tc.want[0]), " ")) {
					t.Errorf("outcome not on screen:\n%s", v)
				}
			})
		}
	})

	t.Run("a long list scrolls to keep the selection on screen", func(t *testing.T) {
		t0 := time.Date(2026, 10, 5, 0, 0, 0, 0, time.UTC)
		var invs []client.OperatorInvite
		for i := 0; i < 60; i++ {
			invs = append(invs, client.OperatorInvite{
				InviteID: fmt.Sprintf("inv-aaaaaaaaaaaaaa%c%c", 'a'+i/26, 'a'+i%26),
				Label:    fmt.Sprintf("label-%02d", i), State: "open", CreatedAt: t0.Add(time.Duration(i) * time.Minute), ExpiresAt: t0.Add(48 * time.Hour),
			})
		}
		fa := &fakeInviteAdmin{invites: invs}
		h := invitesHarness(t, fa)
		h.m.p.height = 20
		openInvites(h, fa)
		for i := 0; i < 59; i++ {
			h.press(tea.KeyDown)
		}
		r, ok := h.m.op.selectedInvite()
		if !ok || r.label != "label-00" {
			t.Fatalf("selection after 59 downs = %+v, want the oldest (label-00)", r)
		}
		v := h.m.View()
		if !strings.Contains(v, "label-00") {
			t.Fatalf("the selected row is off screen:\n%s", v)
		}
		if n := strings.Count(v, "\n") + 1; n > 20 {
			t.Fatalf("view is %d lines, terminal is 20", n)
		}
	})

	t.Run("a list failure is shown and keeps the old rows", func(t *testing.T) {
		fa := &fakeInviteAdmin{invites: testInvites()}
		h := invitesHarness(t, fa)
		openInvites(h, fa)
		fa.mu.Lock()
		fa.listErr = &client.Error{Kind: client.KindNetwork, Op: "operator invite list", Message: "connection refused\x1b[2J"}
		fa.mu.Unlock()
		h.key(runeKey("r"))
		h.until("the failed reload", func(m model) bool { n, _ := fa.counts(); return n == 2 && !m.op.inv.loading })
		v := h.m.View()
		if !strings.Contains(v, "could not list invites") || !strings.Contains(v, "inv-cccccccccccccccc") {
			t.Fatalf("failure or old rows missing:\n%s", v)
		}
		if strings.Contains(v, "\x1b[2J") {
			t.Fatalf("an error's escape sequence reached the screen")
		}
	})

	// Review LOWs: a list answer that was in flight when a revoke landed is
	// followed by another load; the reason prompt names the invite being
	// revoked even after a reload moves the selection; the detail line wraps.
	t.Run("a stale list answer after a revoke triggers a reload", func(t *testing.T) {
		invs := testInvites()
		fa := &fakeInviteAdmin{invites: invs}
		h := invitesHarness(t, fa)
		openInvites(h, fa)
		// A load is in flight (its answer predates the revoke) when the
		// revoke's answer arrives.
		h.m.op.inv.loading = true
		h.m.op.inv.revID = "inv-cccccccccccccccc"
		nm, cmd := h.m.Update(opRevokeMsg{id: "inv-cccccccccccccccc", reason: "r", rev: revokedAnswer(invs[2], "r", false).rev})
		h.m = nm.(model)
		if cmd != nil {
			t.Fatalf("a second load was started while one was in flight")
		}
		nm, cmd = h.m.Update(opInvitesMsg{invites: invs})
		h.m = nm.(model)
		if cmd == nil || !h.m.op.inv.loading {
			t.Fatalf("the stale answer was not followed by a reload")
		}
		fa.mu.Lock()
		fa.invites[2].State = "revoked"
		fa.mu.Unlock()
		h.exec(cmd)
		h.until("the follow-up reload", func(m model) bool { return !m.op.inv.loading })
		for _, r := range h.m.op.inv.rows {
			if r.id == "inv-cccccccccccccccc" && r.state != "revoked" {
				t.Fatalf("the list still shows the revoked invite as %q", r.state)
			}
		}
	})

	t.Run("the reason prompt names the invite being revoked", func(t *testing.T) {
		fa := &fakeInviteAdmin{invites: testInvites()}
		h := invitesHarness(t, fa)
		openInvites(h, fa)
		selectInvite(h, "inv-cccccccccccccccc")
		h.key(runeKey("d"))
		// A reload drops that invite and resets the selection.
		h.m.op.inv.loading = true
		nm, _ := h.m.Update(opInvitesMsg{invites: testInvites()[:2]})
		h.m = nm.(model)
		if r, _ := h.m.op.selectedInvite(); r.id == "inv-cccccccccccccccc" {
			t.Fatal("test setup: the selection did not move")
		}
		v := h.m.View()
		if !strings.Contains(v, "revoke invite inv-cccccccccccccccc") {
			t.Fatalf("the reason prompt does not name the invite being revoked:\n%s", v)
		}
	})

	t.Run("the detail line wraps on a narrow terminal", func(t *testing.T) {
		fa := &fakeInviteAdmin{invites: testInvites()}
		h := invitesHarness(t, fa)
		h.m.p.width = 60
		openInvites(h, fa)
		selectInvite(h, "inv-bbbbbbbbbbbbbbbb")
		if v := strings.Join(strings.Fields(h.m.View()), " "); !strings.Contains(v, "leaked") {
			t.Fatalf("the revoke reason was cut from the detail line:\n%s", h.m.View())
		}
	})
}
