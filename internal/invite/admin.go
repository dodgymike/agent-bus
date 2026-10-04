package invite

import (
	"errors"
	"sort"
)

// The ONLINE OPERATOR read and revoke paths (INVMINT-5): what the running bus's
// GET /v1/operator/invites and POST /v1/operator/invites/revoke call.

// ErrReasonRequired is returned by RevokeOnline for an empty reason. An online
// revocation is an operator decision recorded against a live credential; the
// reason is what makes it explainable later (invariant 6: the record says
// what happened, the bus log line says who).
var ErrReasonRequired = errors.New("invite: an online revocation requires a reason")

// RevokeOnline is Revoke for the online operator route.
//
// It requires a reason. It records NO revoker on the durable record (see
// Record.RevokedReason for why a new field there would fail open on
// rollback); the route logs the authenticated operator instead.
//
// alreadyRevoked reports that the invite was revoked BEFORE this call: the
// returned record is the ORIGINAL revocation (its time and reason), nothing
// was written, and the call is a legitimate retry (invariant 10). A retry
// carrying a different reason gets the same answer; the requested end state,
// revoked, already holds, and the response shows the original reason rather
// than pretending the new one was recorded.
//
// The other outcomes are Revoke's: ErrUnknownInvite, ErrAlreadyRedeemed
// (DECISIONS.md E5: never reaches the enrolled agent), ErrRedemptionInFlight,
// ErrNotDurable, or a durable-write error. On a nil error the revocation is on
// stable storage (invariant 4).
func (s *Store) RevokeOnline(id, reason string) (rec Record, alreadyRevoked bool, err error) {
	if reason == "" {
		return Record{}, false, ErrReasonRequired
	}
	return s.revoke(id, reason)
}

// List returns every retained invite record, after a sweep, sorted by
// CreatedAt and then ID. Every element is a deep copy.
//
// It is the OPERATOR listing (INVMINT-5) and, like Lookup, it is not a
// redemption path: the records carry SecretDigest and the mint/redeem
// idempotency digests, and the caller that puts them on a wire must drop those
// fields. internal/httpapi's operator list view does.
//
// The table is bounded at MaxInvites, so the copy is bounded too.
func (s *Store) List() []Record {
	s.mu.Lock()
	s.sweepLocked(s.now())
	out := make([]Record, 0, len(s.invites))
	for _, r := range s.invites {
		out = append(out, copyRecord(r))
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out
}
