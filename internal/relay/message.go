package relay

import (
	"crypto/ed25519"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/dodgymike/agent-bus/internal/attest"
	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/signing"
	"github.com/dodgymike/agent-bus/internal/store"
)

// PeerRelayPath is the path the relay ingress is EXPECTED to occupy once it is
// gated by INVITE-PEERGUARD and MTLS-RELAYGUARD (see the package doc).
//
// It is a CONSTANT, NOT A REGISTRATION, exactly as PeerEnrollPath is: naming
// the path here lets the initiator build a URL and lets the guard tasks assert
// about a path with exactly one spelling, without anything in this package
// attaching a handler to a mux.
const PeerRelayPath = "/v1/peer/relay"

// ---------------------------------------------------------------------------
// Versioning (RELAY-23)
// ---------------------------------------------------------------------------

// WireVersion is the wire-protocol version of the relay envelope below.
//
// IT SPENDS THE ALREADY-RESERVED `relay-wire-version` = 1 AND RESERVES NOTHING.
// Value 1 was allocated through the Spec Server `relay-wire-version` namespace on
// 2026-08-08 for RELAY-23 to spend. The ACK frame (AckWireVersion, ackframe.go)
// spends the SAME reserved value: the ACK frame and the relay envelope are two
// frames of one peer protocol, versioned together, so there is ONE reserved
// value and two constants that both equal it — never two allocations. Nobody
// picks the next one by reading this line: bump it only against a fresh
// reservation (invariant 1 — versions are RESERVED, never chosen by the code that
// spends them).
const WireVersion = 1

// relayWireVersionAbsent is what an envelope carrying NO protocol_version decodes
// to, because encoding/json leaves an absent int at its zero value and this
// envelope has no way to tell "absent" from "explicitly 0" without a pointer.
//
// The two are treated identically ON PURPOSE: nobody may transmit 0, so the only
// producer of a 0 here is an envelope written before the field existed.
const relayWireVersionAbsent = 0

// ErrUnsupportedRelayVersion reports a relay envelope whose declared
// wire-protocol version this bus does not implement.
//
// It is its own sentinel, the twin of ErrUnsupportedAckVersion for the second
// frame of the same protocol. The error TEXT never crosses the wire — failJSON
// puts only CodeUnsupportedRelayVersion in the body — so folding it into
// ErrInvalidRelay would send a peer's operator hunting a malformed field it does
// not have, when the real remedy is to upgrade one of the two buses.
//
// IT IS A 400, NOT A 503. A retry cannot change the verdict: the envelope is well
// formed and we do not speak its format, and no amount of resending installs a
// new binary at either end. See resolveWireVersion.
var ErrUnsupportedRelayVersion = errors.New("relay: unsupported relay wire-protocol version")

// resolveWireVersion maps a relay envelope's declared version onto the version
// this bus will interpret it as, or refuses it.
//
// # AN UNRECOGNISED VERSION IS REJECTED, NEVER DEFAULTED (invariant 10)
//
// resolveAckWireVersion's posture exactly, applied to the second frame of the
// same protocol. Guessing turns a corrupt or FUTURE-FORMAT envelope into a
// plausible-looking valid one, and the fields of a format we do not implement
// have meanings we do not know. Fail closed and make an operator upgrade one of
// the two buses; that remedy is reachable and a misrouted or misattributed
// message read under the wrong rules is not.
//
// # AN ABSENT VERSION READS AS 1, AND THE 1 BELOW IS A LITERAL ON PURPOSE
//
// Version 1 IS the format being introduced here, so an envelope that omits the
// field is a version-1 envelope by definition. THE LITERAL 1 MUST NOT BE
// RESPELLED AS WireVersion: when the version is bumped to 2 against a fresh
// reservation, a versionless envelope is STILL a v1 envelope — it was encoded by
// a binary that had never heard of v2 — and spelling this as the constant would
// silently reinterpret every legacy envelope as the new format on the day of the
// bump. That is the same defect as defaulting an unrecognised version, arriving
// by a different door.
//
// # WHY THIS COEXISTS WITH resolveAckWireVersion RATHER THAN COLLAPSING (RELAY-53)
//
// RELAY-53 flagged that internal/relay would hold TWO wire-version resolvers.
// They COEXIST under DISTINCT names — resolveWireVersion here, resolveAckWireVersion
// in ackframe.go — with distinct sentinels (ErrUnsupportedRelayVersion /
// ErrUnsupportedAckVersion) and distinct wire codes (CodeUnsupportedRelayVersion /
// CodeUnsupportedAckVersion). That is deliberate and is NOT the "collapse" the
// task originally sketched: two codes let a peer operator read WHICH FRAME the far
// end could not parse rather than guessing, and the two frames version
// independently. There is no compile collision — ACK-3 named its resolver
// defensively for exactly this reason — so nothing needs merging. See DECISIONS.md.
func resolveWireVersion(declared int) (int, error) {
	switch declared {
	case relayWireVersionAbsent, 1:
		return 1, nil
	default:
		return 0, fmt.Errorf("%w: the envelope declares relay wire-protocol version %d and this bus speaks version %d; a version this bus does not implement is refused rather than guessed at, because the fields of an unknown format have unknown meaning and interpreting them under the wrong rules would misroute or misattribute the message (invariant 10)",
			ErrUnsupportedRelayVersion, declared, WireVersion)
	}
}

// DropLoop is the RelayResponse.DroppedReason for a message dropped because it
// had already traversed this bus (RELAY-3).
//
// It is a stable string on the wire because a sender has to be able to tell
// "settled, stop sending this" apart from "try again later" WITHOUT parsing
// prose, and because the drop arrives with HTTP 200 — see relayhttp.go for why
// a 4xx/5xx there would make retry/backoff amplify exactly the traffic
// loop prevention exists to stop.
const DropLoop = "loop"

// THERE IS DELIBERATELY NO DropUnsigned OR DropBadSignature.
//
// A drop reason rides on HTTP 200 and means "settled, and NOT YOUR FAULT" — a
// loop is the expected steady state of a cyclic topology and the sender cannot
// know our federation graph. A missing, unsignable or invalid signature is the
// opposite on both counts: it IS the sender's fault and it IS diagnosable by the
// sender, so it is answered as CodeUnsigned (400) or CodeBadSignature (403) like
// every other malformed envelope. Both are final; a peer must not retry either.
// CodeUnpeeredBus (403) is final for the same reason and is not a drop either:
// it IS diagnosable by the sender's operator — nobody peered these two buses —
// and answering 200/dropped would file a missing federation under "working".
//
// Minting the constants anyway would be worse than useless: an exported
// Drop* name is an invitation to a wiring site to answer 200/accepted:false for
// an unsigned message, and a 200 is what this package uses to say "we took a
// look and there is nothing wrong here". That is the unauthenticated downgrade
// dressed as a normal outcome.

