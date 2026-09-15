package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
)

// THE PEER-FACING CONVERSATION-MEMBERSHIP QUERY ROUTE (CONV-XBUS-QUERYROUTE).
//
// This is step 1 of path A of cross-bus conversation-send: a peer bus that holds
// a message addressed to a conversation asks the ORIGIN bus (the one that minted
// the conversation and holds its durable ConversationRecord) "who are the
// members of this conversation?", so it can fan the message out to them.
//
// This file owns the wire frame, its version and the route that authenticates a
// query, meters it, and resolves membership through a callback the composition
// root supplies. It does NOT forward: a bus that is not the origin returns a
// distinct not-authoritative signal, and CHAIN-FORWARDING TOWARD THE ORIGIN IS A
// SEPARATE TASK (CONV-XBUS-CHAINFWD) — deliberately not implemented here.
//
// # THE EXPOSURE POLICY IS EXPOSE_TO_ANY_TRUSTED_PEER (CONV-XBUS-POLICY, RULED)
//
// DECISIONS.md (2026-09-14, "CONV-XBUS-POLICY") rules that the origin answers ANY
// authenticated, certificate-bound trusted peer — there is NO membership-based
// gate on the ASKER. The only gate is that the caller is a bound peer, which
// RequirePeerPrincipal already enforces by resolving the TLS client certificate
// to exactly one adjacent bus id. That the full member set is disclosed to any
// trusted peer is the ACCEPTED RESIDUAL of that ruling, not a defect: a peer we
// have deliberately peered with is trusted to route to a conversation's members,
// and the alternative (tracking which peers may see which conversations) buys
// little against a party the operator already admitted to the federation.
//
// # WHY THE HANDLER IS NOT AN http.Handler (mirrors AckHandler)
//
// It has ServeAuthenticated(w, r, peerBusID), and peerBusID MUST be the bus id
// RequirePeerPrincipal resolved from the TLS client certificate — supplied by the
// mount (internal/httpapi/peermount.go), NEVER read from the frame. The peer id
// is used only for the loud operator log line here (the policy does not gate on
// it), but sourcing an identity from a remote party's bytes is the mistake ack.go
// makes structural, and this route follows the same discipline: the frame has no
// bus-id field, so there is nothing to read even by mistake.

// PeerConversationMembersPath is the route this frame is POSTed to. It is a
// peer-surface path and, like the other four, it may be registered ONLY through
// internal/httpapi/peermount.go — internal/relay/guards_test.go enforces that,
// and peerRoutePathIdents there carries this constant's name for the same reason
// it carries the others.
const PeerConversationMembersPath = "/v1/peer/conversation/members"

// ---------------------------------------------------------------------------
// Versioning
// ---------------------------------------------------------------------------

// ConvQueryWireVersion is the wire-protocol version of the conversation-membership
// query frame below.
//
// IT SPENDS THE RESERVED `relay-convquery-version` = 1 AND RESERVES NOTHING. Value
// 1 was allocated through the Spec Server `relay-convquery-version` namespace on
// 2026-09-14. It is a SEPARATE reservation from the relay envelope's
// `relay-wire-version` because this is a distinct request/response frame with its
// own field lifecycle; the two are versioned independently. Nobody picks the next
// one by reading this line — bump it only against a fresh reservation.
const ConvQueryWireVersion = 1

// convQueryWireVersionAbsent is what a frame carrying NO protocol_version decodes
// to, because encoding/json leaves an absent int at its zero value and this frame
// has no way to tell "absent" from "explicitly 0" without a pointer. Nobody may
// transmit 0, so the only producer of a 0 is a frame written before the field
// existed; the two are treated identically.
const convQueryWireVersionAbsent = 0

// ErrUnsupportedConvQueryVersion reports a query frame whose declared
// wire-protocol version this bus does not implement. It is a 400, not a 503: a
// retry cannot change the verdict — the frame is well formed and we do not speak
// its format, and no amount of resending installs a new binary at either end.
var ErrUnsupportedConvQueryVersion = errors.New("relay: unsupported conversation-membership query wire-protocol version")

// ErrInvalidConvQuery reports a query frame that is malformed by its own bytes:
// unparseable JSON, an unknown field, or an empty or oversized conversation_id.
// It is a 400 and it leaks nothing — every one of these is decidable by the
// sender from its own bytes.
var ErrInvalidConvQuery = errors.New("relay: invalid conversation-membership query")

// ---------------------------------------------------------------------------
// The egress error taxonomy (CONV-XBUS-QUERYCLIENT)
// ---------------------------------------------------------------------------
//
// PeerConversationMembers and the ConversationMembersQuery seam above it map
// every failure onto exactly one of three outcomes, so the eventual caller (the
// mint, CONV-XBUS-MINT) can decide RETRY vs FORWARD vs GIVE-UP without parsing
// error strings:
//
//   - nil error + a member set — the queried peer IS the origin and answered.
//   - ErrConvQueryNotAuthoritative — the peer is NOT the origin (it answered 404
//     CodeNotAuthoritative). DISTINCT and FINAL: retrying this peer cannot make it
//     authoritative; the caller forwards toward the origin in a later task
//     (CONV-XBUS-CHAINFWD). Never collapsed into the transient sentinel.
//   - ErrConvQueryUnavailable — a TRANSIENT failure the caller may retry: the peer
//     was unreachable, the connection was refused, the deadline elapsed, or the
//     peer answered "not now" (5xx / 429 / 408). All of these collapse to this one
//     sentinel precisely so a retry policy has a single thing to test.
//
// Anything else — a 400/403/413, an unsupported-version 400, an oversized or
// unparseable response — is a PERMANENT failure returned as a *PeerRefusedError
// (or a plain wrapped error for a malformed body): a verdict on THIS request that
// resending cannot change, and NOT retryable. The split mirrors
// PeerRefusedError.Retriable(), which is decided from the HTTP STATUS alone.

