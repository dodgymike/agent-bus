package client

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

// Route paths for the change-a-conversation's-membership surface
// (CONV-MEMBER-CHANGE). Pinned here as literals mirroring internal/httpapi's
// RouteConversationMembersMint and RouteConversationMembers for the invariant-7
// reason the other route constants are (this package must not import internal/).
// A divergence fails loudly as a 404 on the first call.
const (
	routeConversationMembersMint = "/v1/conversations/members/mint"
	routeConversationMembers     = "/v1/conversations/members"
)

// conversationMembersMintRequestBody is the body of POST
// /v1/conversations/members/mint, matching
// httpapi.ConversationMembersMintRequestBody. There is no sender field: the bus
// takes the principal from the session (invariant 1).
type conversationMembersMintRequestBody struct {
	ConversationID string   `json:"conversation_id"`
	Recipients     []string `json:"recipients"`
	IdempotencyKey string   `json:"idempotency_key"`
}

// conversationMembersChangeRequestBody is the body of POST
// /v1/conversations/members, matching httpapi.ConversationMembersChangeRequestBody.
// Body is []byte, marshalled by encoding/json as standard base64, which is the
// wire form the bus parses. Recipients is the NEW membership to install.
type conversationMembersChangeRequestBody struct {
	ConversationID string   `json:"conversation_id"`
	Recipients     []string `json:"recipients"`
	Body           []byte   `json:"body"`
	IdempotencyKey string   `json:"idempotency_key"`
	Sender         string   `json:"sender"`
	MessageID      string   `json:"message_id"`
	Seq            uint64   `json:"seq"`
	TimestampMS    int64    `json:"timestamp_ms"`
	Signature      string   `json:"signature"`

	// SignedRecipients echoes the change event's signed recipient set; see
	// conversationSendRequestBody.SignedRecipients. Omitted for an older bus.
	SignedRecipients []string `json:"signed_recipients,omitempty"`
}

// conversationMembersChangeResponseBody is the 200 shape of POST
// /v1/conversations/members, matching httpapi.ConversationMembersChangeResponseBody.
type conversationMembersChangeResponseBody struct {
	ConversationID string   `json:"conversation_id"`
	Creator        string   `json:"creator"`
	Name           string   `json:"name,omitempty"`
	Recipients     []string `json:"recipients"`
	Skipped        []string `json:"skipped,omitempty"`
}

// ChangeMembershipOptions is the input to ChangeConversationMembership.
type ChangeMembershipOptions struct {
	// ConversationID is the server-minted conversation whose membership is
	// changing ("<bus-id>.<uuid-v4>"). The caller must be its creator.
	ConversationID string

	// Recipients is the NEW recipient list to install: fully-qualified
	// "<bus-id>.<agent-id>" ids (invariant 2). It REPLACES the current list; an
	// agent present now but absent here is REMOVED (and gets one final change
	// event), an agent absent now but present here is ADDED (and sees nothing sent
	// before it joined).
	Recipients []string

	// IdempotencyKey makes the change safe to retry (invariant 10). Leave it empty
	// and one fresh random key is minted here and carried across both legs of the
	// handshake and every transport retry, so a retried membership change can never
	// apply twice or deliver the change event twice.
	IdempotencyKey string
}

// MembershipChangeResult reports the outcome of a membership change. Its json
// tags are a documented contract surface (CONTRACTS-CLI.md) — the CLI
// `conversation members set` subcommand emits it verbatim under --json.
type MembershipChangeResult struct {
	// ConversationID is the conversation whose membership changed.
	ConversationID string `json:"conversation_id"`

	// Creator is the bus's view of who created it, echoed back.
	Creator string `json:"creator"`

	// Name is the conversation's label, or "" if none.
	Name string `json:"name,omitempty"`

	// Recipients is the NEW membership the bus recorded.
	Recipients []string `json:"recipients"`

	// Replayed reports that the bus answered from its applied-key table rather
	// than re-applying the change — the change was retried under a key it had
	// already applied, nothing changed and no change event was re-delivered
	// (invariant 10). It arrives as a header.
	Replayed bool `json:"replayed"`

	// IdempotencyKey is the key this change was applied under.
	IdempotencyKey string `json:"idempotency_key"`

	// Skipped is the members of the change event's recipient set (old plus new
	// members) the event was NOT delivered to because they have left the bus
	// (CONV-DOCS-FU-DEPARTED-MEMBER). Absent when none were skipped, and on a
	// replay (a replay delivers nothing).
	Skipped []string `json:"skipped,omitempty"`
}