// MaxRelayBytes bounds the encoded relay payload read from the network, before
// it is decoded.
//
// It is DERIVED, not guessed, exactly as MaxHandshakeBytes is:
//
//	proto_ver   protocol_version int, key + value                    =     25
//	body        store.MaxBodyBytes (65,536) base64-expanded by 4/3 = 87,384
//	recipients  store.MaxRecipients (64) x (ids.MaxAgentIDLen 150 + 3 for two
//	            quotes and a comma)                                  =  9,792
//	bus_path    MaxReceivedBusPath (63) x (64-byte bus id + 3)       =  4,221
//	signature   64 raw bytes base64-expanded by 4/3, padded          =    88
//	attestation agent id (150) + key (44 base64) + signature (88
//	            base64) + epoch/timestamps (60) + field names        =   ~400
//	fixed       origin_bus (64) + message_id (85) + sender (150) +
//	            content_sha256 (64) + timestamp_unix_ms (20) +
//	            size (10) + the flags and every field name           = ~1,024
//	                                                         total  ~ 102,913
//
// 256 KiB leaves ~2.5x headroom, so a legal maximum-size relayed message can
// always be encoded and can never be rejected by this cap — while an unbounded
// stream still stops at a quarter of a megabyte. TestMaxRelayBytesFitsAMaximumMessage
// pins the derivation, because a bound nothing checks is a description.
const MaxRelayBytes = 256 << 10

// Relay failures. All are checkable with errors.Is; the path sentinels in
// path.go complete the set.
var (
	// ErrInvalidRelay reports a relay envelope that is well-formed JSON but not
	// a coherent message: a mis-parented id, a bad recipient list, a body that
	// does not match its declared size or hash.
	ErrInvalidRelay = errors.New("relay: invalid relay envelope")

	// ErrRelayKeyMismatch reports an idempotency key that is not the origin's
	// message id. See ValidateRelayRequest for why that identity is a PROTOCOL
	// RULE rather than a convention.
	ErrRelayKeyMismatch = errors.New("relay: idempotency key is not the origin message id")
)

// RelayRequest is the body one bus POSTs to another at PeerRelayPath.
//
// EVERY FIELD IS UNTRUSTED, including the ones that name the origin. Nothing
// here proves the sending bus is entitled to speak for OriginBus; proving that
// is INVITE-PEERGUARD's and MTLS-RELAYGUARD's job, and neither exists yet.
//
// The idempotency key is deliberately NOT a field: it travels in the
// idem.HeaderName header, internal/idem's one canonical carrier — and for
// relay it must equal MessageID, which ValidateRelayRequest enforces.
type RelayRequest struct {
	// ProtocolVersion is the relay wire-protocol version of this envelope. It is
	// FIRST because it governs the reading of every field below it, and it is
	// resolved before any of them is looked at (ValidateRelayRequest step 0).
	//
	// THE JSON KEY IS "protocol_version" AND IT MUST NEVER BE "version".
	// RosterUpdate already owns the key "version" on a neighbouring peer envelope
	// and that one is NOT a protocol version — it is the peer's monotonic ROSTER
	// EPOCH. Two meanings on one key is how a peer ends up applying a roster epoch
	// as a format number. The ACK frame (PeerAckRequest) pins the same spelling;
	// the two frames of one protocol must not disagree about the name of their
	// version field.
	//
	// It is `omitempty` so the zero value is ABSENT rather than an explicit 0: 0
	// is not a version anyone may transmit, only ever the shape of an envelope
	// written before this field existed (see relayWireVersionAbsent). Egress
	// always sets it — Forward writes WireVersion — so every envelope this bus
	// emits carries it.
	ProtocolVersion int `json:"protocol_version,omitempty"`

	// OriginBus is the bus that ACCEPTED the message from its own agent. It is
	// the authority for MessageID and for Sender's namespace.
	OriginBus string `json:"origin_bus"`

	// MessageID is the ORIGIN's message id "<bus-id>-<seq>" (invariant 1). It
	// is NOT this bus's id for the message: a receiving bus mints its own local
	// delivery sequence outside the relayed envelope (PROTOCOL.md §8.5).
	MessageID string `json:"message_id"`

	// Sender is the fully-qualified "<bus-id>.<agent-id>" of the originating
	// agent (invariant 2), always inside OriginBus's namespace.
	Sender string `json:"sender"`

	// Broadcast reports a message addressed to every agent rather than to named
	// recipients. Exactly one of Broadcast and a non-empty Recipients is set,
	// mirroring store.Decode's two rules.
	Broadcast bool `json:"broadcast"`

	// Recipients are the fully-qualified ids a directed message is addressed
	// to. Empty for a broadcast.
	Recipients []string `json:"recipients,omitempty"`

	// BusPath is the ordered list of bus ids this message has traversed,
	// starting with OriginBus and ending with the bus that is sending it to us.
	// It is loop-prevention and provenance metadata and is NOT covered by any
	// signature — see path.go and PROTOCOL.md §8.5.
	BusPath []string `json:"bus_path"`

	// TimestampUnixMilli is the SENDING AGENT's wall clock in Unix
	// milliseconds — signing.Message.TimestampUnixMilli, the exact integer the
	// origin agent SIGNED. It is PROVENANCE, not authorization input; see
	// RelayedMessage.TimestampUnixMilli for the boundary it must never cross.
	//
	// IT REPLACED A FIELD CALLED sent_at_unix_ns, AND THE REPLACEMENT IS THE
	// POINT OF SIGN-7. That field was the ORIGIN BUS's clock in NANOSECONDS: a
	// different quantity, from a different source, in a different unit from the
	// one the signature covers. An envelope carrying it could not re-derive the
	// signed bytes at all, so no relayed signature could ever be verified. There
	// is now exactly ONE timestamp on this envelope, it is the signed one, and
	// nothing on the path converts it — signing/canonical.go warns that every
	// conversion between the wire form and the signed form is a place the two
	// sides drift, so there is none.
	//
	// This is not a compatibility break: relay registers no route and is
	// imported by nothing (see doc.go and guards_test.go), so the envelope is
	// not yet on any wire and there is nothing to stay compatible with.
	TimestampUnixMilli int64 `json:"timestamp_unix_ms"`

	// OriginAttestation is the ORIGIN bus's signed binding of Sender to the
	// messaging public key that signed this envelope. It is minted with the
	// origin bus's BUS SIGNING key, forwarded unchanged by every intermediate,
	// and verified only against pins configured out of band for OriginBus. It is
	// never re-attested by an intermediate bus.
	OriginAttestation attest.Attestation `json:"origin_attestation"`

	// Signature is the origin AGENT's detached Ed25519 signature over
	// signing.Canonicalize of the fields above — ed25519.SignatureSize (64)
	// bytes, produced over the canonical bytes UNHASHED (signing.Context is
	// bound exclusively to Ed25519).
	//
	// The signature is over field VALUES that the receiver RE-DERIVES the
	// canonical bytes from; the pre-serialised canonical byte string is never
	// transported. That is what makes the JSON transport safe: a hop that
	// unmarshals and remarshals this envelope changes key order, number
	// formatting and base64 padding, none of which the signature sees.
	//
	// There is deliberately no separate message-key id. The adjacent
	// OriginAttestation carries its own covered KeyEpoch, which is recorded but
	// not yet enforced: messages from two epochs may arrive out of order through
	// different relay paths, so a naive monotonicity check would drop legitimate
	// traffic. CrossBusTrust returns exactly the messaging key that attestation
	// binds for Sender.
	Signature []byte `json:"signature"`

	// Size is the declared body length. It is cross-checked against the actual
	// body, so a lying Size is a rejection rather than an allocation.
	Size int `json:"size"`

	// ContentSHA256 is the hex SHA-256 of Body (store.ContentHash).
	ContentSHA256 string `json:"content_sha256"`

	// Body is the opaque payload, carried verbatim. The bus never interprets
	// it, so the CRYPTO epic can put ciphertext here with nothing on this path
	// changing.
	Body []byte `json:"body"`

	// ConversationID is the ADVISORY, UNSIGNED conversation this message belongs
	// to, "<bus-id>.<uuid-v4>" (CONV-TRACK-WIRE). It is present only on a message
	// the origin sent to a conversation; `omitempty` keeps it off the wire
	// otherwise, which is what makes adding it backward-compatible — a peer built
	// before this field existed simply never sets it, and this build reads its
	// absence as "untagged" rather than as an error.
	//
	// IT IS EXCLUDED FROM THE SIGNATURE (invariant 9). signing.Canonicalize does
	// not cover it — it is not a field of signing.Message — so Forward carries it
	// verbatim like the signed fields but the far end re-derives the signed bytes
	// WITHOUT it, and a hop that adds, drops or corrupts it changes no signature.
	// It is evidence bounded by a tracking peer's quota, never authority
	// (invariant 1): the receiving bus TRACKS the conversation keyed on the
	// AUTHENTICATED PEER, never on this asserted field.
	ConversationID string `json:"conversation_id,omitempty"`
}

