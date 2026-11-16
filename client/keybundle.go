package client

// keybundle.go fetches and VERIFIES a bus-attested messaging-key bundle
// (CRYPTO-4): GET /v1/keys/bundle?agent_id=<fq-id>.
//
// # What is verified, with what, and by whom
//
// The bundle is an internal/attest.Attestation signed by the bus's BUS SIGNING
// key. It is verified by verifyAttestation (the verifier section at the end of this file, a pinned mirror of
// attest.Verify, held to it by TestKeyBundleMirrorMatchesAttest) against
// exactly ONE key: Identity.BusSigningPublicKey, which enrolment copied out of
// the INVITE (user decision 2026-11-16). The signature check is
// crypto/ed25519.Verify over the reserved v2 layout; nothing new (invariant 9).
//
// The client NEVER obtains the bus signing key from the bus. An identity whose
// credential holds none is REFUSED (KindConfig) before any request is sent;
// there is no fallback to "the key the bus says it has".
//
// # It never pins
//
// FetchKeyBundle reads the local trust store (the KeyRing) to COMPARE, and
// never writes it (CRYPTO-4 correction 2026-11-15: pinning is the user-run
// `trust add` command PLUGIN-62 adds). A pinned key that differs from the
// attested one is a hard failure (ErrKeyBundlePinMismatch), never a re-pin.
//
// It does not import internal/attest: client/doc.go and the TUI-24 module
// scope guard forbid internal/ imports from non-test client files. See
// the verifier section at the end of this file.

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// routeKeyBundle mirrors internal/httpapi.RouteKeyBundle.
const routeKeyBundle = "/v1/keys/bundle"

// The key-bundle exit codes (CRYPTO-4). Each was RESERVED in the Spec Server
// namespace `agentbusctl-exit-code` (15 and 16, 2026-11-16), not picked. Only
// `agent-busctl key-bundle` produces them, through the CLI's ExitCode()
// carrier, exactly as the artifact codes 10-14 in errors.go; no Kind maps to
// them.
const (
	// ExitKeyBundleInvalid: the bus answered with a bundle that does not
	// verify under the bus signing key from the invite — bad signature, a
	// different agent or bus than asked for, expired, or a lifetime beyond
	// attest.MaxAttestationLifetime (ErrKeyBundleInvalid).
	ExitKeyBundleInvalid = 15

	// ExitKeyBundlePinMismatch: the bundle verified, but the attested key
	// differs from the key already pinned for that agent in the local trust
	// store (ErrKeyBundlePinMismatch). Treat it as a possible substitution.
	ExitKeyBundlePinMismatch = 16
)

var (
	// ErrKeyBundleInvalid is carried by every verifyAttestation refusal. Branch
	// on this sentinel; matching a specific attest sentinel through the chain
	// is not part of the contract.
	ErrKeyBundleInvalid = errors.New("client: the key bundle does not verify under this bus's signing key")

	// ErrKeyBundlePinMismatch reports a verified bundle whose key differs from
	// the locally pinned one. It is never resolved automatically.
	ErrKeyBundlePinMismatch = errors.New("client: the bus-attested messaging key differs from the pinned key")

	// ErrNoBusSigningKey reports an identity whose credential holds no bus
	// signing key (enrolled before CRYPTO-4, or from an invite without one).
	ErrNoBusSigningKey = errors.New("client: this identity holds no bus signing key")
)

// KeyBundle is a VERIFIED messaging-key bundle. Every field comes from the
// attestation verifyAttestation accepted; nothing is copied from an unverified
// source.
type KeyBundle struct {
	// AgentID is the fully-qualified subject — the id the caller asked for,
	// which Verify required the attestation to name byte for byte.
	AgentID string `json:"agent_id"`

	// MessagingPublicKey is the attested Ed25519 messaging public key,
	// standard padded base64.
	MessagingPublicKey string `json:"messaging_public_key"`

	// Fingerprint is lowercase hex SHA-256 of the raw 32-byte key — the value
	// a human compares out of band before pinning it (PLUGIN-62). It is for
	// comparison only, never a key or MAC.
	Fingerprint string `json:"fingerprint"`

	// KeyEpoch is the bus's epoch for this binding (the agent's enrolment
	// epoch in Unix milliseconds). Covered by the signature; not enforced.
	KeyEpoch uint64 `json:"key_epoch"`

	// IssuedAt and NotAfter are the attestation's times, RFC3339 UTC.
	IssuedAt string `json:"issued_at"`
	NotAfter string `json:"not_after"`

	// Pinned is true when the local trust store already holds this exact key
	// for AgentID, false when it holds none. A DIFFERENT pinned key never
	// produces a KeyBundle; it is ErrKeyBundlePinMismatch.
	Pinned bool `json:"pinned"`
}

