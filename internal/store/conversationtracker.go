package store

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
)

// ConversationTracker is the bounded, per-authenticated-peer table of
// conversation ids this bus has been asked to TRACK because a peer relayed a
// message referencing them (CONV-TRACK-ON-RECEIPT), together with the security
// bound that makes that tracking safe (CONV-PEERQUOTA).
//
// # WHY THIS EXISTS AND WHY THE BOUND IS THE POINT
//
// Tracking a conversation on first receipt is an UNBOUNDED, PEER-TRIGGERED
// STATE-CREATION PRIMITIVE: a peer asserts N distinct conversation ids and this
// bus would create N tracking records. This repo forged EXACTLY that attack
// end-to-end on 2026-08-15 (RELAY-FU-IDEM-METER-BY-PEER, 8774f265): 32,766
// records from ONE authenticated peer certificate, each asserting a DISTINCT
// key, all accepted, zero refused — poisoning a fair-share denominator and
// locking out honest agents. So this type does not merely track: it BOUNDS the
// number of DISTINCT conversation ids one AUTHENTICATED PEER can cause to be
// tracked, and refuses loudly past the bound.
//
// # THE LOAD-BEARING DISTINCTION (carried verbatim from 8774f265)
//
// The quota bounds ENTRIES; the attack's currency is DISTINCT KEYS. A per-peer
// MESSAGE-rate limit, a per-peer BYTE limit or a global conversation cap DO NOT
// SOLVE THIS. The bound here is on DISTINCT CONVERSATION IDS ATTRIBUTABLE TO ONE
// AUTHENTICATED PEER, metered by the AUTHENTICATED PEER IDENTITY (the peer's TLS
// client-certificate principal, a bus id — invariant 3), NEVER by any
// peer-ASSERTED field: asserting the field is the attack.
//
// # WHY IT KEYS ON THE PEER PRINCIPAL AND NOTHING ELSE
//
// The peer principal is supplied by the CALLER, which must derive it from
// RequirePeerPrincipal's certificate resolution (httpapi.PeerPrincipal.BusID) —
// the ONE unspoofable identity on a relay ingress. The conversation id, the
// origin bus and the sender in a relayed envelope are all peer-asserted input
// (invariant 1: input to validate, never an assignment to trust), so none of
// them may be the meter key. This mirrors the per-peer admission primitive
// peerAdmission (cmd/agent-bus/relaywiring.go, RELAY-22), whose
// buckets map[string]*peerBucket is likewise keyed on the cert-resolved peer
// principal and bounded per peer (maxConcurrentRelayIngestsPerPeer); this is its
// distinct-KEYS twin — a per-peer map keyed on the authenticated principal, not
// a second parallel meter, and deliberately the same shape so a reader who has
// understood one understands both.
//
// # FAIR SHARE, NOT JUST A GLOBAL CAP (the property 8774f265 lost)
//
// Each peer is bounded INDEPENDENTLY at MaxTrackedConversationsPerPeer, and the
// global ceiling MaxTrackedConversations equals that per-peer bound times the
// federation peer cap (maxTrackingPeers). So up to that many distinct peers each
// get their FULL per-peer share without competing for a shared pool: an
// adversarial peer sitting at its own cap cannot consume an honest peer's share,
// and the global ceiling is only reachable when EVERY peer is already at its own
// cap. A single peer therefore cannot exhaust the table and lock others out.
//
// # REFUSE, NEVER DISCONNECT; EVICT NOTHING
//
// Over-quota is REFUSED and LOGGED LOUDLY AND SPECIFICALLY (invariant 6: silent
// discard is the defect) and returns ErrConversationTrackingPeerQuota. It does
// NOT disconnect — invariant 10's two questions both answer the wrong way for a
// disconnect: a merely BUGGY peer reaches this line trivially, and a relay link
// MULTIPLEXES AN ENTIRE PEER ROSTER, so dropping it would punish every agent
// behind that peer. And it EVICTS NOTHING: dropping a live tracking record to
// admit a new one would be silent loss of a conversation a local client may be
// mid-conversation in, not a bound. Bounded eviction/retention of honest,
// finished conversations is CONV-LIFECYCLE's job; until it lands this table
// fails closed, exactly as ConversationStore does for MaxConversations.
type ConversationTracker struct {
	// mu guards tracked and perPeer. Both are read and written under it; there is
	// no durable write on this path, so unlike ConversationStore the lock is
	// simply held for the whole of each mutation.
	mu sync.Mutex

	// localBusID is THIS bus's own id. It is what the collision guard measures a
	// peer-asserted conversation id's bus half against: a peer must not be able to
	// assert (or impersonate) a conversation id in OUR namespace (invariant 1).
	localBusID string

	maxPerPeer int
	maxTotal   int

	// tracked maps a fully-qualified conversation id to the peer that FIRST caused
	// it to be tracked. First-writer-wins: a second peer referencing the same id
	// does not re-attribute it and does not consume a second peer's quota, so the
	// record's attribution is stable and one peer cannot inflate another's count.
	tracked map[string]trackedConversation

	// perPeer counts the DISTINCT conversation ids currently attributed to each
	// authenticated peer principal. It is the quota denominator, and it is keyed on
	// the peer principal exactly because that is the one field a peer cannot forge.
	perPeer map[string]int

	log *logging.Logger
	now func() time.Time

	quotaRefusals     uint64
	collisionRefusals uint64
	globalRefusals    uint64
}

