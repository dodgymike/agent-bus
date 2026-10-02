//go:build !unix

package artifact

import "os"

// statUID reports false outside Unix: there is no numeric owner, and the
// permission bits are synthesized and do not describe who can write, so
// checkDestinationOwner applies neither rule (ART-21).
func statUID(fi os.FileInfo) (uint64, bool) { return 0, false }
