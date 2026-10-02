//go:build unix

package artifact

import (
	"os"
	"syscall"
)

// statUID returns the owner uid of fi when fi.Sys() is a *syscall.Stat_t,
// which it is for every os.Stat and os.Lstat result on Unix (ART-21).
func statUID(fi os.FileInfo) (uint64, bool) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, false
	}
	return uint64(st.Uid), true
}
