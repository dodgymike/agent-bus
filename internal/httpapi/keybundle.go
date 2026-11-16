package httpapi

// keybundle.go serves GET /v1/keys/bundle (CRYPTO-4): the bus-attested
// messaging-key bundle for one fully-qualified agent id on THIS bus.
//
// # What it returns, and what signs it
//
// The body IS an internal/attest.Attestation — the same artefact, field names,
// canonical bytes (Context "agent-bus/bus-attest/2", the reserved
// signing-format-version 2) and signing key (the BUS SIGNING key,
// buscert.Material.SigningPrivateKey) the relay egress already mints for every
// relayed message (cmd/agent-bus/relayegress.go). Nothing here builds bytes or
// calls crypto/ed25519 directly: attest.Sign is the only signing call
// (invariant 9). A client verifies it with attest.Verify against the bus
// signing public key it took from its INVITE (client/keybundle.go) — never a
// key this or any other route serves.
//
// # Authentication (invariant 3)
//
// The route is registered through s.route behind the default-deny
// authMiddleware and is NOT on unauthenticatedRoutes, so an unenrolled caller
// is answered 401 by the middleware before this handler runs.
//
// # Roster enumeration: no new scoping, no extra rate limit — decided
//
// Any authenticated agent can already list every agent id on this bus through
// GET /v1/agents, so answering "is X enrolled here" adds no information an
// enrolled caller lacks. The other new datum is the messaging PUBLIC key, which
// is public by design: its whole purpose is to be handed to peers. The route is
// therefore not participant-scoped and carries no per-agent rate limit beyond
// what every authenticated route has; the cost per request is one roster
// lookup and one Ed25519 signature. Recorded in DECISIONS.md (CRYPTO-4).

import (
	"crypto/ed25519"
	"net/http"

	"github.com/dodgymike/agent-bus/internal/attest"
	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/signing"
)

// RouteKeyBundle is GET /v1/keys/bundle?agent_id=<bus-id>.<agent-id>.
const RouteKeyBundle = "/v1/keys/bundle"

// KeyBundleLifetime is how long a served bundle is valid: not_after =
// issued_at + KeyBundleLifetime.
//
// It is auth.SessionLifetime — the longest a session that fetched the bundle
// can itself live (invariant 3) — rather than a new number. A bundle is fetched
// and verified in one round trip and is not forwarded by anyone, so the relay
// retention window the egress uses (relay.RetryHorizonCeiling) does not apply.
// It is well inside attest.MaxAttestationLifetime, so attest.Verify's
// lifetime ceiling never refuses an honest bundle.
const KeyBundleLifetime = auth.SessionLifetime

// Stable ErrorResponse.Code values for GET /v1/keys/bundle (CONTRACTS-HTTP.md).
const (
	// CodeKeyBundleNotLocal: the agent id names a different bus. A bus may
	// attest only its own agents (attest.Sign refuses anything else).
	CodeKeyBundleNotLocal = "key_bundle_not_local"

	// CodeKeyBundleUnknownAgent: no agent with this id is enrolled on this bus
	// (never enrolled, or has left).
	CodeKeyBundleUnknownAgent = "key_bundle_unknown_agent"

	// CodeKeyBundleNoMessagingKey: the agent is enrolled but registered no
	// messaging public key at enrolment, so there is nothing to attest. The
	// remedy is for that agent to re-enrol with a current client; the bus never
	// fabricates a key.
	CodeKeyBundleNoMessagingKey = "key_bundle_no_messaging_key"
)

// KeyBundleRoster is the one roster read the route needs. *auth.WALRoster and
// *auth.MemoryRoster satisfy it.
type KeyBundleRoster interface {
	Get(agentID string) (auth.RosterEntry, bool)
}

// KeyBundleOptions wires GET /v1/keys/bundle. Both fields are required; with
// either missing, or a signing key of the wrong length, the route is NOT
// mounted and the omission is logged at ERROR (see mountKeyBundle).
type KeyBundleOptions struct {
	// SigningKey is this bus's BUS SIGNING private key
	// (buscert.Material.SigningPrivateKey). It is NOT the TLS key. Its public
	// half is also what the online invite mint puts in the blob as
	// bus_signing_public_key.
	SigningKey ed25519.PrivateKey

	// Roster is the live enrolment roster, read on every request so a removed
	// agent stops being attested immediately.
	Roster KeyBundleRoster
}

// copyKeyBundleOptions returns a private copy of o, signing key bytes
// included, or nil.
func copyKeyBundleOptions(o *KeyBundleOptions) *KeyBundleOptions {
	if o == nil {
		return nil
	}
	cp := *o
	cp.SigningKey = append(ed25519.PrivateKey(nil), o.SigningKey...)
	return &cp
}