// RelayResponse is the answer to a relay POST.
//
// It carries a SETTLED outcome even when nothing was accepted, which is the
// whole point: Accepted=false with DroppedReason set means "stop, this can
// never be accepted", and it arrives with HTTP 200 so that a retrying sender
// treats it as final rather than as a transient failure.
type RelayResponse struct {
	// Accepted reports that this bus took responsibility for the message —
	// either by applying it now, or (with Duplicate) by having applied it
	// before.
	Accepted bool `json:"accepted"`

	// Duplicate reports idem.OutcomeRetry: the same key with the SAME payload
	// had already been applied, so the ORIGINAL result is being replayed.
	// Nothing was re-applied and nobody is disconnected (invariant 10).
	Duplicate bool `json:"duplicate"`

	// DroppedReason is "" or one of the Drop* constants. It is set only when
	// Accepted is false and the outcome is final.
	DroppedReason string `json:"dropped_reason,omitempty"`

	// MessageID is the id THIS bus minted for its local copy (invariant 1) —
	// never the origin's. It is empty when nothing was accepted.
	MessageID string `json:"message_id,omitempty"`
}

// RelayedMessage is the VALIDATED outcome of a relay ingress: what this bus is
// entitled to believe about a message a peer handed it.
//
// "Entitled to believe" is bounded exactly as it is for PeerRoster: the ids are
// well-formed, the origin speaks only for its own namespace, the body matches
// its declared size and hash, and the path is well-formed and does not include
// us. Nothing here asserts the sending bus was allowed to send it.
type RelayedMessage struct {
	// ProtocolVersion is the RESOLVED relay wire version: what resolveWireVersion
	// made of the declared one. It is never 0 on a value this package returns — an
	// absent declaration resolves to 1, and an unrecognised one never produces a
	// RelayedMessage at all. It is PROVENANCE, worth logging during a rollout, and
	// it is not an input to any decision below.
	ProtocolVersion int

	// OriginBus is the validated bus id of the bus that accepted the message
	// from its own agent. It is not ours and it is BusPath[0].
	OriginBus string

	// OriginMessageID is the origin's "<bus-id>-<seq>" id, whose bus half is
	// OriginBus. It is also the relay idempotency key — see IdempotencyKey.
	OriginMessageID string

	// OriginSeq is the sequence half of OriginMessageID, parsed once here so no
	// consumer re-parses an id we have already validated.
	OriginSeq uint64

	// Sender is the validated fully-qualified sender, inside OriginBus.
	Sender string

	// Broadcast mirrors RelayRequest.Broadcast.
	Broadcast bool

	// Recipients are the validated fully-qualified recipients. Freshly
	// allocated; never aliases the decoded payload.
	Recipients []string

	// BusPath is the validated path AS RECEIVED. It does NOT yet include this
	// bus: appending our hop is Forward's job, and doing it here would make an
	// ingress record disagree with the egress envelope built from it.
	BusPath []string

	// TimestampUnixMilli is the SENDING AGENT's signed wall clock, Unix
	// milliseconds — the exact integer inside the canonical bytes, kept as an
	// integer and NOT as a time.Time so that nothing can round-trip it through a
	// formatted timestamp and hand a different number back to Canonicalize.
	//
	// IT IS UNTRUSTED PEER INPUT AND MUST NEVER BECOME THE LOCAL
	// store.Message.SentAt. store.Message.VisibleTo compares SentAt against an
	// agent's ENROLMENT INSTANT to enforce the enrolment epoch ("you do not
	// receive mail sent before you existed"), which is an AUTHORIZATION
	// boundary. A wiring task that copied this value into the local record
	// would hand a peer the ability to choose a message's visibility: backdate
	// it out of every local agent's view, or forward-date it so it is delivered
	// to agents that enrol later.
	//
	// A VALID SIGNATURE OVER IT CHANGES NOTHING ABOUT THAT. The signature proves
	// the sending agent chose this number; it does not make the number true, and
	// an agent is free to sign any clock reading it likes. Verification moves the
	// value from "some peer asserted it" to "this agent asserted it" — which is
	// exactly what provenance needs and exactly what an authorization decision
	// must not rest on.
	//
	// The local bus MUST stamp its own acceptance time. This value is
	// PROVENANCE — worth recording in the audit trail, worth showing an
	// operator, never an input to a visibility or ordering decision.
	TimestampUnixMilli int64

	// OriginAttestation is the origin bus's signed binding for Sender. It is a
	// value (never a pointer) and both nested byte slices are freshly allocated,
	// so a decoded request cannot mutate the bytes after verification.
	OriginAttestation attest.Attestation

	// Signature is the origin agent's detached Ed25519 signature over the
	// canonical bytes CanonicalBytes re-derives. Freshly allocated; never
	// aliases the decoded payload.
	//
	// A RelayedMessage only ever exists with this signature ALREADY VERIFIED:
	// ValidateRelayRequest takes the CrossBusTrust as a required parameter and
	// runs VerifyRelayed before it returns a value. See signed.go.
	Signature []byte

	// Body is the opaque payload, freshly allocated.
	Body []byte

	// ContentSHA256 is the body's hex SHA-256, re-derived and checked against
	// what the peer declared.
	ContentSHA256 string

	// IdempotencyKey is the key the sending bus supplied in idem.HeaderName. It
	// EQUALS OriginMessageID — ValidateRelayRequest refuses the envelope
	// otherwise — which is what makes two copies of one message arriving by two
	// disjoint paths land on one idem.Scope.
	IdempotencyKey string

	// Fingerprint is the canonical fingerprint of the message's
	// IDENTITY-DEFINING content, computed by relayFingerprint. It deliberately
	// EXCLUDES BusPath; read relayFingerprint's comment before changing that.
	Fingerprint idem.Fingerprint

	// ConversationID is the ADVISORY, UNSIGNED conversation id the origin asserted
	// (CONV-TRACK-WIRE), validated for SHAPE at ingest and carried onto the local
	// durable record and any onward hop. It is "" for an untagged message.
	//
	// IT IS DELIBERATELY NOT IN THE FINGERPRINT, for the same reason BusPath and
	// OriginAttestation are not (see relayFingerprint): it is per-conversation
	// routing metadata, not identity-defining content, and it is UNSIGNED, so an
	// intermediate could set or change it. Covering it would turn a message that
	// arrived with and without a conversation tag by two routes into an
	// idem.OutcomeViolation between honest peers — a 409 the sender did not earn.
	// It is evidence, never authority (invariant 1): the TRACK call keys on the
	// authenticated peer, never on this value.
	ConversationID string
}

