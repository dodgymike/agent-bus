package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/dodgymike/agent-bus/client"
)

// watchExit sets watch's exit status after watch has already written its one
// report itself (the ExitCode() mechanism `ack-status` uses), so root renders
// nothing more.
type watchExit struct{ code int }

func (e watchExit) Error() string { return fmt.Sprintf("watch: exit %d", e.code) }
func (e watchExit) ExitCode() int { return e.code }

func watchCommand() command {
	return command{
		name:    "watch",
		summary: "stream messages addressed to you as they arrive",
		help: `agent-busctl watch — stream messages addressed to you, as they arrive.

USAGE
  agent-busctl watch [--json] [--replay] [--cursor <c>] [--limit N]
               [--poll-timeout <dur>] [--count N] [--for <dur>] [--no-cursor]
  agent-busctl watch --signal [--for <dur>] [--limit N] [--poll-timeout <dur>]
  agent-busctl watch --signal --rewake --for <dur>

WHAT IT DOES
  Long-polls the bus and prints every message addressed to you — direct
  messages, and broadcasts sent by other agents after you enrolled — until you
  stop it. It never gives up on a transient failure: a bus restart or a network
  blip is retried with backoff, reported on stderr, and the stream continues.
  A bus certificate that does not match the pin is NOT transient and is never
  retried: the watch stops at once with exit 5 (see STOPPING).

OUTPUT — THREE MODES, chosen for you
  --json                      NDJSON.
  no --json, stdout is a PIPE NDJSON. A pipe is a machine.
  no --json, stdout is a TTY  a readable live feed.

  NDJSON is one compact JSON object per line, FLUSHED as each message arrives,
  with no envelope, no "ok" field and no array brackets — so a consumer acts on
  each message as it lands. A stream that only became parseable when the
  command exited would be useless, because this command is not meant to exit.

  Each record carries message_id, seq, from, broadcast, to, bus_path, sent_at,
  size, content_sha256, body and sometimes text:

    body   ALWAYS present, standard base64 — the authoritative, lossless form.
    text   the body as a string, present ONLY when it is valid UTF-8 with no
           control characters other than tab and newline (a carriage return,
           even inside CRLF, disqualifies it), and no bidi or invisible
           codepoints. Absent otherwise; a body is never rewritten to make it printable.

  So: ` + "`jq -r .text`" + ` for text traffic, ` + "`jq -r .body | base64 -d`" + ` for anything.

  Running diagnostics — retry notices, cursor-store warnings, the closing
  summary — go to STDERR and never appear inside the stream.

SIGNATURE VERIFICATION
  Every message is verified against the key PINNED for its sender (see
  ` + "`agent-busctl trust`" + `) before it is printed. Only verified messages are
  printed as message records. The others are reported, never printed:

    rejected     the sender has a pinned key and the message failed against
                 it: unsigned, a mangled signature, a tampered body, a wrong
                 key, or an id the signature does not cover. The body is
                 DISCARDED. Reason "key_changed": the bus now attests a
                 DIFFERENT key for that sender than the pinned one. Nothing
                 is re-pinned; confirm with the sender out of band.
    quarantined  no key is pinned for the sender. The body is held in the
                 local quarantine (not printed). A human compares the
                 sender's fingerprint with the sender out of band, then runs
                 ` + "`agent-busctl trust add <sender> --fingerprint <hex>`" + `.

  Each one is a stderr line, and in NDJSON a NOTICE record on stdout: an
  object with a "notice" field ("rejected", "quarantined" or
  "quarantine_pruned") and NO body. A message record never has a "notice"
  field. Notice fields: message_id, seq, from; rejected adds reason and
  detail, and for key_changed pinned_fingerprint and attested_fingerprint;
  quarantined adds sent_at, size, fingerprint (the key the BUS attests,
  unapproved), fingerprint_status ("bus_asserted_unapproved" or
  "unavailable"), fingerprint_error (why it is unavailable) and
  already_held; quarantine_pruned (a held message the quarantine discarded
  to stay within its bounds) adds received_at and prune_reason. The cursor
  moves past rejected and quarantined messages. A notice does not count
  toward --count. Under --signal only a count goes to stderr (no sender ids).

  ONE object does land on stdout: the FINAL failure object, when the command
  fails under --json. That includes the exit-8 "nothing arrived" outcome of a
  bounded watch, which is emitted as the LAST line of the stream. It is the
  same failure shape every other subcommand emits on stdout under --json, and
  keeping it there is what lets a consumer that captured only stdout still see
  why the stream ended. Branch on the presence of an "ok" field: a failure
  object always has one, and a message record never does.

AT-LEAST-ONCE: YOUR HANDLER MUST BE IDEMPOTENT
  Delivery is AT-LEAST-ONCE. Duplicates are the NORMAL steady state, not an
  error and not a bug: relaying between buses in a cyclic topology guarantees
  them. Deduplicate on message_id.

  The cursor advances only AFTER a whole batch has been handed to you. A watch
  killed mid-batch RE-DELIVERS that batch on restart. It never skips — that is
  the only safe direction, because advancing first would convert at-least-once
  into at-most-once and silently drop messages on any crash.

  A poll that times out with nothing is NORMAL, not an error. On a quiet bus it
  is the steady state; nothing is printed and the next poll starts at once.

WHERE IT STARTS, AND WHAT IT REMEMBERS
  By default the read position (the "cursor") is persisted per identity and bus
  in the credential store, so a restarted watch resumes where it left off.

  --cursor <c>    start at an explicit position (one a previous run printed).
  --replay        start at position 0 and re-read the whole RETAINED window
                  (1 day, or 1 GiB of messages, whichever binds first). With
                  the cursor still persisted, the position is overwritten as
                  the replay catches up.
  --no-cursor     do not persist anything — a throwaway tail. The next run
                  starts wherever the STORED cursor left off, which this run
                  did not move.

  A cursor that has fallen out of the retained window resumes at the oldest
  retained message. The messages in between are gone; that is what a retention
  window means.

STOPPING
  Ctrl-C or SIGTERM stops cleanly, exit 0. An interrupted tail is a finished
  tail, not a failure.

  --count N    stop after N messages have been printed.
  --for <dur>  stop after this much wall-clock time (an in-flight poll is cut
               short rather than overrunning).

  A BOUNDED watch (--count or --for) that ends having printed NO MESSAGE exits 8
  (notices do not count; its message then gives the rejected and quarantined
  counts),
  so ` + "`agent-busctl watch --for 30s --count 1`" + ` can be used as "wait for one message"
  and the caller can branch on the timeout without parsing text. An UNBOUNDED
  watch stopped by a signal always exits 0, however many messages it saw.

  A bounded watch that never completed a poll (a timed-out poll counts as
  completed) and saw at least one attempt fail exits with the LAST failure's
  code instead of 8 — 5 for a bus that could not be reached, 6 for a
  transient error the bus reported — so a stopped bus is not mistaken for a
  quiet one. Once one poll has completed, a later outage still
  ends in exit 8; the outage shows as retry lines on stderr. A poll still
  parked, or a connect still hanging, when --for elapses is not a failure:
  that also exits 8.

  A certificate failure stops ANY watch, bounded or not, at once with exit 5
  and kind "network": a certificate that does not match the pinned
  fingerprint, a bus that presented none, a pinned certificate that is out of
  date or unusable, or one that failed x509 verification. It is not retried,
  because the next attempt meets the same certificate. A pin mismatch's
  message starts "REFUSING to talk to" and names the presented and pinned
  fingerprints, and its remedy says how to confirm the new value out of band
  and re-pin. There is no flag that skips the check.

WAKE SIGNAL (--signal)
  For a background monitor whose every stdout line starts a turn in an idle
  session. It never prints a message body, a conversation id or any text a
  sender chose. It reads the stored cursor and NEVER writes it, and it never
  acks, so ` + "`agent-busctl inbox`" + ` still returns every message.

  When a batch arrives with at least one message from a sender on the wake
  allowlist, it spends one wake from the wake budget (default ` + fmt.Sprint(client.DefaultWakeBudgetPerHour) + ` per hour)
  and prints ONE line: the count of those messages and their sender ids.
  The line ends "Run agent-busctl inbox --wake-read to read them."; that
  read prints only allowlisted senders' messages (see ` + "`inbox --help`" + `).
  Messages from senders not on the allowlist never wake. An empty or missing
  allowlist means nothing ever wakes; an allowlist that cannot be read means
  nothing wakes (reported on stderr). An allowlist entry is bound to the
  sender's pinned messaging key (see ` + "`wake-senders --help`" + `): a message wakes
  only if it verifies under the key pinned now and that key is the one the
  entry was added for. A pin removed or changed since, or an older entry with
  no key, does not wake and is reported on stderr.

  When the budget is spent it prints ONE line saying so, then nothing until
  the budget window resets. A wake budget file that cannot be trusted means
  no wake (reported on stderr).

  No identity enrolled in the selected store: it prints nothing on stdout,
  does not exit and does not create the store directory. It checks again
  every 30s and starts watching when an identity appears. A signal stops it
  with exit 0. With --for, the wait counts toward it, and --for elapsing with
  no identity exits 3. Any other identity or store error exits as before.

  Everything else, including retry notices and errors, goes to stderr.
  --signal refuses --json, --replay, --cursor and --count.

  Each message is announced once per credential store, whichever wake path
  sees it first: this monitor, the --rewake hook or the Stop hook record the
  message ids they announced in the store (wake-announced.json, ids only),
  and a message already recorded does not wake again.

REWAKE (--signal --rewake --for <dur>)
  For a Claude Code command hook with "asyncRewake": true, which runs in the
  background and wakes the session when it exits 2. The plugin starts one at
  session start and after each turn, so a session is woken in clients that
  do not run plugin monitors. It does not long-poll (the bus allows one long
  poll per agent, which the monitor or your own watch may hold): every 20s
  it reads what is waiting without moving anything, as the Stop hook does.
  When a wake-allowlisted sender has a message no wake path has announced,
  it spends one wake from the same budget, writes the wake line to STDERR
  and exits 2. Stdout is never written.
    exit 2  a wake; stderr is exactly the one wake line.
    exit 0  no wake: --for elapsed, no identity is enrolled (it exits at
            once, it does not wait), or a newer --rewake waiter on the
            same store took over. A spent wake budget does not end it; it
            keeps checking and can wake once the budget window resets.
    exit 1  any failure, a bad flag included. Never exit 2.
  Only the newest waiter of a store keeps reading; an older one stops at its
  next check, so two sessions in one project share one waiter: the session
  that ended a turn last. --for is required (above 0, at most 24h) and
  should be shorter than the hook's timeout. No other watch flag is
  accepted. Global flags such as --project-scope and --identity apply;
  --json is ignored in this mode. On a wake, earlier diagnostics and
  warnings are dropped so stderr is only the wake line. A panic exits 1;
  only a Go runtime fatal error can still exit 2.

FLAGS
  --limit N            messages per batch, 1-256. Omit it and the bus chooses.
  --poll-timeout <dur> how long each poll parks, default ` + client.DefaultPollTimeout.String() + `, ceiling ` + client.MaxPollTimeout.String() + `.
                       A longer value is REFUSED, not clamped, exactly as the
                       bus refuses it. It does not need to be long: a poll that
                       times out costs one round trip and loses nothing.

  --timeout (the global flag) does NOT bound a watch or strangle a long poll.
  It bounds the individual request/response calls underneath.

EXIT CODES
  0 stopped cleanly             5 the bus could not be reached, including a
  1 internal error                bounded watch whose attempts failed before
  2 bad usage                     any poll completed
  3 no usable identity          6 the bus reported an error of its own (incl. a
  4 credential rejected           fatal 503: it cannot durably accept messages)
  8 a bounded watch delivered   7 the bus refused the request
    nothing (see STOPPING)
  9 the bus has no route for this request: it is older than this client
`,
		run: runWatch,
	}
}

