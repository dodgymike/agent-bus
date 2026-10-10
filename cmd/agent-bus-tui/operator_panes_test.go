package main

import (
	"context"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// stubPane returns a minimal well-formed pane with the given key and legend;
// its callbacks do nothing. Tests that need behaviour override individual
// fields on the returned value.
func stubPane(key, legend string) operatorPane {
	return operatorPane{
		key:       key,
		legend:    legend,
		open:      func(ov *operatorView) tea.Cmd { return nil },
		onScreen:  func(ov *operatorView) bool { return false },
		handleKey: func(ov *operatorView, k tea.KeyMsg) (tea.Cmd, bool) { return nil, false },
		rows:      func(ov *operatorView, width, budget int) ([]string, string) { return nil, "" },
	}
}

// TestTUIOperatorPaneRegistry is TUI-32's proof: addOperatorPane rejects a
// malformed pane and a key conflict with the reason in the error text (not
// merely a non-nil error), the global registry (operatorPanes) is itself
// well-formed, the home legend lists mint then every available pane then the
// view's own keys, a pane with list == nil stays unreachable and off the
// legend, and paneState hands back the same state for the same key.
func TestTUIOperatorPaneRegistry(t *testing.T) {
	t.Run("opReservedKeys names the keys the home screen binds", func(t *testing.T) {
		for _, want := range []string{"m", "r", "1", "2", "3", "4", "5", "6", "tab", "q", "esc"} {
			found := false
			for _, k := range opReservedKeys {
				if k == want {
					found = true
					break
				}
			}
			if !found {
				t.Errorf("opReservedKeys is missing %q; a shrunken reserved list must go red here", want)
			}
		}
	})

	t.Run("addOperatorPane validation", func(t *testing.T) {
		for _, k := range opReservedKeys {
			t.Run("reserved key "+k, func(t *testing.T) {
				_, err := addOperatorPane(nil, stubPane(k, "legend"))
				if err == nil {
					t.Fatalf("reserved key %q was accepted", k)
				}
				if !strings.Contains(err.Error(), "claims a key the operator view binds") {
					t.Fatalf("error text does not explain the reserved-key conflict: %q", err.Error())
				}
			})
		}

		t.Run("duplicate key", func(t *testing.T) {
			reg := []operatorPane{stubPane("a", "a alpha")}
			_, err := addOperatorPane(reg, stubPane("a", "a other"))
			if err == nil {
				t.Fatal("a duplicate key was accepted")
			}
			if !strings.Contains(err.Error(), "claims a key another pane") || !strings.Contains(err.Error(), "a alpha") {
				t.Fatalf("error text does not name the other pane: %q", err.Error())
			}
		})

		t.Run("empty key", func(t *testing.T) {
			_, err := addOperatorPane(nil, stubPane("", "legend"))
			if err == nil {
				t.Fatal("an empty key was accepted")
			}
			if !strings.Contains(err.Error(), "has no key") {
				t.Fatalf("error text does not say the key is missing: %q", err.Error())
			}
		})

		t.Run("whitespace-only key", func(t *testing.T) {
			_, err := addOperatorPane(nil, stubPane("   ", "legend"))
			if err == nil {
				t.Fatal("a whitespace-only key was accepted")
			}
			if !strings.Contains(err.Error(), "has no key") {
				t.Fatalf("error text does not say the key is missing: %q", err.Error())
			}
		})

		t.Run("empty legend", func(t *testing.T) {
			_, err := addOperatorPane(nil, stubPane("z", ""))
			if err == nil {
				t.Fatal("an empty legend was accepted")
			}
			if !strings.Contains(err.Error(), "has no legend") {
				t.Fatalf("error text does not say the legend is missing: %q", err.Error())
			}
		})

		missing := map[string]func(p *operatorPane){
			"open":      func(p *operatorPane) { p.open = nil },
			"onScreen":  func(p *operatorPane) { p.onScreen = nil },
			"handleKey": func(p *operatorPane) { p.handleKey = nil },
			"rows":      func(p *operatorPane) { p.rows = nil },
		}
		for name, clear := range missing {
			name, clear := name, clear
			t.Run("missing "+name, func(t *testing.T) {
				p := stubPane("z", "z legend")
				clear(&p)
				_, err := addOperatorPane(nil, p)
				if err == nil {
					t.Fatalf("a pane missing %s was accepted", name)
				}
				if !strings.Contains(err.Error(), "is missing open, onScreen, handleKey or rows") {
					t.Fatalf("error text does not say what is missing: %q", err.Error())
				}
			})
		}

		t.Run("accepts a well-formed pane without mutating the input slice", func(t *testing.T) {
			base := make([]operatorPane, 1, 4) // spare capacity: the trap addOperatorPane must avoid aliasing
			base[0] = stubPane("x", "x legend")

			reg, err := addOperatorPane(base, stubPane("y", "y legend"))
			if err != nil {
				t.Fatalf("a well-formed pane was rejected: %v", err)
			}
			if len(reg) != 2 || reg[0].key != "x" || reg[1].key != "y" {
				t.Fatalf("unexpected registry %+v", reg)
			}
			if cap(reg) != len(reg) {
				t.Fatalf("addOperatorPane returned spare capacity (cap %d, len %d); it must force a fresh backing array", cap(reg), len(reg))
			}

			// base has spare capacity (cap 4, len 1): appending to it writes
			// into the same backing array addOperatorPane read from. If
			// addOperatorPane had aliased that array instead of copying,
			// this append would corrupt reg[1].
			base = append(base, stubPane("z", "z legend"))
			if reg[1].key != "y" || reg[1].legend != "y legend" {
				t.Fatalf("a later append to the input slice overwrote the result: reg[1]=%+v", reg[1])
			}
			if len(base) != 2 || base[1].key != "z" {
				t.Fatalf("sanity check failed: base append did not land where expected: %+v", base)
			}
		})
	})

	t.Run("global registry invariants", func(t *testing.T) {
		if len(operatorPanes) == 0 {
			t.Fatal("operatorPanes is empty; the invites pane's init() did not run")
		}
		seen := map[string]bool{}
		for _, p := range operatorPanes {
			if seen[p.key] {
				t.Errorf("operatorPanes has a duplicate key %q", p.key)
			}
			seen[p.key] = true
			for _, r := range opReservedKeys {
				if p.key == r {
					t.Errorf("operatorPanes contains a reserved key %q", p.key)
				}
			}
		}

		// Re-validate by folding addOperatorPane over the registry from nil:
		// if any entry were malformed or key-conflicting, this fails,
		// exercising the exact guard registerOperatorPane relies on.
		var fresh []operatorPane
		for _, p := range operatorPanes {
			var err error
			fresh, err = addOperatorPane(fresh, p)
			if err != nil {
				t.Fatalf("operatorPanes entry %q does not pass addOperatorPane: %v", p.key, err)
			}
		}
		if len(fresh) != len(operatorPanes) {
			t.Fatalf("folded registry has %d entries, want %d", len(fresh), len(operatorPanes))
		}

		inv, ok := paneForKey("i")
		if !ok {
			t.Fatal(`operatorPanes has no pane for key "i" (the invites pane)`)
		}
		if inv.legend != "i invites" {
			t.Fatalf("invites pane legend = %q, want %q", inv.legend, "i invites")
		}
	})

	t.Run("homeLegend on a local two-pane registry", func(t *testing.T) {
		alpha := stubPane("a", "a alpha")
		alpha.available = func(ov *operatorView) bool { return true }
		beta := stubPane("b", "b beta")
		beta.available = func(ov *operatorView) bool { return true }
		hidden := stubPane("c", "c gamma")
		hidden.available = func(ov *operatorView) bool { return false }

		ov := &operatorView{mint: func(context.Context, string, time.Duration, string) (opMintResult, error) {
			return opMintResult{}, nil
		}}
		got := ov.homeLegend([]operatorPane{alpha, beta, hidden})
		want := "m mint invite · a alpha · b beta · r reconnect · 1-4/Tab back · q quit"
		if got != want {
			t.Fatalf("homeLegend = %q, want %q", got, want)
		}
	})

	t.Run("paneState caches state per key", func(t *testing.T) {
		ov := &operatorView{}
		callsA := 0
		mkA := func() any { callsA++; return &struct{ n int }{} }

		s1 := ov.paneState("x", mkA)
		s2 := ov.paneState("x", mkA)
		if s1 != s2 {
			t.Fatalf("paneState returned different values for the same key: %v != %v", s1, s2)
		}
		if callsA != 1 {
			t.Fatalf("mk called %d times for repeated calls with the same key, want 1", callsA)
		}

		callsB := 0
		mkB := func() any { callsB++; return &struct{ n int }{} }
		s3 := ov.paneState("y", mkB)
		if s3 == s1 {
			t.Fatalf("paneState returned the same state for a different key")
		}
		if callsB != 1 {
			t.Fatalf("mk for a new key called %d times, want 1", callsB)
		}
		// x's state is untouched by registering y.
		if ov.paneState("x", mkA) != s1 {
			t.Fatalf("registering a second key disturbed the first key's state")
		}
		if callsA != 1 {
			t.Fatalf("mk for x called again after y was registered")
		}
	})
}

// legendHarness is operatorHarness wired with both a mint func and the
// invite-list fakes, following the style of operatorHarness (operator_test.go)
// and invitesHarness (operator_invites_test.go).
func legendHarness(t *testing.T, mint opMintFunc, fa *fakeInviteAdmin) *harness {
	t.Helper()
	conn := &fakeOpConn{me: client.OperatorWhoAmI{OperatorID: "op:bus-x.alice-1", ExpiresAt: time.Now().Add(time.Hour)}}
	h := operatorHarness(t, conn, mint)
	if fa != nil {
		h.m.op.list, h.m.op.revoke = fa.list, fa.revoke
	}
	return h
}

// TestTUIOperatorPaneRegistryLegend checks the home screen's rendered legend
// against the live registry (every registered pane's legend shows, "m mint
// invite" comes before all of them, and the view's own keys close the line),
// and the negative case where a pane's availability gate hides both the key
// and its legend entry.
func TestTUIOperatorPaneRegistryLegend(t *testing.T) {
	t.Run("legend lists every registered pane after mint invite", func(t *testing.T) {
		fa := &fakeInviteAdmin{}
		fm := &fakeMinter{}
		h := legendHarness(t, fm.mint, fa)
		h.key(runeKey("5"))
		h.until("whoami to answer", func(m model) bool { return m.op.who != nil })

		v := h.m.View()
		for _, p := range operatorPanes {
			if !strings.Contains(v, p.legend) {
				t.Errorf("home legend missing registered pane %q's legend %q:\n%s", p.key, p.legend, v)
			}
		}

		mintAt := strings.Index(v, "m mint invite")
		if mintAt < 0 {
			t.Fatalf(`legend missing "m mint invite" with a mint func set:`+"\n%s", v)
		}
		tailAt := strings.Index(v, "r reconnect · 1-4/Tab back · q quit")
		if tailAt < 0 {
			t.Fatalf(`legend missing "r reconnect · 1-4/Tab back · q quit":`+"\n%s", v)
		}
		for _, p := range operatorPanes {
			at := strings.Index(v, p.legend)
			if at < 0 {
				continue // already reported above
			}
			if at < mintAt {
				t.Errorf("pane legend %q appears before \"m mint invite\":\n%s", p.legend, v)
			}
			if at > tailAt {
				t.Errorf("pane legend %q appears after the trailing keys:\n%s", p.legend, v)
			}
		}
	})

	t.Run("list nil on a connected view: i does nothing and legend omits the invites pane", func(t *testing.T) {
		fm := &fakeMinter{}
		h := legendHarness(t, fm.mint, nil) // list/revoke left nil
		h.key(runeKey("5"))
		h.until("whoami to answer", func(m model) bool { return m.op.who != nil })

		if strings.Contains(h.m.View(), "i invites") {
			t.Fatalf(`legend shows "i invites" with list == nil:`+"\n%s", h.m.View())
		}
		h.key(runeKey("i"))
		if h.m.op.mode != opBrowse {
			t.Fatalf("pressing i with list == nil changed mode to %v, want opBrowse (%v)", h.m.op.mode, opBrowse)
		}
		if h.m.op.active != true {
			t.Fatalf("the operator view is no longer active after pressing i with list == nil")
		}
	})
}