// cloneAttestation snapshots both slices inside a value-typed attestation.
// Struct assignment alone would still alias peer-owned key and signature
// bytes, reopening a time-of-check/time-of-use gap after verification.
func cloneAttestation(a attest.Attestation) attest.Attestation {
	out := a
	out.MessagingPublicKey = append(ed25519.PublicKey(nil), a.MessagingPublicKey...)
	out.Signature = append([]byte(nil), a.Signature...)
	return out
}

// Scope builds the idem.Scope this message must be looked up and remembered
// under: the ORIGIN's sender, idem.OpRelay, and the origin message id as the
// key.
//
// Scoping on the origin's SENDER rather than on the forwarding peer is what
// makes the dedupe work across routes: the same message relayed to us by two
// different peers has the same sender and the same key, so it resolves to one
// scope and the second arrival is an idem.OutcomeRetry.
func (m RelayedMessage) Scope() (idem.Scope, error) {
	return idem.NewAgentScope(m.Sender, idem.OpRelay, m.IdempotencyKey)
}

// relayFingerprint computes the canonical fingerprint of a relayed message.
//
// The field list is FIXED and ordered, as idem.ComputeFingerprint requires
// every call site to document: idem.OpRelay (domain separation, so a relay
// fingerprint can never equal a send's or a peer-enrol's), the origin bus, the
// origin message id, the sender, the broadcast flag as "1"/"0", the size in
// decimal, the content hash, the origin timestamp in decimal, then each
// recipient in SORTED order.
//
// # RECIPIENTS ARE SORTED HERE BECAUSE THE SIGNATURE SORTS THEM
//
// This function used to fold the recipients in WIRE order, on the reasoning
// that roster order is significant in peerFingerprint and that two differently
// ordered envelopes are two different envelopes. SIGN-7 makes that reasoning
// wrong, and dangerously so.
//
// signing.Canonicalize sorts a COPY of the recipient set bytewise before
// encoding it (canonical.go, "two independent implementations that disagree
// about ordering still produce identical bytes"). So recipient order is NOT
// part of the signed payload: one signature covers every permutation of one
// recipient set. An order-sensitive fingerprint therefore DISAGREES WITH THE
// SIGNATURE about what "the same message" means, and invariant 10 punishes the
// disagreement — a peer that reorders the recipient array while forwarding, or
// simply a JSON encoder that iterates a set, produces the same key with a
// different fingerprint, which is idem.OutcomeViolation, which is a 409 refusal
// and a violation log line against a peer that did nothing wrong. A hostile peer
// could reorder a legitimately signed message's recipients precisely to get an
// honest peer's copy refused, and the honest peer's copy would still carry a
// perfectly valid signature. (Until the 2026-08-08 narrowing that refusal ALSO
// dropped the honest peer's connection; the narrowing removed the amputation,
// not the misdiagnosis.)
//
// That is the same self-inflicted-partition shape as covering bus_path, and it
// is fixed the same way: the fingerprint must define "same payload" exactly as
// the signature does. Sorted here, sorted there, one meaning.
//
// The property the old comment wanted is not lost. Re-ADDRESSING a message
// changes the recipient SET, which changes the sorted list, which changes both
// the fingerprint AND the canonical bytes — so a retry still cannot quietly
// re-address anything. Only a pure permutation collapses, and it collapses
// because the sender signed a set, not a sequence.
//
// # BusPath MUST NOT BE IN THE FINGERPRINT. THIS IS NOT AN OVERSIGHT.
//
// In a cyclic or meshed topology the SAME message reaches us by more than one
// route, and each copy carries a DIFFERENT bus_path — that is the normal
// steady state, not an edge case. If the path were covered by the fingerprint,
// the second copy would be the same idempotency key with a DIFFERENT
// fingerprint, which is idem.OutcomeViolation — a 409 refusal plus a violation
// log line (CLAUDE.md invariant 10 as narrowed 2026-08-08: rejected and logged,
// NOT disconnected). So covering the path would make correct peers refuse each
// other's ordinary traffic as the normal behaviour of a correct mesh: every
// second arrival — the exact case duplicate suppression exists to absorb — would
// be answered with a protocol-violation error instead. That is produced by the
// very mechanism meant to make retries safe, and no test of the two-node case
// would ever reveal it. Before the narrowing it was worse still, because the
// refusal also closed the honest peer's connection.
//
// The rule that keeps this coherent: the fingerprint covers the message's
// IDENTITY-DEFINING CONTENT — who sent it, to whom, when, and what — while the
// bus path is PER-COPY ROUTING METADATA that says how this particular copy got
// here. Changing the content is a violation; arriving by another route is not.