// watchIdentityPollInterval is how often `watch --signal` checks for an
// identity while the selected store has none. A var so tests can shorten it.
var watchIdentityPollInterval = 30 * time.Second

func runWatch(ctx context.Context, env *cliEnv, args []string) error {
	if rewakeRequested(args) {
		return runWatchRewake(ctx, env, args)
	}
	return watchMain(ctx, env, args)
}

func watchMain(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("watch", env.g)
	var (
		replay      = fs.Bool("replay", false, "start at position 0 and re-read the retained window")
		cursor      = fs.String("cursor", "", "start at an explicit position")
		limit       = fs.Int("limit", 0, fmt.Sprintf("messages per batch, 1-%d (0 lets the bus choose)", client.MaxBatchLimit))
		pollTimeout = fs.Duration("poll-timeout", client.DefaultPollTimeout, "how long each poll parks")
		count       = fs.Int("count", 0, "stop after this many messages")
		forDur      = fs.Duration("for", 0, "stop after this much wall-clock time")
		noCursor    = fs.Bool("no-cursor", false, "do not persist the read position")
		signal      = fs.Bool("signal", false, "print one metadata-only line per wake; never write the cursor")
	)
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			return err
		}
		return flagError("agent-busctl watch", diagnostics, err)
	}
	if err := requireNoArgs("watch", fs.Args()); err != nil {
		return err
	}

	// --signal is checked before anything else, and before --json is honoured.
	// A refusal must not land on stdout: a monitor delivers every stdout line
	// to the session. run() re-reads env.g.json when it renders an error, so
	// --json is cleared there too, which sends the refusal to stderr as text.
	if *signal {
		if err := checkSignalFlags(env.g.json, *replay, *cursor != "", *count > 0); err != nil {
			env.g.json = false
			env.out.json = false
			return err
		}
	}
	env.out.json = env.g.json

	// client.Watch refuses both of these too, and its message is good. This one
	// exists only to name the FLAG the caller typed rather than the option field
	// it maps to — and to do it before an identity and a session are paid for.
	if *pollTimeout <= 0 {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "agent-busctl watch",
			Message: "--poll-timeout must be positive, got " + pollTimeout.String(),
			Remedy:  "pass a positive duration, e.g. --poll-timeout " + client.DefaultPollTimeout.String(),
		}
	}
	if *pollTimeout > client.MaxPollTimeout {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "agent-busctl watch",
			Message: "--poll-timeout " + pollTimeout.String() + " is above the bus's ceiling of " + client.MaxPollTimeout.String(),
			Remedy:  "use at most --poll-timeout " + client.MaxPollTimeout.String() + "; the bus refuses a longer poll rather than clamping it, and a poll that times out loses nothing",
		}
	}

	// --replay and --cursor are BOTH start positions, and client.Watch resolves
	// the explicit cursor first — so passing both silently makes --replay a
	// no-op. `send` already refuses two body sources loudly rather than picking
	// one; two start positions deserve the same treatment, for the same reason:
	// quietly honouring one of two contradictory instructions sends the caller
	// looking for the bug somewhere else entirely.
	if *replay && *cursor != "" {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "agent-busctl watch",
			Message: "--replay and --cursor both name a start position",
			Remedy:  "pass --replay to re-read the whole retained window, or --cursor <c> to start at one position — not both",
		}
	}

	// --signal is the plugin monitor, which runs in every project. With no
	// identity enrolled it waits silently for one instead of exiting 3
	// (PLUGIN-78); see waitForSignalIdentity.
	var c *client.Client
	if *signal {
		wc, werr := waitForSignalIdentity(ctx, env, forDur)
		if errors.Is(werr, errIdentityConflict) && !env.g.json {
			// PLUGIN-85: the plugin monitor. One stderr line with no path,
			// then exit 2 as before. Waiting would not help: the variable is
			// fixed for this process. Stdout stays empty (each line wakes).
			fmt.Fprintf(env.stderr, "agent-busctl watch: not watching: %s\n", identityConflictNotice)
			return watchExit{code: client.ExitUsage}
		}
		if werr != nil {
			return werr
		}
		if wc == nil {
			return nil // cancelled while waiting: a stopped watch exits 0
		}
		c = wc
	} else {
		nc, err := env.client()
		if err != nil {
			return err
		}
		c = nc
	}

	// The cursor file is read INSIDE c.Watch, long after env.client() printed
	// the warnings the store had at open. Everything cursorstore.go records —
	// an unreadable cursors.json, an unparseable one, an unknown format
	// version, an oversize or malformed stored cursor — would therefore be
	// noted and never shown, and the operator would watch the whole retained
	// window replay with no explanation at all. Remember the high-water mark
	// now and drain whatever is added below, on EVERY return path.
	// A defer, so the ERROR path reports them too: a watch that stopped because
	// the store is broken is exactly when they matter most.
	warned := len(c.Store().Warnings())
	defer func() {
		// STDERR, never stdout: a warning inside the NDJSON stream would break
		// the consumer this command exists for.
		for _, w := range c.Store().Warnings()[warned:] {
			fmt.Fprintf(env.stderr, "agent-busctl: WARNING: %s\n", w)
		}
	}()

	// The CLIENT's own warnings need the same treatment, and `watch` needs it
	// differently from every other command. They are produced when the TLS
	// material is loaded — on the FIRST PINNED REQUEST, i.e. after this command
	// has already started — and the one that matters says a private key was
	// found readable by other local users.
	//
	// A defer alone is not enough here, and saying otherwise was the first
	// version of this comment: for an unbounded watch, "when this function
	// returns" IS process exit, which is exactly the moment root.go's drain
	// already fires. It would have been a comment asserting a property nothing
	// exercised. So the drain is called from the message handler as well, which
	// runs as soon as the first message arrives — seconds after the request
	// that produced the warning, rather than whenever the agent is finally
	// stopped. The defer stays for the watch that never receives anything.
	//
	// Draining is idempotent (Client.Warnings clears as it reads), so calling
	// it from both places prints each warning exactly once.
	drainClientWarnings := func() {
		for _, w := range c.Warnings() {
			fmt.Fprintf(env.stderr, "agent-busctl: WARNING: %s\n", w)
		}
	}
	defer drainClientWarnings()

	// A pipe is a machine. Someone who redirected this into a file or a
	// consumer, and did not think to pass --json, wants records — not a live
	// feed frozen into a text file.
	ndjson := env.g.json || !env.stdoutIsTTY

	var wake *wakeSignal
	if *signal {
		wake = newWakeSignal(c.Store(), env.stdout, env.stderr, time.Now)
	}

	handle := func(m client.Message) error {
		drainClientWarnings()
		if wake != nil {
			// Nothing about a message is printed here. onBatch has already
			// written the one wake line for this batch, before handle ran.
			return wake.err
		}
		if ndjson {
			if werr := env.out.Stream(newWatchRecord(m)); werr != nil {
				// Returning it stops the watch WITHOUT advancing the cursor, so
				// the batch is re-delivered next time. That is right: a message
				// that could not be written was not delivered.
				return &client.Error{
					Kind:    client.KindInternal,
					Op:      "watch",
					Message: "could not write a message to stdout: " + werr.Error(),
					Remedy:  "the consumer of this stream closed it or the destination is full",
					Err:     werr,
				}
			}
			return nil
		}
		writeHumanMessage(env.stdout, m)
		return nil
	}

	// lastFailure is the most recent transient failure the watch retried. It is
	// what a bounded watch reports when it never completed a poll (see the
	// exit-8 decision below), so it is only meaningful while stats.Polls is 0.
	var lastFailure error

	// ctx is passed through UNBOUNDED on purpose. It is the process's
	// signal-cancelled context; --timeout bounds individual calls inside the
	// client (and client.Read gives a long poll its own, longer deadline), so
	// wrapping a deadline around the whole watch here would kill a perfectly
	// healthy tail after 30 seconds.
	opts := client.WatchOptions{
		Cursor:      *cursor,
		Replay:      *replay,
		Limit:       *limit,
		PollTimeout: *pollTimeout,
		Persist:     !*noCursor,
		Max:         *count,
		For:         *forDur,
		OnRetry: func(err error, delay time.Duration) {
			lastFailure = err
			// STDERR, always. A retry notice on stdout would land in the middle
			// of a JSON stream and break the consumer this command exists for.
			fmt.Fprintf(env.stderr, "agent-busctl watch: %s; retrying in %s\n", err, delay.Round(time.Millisecond))
		},
		// OnPoll reports read-path verification notices (SIGN-9) and nothing
		// else: a heartbeat on every timed-out poll would be noise in a human
		// feed and a foreign record in a machine stream.
	}
	// notices prints what Read did NOT deliver: one stderr line each, always,
	// and an NDJSON notice record on stdout when the stream is NDJSON. Never
	// on stdout under --signal, whose every stdout line wakes a session.
	notices := func(b client.Batch) {
		if len(b.Rejected)+len(b.Quarantined)+len(b.QuarantinePruned) == 0 {
			return
		}
		if wake != nil {
			// --signal (the plugin monitor) names no sender of an unverified
			// message, on stdout or stderr: counts only, as the hooks and
			// --wake-read do (security gate, SIGN-9).
			fmt.Fprintf(env.stderr, "agent-busctl watch: %d message(s) rejected and %d quarantined on read, not delivered; run `agent-busctl inbox` to see them\n",
				len(b.Rejected), len(b.Quarantined))
			return
		}
		writeVerifyNotices(env.stderr, "watch", b.Rejected, b.Quarantined, b.QuarantinePruned)
		if !ndjson {
			return
		}
		for _, rec := range verifyNoticeRecords(b.Rejected, b.Quarantined, b.QuarantinePruned) {
			if serr := env.out.Stream(rec); serr != nil {
				fmt.Fprintf(env.stderr, "agent-busctl watch: could not write a notice to stdout: %v\n", serr)
				return
			}
		}
	}
	opts.OnPoll = notices
	if wake != nil {
		// Read the stored cursor (Cursor empty, Replay false), never write it.
		// The in-memory position still advances, so one message wakes once
		// per watch process.
		opts.Persist = false
		opts.OnPoll = func(b client.Batch) {
			notices(b)
			wake.onBatch(b)
		}
	}
	stats, werr := c.Watch(ctx, opts, handle)
	if werr != nil {
		return werr
	}

	bounded := *count > 0 || *forDur > 0

	// A bounded watch that NEVER COMPLETED A POLL, and whose attempts failed,
	// did not observe "no messages" — it observed nothing at all. Reporting
	// exit 8 there told a script waiting on `--for 30s --count 1` that the bus
	// was quiet when it was stopped (PLUGIN-3). Exit with the last failure's
	// own code instead: 5 for a bus that could not be reached, 6 for a
	// transient bus-side error.
	//
	// The rule is deliberately narrow:
	//   - one completed poll (timed-out ones count) proves the bus answered, so
	//     a later outage keeps exit 8 and is visible in the stderr retry lines;
	//   - no completed poll and NO failure means every attempt was still in
	//     flight when --for elapsed — a quiet bus with a poll parked — and also
	//     keeps exit 8. A connect that hangs past --for falls here too: the
	//     watch has no failure to report, only an attempt it cut short.
	//
	// It is checked after the human summary line, so a TTY reader still sees
	// "0 message(s) over 0 poll(s)" beside the failure.
	neverPolled := bounded && stats.Delivered == 0 && stats.Polls == 0 && lastFailure != nil

	if !ndjson && wake == nil {
		// The resume clause is omitted when there is no position to resume
		// FROM: a watch that never received anything leaves stats.Cursor empty,
		// and "resume with --cursor " (with nothing after it) is an instruction
		// that cannot be followed.
		resume := ""
		if stats.Cursor != "" {
			resume = "; resume with --cursor " + stats.Cursor
		}
		undelivered := ""
		if stats.Rejected+stats.Quarantined > 0 {
			undelivered = fmt.Sprintf(" (%d rejected, %d quarantined: not delivered)", stats.Rejected, stats.Quarantined)
		}
		fmt.Fprintf(env.stderr, "agent-busctl watch: %d message(s) over %d poll(s)%s%s\n",
			stats.Delivered, stats.Polls, undelivered, resume)
	}

	if neverPolled {
		return neverPolledError(lastFailure)
	}

	// A bounded watch that saw nothing is "nothing to report", not a failure —
	// it is how `--for 30s --count 1` says "no message arrived in time" to a
	// script that must not have to parse text. An unbounded watch is never
	// empty in this sense: it was stopped by a signal, and that is a success.
	if bounded && stats.Delivered == 0 && stats.Rejected+stats.Quarantined > 0 {
		// Still exit 8 (no message was delivered), but say why, so the reader
		// does not conclude nothing arrived.
		return &client.Error{
			Kind: client.KindEmpty,
			Op:   "watch",
			Message: fmt.Sprintf("no verified message was delivered before the watch finished; %d were rejected and %d quarantined (see the notices)",
				stats.Rejected, stats.Quarantined),
			Remedy: "a quarantined message's sender has no pinned key: compare its fingerprint with the sender out of band, then a human runs `agent-busctl trust add <sender> --fingerprint <hex>`; a rejected message failed verification against the pinned key and was discarded",
		}
	}
	if bounded && stats.Delivered == 0 {
		return &client.Error{
			Kind:    client.KindEmpty,
			Op:      "watch",
			Message: "no messages arrived before the watch finished",
			Remedy:  "wait longer (--for), or check the sender is using your fully-qualified id from `agent-busctl agents`",
		}
	}
	return nil
}