// ErrConvQueryUnavailable is the ONE retryable sentinel a membership query
// collapses every transient failure onto: unreachable origin, refused connection,
// elapsed deadline, or a peer "not now" (5xx / 429 / 408). A caller retries on
// this and only this.
var ErrConvQueryUnavailable = errors.New("relay: conversation-membership query failed transiently and may be retried")

// ErrConvQueryNotAuthoritative reports that the queried peer is not the origin of
// the conversation (it answered 404 CodeNotAuthoritative). It is FINAL, not
// retryable, and is the signal a caller routes on toward the origin
// (CONV-XBUS-CHAINFWD). It is NEVER collapsed into ErrConvQueryUnavailable.
var ErrConvQueryNotAuthoritative = errors.New("relay: queried peer is not authoritative for the conversation")

// ErrConvQueryHopBudgetExhausted reports that a membership query reached a
// tracked-but-not-origin bus whose hop budget was spent (it answered 404
// CodeConvQueryHopBudgetExhausted). It is FINAL and never retryable: the chain
// toward the origin is over-deep or cyclic, and resending the identical frame
// with the identical budget re-exhausts it. It is DISTINCT from
// ErrConvQueryNotAuthoritative — that is a dead end (no pointer onward), this is
// a live pointer with no budget to follow it — and it is NEVER collapsed into
// ErrConvQueryUnavailable. It is the query plane's loop terminal (CONV-XBUS-CHAINFWD),
// the complement to path.go's message-plane loop prevention (invariant 10).
var ErrConvQueryHopBudgetExhausted = errors.New("relay: conversation-membership query hop budget exhausted before reaching an authoritative bus")

// resolveConvQueryWireVersion maps a frame's declared version onto the version
// this bus will interpret it as, or refuses it. An unrecognised version is
// REJECTED, never defaulted (the same posture resolveAckWireVersion takes and for
// the same reason: reading a frame under the wrong rules is reading the wrong
// question). An absent version reads as 1, and THE LITERAL 1 IS DELIBERATE — a
// versionless frame stays a v1 frame after any future bump, because it was encoded
// by a binary that had never heard of v2.
func resolveConvQueryWireVersion(declared int) (int, error) {
	switch declared {
	case convQueryWireVersionAbsent, 1:
		return 1, nil
	default:
		return 0, fmt.Errorf("%w: the frame declares conversation-membership query wire-protocol version %d and this bus speaks version %d; a version this bus does not implement is refused rather than guessed at",
			ErrUnsupportedConvQueryVersion, declared, ConvQueryWireVersion)
	}
}

// ---------------------------------------------------------------------------
// The frame
// ---------------------------------------------------------------------------

// MaxConvQueryBytes bounds the encoded query frame read from the network, before
// it is decoded. The request carries only a version int and one bounded
// conversation id (store.MaxConversationIDLen, ~101 bytes), so a few hundred bytes
// is the widest legal frame; 4 KiB leaves ample headroom while an unbounded stream
// still stops. It matches MaxAckBytes so the two small peer frames share one cap.
const MaxConvQueryBytes = 4 << 10

// PeerConversationMembersRequest is the body one bus POSTs to another at
// PeerConversationMembersPath: "resolve the membership of this conversation".
//
// EVERY FIELD IS UNTRUSTED INPUT TO VALIDATE (invariant 1). ConversationID names
// which conversation is being asked about; it is bounded and non-empty-checked
// before it is used, and it is never treated as anything but a lookup key. There
// is deliberately no field naming the asking bus — that identity comes from the
// TLS client certificate at the route.
type PeerConversationMembersRequest struct {
	// ProtocolVersion is the query wire-protocol version of this frame. It is
	// FIRST because it governs the reading of the field below it. It is
	// `omitempty` so the zero value is ABSENT rather than an explicit 0; egress
	// always sets it (Client.PeerConversationMembers writes ConvQueryWireVersion).
	ProtocolVersion int `json:"protocol_version,omitempty"`

	// ConversationID is the server-minted conversation id being asked about,
	// "<bus-id>.<uuid-v4>". It is UNTRUSTED PEER INPUT: bounded to
	// store.MaxConversationIDLen and rejected if empty, then handed to the resolver
	// as a lookup key. The server is authoritative on membership; a peer naming an
	// id this bus does not hold gets the not-authoritative answer, never a guess.
	ConversationID string `json:"conversation_id"`

	// HopBudget is the number of FURTHER forwards this frame is permitted to make
	// toward the origin (CONV-XBUS-CHAINFWD). It is the query plane's loop / TTL
	// bound: this frame carries no origin-message-id and no traversed-bus path, so
	// it is NOT covered by path.go's message-plane loop prevention, and without
	// this budget a cyclic tracking topology would circulate the query forever
	// (invariant 10 — loop prevention COMPLEMENTS idempotency).
	//
	// It is ADDITIVE to relay-convquery-version 1 and spends NO new reservation: it
	// is `omitempty`, so an absent field decodes to 0, and 0 means "do not forward"
	// — a versionless or budget-less frame therefore behaves EXACTLY as before this
	// task (answered locally when this bus is the origin, otherwise not-authoritative
	// or, at a tracked-but-not-origin bus, budget-exhausted). That fail-closed zero
	// is the safe default. When a bus forwards it decrements by one and sends the
	// remainder; a tracked-but-not-origin bus that receives 0 is at the terminal and
	// answers CodeConvQueryHopBudgetExhausted rather than forwarding.
	//
	// It is UNTRUSTED PEER INPUT like every other field: it only ever SHRINKS the
	// work this bus will do (fewer permitted forwards), never grows it, and it is
	// clamped non-negative on read, so a peer cannot use it to amplify traffic.
	HopBudget int `json:"hop_budget,omitempty"`
}

