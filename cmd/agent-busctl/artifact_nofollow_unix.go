//go:build unix

package main

import (
	"errors"
	"os"
	"syscall"
)

// openNoFollow opens path read-only and fails if its last component is a
// symlink (O_NOFOLLOW). Used by `artifact receive` to read an existing file
// it may re-acknowledge; the caller also compares it with an Lstat.
//
// O_NONBLOCK: if the entry was swapped for a FIFO after the Lstat, the open
// returns at once instead of waiting for a writer. The caller's SameFile and
// IsRegular checks then refuse it. On a regular file O_NONBLOCK has no effect.
//
// A symlink found at open time (ELOOP, the entry was swapped after the Lstat)
// is reported as errEntryNotPlainFile: that is a fact about the entry, not a
// local fault.
func openNoFollow(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, syscall.ELOOP) {
		return nil, errEntryNotPlainFile
	}
	return f, err
}