// MessagingKeyFingerprint returns lowercase hex SHA-256 of the raw key bytes.
// It is the fingerprint `agent-busctl key-bundle` prints and the one the
// trust commands compare against.
func MessagingKeyFingerprint(pub ed25519.PublicKey) string {
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:])
}

// decodeBusSigningPublicKey decodes a 44-character standard base64 Ed25519
// public key. The error never quotes the input.
func decodeBusSigningPublicKey(encoded string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, errors.New("it is not valid standard base64")
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("it decodes to %d bytes, and an Ed25519 public key is %d", len(raw), ed25519.PublicKeySize)
	}
	return ed25519.PublicKey(raw), nil
}

// FetchKeyBundle fetches the bus-attested messaging-key bundle for agentID
// (fully qualified, on THIS identity's bus), verifies it (verifyAttestation, the attest.Verify mirror)
// under the bus signing key stored from the invite, and compares it with any
// key already pinned locally. It never pins.
func (c *Client) FetchKeyBundle(ctx context.Context, agentID string) (KeyBundle, error) {
	const op = "key-bundle"
	bundle, pub, err := c.fetchAttestedKey(ctx, agentID)
	if err != nil {
		return KeyBundle{}, err
	}

	pinned, perr2 := c.keyRing().MessagingKey(agentID)
	switch {
	case errors.Is(perr2, ErrNoTrustedKey):
		return bundle, nil
	case perr2 != nil:
		// A damaged trust-store entry is NOT "unpinned": treating it so would
		// silently skip the one comparison that detects a substitution.
		return KeyBundle{}, wrapError(KindConfig, op,
			"cannot read the pinned messaging key for "+safeText(agentID, 60),
			"repair or remove that trust-store entry deliberately, then retry", perr2)
	case len(pinned) != len(pub) || subtle.ConstantTimeCompare(pinned, pub) != 1:
		return KeyBundle{}, &Error{
			Kind:    KindRejected,
			Op:      op,
			Message: "the bus attests messaging key " + bundle.Fingerprint + " for " + safeText(agentID, 60) + ", but the key pinned locally is " + MessagingKeyFingerprint(pinned),
			Remedy:  "do NOT re-pin automatically. Confirm with that agent's owner OUT OF BAND which key is genuine; only then change the pin deliberately",
			Err:     ErrKeyBundlePinMismatch,
		}
	}
	bundle.Pinned = true
	return bundle, nil
}

