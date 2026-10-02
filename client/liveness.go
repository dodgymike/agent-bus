package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

// Liveness (LIVE-6): which agents on this bus are alive, read from the bus's
// in-memory record of authenticated activity.
//
// The rule the bus applies (LIVE-1, DECISIONS.md 2026-10-02): an agent is
// "alive" while a request from it is in progress, or while the time since its
// last authenticated request is strictly below the bus's threshold N
// (ThresholdS); "stale" once that age reaches N with nothing in progress;
// "unknown" when the bus has not seen it since the bus last started. Nothing is
// persisted, so after a bus restart every agent is unknown until it next
// authenticates. A liveness value is presentation only: never decide whether to
// send on it, because a send is accepted from the roster, not from this.
//
// The audience is the GET /v1/agents audience: you see this bus's roster and
// nothing else. Agents of other buses are absent, not refused.

const (
	routeLiveness     = "/v1/liveness"
	routeLivenessWait = "/v1/liveness/wait"
)

// The liveness states the bus reports.
const (
	LivenessUnknown = "unknown"
	LivenessAlive   = "alive"
	LivenessStale   = "stale"
)

// LivenessEntry is one agent's liveness. The json tags are the wire shape and
// the CLI's --json shape.
type LivenessEntry struct {
	// AgentID is the fully-qualified "<bus-id>.<agent-id>" (invariant 2).
	AgentID string `json:"agent_id"`

	// State is LivenessUnknown, LivenessAlive or LivenessStale.
	State string `json:"state"`

	// AgeS is whole seconds since the agent was last observed, floored. It is
	// nil for unknown and set for alive and stale.
	AgeS *int64 `json:"age_s,omitempty"`
}

// LivenessSnapshot is the body of GET /v1/liveness.
type LivenessSnapshot struct {
	// Cursor is the opaque position to start a LivenessWait/WatchLiveness from
	// to hear about changes after this snapshot.
	Cursor string `json:"cursor"`

	// ThresholdS is the bus's threshold N in whole seconds.
	ThresholdS int64 `json:"threshold_s"`

	// Agents is every agent on the bus's roster, sorted by AgentID.
	Agents []LivenessEntry `json:"agents"`
}

func (LivenessSnapshot) requiredResponseFields() []string {
	return []string{"cursor", "threshold_s", "agents"}
}

// LivenessRemoved reports that an agent left the roster. It does not say
// whether it left or was removed. It is terminal: the id is never reused.
type LivenessRemoved struct {
	AgentID string `json:"agent_id"`
}

// LivenessUpdate is one answer of GET /v1/liveness/wait.
//
// Reset true means Agents is the FULL roster and the caller must REPLACE what
// it holds (the first poll, a bus restart, or a cursor the bus did not
// recognise). Otherwise Agents are the entries whose state changed since the
// cursor, each at its current state, and Removed are agents that left. Two
// changes to one agent between polls may arrive as one entry: the guarantee is
// the latest state, not every transition.
type LivenessUpdate struct {
	Cursor     string            `json:"cursor"`
	Reset      bool              `json:"reset"`
	TimedOut   bool              `json:"timed_out"`
	ThresholdS int64             `json:"threshold_s"`
	Agents     []LivenessEntry   `json:"agents"`
	Removed    []LivenessRemoved `json:"removed"`
}

func (LivenessUpdate) requiredResponseFields() []string {
	return []string{"cursor", "reset", "timed_out", "threshold_s", "agents", "removed"}
}

// livenessCursorPattern is the SAFETY shape of a liveness cursor. The cursor is
// opaque; this only refuses anything that could not be echoed into a query
// string or a terminal safely.
var livenessCursorPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

// maxLivenessCursorLen bounds a caller-supplied start cursor.
const maxLivenessCursorLen = 128

// Liveness fetches the liveness of every agent on this bus's roster.
//
// Every field is validated before it is returned (sanitize.go): one malformed
// entry fails the whole call, as Agents does, because it means the other end is
// not the bus this client expects.
func (c *Client) Liveness(ctx context.Context) (LivenessSnapshot, error) {
	const op = "liveness"
	ctx, cancel := c.contextWithTimeout(ctx)
	defer cancel()

	var snap LivenessSnapshot
	if _, err := c.authorizedRequest(ctx, request{
		method: http.MethodGet,
		path:   routeLiveness,
		op:     op,
		out:    &snap,
		// A read; repeating it changes nothing.
		retryable: true,
	}); err != nil {
		return LivenessSnapshot{}, err
	}
	if err := validateLivenessCommon(op, snap.Cursor, snap.ThresholdS, snap.Agents); err != nil {
		return LivenessSnapshot{}, err
	}
	if snap.Agents == nil {
		snap.Agents = []LivenessEntry{}
	}
	return snap, nil
}