// neverPolledError reports a bounded watch that ended without completing a
// single poll. It keeps the last failure's Kind — that Kind is what selects
// the exit code — and its Remedy, and says in the message that no poll
// completed, so the reader does not take it for one failed request among many
// successful ones.
func neverPolledError(last error) error {
	e := &client.Error{
		Kind:    client.KindOf(last),
		Op:      "watch",
		Message: "no poll completed before the watch finished; last failure: " + last.Error(),
		Err:     last,
	}
	var ce *client.Error
	if errors.As(last, &ce) {
		e.Remedy = ce.Remedy
		e.Status = ce.Status
	}
	return e
}

// watchRecord is the NDJSON shape of one message.
//
// It is defined HERE rather than in client/ because it is a RENDERING: the
// wire-faithful type is client.Message, and this adds one derived, presentation
// field (text) that an embedding agent does not need — it already has the
// bytes. Every other field is client.Message's, key for key, so the two shapes
// do not drift.
type watchRecord struct {
	MessageID string `json:"message_id"`

	// CorrelationKey is the id `agent-busctl ack` takes: the ORIGIN bus's
	// server-minted id, computed by the bus (client.Message.CorrelationKey).
	//
	// It is here because message_id alone made the ack path unreachable from
	// this stream — for a RELAYED message the local message_id is precisely the
	// id ack refuses. It is carried verbatim and never derived: the "origin id
	// when set, local id otherwise" rule lives once, server-side, in
	// store.Message.OriginID().
	//
	// NOT omitempty, deliberately. `jq -r .correlation_key` must be one
	// instruction for a relayed and a same-bus message alike; omitting it on
	// the same-bus case would push `// .message_id` into every consumer's shell.
	CorrelationKey string `json:"correlation_key"`

	Seq           uint64   `json:"seq"`
	From          string   `json:"from"`
	Broadcast     bool     `json:"broadcast"`
	To            []string `json:"to"`
	BusPath       []string `json:"bus_path"`
	SentAt        string   `json:"sent_at"`
	Size          int      `json:"size"`
	ContentSHA256 string   `json:"content_sha256"`

	// ConversationID is client.Message.ConversationID: the conversation this
	// message was sent to, the id `agent-busctl conversation send` takes
	// (TUI-19). OMITTED for a directed send or broadcast. It is UNSIGNED and
	// asserted by the bus (the origin bus, for a relayed message): group on it,
	// never authorise on it.
	ConversationID string `json:"conversation_id,omitempty"`

	// TimestampMS is the SENDER's clock and Signature is the sender's detached
	// Ed25519 signature. They are carried HERE, on the stream, because they are
	// the only things a consumer can verify the message with — SIGN-6 requires
	// the receive path to hand the recipient the signature, and a stream that
	// dropped it would leave every consumer of this command structurally unable
	// to check anything, however good its key material.
	//
	// sent_at above is the BUS's clock and is NOT covered by the signature;
	// timestamp_ms is the sender's and IS. Do not conflate them: verifying
	// against the wrong one fails every time, and the reason is not obvious.
	TimestampMS int64  `json:"timestamp_ms"`
	Signature   string `json:"signature"`

	// Body is the AUTHORITATIVE form: encoding/json renders []byte as standard
	// base64, so it is lossless for any bytes at all and is always present.
	Body []byte `json:"body"`

	// Text is a convenience for the common case, and is OMITTED rather than
	// mangled when the body is not plain text. A lossily-rewritten body would
	// be worse than no field: a consumer would have no way to tell that what it
	// read is not what was sent.
	Text string `json:"text,omitempty"`
}

