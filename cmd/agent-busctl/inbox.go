package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"strconv"

	"github.com/dodgymike/agent-bus/client"
)

func inboxCommand() command {
	return command{
		name:    "inbox",
		summary: "print the messages waiting for you now, without waiting",
		help: `agent-busctl inbox — print the messages waiting for you now, and return.

USAGE
  agent-busctl inbox [--json] [--peek] [--limit N]

WHAT IT DOES
  Reads the messages addressed to you from your stored read position (the
  same cursor ` + "`watch`" + ` uses), prints them, and moves the cursor past
  them. It never waits: an empty inbox returns at once. Use ` + "`watch`" + ` to
  wait for messages to arrive.

  It reads GET /v1/messages, which does not take the one long-poll slot the
  bus gives each agent, so it works while a ` + "`watch`" + ` is running on the
  same identity.

  It NEVER acks. Reading a message is not receipt; ack a message with
  ` + "`agent-busctl ack`" + ` after you have acted on it.

DELIVERY IS AT-LEAST-ONCE
  The cursor moves only AFTER the output has been written. If the write
  fails, or the cursor cannot be stored, the same messages are printed by the
  next run. Deduplicate on message_id.

  Message ids printed by a successful run are recorded in the credential
  store (inbox-seen.json, the most recent 1024 per identity). A later run
  that reads one of them again, because another process moved the cursor
  back, counts it under "duplicates" and does not print it. The cursor store
  has no compare-and-set: a ` + "`watch`" + ` that persists its cursor and an
  ` + "`inbox`" + ` on the same identity can each move it back over the other.
  That redelivers; it never skips.

FLAGS
  --limit N   print at most N messages, 1-` + strconv.Itoa(client.MaxInboxLimit) + `. Default ` + strconv.Itoa(client.DefaultInboxLimit) + `. The rest stay
              unread and the next run prints them.
  --peek      read and print, and move NOTHING: the cursor and the seen
              list are not written. The next run prints the same messages.

OUTPUT
  Human: each message as ` + "`watch`" + ` prints it, then one summary line.

  --json: one object with
    messages    the messages, each in the record shape of ` + "`watch`" + `
                (message_id, correlation_key, from, body, text, ...)
    count       len(messages)
    rejected    messages this client discarded on read, metadata only, no
                body. Non-empty means messages arrived and were thrown away;
                it is NOT an empty inbox. Always [] today: this client
                does not yet verify signatures on read.
    duplicates  messages read again and not printed (see above)
    unread      messages read but over --limit; they stay unread
    more        the bus has more beyond what was read
    cursor      the stored position after this run ("" = start of the
                retained window). Unchanged under --peek. If storing it
                then fails, an ok:false error object follows on stdout and
                the next run prints the same messages.
    peek        true under --peek

  ` + "`unread > 0`" + ` or ` + "`more`" + ` means another run returns more.

  Sender ids are asserted by the bus. This client does not yet verify
  message signatures.

EXIT CODES
  0 printed messages or rejections   5 the bus could not be reached
  1 internal error                   6 the bus reported an error of its own
  2 bad usage                        7 the bus refused the request
  3 no usable identity               8 the inbox is empty: nothing to report
  4 credential rejected              9 the bus has no route for this request:
                                       it is older than this client
`,
		run: runInbox,
	}
}

// inboxDoc is the --json shape. It is defined here, not in client/, because
// each message is rendered as a watchRecord (with the derived text field), so
// `inbox --json` and `watch` NDJSON carry the same per-message keys.
type inboxDoc struct {
	Messages   []watchRecord            `json:"messages"`
	Count      int                      `json:"count"`
	Rejected   []client.RejectedMessage `json:"rejected"`
	Duplicates int                      `json:"duplicates"`
	Unread     int                      `json:"unread"`
	More       bool                     `json:"more"`
	Cursor     string                   `json:"cursor"`
	Peek       bool                     `json:"peek"`
}

