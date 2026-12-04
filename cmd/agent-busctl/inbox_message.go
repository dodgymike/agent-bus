package main

import (
	"bytes"
	"context"
	"fmt"
	"strconv"

	"github.com/dodgymike/agent-bus/client"
)

// Read by message id (PLUGIN-84): `agent-busctl inbox --message <id>`.
//
// A hook or wake read does not show a body over its 2000-character cap. Its
// body line names this command instead, never a file: the credential store is
// closed to the model by the plugin's store guard, and model-visible text
// names no path (PLUGIN-71). This command reads the message back FROM THE
// BUS (client.FindMessage, which reads with client.Read under one
// sender-key-check budget), so its signature is verified again against the
// pinned key and, under --wake-read, the wake allowlist is checked again.
//
// It writes nothing: it does not move the cursor, does not read or write the
// seen list, never acks and never releases from the quarantine. Read may hold
// a new sender's message in the quarantine on the way, as any read does. The
// output is bounded: one part of at most client.HookMaxPartChars encoded
// runes per call.

const (
	// inboxMessageCommand is the read-by-id command named in the
	// UserPromptSubmit block, without the id.
	inboxMessageCommand = "agent-busctl inbox --message"

	// wakeReadMessageCommand is the read-by-id command named in a wake
	// read's block, without the id. It keeps the wake read's allowlist check.
	wakeReadMessageCommand = "agent-busctl inbox --wake-read --message"

	// inboxMessageMaxReads bounds the reads of each of the two scans
	// (from the stored cursor, then from the start of the retained window).
	// The scan is client.FindMessage (PLUGIN-103).
	inboxMessageMaxReads = client.FindMessageMaxReads
)

// inboxMessageDoc is the --json shape of `inbox --message`.
type inboxMessageDoc struct {
	Context   string `json:"context"`
	AgentID   string `json:"agent_id"`
	MessageID string `json:"message_id"`
	Part      int    `json:"part"`
	Parts     int    `json:"parts"`
}

func runInboxMessage(ctx context.Context, env *cliEnv, id string, part int, wake bool) error {
	const op = "agent-busctl inbox"
	if !hookPrintableID.MatchString(id) {
		// The value is not echoed: it is not a message id.
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      op,
			Message: "--message must be a message id: 1-256 characters of letters, digits, '.', '_' and '-'",
			Remedy:  "copy the id from the line that named this command",
		}
	}
	if part < 1 {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      op,
			Message: "--part must be 1 or more, got " + strconv.Itoa(part),
			Remedy:  "omit --part for the first part",
		}
	}

	c, err := env.client()
	if err != nil {
		return err
	}
	warned := len(c.Store().Warnings())
	defer func() {
		for _, w := range c.Store().Warnings()[warned:] {
			fmt.Fprintf(env.stderr, "agent-busctl: WARNING: %s\n", w)
		}
	}()

	self := client.HookAgentIDUnavailable
	if ident, ierr := c.Identity(); ierr == nil {
		self = client.HookAgentID(ident.AgentID)
	}

	var policy client.SenderPolicy
	if wake {
		policy, err = c.Store().LoadSenderPolicy()
		if err != nil {
			return err
		}
		if len(policy.Allowed()) == 0 {
			return wakeMessageNotFound(id, self)
		}
	}

	// One sender-key-check budget covers every Read of the scan
	// (PLUGIN-103).
	l, err := c.FindMessage(ctx, id)
	if err != nil {
		return err
	}

	if wake {
		// One answer for "absent", "held", "rejected" and "not allowlisted",
		// so a wake read cannot be used to learn about other senders'
		// messages.
		if l.Message == nil || !policy.Decide(*l.Message).Wake {
			return wakeMessageNotFound(id, self)
		}
	} else {
		switch {
		case l.Quarantined:
			return &client.Error{
				Kind:    client.KindEmpty,
				Op:      "inbox",
				Message: "message " + id + " is from a sender with no pinned key; its body is held in the quarantine and not shown",
				Remedy:  "run `agent-busctl inbox` to see the sender and fingerprint; after comparing the fingerprint with the sender out of band, `agent-busctl trust add` releases it",
			}
		case l.Rejected:
			return &client.Error{
				Kind:    client.KindEmpty,
				Op:      "inbox",
				Message: "message " + id + " failed signature verification against its sender's pinned key; its body was discarded",
				Remedy:  "run `agent-busctl inbox` to see the reason; confirm the sender's key out of band",
			}
		case l.Message == nil:
			msg := "no message " + id + " addressed to you is in the bus's retained window"
			if l.Truncated {
				msg += " within the first " + strconv.Itoa(inboxMessageMaxReads*client.MaxBatchLimit) + " messages searched"
			}
			return &client.Error{
				Kind:    client.KindEmpty,
				Op:      "inbox",
				Message: msg + " (read as " + self + ")",
				Remedy:  "check the id; the bus keeps messages for at most one day",
			}
		}
	}

	p, err := client.RenderHookMessagePart(*l.Message, part)
	if err != nil {
		n := client.HookMessagePartCount(*l.Message)
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      op,
			Message: "--part " + strconv.Itoa(part) + " is not between 1 and " + strconv.Itoa(n) + " for message " + id,
			Remedy:  "pass --part 1-" + strconv.Itoa(n),
		}
	}

	if env.out.json {
		return env.out.Emit(inboxMessageDoc{Context: p.Text, AgentID: self, MessageID: id, Part: p.Part, Parts: p.Parts}, nil)
	}
	cmd := inboxMessageCommand
	if wake {
		cmd = wakeReadMessageCommand
	}
	var buf bytes.Buffer
	buf.WriteString(p.Text)
	fmt.Fprintf(&buf, "\ninbox --message %s as %s: part %d of %d shown", id, self, p.Part, p.Parts)
	if p.Part < p.Parts {
		fmt.Fprintf(&buf, "; run `%s %s --part %d` for the next", cmd, id, p.Part+1)
	}
	buf.WriteString(" (the cursor and the seen list did not move)\n")
	_, err = env.stdout.Write(buf.Bytes())
	return err
}

// wakeMessageNotFound is the single exit-8 answer of `inbox --wake-read
// --message`. id has passed hookPrintableID.
func wakeMessageNotFound(id, self string) error {
	return &client.Error{
		Kind:    client.KindEmpty,
		Op:      "inbox",
		Message: "no readable message " + id + " from a wake-allowlisted sender (read as " + self + ")",
		Remedy:  wakeReadEmptyRemedy,
	}
}
