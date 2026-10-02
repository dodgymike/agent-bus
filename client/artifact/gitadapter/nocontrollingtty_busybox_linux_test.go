package gitadapter

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeBusyBoxScript mimics BusyBox's script(1), which has no -e option: it
// rejects the combined -qec the probe passes, prints usage and exits 1.
const fakeBusyBoxScript = `#!/bin/sh
echo "script: invalid option -- 'e'" >&2
echo "BusyBox v1.36.1 (2024-06-10 07:11:47 UTC) multi-call binary." >&2
echo "Usage: script [-afqt] [-c PROG] [OUTFILE]" >&2
exit 1
`

// TestGitAdapterNoControllingTerminalSkipsOnBusyBoxScript is
// TUI-25-FU-BUSYBOXSKIP's proof: when the script(1) on PATH cannot run the
// probe (BusyBox/Alpine script has no -e), TestGitAdapterNoControllingTerminal
// skips with a VACUOUS note, as its doc comment says, instead of failing.
// It re-runs the test binary with PATH holding only a fake BusyBox script
// and a link to the real cat, and judges the child's -test.v output.
func TestGitAdapterNoControllingTerminalSkipsOnBusyBoxScript(t *testing.T) {
	if os.Getenv(ttyProbeEnv) != "" {
		t.Skip("running inside the tty probe")
	}
	catBin, err := exec.LookPath("cat")
	if err != nil {
		t.Skip("cat is not on PATH")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh is not present; cannot run the fake script(1)")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "script"), []byte(fakeBusyBoxScript), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(catBin, filepath.Join(dir, "cat")); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(self, "-test.run", "^TestGitAdapterNoControllingTerminal$", "-test.v", "-test.count=1")
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PATH=") || strings.HasPrefix(kv, ttyProbeEnv) {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "PATH="+dir)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	o := out.String()
	if strings.Contains(o, "--- FAIL: TestGitAdapterNoControllingTerminal") || runErr != nil {
		t.Fatalf("TestGitAdapterNoControllingTerminal failed under a BusyBox-style script(1) instead of skipping (err=%v); output:\n%s", runErr, o)
	}
	if !strings.Contains(o, "--- SKIP: TestGitAdapterNoControllingTerminal") {
		t.Fatalf("TestGitAdapterNoControllingTerminal did not skip under a BusyBox-style script(1); output:\n%s", o)
	}
	if !strings.Contains(o, "VACUOUS") || !strings.Contains(o, "invalid option") {
		t.Errorf("skip reason does not name the unusable script(1) and its output; output:\n%s", o)
	}
}