// PeerConversationMembersResponse is the 200 answer: the full member set of a
// conversation this bus is authoritative for.
type PeerConversationMembersResponse struct {
	// ProtocolVersion is the RESOLVED version this bus answered under. Provenance
	// for a rollout log; not an input to any decision on the receiving side.
	ProtocolVersion int `json:"protocol_version"`

	// Recipients is the conversation's full membership: fully-qualified
	// "<bus-id>.<agent-id>" ids (invariant 2), creator first, de-duplicated —
	// exactly the set the origin's local membership logic resolves. It is this
	// bus's own durable data, not a peer's claim.
	Recipients []string `json:"recipients"`
}

// ---------------------------------------------------------------------------
// The route
// ---------------------------------------------------------------------------

// ConversationMembersResolver resolves a conversation id to its full member set,
// and reports whether THIS bus is authoritative for that conversation.
//
// authoritative == false means this bus holds no local ConversationRecord for the
// id — it is not the origin. members is then ignored and the route answers the
// distinct not-authoritative status. A non-nil error is an internal failure (the
// resolver is not wired, or a lookup dependency is down) and is answered "not
// now" (503), never conflated with not-authoritative.
//
// The composition root satisfies this by reusing the ORIGIN bus's existing local
// membership logic (internal/httpapi conversationMembers over the conversation
// lookup): creator plus recipients, de-duplicated. It must NOT gate on the asking
// peer — CONV-XBUS-POLICY is EXPOSE_TO_ANY_TRUSTED_PEER.
type ConversationMembersResolver func(conversationID string) (members []string, authoritative bool, err error)

// ConversationTrackingResolver reports the SINGLE adjacent, cert-bound peer this
// bus tracks a conversation through, and whether it is tracked at all
// (CONV-XBUS-CHAINFWD). It is satisfied by store.ConversationTracker.TrackingPeer.
//
// The returned peer bus id is the principal that a relayed conversation-tagged
// message was CERT-RESOLVED to when it was tracked (invariant 3) — never a
// peer-asserted address. The route forwards a membership query ONLY to this bus
// id, resolved to an address through the pinned peer registry, so a peer can
// never steer a forward at an address of its choosing (invariant 1, no SSRF).
type ConversationTrackingResolver func(conversationID string) (trackingPeerBusID string, tracked bool)

// ConversationMembersForwarder forwards a membership query ONE HOP to the
// cert-bound tracking peer and returns its answer (CONV-XBUS-CHAINFWD).
//
// trackingPeerBusID is the bus id ConversationTrackingResolver returned — a
// server-tracked, cert-resolved adjacent peer, resolved to a dial address only
// through the pinned peer registry inside the forwarder (never from the frame).
// hopBudget is the REMAINING budget to place on the onward frame; the caller has
// already decremented it, and the forwarder transmits it verbatim.
//
// It returns the same typed egress taxonomy as ConversationMembersQuery — a
// member set on success, or ErrConvQueryNotAuthoritative / ErrConvQueryUnavailable
// / ErrConvQueryHopBudgetExhausted / a *PeerRefusedError — so the route can map a
// downstream outcome onto its own response without parsing strings.
type ConversationMembersForwarder func(ctx context.Context, trackingPeerBusID, conversationID string, hopBudget int) (members []string, err error)

// ConvQueryConfig configures the peer conversation-membership query route.
type ConvQueryConfig struct {
	// Resolve resolves membership. Required: a nil resolver would make every query
	// unanswerable, which looks like a working route and is a total outage.
	Resolve ConversationMembersResolver

	// Admit meters this surface BY THE AUTHENTICATED PEER, before the resolver is
	// consulted, returning a release to call when the request is done or an error
	// to refuse with. Required, and required AT CONSTRUCTION rather than defaulted
	// to "unmetered": the resolver takes the conversation store's read lock, which
	// local reads and writes also take, so an unmetered query surface lets one peer
	// contend with real traffic. It reuses the SAME per-peer meter the relay and
	// ACK surfaces use (RELAY-22); this route forks no second scheme.
	Admit func(peerBusID string) (release func(), err error)

	// Logger receives the detailed, peer-supplied-byte-quoting failures the wire
	// response deliberately omits. Optional; nil discards.
	Logger *logging.Logger

	// TrackingPeer and Forward together enable CHAIN-FORWARDING (CONV-XBUS-CHAINFWD):
	// when this bus is NOT the origin but DOES track the conversation, the query is
	// forwarded ONE HOP toward the origin instead of answered not-authoritative.
	//
	// They are BOTH-OR-NEITHER. Both nil is the LEAF configuration: forwarding is
	// disabled and a not-origin bus answers not-authoritative exactly as before this
	// task (or budget-exhausted only where a tracker says the conversation is
	// tracked). Exactly one set is a CONSTRUCTION ERROR: half a forwarder — a tracker
	// with no way to forward, or a forwarder with no way to know WHO to forward to —
	// is a silent outage that looks like a working route.
	//
	// TrackingPeer is production-supplied as store.ConversationTracker.TrackingPeer,
	// which returns the cert-resolved adjacent peer (invariant 3). Forward is a
	// ConversationMembersForwarder built over the SAME pinned relay client and peer
	// registry the egress forwarder uses, so a forwarded query dials only a
	// registry-known address (invariant 1, no SSRF).
	TrackingPeer ConversationTrackingResolver
	Forward      ConversationMembersForwarder

	// MaxRequestBytes overrides MaxConvQueryBytes, for tests. Zero means
	// MaxConvQueryBytes; a negative value is a construction error.
	MaxRequestBytes int64
}

// ConversationMembersHandler answers PeerConversationMembersPath. It is
// deliberately NOT an http.Handler; see the file header.
type ConversationMembersHandler struct {
	resolve      ConversationMembersResolver
	admit        func(string) (func(), error)
	trackingPeer ConversationTrackingResolver
	forward      ConversationMembersForwarder
	log          *logging.Logger
	maxBytes     int64
}

