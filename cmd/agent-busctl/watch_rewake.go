package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// `watch --signal --rewake` (PLUGIN-142): the wake watcher for a Claude Code
// command hook with "asyncRewake": true.
//
// Plugin monitors do not start in every client (the desktop app ran none,
// 2026-12-13), and a session with no monitor was never woken. Claude Code
// documents one plugin-declared way to wake an idle session without a
// monitor: a command hook with asyncRewake runs in the background and "wakes
// Claude on exit code 2"; its stderr (or stdout if stderr is empty) is shown
// to Claude as a system reminder (code.claude.com/docs/en/hooks, DECISIONS.md
// 2026-12-13 PLUGIN-142). The plugin runs this mode from SessionStart and
// from every Stop.
//
// Exit status is the whole protocol, so it is fixed here:
//
//	2  a wake: stderr is exactly the one wake line (count and sender ids, no
//	   body), stdout is empty. Nothing else ever exits 2.
//	0  no wake: --for elapsed, a newer waiter took over, no identity, the
//	   message was already announced by another wake path, a spent budget.
//	   Diagnostics on stderr.
//	1  any failure (a bad flag included, which would otherwise be exit 2 and
//	   wake the session with a usage message). Diagnostics on stderr.
//
// Only this process's own wake line is on stderr when it exits 2: everything
// written to stderr before the wake is buffered and dropped, store and client
// warnings included. A panic in this goroutine is recovered to exit 1; a
// panic on another goroutine or a Go runtime fatal error still exits 2.
//
// One waiter serves a store: the newest. Two sessions in one project share a
// store, so an idle session stops being woken by this path once the other
// session ends a turn (that session's waiter supersedes it). The monitor,
// where it runs, is per session and is not affected.
//
// It does NOT long-poll. The bus admits one parked poll (/v1/wait) per agent
// and refuses a second with 409 (exit 7), so a waiter that long-polled would
// stop the plugin monitor, or an agent's own `watch`, on the same identity.
// It reads what is waiting with the non-parking read the hooks use
// (client.Inbox with Peek: GET /v1/messages, nothing moves, ids a wake read
// already showed are skipped) every rewakePollInterval. A message already
// announced by any wake path is skipped through the wake claim record
// (wakeclaim.go), so the same unread message wakes the session once.

// rewakeMaxStderr bounds the diagnostics buffered while the waiter runs.
const rewakeMaxStderr = 64 << 10

// rewakeOwnerFileName names the newest --rewake waiter of a store. A waiter
// that finds another token there has been superseded and stops.
const rewakeOwnerFileName = "wake-rewake.owner"

// rewakeRequested reports whether args name --rewake in a form the flag
// package accepts. It runs before flag parsing, so a parse failure is still
// mapped away from exit 2.
func rewakeRequested(args []string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		name := strings.TrimLeft(a, "-")
		if dashes := len(a) - len(name); dashes < 1 || dashes > 2 {
			continue
		}
		if i := strings.IndexByte(name, '='); i >= 0 {
			name = name[:i]
		}
		if name == "rewake" {
			return true
		}
	}
	return false
}

// cappedBuffer keeps the first max bytes written to it and drops the rest.
type cappedBuffer struct {
	buf     bytes.Buffer
	max     int
	dropped bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		if len(p) > room {
			b.buf.Write(p[:room])
			b.dropped = true
		} else {
			b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.dropped = true
	}
	return len(p), nil
}

// rewakePollInterval is how often the waiter reads the inbox. A var so tests
// can shorten it.
var rewakePollInterval = 20 * time.Second

// rewakeMaxFor bounds --for. The plugin's hook passes 59m with a 3600 s hook
// timeout; a longer --for is refused rather than outliving any hook timeout
// a client is likely to accept.
const rewakeMaxFor = 24 * time.Hour