// LivenessWait is ONE liveness long poll from cursor. An empty cursor asks for
// the full snapshot (Reset true). wait is how long the bus parks, rounded up to
// whole seconds; 0 means DefaultPollTimeout; above MaxPollTimeout is refused.
//
// A poll that times out with nothing is a SUCCESS: TimedOut true, no agents, no
// removed, and the cursor to use next.
//
// A 409 means this identity already has a liveness poll parked: the bus allows
// one per agent. It is KindRejected and is not retried.
func (c *Client) LivenessWait(ctx context.Context, cursor string, wait time.Duration) (LivenessUpdate, error) {
	const op = "liveness-wait"
	if len(cursor) > maxLivenessCursorLen || (cursor != "" && !livenessCursorPattern.MatchString(cursor)) {
		return LivenessUpdate{}, usagef(op, "pass a cursor this bus issued, or none to start from a full snapshot",
			"the liveness cursor is not one this bus issues")
	}
	if wait == 0 {
		wait = DefaultPollTimeout
	}
	secs, err := pollTimeoutSeconds(op, wait)
	if err != nil {
		return LivenessUpdate{}, err
	}

	q := url.Values{}
	q.Set("timeout", strconv.Itoa(secs))
	if cursor != "" {
		q.Set("cursor", cursor)
	}

	if ctx == nil {
		ctx = context.Background()
	}
	// Same deadline rule as Read's long poll: the poll's own length plus slack,
	// never Config.Timeout alone, which would cut every quiet poll short.
	slack := c.cfg.Timeout
	if slack < minPollSlack {
		slack = minPollSlack
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(secs)*time.Second+slack)
	defer cancel()

	var up LivenessUpdate
	if _, err := c.authorizedRequest(ctx, request{
		method:    http.MethodGet,
		path:      routeLivenessWait,
		query:     q,
		op:        op,
		out:       &up,
		retryable: true,
	}); err != nil {
		return LivenessUpdate{}, annotateLivenessPollActive(op, err)
	}
	if err := validateLivenessCommon(op, up.Cursor, up.ThresholdS, up.Agents); err != nil {
		return LivenessUpdate{}, err
	}
	seen := make(map[string]struct{}, len(up.Removed))
	for _, r := range up.Removed {
		if err := validateServerAgentID(op, "removed agent id", r.AgentID); err != nil {
			return LivenessUpdate{}, err
		}
		if _, dup := seen[r.AgentID]; dup {
			return LivenessUpdate{}, newError(KindServer, op, "the bus reported one agent as removed twice", "check that --bus points at an agent-bus server")
		}
		seen[r.AgentID] = struct{}{}
	}
	if up.Reset && len(up.Removed) != 0 {
		return LivenessUpdate{}, newError(KindServer, op, "the bus sent removed events on a full snapshot", "check that --bus points at an agent-bus server")
	}
	if up.TimedOut && (up.Reset || len(up.Agents) != 0 || len(up.Removed) != 0) {
		return LivenessUpdate{}, newError(KindServer, op, "the bus reported a timed-out liveness poll that carried data", "check that --bus points at an agent-bus server")
	}
	if up.Agents == nil {
		up.Agents = []LivenessEntry{}
	}
	if up.Removed == nil {
		up.Removed = []LivenessRemoved{}
	}
	return up, nil
}

// LivenessWatchOptions configures WatchLiveness.
type LivenessWatchOptions struct {
	// Cursor is where to start. Empty starts with a full snapshot (Reset).
	Cursor string

	// PollTimeout is how long each poll parks. 0 means DefaultPollTimeout.
	PollTimeout time.Duration

	// For stops cleanly after this much wall-clock time. 0 is unbounded.
	For time.Duration

	// OnRetry is called before each backoff after a transient failure. May be
	// nil.
	OnRetry func(error, time.Duration)
}

// LivenessWatchStats is what a finished WatchLiveness reports.
type LivenessWatchStats struct {
	// Updates is how many updates were handed to handle.
	Updates int `json:"updates"`
	// Polls counts successful polls, timed-out ones included.
	Polls int `json:"polls"`
	// Cursor is the position reached.
	Cursor string `json:"cursor"`
}