// trackedConversation is one tracking record: which authenticated peer first
// caused this conversation to be tracked, and when. It is METADATA ONLY
// (invariant 6): no message body, no membership — the id and its provenance.
type trackedConversation struct {
	// Peer is the AUTHENTICATED peer principal (a bus id) that first referenced
	// this conversation. It is the quota-attribution key, never a peer-asserted
	// field.
	Peer string

	// FirstSeen is this bus's own clock at first receipt — provenance, and the
	// anchor a future CONV-LIFECYCLE retention sweep would age against.
	FirstSeen time.Time
}

// maxTrackingPeers is the number of distinct authenticated peers the fair-share
// arithmetic budgets a full per-peer share for. It is the federation peer cap
// (internal/relay.MaxPeers = 64); it is restated as a local constant rather than
// imported so this package takes no dependency on internal/relay (which imports
// store-shaped seams, not the reverse). If relay.MaxPeers changes, this comment
// is the pointer to update both.
const maxTrackingPeers = 64

// MaxTrackedConversationsPerPeer is the hard bound on DISTINCT tracked
// conversation ids attributable to ONE authenticated peer (CONV-PEERQUOTA). It
// is MaxConversations / maxTrackingPeers = 65536 / 64 = 1024: a peer may cause up
// to this many distinct conversations to be tracked before its next distinct id
// is refused. It is derived from, and stays proportional to, the same
// MaxConversations ceiling the locally-created table uses, so the two bounds move
// together if that ceiling is ever retuned.
const MaxTrackedConversationsPerPeer = MaxConversations / maxTrackingPeers

// MaxTrackedConversations is the global ceiling on tracking records. It equals
// MaxTrackedConversationsPerPeer * maxTrackingPeers = MaxConversations, so the
// sum of every peer's full per-peer share exactly fills it: the global ceiling
// is reached ONLY when every one of maxTrackingPeers peers is already at its own
// per-peer cap, which is what makes the per-peer bound — not the global one — the
// operative fair-share guarantee. It bounds this table's memory independently of
// how many distinct ids any number of peers assert.
const MaxTrackedConversations = MaxTrackedConversationsPerPeer * maxTrackingPeers

// ErrConversationTrackingPeerQuota is the per-authenticated-peer refusal: the
// peer already has MaxTrackedConversationsPerPeer distinct conversations tracked
// and this id is a new one. It is fail-closed and evicts nothing, and the caller
// must NOT disconnect on it (invariant 10) — a relay link carries a whole
// roster's traffic and a buggy peer reaches this line trivially.
var ErrConversationTrackingPeerQuota = errors.New("store: authenticated peer is at its distinct-conversation tracking quota")