// NewConversationMembersHandler validates cfg and returns the peer query route.
func NewConversationMembersHandler(cfg ConvQueryConfig) (*ConversationMembersHandler, error) {
	if cfg.Resolve == nil {
		return nil, errors.New("relay: ConvQueryConfig.Resolve is required; without it the route would authenticate a query and then answer nothing, which is indistinguishable from a bus that holds no conversations")
	}
	if cfg.Admit == nil {
		return nil, errors.New("relay: ConvQueryConfig.Admit is required; the resolver takes the conversation store's read lock, so an unmetered query surface lets one peer contend with real traffic")
	}
	// CHAIN-FORWARDING is both-or-neither (CONV-XBUS-CHAINFWD). Exactly one set is a
	// silent outage: a tracker with no forwarder can never route onward, and a
	// forwarder with no tracker has no cert-bound peer to route TO — and either
	// looks like a working route until a tracked-but-not-origin query arrives.
	if (cfg.TrackingPeer == nil) != (cfg.Forward == nil) {
		return nil, errors.New("relay: ConvQueryConfig.TrackingPeer and Forward are both-or-neither: chain-forwarding needs the tracker to name the cert-bound onward peer AND the forwarder to reach it, and supplying one without the other is a silent routing outage")
	}
	if cfg.MaxRequestBytes < 0 {
		return nil, fmt.Errorf("relay: ConvQueryConfig.MaxRequestBytes is %d; it must be zero (meaning %d) or positive", cfg.MaxRequestBytes, MaxConvQueryBytes)
	}
	max := cfg.MaxRequestBytes
	if max == 0 {
		max = MaxConvQueryBytes
	}
	log := cfg.Logger
	if log == nil {
		log = logging.New(io.Discard, logging.LevelError)
	}
	return &ConversationMembersHandler{
		resolve:      cfg.Resolve,
		admit:        cfg.Admit,
		trackingPeer: cfg.TrackingPeer,
		forward:      cfg.Forward,
		log:          log,
		maxBytes:     max,
	}, nil
}

// ServeAuthenticated answers one membership query on behalf of an
// ALREADY-AUTHENTICATED peer bus.
//
// peerBusID MUST be httpapi.PeerPrincipal.BusID and MUST NOT come from anything a
// remote party can influence — not a frame field (there is none), not a header.
// It is used only for the operator log line: CONV-XBUS-POLICY answers ANY bound
// peer, so the identity does not gate the answer; it makes the disclosure
// auditable.
//
// # THE STATUS MAPPING
//
//   - 405 / 415 / 413 — the transport answers, identical to the other peer
//     surfaces so a peer operator sees one vocabulary.
//   - 503 CodeUnavailable for a metered refusal or an internal resolver failure —
//     "not now", retriable, nothing was disclosed.
//   - 400 CodeInvalidRequest for a malformed frame or an empty/oversized
//     conversation id, and 400 CodeUnsupportedConvQueryVersion for a version we do
//     not speak — both decidable by the sender from its own bytes.
//   - 404 CodeNotAuthoritative when this bus holds no local record for the id: it
//     is not the origin. DISTINCT from every other refusal so the caller can, in a
//     later task, forward toward the origin (CONV-XBUS-CHAINFWD). Final, not
//     retriable: retrying this bus cannot make it authoritative.
//   - 200 with the full member set otherwise.
//
// NOTHING HERE CLOSES A CONNECTION (invariant 10): a query link multiplexes an
// entire peer bus's traffic, and every refusal here is reachable by a merely buggy
// peer.
func (h *ConversationMembersHandler) ServeAuthenticated(w http.ResponseWriter, r *http.Request, peerBusID string) {
	if peerBusID == "" {
		// UNREACHABLE behind RequirePeerPrincipal, which refuses before the handler
		// runs. Answered as OUR fault: the one way this fires is a mount that forgot
		// to supply the principal.
		h.fail(w, http.StatusInternalServerError, CodeInternal,
			errors.New("relay: the conversation-membership query route was reached with no authenticated peer bus id; the mount must supply httpapi.PeerPrincipal.BusID and must never read it from the frame"))
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.fail(w, http.StatusMethodNotAllowed, CodeMethodNotAllowed, fmt.Errorf("relay: %s is not allowed on %s", r.Method, PeerConversationMembersPath))
		return
	}
	if err := checkJSONContentType(r.Header.Get("Content-Type")); err != nil {
		h.fail(w, http.StatusUnsupportedMediaType, CodeUnsupportedMediaType, err)
		return
	}

	// THE METER, BEFORE THE BODY AND BEFORE THE STORE LOCK.
	release, err := h.admit(peerBusID)
	if err != nil {
		h.fail(w, http.StatusServiceUnavailable, CodeUnavailable, err)
		return
	}
	if release != nil {
		defer release()
	}

	req, err := h.decodeRequest(r.Body)
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, ErrPayloadTooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		h.fail(w, status, ErrorCode(err), err)
		return
	}

	if _, err := resolveConvQueryWireVersion(req.ProtocolVersion); err != nil {
		h.fail(w, http.StatusBadRequest, ErrorCode(err), err)
		return
	}

	// UNTRUSTED conversation id: bounded and non-empty-checked before use
	// (invariant 1). Bounded BEFORE it is echoed anywhere, the bound-before-quote
	// discipline the durable layer uses.
	if req.ConversationID == "" {
		h.fail(w, http.StatusBadRequest, CodeInvalidRequest, fmt.Errorf("%w: conversation_id is empty", ErrInvalidConvQuery))
		return
	}
	if len(req.ConversationID) > store.MaxConversationIDLen {
		h.fail(w, http.StatusBadRequest, CodeInvalidRequest, fmt.Errorf("%w: conversation_id is %d bytes, over the %d-byte limit; it is not echoed here because it is oversized", ErrInvalidConvQuery, len(req.ConversationID), store.MaxConversationIDLen))
		return
	}

	members, authoritative, err := h.resolve(req.ConversationID)
	if err != nil {
		// "NOT NOW": an internal resolver failure, never conflated with
		// not-authoritative. Retriable, nothing disclosed.
		h.log.Warn("conversation-membership query could not be resolved",
			"peer_bus", peerBusID,
			"conversation_id", req.ConversationID,
			"err", err.Error(),
		)
		h.fail(w, http.StatusServiceUnavailable, CodeUnavailable, err)
		return
	}
	if !authoritative {
		// This bus is not the origin. CHAIN-FORWARDING (CONV-XBUS-CHAINFWD): if
		// forwarding is wired AND this bus TRACKS the conversation, forward the query
		// ONE HOP toward the origin over the cert-bound tracking peer; otherwise the
		// distinct not-authoritative answer stands, exactly as before this task.
		if h.forward != nil && h.trackingPeer != nil {
			if trackingPeer, tracked := h.trackingPeer(req.ConversationID); tracked {
				h.forwardToward(w, r, peerBusID, trackingPeer, req.ConversationID, req.HopBudget)
				return
			}
		}
		// Not tracked (or forwarding not wired): a genuine dead end. DISTINCT code so
		// a caller routes on toward the origin elsewhere; final, not retriable.
		h.log.Info("conversation-membership query answered not-authoritative: this bus holds no local record for the conversation (it is not the origin) and does not track it, so there is no adjacent peer to forward toward",
			"peer_bus", peerBusID,
			"conversation_id", req.ConversationID,
		)
		h.fail(w, http.StatusNotFound, CodeNotAuthoritative, fmt.Errorf("relay: this bus is not authoritative for conversation %q", req.ConversationID))
		return
	}

	if members == nil {
		members = []string{}
	}
	// The full member set is disclosed to ANY bound peer — CONV-XBUS-POLICY
	// (EXPOSE_TO_ANY_TRUSTED_PEER). Logged loudly (invariant 6) so the disclosure
	// is auditable: the peer, the conversation and the member COUNT, not the ids.
	h.log.Info("conversation-membership query answered from the local (origin) record",
		"peer_bus", peerBusID,
		"conversation_id", req.ConversationID,
		"members", len(members),
	)
	writeJSONBody(w, h.log, http.StatusOK, PeerConversationMembersResponse{
		ProtocolVersion: ConvQueryWireVersion,
		Recipients:      members,
	})
}

