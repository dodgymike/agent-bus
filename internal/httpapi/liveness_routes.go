package httpapi

// LIVE-6 — the Phase-1 liveness routes: a snapshot and a long poll.
//
//	GET /v1/liveness                             the snapshot
//	GET /v1/liveness/wait?cursor=<c>&timeout=<s> the long poll
//
// Both are AUTHENTICATED. Neither is on unauthenticatedRoutes, and
// liveness_guard_test.go fails if either ever is (invariant 3). Both build every
// entry through LivenessView (liveness_authz.go, LIVE-7), so the audience, the
// subject set and the field set are LIVE-7's rule and are not restated here. A
// refusal from LivenessView is answered with the SAME 401 authMiddleware writes
// for a session that no longer authenticates (writeLivenessRefused), never a
// distinct status or body.
//
// # The long poll (LIVE-1 RULING_WATCH, RULING_GUARANTEE, RULING_CAPS)
//
// The cursor is an opaque "<boot_id>.<version>" (hub.Liveness). A poll whose
// cursor is empty, malformed, from another boot, ahead of this boot's version,
// or below the version at which the tracker first observed the caller (a cursor
// this server never issued to it; LIVE-6-FU-REMOVED-SCOPE) gets the FULL
// snapshot with reset:true, at once. Otherwise it gets every roster entry whose
// published state changed after the cursor's version, at its CURRENT state, and
// a "removed" event for every local agent removed after that version. If there
// is nothing, it parks until the tracker publishes a change or the timeout
// passes, and never past the caller's session expiry (LIVE-23, as /v1/wait). Two changes inside one poll gap may arrive as one
// entry: the guarantee is latest state per agent, not an event log, and there
// is no retention window because nothing is retained.
//
// One parked liveness poll per agent (hub.MaxLivenessWatchersPerAgent); a
// second gets 409 and keeps its connection (invariant 10). The registry is
// separate from /v1/wait's, so an agent's inbox poll and its liveness poll do
// not compete for one slot.
//
// # Re-check before every answer (LIVE-1 §D9)
//
// The poll can park for minutes. Before it answers, it re-runs authMiddleware's
// decision for this request through reauthorizeInFlight (authmw.go, the helper
// GET /v1/wait uses, LIVE-22): the bearer token it arrived with must still
// authenticate, still name the same agent, and the connection's client
// certificate must still satisfy invariant 11's cross-check (enforceCertBinding).
// It then re-reads the roster through LivenessView. A caller that left, was
// revoked, or whose session ended while parked gets the middleware's 401; a
// token now presented over another agent's certificate gets the cross-check's
// 403. Either way no liveness data is returned and the connection is kept
// (invariant 10). The principal attached by authMiddleware is never trusted as
// still current.
//
// # Bounding rule (DECISIONS.md 2026-10-02)
//
// Read-only presentation. Nothing here writes the WAL, the audit log, an ack row
// or any other durable structure, and nothing outside these handlers reads what
// they compute.

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dodgymike/agent-bus/internal/hub"
)

const (
	// RouteLiveness is the liveness snapshot.
	RouteLiveness = "/v1/liveness"

	// RouteLivenessWait is the liveness long poll.
	RouteLivenessWait = "/v1/liveness/wait"
)

// maxLivenessCursorLen bounds the cursor query value. A real cursor is 32 hex
// characters, a dot and at most 20 digits; anything longer is malformed and
// answered with a reset, so it is never parsed further.
const maxLivenessCursorLen = 64

// LivenessResponseBody is the 200 body of GET /v1/liveness.
type LivenessResponseBody struct {
	// Cursor is the opaque position to pass to GET /v1/liveness/wait to hear
	// about changes after this snapshot.
	Cursor string `json:"cursor"`

	// ThresholdS is this bus's liveness threshold N in whole seconds: an agent
	// is alive while age_s < N (strict), or while a request from it is in
	// progress. A client may apply a stricter threshold to age_s itself.
	ThresholdS int64 `json:"threshold_s"`

	// Agents is LivenessView's output for the caller, verbatim.
	Agents []LivenessEntry `json:"agents"`
}

// LivenessRemovedEvent reports that an agent left the roster (it left, or was
// revoked; the event does not say which). It is terminal: the id is never
// reused (invariant 1), so it never reappears. It is a SEPARATE type from
// LivenessEntry on purpose: LivenessEntry's field set is pinned by LIVE-7.
type LivenessRemovedEvent struct {
	AgentID string `json:"agent_id"`
}