// ErrConversationTrackingCapacity is the GLOBAL ceiling refusal. It is reachable
// only when every budgeted peer is already at its per-peer cap; it is fail-closed
// and evicts nothing, the same posture ErrConversationCapacity takes.
var ErrConversationTrackingCapacity = errors.New("store: the conversation tracking table is at its hard entry cap")

// ErrConversationTrackingCollision is the invariant-1 refusal: a peer asserted a
// conversation id whose bus half names THIS bus. A conversation id is minted
// under OUR rules in OUR namespace; a peer's assertion is evidence, not
// authority, and it may never name or impersonate a locally-minted id. The
// locally-created ConversationStore is the sole authority on our own namespace,
// so a tracked record is never allowed to collide with it.
var ErrConversationTrackingCollision = errors.New("store: peer asserted a conversation id in this bus's own namespace; a peer may not track or impersonate a locally-minted conversation id")

// ConversationTrackerOptions configures NewConversationTracker.
type ConversationTrackerOptions struct {
	// LocalBusID is this bus's server-minted id (invariant 1). It is validated at
	// construction and is what the collision guard compares a peer-asserted
	// conversation id's bus half against.
	LocalBusID string

	// MaxPerPeer overrides MaxTrackedConversationsPerPeer. Zero means the default;
	// a negative value is a construction error. It exists so a test can drive the
	// bound without asserting a thousand ids.
	MaxPerPeer int

	// MaxTotal overrides MaxTrackedConversations. Zero means the default; a
	// negative value is a construction error. It must be >= MaxPerPeer, or one
	// peer alone could reach the global ceiling and the fair-share guarantee would
	// not hold.
	MaxTotal int

	// Logger receives every refusal loudly (invariant 6). nil uses a LevelWarn
	// logger on os.Stderr rather than a discarding one: a silent quota refusal is
	// exactly the invariant-6 defect, so it must never be lost to a nil logger.
	Logger *logging.Logger

	// Now supplies the first-seen clock, overridable for tests. nil means
	// time.Now.
	Now func() time.Time
}

