package main

// The operator view's pane registry (TUI-32). A pane is a screen the operator
// view opens with one key from its home screen: the invite list
// (operator_invites.go) is the first. Each pane lives in its own file and
// registers itself from that file's init(), so adding a pane does not edit
// operator.go: the home screen's key handling, its legend, message routing,
// rendering and the wiring to the operator connection all go through the
// registry.
//
// What stays in operator.go: the home screen itself (connection status,
// reconnect, the tab keys), and minting. Mint is not a pane: its form is drawn
// on the home screen under the connection status, and its one-time secret
// panel replaces the whole view, including the "terminal too short" refusal,
// and is cleared from main.go on quit. Moving it would change those paths.
//
// A pane's state lives either in fields of operatorView (the invite pane's
// fields predate the registry and tests name them) or, for a new pane, in
// the view's generic slot through paneState, so a new pane adds no field to
// operatorView. The tests' secret scan (holdsBytes in operator_test.go) walks
// the slot like any other field, except a state whose type implements
// busClient, opConn or context.Context, which it skips: keep secrets out of
// such types.

import (
	"errors"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// operatorPane describes one pane. key, legend, open, onScreen, handleKey and
// rows are required; the rest are optional.
type operatorPane struct {
	// key opens the pane from the operator view's home screen, in the form
	// tea.KeyMsg.String() reports it. It must not be a key the home screen
	// binds itself (opReservedKeys) or another pane's key.
	key string
	// legend is the pane's entry in the home screen's key legend, for
	// example "i invites". It is shown, in registration order after mint,
	// whenever available reports true.
	legend string
	// available reports whether the pane can be used on this view. nil
	// means whenever the view has an operator connection. When it reports
	// false the key does nothing and the legend omits the pane.
	available func(ov *operatorView) bool
	// attach wires the pane's actions to the operator connection; it is
	// called once from newOperatorView with a non-nil op.
	attach func(ov *operatorView, op *client.Operator)
	// open puts the pane on screen and may start a load.
	open func(ov *operatorView) tea.Cmd
	// onScreen reports whether the pane is what the operator view shows.
	onScreen func(ov *operatorView) bool
	// handleKey handles a key while the pane is on screen. handled false
	// passes the key on to the global bindings (q quits).
	handleKey func(ov *operatorView, k tea.KeyMsg) (cmd tea.Cmd, handled bool)
	// handleMsg handles one of the pane's own result messages, whether or
	// not the pane is on screen. It must report handled false for any
	// message type it does not own.
	handleMsg func(ov *operatorView, msg tea.Msg) (cmd tea.Cmd, handled bool)
	// rows draws the pane within budget lines and returns its key legend.
	// It is only called with an operator connection.
	rows func(ov *operatorView, width, budget int) (lines []string, keys string)
}

// opReservedKeys are bound by the operator view itself (operator.go
// updateOperator) or globally while it is on screen; no pane may claim one.
var opReservedKeys = []string{"m", "r", "1", "2", "3", "4", "5", "6", "tab", "shift+tab", "q", "esc", "ctrl+c"}

// operatorPanes is the registry, in registration order. It is written only by
// init functions (through registerOperatorPane) and read-only afterwards.
var operatorPanes []operatorPane

// registerOperatorPane adds p to the registry. It is called from init();
// a malformed pane or a key conflict is a programming error and panics at
// start-up, before any screen is drawn.
func registerOperatorPane(p operatorPane) {
	reg, err := addOperatorPane(operatorPanes, p)
	if err != nil {
		panic("operator pane registry: " + err.Error())
	}
	operatorPanes = reg
}

// addOperatorPane returns reg with p appended, or an error if p is missing a
// required part or claims a key the operator view or another pane binds.
func addOperatorPane(reg []operatorPane, p operatorPane) ([]operatorPane, error) {
	switch {
	case strings.TrimSpace(p.key) == "":
		return nil, errors.New("a pane has no key")
	case strings.TrimSpace(p.legend) == "":
		return nil, errors.New("pane " + p.key + " has no legend")
	case p.open == nil || p.onScreen == nil || p.handleKey == nil || p.rows == nil:
		return nil, errors.New("pane " + p.key + " is missing open, onScreen, handleKey or rows")
	}
	for _, k := range opReservedKeys {
		if p.key == k {
			return nil, errors.New("pane " + p.key + " claims a key the operator view binds")
		}
	}
	for _, q := range reg {
		if q.key == p.key {
			return nil, errors.New("pane " + p.key + " claims a key another pane (" + q.legend + ") already claims")
		}
	}
	return append(reg[:len(reg):len(reg)], p), nil
}

func (p operatorPane) isAvailable(ov *operatorView) bool {
	if p.available == nil {
		return ov.conn != nil
	}
	return p.available(ov)
}

// paneForKey returns the registered pane opened by key, if any.
func paneForKey(key string) (operatorPane, bool) {
	for _, p := range operatorPanes {
		if p.key == key {
			return p, true
		}
	}
	return operatorPane{}, false
}

// paneOnScreen returns the registered pane the view shows, if any.
func (ov *operatorView) paneOnScreen() (operatorPane, bool) {
	for _, p := range operatorPanes {
		if p.onScreen(ov) {
			return p, true
		}
	}
	return operatorPane{}, false
}

// paneMsg offers msg to every registered pane's handleMsg.
func (ov *operatorView) paneMsg(msg tea.Msg) (tea.Cmd, bool) {
	for _, p := range operatorPanes {
		if p.handleMsg == nil {
			continue
		}
		if cmd, ok := p.handleMsg(ov, msg); ok {
			return cmd, true
		}
	}
	return nil, false
}

// attachPanes wires every registered pane to op.
func (ov *operatorView) attachPanes(op *client.Operator) {
	for _, p := range operatorPanes {
		if p.attach != nil {
			p.attach(ov, op)
		}
	}
}

// homeLegend is the home screen's key legend: mint, then every available
// pane in registration order, then the keys the home screen always offers.
func (ov *operatorView) homeLegend(panes []operatorPane) string {
	var parts []string
	if ov.mint != nil {
		parts = append(parts, "m mint invite")
	}
	for _, p := range panes {
		if p.isAvailable(ov) {
			parts = append(parts, p.legend)
		}
	}
	return strings.Join(append(parts, "r reconnect", "1-4/Tab back", "q quit"), " · ")
}

// opPaneSlot is one pane's state in operatorView.panes.
type opPaneSlot struct {
	key   string
	state any
}

// paneState returns the state the pane with this key keeps on ov, creating
// it with mk on first use. mk should return a pointer, so changes made
// through it persist. Every copy of the bubbletea model made after creation
// shares that pointer, as every copy shares opSecret's backing array.
func (ov *operatorView) paneState(key string, mk func() any) any {
	for _, s := range ov.panes {
		if s.key == key {
			return s.state
		}
	}
	st := mk()
	ov.panes = append(ov.panes, opPaneSlot{key: key, state: st})
	return st
}