// LivenessWaitResponseBody is the 200 body of GET /v1/liveness/wait.
type LivenessWaitResponseBody struct {
	// Cursor is the position to pass to the next poll.
	Cursor string `json:"cursor"`

	// Reset is true when the cursor was empty, malformed, from another boot,
	// ahead of this boot, or older than the caller's first observation in this
	// boot. Agents is then the FULL snapshot and the client must
	// replace, not merge, what it held. Removed is always empty on a reset.
	Reset bool `json:"reset"`

	// TimedOut is true when the poll parked until its timeout with nothing to
	// report. Not an error: the status is 200 and Cursor is current.
	TimedOut bool `json:"timed_out"`

	// ThresholdS is as in LivenessResponseBody.
	ThresholdS int64 `json:"threshold_s"`

	// Agents are the entries that changed after the cursor (all of them on a
	// reset), each at its current state.
	Agents []LivenessEntry `json:"agents"`

	// Removed are the local agents removed after the cursor.
	Removed []LivenessRemovedEvent `json:"removed"`
}

// livenessRead is one consistent read for one caller.
type livenessRead struct {
	bootID  string
	version uint64
	entries []LivenessEntry   // LivenessView output, sorted by agent id
	changed map[string]uint64 // tracker change-version per tracked agent
	removed []hub.LivenessEntry
}

// readLiveness reads the tracker, THEN the roster, and runs LivenessView.
//
// The order matters. An agent that leaves between the two reads is absent from
// the roster read and not yet tombstoned in the tracker read, so it is simply
// absent; the next sweep tombstones it and the next poll reports it removed.
// The other order could list an agent both as an entry and as removed.
func (s *Server) readLiveness(caller string) (livenessRead, error) {
	snap := s.hub.Liveness().Snapshot()
	obs := make(map[string]hub.LivenessEntry, len(snap.Entries))
	for _, e := range snap.Entries {
		obs[e.AgentID] = e
	}
	roster := s.hub.Agents()

	entries, err := LivenessView(s.BusID(), caller, roster, func(id string) (LivenessObservation, bool) {
		e, ok := obs[id]
		if !ok {
			return LivenessObservation{}, false
		}
		return LivenessObservation{State: string(e.State), Age: e.Age}, true
	})
	if err != nil {
		return livenessRead{}, err
	}

	onRoster := make(map[string]struct{}, len(roster))
	for _, a := range roster {
		onRoster[a.AgentID] = struct{}{}
	}
	out := livenessRead{bootID: snap.BootID, version: snap.Version, entries: entries, changed: make(map[string]uint64, len(snap.Entries))}
	for _, e := range snap.Entries {
		out.changed[e.AgentID] = e.Changed
		if e.State != hub.LivenessRemoved {
			continue
		}
		// Same subject rule as LivenessView: local ids only, never one still on
		// the roster.
		if _, still := onRoster[e.AgentID]; still || !livenessLocalAgent(s.BusID(), e.AgentID) {
			continue
		}
		out.removed = append(out.removed, e)
	}
	return out, nil
}

func (s *Server) livenessThresholdSeconds() int64 {
	return int64(s.hub.Liveness().Threshold() / time.Second)
}

// handleLiveness serves GET /v1/liveness.
func (s *Server) handleLiveness(w http.ResponseWriter, r *http.Request) {
	if !s.requireGET(w, r) {
		return
	}
	caller, ok := s.messagingPrincipal(w, r)
	if !ok {
		return
	}
	rd, err := s.readLiveness(caller)
	if err != nil {
		s.writeLivenessRefused(w, r, caller)
		return
	}
	s.writeJSON(w, r, http.StatusOK, LivenessResponseBody{
		Cursor:     encodeLivenessCursor(rd.bootID, rd.version),
		ThresholdS: s.livenessThresholdSeconds(),
		Agents:     rd.entries,
	})
}

