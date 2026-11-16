package client

// SIGN-9-FU-XBUS-PIN: pinning a messaging key for an agent on ANOTHER bus.
//
// A bus attests only its own agents (FetchKeyBundle), so the bus-attested path
// (TrustPeerByFingerprint, PLUGIN-62) cannot pin a sender on another bus. User
// decision 2026-11-16 ("User supplies the key"): the remote agent's owner gives
// BOTH the public key and its fingerprint out of band, from their
// `agent-busctl whoami`; the client checks that the key has that fingerprint
// and pins it through DirKeyRing.PinIfAbsent. No bus is contacted.
//
// Invariant 9: nothing here is crypto. The key is decoded (strict standard
// base64, exact length) and fingerprinted with MessagingKeyFingerprint
// (crypto/sha256); the comparison is of public values.

import (
	"encoding/base64"
	"strings"
)

// PeerTrustSource says where the key pinned by `trust add` came from. It is
// the "source" field of PeerTrustResult (CONTRACTS-CLI.md).
type PeerTrustSource string

const (
	// TrustSourceBusAttested: the key was fetched from this identity's own bus
	// and verified under the bus signing key from the invite
	// (TrustPeerByFingerprint).
	TrustSourceBusAttested PeerTrustSource = "bus_attested"

	// TrustSourceUserSupplied: the key was given by the user, from the remote
	// agent's owner, for an agent on another bus (TrustPeerByKey). No bus
	// vouched for it.
	TrustSourceUserSupplied PeerTrustSource = "user_supplied"
)