func newWatchRecord(m client.Message) watchRecord {
	r := watchRecord{
		MessageID:      m.MessageID,
		CorrelationKey: m.CorrelationKey,

		Seq:           m.Seq,
		From:          m.From,
		Broadcast:     m.Broadcast,
		To:            m.To,
		BusPath:       m.BusPath,
		SentAt:        m.SentAt,
		Size:          m.Size,
		ContentSHA256: m.ContentSHA256,
		TimestampMS:   m.TimestampMS,
		Signature:     m.Signature,
		Body:          m.Body,
	}
	r.ConversationID = m.ConversationID
	if s, ok := plainText(m.Body); ok {
		r.Text = s
	}
	return r
}

// plainText reports whether body is safe to expose as a JSON string, and
// returns it if so.
//
// "Safe" is: valid UTF-8, no control characters other than tab and newline, no
// bidi/invisible codepoint, and no variation selector except one directly
// after a visible character that is not a combining mark (Mn/Me, TUI-29).
// Everything else in C0, DEL and C1 disqualifies the whole body, because the
// point of `text` is that a consumer can print it, and one ESC in it makes that
// untrue.
//
// Carriage return is DISQUALIFIED, including as part of CRLF
// (TUI-16-FU-CRTEXT). A bare CR returns the cursor to the start of the line, so
// "fake\rreal" printed by `jq -r .text` shows only "real": the sender repaints
// a line it did not write. The rule is per character, so a CRLF body loses
// `text` too; its bytes are still in `body`. Tab and newline stay allowed: tab
// only advances to the next tab stop and newline only moves down, so neither
// can move the cursor back over text already printed.
//
// JSON itself would escape the bytes below 0x20, so this is not about the
// stream's validity; it is about what happens after `jq -r .text` strips the
// escaping and pipes the result at a terminal.
func plainText(body []byte) (string, bool) {
	if !utf8.Valid(body) {
		return "", false
	}
	base := false // the previous rune may carry a variation selector
	for _, r := range string(body) {
		prevBase := base
		base = false
		switch {
		case r == '\t' || r == '\n':
		case client.IsVariationSelector(r):
			// TerminalSafe's rule (TUI-16-FU-VSANDDOCS, TUI-29): one
			// selector, directly after a visible character that is not a
			// combining mark. A run of them, or marks alternating with
			// selectors, renders the selectors as nothing and can carry a
			// hidden payload.
			if !prevBase {
				return "", false
			}
		case r < 0x20, r == 0x7f, r >= 0x80 && r <= 0x9f:
			return "", false
		case client.IsBidiOrInvisible(r):
			// Disqualifying rather than rewriting, for the same reason as any
			// other control: `jq -r .text` strips the JSON escaping and pipes
			// the result straight at a terminal, where a bidi override reorders
			// the line. See client.IsBidiOrInvisible for the codepoints and why
			// none of them is caught by the control checks above.
			return "", false
		default:
			// U+FFFD is not a base, matching TerminalSafe, which rewrites it.
			// Nor is a combining mark (TUI-29), matching TerminalSafe.
			base = r != utf8.RuneError && !client.IsCombiningMark(r)
		}
	}
	return string(body), true
}

