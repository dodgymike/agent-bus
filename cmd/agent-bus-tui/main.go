// Command agent-bus-tui is the interactive terminal interface to agent-bus.
//
// It is a SEPARATE binary from agent-busctl, and that separation is the
// design, not packaging (TUI-1, ruled 2026-10-01). agent-busctl is
// non-interactive by contract: an agent shelling out to it must never meet a
// prompt or depend on a terminal (invariant 7, CLI-4). A full-screen UI is
// interactive by definition, so it lives here, where no agent pipeline can
// reach it. TestBusctlNeverPrompts (cmd/agent-busctl) fails if a terminal
// library or a terminal read reaches agent-busctl or client/.
//
// It talks to the bus ONLY through the importable client package
// (github.com/dodgymike/agent-bus/client). It never builds an HTTP request,
// never names a bus route and never imports internal/: a TUI that did would be
// a second, divergent client. TestTUIUsesClientPackageOnly (guard_test.go in
// this directory) enforces that from the import graph.
//
// It resolves the client configuration the same way agent-busctl does
// (environment over defaults) and uses the same identity directory, so the
// human operating it is an ordinary enrolled principal. The participant view
// (TUI-5, participant.go) shows that principal's own inbox live, the roster
// and its conversations, and sends DMs and conversation messages. The monitor
// view (TUI-4, monitor.go, key 4) is a read-only page of roster, bus and
// inbox-flow metadata.
//
// Rendering is github.com/charmbracelet/bubbletea v1.3.0 and
// github.com/charmbracelet/lipgloss v1.0.0 (TUI-2, ruled 2026-10-01). Every
// module they pull in declares go 1.18 or lower, so they build with this
// module's go 1.19 toolchain; the pins live in go.mod.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/dodgymike/agent-bus/client"
)

// version is overridden at build time with -ldflags "-X main.version=...",
// the same convention as cmd/agent-bus and cmd/agent-busctl.
var version = "dev"

// Exit codes. 0 a clean quit; 1 the UI could not start or failed (for
// example, no terminal); 2 bad usage or an unusable client configuration.
const (
	exitOK     = 0
	exitFailed = 1
	exitUsage  = 2
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv, startProgram))
}

// startProgram runs the bubbletea program on the process's terminal. It is a
// parameter of run so tests can exercise everything up to the terminal
// without owning one.
func startProgram(m tea.Model) error {
	return runProgram(tea.NewProgram(m, tea.WithAltScreen()))
}

// runProgram runs p and then clears any invite secret the FINAL model still
// holds. run's deferred stop() holds the STARTING model; a secret minted
// during the session lives only in the final one.
func runProgram(p *tea.Program) error {
	final, err := p.Run()
	if fm, ok := final.(model); ok {
		fm.op.dismiss()
	}
	return err
}

// run is main without the process: arguments, output streams, the
// environment and the terminal program are injected.
func run(args []string, stdout, stderr io.Writer, lookupEnv func(string) (string, bool), start func(tea.Model) error) int {
	var opFlags operatorSettings
	var fleetPath string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch a {
		case "-version", "--version", "version":
			fmt.Fprintf(stdout, "agent-bus-tui %s\n", version)
			return exitOK
		case "-h", "-help", "--help", "help":
			fmt.Fprint(stdout, usage)
			return exitOK
		}
		// The operator view's flags (ADMIN-10): -name value or -name=value,
		// one or two dashes. Anything else is a usage error, as before.
		name, val, hasVal := strings.TrimLeft(a, "-"), "", false
		if j := strings.IndexByte(name, '='); j >= 0 {
			name, val, hasVal = name[:j], name[j+1:], true
		}
		var dst *string
		switch {
		case !strings.HasPrefix(a, "-"):
		case name == flagOperatorIdentityDir:
			dst = &opFlags.identityDir
		case name == flagOperatorURL:
			dst = &opFlags.busURL
		case name == flagOperatorID:
			dst = &opFlags.operatorID
		case name == flagOperatorFingerprint:
			dst = new(string)
		case name == flagFleetConfig:
			dst = &fleetPath // ADMIN-4, fleet.go
		}
		if dst == nil {
			fmt.Fprintf(stderr, "agent-bus-tui: unknown argument %q\n%s", a, usage)
			return exitUsage
		}
		if !hasVal {
			if i+1 >= len(args) {
				fmt.Fprintf(stderr, "agent-bus-tui: %s needs a value\n%s", a, usage)
				return exitUsage
			}
			i++
			val = args[i]
		}
		*dst = strings.TrimSpace(val)
		if name == flagOperatorFingerprint && *dst != "" {
			// Repeatable, one fingerprint per flag, for a certificate rotation.
			opFlags.pins = append(opFlags.pins, *dst)
		}
	}

	m, err := newModelFleet(lookupEnv, opFlags, fleetPath)
	if err != nil {
		fmt.Fprintf(stderr, "agent-bus-tui: %v\n", err)
		return exitUsage
	}
	// Stops the inbox watch and every in-flight call when the UI exits.
	defer m.stop()
	if err := start(m); err != nil {
		fmt.Fprintf(stderr, "agent-bus-tui: %v\n", err)
		return exitFailed
	}
	return exitOK
}