// NewConversationTracker builds an empty tracker.
func NewConversationTracker(o ConversationTrackerOptions) (*ConversationTracker, error) {
	if err := ids.ValidateBusID(o.LocalBusID); err != nil {
		return nil, fmt.Errorf("store: conversation tracker bus id: %w", err)
	}
	if o.MaxPerPeer < 0 {
		return nil, fmt.Errorf("store: conversation tracker MaxPerPeer is %d; it must be zero (meaning %d) or positive", o.MaxPerPeer, MaxTrackedConversationsPerPeer)
	}
	if o.MaxTotal < 0 {
		return nil, fmt.Errorf("store: conversation tracker MaxTotal is %d; it must be zero (meaning %d) or positive", o.MaxTotal, MaxTrackedConversations)
	}
	maxPerPeer := o.MaxPerPeer
	if maxPerPeer == 0 {
		maxPerPeer = MaxTrackedConversationsPerPeer
	}
	maxTotal := o.MaxTotal
	if maxTotal == 0 {
		maxTotal = MaxTrackedConversations
	}
	if maxTotal < maxPerPeer {
		return nil, fmt.Errorf("store: conversation tracker MaxTotal (%d) is below MaxPerPeer (%d); one peer alone could reach the global ceiling and the per-peer fair-share guarantee would not hold", maxTotal, maxPerPeer)
	}
	log := o.Logger
	if log == nil {
		log = logging.New(os.Stderr, logging.LevelWarn)
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	return &ConversationTracker{
		localBusID: o.LocalBusID,
		maxPerPeer: maxPerPeer,
		maxTotal:   maxTotal,
		tracked:    make(map[string]trackedConversation),
		perPeer:    make(map[string]int),
		log:        log,
		now:        now,
	}, nil
}

// Track records that conversationID should be tracked because peerPrincipal
// referenced it, and reports whether a NEW record was created.
//
// peerPrincipal MUST be the AUTHENTICATED peer principal — the bus id
// RequirePeerPrincipal resolved from the client certificate
// (httpapi.PeerPrincipal.BusID) — and NEVER a peer-asserted frame field such as
// the origin bus or the sender. Metering on anything a peer asserts is the
// attack, so this is validated as a bus id and refused if it is not one.
//
// The outcomes, none collapsed (invariant 10):
//   - the conversation is ALREADY tracked -> returns (false, nil): an idempotent
//     retry, no second record, no second quota consumed, attribution unchanged
//     (first-writer-wins). Does NOT disconnect.
//   - the id names OUR namespace -> ErrConversationTrackingCollision (invariant
//     1). Creates nothing.
//   - the peer is at its per-peer quota (or the global ceiling), and this id is
//     NEW -> returns ErrConversationTrackingPeerQuota (or
//     ErrConversationTrackingCapacity), logged loudly. Creates nothing, evicts
//     nothing. Does NOT disconnect.
//   - otherwise -> records it and returns (true, nil).
func (t *ConversationTracker) Track(peerPrincipal, conversationID string) (bool, error) {
	// The meter key is the authenticated peer principal, a bus id. A caller that
	// passes anything else — a fully-qualified agent id, a sender, an empty string
	// — is a wiring bug, and metering on it would defeat the whole control, so it
	// is refused rather than silently keyed.
	if err := ids.ValidateBusID(peerPrincipal); err != nil {
		return false, fmt.Errorf("store: conversation tracking peer principal must be the authenticated peer's bus id (invariant 3), never a peer-asserted field: %w", err)
	}
	// The conversation id is untrusted peer input: validate its shape before it is
	// used as a map key or attributed to a peer (invariant 1).
	if err := validateConversationID(conversationID); err != nil {
		return false, err
	}
	// COLLISION GUARD (invariant 1). The bus half is separated by the first '.'
	// exactly as validateConversationID does, and a peer-asserted id whose bus half
	// case-folds to ours is refused: a peer may not track or impersonate a
	// conversation minted in our own namespace. The fold is case-insensitive
	// because a confusable spelling of our bus id is still a claim on our
	// namespace, matching relay.Acceptor's EqualFold treatment of its own bus id.
	busHalf, _, _ := strings.Cut(conversationID, ".")
	if strings.EqualFold(busHalf, t.localBusID) {
		t.mu.Lock()
		t.collisionRefusals++
		refusals := t.collisionRefusals
		t.mu.Unlock()
		t.log.Error("REFUSING to track a conversation: a peer asserted an id in THIS bus's own namespace. A conversation id is minted under our rules in our namespace; a peer's assertion is evidence, not authority, and may not name or impersonate a locally-minted id (invariant 1). Nothing is tracked",
			"local_bus", t.localBusID,
			"peer", peerPrincipal,
			"conversation_id", conversationID,
			"collision_refusals", refusals,
		)
		return false, fmt.Errorf("%w: %s", ErrConversationTrackingCollision, conversationID)
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	if _, ok := t.tracked[conversationID]; ok {
		// Already tracked: an idempotent retry. No second record, no second quota
		// consumed, and the ORIGINAL attribution stands (first-writer-wins) so a
		// later peer cannot re-key another peer's record or inflate its own count.
		// Not a disconnect (invariant 10): a duplicate reference is the normal
		// steady state of a cyclic federation.
		return false, nil
	}

	// The GLOBAL ceiling first: reachable only when every budgeted peer is at its
	// own cap, but checked so the table's memory is bounded regardless of how the
	// per-peer counts are distributed.
	if len(t.tracked) >= t.maxTotal {
		t.globalRefusals++
		refusals := t.globalRefusals
		held := len(t.tracked)
		t.log.Error("REFUSING to track a new conversation: the tracking table is at its hard global entry cap and nothing is evicted to make room. Evicting a live tracking record would be silent loss of a conversation a local client may be mid-conversation in, not a bound (invariant 6). Bounded retention of finished conversations is CONV-LIFECYCLE's job",
			"local_bus", t.localBusID,
			"peer", peerPrincipal,
			"held", held,
			"limit", t.maxTotal,
			"global_tracking_refusals", refusals,
		)
		return false, fmt.Errorf("%w: %d tracked against a limit of %d; nothing is tracked and nothing is evicted", ErrConversationTrackingCapacity, held, t.maxTotal)
	}

	// THE PER-PEER DISTINCT-KEYS BOUND — the operative fair-share guarantee
	// (CONV-PEERQUOTA). This peer already holds its full share of DISTINCT
	// conversation ids, so its NEXT distinct id is refused while every other peer's
	// share is untouched. This is the exact dimension 8774f265 left unbounded.
	if t.perPeer[peerPrincipal] >= t.maxPerPeer {
		t.quotaRefusals++
		refusals := t.quotaRefusals
		held := t.perPeer[peerPrincipal]
		t.log.Warn("REFUSING to track a new conversation for this peer and NOTHING was tracked: the AUTHENTICATED peer is at its per-peer distinct-conversation tracking quota. This bounds DISTINCT KEYS per peer — the dimension the 8774f265 attack exhausted — and it isolates ONE peer: its bus-mates and every OTHER peer keep their full share, and the transport is NOT dropped (invariant 10: a relay link is multi-principal). Nothing is evicted",
			"local_bus", t.localBusID,
			"peer", peerPrincipal,
			"peer_tracked", held,
			"per_peer_limit", t.maxPerPeer,
			"conversation_id", conversationID,
			"peer_quota_refusals", refusals,
		)
		return false, fmt.Errorf("%w: peer %s holds %d of %d distinct tracked conversations", ErrConversationTrackingPeerQuota, peerPrincipal, held, t.maxPerPeer)
	}

	t.tracked[conversationID] = trackedConversation{Peer: peerPrincipal, FirstSeen: t.now().UTC()}
	t.perPeer[peerPrincipal]++
	return true, nil
}

// IsTracked reports whether this bus is tracking conversationID. It is the
// discovery seam a local client uses to learn that a conversation received from a
// peer can be addressed by id (CONV-TRACK-ON-RECEIPT: "so its clients can be
// aware and send using the uuid").
func (t *ConversationTracker) IsTracked(conversationID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.tracked[conversationID]
	return ok
}

// TrackingPeer returns the authenticated peer principal that first caused
// conversationID to be tracked, and whether it is tracked at all.
func (t *ConversationTracker) TrackingPeer(conversationID string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	rec, ok := t.tracked[conversationID]
	if !ok {
		return "", false
	}
	return rec.Peer, true
}

// Len reports the total number of tracked conversations across all peers.
func (t *ConversationTracker) Len() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.tracked)
}