// keyBundleUsable reports whether o can serve the route.
func keyBundleUsable(o *KeyBundleOptions) bool {
	return o != nil && o.Roster != nil && len(o.SigningKey) == signing.PrivateKeySize
}

// busSigningPublicKey returns the public half of the configured bus signing
// key, or nil when none is usable.
func (s *Server) busSigningPublicKey() ed25519.PublicKey {
	if !keyBundleUsable(s.keyBundles) {
		return nil
	}
	pub, ok := s.keyBundles.SigningKey.Public().(ed25519.PublicKey)
	if !ok {
		return nil
	}
	return pub
}

// mountKeyBundle registers GET /v1/keys/bundle, or logs why it did not.
func (s *Server) mountKeyBundle(mux *http.ServeMux) {
	if s.keyBundles == nil {
		return
	}
	if !keyBundleUsable(s.keyBundles) {
		// The key's LENGTH is reported, never the key.
		s.log.Error("NOT mounting the key-bundle route: it needs the enrolment roster and a bus signing key of exactly 64 bytes",
			"route", RouteKeyBundle,
			"roster_wired", s.keyBundles.Roster != nil,
			"signing_key_bytes", len(s.keyBundles.SigningKey),
			"remedy", "set httpapi.Options.KeyBundles from buscert.Material.SigningPrivateKey and the auth roster",
		)
		return
	}
	s.route(mux, RouteKeyBundle, s.handleKeyBundle)
}

// handleKeyBundle serves GET /v1/keys/bundle?agent_id=<fq-id>.
func (s *Server) handleKeyBundle(w http.ResponseWriter, r *http.Request) {
	if !s.requireGET(w, r) {
		return
	}
	caller := AgentIDFromContext(r.Context())
	if caller == "" {
		// Unreachable behind authMiddleware; refused rather than assumed.
		s.log.Error("the key-bundle route was reached with no authenticated principal",
			"request_id", RequestIDFromContext(r.Context()),
		)
		s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "authentication required")
		return
	}

	subject := r.URL.Query().Get("agent_id")
	if subject == "" {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: "agent_id is required: pass the fully-qualified <bus-id>.<agent-id>"})
		return
	}
	// ids.ParseAgentID bounds the id (ids.MaxAgentIDLen) and refuses an
	// unqualified or malformed one (invariant 2). It does not echo an
	// oversized value, and nothing below echoes the raw parameter.
	subjectBus, _, _, err := ids.ParseAgentID(subject)
	if err != nil {
		s.writeJSON(w, r, http.StatusBadRequest, ErrorResponse{Error: "agent_id is not a fully-qualified <bus-id>.<agent-id>"})
		return
	}
	busID := s.identity.BusID()
	if subjectBus != busID {
		s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{
			Error: "this bus attests only its own agents; ask the bus that agent belongs to",
			Code:  CodeKeyBundleNotLocal,
		})
		return
	}

	entry, ok := s.keyBundles.Roster.Get(subject)
	if !ok {
		s.writeJSON(w, r, http.StatusNotFound, ErrorResponse{
			Error: "no agent with that id is enrolled on this bus",
			Code:  CodeKeyBundleUnknownAgent,
		})
		return
	}
	if len(entry.MessagingPublicKey) != signing.PublicKeySize {
		// A legitimate state: the messaging key is optional at enrolment. Never
		// fabricate one and never serve an unsigned bundle.
		s.writeJSON(w, r, http.StatusConflict, ErrorResponse{
			Error: "that agent registered no messaging key at enrolment, so this bus has nothing to attest; it must re-enrol with a current agent-busctl",
			Code:  CodeKeyBundleNoMessagingKey,
		})
		return
	}

	// key_epoch is the ENROLMENT EPOCH in Unix milliseconds — the same rule
	// the relay egress applies (cmd/agent-bus/relayegress.go attest,
	// DECISIONS.md 2026-08-15), so a peer and a local client see the same epoch
	// for the same binding. A zero or pre-1970 epoch is 0, never a wrapped cast.
	var epoch uint64
	if ms := entry.Epoch.UnixMilli(); ms > 0 {
		epoch = uint64(ms)
	}
	issuedAt := s.now()
	a, err := attest.Sign(s.keyBundles.SigningKey, busID, subject, entry.MessagingPublicKey, epoch, issuedAt, issuedAt.Add(KeyBundleLifetime))
	if err != nil {
		s.log.Error("minting a key bundle failed",
			"request_id", RequestIDFromContext(r.Context()),
			"subject", subject,
			"err", err,
		)
		s.writeJSON(w, r, http.StatusInternalServerError, ErrorResponse{Error: "internal error"})
		return
	}
	s.log.Debug("served a key bundle",
		"request_id", RequestIDFromContext(r.Context()),
		"caller", caller,
		"subject", subject,
		"key_epoch", epoch,
	)
	s.writeJSON(w, r, http.StatusOK, a)
}