// fetchAttestedKey is FetchKeyBundle without the trust-store comparison: it
// fetches the bundle for agentID and returns it only if it verifies under the
// bus signing key from the invite. bundle.Pinned is always false. It never
// reads or writes the trust store; Read's key-change check (verify.go,
// PLUGIN-60) does its own comparison against the pin it already holds.
func (c *Client) fetchAttestedKey(ctx context.Context, agentID string) (KeyBundle, ed25519.PublicKey, error) {
	const op = "key-bundle"

	subjectBus, perr := qualifyingBusID(agentID)
	if perr != nil {
		return KeyBundle{}, nil, newError(KindUsage, op,
			"not a fully-qualified agent id: "+safeText(agentID, 60),
			"pass `<bus-id>.<agent-id>`; find it with `agent-busctl agents`")
	}

	cred, err := c.credential()
	if err != nil {
		return KeyBundle{}, nil, err
	}
	// This identity's own bus spelled in another letter case ("BUS-X.peer"
	// for bus-x) is refused here, with the id in the bus's own case, instead
	// of being reported below as an agent on another bus. It is refused, not
	// canonicalised: bus ids are compared exactly everywhere else (invariant
	// 2), and a caller's casing must never reach a request, a pin lookup or a
	// pin file name (task 5e00c719). Nothing is fetched or pinned.
	if subjectBus != cred.BusID && strings.EqualFold(subjectBus, cred.BusID) {
		return KeyBundle{}, nil, ownBusCaseError(op, agentID, subjectBus, cred.BusID)
	}
	// Checked BEFORE any request: without the invite's key there is nothing
	// this client may verify against, and asking the bus would only invite the
	// fallback this design forbids.
	if cred.BusSigningPublicKey == "" {
		return KeyBundle{}, nil, &Error{
			Kind:    KindConfig,
			Op:      op,
			Message: "identity " + cred.AgentID + " holds no bus signing key, so a key bundle cannot be verified",
			Remedy:  "this identity was enrolled from an invite that did not carry bus_signing_public_key (minted before CRYPTO-4) or without an invite; re-enrol from a fresh invite. The client never takes this key from the bus",
			Err:     ErrNoBusSigningKey,
		}
	}
	busKey, kerr := decodeBusSigningPublicKey(cred.BusSigningPublicKey)
	if kerr != nil {
		return KeyBundle{}, nil, &Error{
			Kind:    KindConfig,
			Op:      op,
			Message: "the stored bus signing key for " + cred.AgentID + " is damaged: " + kerr.Error(),
			Remedy:  "re-enrol from a fresh invite; do not hand-edit the credential store",
			Err:     ErrNoBusSigningKey,
		}
	}
	if subjectBus != cred.BusID {
		// The key we hold is THIS bus's, and a bus attests only its own agents.
		return KeyBundle{}, nil, newError(KindUsage, op,
			"agent "+safeText(agentID, 60)+" belongs to bus "+safeText(subjectBus, 60)+", not to "+cred.BusID+", the bus this identity is enrolled on",
			"a bus attests only its own agents; run this from an identity enrolled on that agent's bus")
	}

	ctx, cancel := c.contextWithTimeout(ctx)
	defer cancel()

	q := url.Values{}
	q.Set("agent_id", agentID)
	var a attestation
	if _, err := c.authorizedRequest(ctx, request{
		method:    http.MethodGet,
		path:      routeKeyBundle,
		query:     q,
		op:        op,
		out:       &a,
		retryable: true,
	}); err != nil {
		return KeyBundle{}, nil, classifyKeyBundleError(err)
	}

	pub, verr := verifyAttestation(busKey, a, agentID, cred.BusID, c.now())
	if verr != nil {
		// verifyAttestation bounds every value it quotes; the whole message
		// still goes through safeText because the attestation is bus-supplied.
		return KeyBundle{}, nil, &Error{
			Kind:    KindRejected,
			Op:      op,
			Message: "the bus's key bundle for " + safeText(agentID, 60) + " did not verify: " + safeText(verr.Error(), maxDetailBytes),
			Remedy:  "do NOT trust this key. The bundle is not signed by the bus signing key from your invite for this agent; report it to the operator and compare the key out of band",
			Err:     fmt.Errorf("%w: %v", ErrKeyBundleInvalid, verr),
		}
	}

	bundle := KeyBundle{
		AgentID:            agentID,
		MessagingPublicKey: base64.StdEncoding.EncodeToString(pub),
		Fingerprint:        MessagingKeyFingerprint(pub),
		KeyEpoch:           a.KeyEpoch,
		IssuedAt:           time.UnixMilli(a.IssuedAtUnixMilli).UTC().Format(time.RFC3339Nano),
		NotAfter:           time.UnixMilli(a.NotAfterUnixMilli).UTC().Format(time.RFC3339Nano),
	}
	return bundle, pub, nil
}

