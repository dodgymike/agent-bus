package httpapi

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"sort"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/buscert"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/invite"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// Identity supplies the bus's own id to the HTTP layer.
//
// It is an interface on purpose: invariant 1 makes the SERVER authoritative on
// every id, so the real implementation is ids.BusIdentity (internal/ids),
// which mints and persists the bus id. StaticIdentity below is retained for
// tests only; httpapi never has to know which of the two it is talking to.
type Identity interface {
	// BusID returns the id of this bus. It is stable for the process lifetime.
	BusID() string
}

// DurableLog is the HTTP layer's view of the two-phase durable write path
// (internal/wal). *wal.Log satisfies it.
//
// It is one method on purpose, in the same spirit as Identity above: Write is
// the whole of invariant 4 as a handler needs it -- hand over an entry, get
// back a Committed only once the change is prepared, committed and fsynced --
// and a handler has no business calling Begin, Close or Recovered, which belong
// to the process lifecycle that main owns. Narrowing it here also keeps the
// tests of this package free of a real log on disk.
type DurableLog interface {
	// Write durably records e and does not return until it is committed and
	// fsynced. Nothing may be acknowledged to a client before it returns.
	Write(wal.Entry) (wal.Committed, error)
}

// DefaultBusID is the placeholder bus id used when no identity is supplied.
const DefaultBusID = "bus-local"

// StaticIdentity is a fixed-id Identity, retained for tests only. Production
// code uses ids.BusIdentity (internal/ids), which mints and persists the real
// bus id; StaticIdentity is not id minting.
type StaticIdentity string

// BusID implements Identity.
func (s StaticIdentity) BusID() string { return string(s) }

