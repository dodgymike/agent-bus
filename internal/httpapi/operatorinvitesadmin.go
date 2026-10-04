package httpapi

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dodgymike/agent-bus/internal/invite"
)

// The online invite LIST and REVOKE routes (INVMINT-5). Both are ACTION class
// on the operator plane: a bearer operator token AND the client certificate it
// is bound to (operatormount.go). An agent credential never reaches them.
//
// # WHAT THEY DISCLOSE, AND TO WHOM
//
// The audience is an authenticated OPERATOR of this bus, not the party that
// redeems an invite. So the operator's own notes (label, revoke reason) and
// each invite's state are returned. Nothing secret is: the plaintext invite
// secret does not exist on the bus (only its digest), and the digest, the
// mint/redeem idempotency digests, the redeem key, the stored redemption
// result and the bound certificate digest are deliberately NOT on the wire
// (OperatorInviteView has no field for them).
//
// # WHY REVOKE OUTCOMES ARE DISTINCT HERE
//
// Enrolment collapses every invite refusal into one "invite not accepted"
// (INVITE-HARDEN), because its caller is ANONYMOUS and must not learn whether
// an id is unknown, spent, revoked or expired. This surface's caller is an
// authenticated operator who can already LIST every invite and its state, so
// telling it "unknown" from "already redeemed" discloses nothing the list does
// not, and an operator who is revoking a leaked invite needs to know which one
// happened.
//
// # WHY AN ONLINE LIST NEEDS NO DIRECTORY LOCK
//
// The offline `agent-bus peer list` takes the data-directory lock although it
// writes nothing, because a read racing another process's append can see a
// half-written tail record. These routes are served by the process that OWNS
// the log, from its in-memory table, which holds only records whose durable
// write completed; nothing here reads the log file.
const (
	// RouteOperatorInvites lists retained invites (GET).
	RouteOperatorInvites = "/v1/operator/invites"

	// RouteOperatorInviteRevoke revokes one unredeemed invite (POST).
	RouteOperatorInviteRevoke = "/v1/operator/invites/revoke"
)

// List paging. A page of OperatorInviteListMaxLimit views stays well under the
// client's 1 MiB response read limit at the worst-case view size (label and
// reason each 128 bytes JSON-escaped at up to 6 bytes per byte, plus ids,
// timestamps and operator ids: about 2.2 KiB), so the whole table
// (invite.MaxInvites) is reachable in pages and never in one oversized body.
const (
	OperatorInviteListDefaultLimit = 100
	OperatorInviteListMaxLimit     = 200
)

// MaxOperatorInviteRevokeRequestBytes bounds the revoke body: a 64-byte id and
// a 128-byte reason, JSON-escaped at worst 6 bytes per byte, plus the field
// names, is under 1.3 KiB.
const MaxOperatorInviteRevokeRequestBytes = 4 << 10

// Stable ErrorResponse.Code values for the revoke route (CONTRACTS-HTTP.md).
// Never renamed, never reused.
const (
	// CodeInviteUnknown: no retained invite has this id (never minted, or
	// dropped after its retention window).
	CodeInviteUnknown = "invite_unknown"

	// CodeInviteAlreadyRedeemed: the invite was redeemed; revoking it would
	// not reach the enrolled agent (DECISIONS.md E5), so it is refused.
	CodeInviteAlreadyRedeemed = "invite_already_redeemed"

	// CodeInviteBusy: a redemption or another revocation of this invite is in
	// flight. Retry.
	CodeInviteBusy = "invite_busy"
)

// OperatorInviteView is one invite as the operator surface shows it.
//
// IT HAS NO FIELD FOR ANY SECRET OR DIGEST, and must not gain one.
// TestInviteAdminRevokeAndListViewFieldSetIsPinned pins the field set.
type OperatorInviteView struct {
	InviteID  string `json:"invite_id"`
	BusID     string `json:"bus_id"`
	Label     string `json:"label,omitempty"`
	CreatedAt string `json:"created_at"`
	ExpiresAt string `json:"expires_at"`

	// State is "open", "redeemed" or "revoked". Expired is set for an open
	// invite whose expires_at has passed (expiry is not a stored state).
	State   string `json:"state"`
	Expired bool   `json:"expired,omitempty"`

	// MintedBy is the operator that minted it online; empty for an offline
	// mint.
	MintedBy string `json:"minted_by,omitempty"`

	RedeemedAt string `json:"redeemed_at,omitempty"`
	RedeemedBy string `json:"redeemed_by,omitempty"`

	RevokedAt     string `json:"revoked_at,omitempty"`
	RevokedReason string `json:"revoked_reason,omitempty"`
}

