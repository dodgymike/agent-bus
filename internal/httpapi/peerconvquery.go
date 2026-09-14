package httpapi

import "github.com/dodgymike/agent-bus/internal/relay"

// PeerConversationMembersResolver builds the relay.ConversationMembersResolver
// the peer conversation-membership query route (CONV-XBUS-QUERYROUTE) resolves
// through, reusing the ORIGIN bus's EXISTING local membership logic rather than
// reinventing it.
//
// It closes over the SAME ConversationLookup the local conversation send and
// mint routes use (Options.ConversationLookup, satisfied by
// *store.ConversationStore), so the member set a peer is told is byte-for-byte the
// set a local sender is told — one resolver, no second answer that could drift
// (invariant 1: the server is authoritative on membership).
//
// # IT IMPLEMENTS THE EXPOSURE POLICY, NOT A MEMBERSHIP GATE
//
// CONV-XBUS-POLICY (DECISIONS.md 2026-09-14, EXPOSE_TO_ANY_TRUSTED_PEER) rules
// that the origin answers ANY cert-bound trusted peer. So this resolver does NOT
// take the asking peer's id and does NOT check membership of the caller — the
// only gate is that the caller reached the route behind RequirePeerPrincipal,
// which the mount enforces. This is deliberately UNLIKE the local send route's
// resolveConversationMembers, which answers 404 to a non-member: that leak-less
// 404 protects LOCAL agents from probing conversation ids, whereas a peer bus is
// a party the operator deliberately federated with.
//
// # authoritative == found
//
// A conversation this bus did not mint has no local record here. found == false
// then means "not the origin", which the route turns into the distinct
// not-authoritative answer; chain-forwarding toward the origin is a separate task
// (CONV-XBUS-CHAINFWD). A found record always yields a non-empty member set
// (creator plus recipients), so members is never empty on the authoritative path.
func PeerConversationMembersResolver(lookup ConversationLookup) relay.ConversationMembersResolver {
	return func(conversationID string) (members []string, authoritative bool, err error) {
		rec, found := lookup.Get(conversationID)
		if !found {
			// Not the origin of this conversation. members is ignored; the route
			// answers not-authoritative. No error: a missing local record is a
			// routine, expected outcome, not a failure.
			return nil, false, nil
		}
		// conversationMembers is the SAME creator-first, de-duplicated member set
		// the local mint and send resolve to (conversationsend.go). Reusing it is
		// what keeps the cross-bus answer identical to the local one.
		return conversationMembers(rec), true, nil
	}
}