// Options configures New. The zero value yields a usable server with a
// placeholder identity, a discarded log and an unknown version.
type Options struct {
	// Identity supplies the bus id served by /v1/info. Defaults to
	// StaticIdentity(DefaultBusID).
	Identity Identity

	// Logger receives the per-request records. Defaults to a discarding logger.
	Logger *logging.Logger

	// Version is the build version reported by /v1/info.
	Version string

	// StartedAt is the instant uptime is measured from. Defaults to time.Now
	// at construction.
	StartedAt time.Time

	// PollTimeout is the long-poll ceiling. Carried here so the POLL epic's
	// handlers can read it off the Server; nothing consumes it yet.
	PollTimeout time.Duration

	// Durable is the two-phase durable write path, opened and replayed by main
	// before the listener binds and held for the process lifetime. It is
	// carried here so the epics that add writing handlers have exactly one
	// write path to reach for; NO handler and NO route uses it in this task,
	// and neither /healthz nor /v1/info is affected by it.
	//
	// It may be nil -- the zero Options and every test that does not care about
	// durability leave it so -- and nothing here may panic on that. There is no
	// default: a no-op stand-in would be a write path that silently loses data,
	// which is worse than a nil the caller has to check.
	Durable DurableLog

	// Hub owns message fan-out, the applied-key table and the long-poll waiter
	// registry (internal/hub). When it is non-nil the messaging routes —
	// /v1/agents, /v1/broadcast, /v1/mint, /v1/send, /v1/messages and /v1/wait —
	// are registered. Every one of them AUTHENTICATES: none is on
	// authMiddleware's allow-list, so they are protected by being registered.
	//
	// It may be nil, in which case those routes are NOT REGISTERED AT ALL and
	// 404 exactly like any other path this build does not serve — the same
	// choice, for the same reason, as Auth above: a route that exists and
	// refuses is a claim the surface is there.
	//
	// THE CALLER BUILDS IT. This package used to construct one for itself when
	// Options.Hub was nil and Options.Durable was a replayable log (openHub,
	// deleted by AUTH-7), a transitional arrangement whose two costs it named
	// honestly: the durable log was replayed TWICE at startup, and a rebuild
	// FAILURE could not be fatal because New returns no error. The second is
	// what killed it. A hub now requires a roster (hub.Options.Roster) and a hub
	// without one must FAIL rather than serve nobody — and a constructor that
	// cannot return an error can only downgrade that failure to a log line and a
	// bus that starts with its messaging silently missing.
	Hub *hub.Hub

	// Auth is the enrolment and session authority (internal/auth). When it is
	// non-nil the three credential-issuing routes -- /v1/enroll,
	// /v1/session/begin and /v1/session/complete -- are registered.
	//
	// It may be nil -- the zero Options and every test that does not care about
	// enrolment leave it so -- and nothing here may panic on that. When it is
	// nil those routes are NOT REGISTERED AT ALL, so they 404 exactly like any
	// other path this build does not serve. That is deliberately preferred over
	// registering them and answering 503: a route that exists and refuses is a
	// claim that the surface is there, and a server built without an auth
	// service does not have it.
	//
	// A nil Auth also means nobody can be authenticated, and authMiddleware is
	// DEFAULT-DENY, so every path that is NOT on UnauthenticatedRoutes answers
	// 401. The three credential routes stay on the allow-list even then, so
	// they still reach the mux and still 404 -- the documented behaviour above
	// is preserved exactly, and is pinned by
	// TestEnrollRoutesAreAbsentWithoutAnAuthService.
	//
	// There is no default: an auth service needs an id minter, and inventing
	// one here would mint agent ids from a counter with nothing on disk behind
	// it (invariant 1 -- see auth.Options.Minter).
	Auth *auth.Service

	// Invites is the durable invite table (internal/invite). When it is non-nil,
	// an invite PRESENTED to POST /v1/enroll is REDEEMED — atomically with the
	// enrolment, in one wal.Entry (auth.EnrolInviteRecordKind).
	//
	// IT DOES NOT GATE ENROLMENT. An enrolment carrying no invite is accepted
	// either way; requiring one (invariant 3's end state) is a separate task, and
	// nothing in this package may be written as though the gate were on.
	//
	// It may be nil, and nothing here may panic on that. A nil Invites means this
	// build DOES NOT REDEEM INVITES, and a caller that presents one is answered
	// 501 rather than having its credential silently ignored — silently ignoring
	// a presented credential is the worst option available, because the client
	// then believes its single-use invite was spent when it was not. The
	// discovery document reports the same bit as enrolment.invite_accepted.
	Invites *invite.Store

	// AckStatus is the sender-visible delivery lifecycle table (internal/ack).
	// When it is non-nil, GET /v1/ack/<correlation-key> is registered
	// (ACK-CONTRACT.md §13, ACK-9). *ack.Store satisfies it.
	//
	// It may be nil, in which case the route is NOT REGISTERED AT ALL and
	// 404s through the catch-all like any other path this build does not serve
	// — the same choice, for the same reason, as Hub and Auth above: a route
	// that exists and refuses is a claim the surface is there.
	//
	// It is an INTERFACE with one method, and that is a security decision
	// rather than a testing convenience: see AckStatusSource in ackstatus.go
	// for why an accessor taking a recipient could not be offered here.
	//
	// BEING AN INTERFACE, IT HAS THE TYPED-NIL TRAP: assigning a nil
	// *ack.Store to it yields a non-nil interface, so the route registers and
	// the first request dereferences nothing. Pass a store or pass nothing;
	// do not pass a nil-valued variable of a concrete type. Unlike Hub and
	// Auth above — which are concrete pointers and cannot have this problem —
	// there is no cheap check for it that does not reach for reflection, and a
	// reflective nil test in New would be a clever answer to a caller mistake
	// that cmd/agent-bus cannot make.
	AckStatus AckStatusSource

	// Conversations mints durable, idempotent conversations (CONV-CREATE-CLI).
	// When it is non-nil, POST /v1/conversations is registered. It is satisfied
	// by *store.ConversationStore.
	//
	// It may be nil, in which case the route is NOT REGISTERED AT ALL and 404s
	// through the catch-all like any other path this build does not serve — the
	// same choice, for the same reason, as Hub and AckStatus above: a route that
	// exists and refuses is a claim the surface is there.
	//
	// It is an INTERFACE, so it has the TYPED-NIL TRAP: assigning a nil
	// *store.ConversationStore to it yields a non-nil interface and the route
	// registers over a nil store. Pass a store or pass nothing; do not pass a
	// nil-valued variable of a concrete type. cmd/agent-bus assigns it from an
	// interface-typed local set only on the branch that built one.
	Conversations ConversationCreator

	// ConversationLookup resolves a conversation by id for the SEND surface
	// (CONV-SEND-BY-ID). When it AND Hub are both non-nil, POST
	// /v1/conversations/mint and POST /v1/conversations/send are registered. It is
	// satisfied by the same *store.ConversationStore as Conversations, and
	// cmd/agent-bus wires both from one store so a create and a send can never
	// disagree about a conversation's membership.
	//
	// It carries the SAME typed-nil trap as Conversations: pass a store or pass
	// nothing, never a nil-valued *store.ConversationStore.
	ConversationLookup ConversationLookup

	// ConversationLister enumerates and resolves the conversations a principal
	// participates in for the participant-scoped READ surface (CONV-LIST-CLI). When
	// it is non-nil, GET /v1/conversations (list) and GET /v1/conversations/show are
	// registered. It is satisfied by the same *store.ConversationStore as
	// Conversations and ConversationLookup, wired from one store so a create and a
	// list can never disagree about a conversation's membership.
	//
	// It carries the SAME typed-nil trap as the fields above: pass a store or pass
	// nothing, never a nil-valued *store.ConversationStore.
	ConversationLister ConversationLister

	// ConversationMembers changes a conversation's recipient list durably and
	// idempotently (CONV-MEMBER-CHANGE). When it, ConversationLookup and Hub are
	// all non-nil, POST /v1/conversations/members/mint and POST
	// /v1/conversations/members are registered. It is satisfied by the same
	// *store.ConversationStore as Conversations and ConversationLookup, wired from
	// one store so a create, a send and a membership change can never disagree
	// about a conversation. It carries the SAME typed-nil trap: pass a store or
	// pass nothing, never a nil-valued *store.ConversationStore.
	ConversationMembers ConversationMemberChanger

	// ConversationTracking is the read seam over the conversation tracking table
	// (CONV-TRACK-WIRE). When it is non-nil, GET /v1/conversations/tracked is
	// registered so a local client can discover a peer-originated conversation by
	// id. It is satisfied by *store.ConversationTracker, wired from the federation's
	// single tracker instance so the read side sees exactly what the peer-triggered
	// write side recorded. It carries the SAME typed-nil trap as the fields above:
	// pass the tracker or pass nothing, never a nil-valued *store.ConversationTracker.
	ConversationTracking ConversationTracking

	// ConversationMembersQuery is the OUTBOUND cross-bus membership query the MINT
	// path (CONV-XBUS-MINT) consumes to resolve a peer-tracked conversation's
	// authoritative membership: given the tracking peer's bus id and the
	// conversation id it returns the origin's full fully-qualified member set for
	// the client to sign. It is satisfied at the composition root by
	// relay.ConversationMembersQuery (NewConversationMembersQuery over the pinned
	// relay client and peer registry), which dials only pinned peer addresses
	// (invariant 11), bounds every call so it cannot hang (invariant 4) and
	// validates every returned id (invariant 2). The origin supplies membership
	// DATA only; the reservation and message id are minted HERE (invariant 1).
	//
	// It is OPTIONAL and nil on a build with no query egress; the mint then keeps
	// the honest 501 for a tracked conversation. Unlike the store-backed seams
	// above it is a plain function value, so it carries no typed-nil trap: a nil
	// function is a nil function.
	ConversationMembersQuery CrossBusConversationMembersQuery

	// AckTransit forwards a terminal outcome ONE HOP BACK toward the origin bus,
	// for an acknowledgement this bus holds no durable row for because the
	// message was RELAYED here (ACK-CONTRACT.md §9.4, ACK-5). POST /v1/ack calls
	// it when hub.AcknowledgeDelivery reports a TRANSIT acknowledgement; see
	// AckTransit in ack.go for what the implementation owes.
	//
	// IT IS SYNCHRONOUS, AND THAT IS THE DURABILITY ARGUMENT (invariant 4). The
	// 200 this route writes is an acknowledgement, and on the transit path
	// NOTHING WAS WRITTEN HERE — so it may not be sent until the ORIGIN bus has
	// fsynced the outcome, which is exactly what waiting for this call to return
	// means, hop by hop, all the way back. There is no queue behind it and there
	// must not be one here: a RECOVERABLE failure at any hop is answered "not now"
	// (503) and the recipient retries, so nothing is lost because nothing was
	// acknowledged. Retry and bounce are ACK-7/ACK-14.
	//
	// THE "UNTIL THE ORIGIN HAS FSYNCED" CLAIM NO LONGER HAS AN EXCEPTION
	// (2026-09-22, ACK-5-FU-TRANSIT-503-IS-PERMANENT). Until then an INTERMEDIATE
	// bus ABSORBED a 409 from the hop above it and answered ITS downstream 200, so
	// over two or more backward hops this call could return nil while the ORIGIN
	// had refused — nothing durable anywhere in the "no obligation binds that
	// recipient" case — and this route then wrote a 200. The absorb is gone
	// (cmd/agent-bus/relaywiring.go, disposeUnrecordedAck), so a nil return now
	// means the chain reached the origin and the origin committed it.
	//
	// AND THIS ROUTE'S OWN ANSWER IS TWO ANSWERS, NOT ONE. It is NO LONGER true
	// that "every error from this seam, 409 included, becomes a 503". A 409 from
	// the hop above is answered FINAL — §13.3's uniform
	// `accepted:false, state:"unknown"`, no Retry-After — because the causes it is
	// about are permanent and every retry would fail identically; everything else
	// stays the retriable 503. A SMALL RECOVERABLE MINORITY of 409s is swept into
	// that final answer as an ACCEPTED COST (see DECISIONS.md, 2026-09-22): the
	// bus does not separate a 409's causes, and must not: distinguishing them
	// would disclose whether the origin holds a row for a named recipient. See the
	// AckTransit interface doc in ack.go and DECISIONS.md, 2026-08-21 (ACK-5) and
	// 2026-09-22.
	//
	// It is OPTIONAL and is nil on a non-federating build, which then answers 501
	// to a transit acknowledgement rather than pretending to have carried it.
	//
	// BEING AN INTERFACE, IT HAS THE TYPED-NIL TRAP, exactly as AckStatus above
	// does: assigning a nil *T to it yields a NON-nil interface, so the route
	// would find a seam here and dutifully call through it. Pass an
	// implementation or pass nothing; do not pass a nil-valued variable of a
	// concrete type. cmd/agent-bus assigns it from an interface-typed local set
	// only on the branch that actually built one, the same way it handles
	// hub.Options.Egress and hub.Options.RemoteRouter.
	AckTransit AckTransit

	// PeerPrincipals resolves an inbound peer bus's TLS client certificate to
	// the one adjacent bus principal it names (RELAY-45). It is satisfied by
	// *relay.PeerStore.
	//
	// It may be nil, and nothing here may panic on that. There is NO DEFAULT and
	// there must never be one: a stand-in that resolved anything would authorise
	// an unconfigured peer, so a nil resolver makes RequirePeerPrincipal refuse
	// EVERY request rather than admit any.
	//
	// It is REQUIRED for the peer surface below: when Peer is supplied and this
	// is nil, NO peer route is registered (RELAY-20). Mounting without it would
	// put three routes on the wire that answer 403 to every peer — a registered,
	// refusing surface, which advertises that this bus federates while serving
	// nobody.
	PeerPrincipals InboundPeerPrincipals

	// FederationExpected is true when this bus has peer records on disk — at
	// least one peer ROUTE record or one bus-TRUST record (RELAY-55). It is a
	// CONSTRUCTION-TIME bit read from the peer store by the composition root
	// (cmd/agent-bus passes peerRecordsExist(peerStore)), NOT runtime state and
	// NOT derived from the routes registered here.
	//
	// It is the ONE fact GET /v1/readyz cannot infer from the mounted surface
	// alone: an empty peer surface is identical on the wire whether this bus was
	// never meant to federate (no records) or was meant to and mis-wired so the
	// ingress did not mount (records present, no inbound client-certificate
	// binding — the "silently deaf" state a healthy /healthz cannot reveal, which
	// is the whole defect RELAY-55 addresses). readyz reports "not_configured" in
	// the first case and the not-ready "unserved" in the second, and only this
	// bit tells them apart.
	//
	// Default false, which is correct for every non-federating build.
	FederationExpected bool

	// Peer is the federation ingress: the three /v1/peer/ handlers plus the
	// registry and cross-bus trust whose presence is the precondition for
	// serving them (RELAY-20). It is satisfied by the composition root.
	//
	// It may be nil — every non-federating build leaves it so — in which case
	// the peer routes are NOT REGISTERED AT ALL and 404 exactly like any other
	// path this build does not serve. That is the same choice, for the same
	// reason, as Auth and Hub above, and on this surface it matters more: a
	// registered route that refuses is readable by an unauthenticated caller as
	// "this bus federates".
	//
	// A PARTIAL surface is treated as no surface, loudly logged. See
	// PeerSurface and mountPeerSurface in peermount.go for every rule this
	// mount keeps, including why no peer path is ever added to
	// unauthenticatedRoutes.
	Peer *PeerSurface

	// Now is the clock, overridable so tests can assert on uptime.
	// Defaults to time.Now.
	Now func() time.Time

	// AuthRateLimit configures the per-source token bucket in front of the three
	// UNAUTHENTICATED credential routes -- /v1/enroll, /v1/session/begin and
	// /v1/session/complete (AUTH-1-FU-RATELIMIT). Those routes cannot
	// authenticate (invariant 3 -- they are how a credential is obtained) and
	// every cap behind them is GLOBAL, so without a per-source cap one anonymous
	// caller can deny enrolment or session establishment bus-wide.
	//
	// The zero value (Burst <= 0) DISABLES the limiter, which is the historical
	// behaviour and what every test that does not care about rate limiting gets.
	// The production composition root (cmd/agent-bus) supplies real values. See
	// AuthRateLimit and ratelimit.go. It never DISCONNECTS a throttled source
	// (invariant 10) -- the refusal is a 429 with Retry-After.
	AuthRateLimit AuthRateLimit

	// Operators is the OPERATOR session service (INVMINT-8). When set, the
	// operator routes are mounted: POST /v1/operator/session/begin, POST
	// /v1/operator/session/complete and GET /v1/operator/whoami, each
	// authenticated by authMiddleware's operator arm and never by the agent
	// Auth service. nil mounts none of them, and the paths then fall to the
	// agent arm and are refused 401 (fail closed).
	Operators *auth.OperatorService

	// BusCertFingerprint is SHA-256 of this bus's own TLS certificate, the
	// value the invite blob pins (invariant 11). The online invite-mint route
	// (INVMINT-3, POST /v1/operator/invites/mint) returns it, and is mounted
	// ONLY when it is non-zero AND Operators AND Invites are set: an invite blob
	// without the fingerprint would leave the redeeming agent nothing to pin.
	BusCertFingerprint buscert.Fingerprint

	// RosterSize reports how many agents the enrolment roster holds. It is
	// read ONLY by GET /v1/operator/status (ADMIN-8) for its agents.enrolled
	// count, and is a function rather than a roster because that route needs
	// a number and nothing else. nil leaves the status route's agents section
	// null; the production composition root passes the durable roster's Len.
	RosterSize func() int

	// AuditDataDir is the data directory whose message audit trail
	// (bus.audit) GET /v1/operator/audit (ADMIN-7) reads, through
	// wal.StreamAudit: read-only, no lock, nothing written. The route is
	// mounted ONLY when this is non-empty AND Operators is set. Empty mounts
	// nothing, and the path then falls to the agent arm and is refused.
	AuditDataDir string

	// KeyBundles wires GET /v1/keys/bundle (CRYPTO-4): the bus-attested
	// messaging-key bundle, signed with the BUS SIGNING key through
	// attest.Sign. nil means the route is NOT REGISTERED and 404s like any
	// other path this build does not serve. Its signing key's public half is
	// also returned by the online invite mint as bus_signing_public_key. See
	// keybundle.go.
	KeyBundles *KeyBundleOptions
}

