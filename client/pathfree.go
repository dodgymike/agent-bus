package client

import (
	"errors"
	"io/fs"
	"os"
)

// causeText renders err for a warning or an error message without the path a
// filesystem error carries (task e73b6c0d).
//
// The store directory can be the identity-directory variable's value, and the
// CLI prints Store warnings on stderr in every mode and error messages in
// --json and hook output, all of which can reach the model. *fs.PathError and
// *os.LinkError put the path in Error(), so when err is or wraps one, only the
// *Error's Op (when there is one), the fs operation and the system error are
// kept: "cursor store: open: permission denied".
//
// The *Error's Message is DROPPED in that case, even when it is path-free.
// Since PLUGIN-126 (c1d6215) the client/store.go messages (load, saveJSON,
// lockFile) name no path, but causeText does not rely on that: a Message
// built elsewhere may still name one, and a substring check against the fs
// error's path cannot tell, because a Message can name a parent of that
// path. Dropping the Message keeps this function path-free for any caller.
//
// Any other error is rendered with Error(). An *Error built in this package
// renders Op and Message only, so it is path-free when its Message is. The
// client/store.go lock timeout has no fs cause, so it reaches here as
// Error(); since PLUGIN-126 its Message names the lock by file name only.
func causeText(err error) string {
	if err == nil {
		return ""
	}
	prefix := ""
	var ce *Error
	if errors.As(err, &ce) && ce.Op != "" {
		prefix = ce.Op + ": "
	}
	sys := func(e error) string {
		if e == nil {
			return "unknown error"
		}
		return e.Error()
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return prefix + pe.Op + ": " + sys(pe.Err)
	}
	var le *os.LinkError
	if errors.As(err, &le) {
		return prefix + le.Op + ": " + sys(le.Err)
	}
	return err.Error()
}