// membershipChangeEventBody is the change event's payload. The client constructs
// it so a recipient — including a REMOVED one, who sees they are absent from
// Recipients — can tell what happened. The bus delivers it to the UNION of old
// and new membership; a removed member receives exactly this one final message.
type membershipChangeEventBody struct {
	Type           string   `json:"type"`
	ConversationID string   `json:"conversation_id"`
	Recipients     []string `json:"recipients"`
}

// membershipChangeEventType is the discriminator on the change event body.
const membershipChangeEventType = "conversation.membership_changed"

// ChangeConversationMembership changes a conversation's recipient list, addressing
// it by id (CONV-MEMBER-CHANGE). Only the CREATOR may change it. The bus delivers
// one final change event to every current recipient AND to each removed one, then
// nothing more to the removed. It returns once the change is DURABLE (invariant 4).
//
// # Why it is a two-step, like SendToConversation
//
// The change event is an ordinary signed message and SIGN-6 makes a signature
// mandatory over the recipient SET. So the client must first be told that set —
// the UNION of old and new membership, which the mint (POST
// /v1/conversations/members/mint) resolves and returns — and given the
// server-minted id and sequence to sign. Both legs carry the ONE idempotency key,
// so the whole handshake is retryable as a unit and converges on exactly one
// change and exactly one change event.
func (c *Client) ChangeConversationMembership(ctx context.Context, opts ChangeMembershipOptions) (MembershipChangeResult, error) {
	const op = "conversation members set"

	if err := validateConversationID(op, opts.ConversationID); err != nil {
		return MembershipChangeResult{}, err
	}
	key, err := resolveIdempotencyKey(op, opts.IdempotencyKey)
	if err != nil {
		return MembershipChangeResult{}, err
	}

	// The change event body describes the NEW membership. It is a real message
	// body and must be non-empty (validateSendBody), which it always is: it is a
	// JSON object with at least the type and conversation id.
	eventBody, err := json.Marshal(membershipChangeEventBody{
		Type:           membershipChangeEventType,
		ConversationID: opts.ConversationID,
		Recipients:     opts.Recipients,
	})
	if err != nil {
		return MembershipChangeResult{IdempotencyKey: key}, newError(KindInternal, op,
			"encoding the change event body: "+err.Error(),
			"this is a bug in agent-busctl; please report it")
	}

	ctx, cancel := c.contextWithTimeout(ctx)
	defer cancel()

	// RESERVE (and resolve the union to sign), then SIGN, then CHANGE — all under
	// the one key. Repeated under the SAME key on conversation_membership_changed
	// (a member left between the mint and the change; nothing was applied), as
	// SendToConversation does.
	var (
		out     conversationMembersChangeResponseBody
		resp    *response
		lastErr error
	)
	for attempt := 0; attempt < maxMembershipChangedAttempts; attempt++ {
		res, err := c.conversationMembersReserve(ctx, op, opts.ConversationID, opts.Recipients, key)
		if err != nil {
			return MembershipChangeResult{IdempotencyKey: key}, writeFailed(op, key, err)
		}
		sig, timestampMS, err := c.signOutgoing(op, res.reservation, res.recipients, eventBody)
		if err != nil {
			return MembershipChangeResult{IdempotencyKey: key}, writeFailed(op, key, err)
		}

		out = conversationMembersChangeResponseBody{}
		resp, err = c.authorizedRequest(ctx, request{
			method: http.MethodPost,
			path:   routeConversationMembers,
			op:     op,
			body: conversationMembersChangeRequestBody{
				ConversationID:   opts.ConversationID,
				Recipients:       opts.Recipients,
				Body:             eventBody,
				IdempotencyKey:   key,
				Sender:           res.reservation.Sender,
				MessageID:        res.reservation.MessageID,
				Seq:              res.reservation.Seq,
				TimestampMS:      timestampMS,
				Signature:        sig,
				SignedRecipients: res.signedRecipientsEcho(),
			},
			out: &out,
			// SAFE TO REPEAT: the idempotency key makes a repeat a retry the bus
			// deduplicates — it does not re-apply the change or re-deliver the event.
			retryable: true,
		})
		if err == nil {
			lastErr = nil
			break
		}
		if errorCode(err) == ErrorCodeConversationMembershipChanged {
			lastErr = err
			continue
		}
		return MembershipChangeResult{IdempotencyKey: key}, writeFailed(op, key, err)
	}
	if lastErr != nil {
		annotateRemedy(lastErr, "the conversation's membership kept changing while applying the change; nothing was changed. Retry with the same --idempotency-key")
		return MembershipChangeResult{IdempotencyKey: key}, writeFailed(op, key, lastErr)
	}
	for _, sk := range out.Skipped {
		if err := validateServerField(op, "skipped member id", sk); err != nil {
			return MembershipChangeResult{IdempotencyKey: key}, writeFailed(op, key, err)
		}
	}

	// Same identity-field checks as create and list/show (PLUGIN-6); the CLI
	// prints these. created_at is not in this response.
	if _, err := validateConversationSummary(op, conversationSummaryBody{
		ConversationID: out.ConversationID,
		Creator:        out.Creator,
		Recipients:     out.Recipients,
	}); err != nil {
		return MembershipChangeResult{IdempotencyKey: key}, writeFailed(op, key, err)
	}

	return MembershipChangeResult{
		Skipped:        out.Skipped,
		ConversationID: out.ConversationID,
		Creator:        out.Creator,
		Name:           out.Name,
		Recipients:     out.Recipients,
		Replayed:       strings.EqualFold(resp.Header.Get(idempotencyReplayedHeader), "true"),
		IdempotencyKey: key,
	}, nil
}

