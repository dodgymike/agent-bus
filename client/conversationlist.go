package client

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// routeConversationShow mirrors internal/httpapi.RouteConversationShow. This
// package does not import internal/ (invariant 7 keeps client/ embeddable), so the
// path is duplicated as a constant and pinned equal by the end-to-end composition
// test, where a disagreement surfaces as a 404.
//
// The LIST route reuses routeConversations ("/v1/conversations") with GET — the
// bus method-dispatches that path (POST creates, GET lists).
const routeConversationShow = "/v1/conversations/show"

// conversationSummaryBody is one conversation as the read surface reports it,
// matching httpapi.ConversationSummary field for field. It is metadata and routing
// only (invariant 6 — never a message body).
type conversationSummaryBody struct {
	ConversationID string   `json:"conversation_id"`
	Name           string   `json:"name,omitempty"`
	Creator        string   `json:"creator"`
	Recipients     []string `json:"recipients"`
	CreatedAt      string   `json:"created_at"`
}

// conversationListResponseBody is the 200 shape of GET /v1/conversations, matching
// httpapi.ConversationListResponseBody field for field.
type conversationListResponseBody struct {
	Conversations []conversationSummaryBody `json:"conversations"`
	Count         int                       `json:"count"`
}

// ConversationSummary reports one conversation the caller participates in. Its
// json tags are a documented contract surface (CONTRACTS-CLI.md) — the CLI
// `conversation list` and `conversation show` subcommands emit it verbatim under
// --json.
type ConversationSummary struct {
	// ConversationID is the SERVER-minted id, "<bus-id>.<uuid-v4>" (invariant 1).
	ConversationID string `json:"conversation_id"`

	// Name is the label the conversation was created with, or "" if none.
	Name string `json:"name,omitempty"`

	// Creator is the fully-qualified id of the agent that created it (invariant 2).
	Creator string `json:"creator"`

	// Recipients is the membership the bus recorded, fully-qualified ids.
	Recipients []string `json:"recipients"`

	// CreatedAt is when the bus minted the conversation, RFC3339Nano UTC.
	CreatedAt string `json:"created_at"`
}

// ConversationList reports the conversations the caller participates in.
type ConversationList struct {
	// Conversations is the caller's conversations — those it created or is a current
	// recipient of. It is participant-scoped by the bus and never reveals a
	// conversation the caller is not in. It is an empty slice, not nil, when the
	// caller is in none.
	Conversations []ConversationSummary `json:"conversations"`

	// Count is len(Conversations), echoed from the bus so a client can detect a
	// truncated response without counting.
	Count int `json:"count"`
}

// ListConversations returns the conversations the authenticated caller
// participates in (GET /v1/conversations) — those it created or is a current
// recipient of.
//
// It is PARTICIPANT-SCOPED by the bus: it never returns a conversation the caller
// is not in, so it is not a roster or existence oracle over other agents'
// conversations (invariant 3). A caller in zero conversations gets an empty list,
// not an error.
//
// It is a pure READ: it moves nothing and advances no state, so it is safe to
// repeat across transport retries.
func (c *Client) ListConversations(ctx context.Context) (ConversationList, error) {
	const op = "conversation list"

	ctx, cancel := c.contextWithTimeout(ctx)
	defer cancel()

	var body conversationListResponseBody
	if _, err := c.authorizedRequest(ctx, request{
		method: http.MethodGet,
		path:   routeConversations,
		op:     op,
		out:    &body,
		// Safe to repeat by construction: it reads the serving copy, moves nothing
		// and advances no state on our behalf.
		retryable: true,
	}); err != nil {
		return ConversationList{}, err
	}

	out := make([]ConversationSummary, 0, len(body.Conversations))
	for i := range body.Conversations {
		summary, err := validateConversationSummary(op, body.Conversations[i])
		if err != nil {
			return ConversationList{}, err
		}
		out = append(out, summary)
	}
	return ConversationList{Conversations: out, Count: body.Count}, nil
}

// ShowConversation returns one conversation by id IF the caller is a participant
// (GET /v1/conversations/show?conversation_id=…).
//
// A conversation the caller is NOT in, and one that does not exist, both answer the
// SAME leak-less 404 (surfaced as KindRejected "conversation not found"), so a
// non-member cannot tell the two apart and cannot probe for ids it has no business
// knowing (invariant 3). A malformed id is refused locally before a round trip.
//
// It is a pure READ, safe to repeat across transport retries.
func (c *Client) ShowConversation(ctx context.Context, conversationID string) (ConversationSummary, error) {
	const op = "conversation show"

	switch {
	case conversationID == "":
		return ConversationSummary{}, usagef(op, "pass the conversation id the bus returned, e.g. bus-abc.<uuid>",
			"a conversation id is required")
	case strings.ContainsAny(conversationID, " \t\r\n"):
		// Refused locally because whitespace in an id is always a shell or
		// copy-paste accident; sending it would spend a round trip to be told it is
		// malformed. This judges only the CALLER'S own input.
		return ConversationSummary{}, usagef(op, "remove the whitespace from the conversation id",
			"a conversation id contains no whitespace")
	}

	ctx, cancel := c.contextWithTimeout(ctx)
	defer cancel()

	q := url.Values{}
	q.Set("conversation_id", conversationID)

	var body conversationSummaryBody
	if _, err := c.authorizedRequest(ctx, request{
		method: http.MethodGet,
		path:   routeConversationShow,
		query:  q,
		op:     op,
		out:    &body,
		// Safe to repeat by construction: it resolves one record, moves nothing.
		retryable: true,
	}); err != nil {
		return ConversationSummary{}, err
	}

	return validateConversationSummary(op, body)
}

// validateConversationSummary checks the id-like and timestamp fields the bus
// returned before a caller stores, prints or routes on them. It mirrors
// LookupTrackedConversation's tracking-peer validation: the id, creator and every
// recipient are id-shaped (validateServerField), and created_at is a plain
// timestamp (validateServerTimestamp). The name is a free-form label the bus
// validated on create and is left as-is, exactly as CreateConversation leaves it.
func validateConversationSummary(op string, body conversationSummaryBody) (ConversationSummary, error) {
	if err := validateServerField(op, "conversation id", body.ConversationID); err != nil {
		return ConversationSummary{}, err
	}
	if err := validateServerField(op, "creator", body.Creator); err != nil {
		return ConversationSummary{}, err
	}
	recipients := make([]string, 0, len(body.Recipients))
	for _, r := range body.Recipients {
		if err := validateServerField(op, "recipient", r); err != nil {
			return ConversationSummary{}, err
		}
		recipients = append(recipients, r)
	}
	if err := validateServerTimestamp(op, "created_at", body.CreatedAt); err != nil {
		return ConversationSummary{}, err
	}
	return ConversationSummary{
		ConversationID: body.ConversationID,
		Name:           body.Name,
		Creator:        body.Creator,
		Recipients:     recipients,
		CreatedAt:      body.CreatedAt,
	}, nil
}