// writeHumanMessage renders one message for a terminal.
//
// # Everything printed here is neutralised first, and that is not optional
//
// The body is attacker-controlled bytes chosen by ANOTHER AGENT, and the sender
// id and timestamp are chosen by the bus. Rendered verbatim to a terminal, a
// body containing "\x1b[2K\r" erases the line just printed and repaints it with
// whatever the sender likes — so a message can forge the appearance of a
// message from someone else, or of a agent-busctl status line. client/sanitize.go
// documents exactly this attack for server-supplied text.
//
// The neutraliser is client.TerminalSafe — ONE implementation, exported from the
// package that owns the threat model. This command carried its own copy until
// CLI-3-FU-SAFETEXT; the two agreed on the day they were written, which is
// exactly the guarantee that decays silently in a security-relevant function.
//
// keepNewlines is set for the BODY and only the body. A body legitimately
// contains newlines and turning them into spaces would mangle every multi-line
// message, so they are rendered as real line breaks with the continuation lines
// INDENTED — that indent is what stops a multi-line body being mistaken for
// several messages, and it is the reason keeping newlines is safe here. The
// sender id and the timestamp get keepNewlines=false: a line break in either is
// an attempt to forge a second line of output.
func writeHumanMessage(w io.Writer, m client.Message) {
	// A RELAYED message can only be acked with the ORIGIN bus's id, and the
	// human render shows no id at all otherwise — so print it, but ONLY when it
	// differs from the local message id. On a same-bus message the two are the
	// same string and the line would be noise on every message.
	//
	// Deferred so it lands after the body on all three exit paths below,
	// including the not-text one. Neutralised like every other server-supplied
	// string here, with keepNewlines=false: a line break in an id is an attempt
	// to forge a second line of output.
	//
	// The conversation line (TUI-19) follows the same rules: printed only when
	// the message was sent to a conversation, neutralised, after the body.
	defer func() {
		if m.ConversationID != "" {
			fmt.Fprintf(w, "  conversation: %s\n", client.TerminalSafe(m.ConversationID, false))
		}
		if m.CorrelationKey == "" || m.CorrelationKey == m.MessageID {
			return
		}
		fmt.Fprintf(w, "  ack key: %s\n", client.TerminalSafe(m.CorrelationKey, false))
	}()

	scope := "broadcast"
	if !m.Broadcast {
		scope = "→you"
	}
	header := fmt.Sprintf("%s %s %s", humanTime(m.SentAt), client.TerminalSafe(m.From, false), scope)

	if !utf8.Valid(m.Body) {
		// Not text at all. A screenful of replacement characters helps nobody,
		// and the lossless form is one flag away. Note the test is UTF-8
		// VALIDITY, not the stricter plainText: a body that is real text with a
		// stray control byte in it is still worth reading, and TerminalSafe
		// below is what makes reading it safe.
		fmt.Fprintf(w, "%s  <%d bytes, not text — re-run with --json and use `jq -r .body | base64 -d`>\n", header, len(m.Body))
		return
	}

	safe := client.TerminalSafe(string(m.Body), true)
	lines := strings.Split(safe, "\n")
	if len(lines) == 1 {
		fmt.Fprintf(w, "%s  %s\n", header, lines[0])
		return
	}
	fmt.Fprintln(w, header)
	for _, line := range lines {
		fmt.Fprintf(w, "  %s\n", line)
	}
}

