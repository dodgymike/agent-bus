package client

import (
	"context"
	"encoding/json"
	"net/http"
)

// The three unauthenticated read-only routes. They are on the server's
// allow-list (internal/httpapi/authmw.go), so no session is needed.
const (
	routeHealthz   = "/healthz"
	routeInfo      = "/v1/info"
	routeDiscovery = "/v1/discovery"
)

// HealthStatus is the body of GET /healthz. The bus sends Status "ok" and
// nothing else.
type HealthStatus struct {
	Status string `json:"status"`
}

// BusInfo is the body of GET /v1/info: the bus id, its build version, its
// uptime, the path of the discovery document, and its client-API
// compatibility number.
//
// CompatVersion is 0 when the bus did not send compat_version: a bus built
// before PLUGIN-108. 0 means "unknown", not "incompatible"; see CompatVersion.
type BusInfo struct {
	BusID         string  `json:"bus_id"`
	Version       string  `json:"version"`
	UptimeSeconds float64 `json:"uptime_seconds"`
	Discovery     string  `json:"discovery"`
	CompatVersion int     `json:"compat_version,omitempty"`
}

// CompatVersion is the client-API compatibility number this client speaks
// (PLUGIN-108). A bus serves its own number as compat_version on GET
// /v1/info. Equal numbers mean a build difference between client and bus does
// not affect the client API; different numbers mean it may. The value is
// reserved from the Spec Server namespace `client-api-compat-version`, and the
// bump rule is in DECISIONS.md (2026-12-04, PLUGIN-108). It must equal
// internal/httpapi.CompatVersion in the same tree; a test in that package
// checks it.
const CompatVersion = 1

// DiscoveryDocument is the body of GET /v1/discovery, the bus's description
// of its own protocol.
//
// BusID is validated like every other id the bus returns. The other string
// fields are prose and are returned as the bus sent them: a caller that prints
// any of them to a terminal must pass them through TerminalSafe first.
type DiscoveryDocument struct {
	Service            string              `json:"service"`
	Description        string              `json:"description"`
	BusID              string              `json:"bus_id"`
	PathsAreRelativeTo string              `json:"paths_are_relative_to"`
	Steps              []string            `json:"steps"`
	Endpoints          []DiscoveryEndpoint `json:"endpoints"`
	Enrolment          DiscoveryEnrolment  `json:"enrolment"`
	Session            DiscoverySession    `json:"session"`
	Client             DiscoveryClient     `json:"client"`
	Limitations        []string            `json:"limitations"`
}

// DiscoveryEndpoint is one entry of the discovery document's endpoint list.
// Auth is "none" or "bearer".
type DiscoveryEndpoint struct {
	Name    string `json:"name"`
	Method  string `json:"method"`
	Path    string `json:"path"`
	Auth    string `json:"auth"`
	Purpose string `json:"purpose"`
}

// DiscoveryEnrolment describes enrolment on this bus. InviteRequired says an
// enrolment must carry an invite; InviteAccepted says a presented invite is
// redeemed. They are separate questions.
type DiscoveryEnrolment struct {
	InviteRequired bool   `json:"invite_required"`
	InviteAccepted bool   `json:"invite_accepted"`
	InviteNote     string `json:"invite_note"`
	YouSupply      string `json:"you_supply"`
	YouReceive     string `json:"you_receive"`
}

// DiscoverySession describes the session handshake. SigningContext is a note,
// not the signing prefix: the prefix is pinned in this package
// (SessionSigningContext) and is never taken from the bus.
type DiscoverySession struct {
	Model               string `json:"model"`
	LifetimeSeconds     int    `json:"lifetime_seconds"`
	RefreshAfterSeconds int    `json:"refresh_after_seconds"`
	AuthorizationHeader string `json:"authorization_header"`
	SigningContext      string `json:"signing_context"`
}

// DiscoveryClient names the client the bus expects agents to use.
type DiscoveryClient struct {
	Binary    string `json:"binary"`
	Build     string `json:"build"`
	GoPackage string `json:"go_package"`
	Note      string `json:"note"`
}

