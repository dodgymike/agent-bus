package client

import (
	"encoding/json"
	"errors"
	"regexp"
)

// Stable reason codes the bus puts in an error response's "code" field
// (CONV-DOCS-FU-DEPARTED-MEMBER). They mirror internal/httpapi's Code*
// constants, pinned here as literals because this package must not import
// internal/ (invariant 7). They are a contract: never renamed, never reused.
const (
	// ErrorCodeConversationNoDeliverableMembers: every member of the
	// conversation other than the sender has left the bus, so a send would reach
	// nobody. HTTP 409, exit 7. Nothing was sent.
	ErrorCodeConversationNoDeliverableMembers = "conversation_no_deliverable_members"

	// ErrorCodeConversationMembershipChanged: the conversation's deliverable
	// members changed between the mint and the send, so the signed recipient set
	// no longer matches. HTTP 409. Nothing was sent; SendToConversation and
	// ChangeConversationMembership re-mint, re-sign and re-send automatically a
	// bounded number of times before surfacing it.
	ErrorCodeConversationMembershipChanged = "conversation_membership_changed"

	// ErrorCodeClientCertificateBound: the bus refused an enrolment with 409
	// because this store's client TLS certificate is already bound to an agent
	// on that bus. No agent was created. PLUGIN-113.
	ErrorCodeClientCertificateBound = "client_certificate_bound"

	// ErrorCodeAgentSessionLimit: the bus refused POST /v1/session/complete
	// with 429 because this identity already holds the bus's per-agent maximum
	// of ACTIVE sessions (AUTH-1-FU-ACTIVECAP-RETRYAFTER). It is this
	// identity's own session count, not bus-wide capacity, and it clears only
	// when this identity's oldest session expires — the Retry-After header
	// says when, up to one hour. KindRejected, exit ExitRejected (7); never
	// retried automatically. An agent tells it apart from other exit-7
	// refusals by this code in the --json failure object.
	ErrorCodeAgentSessionLimit = "agent_session_limit"
)

// errorCodePattern bounds what is accepted as a code: a hostile bus chooses
// every byte of the response, and this value is printed and branched on.
var errorCodePattern = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// decodeServerErrorCode extracts the bus's optional `{"code":"..."}` reason. It
// returns "" when the field is absent or not a well-formed code, so a malformed
// value is dropped rather than echoed.
func decodeServerErrorCode(body []byte) string {
	var payload struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return ""
	}
	if !errorCodePattern.MatchString(payload.Code) {
		return ""
	}
	return payload.Code
}

// errorCode returns the bus reason code carried by err, or "".
func errorCode(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
