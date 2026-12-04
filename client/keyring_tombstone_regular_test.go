package client

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// PLUGIN-95: readTombstoneFile reads through readTrustedKeyFile, so the
// regular-file decision is made on the opened descriptor and the read is
// non-blocking and bounded.

const tombstonePeer = "bus-x.peer-tombstone"
const tombstoneFP = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func tombstoneWithin(t *testing.T, p string, d time.Duration) (string, bool) {
	t.Helper()
	type result struct {
		fp  string
		rem bool
	}
	ch := make(chan result, 1)
	go func() {
		fp, rem := readTombstoneFile(p)
		ch <- result{fp, rem}
	}()
	select {
	case r := <-ch:
		return r.fp, r.rem
	case <-time.After(d):
		t.Fatalf("readTombstoneFile(%s) did not return within %v", p, d)
		return "", false
	}
}

func TestReadTombstoneFileNonRegularAndRegular(t *testing.T) {
	name := tombstonePeer + trustTombstoneSuffix
	cases := []struct {
		name   string
		plant  func(t *testing.T, p, scratch string)
		wantFP string
	}{
		{"fifo", func(t *testing.T, p, _ string) {
			if err := syscall.Mkfifo(p, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { releaseFIFO(p) })
		}, ""},
		{"symlink to fifo", func(t *testing.T, p, scratch string) {
			fifo := filepath.Join(scratch, "pipe")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { releaseFIFO(fifo) })
			if err := os.Symlink(fifo, p); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"directory", func(t *testing.T, p, _ string) {
			if err := os.Mkdir(p, 0o700); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"oversized", func(t *testing.T, p, _ string) {
			big := strings.Repeat("a", maxTrustedKeyFileBytes+1)
			if err := os.WriteFile(p, []byte(big), 0o600); err != nil {
				t.Fatal(err)
			}
		}, ""},
		{"regular file", func(t *testing.T, p, _ string) {
			if err := os.WriteFile(p, []byte(tombstoneFP+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, tombstoneFP},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), name)
			tc.plant(t, p, t.TempDir())
			fp, removed := tombstoneWithin(t, p, 3*time.Second)
			if !removed {
				t.Fatalf("removed = false; a present tombstone must report removed")
			}
			if fp != tc.wantFP {
				t.Fatalf("fingerprint = %q; want %q", fp, tc.wantFP)
			}
		})
	}

	t.Run("missing", func(t *testing.T) {
		if _, removed := tombstoneWithin(t, filepath.Join(t.TempDir(), name), 3*time.Second); removed {
			t.Fatal("missing tombstone reported removed")
		}
	})
}

// TestReadTombstoneFileUsesBoundedReader pins the structure: a path stat
// followed by os.ReadFile is the race this task closed. The behavioural cases
// above cannot observe a swap between the stat and the read, so the source is
// checked as well.
func TestReadTombstoneFileUsesBoundedReader(t *testing.T) {
	src, err := os.ReadFile("keyring.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	i := strings.Index(s, "func readTombstoneFile(")
	if i < 0 {
		t.Fatal("readTombstoneFile not found")
	}
	body := s[i:]
	if j := strings.Index(body, "\n}\n"); j >= 0 {
		body = body[:j]
	}
	if strings.Contains(body, "os.ReadFile(") {
		t.Fatal("readTombstoneFile calls os.ReadFile; it must use readTrustedKeyFile")
	}
	if !strings.Contains(body, "readTrustedKeyFile(") {
		t.Fatal("readTombstoneFile does not call readTrustedKeyFile")
	}
}