// CheckTrustPeerIDCase refuses, with a KindUsage error that names the correct
// spelling, a user-entered peer id that differs from a known spelling only in
// letter case (SIGN-9-FU-OWNBUS-CASE-REFUSAL). The Client trust methods call
// it before they write anything or make a request: TrustPeer, TrustPeerByKey
// and TrustPeerByFingerprint with pinning true, UntrustPeer with pinning
// false. `agent-busctl trust show`, which has no Client method, calls it
// directly with pinning false. DirKeyRing methods do not call it. Two
// spellings are known:
//
//   - this identity's bus, from the credential (server-minted). An id whose
//     bus half equals it only when case is ignored is refused with
//     ownBusCaseError. Exception, for show and remove only: when the trust
//     store holds an entry under exactly that spelling (one written by older
//     code), it is accepted, so it can be shown and removed. If the
//     credential cannot be read this check is skipped; the subcommand reports
//     the credential error itself if it needs one.
//   - an id the trust store holds as a pin or tombstone
//     (DirKeyRing.CaseVariants). This is the only source for another bus's
//     spelling. An id held under exactly its own spelling is accepted;
//     otherwise a held variant is suggested. A variant whose bus half is this
//     identity's bus in another case is never suggested. A cross-bus id held
//     under no case is taken as given.
//
// Ids are refused, never canonicalised: bus ids are case-sensitive and the
// caller's casing must not name a new pin or tombstone file. An id that is
// not fully qualified returns nil here, so each subcommand keeps its own
// message.
func (c *Client) CheckTrustPeerIDCase(agentID string, pinning bool) error {
	const op = "trust"
	subjectBus, perr := qualifyingBusID(agentID)
	if perr != nil {
		return nil
	}
	ownBus := ""
	if cred, err := c.credential(); err == nil {
		ownBus = cred.BusID
	}
	wrongOwnCase := func(bus string) bool {
		return ownBus != "" && bus != ownBus && strings.EqualFold(bus, ownBus)
	}
	exact, variants := false, []string(nil)
	if ring, ok := c.keyRing().(*DirKeyRing); ok {
		var err error
		if exact, variants, err = ring.CaseVariants(agentID); err != nil {
			return err
		}
	}
	if wrongOwnCase(subjectBus) && (pinning || !exact) {
		return ownBusCaseError(op, agentID, subjectBus, ownBus)
	}
	if exact {
		return nil
	}
	for _, v := range variants {
		vBus, _ := qualifyingBusID(v)
		if wrongOwnCase(vBus) {
			continue
		}
		return newError(KindUsage, op,
			"agent "+safeText(agentID, 60)+" is not in the trust store, but "+safeText(v, 60)+" is; the two differ only in letter case, and agent ids are case-sensitive",
			"did you mean "+safeText(v, 90)+"? Pass the id exactly as `agent-busctl trust list` prints it")
	}
	return nil
}

// ownBusCaseError is the usage error for an agent id whose bus half equals
// ownBus only when letter case is ignored. It names the id with the bus half
// replaced by ownBus, the server-minted spelling from the credential; the
// agent half is kept as given. agentID has passed qualifyingBusID, so its bus
// half is exactly subjectBus followed by '.'.
func ownBusCaseError(op, agentID, subjectBus, ownBus string) *Error {
	suggested := ownBus + agentID[len(subjectBus):]
	return newError(KindUsage, op,
		"agent "+safeText(agentID, 60)+" names bus "+safeText(subjectBus, 60)+", which is this identity's bus "+ownBus+" in a different letter case; bus ids are case-sensitive",
		"did you mean "+safeText(suggested, 90)+"? Pass the id exactly as `agent-busctl agents` prints it")
}

// classifyKeyBundleError rewrites the route's own refusals — every error
// carrying a key_bundle_* code, whatever its status — as KindRejected with a
// key-bundle message and remedy. Without it the transport's generic text is
// wrong here: an unlisted route's 404 reads as version skew ("the bus has no
// route"), and a 409 reads as an idempotency-key conflict, and this GET has no
// idempotency key. An uncoded 404 is left as version skew (an older bus).
//
// The code is the transport's regex-bounded value; the text below is fixed per
// code, so a hostile bus can choose at most which of these messages is shown
// and cannot change the error's kind beyond "rejected" or affect verification.
func classifyKeyBundleError(err error) error {
	var e *Error
	if !errors.As(err, &e) || !strings.HasPrefix(e.Code, "key_bundle_") {
		return err
	}
	out := *e
	out.Kind = KindRejected
	switch e.Code {
	case "key_bundle_no_messaging_key":
		out.Message = "the bus refused the key-bundle request (" + e.Code + "): that agent registered no messaging key at enrolment, so the bus has nothing to attest"
		out.Remedy = "that agent must re-enrol with a current agent-busctl; until then its messages cannot be verified"
	case "key_bundle_not_local":
		out.Message = "the bus refused the key-bundle request (" + e.Code + "): it attests only its own agents"
		out.Remedy = "run this from an identity enrolled on that agent's bus"
	case "key_bundle_unknown_agent":
		out.Message = "the bus refused the key-bundle request (" + e.Code + "): no agent with that id is enrolled on this bus"
		out.Remedy = "check the agent id with `agent-busctl agents`; an agent that has left is no longer attested"
	default:
		out.Message = "the bus refused the key-bundle request (" + e.Code + ")"
		out.Remedy = "check the agent id with `agent-busctl agents`"
	}
	return &out
}