// CountForPeer reports how many distinct conversations are attributed to
// peerPrincipal — the quota numerator, exposed for tests and for an operator
// stats surface.
func (t *ConversationTracker) CountForPeer(peerPrincipal string) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.perPeer[peerPrincipal]
}

// TrackerStats is the observable state of one tracker, for an operator surface.
type TrackerStats struct {
	// Tracked is the total number of tracked conversations.
	Tracked int

	// PeerQuotaRefusals counts NEW-id refusals because the asserting peer was at
	// its per-peer quota. A rising count is one peer probing distinct ids,
	// isolated from the rest.
	PeerQuotaRefusals uint64

	// GlobalRefusals counts NEW-id refusals against the global ceiling.
	GlobalRefusals uint64

	// CollisionRefusals counts refusals of peer-asserted ids in this bus's own
	// namespace (invariant 1).
	CollisionRefusals uint64
}

// Stats reports this tracker's counters.
func (t *ConversationTracker) Stats() TrackerStats {
	t.mu.Lock()
	defer t.mu.Unlock()
	return TrackerStats{
		Tracked:           len(t.tracked),
		PeerQuotaRefusals: t.quotaRefusals,
		GlobalRefusals:    t.globalRefusals,
		CollisionRefusals: t.collisionRefusals,
	}
}
