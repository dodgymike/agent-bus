package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"
)

// Online invite LIST and REVOKE for an operator (INVMINT-5): the client half
// of GET /v1/operator/invites and POST /v1/operator/invites/revoke.

const (
	routeOperatorInvites      = "/v1/operator/invites"
	routeOperatorInviteRevoke = "/v1/operator/invites/revoke"
)

// Stable reason codes on the revoke route. They mirror internal/httpapi's
// CodeInvite* constants as literals (this package must not import internal/).
const (
	// ErrorCodeInviteUnknown: the bus retains no invite with that id. HTTP
	// 404, KindRejected; `agent-bus operator invite revoke` exits 15. Nothing
	// was changed.
	ErrorCodeInviteUnknown = "invite_unknown"

	// ErrorCodeInviteAlreadyRedeemed: the invite was redeemed; revoking it
	// would not reach the agent it enrolled (DECISIONS.md E5). HTTP 409,
	// KindRejected; `agent-bus operator invite revoke` exits 16. Nothing was
	// changed.
	ErrorCodeInviteAlreadyRedeemed = "invite_already_redeemed"

	// ErrorCodeInviteBusy: a redemption or revocation of the invite is in
	// flight. HTTP 409, KindRejected; `agent-bus operator invite revoke` exits
	// 17. Retry.
	ErrorCodeInviteBusy = "invite_busy"
)

// MaxInviteRevokeReasonLen is the longest revoke reason the bus accepts, in
// bytes.
const MaxInviteRevokeReasonLen = 128

// inviteListPageLimit is the page size ListInvites asks for: the bus's
// maximum (internal/httpapi OperatorInviteListMaxLimit).
const inviteListPageLimit = 200

// maxInviteListPages bounds ListInvites' paging loop against a bus that never
// stops returning a cursor. The bus retains at most 8192 invites, which is 41
// pages of 200.
const maxInviteListPages = 64

// inviteIDShape is the invite id form (internal/invite InviteIDPattern).
var inviteIDShape = regexp.MustCompile(`^inv-[a-z2-7]{16,32}$`)

// OperatorInvite is one invite as the operator surface reports it. It carries
// no secret and no digest: the bus sends none.
//
// Label, RevokedReason, MintedBy and RedeemedBy are text the bus
// chose. Pass them through TerminalSafe before printing them to a terminal.
type OperatorInvite struct {
	InviteID  string    `json:"invite_id"`
	BusID     string    `json:"bus_id"`
	Label     string    `json:"label,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`

	// State is "open", "redeemed" or "revoked". Expired is true for an open
	// invite past its expiry.
	State   string `json:"state"`
	Expired bool   `json:"expired,omitempty"`

	MintedBy string `json:"minted_by,omitempty"`

	// RedeemedAt is zero unless State is "redeemed".
	RedeemedAt time.Time `json:"redeemed_at"`
	RedeemedBy string    `json:"redeemed_by,omitempty"`

	// RevokedAt is zero unless State is "revoked".
	RevokedAt     time.Time `json:"revoked_at"`
	RevokedReason string    `json:"revoked_reason,omitempty"`
}

// OperatorInviteRevocation is RevokeInvite's result.
type OperatorInviteRevocation struct {
	Invite OperatorInvite `json:"invite"`
	// AlreadyRevoked is true when the invite was revoked before this call
	// (by this or another operator, or an earlier attempt whose response was
	// lost). Invite is then the ORIGINAL revocation, with its original reason,
	// and nothing was written.
	AlreadyRevoked bool `json:"already_revoked"`
}

// operatorInviteWire is the wire view; times are RFC3339Nano strings.
type operatorInviteWire struct {
	InviteID      string `json:"invite_id"`
	BusID         string `json:"bus_id"`
	Label         string `json:"label"`
	CreatedAt     string `json:"created_at"`
	ExpiresAt     string `json:"expires_at"`
	State         string `json:"state"`
	Expired       bool   `json:"expired"`
	MintedBy      string `json:"minted_by"`
	RedeemedAt    string `json:"redeemed_at"`
	RedeemedBy    string `json:"redeemed_by"`
	RevokedAt     string `json:"revoked_at"`
	RevokedReason string `json:"revoked_reason"`
}

type operatorInviteListWire struct {
	Invites    []operatorInviteWire `json:"invites"`
	NextCursor string               `json:"next_cursor"`
}

type operatorInviteRevokeRequest struct {
	InviteID string `json:"invite_id"`
	Reason   string `json:"reason"`
}

type operatorInviteRevokeWire struct {
	Invite         operatorInviteWire `json:"invite"`
	AlreadyRevoked bool               `json:"already_revoked"`
}

// ListInvites returns every invite the bus retains, oldest first, paging
// through GET /v1/operator/invites. It writes nothing on the bus.
func (o *Operator) ListInvites(ctx context.Context) ([]OperatorInvite, error) {
	const op = "operator invite list"
	ctx, cancel := o.withTimeout(ctx)
	defer cancel()
	var out []OperatorInvite
	cursor := ""
	for page := 0; ; page++ {
		if page >= maxInviteListPages {
			return nil, newError(KindServer, op,
				"the bus kept returning more pages than an invite table can hold",
				"check the bus URL points at an agent-bus server")
		}
		q := url.Values{"limit": {strconv.Itoa(inviteListPageLimit)}}
		if cursor != "" {
			q.Set("after", cursor)
		}
		var body operatorInviteListWire
		if err := o.authed(ctx, op, http.MethodGet, routeOperatorInvites+"?"+q.Encode(), nil, &body); err != nil {
			return nil, err
		}
		for _, w := range body.Invites {
			inv, err := w.decode(op)
			if err != nil {
				return nil, err
			}
			out = append(out, inv)
		}
		if body.NextCursor == "" {
			return out, nil
		}
		if body.NextCursor == cursor || len(body.Invites) == 0 {
			return nil, newError(KindServer, op,
				"the bus returned a page cursor that does not advance",
				"check the bus URL points at an agent-bus server")
		}
		cursor = body.NextCursor
	}
}

