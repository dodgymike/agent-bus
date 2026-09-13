package client

import (
	"context"
	"net/http"
	"net/url"
	"strings"
)

// routeConversationTracked mirrors internal/httpapi.RouteConversationTracked. This
// package does not import internal/ (invariant 7 keeps client/ embeddable), so the
// path is duplicated as a constant and pinned equal by the end-to-end composition
// test, where a disagreement surfaces as a 404.
const routeConversationTracked = "/v1/conversations/tracked"

// conversationTrackedResponseBody is the 200 shape of GET
// /v1/conversations/tracked, matching httpapi.ConversationTrackedResponseBody
// field for field.
type conversationTrackedResponseBody struct {
	ConversationID string `json:"conversation_id"`
	Tracked        bool   `json:"tracked"`
	TrackingPeer   string `json:"tracking_peer,omitempty"`
}

// TrackedConversation reports whether this bus is tracking a conversation by id
// because a peer relayed a message referencing it (CONV-TRACK-ON-RECEIPT), and
// which authenticated peer first caused that tracking. Its json tags are a
// documented contract surface (CONTRACTS-CLI.md) — the CLI `conversation tracked`
// subcommand emits it verbatim under --json.
type TrackedConversation struct {
	// ConversationID echoes the id that was queried.
	ConversationID string `json:"conversation_id"`

	// Tracked reports whether this bus is currently tracking the conversation.
	Tracked bool `json:"tracked"`

	// TrackingPeer is the authenticated peer principal (a bus id) that first caused
	// the conversation to be tracked, or "" when Tracked is false. It is a bus id,
	// never message content — the tracking table holds metadata only (invariant 6).
	TrackingPeer string `json:"tracking_peer,omitempty"`
}

// LookupTrackedConversation asks the bus whether it is tracking conversationID
// (GET /v1/conversations/tracked), so a local client can discover a peer-originated
// conversation by id and learn which peer it came from.
//
// It is a pure READ: it moves nothing and advances no state, so it is safe to
// repeat across transport retries. A conversation this bus does not track is not an
// error — it returns Tracked=false — while a malformed id is refused locally before
// a round trip.
func (c *Client) LookupTrackedConversation(ctx context.Context, conversationID string) (TrackedConversation, error) {
	const op = "conversation tracked"

	switch {
	case conversationID == "":
		return TrackedConversation{}, usagef(op, "pass the conversation id the bus returned, e.g. bus-abc.<uuid>",
			"a conversation id is required")
	case strings.ContainsAny(conversationID, " \t\r\n"):
		// Refused locally because whitespace in an id is always a shell or
		// copy-paste accident; sending it would spend a round trip to be told it
		// is malformed. This judges only the CALLER'S own input.
		return TrackedConversation{}, usagef(op, "remove the whitespace from the conversation id",
			"a conversation id contains no whitespace")
	}

	ctx, cancel := c.contextWithTimeout(ctx)
	defer cancel()

	q := url.Values{}
	q.Set("conversation_id", conversationID)

	var body conversationTrackedResponseBody
	if _, err := c.authorizedRequest(ctx, request{
		method: http.MethodGet,
		path:   routeConversationTracked,
		query:  q,
		op:     op,
		out:    &body,
		// Safe to repeat by construction: it reads an in-memory tracking table,
		// moves nothing and advances no state on our behalf.
		retryable: true,
	}); err != nil {
		return TrackedConversation{}, err
	}

	// The tracking peer is a bus id echoed from the server; validate the character
	// set before a caller prints or branches on it (see sanitize.go for why the bus
	// is not trusted to produce safe text). Empty is legal — it is what an untracked
	// conversation reports.
	if body.TrackingPeer != "" {
		if err := validateServerField(op, "tracking peer", body.TrackingPeer); err != nil {
			return TrackedConversation{}, err
		}
	}

	return TrackedConversation{
		ConversationID: conversationID,
		Tracked:        body.Tracked,
		TrackingPeer:   body.TrackingPeer,
	}, nil
}