// conversationMembersReserve performs the first leg: it asks the bus to mint the
// id and sequence for the change event and to return the UNION of old and new
// membership to sign. The SAME idempotency key covers this and the change, so
// re-issuing it returns the SAME reservation (invariant 10).
func (c *Client) conversationMembersReserve(ctx context.Context, op, conversationID string, newRecipients []string, key string) (conversationReservation, error) {
	var out conversationMintResponseBody
	if _, err := c.authorizedRequest(ctx, request{
		method: http.MethodPost,
		path:   routeConversationMembersMint,
		op:     op,
		body: conversationMembersMintRequestBody{
			ConversationID: conversationID,
			Recipients:     newRecipients,
			IdempotencyKey: key,
		},
		out:       &out,
		retryable: true,
	}); err != nil {
		return conversationReservation{}, err
	}

	// The bus is authoritative on ids — authoritative, not unvalidated. These are
	// about to be signed by us and printed to a terminal, and a hostile bus chooses
	// every byte (sanitize.go).
	if err := validateServerField(op, "message id", out.MessageID); err != nil {
		return conversationReservation{}, err
	}
	if err := validateServerField(op, "sender id", out.Sender); err != nil {
		return conversationReservation{}, err
	}
	if out.Seq == 0 {
		return conversationReservation{}, newError(KindServer, op,
			"the bus returned sequence 0 for "+safeText(out.MessageID, 60)+", which is never allocated",
			"this is not a well-formed agent-bus response; check that --bus points at the bus you intended")
	}
	if len(out.Recipients) == 0 {
		return conversationReservation{}, newError(KindServer, op,
			"the bus returned no members for conversation "+safeText(conversationID, 60),
			"a conversation always has at least its creator; check that --bus points at an agent-bus server")
	}
	for _, r := range out.Recipients {
		if err := validateServerField(op, "conversation member id", r); err != nil {
			return conversationReservation{}, err
		}
	}
	return conversationReservation{
		reservation:    reservation{MessageID: out.MessageID, Seq: out.Seq, Sender: out.Sender},
		recipients:     out.Recipients,
		echoRecipients: out.Skipped != nil,
	}, nil
}