// RevokeInvite revokes one unredeemed invite on the running bus, durably,
// recording reason (required, 1-128 bytes, no control characters).
//
// A second call for an already-revoked invite succeeds with AlreadyRevoked set
// and the original revocation; it is safe to retry. A redeemed invite is
// refused with Code ErrorCodeInviteAlreadyRedeemed and nothing changes: the
// agent it enrolled keeps its access (DECISIONS.md E5). An unknown id is
// refused with ErrorCodeInviteUnknown.
func (o *Operator) RevokeInvite(ctx context.Context, inviteID, reason string) (OperatorInviteRevocation, error) {
	const op = "operator invite revoke"
	if !inviteIDShape.MatchString(inviteID) {
		return OperatorInviteRevocation{}, newError(KindUsage, op,
			"the invite id is not of the form inv-<base32>",
			"copy the invite_id from `agent-bus operator invite list`")
	}
	if !validRevokeReason(reason) {
		return OperatorInviteRevocation{}, newError(KindUsage, op,
			"a reason is required: 1-128 bytes of UTF-8 with no control characters",
			"say why the invite is being revoked, for example \"leaked in chat\"")
	}
	ctx, cancel := o.withTimeout(ctx)
	defer cancel()
	var body operatorInviteRevokeWire
	err := o.authed(ctx, op, http.MethodPost, routeOperatorInviteRevoke,
		operatorInviteRevokeRequest{InviteID: inviteID, Reason: reason}, &body)
	if err != nil {
		return OperatorInviteRevocation{}, annotateInviteRevokeError(err)
	}
	inv, err := body.Invite.decode(op)
	if err != nil {
		return OperatorInviteRevocation{}, err
	}
	if inv.InviteID != inviteID || inv.State != "revoked" {
		return OperatorInviteRevocation{}, newError(KindServer, op,
			"the bus answered a revocation with a different invite or a state other than revoked",
			"check the bus URL points at an agent-bus server")
	}
	return OperatorInviteRevocation{Invite: inv, AlreadyRevoked: body.AlreadyRevoked}, nil
}

// annotateInviteRevokeError rewrites the refusals the revoke route answers on
// its merits. A 404 carrying ErrorCodeInviteUnknown is the bus saying "no such
// invite", not "no such route", so it is KindRejected rather than the
// KindVersionSkew operatorStatusError gives every other operator 404.
func annotateInviteRevokeError(err error) error {
	var e *Error
	if !errors.As(err, &e) {
		return err
	}
	switch e.Code {
	case ErrorCodeInviteUnknown:
		if e.Status == http.StatusNotFound {
			e.Kind = KindRejected
			e.Message = "the bus has no invite with that id (never minted on this bus, or past its retention window)"
			e.Remedy = "check the id against `agent-bus operator invite list`"
		}
	case ErrorCodeInviteAlreadyRedeemed:
		if e.Status != http.StatusConflict {
			break
		}
		e.Kind = KindRejected
		e.Message = "the invite was already redeemed; revoking it would not reach the agent it enrolled, so nothing was changed"
		e.Remedy = "that agent keeps its access; removing an enrolled agent is a separate operation"
	case ErrorCodeInviteBusy:
		if e.Status != http.StatusConflict {
			break
		}
		e.Kind = KindRejected
		e.Message = "a redemption or revocation of this invite is in progress"
		e.Remedy = "retry in a moment, then check its state with `agent-bus operator invite list`"
	}
	return e
}

func validRevokeReason(s string) bool {
	if s == "" || len(s) > MaxInviteRevokeReasonLen || !utf8.ValidString(s) {
		return false
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f || (c >= 0x80 && c < 0xa0) {
			return false
		}
	}
	return true
}

// decode converts the wire view, refusing a malformed id, state or timestamp.
func (w operatorInviteWire) decode(op string) (OperatorInvite, error) {
	bad := func(what string) (OperatorInvite, error) {
		return OperatorInvite{}, newError(KindServer, op,
			"the bus returned an invite with "+what,
			"check the bus URL points at an agent-bus server")
	}
	if !inviteIDShape.MatchString(w.InviteID) {
		return bad("a malformed invite id")
	}
	switch w.State {
	case "open", "redeemed", "revoked":
	default:
		return bad("an unknown state")
	}
	inv := OperatorInvite{
		InviteID: w.InviteID, BusID: w.BusID, Label: w.Label, State: w.State, Expired: w.Expired,
		MintedBy: w.MintedBy, RedeemedBy: w.RedeemedBy, RevokedReason: w.RevokedReason,
	}
	var err error
	if inv.CreatedAt, err = time.Parse(time.RFC3339Nano, w.CreatedAt); err != nil {
		return bad("an unparseable created_at")
	}
	if inv.ExpiresAt, err = time.Parse(time.RFC3339Nano, w.ExpiresAt); err != nil {
		return bad("an unparseable expires_at")
	}
	if w.RedeemedAt != "" {
		if inv.RedeemedAt, err = time.Parse(time.RFC3339Nano, w.RedeemedAt); err != nil {
			return bad("an unparseable redeemed_at")
		}
	}
	if w.RevokedAt != "" {
		if inv.RevokedAt, err = time.Parse(time.RFC3339Nano, w.RevokedAt); err != nil {
			return bad("an unparseable revoked_at")
		}
	}
	return inv, nil
}