// # OriginAttestation MUST NOT BE IN THE FINGERPRINT EITHER
//
// The attestation is per-copy attribution evidence rather than message
// identity. An origin may mint a fresh, still-valid attestation for a retry, or
// two rollover keys may sign equivalent bindings. Both copies still carry the
// same agent-signed message bytes. Including the attestation would turn those
// legitimate copies into same-key/different-payload violations. Substitution
// buys an attacker nothing: validation verifies the attestation first and then
// verifies the unchanged message signature with exactly the key it binds.
//
// # THE SIGNED TIMESTAMP IS COVERED, AND IT MUST BE
//
// timestampUnixMilli is SIGNED CONTENT (signing.Message.TimestampUnixMilli), so
// two envelopes bearing one message id and two different timestamps are two
// different payloads — invariant 10's "same key + DIFFERENT payload = protocol
// violation". Leave it out and the second one is a matching fingerprint, hence
// idem.OutcomeRetry, hence silently dropped in favour of whichever arrived
// first: an origin could equivocate about when it sent a message and the bus
// would suppress the evidence. The signature was supposed to make exactly that
// impossible.
//
// # THE SIGNATURE ITSELF IS NOT COVERED, AND THAT IS NOT AN OVERSIGHT EITHER
//
// Same shape of argument as bus_path above. Ed25519 is DETERMINISTIC: identical
// content signed by the same key yields byte-identical signatures, so covering
// it would add nothing in the ordinary case. In the one case where it would
// differ — a key rotation, where two validly-signed copies of ONE message carry
// two different signatures — covering it would turn the rotation window into
// idem.OutcomeViolation between honest peers, i.e. a 409 and a violation log
// line for every message in flight across the rotation. That is the same
// misdiagnosis as bus_path, on the one day a bus can least afford it.
//
// Signer substitution does not get in this way: VERIFICATION runs first, in
// ValidateRelayRequest, and no RelayedMessage — hence no fingerprint — exists
// for a message whose signature did not verify against the key this bus
// attributes to the sender.
func relayFingerprint(originBus, messageID, sender string, broadcast bool, recipients []string, timestampUnixMilli int64, size int, contentSHA256 string) idem.Fingerprint {
	broadcastField := "0"
	if broadcast {
		broadcastField = "1"
	}
	fields := make([][]byte, 0, len(recipients)+8)
	fields = append(fields,
		[]byte(idem.OpRelay),
		[]byte(originBus),
		[]byte(messageID),
		[]byte(sender),
		[]byte(broadcastField),
		[]byte(strconv.Itoa(size)),
		[]byte(contentSHA256),
		[]byte(strconv.FormatInt(timestampUnixMilli, 10)),
	)
	// Sorted, on a COPY — the caller's slice (and, via ValidateRelayRequest, the
	// RelayedMessage the caller is about to act on) must never be reordered as a
	// side effect of fingerprinting it. signing.Canonicalize takes the same
	// precaution for the same reason.
	sorted := make([]string, len(recipients))
	copy(sorted, recipients)
	sort.Strings(sorted)
	for _, r := range sorted {
		fields = append(fields, []byte(r))
	}
	return idem.ComputeFingerprint(fields...)
}