// WatchLiveness long-polls liveness and hands every update that carries
// something (a reset, a changed entry, or a removed agent) to handle, until ctx
// ends, For elapses, or handle returns an error. Timed-out polls are not handed
// over.
//
// The first update is always a full snapshot (Reset) unless opts.Cursor is a
// current cursor. A later Reset means the bus restarted (or did not recognise
// the cursor); the caller must replace its view.
//
// Stops cleanly (nil error) on ctx cancellation or For. Stops with the error on
// a handle error, a refusal (KindAuth, KindRejected — including the 409 for a
// second liveness poll on one identity — KindUsage, KindVersionSkew) or
// IsFatalUnavailable. Transient failures (KindNetwork, KindServer) back off and
// retry indefinitely, reported through OnRetry, as Watch does.
func (c *Client) WatchLiveness(ctx context.Context, opts LivenessWatchOptions, handle func(LivenessUpdate) error) (LivenessWatchStats, error) {
	const op = "liveness-watch"
	var stats LivenessWatchStats
	if handle == nil {
		return stats, newError(KindInternal, op, "WatchLiveness was called with no handler", "")
	}
	poll := opts.PollTimeout
	if poll == 0 {
		poll = DefaultPollTimeout
	}
	if _, err := pollTimeoutSeconds(op, poll); err != nil {
		return stats, err
	}
	if opts.For < 0 {
		return stats, usagef(op, "use a positive duration, or 0 for an unbounded watch", "duration %s is negative", opts.For)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.For > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.For)
		defer cancel()
	}

	cursor := opts.Cursor
	stats.Cursor = cursor
	failures := 0
	for {
		if ctx.Err() != nil {
			return stats, nil
		}
		up, err := c.LivenessWait(ctx, cursor, poll)
		if err != nil {
			if ctx.Err() != nil {
				return stats, nil
			}
			if !watchShouldRetry(err) {
				return stats, err
			}
			failures++
			if failures > maxBackoffAttempt {
				failures = maxBackoffAttempt
			}
			delay := c.backoff(failures, err)
			if opts.OnRetry != nil {
				opts.OnRetry(err, delay)
			}
			if serr := c.sleep(ctx, delay); serr != nil {
				return stats, nil
			}
			continue
		}
		failures = 0
		stats.Polls++

		if up.Reset || len(up.Agents) > 0 || len(up.Removed) > 0 {
			if herr := handle(up); herr != nil {
				return stats, herr
			}
			stats.Updates++
		} else if !up.TimedOut {
			// An empty answer that did not time out should not happen; back
			// off rather than spin, as Watch does.
			if serr := c.sleep(ctx, c.backoff(1, nil)); serr != nil {
				return stats, nil
			}
		}
		// Adopted only after handle accepted the update, so a handler error
		// leaves the cursor where it was.
		cursor = up.Cursor
		stats.Cursor = cursor
	}
}

// validateLivenessCommon checks the fields the snapshot and the poll share.
func validateLivenessCommon(op, cursor string, thresholdS int64, agents []LivenessEntry) error {
	if !livenessCursorPattern.MatchString(cursor) {
		return newError(KindServer, op, "the bus returned a liveness cursor that is not a well-formed opaque token",
			"check that --bus points at an agent-bus server and not at another service")
	}
	if thresholdS <= 0 {
		return newError(KindServer, op, "the bus returned a liveness threshold that is not positive",
			"check that --bus points at an agent-bus server")
	}
	seen := make(map[string]struct{}, len(agents))
	for _, e := range agents {
		if err := validateServerAgentID(op, "agent id", e.AgentID); err != nil {
			return err
		}
		if _, dup := seen[e.AgentID]; dup {
			return newError(KindServer, op, "the bus listed one agent twice: "+safeText(e.AgentID, 60),
				"check that --bus points at an agent-bus server")
		}
		seen[e.AgentID] = struct{}{}
		switch e.State {
		case LivenessUnknown:
			if e.AgeS != nil {
				return newError(KindServer, op, "the bus reported an age for an agent whose state is unknown",
					"check that --bus points at an agent-bus server")
			}
		case LivenessAlive, LivenessStale:
			if e.AgeS == nil || *e.AgeS < 0 {
				return newError(KindServer, op, "the bus reported an "+e.State+" agent with no valid age_s",
					"check that --bus points at an agent-bus server")
			}
		default:
			return newError(KindServer, op, "the bus reported a liveness state this client does not know: "+safeText(e.State, 30),
				"upgrade agent-busctl, or check that --bus points at an agent-bus server")
		}
	}
	return nil
}

// annotateLivenessPollActive gives the 409 for a second concurrent liveness
// poll its specific wording.
func annotateLivenessPollActive(op string, err error) error {
	var e *Error
	if !errors.As(err, &e) || e.Status != http.StatusConflict {
		return err
	}
	e.Kind = KindRejected
	e.Message = "the bus refused this liveness poll: another liveness poll for this identity is already active"
	e.Remedy = "the bus allows ONE liveness long poll per identity at a time. Stop the other `agent-busctl liveness --watch` (or WatchLiveness) on this identity, or retry once it returns."
	return e
}