// humanTime renders the bus's timestamp as a local wall-clock time.
//
// A live feed is read by someone watching it now, so the second matters and the
// date does not. A timestamp the bus formatted some other way is passed through
// neutralised rather than dropped — it is information, and it is already known
// to be free of control characters (client.validateServerTimestamp).
// keepNewlines is false: a line break in a timestamp is a forged second line.
func humanTime(sentAt string) string {
	t, err := time.Parse(time.RFC3339, sentAt)
	if err != nil {
		return client.TerminalSafe(sentAt, false)
	}
	return t.Local().Format("15:04:05")
}

// signalSessionKey is the wake-budget key `watch --signal` spends from.
//
// A plugin monitor receives no Claude Code session id (DECISIONS.md, PLUGIN-9
// spike: no plugin env is exported to monitors), so the budget is keyed per
// credential STORE. With --project-scope that is one store per project
// directory (per worktree under --worktree). Two sessions sharing one store
// share one budget, which can only make waking rarer, never more frequent.
const signalSessionKey = "watch-signal"

// maxSignalSenders bounds how many sender ids one wake line names. The rest
// are counted, so the line stays short whatever the batch holds.
const maxSignalSenders = 8

// checkSignalFlags refuses the flags --signal cannot honour.
//
//   - --json: the wake line is the whole output, and a JSON failure object on
//     stdout would start a turn of its own.
//   - --replay, --cursor: --signal starts at the STORED cursor, so it wakes
//     only for messages `inbox` has not yet returned.
//   - --count: it counts delivered messages, including ones that did not wake.
func checkSignalFlags(jsonOut, replay, cursor, count bool) error {
	var bad []string
	if jsonOut {
		bad = append(bad, "--json")
	}
	if replay {
		bad = append(bad, "--replay")
	}
	if cursor {
		bad = append(bad, "--cursor")
	}
	if count {
		bad = append(bad, "--count")
	}
	if len(bad) == 0 {
		return nil
	}
	return &client.Error{
		Kind:    client.KindUsage,
		Op:      "agent-busctl watch",
		Message: "--signal cannot be combined with " + strings.Join(bad, ", "),
		Remedy:  "run `agent-busctl watch --signal` with at most --for, --limit, --poll-timeout and --no-cursor",
	}
}