// forwardToward is the CHAIN-FORWARDING arm (CONV-XBUS-CHAINFWD): this bus is not
// the origin but tracks conversationID through trackingPeer, so it forwards the
// query one hop toward the origin, decrementing the hop budget.
//
// hopBudget is the budget THIS frame arrived with (already clamped by the JSON
// int; a peer-supplied negative is treated as 0 here). The rules:
//
//   - budget <= 0 → the terminal. This bus WOULD forward but the budget is spent,
//     so the query FAILS CLOSED with CodeConvQueryHopBudgetExhausted and the drop
//     is logged loudly and specifically (invariant 6). This is what bounds a cyclic
//     tracking topology: the frame carries no traversed-bus path, so path.go's
//     message-plane loop prevention does not cover it, and this budget is the
//     query plane's substitute (invariant 10 — a complement to idempotency).
//   - budget > 0 → forward to the CERT-BOUND trackingPeer (never a peer-asserted
//     address; invariant 1) with budget-1, and relay the downstream outcome back.
//
// The forwarder is dialled with the request's context so a client cancellation
// propagates; the forwarder also applies its own per-hop timeout so one forward
// can never hang this handler regardless of the caller's context.
func (h *ConversationMembersHandler) forwardToward(w http.ResponseWriter, r *http.Request, peerBusID, trackingPeer, conversationID string, hopBudget int) {
	if hopBudget <= 0 {
		// LOUD + SPECIFIC (invariant 6): name the peer that asked, the conversation,
		// and the tracking peer we WOULD have forwarded to, so the exhausted-budget
		// drop is auditable rather than a silent stop.
		h.log.Warn("conversation-membership query FAILED CLOSED: hop budget exhausted before reaching an authoritative bus; this bus tracks the conversation but will not forward with no budget left (the chain is over-deep or cyclic)",
			"peer_bus", peerBusID,
			"conversation_id", conversationID,
			"would_forward_to", trackingPeer,
			"hop_budget", hopBudget,
		)
		h.fail(w, http.StatusNotFound, CodeConvQueryHopBudgetExhausted, fmt.Errorf("%w: conversation %q is tracked via peer %q but the query's hop budget is spent", ErrConvQueryHopBudgetExhausted, conversationID, trackingPeer))
		return
	}

	remaining := hopBudget - 1
	h.log.Info("conversation-membership query forwarded one hop toward the origin",
		"peer_bus", peerBusID,
		"conversation_id", conversationID,
		"forward_to", trackingPeer,
		"hop_budget_in", hopBudget,
		"hop_budget_out", remaining,
	)
	members, err := h.forward(r.Context(), trackingPeer, conversationID, remaining)
	if err != nil {
		switch {
		case errors.Is(err, ErrConvQueryHopBudgetExhausted):
			// A DOWNSTREAM bus spent the budget. Propagate the SAME terminal upward,
			// non-retriable, so the whole chain fails closed rather than any hop
			// re-offering it. Logged so each hop's drop is visible.
			h.log.Warn("conversation-membership query FAILED CLOSED: a downstream hop exhausted the budget",
				"peer_bus", peerBusID,
				"conversation_id", conversationID,
				"forward_to", trackingPeer,
				"err", err.Error(),
			)
			h.fail(w, http.StatusNotFound, CodeConvQueryHopBudgetExhausted, err)
		case errors.Is(err, ErrConvQueryNotAuthoritative):
			// The tracking pointer led to a bus that is neither the origin nor a
			// tracker — a dead end. Answer the caller not-authoritative, honestly:
			// the conversation was not reachable via this chain.
			h.log.Info("conversation-membership query forwarded to a tracking peer that is not authoritative and does not track it: answering not-authoritative",
				"peer_bus", peerBusID,
				"conversation_id", conversationID,
				"forward_to", trackingPeer,
			)
			h.fail(w, http.StatusNotFound, CodeNotAuthoritative, fmt.Errorf("relay: forwarded conversation %q reached a non-authoritative peer", conversationID))
		default:
			// Transient (ErrConvQueryUnavailable), a permanent downstream refusal
			// (*PeerRefusedError), or a malformed downstream answer. All are answered
			// "not now" (503, retriable) to the caller and NOTHING is disclosed: we
			// do not fabricate a not-authoritative (which would wrongly tell the
			// caller "stop, not here") from an unreached origin. Logged loudly with
			// the detail (invariant 6); the wire body carries only the stable code.
			h.log.Warn("conversation-membership query could not be forwarded",
				"peer_bus", peerBusID,
				"conversation_id", conversationID,
				"forward_to", trackingPeer,
				"err", err.Error(),
			)
			h.fail(w, http.StatusServiceUnavailable, CodeUnavailable, err)
		}
		return
	}

	if members == nil {
		members = []string{}
	}
	// Relayed the origin's answer back. Logged loudly (invariant 6) so the
	// disclosure is auditable: the asking peer, the tracking peer it came through,
	// the conversation and the member COUNT — never the ids.
	h.log.Info("conversation-membership query answered by forwarding to the tracking peer",
		"peer_bus", peerBusID,
		"conversation_id", conversationID,
		"forward_to", trackingPeer,
		"members", len(members),
	)
	writeJSONBody(w, h.log, http.StatusOK, PeerConversationMembersResponse{
		ProtocolVersion: ConvQueryWireVersion,
		Recipients:      members,
	})
}

