package client

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// PLUGIN-110: the --project-scope refusals named the directory the caller
// passed. The plugin hooks print the error text on stderr and the trust skill
// shows --json errors to the model, so the Message and Error() are path-free.
// Kind, exit code and the wrapped cause are unchanged.

func TestPlugin110ProjectScopeRefusalsHaveNoPath(t *testing.T) {
	base := t.TempDir()
	parent := filepath.Join(t.TempDir(), "plugin110-marker-dir")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(parent, "plugin110-marker-file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(parent, "plugin110-marker-absent")
	for name, tc := range map[string]struct {
		dir      string
		notExist bool
	}{
		"missing": {dir: missing, notExist: true},
		"file":    {dir: file},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := projectScopeDirUnder(base, tc.dir)
			if err == nil {
				t.Fatalf("projectScopeDirUnder(%q) succeeded, want a usage error", tc.dir)
			}
			if got := ExitCode(err); got != ExitUsage {
				t.Fatalf("exit code = %d, want %d", got, ExitUsage)
			}
			var ce *Error
			if !errors.As(err, &ce) || ce.Kind != KindUsage {
				t.Fatalf("err = %#v, want a usage *Error", err)
			}
			if !strings.Contains(ce.Message, "--project-scope") {
				t.Fatalf("Message does not name the flag: %q", ce.Message)
			}
			for where, text := range map[string]string{
				"Message": ce.Message, "Remedy": ce.Remedy, "Error()": err.Error(),
				"payload": NewErrorPayload(err).Error,
			} {
				if strings.Contains(text, "plugin110-marker") || strings.Contains(text, parent) {
					t.Fatalf("%s names the path: %q", where, text)
				}
			}
			if tc.notExist && !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("err = %v, want the fs.ErrNotExist cause kept", err)
			}
		})
	}
}
