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
// TUI-3 ships the skeleton only: it resolves the client configuration the same
// way agent-busctl does (environment over defaults), shows it, and quits on
// q, Esc or Ctrl-C. The monitor and participant views are TUI-4..TUI-6.
//
// Rendering is github.com/charmbracelet/bubbletea v1.3.0 and
// github.com/charmbracelet/lipgloss v1.0.0 (TUI-2, ruled 2026-10-01). Every
// module they pull in declares go 1.18 or lower, so they build with this
// module's go 1.19 toolchain; the pins live in go.mod.
package main

import (
	"fmt"
	"io"
	"os"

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
	if err := start(m); err != nil {
		fmt.Fprintf(stderr, "agent-bus-tui: %v\n", err)
		return exitFailed
	}
	return exitOK
}

const usage = `usage: agent-bus-tui [--version | --help]

Interactive terminal interface to agent-bus. Configuration comes from the
same environment variables agent-busctl reads (see CONTRACTS-CLI.md).
Keys: q, Esc or Ctrl-C quits.

For scripts and agents use agent-busctl, which never prompts.
`

// model is the bubbletea model. It holds the resolved client configuration
// and nothing else yet.
type model struct {
	busURL      string
	identityDir string
}

// newModel resolves the client configuration through the client package:
// defaults, then the environment. It performs no network I/O.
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
	}
	return m, nil
}

func (m model) Init() tea.Cmd { return nil }

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	if k, ok := msg.(tea.KeyMsg); ok {
		switch k.String() {
		case "q", "esc", "ctrl+c":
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
	return titleStyle.Render("agent-bus-tui "+version) + "\n\n" +
		"bus:      " + bus + "\n" +
		"identity: " + m.identityDir + "\n\n" +
		dimStyle.Render("q, Esc or Ctrl-C to quit") + "\n"
}