// decodeRequest reads at most maxBytes and decodes strictly. decodeStrict sets
// DisallowUnknownFields, so a peer that invents a field is refused 400 rather than
// having it silently ignored — the same discipline as every other peer frame.
func (h *ConversationMembersHandler) decodeRequest(body io.Reader) (PeerConversationMembersRequest, error) {
	buf, err := io.ReadAll(io.LimitReader(body, h.maxBytes+1))
	if err != nil {
		return PeerConversationMembersRequest{}, fmt.Errorf("%w: reading body: %v", ErrInvalidRequest, err)
	}
	if int64(len(buf)) > h.maxBytes {
		return PeerConversationMembersRequest{}, fmt.Errorf("%w: body exceeds %d bytes", ErrPayloadTooLarge, h.maxBytes)
	}
	var req PeerConversationMembersRequest
	if err := decodeStrict(buf, &req); err != nil {
		return PeerConversationMembersRequest{}, err
	}
	return req, nil
}

// fail logs the detailed failure and writes the stable, non-echoing code.
func (h *ConversationMembersHandler) fail(w http.ResponseWriter, status int, code string, err error) {
	failJSON(w, h.log.With("surface", "peer-conv-query"), status, code, err)
}

// ---------------------------------------------------------------------------
// The sending half
// ---------------------------------------------------------------------------

// PeerConversationMembers POSTs a membership query to ONE adjacent peer and
// returns its answer.
//
// peerBaseURL is the peer's base URL; this appends PeerConversationMembersPath
// itself, and peerURL enforces the https-only origin rule (invariant 11). The
// redirect policy NewClient installs is inherited and MUST NOT be weakened.
//
// A NOT-AUTHORITATIVE peer answers 404 CodeNotAuthoritative and a
// budget-exhausted tracking peer answers 404 CodeConvQueryHopBudgetExhausted;
// both are surfaced as distinct sentinels the caller can classify (see the egress
// taxonomy above). This method sends hop budget 0 — a LEAF query that never asks a
// peer to forward. The chain-forwarding variant that sends a positive budget is
// NewConversationMembersForwarder.
func (c *Client) PeerConversationMembers(ctx context.Context, peerBaseURL, conversationID string) (PeerConversationMembersResponse, error) {
	return c.peerConversationMembers(ctx, peerBaseURL, conversationID, 0)
}