// runWatchRewake is `watch --signal --rewake --for <dur>`: stdout is never
// written, stderr is buffered, and the outcome is mapped to the exit status
// described above.
func runWatchRewake(ctx context.Context, env *cliEnv, args []string) (retErr error) {
	stderr := env.stderr
	// An unrecovered panic exits 2, which would wake the session and show the
	// model a stack trace. Recover it to exit 1 and print no panic value (it
	// can hold data). A panic on another goroutine or a Go runtime fatal error
	// cannot be recovered here and still exits 2.
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintln(stderr, "agent-busctl watch --rewake: internal error")
			retErr = watchExit{code: 1}
		}
	}()
	diag := &cappedBuffer{max: rewakeMaxStderr}
	env.stderr = diag
	env.stdout = io.Discard
	env.g.json = false
	env.out.json = false

	line, err := rewakeWait(ctx, env, args)

	if err == nil && line != "" {
		// The buffered diagnostics, including any store or client WARNING
		// (a credential file mode that was tightened, say), are dropped on a
		// wake so the model sees only the wake line. The next run of any
		// command reports a warning that still applies.
		fmt.Fprintln(stderr, line)
		return watchExit{code: 2}
	}
	_, _ = stderr.Write(diag.buf.Bytes())
	if diag.dropped {
		fmt.Fprintln(stderr, "agent-busctl watch: (further diagnostics dropped)")
	}
	if err == nil {
		return watchExit{code: 0}
	}
	if err == flagErrHelp {
		fmt.Fprintln(stderr, "agent-busctl watch: help is not printed with --rewake; run `agent-busctl watch --help`")
		return watchExit{code: 1}
	}
	fmt.Fprintf(stderr, "agent-busctl watch --rewake: %s\n", rewakeErrorText(err))
	return watchExit{code: 1}
}

// rewakeWait waits for a wake. It returns the wake line, or "" and nil when
// the waiter ended without one, or an error.
func rewakeWait(ctx context.Context, env *cliEnv, args []string) (string, error) {
	fs, diagnostics := newCommandFlagSet("watch", env.g)
	signal := fs.Bool("signal", false, "required with --rewake")
	fs.Bool("rewake", false, "wait for one wake for an asyncRewake hook")
	forDur := fs.Duration("for", 0, "stop after this much wall-clock time")
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			return "", err
		}
		return "", flagError("agent-busctl watch", diagnostics, err)
	}
	if err := requireNoArgs("watch", fs.Args()); err != nil {
		return "", err
	}
	if !*signal || *forDur <= 0 || *forDur > rewakeMaxFor {
		return "", &client.Error{
			Kind:    client.KindUsage,
			Op:      "agent-busctl watch",
			Message: "--rewake needs --signal and a --for above 0 and at most " + rewakeMaxFor.String() + "; it takes no other watch flag",
			Remedy:  "run `agent-busctl watch --signal --rewake --for <dur>` with --for below the hook's timeout",
		}
	}
	deadline := time.Now().Add(*forDur)
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	// The cached session is reused across reads, as in hook mode: one
	// handshake per read would use up the bus's per-agent session cap.
	env.g.persistSession = true

	c, err := rewakeClient(env)
	if err != nil || c == nil {
		return "", err
	}
	warned := len(c.Store().Warnings())
	defer func() {
		for _, w := range c.Store().Warnings()[warned:] {
			fmt.Fprintf(env.stderr, "agent-busctl: WARNING: %s\n", w)
		}
		for _, w := range c.Warnings() {
			fmt.Fprintf(env.stderr, "agent-busctl: WARNING: %s\n", w)
		}
	}()
	superseded, err := takeRewakeOwnership(c.Store().Dir())
	if err != nil {
		return "", err
	}
	note := func(format string, a ...interface{}) {
		fmt.Fprintf(env.stderr, "agent-busctl watch --rewake: "+format+"\n", a...)
	}

	for {
		if superseded() {
			note("a newer waiter serves this credential store; stopping")
			return "", nil
		}
		line, err := rewakeCheckFn(ctx, c, note)
		if err != nil {
			if ctx.Err() != nil {
				return "", nil
			}
			k := client.KindOf(err)
			if k != client.KindNetwork && k != client.KindServer {
				return "", err
			}
			note("%v; trying again in %s", err, rewakePollInterval)
		} else if line != "" {
			return line, nil
		}
		t := time.NewTimer(rewakePollInterval)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", nil
		case <-t.C:
		}
	}
}

