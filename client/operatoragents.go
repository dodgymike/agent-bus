package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"time"
)

// Operator actions on ONE ENROLLED AGENT (AUTH-7): the client half of the
// per-agent routes in internal/httpapi/operatoragents.go. AUTH-7 adds the
// session clear; removing an agent (ADMIN-11) is expected to add its method
// here.

const routeOperatorAgentClearSessions = "/v1/operator/agents/sessions/clear"

// operatorClearSessionsOp names this operation in *Error.Op.
const operatorClearSessionsOp = "operator agent clear-sessions"

// Stable reason codes on the per-agent routes. They mirror internal/httpapi's
// CodeAgentUnknown and CodeIdempotencyKeyReused as literals (this package
// must not import internal/).
const (
	// ErrorCodeAgentUnknown: no agent with that id is enrolled on the bus.
	// HTTP 404, KindRejected; `agent-bus operator agent clear-sessions` exits
	// 18. Nothing was changed.
	ErrorCodeAgentUnknown = "agent_unknown"

	// ErrorCodeIdempotencyKeyReused: this operator already used the key for a
	// different agent. HTTP 409, KindRejected; `agent-bus operator agent
	// clear-sessions` exits 19. Nothing was changed.
	ErrorCodeIdempotencyKeyReused = "idempotency_key_reused"
)

// ErrClearSessionsKeyReused is wrapped when the bus refuses a clear because
// the idempotency key was already used for a different agent.
var ErrClearSessionsKeyReused = errors.New("client: the idempotency key was already used for a session clear of a different agent")

// maxClearSessionsAttempts bounds the requests one ClearAgentSessions call
// sends. Every attempt carries the SAME idempotency key, so a resend after a
// lost response returns the first clear's result and drops nothing new
// (invariant 10).
const maxClearSessionsAttempts = 3

// OperatorSessionsCleared is ClearAgentSessions' result. It carries counts,
// never a token.
type OperatorSessionsCleared struct {
	AgentID string `json:"agent_id"`

	// ActiveSessionsCleared counts dropped live credentials;
	// PendingChallengesCleared counts dropped unsigned challenges. Both 0 is a
	// success: the agent held none.
	ActiveSessionsCleared    int `json:"active_sessions_cleared"`
	PendingChallengesCleared int `json:"pending_challenges_cleared"`

	// ClearedAt is when the ORIGINAL clear ran.
	ClearedAt time.Time `json:"cleared_at"`

	// Replayed is true when the bus had already applied a clear under this
	// idempotency key: the counts are the original's and nothing more was
	// dropped.
	Replayed bool `json:"replayed"`

	// IdempotencyKey is the key the clear was sent under, generated or given.
	IdempotencyKey string `json:"idempotency_key"`

	// Attempts is how many requests were sent.
	Attempts int `json:"attempts"`
}

