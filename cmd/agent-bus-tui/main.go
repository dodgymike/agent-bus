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
	_, err := tea.NewProgram(m, tea.WithAltScreen()).Run()
	return err
}

// run is main without the process: arguments, output streams, the
// environment and the terminal program are injected.
func run(args []string, stdout, stderr io.Writer, lookupEnv func(string) (string, bool), start func(tea.Model) error) int {
	for _, a := range args {
		switch a {
		case "-version", "--version", "version":
			fmt.Fprintf(stdout, "agent-bus-tui %s\n", version)
			return exitOK
		case "-h", "-help", "--help", "help":
			fmt.Fprint(stdout, usage)
			return exitOK
		default:
			fmt.Fprintf(stderr, "agent-bus-tui: unknown argument %q\n%s", a, usage)
			return exitUsage
		}
	}

	m, err := newModel(lookupEnv)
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
}

// newModel resolves the client configuration through the client package:
// defaults, then the environment, and opens the client on it. It performs no
// network I/O; the first request is made from Init.
func newModel(lookupEnv func(string) (string, bool)) (model, error) {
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
	if w := c.Store().Warnings(); len(w) > 0 {
		m.p.status = "WARNING: " + strings.Join(w, "; ")
	}
	return m, nil
}

// newModelWith builds the model over any busClient; tests pass a fake.
func newModelWith(bus busClient) model {
	ctx, cancel := context.WithCancel(context.Background())
	return model{cancel: cancel, p: newParticipant(ctx, bus), mon: newMonitor(ctx, bus)}
}

// stop cancels the inbox watch and in-flight calls.
func (m model) stop() {
	if m.cancel != nil {
		m.cancel()
	}
}

func (m model) Init() tea.Cmd { return m.p.initCmd() }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok && k.Type == tea.KeyCtrlC {
		return m, tea.Quit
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
		m.renderBody(2)
}