// ValidateRelayRequest validates a decoded relay envelope against our own bus
// id and returns what we may believe about the message.
//
// # The order of the checks IS the design; each position is security-relevant
//
//  0. THE WIRE VERSION, before any field it governs is read (RELAY-23). The
//     fields of a format we do not implement have meanings we do not know, so an
//     unrecognised version is REFUSED, not defaulted (invariant 10) — and it is
//     refused even before the loop drop, because bus_path is one of those fields.
//     It costs one integer comparison.
//
//  1. The idempotency key's SHAPE, because everything after it depends on the
//     key being a legal key.
//
//  2. The PATH — validate and loop-drop — BEFORE any of the per-field work
//     below. A looping message is the expected steady state of a cycle and
//     must cost us as close to nothing as possible: no id parsing, no
//     recipient walk, no hashing of a 64 KiB body. Cheap-drop is the entire
//     value of RELAY-3.
//
//  3. OriginBus must be a well-formed bus id and must not be OURS
//     (ValidatePeerBusID). A peer claiming our namespace is id spoofing. This
//     runs BEFORE the agreement check below because that check QUOTES
//     origin_bus, and an unbounded value must never be quoted — see the check's
//     own comment.
//
//  4. OriginBus must equal BusPath[0]. Both halves are peer-supplied, so this
//     adds no trust — it REMOVES AN AMBIGUITY. With two independent claims
//     about where the message came from, every downstream consumer would have
//     to choose one, and different consumers choosing differently is how a
//     message gets attributed to one bus in the audit log and routed as if it
//     came from another.
//
//  5. MessageID must parse and its bus half must be OriginBus. An origin bus
//     is the authority for its own message ids and for nobody else's
//     (invariant 1).
//
//  6. THE IDEMPOTENCY KEY MUST BE THE ORIGIN MESSAGE ID. See below.
//
//  7. Sender must parse and its bus half must be OriginBus — ValidateRoster's
//     rule ("a bus speaks only for its own agents") applied to a sender.
//
//  8. Recipients: the COUNT before any parsing, then each id, then duplicates,
//     then the broadcast/recipients exclusivity — mirroring store.Decode's two
//     rules exactly, because a message we accept here is a message we go on to
//     persist, and a shape store.Decode would refuse is one we would
//     acknowledge and then fail to recover.
//
//  9. Body: the LENGTH before anything reads it, then the declared size, then
//     the content hash. The body is NEVER echoed in an error: it may be 64 KiB
//     and, once the CRYPTO epic lands, it is ciphertext nobody here can read.
//
//  10. TimestampUnixMilli must be positive; 0 is an unset field, not the epoch.
//     This is the SIGNED timestamp, and signing.Canonicalize applies the same
//     rule, so an envelope that failed here could never have been signed either.
//
//  11. THE SIGNATURE MUST BE PRESENT AND MUST BE THE RIGHT LENGTH, and a
//     BROADCAST is refused outright — see "Why the trust is a parameter"
//     and the fail-closed comment on the broadcast check itself.
//
//  12. The record is built (step 12 in the code) and THEN VerifyRelayed runs
//     against trust (step 13). Verification is last,
//     because verification needs the validated, COPIED fields — it must re-derive
//     the canonical bytes from the exact values this bus will route, deliver,
//     attribute and log (PROTOCOL.md §8.5), not from the raw decoded payload
//     that a later copy could still diverge from. A verification failure returns
//     the ZERO RelayedMessage, so no caller ever sees a partially-trusted value.
//
// # Why the trust is a REQUIRED PARAMETER and not a later step
//
// trust is not optional and there is no sibling "validate now, verify later"
// entry point. That is deliberate: making the CrossBusTrust a parameter of the
// ONLY constructor of a RelayedMessage means there is no code path in the
// package, and none reachable from outside it, that produces a RelayedMessage
// whose signature was not checked. A two-call API would put an unverified,
// fully-populated, perfectly usable value in a caller's hand, and every future
// wiring site would be one forgotten call away from an unauthenticated relay
// ingress — the exact downgrade a hostile peer is looking for. A nil trust is
// ErrNoSignerKey (VerifyRelayed), never a skip, and an origin bus we hold no
// peering-time pin for is ErrUnpeeredBus — also a refusal, never a "not yet".
//
// # Why check 6 is a PROTOCOL RULE and not a convention
//
// THE RELAY IDEMPOTENCY KEY IS THE ORIGIN MESSAGE ID. That identity is the
// only reason dedupe works at all in a cycle: it is what makes the same message
// arriving by two disjoint paths — from two different peers, at two different
// times — resolve to the SAME idem.Scope, which is what lets the second arrival
// be recognised as idem.OutcomeRetry instead of being applied a second time. A
// peer free to mint a fresh key per hop would defeat CLAUDE.md invariant 10
// SILENTLY: every copy would look new, every copy would be delivered, and
// nothing in the system would report an error.
//
// The shapes fit, and the fit is asserted by a test rather than assumed:
// ids.MaxMessageIDLen (85) is under idem.MaxKeyLen (128), and a message id's
// charset — a bus id's [A-Za-z0-9_-] plus '-' plus decimal digits — is a subset
// of idem.KeyCharset ([A-Za-z0-9._-]). A future widening of a bus id could
// break that relationship, which is why TestRelayIdempotencyKeyIsTheOriginMessageID
// pins it.
func ValidateRelayRequest(localBusID, idempotencyKey string, req RelayRequest, trust CrossBusTrust) (RelayedMessage, error) {
	// 0. THE WIRE VERSION, before any field it governs is read (invariant 10, and
	// resolveAckWireVersion's posture on the sibling frame). The fields of a format
	// we do not implement have meanings we do not know, so validating them under
	// v1's rules would validate the wrong question. It costs one integer
	// comparison, so it runs even before the cheap loop drop below: an envelope
	// whose format we cannot read is REFUSED rather than interpreted — and its
	// bus_path, which the loop check would otherwise trust, is one of the fields
	// whose meaning we would be guessing at. An unrecognised version is refused
	// with ErrUnsupportedRelayVersion (400), never defaulted.
	version, err := resolveWireVersion(req.ProtocolVersion)
	if err != nil {
		return RelayedMessage{}, err
	}

	// 1. The key's shape.
	if err := idem.ValidateKey(idempotencyKey); err != nil {
		return RelayedMessage{}, err
	}

	// 2. The path, and the loop drop, before any per-field work.
	if err := CheckIncomingPath(localBusID, req.BusPath); err != nil {
		return RelayedMessage{}, err
	}

	// 3. The origin is a well-formed bus, and is not us.
	//
	// THIS RUNS BEFORE THE PATH-AGREEMENT CHECK BELOW, AND THE ORDER IS THE
	// POINT. The agreement check echoes origin_bus with %q to make the mismatch
	// diagnosable, and %q expands a control byte to four characters — so if it
	// ran first, a peer sending a 200 KiB "origin_bus" would choose the size of
	// the line we log about refusing it. ValidatePeerBusID bounds the value
	// (MaxPeerBusIDLen) before anything quotes it, which is the same discipline
	// ValidateBusPath applies per hop and ids.ParseMessageID applies to an
	// oversized id. Only once origin_bus is known-bounded is it safe to print.
	if err := ValidatePeerBusID(localBusID, req.OriginBus); err != nil {
		return RelayedMessage{}, err
	}

	// 4. One claim about the origin, not two. Both operands are bounded by now:
	// origin_bus by check 3, and every path hop by CheckIncomingPath.
	if req.OriginBus != req.BusPath[0] {
		return RelayedMessage{}, fmt.Errorf("%w: origin_bus is %q but the path starts at %q; the two must agree, so that no consumer has to choose which claim to believe", ErrInvalidRelay, req.OriginBus, req.BusPath[0])
	}

	// 5. The origin's message id belongs to the origin.
	idBus, seq, err := ids.ParseMessageID(req.MessageID)
	if err != nil {
		return RelayedMessage{}, fmt.Errorf("%w: message id: %v", ErrInvalidRelay, err)
	}
	if idBus != req.OriginBus {
		return RelayedMessage{}, fmt.Errorf("%w: message id %q is minted by bus %q, but the envelope claims origin %q; a bus is the authority for its own message ids and for nobody else's (invariant 1)", ErrInvalidRelay, req.MessageID, idBus, req.OriginBus)
	}

	// 6. The key IS the origin message id.
	if idempotencyKey != req.MessageID {
		// Neither string is echoed in full: the key is bounded and validated,
		// but there is no diagnostic value in quoting two ids that differ, and
		// the pair is what an attacker chooses.
		return RelayedMessage{}, fmt.Errorf("%w: the %s header must carry the origin message id verbatim, so that every copy of one message — however it was routed — resolves to ONE idempotency scope; a per-hop key would make each copy look new and would defeat duplicate suppression silently (invariant 10)", ErrRelayKeyMismatch, idem.HeaderName)
	}

	// 7. The sender is one of the origin's own agents.
	senderBus, _, _, err := ids.ParseAgentID(req.Sender)
	if err != nil {
		return RelayedMessage{}, fmt.Errorf("%w: sender: %v", ErrInvalidRelay, err)
	}
	if senderBus != req.OriginBus {
		return RelayedMessage{}, fmt.Errorf("%w: sender %q belongs to bus %q, but bus %q may only speak for its own agents", ErrInvalidRelay, req.Sender, senderBus, req.OriginBus)
	}

	// 8. Recipients: the count first, so a hostile envelope cannot make us
	// parse MaxRecipients+N ids before we decline.
	if len(req.Recipients) > store.MaxRecipients {
		return RelayedMessage{}, fmt.Errorf("%w: %d recipients, but a message carries at most %d", ErrInvalidRelay, len(req.Recipients), store.MaxRecipients)
	}
	seen := make(map[string]struct{}, len(req.Recipients))
	for i, r := range req.Recipients {
		if _, _, _, err := ids.ParseAgentID(r); err != nil {
			return RelayedMessage{}, fmt.Errorf("%w: recipient %d: %v", ErrInvalidRelay, i, err)
		}
		if _, dup := seen[r]; dup {
			return RelayedMessage{}, fmt.Errorf("%w: recipient %d is %q, which appears more than once; a recipient list is a set", ErrInvalidRelay, i, r)
		}
		seen[r] = struct{}{}
	}
	if req.Broadcast && len(req.Recipients) != 0 {
		return RelayedMessage{}, fmt.Errorf("%w: a broadcast carries no recipient list, but this envelope has %d", ErrInvalidRelay, len(req.Recipients))
	}
	if !req.Broadcast && len(req.Recipients) == 0 {
		return RelayedMessage{}, fmt.Errorf("%w: a directed message must name at least one recipient", ErrInvalidRelay)
	}

	// 9. The body, its declared size, and its hash.
	if len(req.Body) > store.MaxBodyBytes {
		return RelayedMessage{}, fmt.Errorf("%w: body is %d bytes, the limit is %d", ErrInvalidRelay, len(req.Body), store.MaxBodyBytes)
	}
	if req.Size != len(req.Body) {
		return RelayedMessage{}, fmt.Errorf("%w: the envelope declares a %d-byte body but carries %d", ErrInvalidRelay, req.Size, len(req.Body))
	}
	if got := store.ContentHash(req.Body); got != req.ContentSHA256 {
		// The BODY is not echoed — see the doc above. The two hashes are fixed
		// length and are the whole diagnosis.
		return RelayedMessage{}, fmt.Errorf("%w: content hash mismatch: the envelope asserts %q, the body hashes to %q", ErrInvalidRelay, req.ContentSHA256, got)
	}

	// 10. A timestamp of 0 is an unset field, not the epoch. This is the SIGNED
	// timestamp, so the same rule signing.Canonicalize applies is applied here
	// before we spend anything on cryptography.
	if req.TimestampUnixMilli <= 0 {
		return RelayedMessage{}, fmt.Errorf("%w: timestamp_unix_ms is %d; a message always carries the sending agent's signed clock reading, and 0 means the field was never set", ErrInvalidRelay, req.TimestampUnixMilli)
	}

	// 11. The signature is present and is the right length.
	//
	// A MALFORMED SIGNATURE IS AN ABSENT ONE. Both cases return
	// ErrMissingSignature, because there is no useful distinction between "you
	// sent no signature" and "you sent something that cannot be a signature":
	// neither can be verified, both are final, and the length difference is the
	// whole diagnosis. The signature bytes themselves are NEVER echoed, for the
	// same "bound before you quote it" reason the body is not.
	if len(req.Signature) != ed25519.SignatureSize {
		return RelayedMessage{}, fmt.Errorf("%w: the envelope carries %d signature bytes, and an Ed25519 signature is exactly %d", ErrMissingSignature, len(req.Signature), ed25519.SignatureSize)
	}

	// 11b. The origin-bus attestation is present and has a canonicalizable
	// shape. This does NOT trust it: VerifyRelayed checks its bus signature and
	// subject binding against OriginBus's configured pins. Shape validation here
	// keeps a malformed wire value in the 400 family and ensures the value built
	// below can be copied without carrying an unbounded id or unusable key.
	if err := validateOriginAttestation(req.OriginAttestation); err != nil {
		return RelayedMessage{}, err
	}

	// 11a. A RELAYED BROADCAST IS REFUSED. FAIL-CLOSED, ON PURPOSE.
	//
	// signing.Canonicalize REFUSES an empty recipient set — "an empty recipient
	// set would sign an audience of nobody" — and a relay broadcast carries no
	// recipient list by construction (check 8 above enforces that). So under
	// canonical format v1 THERE ARE NO CANONICAL BYTES FOR A RELAYED BROADCAST,
	// and therefore no signature over one can exist. Not "is not implemented":
	// cannot exist.
	//
	// The tempting alternative is to exempt broadcasts from the
	// mandatory-signature rule. That is precisely the unauthenticated downgrade
	// a hostile peer reaches by setting "broadcast":true — one flag and the
	// entire ingest signature requirement is gone, on the surface with the
	// LARGEST blast radius, since a broadcast is addressed to every agent on
	// this bus. An exemption you can select from the wire is not a policy.
	//
	// SIGN-3 ("Broadcast signature covers the recipient set") is the task that
	// must resolve this — by defining what a broadcast's signed audience IS —
	// before relayed broadcasts can work at all. Until then the honest answer to
	// a peer is a refusal, not a silently unverified delivery.
	if req.Broadcast {
		return RelayedMessage{}, fmt.Errorf("%w: this is a relayed broadcast, and the canonical signing format (version %d) refuses an empty recipient set, so no signature over it can exist; SIGN-3 must define a broadcast's signed audience before relayed broadcasts can be accepted, and exempting them from the signature requirement would be an unauthenticated downgrade selectable from the wire", ErrUnsignable, signing.FormatVersion)
	}

	// 11c. THE ADVISORY CONVERSATION ID, when present, must be WELL-FORMED
	// (CONV-TRACK-WIRE). It is UNSIGNED and advisory — the TRACK decision keys on
	// the authenticated peer, never on this value (invariant 1) — but SHAPE is
	// still checked, exactly as every other structured field on this envelope is:
	// store.ValidateConversationID bounds it (length first, so an oversized id is
	// not echoed) and parses "<bus-id>.<uuid-v4>". A malformed one is refused with
	// ErrInvalidRelay (400) rather than silently dropped, because it goes on to the
	// durable record (store.Message.WithConversationID applies the SAME rule) and to
	// a log line. A well-behaved origin only ever emits a valid one, so the honest
	// path never trips this; a malformed one is a malformed envelope, and a hostile
	// intermediate that corrupts it gains nothing it could not already get by
	// corrupting any signed field (which fails verification). It is NOT part of the
	// signature, so this check reads no signed bytes and moving it changes none.
	if req.ConversationID != "" {
		if err := store.ValidateConversationID(req.ConversationID); err != nil {
			return RelayedMessage{}, fmt.Errorf("%w: advisory conversation id: %v", ErrInvalidRelay, err)
		}
	}

	// 12. Build the record. EVERY SLICE IS COPIED: nothing may alias the
	// decoded payload, because the decoder's buffers are the sending peer's
	// bytes and a consumer that outlives the request must not be reading
	// memory somebody else may still hold. The signature is copied for the same
	// reason, and it matters more here than elsewhere: it is the input to a
	// verification, and verifying bytes somebody else can still mutate is a
	// time-of-check/time-of-use hole in the one check that carries the trust.
	m := RelayedMessage{
		ProtocolVersion:    version,
		OriginBus:          req.OriginBus,
		OriginMessageID:    req.MessageID,
		OriginSeq:          seq,
		Sender:             req.Sender,
		Broadcast:          req.Broadcast,
		Recipients:         append([]string(nil), req.Recipients...),
		BusPath:            append([]string(nil), req.BusPath...),
		TimestampUnixMilli: req.TimestampUnixMilli,
		OriginAttestation:  cloneAttestation(req.OriginAttestation),
		Signature:          append([]byte(nil), req.Signature...),
		Body:               append([]byte(nil), req.Body...),
		ContentSHA256:      req.ContentSHA256,
		IdempotencyKey:     idempotencyKey,
		Fingerprint: relayFingerprint(req.OriginBus, req.MessageID, req.Sender, req.Broadcast,
			req.Recipients, req.TimestampUnixMilli, req.Size, req.ContentSHA256),
		// The advisory conversation id, carried onto the validated value. It is
		// EXCLUDED from Fingerprint (see the field doc): covering an unsigned,
		// per-route field would refuse honest duplicates.
		ConversationID: req.ConversationID,
	}

	// 13. VERIFY. The record above is the value a caller would act on, so it is
	// the value whose bytes are checked — re-derived from these exact fields,
	// never from a blob that arrived beside them (PROTOCOL.md §8.5). A failure
	// returns the ZERO RelayedMessage: there is no partially-trusted result.
	if err := VerifyRelayed(m, trust); err != nil {
		return RelayedMessage{}, err
	}
	return m, nil
}