type operatorClearSessionsRequest struct {
	AgentID        string `json:"agent_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

type operatorClearSessionsWire struct {
	AgentID                  string `json:"agent_id"`
	ActiveSessionsCleared    int    `json:"active_sessions_cleared"`
	PendingChallengesCleared int    `json:"pending_challenges_cleared"`
	ClearedAt                string `json:"cleared_at"`
	Replayed                 bool   `json:"replayed"`
}

// newClearSessionsKey generates an idempotency key: 16 bytes of crypto/rand,
// hex, inside the bus's [A-Za-z0-9._-]{1,128} alphabet.
func newClearSessionsKey() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", wrapError(KindInternal, operatorClearSessionsOp,
			"cannot generate an idempotency key: the system random source failed", "", err)
	}
	return "opclear-" + hex.EncodeToString(buf[:]), nil
}

// ClearAgentSessions drops every pending and active session of one agent on
// the RUNNING bus. The agent stays enrolled: its next request with an old
// token is refused 401 and it re-handshakes with its own key.
//
// agentID must be the fully-qualified id, "<bus-id>.<name>-<n>" (invariant
// 2). idempotencyKey may be empty, in which case one is generated; it is
// returned on the result and on every *Error, so a caller can repeat the call
// with the same key to learn whether the clear happened.
//
// Clearing an agent that holds no sessions succeeds with zero counts. A
// network failure is retried under the same key. An agent the bus does not
// have is refused with Code ErrorCodeAgentUnknown; a key already used for a
// different agent wraps ErrClearSessionsKeyReused.
func (o *Operator) ClearAgentSessions(ctx context.Context, agentID, idempotencyKey string) (OperatorSessionsCleared, error) {
	const op = operatorClearSessionsOp
	if _, _, ok := splitQualifiedID(agentID); !ok || strings.TrimSpace(agentID) != agentID || strings.ContainsAny(agentID, " \t\r\n") {
		return OperatorSessionsCleared{}, usagef(op,
			"pass the fully-qualified id `<bus-id>.<name>-<n>`, as `agent-busctl agents` lists it",
			"the agent id %q is not fully qualified", safeText(agentID, 60))
	}
	key := idempotencyKey
	if key == "" {
		var err error
		if key, err = newClearSessionsKey(); err != nil {
			return OperatorSessionsCleared{}, err
		}
	} else if err := validateIdempotencyKey(op, key); err != nil {
		return OperatorSessionsCleared{}, err
	}

	ctx, cancel := o.withTimeout(ctx)
	defer cancel()

	req := operatorClearSessionsRequest{AgentID: agentID, IdempotencyKey: key}
	var lastErr *Error
	for attempt := 1; attempt <= maxClearSessionsAttempts; attempt++ {
		var body operatorClearSessionsWire
		err := o.authed(ctx, op, http.MethodPost, routeOperatorAgentClearSessions, req, &body)
		if err == nil {
			out, verr := body.decode(op, agentID)
			if verr != nil {
				verr.IdempotencyKey = key
				return OperatorSessionsCleared{}, verr
			}
			out.IdempotencyKey = key
			out.Attempts = attempt
			return out, nil
		}
		e := annotateClearSessionsError(err, key)
		lastErr = e
		if !clearSessionsRetryable(e) || attempt == maxClearSessionsAttempts {
			break
		}
		wait := inviteMintBackoff << uint(attempt-1)
		if e.retryAfter > 0 {
			wait = e.retryAfter
		}
		if wait > maxInviteMintBackoff {
			wait = maxInviteMintBackoff
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return OperatorSessionsCleared{}, e
		case <-t.C:
		}
	}
	return OperatorSessionsCleared{}, lastErr
}

// clearSessionsRetryable resends only when the first request may or may not
// have reached the bus (a network failure), or the bus asked for a retry with
// Retry-After. The key makes either safe.
func clearSessionsRetryable(e *Error) bool {
	if e.Kind == KindNetwork {
		if errors.Is(e, context.DeadlineExceeded) || errors.Is(e, context.Canceled) {
			return false
		}
		return !isPinError(e) && !isCertificateError(e)
	}
	return e.Status == http.StatusServiceUnavailable && e.retryAfter > 0
}

// annotateClearSessionsError says which refusal this is and what to do, and
// records the key on every error. A 404 carrying ErrorCodeAgentUnknown is the
// bus saying "no such agent", not "no such route", so it is KindRejected
// rather than the KindVersionSkew operatorStatusError gives every operator 404.
func annotateClearSessionsError(err error, key string) *Error {
	var e *Error
	if !errors.As(err, &e) {
		e = wrapError(KindInternal, operatorClearSessionsOp, err.Error(), "", err)
	}
	e.IdempotencyKey = key
	switch {
	case e.Status == http.StatusNotFound && e.Code == ErrorCodeAgentUnknown:
		e.Kind = KindRejected
		e.Message = "the bus has no enrolled agent with that id; nothing was changed"
		e.Remedy = "check the fully-qualified id against `agent-busctl agents` run by an agent on that bus"
	case e.Status == http.StatusNotFound:
		e.Kind = KindVersionSkew
		e.Message = "the bus does not serve the operator session-clear route (" + routeOperatorAgentClearSessions + ")"
		e.Remedy = "the bus predates AUTH-7; upgrade the bus, or restart it to drop every session"
	case e.Status == http.StatusConflict && e.Code == ErrorCodeIdempotencyKeyReused:
		e.Kind = KindRejected
		e.Message = "the idempotency key " + key + " was already used for a session clear of a different agent; nothing was cleared"
		e.Remedy = "use a new idempotency key (omit it to have one generated); to repeat the ORIGINAL clear, send its agent id"
		e.Err = ErrClearSessionsKeyReused
	case e.Status == http.StatusBadRequest:
		e.Remedy = "correct the agent id or idempotency key and try again; nothing was cleared"
	}
	return e
}

// decode validates a 200 body: it must name the agent that was asked for,
// carry non-negative counts and a parseable time.
func (w operatorClearSessionsWire) decode(op, want string) (OperatorSessionsCleared, *Error) {
	bad := func(what string) (OperatorSessionsCleared, *Error) {
		return OperatorSessionsCleared{}, newError(KindServer, op,
			"the bus answered a session clear with "+what,
			"check the bus URL points at an agent-bus server")
	}
	if w.AgentID != want {
		return bad("a different agent id")
	}
	if w.ActiveSessionsCleared < 0 || w.PendingChallengesCleared < 0 {
		return bad("a negative count")
	}
	at, err := time.Parse(time.RFC3339Nano, w.ClearedAt)
	if err != nil {
		return bad("an unparseable cleared_at")
	}
	return OperatorSessionsCleared{
		AgentID:                  w.AgentID,
		ActiveSessionsCleared:    w.ActiveSessionsCleared,
		PendingChallengesCleared: w.PendingChallengesCleared,
		ClearedAt:                at,
		Replayed:                 w.Replayed,
	}, nil
}