// KeyBundleExitCode maps a FetchKeyBundle error to the CLI exit code: the two
// reserved key-bundle codes for the two verification failures, ExitCode for
// everything else.
func KeyBundleExitCode(err error) int {
	switch {
	case err == nil:
		return ExitOK
	case errors.Is(err, ErrKeyBundlePinMismatch):
		return ExitKeyBundlePinMismatch
	case errors.Is(err, ErrKeyBundleInvalid):
		return ExitKeyBundleInvalid
	default:
		return ExitCode(err)
	}
}

// ---------------------------------------------------------------------------
// THE ATTESTATION VERIFIER below is a PINNED MIRROR of internal/attest/canonical.go
// (Canonicalize) and internal/attest/attest.go (Verify), for CRYPTO-4's
// key-bundle verification.
//
// # Why a mirror and not an import
//
// The same reason client/canonical.go mirrors internal/signing: client/doc.go
// forbids this package from importing anything under internal/, and
// cmd/agent-busctl's TestBusctlNeverPrompts (check 1b, TUI-24) fails any
// non-test client file that does. So the layout and the checks are copied here,
// literal for literal, and TestKeyBundleMirrorMatchesAttest
// (client/keybundle_test.go) — a test file, which MAY import internal/ — pins
// them against internal/attest: identical canonical bytes for every
// single-field perturbation, attest.Sign output verifies here, and a table of
// accept/refuse cases covering each check below gets the same decision from
// both.
//
// One deliberate difference: the agent id's grammar is checked with
// qualifyingBusID (the client's permissive id check, see client/canonical.go)
// rather than ids.ParseAgentID. It cannot make the mirror ACCEPT anything
// attest refuses: acceptance still needs the requested id to equal the signed
// id byte for byte and a bus signature, and attest.Sign refuses to sign an id
// ParseAgentID rejects.
//
// # This is FRAMING, not cryptography (invariant 9)
//
// No construction is introduced. The layout is the RESERVED
// signing-format-version 2 (Context "agent-bus/bus-attest/2") that the bus
// already signs; the signature check is crypto/ed25519.Verify and nothing
// else. Divergence fails CLOSED: different bytes do not verify.

// attestContext mirrors internal/attest.Context.
const attestContext = "agent-bus/bus-attest/2"

// attestClockSkewAllowance mirrors internal/attest.ClockSkewAllowance.
const attestClockSkewAllowance = 5 * time.Minute

// attestMaxLifetime mirrors internal/attest.MaxAttestationLifetime
// (idem.PeerOutageBudget, 24h, + ClockSkewAllowance).
const attestMaxLifetime = 24*time.Hour + attestClockSkewAllowance

// maxAttestAgentIDBytes bounds the requested agent id before a refusal quotes
// it. It mirrors internal/ids.MaxAgentIDLen (150), the bound attest.Verify
// applies; TestKeyBundleMirrorMatchesAttest pins the two equal.
const maxAttestAgentIDBytes = 150

// attestation mirrors internal/attest.Attestation, json tags included: it is
// the wire body of GET /v1/keys/bundle.
type attestation struct {
	AgentID            string `json:"agent_id"`
	MessagingPublicKey []byte `json:"messaging_public_key"`
	KeyEpoch           uint64 `json:"key_epoch"`
	IssuedAtUnixMilli  int64  `json:"issued_at_unix_ms"`
	NotAfterUnixMilli  int64  `json:"not_after_unix_ms"`
	Signature          []byte `json:"signature"`
}

// The attestation refusals. Their text names the same check attest's
// sentinels name, so a log reads the same on both ends.
var (
	errAttestInvalid          = errors.New("attestation cannot be canonicalized")
	errAttestAgentIDMismatch  = errors.New("the attestation names a different agent than the one asked for")
	errAttestOriginBus        = errors.New("the attestation's subject belongs to a different bus")
	errAttestVerify           = errors.New("attestation signature does not verify under the bus signing key")
	errAttestExpired          = errors.New("attestation has expired")
	errAttestLifetimeExceeded = errors.New("attestation validity window exceeds the maximum permitted lifetime")
)