func runInbox(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("inbox", env.g)
	var (
		limit = fs.Int("limit", 0, fmt.Sprintf("print at most this many messages, 1-%d (default %d)", client.MaxInboxLimit, client.DefaultInboxLimit))
		peek  = fs.Bool("peek", false, "read and print, and move nothing")
	)
	if err := fs.Parse(args); err != nil {
		if err == flagErrHelp {
			return err
		}
		return flagError("agent-busctl inbox", diagnostics, err)
	}
	if err := requireNoArgs("inbox", fs.Args()); err != nil {
		return err
	}
	env.out.json = env.g.json

	// Checked here, before an identity and a session are paid for, so the
	// message names the FLAG. 0 is refused too: the flag's own default is
	// "unset", and an explicit --limit 0 printing 64 messages would surprise.
	if *limit < 0 || *limit > client.MaxInboxLimit || (*limit == 0 && flagWasSet(fs, "limit")) {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "agent-busctl inbox",
			Message: "--limit must be between 1 and " + strconv.Itoa(client.MaxInboxLimit) + ", got " + strconv.Itoa(*limit),
			Remedy:  "pass --limit 1-" + strconv.Itoa(client.MaxInboxLimit) + ", or omit it for " + strconv.Itoa(client.DefaultInboxLimit),
		}
	}

	c, err := env.client()
	if err != nil {
		return err
	}
	// The seen-set and the cursor file are read inside c.Inbox, after
	// env.client() printed the store's warnings at open. Print anything added
	// since, on every return path, to STDERR.
	warned := len(c.Store().Warnings())
	defer func() {
		for _, w := range c.Store().Warnings()[warned:] {
			fmt.Fprintf(env.stderr, "agent-busctl: WARNING: %s\n", w)
		}
	}()

	empty := false
	_, ierr := c.Inbox(ctx, client.InboxOptions{
		Limit: *limit,
		Peek:  *peek,
		Deliver: func(r client.InboxResult) error {
			if len(r.Messages) == 0 && len(r.Rejected) == 0 {
				// Nothing to print. The exit-8 result is rendered after
				// the commit, which only moves the cursor past duplicates.
				empty = true
				return nil
			}
			if werr := writeInbox(env, r); werr != nil {
				// Returning it stops Inbox before the cursor moves, so the
				// next run prints the same messages.
				return &client.Error{
					Kind:    client.KindInternal,
					Op:      "inbox",
					Message: "could not write the messages to stdout: " + werr.Error(),
					Remedy:  "the consumer of stdout closed it or the destination is full; the cursor did not move, so the next run prints the same messages",
					Err:     werr,
				}
			}
			return nil
		},
	})
	if ierr != nil {
		return ierr
	}
	if empty {
		return &client.Error{
			Kind:    client.KindEmpty,
			Op:      "inbox",
			Message: "no new messages",
			Remedy:  "run `agent-busctl watch --for 30s --count 1` to wait for one; check the sender is using your fully-qualified id from `agent-busctl whoami`",
		}
	}
	return nil
}

// writeInbox renders one result in a single Write, so a write failure is seen
// and reported rather than dropped by a series of fmt.Fprintf calls.
func writeInbox(env *cliEnv, r client.InboxResult) error {
	if env.out.json {
		doc := inboxDoc{
			Messages:   make([]watchRecord, 0, len(r.Messages)),
			Count:      len(r.Messages),
			Rejected:   r.Rejected,
			Duplicates: r.Duplicates,
			Unread:     r.Unread,
			More:       r.More,
			Cursor:     r.Cursor,
			Peek:       r.Peek,
		}
		if doc.Rejected == nil {
			doc.Rejected = []client.RejectedMessage{}
		}
		for _, m := range r.Messages {
			doc.Messages = append(doc.Messages, newWatchRecord(m))
		}
		return env.out.Emit(doc, nil)
	}

	var buf bytes.Buffer
	for _, m := range r.Messages {
		writeHumanMessage(&buf, m)
	}
	for _, rj := range r.Rejected {
		// Metadata only; the body was discarded on read. Every field is
		// bus-supplied, so each is neutralised.
		fmt.Fprintf(&buf, "rejected %s from %s: %s (%s)\n",
			client.TerminalSafe(rj.MessageID, false),
			client.TerminalSafe(rj.From, false),
			client.TerminalSafe(string(rj.Reason), false),
			client.TerminalSafe(rj.Detail, false))
	}
	fmt.Fprintf(&buf, "inbox: %d message(s)", len(r.Messages))
	if len(r.Rejected) > 0 {
		fmt.Fprintf(&buf, ", %d rejected on read", len(r.Rejected))
	}
	if r.Duplicates > 0 {
		fmt.Fprintf(&buf, ", %d duplicate(s) not shown", r.Duplicates)
	}
	if r.Unread > 0 || r.More {
		buf.WriteString("; more waiting, run `agent-busctl inbox` again")
	}
	if r.Peek {
		buf.WriteString(" (peek: nothing moved)")
	}
	buf.WriteString("\n")
	_, err := env.stdout.Write(buf.Bytes())
	return err
}

// flagWasSet reports whether name was given on the command line, which the
// flag package only exposes through Visit.
func flagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}
