package client

import (
	"context"
)

// Read by message id (PLUGIN-84, moved here by PLUGIN-103).
//
// FindMessage looks for one message among the messages addressed to this
// client's agent. `agent-busctl inbox --message <id>` uses it to show a body
// a hook or wake read did not print in full.
//
// It reads with Read, so every message it returns has had its signature
// verified against the pinned key, exactly as for any other Read. It moves no
// cursor, does not read or write the seen list, never acks and never releases
// from the quarantine. Read may hold a new sender's message in the quarantine
// on the way, as any Read does.
//
// All its Reads draw on ONE sender-key-check budget (withSharedSenderKeyChecks,
// verify.go), as Client.Inbox's do: up to 2*FindMessageMaxReads pages make at
// most keyCheckMaxFetches bundle requests in total, within keyCheckBudget and
// half of the caller's remaining deadline. Before PLUGIN-103 the scan ran in
// the CLI and each Read had its own budget, so one scan could make up to
// 2*FindMessageMaxReads*keyCheckMaxFetches bundle requests.

// FindMessageMaxReads bounds the reads of each of FindMessage's two scans
// (from the stored cursor, then from the start of the retained window), each
// read asking for MaxBatchLimit messages.
const FindMessageMaxReads = 32

// FoundMessage is what FindMessage found for one id. At most one of Message,
// Quarantined and Rejected is set; none set means the id was not found.
type FoundMessage struct {
	// Message is the verified message, or nil.
	Message *Message
	// Quarantined: the message is from a sender with no pinned key and its
	// body is held in the quarantine.
	Quarantined bool
	// Rejected: the message failed verification and its body was discarded.
	Rejected bool
	// Truncated: a scan stopped at FindMessageMaxReads reads with more to
	// read, so a message further on was not searched.
	Truncated bool
}

// FindMessage looks for the message with id among the messages addressed to
// this client's agent: first from the stored cursor (a message a wake read
// announced is after it), then from the start of the retained window (one the
// UserPromptSubmit hook delivered is before it). If the stored cursor cannot
// be read, it scans from the start of the window only.
//
// id is compared byte for byte; the caller validates its shape. A Read error
// ends the scan and is returned.
func (c *Client) FindMessage(ctx context.Context, id string) (FoundMessage, error) {
	var f FoundMessage
	start := ""
	if cred, err := c.credential(); err == nil {
		if busID, berr := cursorBusID(cred); berr == nil {
			if cur, cerr := c.store.Cursor(cred.AgentID, busID); cerr == nil {
				start = cur
			}
		}
	}
	starts := []string{start}
	if start != "" {
		starts = append(starts, "")
	}

	// One budget for every Read of both scans (PLUGIN-103).
	ctx = c.withSharedSenderKeyChecks(ctx)

	for _, s := range starts {
		cursor := s
		for reads := 0; ; reads++ {
			if reads == FindMessageMaxReads {
				f.Truncated = true
				break
			}
			b, err := c.Read(ctx, ReadOptions{Cursor: cursor, Limit: MaxBatchLimit})
			if err != nil {
				return f, err
			}
			for i := range b.Messages {
				if b.Messages[i].MessageID == id {
					m := b.Messages[i]
					f.Message = &m
					return f, nil
				}
			}
			for _, q := range b.Quarantined {
				if q.MessageID == id {
					f.Quarantined = true
					return f, nil
				}
			}
			for _, rj := range b.Rejected {
				if rj.MessageID == id {
					f.Rejected = true
					return f, nil
				}
			}
			if !b.More || b.Cursor == "" || b.Cursor == cursor {
				break
			}
			cursor = b.Cursor
		}
	}
	return f, nil
}