// OperatorInviteListResponse is GET /v1/operator/invites' body.
type OperatorInviteListResponse struct {
	Invites []OperatorInviteView `json:"invites"`
	// NextCursor is set when more invites follow; pass it back as ?after=.
	// It is opaque.
	NextCursor string `json:"next_cursor,omitempty"`
}

// OperatorInviteRevokeRequest is POST /v1/operator/invites/revoke's body.
// The revoker is the authenticated operator, never a body field.
type OperatorInviteRevokeRequest struct {
	InviteID string `json:"invite_id"`
	Reason   string `json:"reason"`
}

// OperatorInviteRevokeResponse is the 200 body. AlreadyRevoked marks a retry:
// Invite is the ORIGINAL revocation and nothing was written.
type OperatorInviteRevokeResponse struct {
	Invite         OperatorInviteView `json:"invite"`
	AlreadyRevoked bool               `json:"already_revoked"`
}

// Fixed refusal bodies. None quotes the request.
const (
	inviteListBadQuery   = "the only query parameters are limit (1-200) and after (a next_cursor from a previous page), each at most once"
	inviteRevokeBadID    = "invite_id must be an invite id of the form inv-<base32>"
	inviteRevokeBadWhy   = "reason is required: 1-128 bytes of UTF-8 with no control characters"
	inviteRevokeUnknown  = "no such invite on this bus (never minted here, or past its retention window)"
	inviteRevokeRedeemed = "the invite was already redeemed; revoking it would not reach the agent it enrolled, so nothing was changed (remove that agent instead)"
	inviteRevokeBusy     = "a redemption or revocation of this invite is in progress; retry"
)

// mountOperatorInviteAdmin registers the list and revoke routes when the
// server has an operator service and an invite store. Unlike the mint route it
// does not need the bus certificate fingerprint: nothing it returns is pinned.
func (s *Server) mountOperatorInviteAdmin(mux *http.ServeMux) {
	if s.operators == nil || s.invites == nil {
		return
	}
	s.mountOperatorRoute(mux, RouteOperatorInvites, operatorRouteAction, s.handleOperatorInviteList)
	s.mountOperatorRoute(mux, RouteOperatorInviteRevoke, operatorRouteAction, s.handleOperatorInviteRevoke)
}

// inviteView renders a record for the operator. It copies named fields only,
// so a field added to invite.Record does not reach the wire by default.
func inviteView(rec invite.Record, now time.Time) OperatorInviteView {
	v := OperatorInviteView{
		InviteID:  rec.ID,
		BusID:     rec.BusID,
		Label:     rec.Label,
		CreatedAt: formatInstant(rec.CreatedAt),
		ExpiresAt: formatInstant(rec.ExpiresAt),
		State:     rec.State.String(),
		MintedBy:  rec.MintedBy,
	}
	switch rec.State {
	case invite.StateOpen:
		v.Expired = rec.Expired(now)
	case invite.StateRedeemed:
		v.RedeemedAt = formatInstant(rec.RedeemedAt)
		v.RedeemedBy = rec.RedeemedBy
	case invite.StateRevoked:
		v.RevokedAt = formatInstant(rec.RevokedAt)
		v.RevokedReason = rec.RevokedReason
	}
	return v
}

// inviteCursor renders the position after rec. Opaque to clients.
func inviteCursor(rec invite.Record) string {
	return strconv.FormatInt(rec.CreatedAt.UnixNano(), 10) + "." + rec.ID
}

// parseInviteCursor is inviteCursor's inverse; ok is false for anything this
// server could not have produced.
func parseInviteCursor(c string) (createdNanos int64, id string, ok bool) {
	i := strings.IndexByte(c, '.')
	if i <= 0 {
		return 0, "", false
	}
	n, err := strconv.ParseInt(c[:i], 10, 64)
	if err != nil || n < 0 {
		return 0, "", false
	}
	id = c[i+1:]
	if invite.ValidateInviteID(id) != nil {
		return 0, "", false
	}
	return n, id, true
}