// Server is the HTTP surface of the bus. It implements http.Handler, so main
// only has to wire config -> Server -> net/http listener.
type Server struct {
	identity    Identity
	log         *logging.Logger
	version     string
	startedAt   time.Time
	pollTimeout time.Duration
	durable     DurableLog
	hub         *hub.Hub
	auth        *auth.Service
	now         func() time.Time
	handler     http.Handler

	// invites is the durable invite table, or nil when this build does not
	// redeem invites; see Options.Invites.
	invites *invite.Store

	// ackWaiters bounds parked GET /v1/ack/<key>?wait= requests per principal.
	// Always non-nil after New; see maxParkedAckStatusPerAgent in ackstatus.go
	// for why this route needs a cap that a plain read does not.
	ackWaiters *ackWaiterCount

	// ackStatus is the sender-filtered read side of the delivery lifecycle
	// table, or nil when this build does not serve delivery status; see
	// Options.AckStatus and ackstatus.go.
	ackStatus AckStatusSource

	// ackTransit carries a terminal outcome one hop back toward the origin bus
	// for a message that was RELAYED here, or nil when this build cannot
	// federate an acknowledgement onward; see Options.AckTransit and the
	// transit arm of handleAck.
	ackTransit AckTransit

	// conversations mints durable, idempotent conversations, or nil when this
	// build does not serve the conversation surface; see Options.Conversations.
	conversations ConversationCreator

	// conversationLookup resolves a conversation by id for the send surface, or
	// nil when this build does not serve it; see Options.ConversationLookup.
	conversationLookup ConversationLookup

	// conversationLister enumerates and resolves conversations for the
	// participant-scoped read surface, or nil when this build does not serve it; see
	// Options.ConversationLister.
	conversationLister ConversationLister

	// conversationMembers changes a conversation's recipient list, or nil when
	// this build does not serve the membership surface; see
	// Options.ConversationMembers.
	conversationMembers ConversationMemberChanger

	// conversationTracking is the read seam over the conversation tracking table, or
	// nil when this build does not federate; see Options.ConversationTracking. When
	// set, GET /v1/conversations/tracked is registered.
	conversationTracking ConversationTracking

	// conversationMembersQuery is the outbound cross-bus membership query the MINT
	// path uses to resolve a peer-tracked conversation's authoritative membership,
	// or nil on a build that does not federate a query egress; see
	// Options.ConversationMembersQuery. When nil the mint keeps the honest 501 for a
	// tracked conversation (CONV-XBUS-MINT).
	conversationMembersQuery CrossBusConversationMembersQuery

	// peerPrincipals resolves an inbound peer bus's client certificate; see
	// Options.PeerPrincipals. A nil value means this bus can authorise no peer
	// bus, and RequirePeerPrincipal refuses everything.
	peerPrincipals InboundPeerPrincipals

	// peer is the federation ingress, or nil when this build does not federate;
	// see Options.Peer.
	peer *PeerSurface

	// peerRoutes is the set of patterns registered as PEER-BUS routes, written
	// ONLY by mountPeerRoute and read-only once New returns.
	//
	// It is NOT a second allow-list. Membership means "this path is
	// authenticated by the TLS client certificate rather than by a bearer
	// token", and it is written in the same function that wraps the handler in
	// RequirePeerPrincipal precisely so the two cannot come apart -- see
	// mountPeerRoute, where that coupling is the whole security argument.
	//
	// nil on every non-federating build, which is the overwhelming majority;
	// isPeerRoute short-circuits on that.
	peerRoutes map[string]struct{}

	// operators is the operator session service; nil means no operator route
	// is mounted. operatorRoutes maps each mounted operator path to its
	// authentication class and is written ONLY by mountOperatorRoute.
	operators      *auth.OperatorService
	operatorRoutes map[string]operatorRouteClass

	// busCertFingerprint is Options.BusCertFingerprint; read-only after New.
	busCertFingerprint buscert.Fingerprint

	// rosterSize is Options.RosterSize; read-only after New, may be nil.
	rosterSize func() int

	// keyBundles is Options.KeyBundles; read-only after New, may be nil.
	keyBundles *KeyBundleOptions

	// auditDataDir is Options.AuditDataDir. auditSlots bounds concurrent
	// audit reads and auditWatch holds the torn-tail alarm state; both are
	// set up by mountOperatorAudit (operatoraudit.go).
	auditDataDir string
	auditSlots   chan struct{}
	auditWatch   auditTailWatch

	// federationExpected records whether this bus has peer records on disk; see
	// Options.FederationExpected. It is the input GET /v1/readyz uses to tell a
	// bus that never meant to federate apart from one that meant to and did not
	// mount its peer surface (RELAY-55). Written once in New, read-only after.
	federationExpected bool

	// discovery is the STATIC protocol-discovery document served by
	// GET /v1/discovery, built once in New and never mutated afterwards.
	// Holding it here rather than assembling it per request is what makes
	// "the discovery response cannot grow with bus state" structurally true:
	// its only input is the bus id, which is stable for the process lifetime.
	// See discovery.go.
	discovery DiscoveryResponse

	// discoveryJSON is discovery already marshalled, so serving it costs a
	// write rather than a ~6 KiB marshal. That matters because /v1/discovery
	// is UNAUTHENTICATED and unrate-limited: a tiny anonymous request must not
	// be able to buy meaningful server CPU. Marshalled once in New, read-only
	// afterwards, and never handed out except as bytes written to a response.
	discoveryJSON []byte

	// authRateLimiter throttles the three unauthenticated credential routes per
	// source, or nil when Options.AuthRateLimit is disabled (its zero value).
	// Built once in New, read-only afterwards; rateLimitMiddleware short-circuits
	// on nil. See ratelimit.go.
	authRateLimiter *rateLimiter

	// routes is every pattern registered on the mux, in registration order.
	// Go 1.19's http.ServeMux cannot be enumerated, and an authentication
	// wrapper that is only claimed to cover the whole surface is worth
	// nothing -- this is how a test walks the real surface. Written once in
	// New, read-only afterwards; see (*Server).route.
	routes []string
}