// rewakeCheckFn is rewakeCheck; a var so a test can make it panic.
var rewakeCheckFn = rewakeCheck

// rewakeCheck reads what is waiting (a peek: nothing moves) and, when an
// allowlisted sender has a message no wake path has announced, spends one
// wake and returns the wake line.
func rewakeCheck(ctx context.Context, c *client.Client, note func(string, ...interface{})) (string, error) {
	store := c.Store()
	policy, err := store.LoadSenderPolicy()
	if err != nil {
		note("not waking: %v", err)
		return "", nil
	}
	if len(policy.Allowed()) == 0 {
		// Nothing can wake; the bus is not contacted.
		return "", nil
	}
	res, err := c.Inbox(ctx, client.InboxOptions{Limit: hookReadLimit, Peek: true})
	if err != nil {
		return "", err
	}
	var waking []wakeMsg
	for _, m := range res.Messages {
		d := policy.Decide(m)
		if !d.Wake {
			if kn, ok := wakeKeyNote(d); ok {
				note("%s", kn)
			}
			continue
		}
		waking = append(waking, wakeMsg{id: m.MessageID, sender: d.Sender})
	}
	if len(waking) == 0 {
		return "", nil
	}
	var line string
	announceWakes(store.Dir(), waking, func(s string) { note("%s", s) }, func(count int, senders []string) bool {
		r, err := store.ConsumeWake(signalSessionKey, client.WakeLimits{}, time.Now())
		if err != nil {
			note("not waking: %v", err)
			return false
		}
		if !r.Allowed {
			note("not waking: %s", r.Reason)
			return false
		}
		line = signalWakeLine(count, senders)
		return true
	})
	return line, nil
}

// rewakeErrorText is the error's message and remedy on one line.
func rewakeErrorText(err error) string {
	var ce *client.Error
	if errors.As(err, &ce) {
		if ce.Remedy != "" {
			return ce.Message + " (" + ce.Remedy + ")"
		}
		return ce.Message
	}
	return err.Error()
}

// rewakeClient returns the client to watch with, or nil and no error when the
// selected store has no identity: a hook starts a waiter after every turn, so
// it exits 0 at once rather than waiting as the monitor does. It does not
// create the store directory.
func rewakeClient(env *cliEnv) (*client.Client, error) {
	absent, err := signalStoreAbsent(env)
	if err != nil {
		return nil, err
	}
	if absent {
		return nil, nil
	}
	c, err := env.client()
	if err != nil {
		return nil, err
	}
	if _, ierr := c.Identity(); ierr != nil {
		ids, _, lerr := c.Identities()
		if lerr != nil || len(ids) != 0 {
			return nil, ierr
		}
		return nil, nil
	}
	return c, nil
}

// takeRewakeOwnership records a fresh random token as the store's newest
// --rewake waiter and returns a check that reports true once another waiter
// has replaced it. Only one waiter per store is live: the newest. An older
// one stops at its next poll and never wakes, so the number of waiting
// processes stays at about one however many turns end within --for.
func takeRewakeOwnership(storeDir string) (func() bool, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(raw[:])
	path := filepath.Join(storeDir, rewakeOwnerFileName)
	if err := writeFileAtomic(path, []byte(token+"\n")); err != nil {
		return nil, fmt.Errorf("could not record this waiter in the credential store: %w", err)
	}
	return func() bool {
		f, err := openNoFollow(path)
		if err != nil {
			// Removed or replaced by something that is not a plain file:
			// nobody newer is known. Keep serving.
			return false
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, 128))
		if err != nil {
			return false
		}
		return strings.TrimSpace(string(b)) != token
	}, nil
}
