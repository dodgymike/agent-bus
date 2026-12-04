package main

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// signalNoIdentityRemedy is the remedy of client/store.go noIdentityError,
// repeated for the --for-elapsed error, which is raised before any store is
// opened. TestWatchNoIdentityRemedyMatchesStore keeps the two equal.
const signalNoIdentityRemedy = "enrol with an invite: `agent-busctl enrol --invite-file <file> --name <name>`; in a Claude Code plugin session, ask the user to run `/agent-bus:join <invite-file> <name>`"

// waitForSignalIdentity is `watch --signal`'s start-up when the selected store
// has no identity: the plugin monitor runs in every project, including ones
// nobody has joined, and every stdout line it prints wakes the session.
//
// It returns the client to watch with once the store holds an identity. While
// there is none it prints nothing on stdout, does not create the store
// directory (client.New would), and checks again every
// watchIdentityPollInterval. A store directory that does not exist is "no
// identity", as in `inbox --hook-context`. Once the directory exists the
// client is built and the store is re-read on each check.
//
// A nil client with a nil error means ctx was cancelled while waiting: the
// caller exits 0, as a signalled watch does. When *forDur is set it bounds the
// wait; the time spent is subtracted from *forDur, and if it elapses with no
// identity the result is the no-identity error (exit 3).
//
// Only "no identity has been enrolled" waits. Any other failure (a store that
// cannot be opened, a conflicting AGENT_BUS_IDENTITY, a --as that names no
// stored identity while others exist) is returned at once, as before.
func waitForSignalIdentity(ctx context.Context, env *cliEnv, forDur *time.Duration) (*client.Client, error) {
	var deadline time.Time
	if *forDur > 0 {
		deadline = time.Now().Add(*forDur)
	}
	announced := false
	// pause waits one interval. It reports stop when ctx is done and expired
	// when --for has already elapsed (no further check is made).
	pause := func() (stop, expired bool) {
		if !announced {
			announced = true
			// STDERR only. No path: the plugin keeps paths out of text the
			// model may read (PLUGIN-71).
			fmt.Fprintf(env.stderr, "agent-busctl watch: no identity is enrolled in the selected store; waiting for one (checking every %s)\n", watchIdentityPollInterval)
		}
		d := watchIdentityPollInterval
		if !deadline.IsZero() {
			rem := time.Until(deadline)
			if rem <= 0 {
				return false, true
			}
			if rem < d {
				d = rem
			}
		}
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return true, false
		case <-t.C:
			return false, false
		}
	}
	remaining := func() {
		if deadline.IsZero() {
			return
		}
		rem := time.Until(deadline)
		if rem < time.Millisecond {
			// client.Watch reads 0 as "unbounded"; the run is still bounded.
			rem = time.Millisecond
		}
		*forDur = rem
	}

	// Phase 1: no store directory. Nothing may create it.
	for {
		absent, err := signalStoreAbsent(env)
		if err != nil {
			return nil, err
		}
		if !absent {
			break
		}
		stop, expired := pause()
		if stop {
			return nil, nil
		}
		if expired {
			return nil, &client.Error{
				Kind:    client.KindConfig,
				Op:      "identity",
				Message: "no identity has been enrolled before --for elapsed",
				Remedy:  signalNoIdentityRemedy,
			}
		}
	}

	// Phase 2: the directory exists. Build the client once and re-read the
	// store until it holds an identity.
	c, err := env.client()
	if err != nil {
		return nil, err
	}
	waited := false
	for {
		_, ierr := c.Identity()
		if ierr == nil {
			if waited {
				// OpenStore checks the credential file's mode only when the
				// store is opened, and the file did not exist then. Open it
				// again so a loose mode is tightened and warned about.
				if c, err = env.client(); err != nil {
					return nil, err
				}
			}
			remaining()
			return c, nil
		}
		ids, _, lerr := c.Identities()
		if lerr != nil || len(ids) != 0 {
			// A store that holds identities but none resolves is not the
			// "nothing enrolled yet" case; report it as before.
			return nil, ierr
		}
		waited = true
		stop, expired := pause()
		if stop {
			return nil, nil
		}
		if expired {
			return nil, ierr
		}
	}
}

// signalStoreAbsent reports whether the store directory the globals select
// does not exist. It follows the selection `inbox --hook-context` uses before
// it builds a client: resolveIdentityDir, then AGENT_BUS_IDENTITY, then the
// default store. Errors from resolveIdentityDir (a conflicting
// --identity/--project-scope/AGENT_BUS_IDENTITY) are returned unchanged. Any
// stat result other than "does not exist" reports present, so client.New sees
// the path and reports what is wrong with it.
func signalStoreAbsent(env *cliEnv) (bool, error) {
	dir, err := env.resolveIdentityDir()
	if err != nil {
		return false, err
	}
	if dir == "" {
		if v, ok := env.lookupEnv(client.EnvIdentityDir); ok && v != "" {
			// Read as client.Config.ApplyEnv reads it. client.New refuses a
			// whitespace-only value; report "present" so that refusal is
			// what the caller sees, not a silent wait.
			if strings.TrimSpace(v) == "" {
				return false, nil
			}
			dir = v
		} else if d, derr := client.DefaultIdentityDir(); derr == nil {
			dir = d
		}
	}
	if dir == "" {
		return false, nil
	}
	return storeDirAbsent(dir, false), nil
}

// storeDirAbsent is the shared "is there a store directory here" check used by
// signalStoreAbsent (watch) and the inbox hook. The two callers differ on
// purpose in what else counts as absent:
//
//   - nonDirIsAbsent=false (watch): only "does not exist" is absent. Any other
//     stat result, including a non-directory or EACCES, reports present so
//     client.New sees the path and reports what is wrong with it.
//   - nonDirIsAbsent=true (inbox hook): any stat error, or a path that is not
//     a directory, is absent, so the hook returns without output and without
//     letting client.New create or complain about the path.
//
// os.Stat follows symlinks; a dangling symlink is absent for both.
func storeDirAbsent(dir string, nonDirIsAbsent bool) bool {
	fi, err := os.Stat(dir)
	if err != nil {
		return nonDirIsAbsent || os.IsNotExist(err)
	}
	return nonDirIsAbsent && !fi.IsDir()
}