// New builds the mux, wraps it in the shared middleware and returns the
// resulting handler.
func New(opts Options) *Server {
	s := &Server{
		identity:    opts.Identity,
		log:         opts.Logger,
		version:     opts.Version,
		startedAt:   opts.StartedAt,
		pollTimeout: opts.PollTimeout,
		durable:     opts.Durable,
		hub:         opts.Hub,
		auth:        opts.Auth,
		invites:     opts.Invites,
		ackStatus:   opts.AckStatus,
		// Nil means the conversation surface is not served (the route is not
		// registered); there is no default, for the same reason Hub and AckStatus
		// have none — a stand-in would be a route that refuses, i.e. a claim the
		// surface exists.
		conversations:       opts.Conversations,
		conversationMembers: opts.ConversationMembers,
		// Wired from the same store as conversations; the participant-scoped read
		// routes (list, show) register only when this is present. Nil means the read
		// surface is not served.
		conversationLister: opts.ConversationLister,
		// The read seam over the conversation tracking table (CONV-TRACK-WIRE). Nil
		// on a non-federating build, in which case the tracked-lookup route is not
		// registered.
		conversationTracking: opts.ConversationTracking,
		// The outbound cross-bus membership query the MINT path consumes for a
		// peer-tracked conversation (CONV-XBUS-MINT). Nil on a build with no query
		// egress, in which case the mint keeps the honest 501 for a tracked
		// conversation.
		conversationMembersQuery: opts.ConversationMembersQuery,
		// Wired from the same store as conversations; the send routes register
		// only when this AND the hub are present. Nil means the send surface is
		// not served (invariant 7's missing half would be a route that refuses).
		conversationLookup: opts.ConversationLookup,
		// NO DEFAULT: a stand-in that answered nil would report a terminal
		// outcome as carried while nothing left this bus, which is the silent
		// loss the whole ACK plane exists to prevent. Nil means 501, loudly.
		ackTransit: opts.AckTransit,
		ackWaiters: newAckWaiterCount(),
		now:        opts.Now,
		// NO DEFAULT: see Options.PeerPrincipals. A nil resolver is the
		// fail-closed state, not a gap to be filled in with a permissive one.
		peerPrincipals: opts.PeerPrincipals,
		// NO DEFAULT either, and for a stronger reason: a stand-in federation
		// surface would be three unauthenticated handlers on the wire.
		peer: opts.Peer,
		// A plain bool read from the peer store by the composition root; see
		// Options.FederationExpected and handleReadyz.
		federationExpected: opts.FederationExpected,

		operators:          opts.Operators,
		busCertFingerprint: opts.BusCertFingerprint,
		rosterSize:         opts.RosterSize,
		// COPIED, so a caller mutating its Options afterwards cannot swap the
		// signing key or roster under a mounted route.
		keyBundles:   copyKeyBundleOptions(opts.KeyBundles),
		auditDataDir: opts.AuditDataDir,
	}
	if s.identity == nil {
		s.identity = StaticIdentity(DefaultBusID)
	}
	if s.log == nil {
		s.log = logging.New(io.Discard, logging.LevelError)
	}
	if s.version == "" {
		s.version = "unknown"
	}
	if s.now == nil {
		s.now = time.Now
	}
	if s.startedAt.IsZero() {
		s.startedAt = s.now()
	}

	// The per-source limiter is built only when configured on. A disabled
	// AuthRateLimit (its zero value) leaves s.authRateLimiter nil, and
	// rateLimitMiddleware is then a pass-through -- the three credential routes
	// are served exactly as they were before this task.
	if opts.AuthRateLimit.enabled() {
		s.authRateLimiter = newRateLimiter(opts.AuthRateLimit)
	}

	// THE ADVERTISED GATE STATE IS READ FROM THE ENFORCING LAYER, not decided
	// here. auth.Service.InviteRequired() is the same bit Enrol's gate reads, so
	// /v1/info cannot claim enrolment is open while Enrol refuses every
	// un-invited request — which is exactly the drift that made INVITE-GATE look
	// finished when only its redemption half had landed.
	//
	// A nil Auth reports false, and that is correct rather than merely safe: with
	// no auth service there is no enrolment on this server at all, so there is no
	// gate to advertise.
	inviteRequired := s.auth != nil && s.auth.InviteRequired()

	// THE UNENROLLABLE COMBINATION, reported LOUDLY and at construction.
	//
	// A service that REQUIRES an invite, on a server built with NO invite store,
	// can never enrol anybody: handleEnroll answers 501 to a presented invite
	// (there is nothing to redeem it against) and Enrol refuses every request
	// that presents none. Both halves are individually correct and the
	// combination is a dead bus.
	//
	// It is a WARNING and not a refusal because New cannot fail — it returns no
	// error, and widening that signature to catch a misconfiguration no shipped
	// path can reach would touch every caller in the tree. cmd/agent-bus wires
	// the invite store unconditionally, so this is reachable only by an embedder,
	// and an embedder gets told at startup rather than by watching enrolments
	// fail.
	if inviteRequired && s.invites == nil {
		s.log.Error("THIS BUS CANNOT ENROL ANYBODY: the auth service requires an invite (invariant 3) but this server was built with NO invite store, so an enrolment presenting an invite is answered 501 and an enrolment presenting none is refused 403. Wire an invite store, or build the auth service with RequireInvite disabled")
	}

	// Built AFTER the identity default is applied and BEFORE any request can
	// be served, so the handler only ever writes a finished value. The second
	// and third arguments are CONSTRUCTION-TIME BITS — whether this build
	// redeems an invite at all, and whether it requires one — not runtime state;
	// see discovery.go.
	s.discovery = newDiscoveryResponse(s.identity.BusID(), s.invites != nil, inviteRequired)

	// Marshalling CANNOT fail here: every field is a string, int, bool or a
	// slice/struct of those, with no channel, func, cycle or custom Marshaler
	// anywhere in the shape. If it somehow did, s.discoveryJSON stays nil and
	// handleDiscovery falls back to marshalling per request, which is slower
	// but still correct -- a discovery document is not worth failing New over.
	if b, err := json.Marshal(s.discovery); err == nil {
		s.discoveryJSON = append(b, '\n')
	}

	mux := http.NewServeMux()
	s.route(mux, "/healthz", s.handleHealthz)
	s.route(mux, "/v1/info", s.handleInfo)
	// GET /v1/readyz: federation readiness (RELAY-55). Registered through
	// s.route like every other route, and that registration is the whole of its
	// authentication: it is NOT on unauthenticatedRoutes, so authMiddleware's
	// default-deny requires a bearer session. It is deliberately authenticated —
	// unlike /healthz, which probes call before any agent exists — because it
	// serves the OPERATOR (who holds a session), not a container liveness probe
	// (which cannot authenticate; that is what the -require-federation startup
	// flag is for). Keeping it off the allow-list means it adds NOTHING to
	// invariant 3's unauthenticated enumeration, which is why the ratified design
	// chose an authenticated route over a /v1/info field or an unauthenticated
	// /readyz. See handleReadyz.
	s.route(mux, RouteReadyz, s.handleReadyz)
	// Unauthenticated by necessity: it is how a caller holding only a URL
	// learns to enrol. It is static and carries no bus state; see discovery.go.
	s.route(mux, RouteDiscovery, s.handleDiscovery)

	// Registered only when there is an auth service to serve them; see
	// Options.Auth. These three ISSUE the credential every other route
	// requires, which is why they are on authMiddleware's allow-list -- see
	// unauthenticatedRoutes for why session/complete belongs there too.
	if s.auth != nil {
		s.route(mux, RouteEnroll, s.handleEnroll)
		s.route(mux, RouteSessionBegin, s.handleSessionBegin)
		s.route(mux, RouteSessionComplete, s.handleSessionComplete)
		s.route(mux, RouteClientCertBootstrap, s.handleClientCertBootstrap)
		// POST /v1/leave (AUTH-4). Unlike the three above it is AUTHENTICATED —
		// it is NOT on unauthenticatedRoutes, so authMiddleware's default-deny
		// requires a bearer session. It is registered here because its authority
		// is the auth service (the roster tombstone and the session drop), not the
		// hub; the hub reads the roster live, so a removal propagates without a hub
		// call.
		s.route(mux, RouteLeave, s.handleLeave)
	}

	// The messaging surface. Registered only when there is a hub to serve it;
	// see Options.Hub. NONE of these is on unauthenticatedRoutes, so every one
	// of them requires a bearer token by default-deny — that is the whole point
	// of registering them through s.route behind authMiddleware rather than
	// protecting them one at a time.
	if s.hub != nil {
		s.route(mux, RouteAgents, s.handleAgents)
		s.route(mux, RouteBroadcast, s.handleBroadcast)
		// /v1/mint is the FIRST half of a send (SIGN-1's reserve-then-send), so
		// it is registered here with the rest of the messaging surface and
		// authenticates exactly like it: a reservation is minted for the
		// authenticated principal and is worthless to anybody else.
		s.route(mux, RouteMint, s.handleMint)
		s.route(mux, RouteSend, s.handleSend)
		s.route(mux, RouteMessages, s.handleMessages)
		s.route(mux, RouteWait, s.handleWait)
		// /v1/ack is the RECIPIENT half of the delivery acknowledgement plane
		// (ACK-6). It belongs here rather than beside the peer routes below: it
		// is an AGENT surface, authenticated by session AND certificate and
		// cross-checked like every other line in this block, and §6.1's
		// narrowing forbids accepting a peer's frame here. See ack.go.
		s.route(mux, RouteAck, s.handleAck)
		// The liveness snapshot and long poll (LIVE-6). Authenticated by
		// default-deny like the rest of this block; NOT on unauthenticatedRoutes,
		// and liveness_guard_test.go fails if either ever is. Every entry is
		// built by LivenessView (LIVE-7). See liveness_routes.go.
		s.route(mux, RouteLiveness, s.handleLiveness)
		s.route(mux, RouteLivenessWait, s.handleLivenessWait)
	}

	// The SENDER-VISIBLE DELIVERY STATUS route (ACK-9, §13). Registered only
	// when there is a lifecycle table to serve it; see Options.AckStatus.
	//
	// It is registered through s.route like everything else, which is what
	// authenticates it: authMiddleware is default-deny and this pattern is not
	// on unauthenticatedRoutes, so the route is protected by being registered
	// rather than by anyone remembering to protect it. That matters more here
	// than on most routes — an anonymous caller able to read delivery status
	// would be an existence oracle over every message on the bus.
	//
	// It is registered OUTSIDE the hub block on purpose: it reads a durable
	// table rather than the messaging surface, so a bus whose hub is missing
	// can still answer for messages it already accepted.
	if s.ackStatus != nil {
		s.route(mux, RouteAckStatus, s.handleAckStatus)
	}

	// The bus-attested messaging-key bundle (CRYPTO-4). Registered through
	// s.route behind the default-deny authMiddleware and NOT on
	// unauthenticatedRoutes, so an unenrolled caller gets 401. Mounted only
	// when Options.KeyBundles is usable; see keybundle.go.
	s.mountKeyBundle(mux)

	// The CONVERSATION surface (CONV-CREATE-CLI). Registered only when there is a
	// conversation store to serve it; see Options.Conversations.
	//
	// It is registered through s.route like everything else, which is what
	// authenticates it: authMiddleware is default-deny and this pattern is NOT on
	// unauthenticatedRoutes, so the route is protected by being registered rather
	// than by anyone remembering to protect it. The creator is taken from the
	// authenticated session, never a request field (invariant 1), so an
	// unauthenticated caller could not create a conversation "as" anyone.
	// The collection path is METHOD-DISPATCHED (CONV-LIST-CLI): POST creates
	// (CONV-CREATE-CLI), GET lists the caller's conversations. Go 1.19's
	// http.ServeMux binds one handler per exact pattern, so the two verbs share this
	// one registration through handleConversationsCollection, which routes by method
	// and lets each arm check its own dependency. Registered when EITHER the creator
	// or the lister is wired; in cmd/agent-bus both come from one store, so both are
	// present together. It authenticates by being registered behind the default-deny
	// middleware and is NOT on unauthenticatedRoutes; the list is participant-scoped
	// inside the handler, so it never reveals another agent's conversations.
	if s.conversations != nil || s.conversationLister != nil {
		s.route(mux, RouteConversations, s.handleConversationsCollection)
	}

	// The participant-scoped SHOW route (CONV-LIST-CLI): GET
	// /v1/conversations/show?conversation_id=<id> returns one conversation's record
	// IF the caller is a participant, else the SAME leak-less 404 an unknown id
	// returns. Registered only when the lister is wired. It authenticates by being
	// registered behind the default-deny middleware and is NOT on
	// unauthenticatedRoutes.
	if s.conversationLister != nil {
		s.route(mux, RouteConversationShow, s.handleConversationShow)
	}

	// The SEND-TO-A-CONVERSATION surface (CONV-SEND-BY-ID): mint a reservation
	// against a conversation's membership, then send one signed multi-recipient
	// message to it. Registered only when a conversation resolver AND a hub are
	// both present — the mint reserves a sequence and the send publishes, both of
	// which need the hub. Both patterns authenticate by being registered behind
	// the default-deny middleware and are NOT on unauthenticatedRoutes; the
	// participant check inside the handlers is what restricts a send to a member.
	if s.conversationLookup != nil && s.hub != nil {
		s.route(mux, RouteConversationMint, s.handleConversationMint)
		s.route(mux, RouteConversationSend, s.handleConversationSend)
	}

	// The CHANGE-A-CONVERSATION'S-MEMBERSHIP surface (CONV-MEMBER-CHANGE): mint a
	// reservation against the UNION of old and new membership, then change the
	// recipient list and deliver the one final change event to that union.
	// Registered only when the changer, a resolver AND a hub are all present — the
	// mint reserves a sequence, the change publishes, both of which need the hub.
	// Both patterns authenticate by being registered behind the default-deny
	// middleware and are NOT on unauthenticatedRoutes; the creator check inside the
	// handlers is what restricts the change to the creator (CONV-AUTHZ-CREATOR).
	if s.conversationLookup != nil && s.conversationMembers != nil && s.hub != nil {
		s.route(mux, RouteConversationMembersMint, s.handleConversationMembersMint)
		s.route(mux, RouteConversationMembers, s.handleConversationMembersChange)
	}

	// The TRACKED-CONVERSATION LOOKUP surface (CONV-TRACK-WIRE): a local client asks
	// whether a peer-originated conversation is being tracked by id. Registered only
	// when a tracking table is wired, which is only on a federating build — a
	// non-federating bus tracks nothing, so the route 404s through the catch-all
	// rather than answering "not tracked" to everything. It authenticates by being
	// registered behind the default-deny middleware and is NOT on
	// unauthenticatedRoutes; the read carries only tracking metadata, never message
	// content (invariant 6).
	if s.conversationTracking != nil {
		s.route(mux, RouteConversationTracked, s.handleConversationTracked)
	}

	// The FEDERATION ingress (RELAY-20). Registered only when Options.Peer
	// supplies the whole chain AND Options.PeerPrincipals supplies a resolver;
	// otherwise nothing is registered and the three /v1/peer/ paths 404 through
	// the catch-all below, like any other path this build does not serve.
	//
	// These routes are NOT on unauthenticatedRoutes and must never be. They are
	// authenticated by the TLS client certificate instead of by a bearer token,
	// which authMiddleware honours by consulting s.isPeerRoute -- see
	// peermount.go for the whole argument, and mountPeerRoute for why the
	// wrapping and the recording happen in one function.
	s.mountPeerSurface(mux)

	// The operator plane (INVMINT-8). AFTER the peer surface, so
	// mountOperatorRoute can refuse a path that is already a peer route.
	s.mountOperatorSurface(mux)
	s.mountOperatorInvites(mux)     // INVMINT-3; operatorinvites.go
	s.mountOperatorInviteAdmin(mux) // INVMINT-5; operatorinvitesadmin.go
	s.mountOperatorAgents(mux)      // AUTH-7; operatoragents.go
	s.mountOperatorStatus(mux)      // ADMIN-8; operatorstatus.go
	s.mountOperatorAudit(mux)       // ADMIN-7; operatoraudit.go

	// The catch-all (CORE-8). Registered LAST for readability only --
	// http.ServeMux resolves by longest matching pattern, not by registration
	// order, so "/" wins only where nothing more specific matched.
	//
	// It is registered through s.route, and that is the SECURITY-LOAD-BEARING
	// part of this line. A catch-all hung on the raw mux, or wrapped outside
	// authMiddleware, would itself be an unauthenticated route and would turn
	// the whole server into a route oracle: an anonymous caller could probe any
	// path and read 404-vs-401 to learn exactly which surfaces this build
	// serves. Inside the wrapper, default-deny still answers FIRST, so:
	//
	//   anonymous  + any path, known or not -> 401, indistinguishable.
	//   authorised + an unknown path        -> 404, and now in the JSON error
	//                                          envelope every other route uses.
	//
	// So this changes NOTHING an anonymous caller can observe. What it fixes is
	// the authenticated case, where the answer used to be net/http's built-in
	// "404 page not found" as text/plain -- a client (or a wrapper piping
	// through a JSON parser) that trusts the documented contract got a parse
	// error instead of a structured one, i.e. the response was least usable
	// exactly when something was already wrong.
	s.route(mux, RouteCatchAll, s.handleNotFound)

	// The order is LOAD-BEARING. authMiddleware wraps the WHOLE mux, so
	// invariant 3 is enforced by default-deny rather than route by route: a
	// route added later is authenticated because it is registered, not because
	// someone remembered to protect it. LoggingMiddleware stays OUTSIDE it for
	// two reasons -- a 401 is a request an operator most wants in the log, and
	// it is what puts the request id in the context, so authMiddleware's own
	// refusal lines can be correlated with the response.
	//
	// WithClientCertificate goes BETWEEN them, and both sides of that placement
	// are load-bearing (MTLS-BIND):
	//
	//   - INSIDE LoggingMiddleware, so its own log lines carry the request id.
	//   - OUTSIDE authMiddleware, so the certificate is visible on the
	//     UNAUTHENTICATED routes too. /v1/enroll is one of them, and it is the
	//     route that CREATES the binding — a certificate that only became
	//     visible after authentication could never be bound to anything, since
	//     there is no session yet at enrolment by construction (invariant 3).
	//
	// It is not a gate and refuses nothing; see its doc for why absence of a
	// client certificate is an ordinary case on this build.
	// rateLimitMiddleware is INNERMOST, closest to the mux and inside
	// authMiddleware. The three AGENT credential routes it guards are on
	// authMiddleware's allow-list, so auth passes them straight through and the
	// throttle is the only gate they meet. The two OPERATOR handshake routes it
	// guards (INVMINT-12) are NOT on the allow-list: the operator arm refuses a
	// request with no client certificate first, then the throttle runs before
	// the handler. Placing it here means every OTHER route is a pass-through
	// with a single map lookup, never a bucket allocation. It does
	// not touch, read or widen the allow-list (invariant 3); it sits in front of
	// it. A throttled request is answered 429 + Retry-After, never disconnected
	// (invariant 10). See ratelimit.go.
	s.handler = LoggingMiddleware(s.log, s.WithClientCertificate(s.authMiddleware(s.rateLimitMiddleware(mux))))
	return s
}