// peerConversationMembers is the shared implementation, parameterised on the hop
// budget it places on the frame (CONV-XBUS-CHAINFWD). hopBudget 0 (the public
// PeerConversationMembers) emits no hop_budget field (omitempty), byte-identical
// to the pre-CHAINFWD frame; a positive budget is emitted only when this bus is
// forwarding a query onward, and it is clamped non-negative so a caller bug cannot
// place a negative on the wire.
func (c *Client) peerConversationMembers(ctx context.Context, peerBaseURL, conversationID string, hopBudget int) (PeerConversationMembersResponse, error) {
	if hopBudget < 0 {
		hopBudget = 0
	}
	req := PeerConversationMembersRequest{
		// Set HERE rather than trusted from the caller: every frame this bus emits
		// declares the version this bus speaks.
		ProtocolVersion: ConvQueryWireVersion,
		ConversationID:  conversationID,
		HopBudget:       hopBudget,
	}
	endpoint, err := peerURL(peerBaseURL, PeerConversationMembersPath)
	if err != nil {
		return PeerConversationMembersResponse{}, err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return PeerConversationMembersResponse{}, fmt.Errorf("relay: encoding conversation-membership query for %s: %w", conversationID, err)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return PeerConversationMembersResponse{}, fmt.Errorf("relay: building conversation-membership query request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(httpReq)
	if err != nil {
		// UNREACHABLE / REFUSED / TIMED-OUT all land here — an unreachable host, a
		// refused connection and an elapsed context deadline are all reported by
		// http.Client.Do as an error rather than a status. They collapse to the ONE
		// retryable sentinel: the underlying detail is preserved with %v for the
		// operator log, and %w carries ErrConvQueryUnavailable for the caller's
		// errors.Is check. The detail is an internal log line, never a wire body.
		return PeerConversationMembersResponse{}, fmt.Errorf("relay: querying conversation %s membership from %s: %v: %w", conversationID, endpoint, err, ErrConvQueryUnavailable)
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, MaxConvQueryBytes))
		_ = resp.Body.Close()
	}()

	buf, err := io.ReadAll(io.LimitReader(resp.Body, MaxConvQueryBytes+1))
	if err != nil {
		return PeerConversationMembersResponse{}, fmt.Errorf("relay: reading conversation-membership response from %s: %w", endpoint, err)
	}
	if len(buf) > MaxConvQueryBytes {
		return PeerConversationMembersResponse{}, fmt.Errorf("%w: response from %s exceeds %d bytes", ErrPayloadTooLarge, endpoint, MaxConvQueryBytes)
	}
	if resp.StatusCode != http.StatusOK {
		refused := &PeerRefusedError{Endpoint: endpoint, StatusCode: resp.StatusCode, Code: peerErrorCode(buf)}
		switch {
		case resp.StatusCode == http.StatusNotFound && refused.Code == CodeConvQueryHopBudgetExhausted:
			// The peer tracks the conversation but its hop budget was spent
			// (CONV-XBUS-CHAINFWD). A DISTINCT, final terminal — the chain toward the
			// origin is over-deep or cyclic, and resending the identical budget
			// re-exhausts it. Keyed on the 404+code pair for the same reason as
			// not-authoritative below: a bare 404 means the route is absent, a
			// permanent refusal, not this terminal. The Code drives only
			// retry/give-up behaviour from an mTLS-bound trusted peer, never a
			// security decision, so it does not violate the status-only retriability
			// discipline. Never collapsed into the retryable sentinel.
			return PeerConversationMembersResponse{}, fmt.Errorf("%w: %s", ErrConvQueryHopBudgetExhausted, refused.Error())
		case resp.StatusCode == http.StatusNotFound && refused.Code == CodeNotAuthoritative:
			// The peer is not the origin. A DISTINCT, final signal — not a
			// transient failure — the caller routes on toward the origin later
			// (CONV-XBUS-CHAINFWD). The 404+CodeNotAuthoritative pair is required:
			// a bare 404 (no matching code) means the route/version is absent, which
			// is a permanent refusal, not a not-authoritative answer. Keying on Code
			// here is a routing hint from an mTLS-bound TRUSTED peer, and it drives
			// only retry/forward behaviour — never a security decision — so it does
			// not violate the "never branch on peer Code" discipline that governs
			// retriability (which stays status-only, below).
			return PeerConversationMembersResponse{}, fmt.Errorf("%w: %s", ErrConvQueryNotAuthoritative, refused.Error())
		case refused.Retriable():
			// 5xx / 429 / 408 — "not now". Collapses to the same retryable sentinel
			// as a transport failure, so the caller tests one thing.
			return PeerConversationMembersResponse{}, fmt.Errorf("%w: %s", ErrConvQueryUnavailable, refused.Error())
		default:
			// Every other 4xx (400 malformed, 400 unsupported-version, 403, 413) and
			// a bare 404 — a PERMANENT verdict on this request. Returned as the typed
			// *PeerRefusedError, not a sentinel: it is neither retryable nor
			// not-authoritative.
			return PeerConversationMembersResponse{}, refused
		}
	}
	var decoded PeerConversationMembersResponse
	if err := decodeStrict(buf, &decoded); err != nil {
		return PeerConversationMembersResponse{}, fmt.Errorf("decoding conversation-membership response from %s: %w", endpoint, err)
	}
	return decoded, nil
}

// ---------------------------------------------------------------------------
// The OUTBOUND resolver seam (CONV-XBUS-QUERYCLIENT)
// ---------------------------------------------------------------------------

// DefaultConvQueryTimeout bounds ONE outbound membership query end to end, and
// exists so the query can NEVER hang even if the caller passes an unbounded
// context (context.Background()). A membership query is a small read RPC against
// an adjacent peer; 15s is generous for that yet still bounds an unresponsive
// origin. NewConversationMembersQuery applies it as a per-call
// context.WithTimeout, which also composes with — never lengthens — any deadline
// the caller's own context already carries.
const DefaultConvQueryTimeout = 15 * time.Second

// PeerBaseURLResolver resolves a peer bus id to its base URL and reports whether
// one is known. Its signature is exactly Registry.PeerBaseURL's, so the
// composition root passes registry.PeerBaseURL directly. An unknown peer (ok
// false, or an empty URL) is a routing gap the query collapses to
// ErrConvQueryUnavailable: it is transient in the sense that peering the missing
// bus makes it resolvable, and it must not be mistaken for a definitive
// not-authoritative answer from an origin that was actually reached.
type PeerBaseURLResolver func(peerBusID string) (baseURL string, ok bool)

// ConversationMembersQuery resolves the membership of a conversation held on
// ANOTHER (origin) bus by querying that peer over the pinned relay transport. It
// is the OUTBOUND counterpart of ConversationMembersResolver (which answers an
// inbound peer query from THIS bus's local records), and it is the seam
// CONV-XBUS-MINT consumes: given a conversation id and the bus id of the peer
// believed to hold it (the tracking peer), it returns the conversation's full
// fully-qualified member set, or one of the typed egress errors above
// (ErrConvQueryNotAuthoritative, ErrConvQueryUnavailable, or a *PeerRefusedError
// for a permanent refusal).
//
// The returned ids are the origin's server-minted data (invariant 1), treated
// here as DATA and validated as well-formed fully-qualified ids (invariant 2)
// before they are handed on — never trusted as authority.
type ConversationMembersQuery func(ctx context.Context, peerBusID, conversationID string) ([]string, error)

