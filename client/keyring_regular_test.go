package client

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// PLUGIN-56-FU-MESSAGINGKEY-REGULAR: DirKeyRing.MessagingKey reads a pin only
// when the file it OPENED is a regular file. Before the fix a pin symlinked to
// /dev/zero (size 0 from stat) was read without bound, and a pin that was a
// FIFO, or symlinked to one, blocked forever in open.

const regularPeer = "bus-x.peer-regular"

// messagingKeyWithin calls MessagingKey on another goroutine and fails the
// test if it has not returned within d, so a regression that blocks in open
// or reads without bound fails instead of hanging the package.
func messagingKeyWithin(t *testing.T, ring *DirKeyRing, agentID string, d time.Duration) (ed25519.PublicKey, error) {
	t.Helper()
	type result struct {
		pub ed25519.PublicKey
		err error
	}
	ch := make(chan result, 1)
	go func() {
		pub, err := ring.MessagingKey(agentID)
		ch <- result{pub, err}
	}()
	select {
	case r := <-ch:
		return r.pub, r.err
	case <-time.After(d):
		t.Fatalf("MessagingKey(%s) did not return within %v; it blocked in open or read a non-regular file without bound", agentID, d)
		return nil, nil
	}
}

// releaseFIFO opens the write end of fifo without blocking and closes it, so a
// reader blocked in open (the pre-fix behaviour) returns and the test binary
// can exit. It is a no-op when nothing is blocked.
func releaseFIFO(fifo string) {
	if f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		_ = f.Close()
	}
}

func TestMessagingKeyRefusesNonRegular(t *testing.T) {
	if _, err := os.Stat("/dev/zero"); err != nil {
		t.Skipf("no /dev/zero on this platform: %v", err)
	}

	cases := []struct {
		name  string
		plant func(t *testing.T, pin, scratch string)
		kind  string // expected in the error text
	}{
		{
			name: "symlink to /dev/zero",
			plant: func(t *testing.T, pin, _ string) {
				if err := os.Symlink("/dev/zero", pin); err != nil {
					t.Fatal(err)
				}
			},
			kind: "device",
		},
		{
			name: "fifo",
			plant: func(t *testing.T, pin, _ string) {
				if err := syscall.Mkfifo(pin, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { releaseFIFO(pin) })
			},
			kind: "named pipe",
		},
		{
			name: "symlink to fifo",
			plant: func(t *testing.T, pin, scratch string) {
				fifo := filepath.Join(scratch, "pipe")
				if err := syscall.Mkfifo(fifo, 0o600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { releaseFIFO(fifo) })
				if err := os.Symlink(fifo, pin); err != nil {
					t.Fatal(err)
				}
			},
			kind: "named pipe",
		},
		{
			name: "directory",
			plant: func(t *testing.T, pin, _ string) {
				if err := os.Mkdir(pin, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			kind: "directory",
		},
		{
			name: "symlink to directory",
			plant: func(t *testing.T, pin, scratch string) {
				if err := os.Symlink(scratch, pin); err != nil {
					t.Fatal(err)
				}
			},
			kind: "directory",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			ring := NewDirKeyRing(t.TempDir())
			pin := filepath.Join(ring.Dir(), regularPeer+trustedKeyFileSuffix)
			tc.plant(t, pin, t.TempDir())

			pub, err := messagingKeyWithin(t, ring, regularPeer, 3*time.Second)
			if err == nil {
				t.Fatalf("MessagingKey returned key %x for a %s; want a refusal", pub, tc.name)
			}
			if pub != nil {
				t.Fatalf("MessagingKey returned a key (%x) alongside its error", pub)
			}
			// A damaged pin is not "no pin held": the operator remedy differs.
			if errors.Is(err, ErrNoTrustedKey) {
				t.Fatalf("error wraps ErrNoTrustedKey; a non-regular pin is a damaged pin, not an absent one: %v", err)
			}
			msg := err.Error()
			if !strings.Contains(msg, "not a regular file") || !strings.Contains(msg, tc.kind) || !strings.Contains(msg, regularPeer) {
				t.Fatalf("error %q does not say the pin for %s is not a regular file (%s)", msg, regularPeer, tc.kind)
			}

			// List reports the entry as damaged (empty PublicKey), and returns.
			// A directory pin is skipped by List by design, so only check
			// the entries List does read.
			done := make(chan []TrustedKey, 1)
			go func() {
				keys, _ := ring.List()
				done <- keys
			}()
			select {
			case keys := <-done:
				for _, k := range keys {
					if k.AgentID == regularPeer && k.PublicKey != "" {
						t.Fatalf("List reported key %s for a non-regular pin", k.PublicKey)
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatal("List did not return within 3s on a non-regular pin")
			}
		})
	}
}

func TestMessagingKeyRegularPinStillWorks(t *testing.T) {
	want := pinKey(t)
	body := base64.StdEncoding.EncodeToString(want) + "\n"

	t.Run("regular file", func(t *testing.T) {
		ring := NewDirKeyRing(t.TempDir())
		if err := os.WriteFile(filepath.Join(ring.Dir(), regularPeer+trustedKeyFileSuffix), []byte(body), trustedKeyFileMode); err != nil {
			t.Fatal(err)
		}
		got, err := messagingKeyWithin(t, ring, regularPeer, 3*time.Second)
		if err != nil || !got.Equal(want) {
			t.Fatalf("MessagingKey = %x, %v; want %x", got, err, want)
		}
	})

	// A symlink to a regular file is still read: `trust show` and
	// `trust remove` must agree on its fingerprint
	// (cmd/agent-busctl TestTrustCLILocalRemoveEdgeCases).
	t.Run("symlink to a regular file", func(t *testing.T) {
		ring := NewDirKeyRing(t.TempDir())
		target := filepath.Join(t.TempDir(), "elsewhere.key")
		if err := os.WriteFile(target, []byte(body), trustedKeyFileMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(ring.Dir(), regularPeer+trustedKeyFileSuffix)); err != nil {
			t.Fatal(err)
		}
		got, err := messagingKeyWithin(t, ring, regularPeer, 3*time.Second)
		if err != nil || !got.Equal(want) {
			t.Fatalf("MessagingKey = %x, %v; want %x", got, err, want)
		}
	})

	t.Run("missing pin is ErrNoTrustedKey", func(t *testing.T) {
		ring := NewDirKeyRing(t.TempDir())
		if _, err := messagingKeyWithin(t, ring, regularPeer, 3*time.Second); !errors.Is(err, ErrNoTrustedKey) {
			t.Fatalf("err = %v; want ErrNoTrustedKey", err)
		}
	})

	t.Run("oversized regular file refused", func(t *testing.T) {
		ring := NewDirKeyRing(t.TempDir())
		big := strings.Repeat("A", maxTrustedKeyFileBytes+1)
		if err := os.WriteFile(filepath.Join(ring.Dir(), regularPeer+trustedKeyFileSuffix), []byte(big), trustedKeyFileMode); err != nil {
			t.Fatal(err)
		}
		if _, err := messagingKeyWithin(t, ring, regularPeer, 3*time.Second); err == nil || errors.Is(err, ErrNoTrustedKey) {
			t.Fatalf("err = %v; want a size refusal", err)
		}
	})
}