// route registers h at pattern and records the pattern for Routes.
//
// EVERY route MUST be registered through this, not through mux.HandleFunc, so
// the enumeration test can walk the real surface -- Go 1.19's http.ServeMux
// offers no way to list its patterns.
//
// Forgetting is a testing gap, NOT a security hole: authMiddleware wraps the
// whole mux and is default-deny, so an unrecorded route is still
// authenticated. It is merely invisible to the test that proves it.
func (s *Server) route(mux *http.ServeMux, pattern string, h http.HandlerFunc) {
	s.routes = append(s.routes, pattern)
	mux.HandleFunc(pattern, h)
}

// Routes returns every pattern this server registered, sorted. It returns a
// copy so a caller cannot mutate the server's view of its own surface.
func (s *Server) Routes() []string {
	out := make([]string, len(s.routes))
	copy(out, s.routes)
	sort.Strings(out)
	return out
}

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.handler.ServeHTTP(w, r)
}

// BusID returns the id of this bus, as reported by /v1/info.
func (s *Server) BusID() string { return s.identity.BusID() }

// PollTimeout returns the configured long-poll ceiling, for the POLL epic.
func (s *Server) PollTimeout() time.Duration { return s.pollTimeout }

// Durable returns the durable write path the server was built with, for the
// epics that add writing handlers. It is nil when none was supplied, so a
// caller must check before writing; no route consumes it yet.
func (s *Server) Durable() DurableLog { return s.durable }