// Health calls GET /healthz.
//
// Health, Info and Discovery send no session token and work before enrolment:
// they need only the bus URL and its pinned fingerprint (Config.BusURL and
// Config.BusFingerprint, or a stored identity). The ROUTE is unauthenticated;
// the CONNECTION is not relaxed. It is the same pinned mutual-TLS transport
// every other call uses, so a bus presenting a certificate other than the
// pinned one is refused before any request is sent. The TUI embeds these
// calls (TUI-20) and `agent-busctl status` prints them.
//
// The returned Status is passed through as the bus sent it, after a charset
// check; the caller decides what a value other than "ok" means.
func (c *Client) Health(ctx context.Context) (HealthStatus, error) {
	const op = "health"
	var out HealthStatus
	if err := c.unauthenticatedGet(ctx, op, routeHealthz, &out); err != nil {
		return HealthStatus{}, err
	}
	if err := validateServerField(op, "health status", out.Status); err != nil {
		return HealthStatus{}, err
	}
	return out, nil
}

// Info calls GET /v1/info. See Health for the connection rules.
//
// BusID and Version are checked against the id alphabet; a value outside it
// fails the call with KindServer, so both are safe to print. A negative
// compat_version also fails with KindServer; an absent one is 0.
func (c *Client) Info(ctx context.Context) (BusInfo, error) {
	const op = "info"
	// /v1/info is the version probe, so it is the one response decoded
	// LENIENTLY about unknown fields (PLUGIN-108). The transport still decodes
	// strictly into a RawMessage, which refuses a non-JSON body and trailing
	// data; the object is then decoded with encoding/json's default rules, so
	// a field a later bus adds is ignored instead of failing the call. Strict
	// decoding here would make every new /v1/info field an incompatible change
	// for every older client, which is the skew this route exists to report.
	// Nothing unmodelled is kept or printed; bus_id and version are still
	// validated below.
	var raw json.RawMessage
	if err := c.unauthenticatedGet(ctx, op, routeInfo, &raw); err != nil {
		return BusInfo{}, err
	}
	var out BusInfo
	if err := json.Unmarshal(raw, &out); err != nil {
		return BusInfo{}, wrapError(KindServer, op,
			"the bus returned a /v1/info body that is not the expected JSON object",
			"check that --bus points at an agent-bus server and not at another service",
			err)
	}
	if err := validateServerField(op, "bus id", out.BusID); err != nil {
		return BusInfo{}, err
	}
	if err := validateServerField(op, "version", out.Version); err != nil {
		return BusInfo{}, err
	}
	// An absent compat_version decodes to 0 (a bus built before PLUGIN-108).
	// A negative value is not a number any bus sends.
	if out.CompatVersion < 0 {
		return BusInfo{}, newError(KindServer, op,
			"the bus returned a negative compat_version",
			"this is not a well-formed agent-bus response; check that --bus points at the bus you intended")
	}
	return out, nil
}

// Discovery calls GET /v1/discovery. See Health for the connection rules, and
// DiscoveryDocument for which fields are validated.
func (c *Client) Discovery(ctx context.Context) (DiscoveryDocument, error) {
	const op = "discovery"
	var out DiscoveryDocument
	if err := c.unauthenticatedGet(ctx, op, routeDiscovery, &out); err != nil {
		return DiscoveryDocument{}, err
	}
	if err := validateServerField(op, "bus id", out.BusID); err != nil {
		return DiscoveryDocument{}, err
	}
	return out, nil
}

// unauthenticatedGet performs a retryable GET with no bearer token through
// c.do, which is the pinned transport. It must not use authorizedRequest:
// these routes have to work before an identity exists.
func (c *Client) unauthenticatedGet(ctx context.Context, op, path string, out interface{}) error {
	ctx, cancel := c.contextWithTimeout(ctx)
	defer cancel()
	_, err := c.do(ctx, request{
		method: http.MethodGet,
		path:   path,
		op:     op,
		out:    out,
		// A GET that reads static or near-static state changes nothing, so
		// repeating it is safe.
		retryable: true,
	})
	return err
}
