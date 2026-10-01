package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

func noEnv(string) (string, bool) { return "", false }

// TestTUIOpensAndQuits runs the real bubbletea program on a fake input stream
// carrying a single "q" and asserts it renders and exits on its own, without a
// terminal. A program that ignored the key would hang until the deadline.
func TestTUIOpensAndQuits(t *testing.T) {
	m, err := newModel(func(k string) (string, bool) {
		if k == client.EnvIdentityDir {
			return t.TempDir(), true
		}
		return "", false
	})
	if err != nil {
		t.Fatalf("newModel: %v", err)
	}
	defer m.stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var out bytes.Buffer
	p := tea.NewProgram(m, tea.WithInput(strings.NewReader("q")), tea.WithOutput(&out), tea.WithContext(ctx))
	if _, err := p.Run(); err != nil {
		t.Fatalf("program did not quit cleanly on q: %v", err)
	}
	if !strings.Contains(out.String(), "agent-bus-tui") {
		t.Errorf("rendered output does not contain the title; got %q", out.String())
	}
}

func TestTUIQuitKeys(t *testing.T) {
	for _, k := range []tea.KeyMsg{
		{Type: tea.KeyRunes, Runes: []rune("q")},
		{Type: tea.KeyEsc},
		{Type: tea.KeyCtrlC},
	} {
		_, cmd := model{}.Update(k)
		if cmd == nil {
			t.Errorf("key %q: no command returned, want tea.Quit", k.String())
			continue
		}
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Errorf("key %q: command did not produce tea.QuitMsg", k.String())
		}
	}
	if _, cmd := (model{}).Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")}); cmd != nil {
		t.Errorf("key x: got a command, want none")
	}
}

func TestRunExitCodes(t *testing.T) {
	never := func(tea.Model) error { t.Fatal("program started"); return nil }
	tests := []struct {
		name  string
		args  []string
		start func(tea.Model) error
		want  int
		out   string
	}{
		{"version", []string{"--version"}, never, exitOK, "agent-bus-tui dev"},
		{"help", []string{"--help"}, never, exitOK, "usage: agent-bus-tui"},
		{"unknown", []string{"--bogus"}, never, exitUsage, `unknown argument "--bogus"`},
		{"start fails", nil, func(tea.Model) error { return errors.New("no tty") }, exitFailed, "no tty"},
		{"clean", nil, func(tea.Model) error { return nil }, exitOK, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			got := run(tc.args, &stdout, &stderr, noEnv, tc.start)
			if got != tc.want {
				t.Errorf("exit = %d, want %d (stderr %q)", got, tc.want, stderr.String())
			}
			if !strings.Contains(stdout.String()+stderr.String(), tc.out) {
				t.Errorf("output %q does not contain %q", stdout.String()+stderr.String(), tc.out)
			}
		})
	}
}