// Auth returns the enrolment and session authority the server was built with,
// or nil when none was supplied -- in which case the credential-issuing routes
// are not registered -- and, since authMiddleware is default-deny, every path
// off the allow-list answers 401.
func (s *Server) Auth() *auth.Service { return s.auth }

// Hub returns the messaging hub this server serves from, or nil when the caller
// supplied none — in which case the messaging routes are not registered. This
// package never builds one; see Options.Hub.
func (s *Server) Hub() *hub.Hub { return s.hub }

// HealthResponse is the body of GET /healthz.
type HealthResponse struct {
	Status string `json:"status"`
}

// InfoResponse is the body of GET /v1/info.
//
// This endpoint is UNAUTHENTICATED (pre-enrolment discovery needs it), so the
// payload is deliberately minimal: bus id, version, uptime. Do not add data
// dirs, listen addresses, peer lists, agent rosters or anything else an
// unauthenticated caller has no business learning.
//
// Discovery is the one exception, and it is safe precisely because it adds no
// information: it is the COMPILE-TIME CONSTANT RouteDiscovery, identical in
// every build and independent of this bus's identity, state and configuration.
// It exists so a caller that knows only /v1/info can find the protocol
// document (GET /v1/discovery) instead of having to guess the path. This
// endpoint stays a liveness and version probe; the protocol guide lives at
// that other path so each can be pinned on its own. See discovery.go.
//
// CompatVersion (PLUGIN-108) is the second compile-time constant: the
// client-API compatibility number, the same in every build that speaks the
// same client API, independent of this bus's identity, state and
// configuration. It tells a client whether a build difference matters.
type InfoResponse struct {
	BusID         string  `json:"bus_id"`
	Version       string  `json:"version"`
	UptimeSeconds float64 `json:"uptime_seconds"`
	Discovery     string  `json:"discovery"`
	CompatVersion int     `json:"compat_version"`
}