// ParseMessagingPublicKey strictly decodes a user-supplied messaging public
// key: standard base64 with padding, no whitespace of any kind (the stdlib
// decoder skips '\r' and '\n' even in Strict mode, so they are refused here
// first), and exactly MessagingPublicKeySize bytes. Nothing is trimmed. The
// error never quotes the input.
func ParseMessagingPublicKey(s string) ([]byte, error) {
	const remedy = "pass the messaging public key exactly as the agent's owner's `agent-busctl whoami` prints it (messaging_public_key): 44 characters of standard base64, no spaces or line breaks"
	if s == "" {
		return nil, usagef("trust", remedy, "the messaging public key is empty")
	}
	if strings.ContainsAny(s, " \t\r\n\v\f") {
		return nil, usagef("trust", remedy, "the messaging public key contains whitespace")
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(s)
	if err != nil {
		return nil, usagef("trust", remedy, "the messaging public key is not valid standard base64")
	}
	if len(raw) != MessagingPublicKeySize {
		return nil, usagef("trust", remedy, "a messaging public key is %d bytes, got %d", MessagingPublicKeySize, len(raw))
	}
	return raw, nil
}

// TrustPeerByKey pins publicKey (standard base64) for agentID, an agent on a
// DIFFERENT bus from this identity's, only if MessagingKeyFingerprint of the
// key equals fingerprint. Both values come from the agent's owner out of band.
// It is `agent-busctl trust add <id> --public-key <b64> --fingerprint <hex>`
// (SIGN-9-FU-XBUS-PIN). It never contacts a bus.
//
// Errors, in order, and nothing is written on any of them:
//   - not a fully-qualified id, a malformed fingerprint or key: KindUsage;
//   - an id that differs only in letter case from this identity's bus or from
//     an id the store holds: KindUsage (CheckTrustPeerIDCase, pinning true);
//   - no usable credential: the credential error (KindConfig);
//   - agentID on THIS identity's bus: KindUsage. A same-bus agent is pinned
//     only through the bus-attested path (TrustPeerByFingerprint); this
//     function is not a second, weaker route for it;
//   - a key whose fingerprint differs: wraps ErrTrustFingerprintMismatch;
//   - a different key already pinned: wraps ErrPinConflict (PinIfAbsent).
//
// TrustExitCode maps them to the CLI's exit codes (2, 3, 17, 16).
func (c *Client) TrustPeerByKey(agentID, publicKey, fingerprint string) (PeerTrustResult, error) {
	const op = "trust"
	ring, ok := c.keyRing().(*DirKeyRing)
	if !ok {
		return PeerTrustResult{}, newError(KindConfig, op,
			"this client's trust store is not a local directory and cannot be written to",
			"the embedding program supplied its own KeyRing; add the key there instead")
	}
	subjectBus, qerr := qualifyingBusID(agentID)
	if qerr != nil {
		return PeerTrustResult{}, newError(KindUsage, op,
			"not a fully-qualified agent id: "+safeText(agentID, 60),
			"pass `<bus-id>.<agent-id>`, exactly as the agent's owner's `agent-busctl whoami` prints it")
	}
	want, err := ParseMessagingKeyFingerprint(fingerprint)
	if err != nil {
		return PeerTrustResult{}, err
	}
	raw, err := ParseMessagingPublicKey(publicKey)
	if err != nil {
		return PeerTrustResult{}, err
	}
	if err := c.CheckTrustPeerIDCase(agentID, true); err != nil {
		return PeerTrustResult{}, err
	}
	cred, err := c.credential()
	if err != nil {
		return PeerTrustResult{}, err
	}
	id := safeText(agentID, 60)
	// CheckTrustPeerIDCase above already refuses a wrong-case own bus when
	// the credential is readable; this is the refusal for the exact own bus,
	// and stays case-insensitive as a second check (sameBusIgnoringCase).
	if sameBusIgnoringCase(subjectBus, cred.BusID) {
		return PeerTrustResult{}, newError(KindUsage, op,
			"--public-key is accepted only for an agent on another bus; "+id+" is on "+cred.BusID+", the bus this identity is enrolled on",
			"pin a same-bus agent with the bus-attested key: `agent-busctl trust add "+id+" --fingerprint <hex>` (no --public-key), using the fingerprint the agent's owner gave you")
	}
	got := MessagingKeyFingerprint(raw)
	if got != want {
		return PeerTrustResult{}, &Error{
			Kind:    KindRejected,
			Op:      op,
			Message: "the supplied messaging key for " + id + " has fingerprint " + got + ", not " + want + "; nothing was pinned",
			Remedy:  "do NOT pin this key. Ask the agent's owner to re-send both values from `agent-busctl whoami` (messaging_public_key and messaging_key_fingerprint); one of them was copied wrongly or substituted",
			Err:     ErrTrustFingerprintMismatch,
		}
	}
	pr, err := ring.PinIfAbsent(agentID, raw)
	if err != nil {
		return PeerTrustResult{}, err
	}
	return peerTrustResult(ring, agentID, TrustSourceUserSupplied, pr)
}

// sameBusIgnoringCase reports whether subjectBus is ownBus when letter case
// is ignored. It must stay case-insensitive: BusIDPattern admits A-Z, and on a
// case-insensitive file system (macOS, Windows defaults) the pin file for
// "BUS-X.peer-1" is the pin file for "bus-x.peer-1". An exact compare would
// let --public-key pin a same-bus agent without bus attestation
// (SIGN-9-FU-XBUS-PIN security review, MEDIUM). TestSameBusIgnoringCase
// asserts it.
func sameBusIgnoringCase(subjectBus, ownBus string) bool {
	return strings.EqualFold(subjectBus, ownBus)
}

// peerTrustResult builds the PeerTrustResult for a successful PinIfAbsent.
// On already_pinned it reads the tombstone, because PinIfAbsent does not
// consult it when a pin is held, so a retry after a lost key_change result
// would otherwise drop the previous fingerprint (PLUGIN-76 DECISIONS).
func peerTrustResult(ring *DirKeyRing, agentID string, source PeerTrustSource, pr PinResult) (PeerTrustResult, error) {
	res := PeerTrustResult{
		AgentID:             agentID,
		Outcome:             pr.Outcome,
		Source:              source,
		PublicKey:           pr.Pinned.PublicKey,
		Fingerprint:         pr.Fingerprint,
		PreviousFingerprint: pr.PreviousFingerprint,
		RemovedBefore:       pr.Outcome == PinKeyChange || pr.Outcome == PinReinstated,
	}
	if pr.Outcome == PinAlreadyPinned {
		prev, removed, terr := ring.Tombstone(agentID)
		if terr != nil {
			return PeerTrustResult{}, terr
		}
		res.RemovedBefore, res.PreviousFingerprint = removed, prev
	}
	return res, nil
}