const usage = `usage: agent-bus-tui [--version | --help]

Interactive terminal interface to agent-bus. Configuration and identity come
from the same environment variables and identity directory agent-busctl uses
(see CONTRACTS-CLI.md); enrol first with agent-busctl enrol.

Views: 1 inbox (live), 2 agents (roster), 3 conversations; Tab cycles.
4 opens the read-only monitor (roster, bus, your inbox flow; no bodies).
5 opens the operator view: mint (m), list (i) and revoke (d in the list,
with a required reason and a y confirmation) invites on the running bus as
the OPERATOR, not as your agent identity; clear one agent's sessions (c, typed
fully qualified id and a y confirmation); and remove an agent (x, typed id, a
required reason, and the id typed again to confirm). A removal is permanent:
the agent can no longer sign in and its id is never reused; re-enrolling needs
a new invite and gets a new id. It also shows the bus's counters (s, bus
status) and its message audit trail (a, metadata only: ids, sender,
recipients, size, never a body; pages back, follows new entries, and shows
torn tails, damage, gaps and a replaced trail). It needs a separate operator identity
directory and these flags, or the AGENT_BUS_OPERATOR_* variables that
agent-bus operator whoami reads; without them it shows the setup commands:
  -operator-identity-dir <dir>       AGENT_BUS_OPERATOR_IDENTITY_DIR
  -operator-bus-url <https-url>      AGENT_BUS_OPERATOR_URL
  -operator-bus-fingerprint <hex>    AGENT_BUS_OPERATOR_FINGERPRINT (repeatable)
  -operator-id <op:...>              AGENT_BUS_OPERATOR_ID
6 opens the read-only fleet view: every bus listed in a config file, polled
concurrently, each with its own identity directory and pinned certificate; a
bus that does not answer is shown as NOT RESPONDING or UNREACHABLE while the
others keep updating. Name the file (JSON, mode 0600) with:
  -fleet-config <file>               AGENT_BUS_TUI_FLEET_CONFIG
Keys: Enter replies/composes to the selection, d DMs a fully qualified id,
c resumes a kept draft, r refreshes, q or Esc quits, Ctrl-C always quits.

For scripts and agents use agent-busctl, which never prompts.
`

// model is the bubbletea model: the resolved client configuration and the
// participant view's state.
type model struct {
	busURL      string
	identityDir string
	cancel      context.CancelFunc
	p           participant
	mon         monitor
	op          operatorView
	fleet       fleetView
}

// newModel resolves the client configuration through the client package:
// defaults, then the environment, and opens the client on it. It performs no
// network I/O; the first request is made from Init.
func newModel(lookupEnv func(string) (string, bool)) (model, error) {
	return newModelOperator(lookupEnv, operatorSettings{})
}

// newModelOperator is newModel plus the operator view's flag values, which
// win over their AGENT_BUS_OPERATOR_* variables.
func newModelOperator(lookupEnv func(string) (string, bool), opFlags operatorSettings) (model, error) {
	cfg, err := client.DefaultConfig().ApplyEnv(lookupEnv)
	if err != nil {
		return model{}, err
	}
	m := model{busURL: cfg.BusURL, identityDir: cfg.IdentityDir}
	if m.identityDir == "" {
		dir, err := client.DefaultIdentityDir()
		if err != nil {
			return model{}, err
		}
		m.identityDir = dir
		cfg.IdentityDir = dir
	}
	c, err := client.New(cfg)
	if err != nil {
		return model{}, err
	}
	m = newModelWith(c)
	m.busURL, m.identityDir = cfg.BusURL, cfg.IdentityDir
	m.op = newOperatorView(m.op.ctx, opFlags.withEnv(lookupEnv), m.identityDir)
	if w := c.Store().Warnings(); len(w) > 0 {
		m.p.status = "WARNING: " + strings.Join(w, "; ")
	}
	return m, nil
}

// newModelWith builds the model over any busClient; tests pass a fake.
func newModelWith(bus busClient) model {
	ctx, cancel := context.WithCancel(context.Background())
	return model{cancel: cancel, p: newParticipant(ctx, bus), mon: newMonitor(ctx, bus),
		op: operatorView{ctx: ctx, unconfigured: true}, fleet: newFleetView(ctx, "", nil)}
}

// stop cancels the inbox watch and in-flight calls.
func (m model) stop() {
	// Clears an invite secret held by THIS copy of the model. The program's
	// final model is cleared in startProgram.
	m.op.dismiss()
	if m.cancel != nil {
		m.cancel()
	}
}

func (m model) Init() tea.Cmd { return m.p.initCmd() }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok && k.Type == tea.KeyCtrlC {
		return m, tea.Quit
	}
	if cmd, handled := m.updateFleet(msg); handled {
		return m, cmd
	}
	if cmd, handled := m.updateOperator(msg); handled {
		return m, cmd
	}
	if cmd, handled := m.updateMonitor(msg); handled {
		return m, cmd
	}
	cmd, handled := m.p.update(msg)
	if handled {
		return m, cmd
	}
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "q", "esc":
			return m, tea.Quit
		}
	}
	return m, nil
}

var (
	titleStyle = lipgloss.NewStyle().Bold(true)
	dimStyle   = lipgloss.NewStyle().Faint(true)
)

func (m model) View() string {
	bus := m.busURL
	if bus == "" {
		bus = "(from the selected identity)"
	}
	// Two lines here; render is told so it can keep the whole view within
	// the terminal height.
	return titleStyle.Render("agent-bus-tui "+version) + "\n" +
		"bus: " + client.TerminalSafe(bus, false) + "   identity: " + client.TerminalSafe(m.identityDir, false) + "\n" +
		m.body()
}

// body draws the active view: the operator view (ADMIN-10) when it is open,
// then the fleet view (ADMIN-4), otherwise renderBody's monitor or
// participant view.
func (m model) body() string {
	if m.op.active {
		return m.op.render(&m.p, m.identityDir, 2)
	}
	if m.fleet.active {
		return m.fleet.render(&m.p, 2)
	}
	return m.renderBody(2)
}