// CompatVersion is the client-API compatibility number served by /v1/info as
// compat_version (PLUGIN-108). It was RESERVED from the Spec Server namespace
// `client-api-compat-version` (value 1, 2026-12-04), never hand-picked.
//
// Bump rule (DECISIONS.md, 2026-12-04 PLUGIN-108): reserve the next value from
// that namespace when a change means a client built against the previous value
// can no longer work with this bus, or this bus can no longer serve such a
// client: a client-facing route removed or renamed, a request field made
// required, a response field removed or its meaning changed, an error shape a
// client branches on changed, or the enrolment/session handshake changed. An
// additive change (a new route, a new optional request field, a new response
// field an old client ignores) does NOT bump it. Bus-to-bus peer frames have
// their own namespaces (relay-wire-version and others) and do not bump this.
//
// client.CompatVersion is the client's copy; TestCompatVersionMatchesClient
// fails if the two differ in one tree.
const CompatVersion = 1

// handleHealthz serves GET /healthz: liveness only, no auth, no state.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if !s.requireGET(w, r) {
		return
	}
	s.writeJSON(w, r, http.StatusOK, HealthResponse{Status: "ok"})
}

// RouteReadyz is the pattern the federation-readiness route is registered at
// (RELAY-55). Unlike /healthz it is AUTHENTICATED (not on unauthenticatedRoutes):
// it serves an operator holding a session, and the container liveness probe that
// cannot authenticate is served instead by /healthz and by the -require-federation
// startup flag.
const RouteReadyz = "/v1/readyz"

// federation readiness states reported by GET /v1/readyz. They are the coarse,
// authenticated-caller-safe words for the three shapes a bus's peer surface can
// be in; none of them names a peer, a count or a fingerprint.
const (
	// federationReady: the peer ingress surface mounted, so this bus can accept
	// relayed traffic.
	federationReady = "ready"
	// federationNotConfigured: this bus has no peer records, so it was never meant
	// to federate. Reported at 200 — a non-federating bus is a healthy bus.
	federationNotConfigured = "not_configured"
	// federationUnserved: this bus HAS peer records but the peer surface did not
	// mount, so it is silently deaf to the federation. Reported at 503 — the
	// negative case /healthz cannot see. This is exactly the state
	// -require-federation refuses to start in.
	federationUnserved = "unserved"
)

// ReadyResponse is the body of GET /v1/readyz.
//
// It is deliberately COARSE. The route is authenticated, so only an enrolled
// agent on THIS bus reaches it, but even so it discloses no peer id, no route
// count and no fingerprint — only whether THIS bus's own peer surface is
// serving. That is the operator's diagnostic and nothing more; the existence of
// federation is already observable to an authenticated caller through the peer
// routes, so this adds no capability an attacker did not have.
type ReadyResponse struct {
	// Status is "ready" (HTTP 200) or "not_ready" (HTTP 503). It mirrors the
	// status code so a caller that reads only the body still gets the verdict.
	Status string `json:"status"`
	// Federation is one of federationReady, federationNotConfigured or
	// federationUnserved.
	Federation string `json:"federation"`
}

