//go:build unix

package main

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// lockWakeClaim takes an exclusive flock on path, creating it (mode 0600, not
// following a symlink), and waits up to timeout. The lock is released when the
// returned func runs or the process exits, so a crashed holder leaves no stale
// lock. The lock file itself is never removed.
func lockWakeClaim(path string, timeout time.Duration) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errWakeClaimBusy
		}
		time.Sleep(20 * time.Millisecond)
	}
}