// canonicalAttestation mirrors attest.Canonicalize: six fields, every
// variable-length one uint32-length-prefixed, integers big-endian.
func canonicalAttestation(a attestation) ([]byte, error) {
	if _, err := qualifyingBusID(a.AgentID); err != nil {
		return nil, fmt.Errorf("%w: agent id: %v", errAttestInvalid, err)
	}
	if len(a.MessagingPublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: messaging public key is %d bytes, want %d", errAttestInvalid, len(a.MessagingPublicKey), ed25519.PublicKeySize)
	}
	if a.IssuedAtUnixMilli <= 0 || a.NotAfterUnixMilli <= 0 || a.NotAfterUnixMilli <= a.IssuedAtUnixMilli {
		return nil, fmt.Errorf("%w: issued-at %d / not-after %d are not positive and ordered", errAttestInvalid, a.IssuedAtUnixMilli, a.NotAfterUnixMilli)
	}
	out := make([]byte, 0, 4+len(attestContext)+4+len(a.AgentID)+4+len(a.MessagingPublicKey)+24)
	out = appendLenPrefixed(out, []byte(attestContext))
	out = appendLenPrefixed(out, []byte(a.AgentID))
	out = appendLenPrefixed(out, a.MessagingPublicKey)
	out = appendUint64(out, a.KeyEpoch)
	out = appendUint64(out, uint64(a.IssuedAtUnixMilli))
	out = appendUint64(out, uint64(a.NotAfterUnixMilli))
	return out, nil
}

// verifyAttestation mirrors attest.Verify for ONE pinned key, in the same
// order: pin, clock, subject bound, snapshot, signature length, canonicalize,
// agent id, bus, ed25519.Verify, expiry, lifetime ceiling. It returns the
// snapshotted key the signature covered, or an error and nil.
func verifyAttestation(pin ed25519.PublicKey, a attestation, wantAgentID, wantBus string, now time.Time) (ed25519.PublicKey, error) {
	if len(pin) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("the pinned bus signing key is %d bytes, want %d", len(pin), ed25519.PublicKeySize)
	}
	if now.IsZero() {
		return nil, errors.New("no verification clock")
	}
	if len(wantAgentID) > maxAttestAgentIDBytes {
		return nil, fmt.Errorf("%w: the requested agent id is oversized", errAttestInvalid)
	}

	checked := a
	checked.MessagingPublicKey = append([]byte(nil), a.MessagingPublicKey...)
	checked.Signature = append([]byte(nil), a.Signature...)

	if len(checked.Signature) != ed25519.SignatureSize {
		return nil, fmt.Errorf("%w: signature is %d bytes, want %d", errAttestInvalid, len(checked.Signature), ed25519.SignatureSize)
	}
	canonical, err := canonicalAttestation(checked)
	if err != nil {
		return nil, err
	}
	if len(checked.AgentID) != len(wantAgentID) || subtle.ConstantTimeCompare([]byte(checked.AgentID), []byte(wantAgentID)) != 1 {
		return nil, fmt.Errorf("%w: it names %q, the request was for %q", errAttestAgentIDMismatch, safeText(checked.AgentID, 60), safeText(wantAgentID, 60))
	}
	subjectBus, _ := qualifyingBusID(checked.AgentID)
	if subjectBus != wantBus {
		return nil, fmt.Errorf("%w: %q is on bus %q, want %q", errAttestOriginBus, safeText(checked.AgentID, 60), safeText(subjectBus, 60), safeText(wantBus, 60))
	}
	if !ed25519.Verify(pin, canonical, checked.Signature) {
		return nil, fmt.Errorf("%w: subject %q", errAttestVerify, safeText(checked.AgentID, 60))
	}
	notAfter := time.UnixMilli(checked.NotAfterUnixMilli)
	if now.Add(-attestClockSkewAllowance).After(notAfter) {
		return nil, fmt.Errorf("%w: not-after %s, now %s", errAttestExpired, notAfter.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	if remaining := notAfter.Sub(now); remaining > attestMaxLifetime {
		return nil, fmt.Errorf("%w: remaining %s exceeds %s", errAttestLifetimeExceeded, remaining, attestMaxLifetime)
	}
	return ed25519.PublicKey(checked.MessagingPublicKey), nil
}