// handleOperatorInviteList serves GET /v1/operator/invites.
func (s *Server) handleOperatorInviteList(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireGET(w, r) {
		return
	}
	if _, ok := OperatorPrincipalFromContext(r.Context()); !ok {
		// Unreachable: the operator arm attaches a principal or refuses.
		s.log.Error("operator invite list reached its handler without an operator principal",
			"request_id", RequestIDFromContext(r.Context()))
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	limit := OperatorInviteListDefaultLimit
	var (
		afterSet    bool
		afterNanos  int64
		afterID     string
		badQuery    bool
		q           = r.URL.Query()
		queryFields = 0
	)
	for k, vs := range q {
		queryFields++
		if len(vs) != 1 {
			badQuery = true
			break
		}
		switch k {
		case "limit":
			n, err := strconv.Atoi(vs[0])
			if err != nil || n < 1 || n > OperatorInviteListMaxLimit {
				badQuery = true
			}
			limit = n
		case "after":
			afterNanos, afterID, afterSet = parseInviteCursor(vs[0])
			if !afterSet {
				badQuery = true
			}
		default:
			badQuery = true
		}
	}
	if badQuery || queryFields > 2 {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: inviteListBadQuery})
		return
	}

	all := s.invites.List()
	start := 0
	if afterSet {
		// The first record strictly after the cursor in (created_at, id)
		// order. The cursor's own record may have been swept since; position
		// is by key, not by presence.
		for start < len(all) {
			n := all[start].CreatedAt.UnixNano()
			if n > afterNanos || (n == afterNanos && all[start].ID > afterID) {
				break
			}
			start++
		}
	}
	end := start + limit
	if end > len(all) {
		end = len(all)
	}
	now := s.now()
	resp := OperatorInviteListResponse{Invites: make([]OperatorInviteView, 0, end-start)}
	for _, rec := range all[start:end] {
		resp.Invites = append(resp.Invites, inviteView(rec, now))
	}
	if end < len(all) && end > start {
		resp.NextCursor = inviteCursor(all[end-1])
	}
	s.writeJSON(w, r, http.StatusOK, resp)
}

// handleOperatorInviteRevoke serves POST /v1/operator/invites/revoke.
//
// Durability: invite.Store.RevokeOnline returns only after the revocation is
// prepared, committed and fsynced (invariant 4); the 200 is never written for
// a revocation the bus could lose.
func (s *Server) handleOperatorInviteRevoke(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requirePOST(w, r) {
		return
	}
	p, ok := OperatorPrincipalFromContext(r.Context())
	if !ok {
		// Unreachable: the operator arm attaches a principal or refuses.
		s.log.Error("operator invite revoke reached its handler without an operator principal",
			"request_id", RequestIDFromContext(r.Context()))
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, operatorRefusal)
		return
	}

	var body OperatorInviteRevokeRequest
	if !s.decodeJSONRequest(w, r, &body, MaxOperatorInviteRevokeRequestBytes) {
		return
	}
	if invite.ValidateInviteID(body.InviteID) != nil {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: inviteRevokeBadID})
		return
	}
	// The same rule as a label (validInviteLabel): bounded, valid UTF-8, no
	// control characters. MaxReasonLen and MaxLabelLen are both 128.
	if body.Reason == "" || len(body.Reason) > invite.MaxReasonLen || !validInviteLabel(body.Reason) {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: inviteRevokeBadWhy})
		return
	}

	logKV := []interface{}{
		"request_id", RequestIDFromContext(r.Context()),
		"operator_id", p.OperatorID,
		"invite_id", body.InviteID,
	}
	rec, already, err := s.invites.RevokeOnline(body.InviteID, body.Reason)
	if err != nil {
		logKV = append(logKV, "err", err)
		switch {
		case errors.Is(err, invite.ErrUnknownInvite):
			s.log.Info("online invite revoke refused: unknown invite", logKV...)
			s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: inviteRevokeUnknown, Code: CodeInviteUnknown})
		case errors.Is(err, invite.ErrAlreadyRedeemed):
			s.log.Warn("online invite revoke refused: the invite was already redeemed and revocation does not reach the enrolled agent (DECISIONS.md E5)", logKV...)
			s.writeJSON(w, r, http.StatusConflict, ErrorResponse{Error: inviteRevokeRedeemed, Code: CodeInviteAlreadyRedeemed})
		case errors.Is(err, invite.ErrRedemptionInFlight):
			w.Header().Set("Retry-After", "1")
			s.log.Info("online invite revoke refused: a transition of this invite is in flight", logKV...)
			s.writeJSON(w, r, http.StatusConflict, ErrorResponse{Error: inviteRevokeBusy, Code: CodeInviteBusy})
		default:
			// Includes a failed durable write: nothing was acknowledged.
			s.log.Error("online invite revoke failed", logKV...)
			s.writeJSON(w, r, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		}
		return
	}
	// This log line is THE attribution of an online revocation: the durable
	// record deliberately carries no revoker (invite.Record.RevokedReason).
	s.log.Info("online invite revoke", append(logKV, "already_revoked", already)...)
	s.writeJSON(w, r, http.StatusOK, OperatorInviteRevokeResponse{Invite: inviteView(rec, s.now()), AlreadyRevoked: already})
}