// NewConversationMembersQuery composes a Client, a peer-address resolver and a
// per-query timeout into a ConversationMembersQuery.
//
// timeout <= 0 means DefaultConvQueryTimeout. Every call is wrapped in a
// context.WithTimeout, so the query is bounded even under context.Background();
// when the caller's own context carries a shorter deadline, that shorter one
// still wins.
func NewConversationMembersQuery(c *Client, peerBaseURL PeerBaseURLResolver, timeout time.Duration) (ConversationMembersQuery, error) {
	if c == nil {
		return nil, errors.New("relay: NewConversationMembersQuery requires a non-nil Client; without it the query would have no pinned transport to reach the origin over")
	}
	if peerBaseURL == nil {
		return nil, errors.New("relay: NewConversationMembersQuery requires a non-nil PeerBaseURLResolver; without it a tracking-peer bus id cannot be resolved to an address to dial")
	}
	if timeout <= 0 {
		timeout = DefaultConvQueryTimeout
	}
	return func(ctx context.Context, peerBusID, conversationID string) ([]string, error) {
		base, ok := peerBaseURL(peerBusID)
		if !ok || base == "" {
			// No route to the tracking peer. Collapsed to the retryable sentinel:
			// it is not a not-authoritative answer (no origin was reached), and
			// re-peering the missing bus can make it resolvable.
			return nil, fmt.Errorf("%w: no route to peer %q for conversation %q", ErrConvQueryUnavailable, peerBusID, conversationID)
		}
		// The BOUND that makes the query un-hangable regardless of the caller's
		// context. WithTimeout composes with an already-shorter caller deadline.
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		resp, err := c.PeerConversationMembers(cctx, base, conversationID)
		if err != nil {
			// The typed taxonomy from PeerConversationMembers is passed through
			// unchanged: ErrConvQueryNotAuthoritative, ErrConvQueryUnavailable and
			// *PeerRefusedError already say what the caller needs.
			return nil, err
		}
		// The returned set is DATA (invariant 1): validate every id is a
		// well-formed fully-qualified agent id (invariant 2) before handing it on,
		// so a malformed or under-qualified entry from the far end is rejected here
		// rather than routed on by a later consumer. A malformed set is a broken
		// answer, not a transient one, so it is a permanent error — never the
		// retryable sentinel.
		for _, id := range resp.Recipients {
			if _, _, _, verr := ids.ParseAgentID(id); verr != nil {
				return nil, fmt.Errorf("relay: origin %q returned a malformed member id for conversation %q: %w", peerBusID, conversationID, verr)
			}
		}
		return resp.Recipients, nil
	}, nil
}

// ---------------------------------------------------------------------------
// The intermediate-chain FORWARDER seam (CONV-XBUS-CHAINFWD)
// ---------------------------------------------------------------------------

// NewConversationMembersForwarder composes a Client, a peer-address resolver and a
// per-hop timeout into a ConversationMembersForwarder — the seam the query route
// uses to forward a membership query ONE HOP toward the origin.
//
// It is the near-twin of NewConversationMembersQuery, and deliberately a SEPARATE
// seam rather than a parameter on it: the query seam (CONV-XBUS-QUERYCLIENT) is a
// LEAF query that asks a peer to answer from its own record and never to forward
// (hop budget 0), whereas this seam threads a positive, caller-decremented budget
// onto the onward frame so the receiving bus MAY forward it further. Keeping them
// distinct keeps "never forward" un-flippable by a caller that merely reuses the
// query seam.
//
// The forward dials ONLY the address peerBaseURL resolves the tracking peer bus id
// to — the registry's pinned, cert-verified peer address (invariant 11) — never an
// address from the frame (invariant 1, no SSRF). An unknown tracking peer collapses
// to the retryable sentinel, exactly as the query seam treats a missing route.
//
// timeout <= 0 means DefaultConvQueryTimeout; every call is wrapped in a
// context.WithTimeout so one forward can never hang, composing with any shorter
// caller deadline.
func NewConversationMembersForwarder(c *Client, peerBaseURL PeerBaseURLResolver, timeout time.Duration) (ConversationMembersForwarder, error) {
	if c == nil {
		return nil, errors.New("relay: NewConversationMembersForwarder requires a non-nil Client; without it a forwarded query would have no pinned transport to reach the tracking peer over")
	}
	if peerBaseURL == nil {
		return nil, errors.New("relay: NewConversationMembersForwarder requires a non-nil PeerBaseURLResolver; without it a tracking-peer bus id cannot be resolved to a pinned address to dial, which is the only address a forward may ever use")
	}
	if timeout <= 0 {
		timeout = DefaultConvQueryTimeout
	}
	return func(ctx context.Context, trackingPeerBusID, conversationID string, hopBudget int) ([]string, error) {
		base, ok := peerBaseURL(trackingPeerBusID)
		if !ok || base == "" {
			// No pinned route to the cert-bound tracking peer. Collapsed to the
			// retryable sentinel: no origin was reached, and re-peering the missing
			// bus can make it resolvable. It is NEVER a not-authoritative answer.
			return nil, fmt.Errorf("%w: no route to tracking peer %q for conversation %q", ErrConvQueryUnavailable, trackingPeerBusID, conversationID)
		}
		cctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()

		resp, err := c.peerConversationMembers(cctx, base, conversationID, hopBudget)
		if err != nil {
			// The typed taxonomy is passed through unchanged: ErrConvQueryNotAuthoritative,
			// ErrConvQueryHopBudgetExhausted, ErrConvQueryUnavailable and *PeerRefusedError
			// already say what the route needs to map onto its own response.
			return nil, err
		}
		// The returned set is DATA (invariant 1): validate every id is a well-formed
		// fully-qualified agent id (invariant 2) before relaying it back, so a
		// malformed entry from a downstream bus is rejected here, not routed on. A
		// malformed set is a broken answer, not a transient one — a permanent error,
		// never the retryable sentinel.
		for _, id := range resp.Recipients {
			if _, _, _, verr := ids.ParseAgentID(id); verr != nil {
				return nil, fmt.Errorf("relay: tracking peer %q returned a malformed member id for conversation %q: %w", trackingPeerBusID, conversationID, verr)
			}
		}
		return resp.Recipients, nil
	}, nil
}