// Forward re-encodes the message for onward relay, with THIS bus's hop appended
// to the path.
//
// Every other field is carried VERBATIM, INCLUDING THE SIGNATURE, THE SIGNED
// TIMESTAMP AND THE ORIGIN ATTESTATION. PROTOCOL.md §8.5: "a relay must forward
// the signed bytes verbatim — any normalisation on the path breaks verification
// at the far end". Nothing here re-derives, re-orders, re-hashes, re-encodes,
// re-signs or re-attests; the ONLY thing that changes on a hop is the bus path,
// which is outside both signatures and can never be inside them, because it
// GROWS on every hop.
//
// # "Verbatim" means the FIELD VALUES, and that is what makes it safe
//
// Forward re-emits values, never a cached byte string: there is no stored copy
// of the canonical encoding anywhere on this path, and this envelope does not
// carry one. It is safe precisely BECAUSE the far end re-derives the canonical
// bytes from these values with signing.Canonicalize (see CanonicalBytes) rather
// than trusting a blob we hand it. A transported blob would have to be trusted
// to correspond to the fields beside it — and a relay that shipped one could
// present one set of bytes to the verifier and a different set to the router,
// which is the whole class of bug PROTOCOL.md §8.5 forbids.
//
// The corollary is that the JSON layer is free to differ hop by hop: key order,
// number formatting, base64 padding and whitespace are all outside the signed
// bytes, so a hop that unmarshals and remarshals this envelope breaks nothing.
// Only a hop that changes a VALUE does, and that is a detected forgery.
//
// An EMPTY m.BusPath means this bus is the ORIGIN — the message has traversed
// nothing yet — and the result carries exactly our own hop. See AppendHop.
func (m RelayedMessage) Forward(localBusID string) (RelayRequest, error) {
	path, err := AppendHop(m.BusPath, localBusID)
	if err != nil {
		return RelayRequest{}, err
	}
	return RelayRequest{
		// THIS BUS STAMPS ITS OWN version, never echoing m.ProtocolVersion: egress
		// speaks the format this binary implements (WireVersion), and the version
		// is server-authoritative (invariant 1), not a value carried in from a
		// peer. On the wire today the two are equal — only 1 is accepted at ingest
		// — but stamping the constant keeps that true across a future bump.
		ProtocolVersion:    WireVersion,
		OriginBus:          m.OriginBus,
		MessageID:          m.OriginMessageID,
		Sender:             m.Sender,
		Broadcast:          m.Broadcast,
		Recipients:         append([]string(nil), m.Recipients...),
		BusPath:            path,
		TimestampUnixMilli: m.TimestampUnixMilli,
		OriginAttestation:  cloneAttestation(m.OriginAttestation),
		Signature:          append([]byte(nil), m.Signature...),
		Size:               len(m.Body),
		ContentSHA256:      m.ContentSHA256,
		Body:               append([]byte(nil), m.Body...),
		// VERBATIM, like the signed fields — but it is UNSIGNED (invariant 9), so
		// carrying it onward changes no signature. An onward hop lets the NEXT bus
		// track the same conversation keyed on THIS bus as its authenticated peer.
		ConversationID: m.ConversationID,
	}, nil
}