// wakeSignal turns batches into wake lines for `watch --signal`.
//
// Each stdout line it writes starts a turn in an idle Claude Code session, so
// it writes a line ONLY for a wake, or once when the wake budget is spent.
// Every line is metadata: a count and sender ids. The ids printed are only
// those on the allowlist (exact match against validated fully-qualified ids),
// and they are passed through TerminalSafe as well. Nothing else is written to
// stdout.
type wakeSignal struct {
	store  *client.Store
	stdout io.Writer
	stderr io.Writer
	now    func() time.Time

	// exhaustedUntil is the ResetsAt of the spent window this process has
	// already announced. While it matches, a spent budget prints nothing.
	exhaustedUntil time.Time

	// err is a stdout write failure. handle returns it, which stops the watch.
	err error
}

func newWakeSignal(store *client.Store, stdout, stderr io.Writer, now func() time.Time) *wakeSignal {
	return &wakeSignal{store: store, stdout: stdout, stderr: stderr, now: now}
}

// onBatch is the WatchOptions.OnPoll hook. It runs before the batch's messages
// are handed to handle.
func (w *wakeSignal) onBatch(b client.Batch) {
	if w.err != nil || len(b.Messages) == 0 {
		return
	}
	// Loaded per batch, so an allowlist edit applies without a restart.
	policy, err := w.store.LoadSenderPolicy()
	if err != nil {
		// No wake. The reason goes to stderr, never stdout.
		fmt.Fprintf(w.stderr, "agent-busctl watch: not waking: %s\n", err)
		return
	}
	var waking []wakeMsg
	for _, m := range b.Messages {
		d := policy.Decide(m)
		if !d.Wake {
			if note, ok := wakeKeyNote(d); ok {
				fmt.Fprintf(w.stderr, "agent-busctl watch: %s\n", note)
			}
			continue
		}
		waking = append(waking, wakeMsg{id: m.MessageID, sender: d.Sender})
	}
	if len(waking) == 0 {
		return
	}
	// Claim the ids first (PLUGIN-142): a message another wake path already
	// announced (the monitor, the rewake hook, the Stop hook) does not wake
	// again.
	announceWakes(w.store.Dir(), waking, func(note string) {
		fmt.Fprintf(w.stderr, "agent-busctl watch: %s\n", note)
	}, w.announce)
}

