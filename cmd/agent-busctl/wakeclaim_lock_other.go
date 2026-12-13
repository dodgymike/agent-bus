//go:build !unix

package main

import (
	"errors"
	"time"
)

// lockWakeClaim has no flock here. The plugin ships for Linux and macOS only;
// elsewhere a claim fails and each wake path announces without one, as before
// PLUGIN-142.
func lockWakeClaim(path string, timeout time.Duration) (func(), error) {
	return nil, errors.New("wake claims need flock, which this platform does not have")
}
