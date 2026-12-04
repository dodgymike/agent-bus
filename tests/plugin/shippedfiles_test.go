package plugin

// PLUGIN-93 — the plugin contents allow-list judges what would ship, not what
// is on disk. These rows build a throwaway git repo so the real
// plugins/agent-bus/libexec is never touched.

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"testing"
)

func TestPluginShippedFiles(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	run := func(dir string, args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = dir
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	setup := func(t *testing.T) (repo, pdir string) {
		repo = t.TempDir()
		pdir = filepath.Join(repo, "plugins", "agent-bus")
		run(repo, "init", "-q")
		write(filepath.Join(repo, ".gitignore"), "/plugins/agent-bus/libexec/\n")
		write(filepath.Join(pdir, "bin", "agent-busctl"), "#!/bin/sh\n")
		write(filepath.Join(pdir, "skills", "agent-bus", "SKILL.md"), "x\n")
		run(repo, "add", ".gitignore", "plugins")
		return
	}
	list := func(t *testing.T, pdir string) []string {
		t.Helper()
		got, err := pluginShippedFiles(pdir)
		if err != nil {
			t.Fatal(err)
		}
		sort.Strings(got)
		return got
	}
	has := func(got []string, want string) bool {
		for _, g := range got {
			if g == want {
				return true
			}
		}
		return false
	}

	t.Run("gitignored libexec binary is not listed", func(t *testing.T) {
		_, pdir := setup(t)
		write(filepath.Join(pdir, "libexec", "agent-busctl-linux-amd64"), "ELF")
		got := list(t, pdir)
		if has(got, "libexec/agent-busctl-linux-amd64") || len(got) != 2 {
			t.Errorf("got %v, want only the two tracked files", got)
		}
	})
	t.Run("other ignored files are listed", func(t *testing.T) {
		repo, pdir := setup(t)
		write(filepath.Join(repo, ".gitignore"), "/plugins/agent-bus/libexec/\n*.pem\n")
		write(filepath.Join(pdir, "hooks", "k.pem"), "x")
		write(filepath.Join(pdir, "libexec", "stray.sh"), "x")
		got := list(t, pdir)
		if !has(got, "hooks/k.pem") || !has(got, "libexec/stray.sh") {
			t.Errorf("got %v, want the ignored .pem and the non-binary libexec file listed", got)
		}
	})
	t.Run("untracked non-ignored file is listed", func(t *testing.T) {
		_, pdir := setup(t)
		write(filepath.Join(pdir, "hooks", "evil.sh"), "x")
		if got := list(t, pdir); !has(got, "hooks/evil.sh") {
			t.Errorf("got %v, want hooks/evil.sh listed", got)
		}
	})
	t.Run("tracked file under libexec is listed", func(t *testing.T) {
		repo, pdir := setup(t)
		write(filepath.Join(pdir, "libexec", "agent-busctl-linux-amd64"), "ELF")
		run(repo, "add", "-f", "plugins/agent-bus/libexec")
		if got := list(t, pdir); !has(got, "libexec/agent-busctl-linux-amd64") {
			t.Errorf("got %v, want the force-added libexec file listed", got)
		}
	})
}
