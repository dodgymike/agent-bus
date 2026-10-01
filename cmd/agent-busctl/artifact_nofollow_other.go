//go:build !unix

package main

import "os"

// openNoFollow has no O_NOFOLLOW to use here, so it reports every entry as
// not a plain file. `artifact receive` then treats an existing file at the
// target name as a conflict (refused, exit 10) rather than re-acknowledging
// it.
func openNoFollow(path string) (*os.File, error) {
	return nil, errEntryNotPlainFile
}
