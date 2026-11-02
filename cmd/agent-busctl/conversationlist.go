package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/dodgymike/agent-bus/client"
)

func conversationListCommandHelp() string {
	return `agent-busctl conversation list — list the conversations you participate in.

USAGE
  agent-busctl conversation list [flags]

WHAT IT DOES
  Lists the conversations the AUTHENTICATED identity participates in — the ones
  YOU created and the ones YOU are a current recipient of. It is a pure read.

  It is PARTICIPANT-SCOPED: it never returns, counts or otherwise reveals a
  conversation you are not in, so it is not a way to enumerate other agents'
  conversations. If you are in none, the list is empty and the exit code is 0 —
  that is not an error.

  It lists LOCAL conversations only. A conversation another bus relayed here is
  discovered by id with ` + "`agent-busctl conversation tracked <id>`" + `, not here.

OUTPUT
  Human: one line per conversation with its id, name, creator and member count.
  --json: one object with conversations (an array of {conversation_id, name,
  creator, recipients, created_at}) and count.

EXIT CODES
  0 listed (even if empty)       5 the bus is unreachable
  1 internal error               6 the bus reported an error of its own
  2 bad usage                    7 the bus refused it
  3 no usable identity           9 the bus has no route: it is older than this client
  4 credential rejected
`
}

// runConversationList lists the conversations the caller participates in. It is a
// pure read; it never mints, sends or changes anything.
func runConversationList(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("conversation list", env.g)
	rest, err := parseWithPositionals(fs, args)
	if err != nil {
		if err == flagErrHelp {
			fmt.Fprint(env.stdout, conversationListCommandHelp())
			return printedHelp{}
		}
		return flagError("agent-busctl conversation list", diagnostics, err)
	}
	env.out.json = env.g.json

	if len(rest) > 0 {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "agent-busctl conversation list",
			Message: fmt.Sprintf("unexpected argument %q", rest[0]),
			Remedy:  "conversation list takes no positional arguments; it lists the conversations you are in",
		}
	}

	c, err := env.client()
	if err != nil {
		return err
	}
	res, err := c.ListConversations(ctx)
	if err != nil {
		return err
	}
	return env.out.Emit(res, func(w io.Writer) {
		if res.Count == 0 {
			fmt.Fprintf(w, "no conversations — you are not in any\n")
			return
		}
		fmt.Fprintf(w, "%d conversation(s)\n", res.Count)
		for _, cv := range res.Conversations {
			name := client.TerminalSafe(cv.Name, false)
			if name == "" {
				name = "(no name)"
			}
			fmt.Fprintf(w, "  %s  %s  creator %s  members %d\n", cv.ConversationID, name, cv.Creator, len(cv.Recipients))
		}
	})
}

func conversationShowCommandHelp() string {
	return `agent-busctl conversation show — show one conversation by id.

USAGE
  agent-busctl conversation show <conversation-id> [flags]

WHAT IT DOES
  Shows one conversation's record — its id, name, creator, members and creation
  time — IF you are a participant (its creator or a current recipient). It is a
  pure read.

  A conversation you are NOT a member of, and one that does not exist, both answer
  the SAME way (not found), so you cannot tell the two apart and cannot probe for
  conversation ids you have no business knowing.

  It shows LOCAL conversations only. A conversation another bus relayed here is
  discovered by id with ` + "`agent-busctl conversation tracked <id>`" + `, not here.

OUTPUT
  Human: the conversation id, name, creator, members and creation time.
  --json: one object with conversation_id, name, creator, recipients, created_at.

EXIT CODES
  0 shown                        5 the bus is unreachable
  1 internal error               6 the bus reported an error of its own
  2 bad usage: no conversation    7 the bus refused it (not found, or you are not a
    id                              member — the two are indistinguishable)
  3 no usable identity           9 the bus has no route: it is older than this client
  4 credential rejected
`
}

// runConversationShow shows one conversation by id, if the caller is a
// participant. It is a pure read; it never mints, sends or changes anything.
func runConversationShow(ctx context.Context, env *cliEnv, args []string) error {
	fs, diagnostics := newCommandFlagSet("conversation show", env.g)
	rest, err := parseWithPositionals(fs, args)
	if err != nil {
		if err == flagErrHelp {
			fmt.Fprint(env.stdout, conversationShowCommandHelp())
			return printedHelp{}
		}
		return flagError("agent-busctl conversation show", diagnostics, err)
	}
	env.out.json = env.g.json

	if len(rest) == 0 {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "agent-busctl conversation show",
			Message: "no conversation id",
			Remedy:  "pass the conversation id as the first argument: `agent-busctl conversation show <conversation-id>`; list yours with `agent-busctl conversation list`",
		}
	}
	if len(rest) > 1 {
		return &client.Error{
			Kind:    client.KindUsage,
			Op:      "agent-busctl conversation show",
			Message: fmt.Sprintf("unexpected argument %q", rest[1]),
			Remedy:  "the only argument is the conversation id",
		}
	}

	c, err := env.client()
	if err != nil {
		return err
	}
	res, err := c.ShowConversation(ctx, rest[0])
	if err != nil {
		return err
	}
	return env.out.Emit(res, func(w io.Writer) {
		fmt.Fprintf(w, "conversation %s\n", res.ConversationID)
		fmt.Fprintf(w, "  creator    %s\n", res.Creator)
		if res.Name != "" {
			fmt.Fprintf(w, "  name       %s\n", client.TerminalSafe(res.Name, false))
		}
		fmt.Fprintf(w, "  recipients %s\n", strings.Join(res.Recipients, ", "))
		fmt.Fprintf(w, "  created_at %s\n", res.CreatedAt)
	})
}