// relayKeyFitsIdemKey reports whether every well-formed message id is also a
// legal idempotency key, which check 6 of ValidateRelayRequest depends on.
//
// It exists so the dependency is EXECUTABLE rather than a claim in a comment:
// TestRelayIdempotencyKeyIsTheOriginMessageID calls it, so a future widening of
// ids.BusIDPattern that let a message id contain a byte outside
// idem.KeyCharset fails a test here instead of silently making relay
// undeliverable.
func relayKeyFitsIdemKey() error {
	if ids.MaxMessageIDLen > idem.MaxKeyLen {
		return fmt.Errorf("a message id is up to %d bytes but an idempotency key is at most %d, so the relay key rule cannot hold", ids.MaxMessageIDLen, idem.MaxKeyLen)
	}
	// The bus id charset (ids.BusIDPattern), plus the '-' separator and the
	// decimal sequence, is the exact byte set a message id can contain. Each
	// one is put through idem.ValidateKey itself rather than compared against
	// idem.KeyCharset's textual form, so this tracks the VALIDATOR and not a
	// documentation string that could drift from it.
	const messageIDBytes = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"
	for i := 0; i < len(messageIDBytes); i++ {
		b := messageIDBytes[i : i+1]
		if err := idem.ValidateKey(b); err != nil {
			return fmt.Errorf("byte %q may appear in a message id but is not a legal idempotency key byte (%s): %v", b, idem.KeyCharset, err)
		}
	}
	return nil
}

// relayFitsCanonicalFormat reports whether relay's own size caps are STRICTLY
// INSIDE the canonical signing format's, which SIGN-7's mandatory verification
// depends on.
//
// It exists for the same reason relayKeyFitsIdemKey does: the dependency is
// EXECUTABLE rather than a claim in a comment. If relay ever accepted an
// envelope that signing.Canonicalize would refuse ON SIZE, ValidateRelayRequest
// would pass every shape check and then fail verification with ErrUnsignable —
// so a legitimate, correctly-signed maximum-size message would be rejected as
// unsigned, and the operator would be told the peer sent no signature when in
// fact this bus's own limits had drifted past the format's. The failure would be
// attributed to the wrong party, which is the worst kind.
//
// The relationship also runs the other way round for safety: because relay's
// caps are the SMALLER pair, an envelope this package accepts can always be
// canonicalized, so verification never has to make an allocation decision of its
// own on peer-supplied sizes.
func relayFitsCanonicalFormat() error {
	if store.MaxRecipients > signing.MaxRecipients {
		return fmt.Errorf("relay accepts up to %d recipients but the canonical signing format carries at most %d, so a message this package accepts could not be canonicalized and its signature could never be checked", store.MaxRecipients, signing.MaxRecipients)
	}
	if store.MaxBodyBytes > signing.MaxBodyLen {
		return fmt.Errorf("relay accepts a body of up to %d bytes but the canonical signing format carries at most %d, so a message this package accepts could not be canonicalized and its signature could never be checked", store.MaxBodyBytes, signing.MaxBodyLen)
	}
	return nil
}