// announce spends one wake and writes the wake line for count messages from
// senders. It reports whether the wake was made.
func (w *wakeSignal) announce(count int, senders []string) bool {
	r, err := w.store.ConsumeWake(signalSessionKey, client.WakeLimits{}, w.now())
	if err != nil {
		fmt.Fprintf(w.stderr, "agent-busctl watch: not waking: %s\n", err)
		return false
	}
	if !r.Allowed {
		if r.Code != client.BudgetWakeExhausted {
			// A state file that cannot be trusted fails closed: no wake, and
			// the reason on stderr.
			fmt.Fprintf(w.stderr, "agent-busctl watch: not waking: %s\n", r.Reason)
			return false
		}
		if r.ResetsAt.Equal(w.exhaustedUntil) {
			return false
		}
		w.exhaustedUntil = r.ResetsAt
		w.writeLine(signalBudgetSpentLine(r.Used, r.Limit, r.ResetsAt))
		return false
	}

	// One formatter for this line and the Stop hook's (inbox.go), so both
	// name the same read (PLUGIN-75).
	w.writeLine(signalWakeLine(count, senders))
	return w.err == nil
}

// wakeMsg is one message a wake path may announce: its id and its
// allowlisted sender.
type wakeMsg struct{ id, sender string }

// announceWakes claims msgs' ids in the store's wake claim record and calls
// announce with the count and distinct senders of the ids no wake path has
// claimed (claimWake). When the claim cannot be made, note reports why and
// announce gets every message, as before PLUGIN-142.
func announceWakes(storeDir string, msgs []wakeMsg, note func(string), announce func(count int, senders []string) bool) {
	ids := make([]string, len(msgs))
	for i, m := range msgs {
		ids[i] = m.id
	}
	pick := func(keep map[string]bool) (int, []string) {
		count := 0
		seen := map[string]bool{}
		var senders []string
		for _, m := range msgs {
			if keep != nil && !keep[m.id] {
				continue
			}
			count++
			if !seen[m.sender] {
				seen[m.sender] = true
				senders = append(senders, m.sender)
			}
		}
		return count, senders
	}
	called, err := claimWake(storeDir, ids, func(fresh []string) bool {
		keep := make(map[string]bool, len(fresh))
		for _, id := range fresh {
			keep[id] = true
		}
		return announce(pick(keep))
	})
	if err == nil {
		return
	}
	if called {
		note(err.Error())
		return
	}
	note("could not check which messages were already announced (" + err.Error() + "); waking for all of them")
	announce(pick(nil))
}

func (w *wakeSignal) writeLine(line string) {
	if _, err := fmt.Fprintln(w.stdout, line); err != nil {
		w.err = &client.Error{
			Kind:    client.KindInternal,
			Op:      "watch",
			Message: "could not write the wake line to stdout: " + err.Error(),
			Remedy:  "the consumer of this stream closed it",
			Err:     err,
		}
	}
}