// handleLivenessWait serves GET /v1/liveness/wait.
func (s *Server) handleLivenessWait(w http.ResponseWriter, r *http.Request) {
	if !s.requireGET(w, r) {
		return
	}
	caller, ok := s.messagingPrincipal(w, r)
	if !ok {
		return
	}
	timeout, ok := s.readTimeoutParam(w, r)
	if !ok {
		return
	}
	if timeout <= 0 {
		timeout = s.pollTimeout
	}
	if timeout <= 0 {
		timeout = hub.DefaultPollTimeout
	}
	if timeout > hub.MaxPollTimeout {
		timeout = hub.MaxPollTimeout
	}

	// CAP THE PARK AT THE SESSION'S EXPIRY (LIVE-23), as handleWait does
	// (AUTH-2-FU-POLLEXPIRY). Without it a poll admitted near the end of its
	// session holds the agent's one liveness slot until the timeout, and a new
	// session for the same agent gets 409 meanwhile. The cap only ends the park
	// sooner; the answer after it still goes through reauthorizeInFlight below,
	// which refuses an expired session with the middleware's 401.
	if p, ok := PrincipalFromContext(r.Context()); ok && !p.ExpiresAt.IsZero() {
		remaining := p.ExpiresAt.Sub(s.now())
		switch {
		case remaining <= 0:
			// Already over by this server's clock. Ask the auth service, which
			// owns expiry; it answers with the middleware's 401 in the normal
			// case. If its clock disagrees and the session is still live, the
			// poll proceeds uncapped: the re-check before every answer, not
			// this cap, is what keeps liveness data from an expired session.
			if !s.reauthorizeInFlight(w, r, caller) {
				return
			}
		case remaining < timeout:
			timeout = remaining
		}
	}

	lv := s.hub.Liveness()
	// Registered BEFORE the first read, so any change published after that read
	// is pending on watcher.C(). See hub.Liveness.Watch.
	watcher, err := lv.Watch(caller)
	if err != nil && !errors.Is(err, hub.ErrLivenessPollActive) {
		// Unreachable on a hub built by hub.Open, which always has a tracker.
		s.log.Error("liveness poll refused: the hub has no liveness tracker",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", caller,
			"err", err,
		)
		w.Header().Set("Retry-After", pollRetryAfterSeconds)
		s.writeJSON(w, r, http.StatusServiceUnavailable, ErrorResponse{Error: "liveness is not available on this server"})
		return
	}
	if err != nil {
		s.log.Debug("liveness poll refused: the agent already has an active liveness poll",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", caller,
			"err", err,
		)
		// 409, no Retry-After, and the connection is KEPT (invariant 10): the
		// caller is a client running two liveness watchers on one identity.
		s.writeJSON(w, r, http.StatusConflict, ErrorResponse{
			Error: "another liveness long poll is already active for this agent; only one " + RouteLivenessWait + " may be active per agent at a time — retry once the other poll returns",
		})
		return
	}
	defer watcher.Close()

	boot, after, valid := parseLivenessCursor(r.URL.Query().Get("cursor"))

	// SCOPE "removed" TO THE CALLER (LIVE-6-FU-REMOVED-SCOPE). authMiddleware
	// recorded this caller (Liveness.Begin) before the handler ran, so the
	// tracker has published an entry for it, and every cursor this server has
	// handed the caller was read at or after that first publication. A cursor
	// below it was never issued to this caller (a hand-made "<boot>.0", for
	// instance); serving it as a delta would name, as removed, local agents
	// that left before the caller was first observed and so never appeared in
	// its GET /v1/agents view. It is answered with a reset instead: the full
	// snapshot, removed empty. firstSeen never changes, so it is read once.
	firstSeen, observed := lv.FirstObserved(caller)
	if !observed {
		// Unreachable: Begin ran for this request. Fail closed for removed
		// events (none are reported by this poll) rather than leak them, and
		// do not reset, which would answer every poll at once.
		s.log.Error("liveness poll: the caller has no tracker entry; removed events are withheld",
			"request_id", RequestIDFromContext(r.Context()),
			"agent_id", caller,
		)
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	timedOut := false
	for {
		// The re-check runs before EVERY answer, the first included and every
		// answer after a wake or a timeout. reauthorizeInFlight writes the
		// middleware's own refusal (401, or the cross-check's 403) itself.
		if !s.reauthorizeInFlight(w, r, caller) {
			return
		}
		rd, err := s.readLiveness(caller)
		if err != nil {
			s.writeLivenessRefused(w, r, caller)
			return
		}
		cursor := encodeLivenessCursor(rd.bootID, rd.version)

		if !valid || boot != rd.bootID || after > rd.version || (observed && after < firstSeen) {
			s.writeJSON(w, r, http.StatusOK, LivenessWaitResponseBody{
				Cursor:     cursor,
				Reset:      true,
				ThresholdS: s.livenessThresholdSeconds(),
				Agents:     rd.entries,
				Removed:    []LivenessRemovedEvent{},
			})
			return
		}

		changed := make([]LivenessEntry, 0)
		for _, e := range rd.entries {
			if rd.changed[e.AgentID] > after {
				changed = append(changed, e)
			}
		}
		removed := make([]LivenessRemovedEvent, 0)
		for _, e := range rd.removed {
			if observed && e.Changed > after {
				removed = append(removed, LivenessRemovedEvent{AgentID: e.AgentID})
			}
		}
		if len(changed) > 0 || len(removed) > 0 || timedOut {
			s.writeJSON(w, r, http.StatusOK, LivenessWaitResponseBody{
				Cursor:     cursor,
				TimedOut:   timedOut && len(changed) == 0 && len(removed) == 0,
				ThresholdS: s.livenessThresholdSeconds(),
				Agents:     changed,
				Removed:    removed,
			})
			return
		}

		// Nothing visible changed in (after, rd.version]: the versions in that
		// range belong to agents this caller does not see. Advance past them so
		// they are not re-examined, and park.
		after = rd.version

		if fn := livenessParkedHook.Load(); fn != nil {
			(*fn)()
		}
		select {
		case <-r.Context().Done():
			// The client hung up or the server is shutting down; there is
			// nobody to answer.
			return
		case <-timer.C:
			timedOut = true
		case <-watcher.C():
		}
	}
}

// livenessParkedHook is a TEST-ONLY observation point, nil in production. The
// long poll calls it after its watcher is registered and its read found nothing
// to report, immediately before it parks. A test that holds the poll inside the
// hook can change the caller's authorisation state while the poll is parked and
// know the poll will take the wake path afterwards, without sleeping. Installed
// only through setLivenessParkedHook (export_liveness_test.go), which exists
// only in the test binary.
var livenessParkedHook atomic.Pointer[func()]

// setLivenessParkedHook installs fn and returns a func that restores the
// previous hook. fn == nil CLEARS the hook (LIVE-24): it stores a nil pointer, never a pointer
// to a nil func, so the long poll's nil check skips it. restore reinstalls the
// previous hook, nil included.
func setLivenessParkedHook(fn func()) (restore func()) {
	var p *func()
	if fn != nil {
		p = &fn
	}
	prev := livenessParkedHook.Swap(p)
	return func() { livenessParkedHook.Store(prev) }
}

// writeLivenessRefused answers a liveness refusal with exactly the 401
// authMiddleware writes for a well-formed token that no longer authenticates:
// same status, same WWW-Authenticate challenge, same body. ErrLivenessRefused's
// text is never sent, so the response does not say why (LIVE-7).
func (s *Server) writeLivenessRefused(w http.ResponseWriter, r *http.Request, caller string) {
	s.log.Info("liveness request refused: the caller is not on this bus's roster or its session no longer authenticates",
		"request_id", RequestIDFromContext(r.Context()),
		"path", r.URL.Path,
		"agent_id", caller,
	)
	s.writeUnauthorized(w, r, wwwAuthenticateInvalidToken, "invalid or expired credential")
}

// encodeLivenessCursor renders the opaque cursor. Clients must treat it as
// opaque; the format is not a contract.
func encodeLivenessCursor(bootID string, version uint64) string {
	return bootID + "." + strconv.FormatUint(version, 10)
}

// parseLivenessCursor parses a cursor. valid is false for an empty or
// malformed value, which the caller answers with a reset rather than a 400
// (LIVE-1 RULING_WATCH): an old or damaged cursor is an ordinary event for a
// watcher, and the remedy is always the full snapshot.
func parseLivenessCursor(raw string) (bootID string, version uint64, valid bool) {
	if raw == "" || len(raw) > maxLivenessCursorLen {
		return "", 0, false
	}
	i := strings.IndexByte(raw, '.')
	if i < 0 {
		return "", 0, false
	}
	bootID, num := raw[:i], raw[i+1:]
	if len(bootID) != 32 || !isLowerHex(bootID) || num == "" || len(num) > 20 {
		return "", 0, false
	}
	for j := 0; j < len(num); j++ {
		if num[j] < '0' || num[j] > '9' {
			return "", 0, false
		}
	}
	v, err := strconv.ParseUint(num, 10, 64)
	if err != nil {
		return "", 0, false
	}
	return bootID, v, true
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
