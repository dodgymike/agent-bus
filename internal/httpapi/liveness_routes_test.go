package httpapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// TestLivenessHTTPRoutes is LIVE-6's handler-level proof for GET /v1/liveness
// and GET /v1/liveness/wait, against a real auth service, hub and WAL.
//
// It covers: the snapshot's audience and id set equal GET /v1/agents for the
// same caller; the exact wire field sets; a refusal is the middleware's 401
// byte for byte; cursor handling (empty, malformed, other boot, future
// version => reset; current => park and time out); a parked poll wakes on a
// change; one parked poll per agent (409, connection kept); and a leave
// mid-poll gives other watchers a removed event and the departed caller the
// ordinary 401 (LIVE-1 §D9 re-check).
func TestLivenessHTTPRoutes(t *testing.T) {
	t.Run("snapshot audience and ids equal GET /v1/agents", func(t *testing.T) {
		srv, _ := newMessagingServer(t)
		a := enrolAndAuthenticate(t, srv, "alpha")
		_ = enrolAndAuthenticate(t, srv, "beta")
		g := enrolAndAuthenticate(t, srv, "gamma")
		if rec := authed(t, srv, g, http.MethodPost, httpapi.RouteLeave, `{}`); rec.Code != http.StatusOK {
			t.Fatalf("gamma leave = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		srv.Hub().SweepLiveness()

		agentsRec := authed(t, srv, a, http.MethodGet, httpapi.RouteAgents, "")
		if agentsRec.Code != http.StatusOK {
			t.Fatalf("/v1/agents = %d", agentsRec.Code)
		}
		var roster httpapi.AgentsResponseBody
		if err := json.Unmarshal(agentsRec.Body.Bytes(), &roster); err != nil {
			t.Fatal(err)
		}
		var rosterIDs []string
		for _, ai := range roster.Agents {
			rosterIDs = append(rosterIDs, ai.AgentID)
		}
		sort.Strings(rosterIDs)

		rec := authed(t, srv, a, http.MethodGet, httpapi.RouteLiveness, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200; body %s", httpapi.RouteLiveness, rec.Code, rec.Body.String())
		}
		top := decodeObject(t, rec.Body.Bytes())
		wantKeys(t, top, "agents", "cursor", "threshold_s")
		var body httpapi.LivenessResponseBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(livenessIDs(body.Agents), ","); got != strings.Join(rosterIDs, ",") {
			t.Fatalf("liveness ids %q != /v1/agents ids %q for the same caller", got, strings.Join(rosterIDs, ","))
		}
		for _, e := range body.Agents {
			if e.AgentID == g.id {
				t.Fatalf("departed agent %s is listed by liveness", g.id)
			}
		}
		// Every entry carries only the LIVE-7 fields.
		var raw struct {
			Agents []map[string]json.RawMessage `json:"agents"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		for _, m := range raw.Agents {
			for k := range m {
				if k != "agent_id" && k != "state" && k != "age_s" {
					t.Errorf("entry carries field %q; the wire field set is agent_id, state, age_s (LIVE-7)", k)
				}
			}
		}
		// The caller's own request is in flight, so it is alive with an age.
		self := findEntry(body.Agents, a.id)
		if self == nil || self.State != httpapi.LivenessStateAlive || self.AgeS == nil {
			t.Fatalf("caller's own entry = %+v, want alive with age_s", self)
		}
		if body.ThresholdS != int64(srv.Hub().Liveness().Threshold()/time.Second) {
			t.Fatalf("threshold_s = %d, want %v", body.ThresholdS, srv.Hub().Liveness().Threshold())
		}
		wantPrefix := srv.Hub().Liveness().BootID() + "."
		if !strings.HasPrefix(body.Cursor, wantPrefix) {
			t.Fatalf("cursor %q does not carry this boot id", body.Cursor)
		}

		// The body's agents are LivenessView's output for this caller: same ids
		// and states (ages may tick between the two reads, so they are not
		// compared).
		view, err := httpapi.LivenessView(msgTestBusID, a.id, srv.Hub().Agents(), func(id string) (httpapi.LivenessObservation, bool) {
			e := srv.Hub().Liveness().State(id)
			if e.State == hub.LivenessUnknown {
				return httpapi.LivenessObservation{}, false
			}
			return httpapi.LivenessObservation{State: string(e.State), Age: e.Age}, true
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(view) != len(body.Agents) {
			t.Fatalf("view has %d entries, body has %d", len(view), len(body.Agents))
		}
		for i := range view {
			if view[i].AgentID != body.Agents[i].AgentID {
				t.Fatalf("entry %d: view %s, body %s", i, view[i].AgentID, body.Agents[i].AgentID)
			}
		}

		// The departed agent cannot read either route.
		if rec := authed(t, srv, g, http.MethodGet, httpapi.RouteLiveness, ""); rec.Code != http.StatusUnauthorized {
			t.Fatalf("departed agent's GET %s = %d, want 401", httpapi.RouteLiveness, rec.Code)
		}
	})

	t.Run("a handler refusal is the middleware's 401 byte for byte", func(t *testing.T) {
		srv, roster := newLivenessRosterServer(t)
		a := enrolAndAuthenticate(t, srv, "alpha")
		_ = enrolAndAuthenticate(t, srv, "beta")

		// The middleware's answer to a well-formed token that does not
		// authenticate.
		mw := authed(t, srv, testAgent{id: a.id, token: authForgedToken}, http.MethodGet, httpapi.RouteAgents, "")
		if mw.Code != http.StatusUnauthorized {
			t.Fatalf("forged token = %d, want 401", mw.Code)
		}

		// Remove alpha from the roster WITHOUT dropping its session, so the
		// middleware lets the request through and the HANDLER must refuse.
		if removed, err := roster.Remove(a.id, time.Now()); err != nil || !removed {
			t.Fatalf("roster.Remove = %v, %v", removed, err)
		}
		for _, path := range []string{httpapi.RouteLiveness, httpapi.RouteLivenessWait + "?timeout=1"} {
			rec := authed(t, srv, a, http.MethodGet, path, "")
			if rec.Code != mw.Code {
				t.Fatalf("GET %s by an off-roster caller = %d, want %d", path, rec.Code, mw.Code)
			}
			for _, h := range []string{"WWW-Authenticate", "Content-Type", "X-Content-Type-Options"} {
				if rec.Header().Get(h) != mw.Header().Get(h) {
					t.Errorf("GET %s %s = %q, middleware sends %q", path, h, rec.Header().Get(h), mw.Header().Get(h))
				}
			}
			if rec.Body.String() != mw.Body.String() {
				t.Errorf("GET %s body = %q, middleware sends %q", path, rec.Body.String(), mw.Body.String())
			}
			if strings.Contains(rec.Body.String(), httpapi.ErrLivenessRefused.Error()) {
				t.Errorf("GET %s leaks the internal refusal text", path)
			}
		}
	})

	t.Run("cursor and boot id", func(t *testing.T) {
		srv, _ := newMessagingServer(t)
		a := enrolAndAuthenticate(t, srv, "alpha")
		_ = enrolAndAuthenticate(t, srv, "beta")
		lv := srv.Hub().Liveness()

		snap := livenessSnapshot(t, srv, a)
		version := lv.Version()
		boot := lv.BootID()
		other := strings.Repeat("0", 32)
		if other == boot {
			other = strings.Repeat("1", 32)
		}

		resets := []struct{ name, cursor string }{
			{"empty", ""},
			{"malformed", "not-a-cursor"},
			{"no version", boot + "."},
			{"signed version", boot + ".+1"},
			{"uppercase boot", strings.ToUpper(boot) + ".1"},
			{"too long", boot + "." + strings.Repeat("9", 40)},
			{"another boot", other + "." + strconv.FormatUint(version, 10)},
			{"future version", boot + "." + strconv.FormatUint(version+100, 10)},
		}
		for _, c := range resets {
			start := time.Now()
			body, top := livenessWait(t, srv, a, c.cursor, 30)
			if time.Since(start) > 5*time.Second {
				t.Errorf("%s cursor parked for %s; a reset must answer at once", c.name, time.Since(start))
			}
			wantKeys(t, top, "agents", "cursor", "removed", "reset", "threshold_s", "timed_out")
			if !body.Reset || body.TimedOut {
				t.Errorf("%s cursor: reset=%v timed_out=%v, want reset and not timed out", c.name, body.Reset, body.TimedOut)
			}
			if strings.Join(livenessIDs(body.Agents), ",") != strings.Join(livenessIDs(snap.Agents), ",") {
				t.Errorf("%s cursor: reset agents %v, want the full snapshot %v", c.name, livenessIDs(body.Agents), livenessIDs(snap.Agents))
			}
			if len(body.Removed) != 0 {
				t.Errorf("%s cursor: reset carries removed %v", c.name, body.Removed)
			}
			if !strings.HasPrefix(body.Cursor, boot+".") {
				t.Errorf("%s cursor: returned cursor %q is not on this boot", c.name, body.Cursor)
			}
		}

		// The current cursor parks and times out with nothing.
		start := time.Now()
		body, _ := livenessWait(t, srv, a, snap.Cursor, 1)
		if el := time.Since(start); el < 900*time.Millisecond {
			t.Fatalf("a current cursor returned after %s; it should park for the 1s timeout", el)
		}
		if body.Reset || !body.TimedOut || len(body.Agents) != 0 || len(body.Removed) != 0 {
			t.Fatalf("timed-out poll = %+v, want timed_out with no agents and no removed", body)
		}
		if body.Cursor != snap.Cursor {
			t.Fatalf("timed-out poll cursor %q, want the unchanged %q", body.Cursor, snap.Cursor)
		}
		if n := lv.WatcherCount(); n != 0 {
			t.Fatalf("%d liveness watchers still registered after every poll returned", n)
		}

		// Out-of-range timeouts are refused, as on /v1/wait.
		for _, q := range []string{"timeout=0", "timeout=-1", "timeout=x", "timeout=301"} {
			if rec := authed(t, srv, a, http.MethodGet, httpapi.RouteLivenessWait+"?"+q, ""); rec.Code != http.StatusBadRequest {
				t.Errorf("?%s = %d, want 400", q, rec.Code)
			}
		}
	})

	t.Run("a parked poll wakes on a change and is single-active", func(t *testing.T) {
		srv, _ := newMessagingServer(t)
		a := enrolAndAuthenticate(t, srv, "alpha")
		lv := srv.Hub().Liveness()
		snap := livenessSnapshot(t, srv, a)

		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- authed(t, srv, a, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=30&cursor="+snap.Cursor, "")
		}()
		waitForWatchers(t, lv, 1)

		// A second concurrent poll by the same agent: 409, connection kept.
		second := authed(t, srv, a, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=30&cursor="+snap.Cursor, "")
		if second.Code != http.StatusConflict {
			t.Fatalf("second concurrent liveness poll = %d, want 409; body %s", second.Code, second.Body.String())
		}
		if strings.EqualFold(second.Header().Get("Connection"), "close") {
			t.Fatal("the 409 closes the connection; invariant 10 says refuse-and-respond")
		}
		if second.Header().Get("Retry-After") != "" {
			t.Fatal("the 409 carries Retry-After; it is not a capacity limit")
		}

		// A new agent's first authenticated request is a published change.
		d := enrolAndAuthenticate(t, srv, "delta")
		if rec := authed(t, srv, d, http.MethodGet, httpapi.RouteAgents, ""); rec.Code != http.StatusOK {
			t.Fatalf("delta /v1/agents = %d", rec.Code)
		}

		var rec *httptest.ResponseRecorder
		select {
		case rec = <-done:
		case <-time.After(10 * time.Second):
			t.Fatal("the parked liveness poll was not woken by delta becoming alive")
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("woken poll = %d; body %s", rec.Code, rec.Body.String())
		}
		var body httpapi.LivenessWaitResponseBody
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body.Reset || body.TimedOut {
			t.Fatalf("woken poll reset=%v timed_out=%v, want neither", body.Reset, body.TimedOut)
		}
		de := findEntry(body.Agents, d.id)
		if de == nil || de.State != httpapi.LivenessStateAlive {
			t.Fatalf("woken poll agents = %+v, want delta alive", body.Agents)
		}
		if findEntry(body.Agents, a.id) != nil {
			t.Fatalf("woken poll re-sent alpha, whose state did not change after the cursor: %+v", body.Agents)
		}
		if body.Cursor == snap.Cursor {
			t.Fatal("the cursor did not advance past the change")
		}

		// Polling from the new cursor does not re-deliver delta.
		again, _ := livenessWait(t, srv, a, body.Cursor, 1)
		if !again.TimedOut || len(again.Agents) != 0 {
			t.Fatalf("poll from the advanced cursor = %+v, want a timeout with nothing", again)
		}
		waitForWatchers(t, lv, 0)
	})

	t.Run("leave mid-poll: watchers get removed, the departed caller gets the 401", func(t *testing.T) {
		srv, _ := newMessagingServer(t)
		a := enrolAndAuthenticate(t, srv, "alpha")
		b := enrolAndAuthenticate(t, srv, "beta")
		lv := srv.Hub().Liveness()
		// Both observed, so both are tracked.
		_ = livenessSnapshot(t, srv, b)
		snap := livenessSnapshot(t, srv, a)

		mw := authed(t, srv, testAgent{id: a.id, token: authForgedToken}, http.MethodGet, httpapi.RouteAgents, "")

		aDone := make(chan *httptest.ResponseRecorder, 1)
		bDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			aDone <- authed(t, srv, a, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=30&cursor="+snap.Cursor, "")
		}()
		go func() {
			bDone <- authed(t, srv, b, http.MethodGet, httpapi.RouteLivenessWait+"?timeout=30&cursor="+snap.Cursor, "")
		}()
		waitForWatchers(t, lv, 2)

		if rec := authed(t, srv, a, http.MethodPost, httpapi.RouteLeave, `{}`); rec.Code != http.StatusOK {
			t.Fatalf("alpha leave = %d; body %s", rec.Code, rec.Body.String())
		}
		// The 1s sweeper in production; called directly here.
		srv.Hub().SweepLiveness()

		var arec, brec *httptest.ResponseRecorder
		for arec == nil || brec == nil {
			select {
			case arec = <-aDone:
			case brec = <-bDone:
			case <-time.After(10 * time.Second):
				t.Fatal("a parked poll was not woken by alpha's removal")
			}
		}

		if arec.Code != http.StatusUnauthorized || arec.Body.String() != mw.Body.String() ||
			arec.Header().Get("WWW-Authenticate") != mw.Header().Get("WWW-Authenticate") {
			t.Fatalf("departed caller's parked poll = %d %q %q; want the middleware's 401 %q %q",
				arec.Code, arec.Header().Get("WWW-Authenticate"), arec.Body.String(),
				mw.Header().Get("WWW-Authenticate"), mw.Body.String())
		}

		if brec.Code != http.StatusOK {
			t.Fatalf("beta's poll = %d; body %s", brec.Code, brec.Body.String())
		}
		var body httpapi.LivenessWaitResponseBody
		if err := json.Unmarshal(brec.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if len(body.Removed) != 1 || body.Removed[0].AgentID != a.id {
			t.Fatalf("beta's poll removed = %+v, want exactly alpha", body.Removed)
		}
		if findEntry(body.Agents, a.id) != nil {
			t.Fatalf("alpha is reported as an entry after leaving: %+v", body.Agents)
		}
		var rawRemoved struct {
			Removed []map[string]json.RawMessage `json:"removed"`
		}
		if err := json.Unmarshal(brec.Body.Bytes(), &rawRemoved); err != nil {
			t.Fatal(err)
		}
		for _, m := range rawRemoved.Removed {
			if len(m) != 1 || m["agent_id"] == nil {
				t.Fatalf("a removed event carries %v; it is agent_id only (no reason, LIVE-7)", m)
			}
		}

		// The snapshot no longer lists alpha, and a fresh reset carries no
		// removed events.
		snap2 := livenessSnapshot(t, srv, b)
		if findEntry(snap2.Agents, a.id) != nil {
			t.Fatal("alpha is in the snapshot after leaving")
		}
		waitForWatchers(t, lv, 0)
	})
}

// newLivenessRosterServer is newMessagingServer with the roster handed back, so
// a test can remove an agent from the roster without dropping its session.
func newLivenessRosterServer(t *testing.T) (*httpapi.Server, *auth.MemoryRoster) {
	t.Helper()
	dir := t.TempDir()
	logger := logging.New(io.Discard, logging.LevelDebug)
	walLog, err := wal.Open(wal.LogOptions{Dir: dir, Logger: logger})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = walLog.Close() })
	minter, err := ids.NewAgentIDMinter(msgTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatal(err)
	}
	roster := auth.NewMemoryRoster()
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatal(err)
	}
	h, err := hub.Open(hub.Options{
		BusID:   msgTestBusID,
		DataDir: filepath.Dir(walLog.Path()),
		Durable: walLog,
		Replay: func(fn func(wal.Committed) error) (wal.Recovered, error) {
			return wal.Replay(walLog.Path(), fn)
		},
		NextIndex: walLog.Recovered().NextIndex,
		Roster:    authRosterView{roster},
		Logger:    logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httpapi.New(httpapi.Options{Identity: testIdentity(msgTestBusID), Logger: logger, Durable: walLog, Auth: svc, Hub: h})
	return srv, roster
}

func livenessSnapshot(t *testing.T, srv *httpapi.Server, a testAgent) httpapi.LivenessResponseBody {
	t.Helper()
	rec := authed(t, srv, a, http.MethodGet, httpapi.RouteLiveness, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d; body %s", httpapi.RouteLiveness, rec.Code, rec.Body.String())
	}
	var body httpapi.LivenessResponseBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body
}

func livenessWait(t *testing.T, srv *httpapi.Server, a testAgent, cursor string, timeoutS int) (httpapi.LivenessWaitResponseBody, map[string]interface{}) {
	t.Helper()
	path := httpapi.RouteLivenessWait + "?timeout=" + strconv.Itoa(timeoutS)
	if cursor != "" {
		path += "&cursor=" + cursor
	}
	rec := authed(t, srv, a, http.MethodGet, path, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d; body %s", path, rec.Code, rec.Body.String())
	}
	var body httpapi.LivenessWaitResponseBody
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Agents == nil || body.Removed == nil {
		t.Fatalf("agents or removed is null, want arrays: %s", rec.Body.String())
	}
	return body, decodeObject(t, rec.Body.Bytes())
}

func waitForWatchers(t *testing.T, lv *hub.Liveness, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for lv.WatcherCount() != n {
		if time.Now().After(deadline) {
			t.Fatalf("liveness watchers = %d, want %d", lv.WatcherCount(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func decodeObject(t *testing.T, b []byte) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("body is not a JSON object: %v: %s", err, b)
	}
	return m
}

func livenessIDs(es []httpapi.LivenessEntry) []string {
	out := make([]string, len(es))
	for i, e := range es {
		out[i] = e.AgentID
	}
	return out
}

func findEntry(es []httpapi.LivenessEntry, id string) *httpapi.LivenessEntry {
	for i := range es {
		if es[i].AgentID == id {
			return &es[i]
		}
	}
	return nil
}