// handleReadyz serves GET /v1/readyz: federation readiness (RELAY-55).
//
// It answers the question /healthz cannot: a bus can be healthy (the process is
// up, /healthz is green) yet silently deaf to the entire federation because its
// peer ingress surface never mounted — peer records exist on disk but no adjacent
// bus has an inbound client-certificate binding, so mountPeerSurface registered
// nothing. From outside, that bus is indistinguishable from a healthy one.
//
// The mounted-surface fact comes from s.peerSurfaceMounted(), which reads the
// SAME set mountPeerRoute writes, so this route cannot disagree with what
// actually mounted. Whether federation was EXPECTED is read from
// s.federationExpected, the peer-store bit the composition root supplied — the
// one fact the surface alone cannot reveal.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if !s.requireGET(w, r) {
		return
	}
	status := http.StatusOK
	var fed string
	switch {
	case s.peerSurfaceMounted():
		// The surface is serving, whether or not FederationExpected was set: a
		// mounted surface is the strongest possible witness that this bus can
		// federate, and it is read from the routes themselves.
		fed = federationReady
	case s.federationExpected:
		// Records exist but nothing mounted: the silently-deaf state. This is the
		// only not-ready verdict this route returns.
		fed = federationUnserved
		status = http.StatusServiceUnavailable
	default:
		// No records and no surface: an ordinary non-federating bus, which is
		// ready — it is doing exactly what it was configured to do.
		fed = federationNotConfigured
	}
	readiness := "ready"
	if status != http.StatusOK {
		readiness = "not_ready"
	}
	s.writeJSON(w, r, status, ReadyResponse{Status: readiness, Federation: fed})
}

// handleInfo serves GET /v1/info: bus id, version, uptime, discovery path and
// compatibility number, no auth.
func (s *Server) handleInfo(w http.ResponseWriter, r *http.Request) {
	if !s.requireGET(w, r) {
		return
	}
	uptime := s.now().Sub(s.startedAt).Seconds()
	if uptime < 0 {
		uptime = 0
	}
	s.writeJSON(w, r, http.StatusOK, InfoResponse{
		BusID:         s.identity.BusID(),
		Version:       s.version,
		UptimeSeconds: math.Round(uptime*1000) / 1000,
		Discovery:     RouteDiscovery,
		CompatVersion: CompatVersion,
	})
}

// RouteCatchAll is the pattern the JSON 404 handler is registered at. In
// http.ServeMux "/" is a subtree pattern that matches every request no more
// specific pattern claims, which is exactly "no such route here".
const RouteCatchAll = "/"

// handleNotFound answers any path this build does not serve, in the same JSON
// error envelope as every other failure (CORE-8). Its registration in New
// explains why it must be registered through (*Server).route; two properties
// belong here, at the handler:
//
//   - EVERY METHOD gets 404, never 405. 405 means "this resource exists but
//     not via that method" -- false here, and a disclosure: it would let a
//     caller separate "path exists, wrong method" from "path does not exist".
//   - The body is the fixed string "not found" and never echoes r.URL.Path,
//     which is attacker-controlled and, on this route by definition, has had
//     no other validation applied to it.
func (s *Server) handleNotFound(w http.ResponseWriter, r *http.Request) {
	s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{Error: "not found"})
}

// ErrorResponse is the body of any non-2xx JSON reply.
type ErrorResponse struct {
	Error string `json:"error"`

	// Code is a STABLE machine-readable reason, set only where a client must
	// branch on WHICH refusal this is and the status alone cannot say (two
	// different 409s on the conversation send). Absent everywhere else. The
	// values are a contract (CONTRACTS-HTTP.md): never renamed, never reused.
	Code string `json:"code,omitempty"`
}

// Stable ErrorResponse.Code values (CONV-DOCS-FU-DEPARTED-MEMBER).
const (
	// CodeConversationNoDeliverableMembers: every member of the conversation
	// other than the sender has left the bus, so a send would reach nobody.
	CodeConversationNoDeliverableMembers = "conversation_no_deliverable_members"

	// CodeConversationMembershipChanged: the conversation's deliverable members
	// are no longer the set the client signed. Re-mint under the same key,
	// re-sign and re-send.
	CodeConversationMembershipChanged = "conversation_membership_changed"

	// CodeClientCertificateBound: a 409 because the client certificate on the
	// connection is already bound to an agent (auth.ErrCertFingerprintBound).
	// Sent by every route whose refusal goes through writeAuthError: POST
	// /v1/enroll (no agent was created) and the authenticated client-certificate
	// bootstrap route (nothing was bound). PLUGIN-113.
	CodeClientCertificateBound = "client_certificate_bound"
)

// AllowGET is the Allow header a GET route sends with its 405. It names HEAD
// as well because requireGET accepts HEAD -- an Allow header that omitted a
// method the route serves would be a second, quieter version of the same
// inconsistency CORE-7 fixed.
const AllowGET = "GET, HEAD"

// requireGET answers 405 with an Allow header for anything but GET or HEAD,
// and reports whether the handler should continue.
//
// HEAD IS ACCEPTED (CORE-7, decided 2026-08-08); it previously was not, while
// writeJSON carried a body-suppression guard for HEAD that could therefore
// never run. Two things about the decision that are not obvious from the code:
//
//   - It is SAFE because every requireGET route is a pure READ. The message
//     cursor is the client-supplied `after`/`cursor` parameter, so a HEAD
//     consumes and advances nothing a later GET needed. A HEAD on a route with
//     side effects would be a different question; there is no such route.
//   - Authentication is UNAFFECTED. HEAD reaches these handlers through the
//     same default-deny authMiddleware as GET, so an anonymous HEAD to a
//     protected route is 401 like any other method.
//
// The rest of the rationale (probes issue HEAD; RFC 9110 makes it a GET
// without a body) is in CONTRACTS-HTTP.md.
func (s *Server) requireGET(w http.ResponseWriter, r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	w.Header().Set("Allow", AllowGET)
	s.writeJSON(w, r, http.StatusMethodNotAllowed, ErrorResponse{Error: "method not allowed"})
	return false
}

// writeJSON marshals v before touching the response so that a marshalling
// failure still produces a clean 500 instead of a truncated 200 body.
func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, status int, v interface{}) {
	body, err := json.Marshal(v)
	if err != nil {
		s.log.Error("marshalling response failed",
			"request_id", RequestIDFromContext(r.Context()),
			"path", r.URL.Path,
			"err", err,
		)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusInternalServerError)
		// Same HEAD suppression as the success path below. net/http would
		// discard the body anyway, but writing it still miscounts the response
		// size in the request log -- and a failure path that handles HEAD
		// differently from the success path is how the two drift.
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, `{"error":"internal error"}`+"\n")
		}
		return
	}
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		if _, err := w.Write(body); err != nil {
			s.log.Debug("writing response failed",
				"request_id", RequestIDFromContext(r.Context()),
				"path", r.URL.Path,
				"err", err,
			)
		}
	}
}

// writePreformattedJSON writes an ALREADY-MARSHALLED body, for responses that
// are computed once at construction rather than per request (see
// Server.discoveryJSON). It sets exactly the headers writeJSON sets and
// handles HEAD the same way -- deliberately, so the two paths cannot drift.
//
// body must include its trailing newline, and must NEVER be derived from
// request input: the whole point is that it is a fixed, server-owned value.
// Callers must not retain or mutate it afterwards.
func (s *Server) writePreformattedJSON(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		if _, err := w.Write(body); err != nil {
			s.log.Debug("writing response failed",
				"request_id", RequestIDFromContext(r.Context()),
				"path", r.URL.Path,
				"err", err,
			)
		}
	}
}
