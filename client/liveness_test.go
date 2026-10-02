package client

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const stubLivenessCursor = "0123456789abcdef0123456789abcdef.7"

func ageS(n int64) *int64 { return &n }

// TestClientLiveness covers LIVE-6's client half: strict decoding and
// validation of GET /v1/liveness and GET /v1/liveness/wait, the 409 wording,
// and WatchLiveness's loop (timed-out polls are not handed over, the cursor is
// adopted only after the handler accepts, a refusal stops it).
func TestClientLiveness(t *testing.T) {
	t.Run("snapshot decodes and validates", func(t *testing.T) {
		bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != routeLiveness {
				http.NotFound(w, r)
				return
			}
			stubWriteJSON(w, http.StatusOK, map[string]interface{}{
				"cursor": stubLivenessCursor, "threshold_s": 90,
				"agents": []LivenessEntry{
					{AgentID: "bus-x.agent-1", State: LivenessAlive, AgeS: ageS(0)},
					{AgentID: "bus-x.other-1", State: LivenessUnknown},
					{AgentID: "bus-x.third-1", State: LivenessStale, AgeS: ageS(120)},
				},
			})
		})
		snap, err := bus.client(t, nil).Liveness(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if snap.Cursor != stubLivenessCursor || snap.ThresholdS != 90 || len(snap.Agents) != 3 {
			t.Fatalf("snapshot = %+v", snap)
		}
	})

	bad := []struct {
		name string
		body map[string]interface{}
	}{
		{"unknown field", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 90, "agents": []interface{}{}, "reason": "x"}},
		{"missing agents", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 90}},
		{"missing cursor", map[string]interface{}{"threshold_s": 90, "agents": []interface{}{}}},
		{"unqualified id", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 90, "agents": []interface{}{map[string]interface{}{"agent_id": "agent-1", "state": "alive", "age_s": 1}}}},
		{"control char in id", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 90, "agents": []interface{}{map[string]interface{}{"agent_id": "bus-x.a\x1b[2J", "state": "alive", "age_s": 1}}}},
		{"unknown state", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 90, "agents": []interface{}{map[string]interface{}{"agent_id": "bus-x.a-1", "state": "dead"}}}},
		{"alive without age", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 90, "agents": []interface{}{map[string]interface{}{"agent_id": "bus-x.a-1", "state": "alive"}}}},
		{"unknown with age", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 90, "agents": []interface{}{map[string]interface{}{"agent_id": "bus-x.a-1", "state": "unknown", "age_s": 3}}}},
		{"negative age", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 90, "agents": []interface{}{map[string]interface{}{"agent_id": "bus-x.a-1", "state": "stale", "age_s": -1}}}},
		{"duplicate id", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 90, "agents": []interface{}{
			map[string]interface{}{"agent_id": "bus-x.a-1", "state": "unknown"}, map[string]interface{}{"agent_id": "bus-x.a-1", "state": "unknown"}}}},
		{"cursor with a control char", map[string]interface{}{"cursor": "abc\x1b", "threshold_s": 90, "agents": []interface{}{}}},
		{"zero threshold", map[string]interface{}{"cursor": stubLivenessCursor, "threshold_s": 0, "agents": []interface{}{}}},
	}
	for _, c := range bad {
		t.Run("snapshot refuses "+c.name, func(t *testing.T) {
			bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
				stubWriteJSON(w, http.StatusOK, c.body)
			})
			_, err := bus.client(t, nil).Liveness(context.Background())
			if err == nil {
				t.Fatal("accepted a malformed liveness response")
			}
			if k := KindOf(err); k != KindServer {
				t.Fatalf("kind = %q, want %q (err %v)", k, KindServer, err)
			}
		})
	}

	t.Run("wait sends cursor and timeout and refuses inconsistent answers", func(t *testing.T) {
		var answer atomic.Value
		answer.Store(map[string]interface{}{})
		bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
			stubWriteJSON(w, http.StatusOK, answer.Load())
		})
		c := bus.client(t, nil)
		ok := map[string]interface{}{"cursor": stubLivenessCursor, "reset": false, "timed_out": false, "threshold_s": 90,
			"agents": []interface{}{}, "removed": []interface{}{map[string]interface{}{"agent_id": "bus-x.gone-1"}}}
		answer.Store(ok)
		up, err := c.LivenessWait(context.Background(), "aaaa.1", 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if len(up.Removed) != 1 || up.Removed[0].AgentID != "bus-x.gone-1" {
			t.Fatalf("removed = %+v", up.Removed)
		}
		calls := bus.calls(routeLivenessWait)
		if q := calls[len(calls)-1].Query; q.Get("cursor") != "aaaa.1" || q.Get("timeout") != "2" {
			t.Fatalf("query = %v, want cursor=aaaa.1 timeout=2", q)
		}

		for name, body := range map[string]map[string]interface{}{
			"removed on a reset": {"cursor": stubLivenessCursor, "reset": true, "timed_out": false, "threshold_s": 90,
				"agents": []interface{}{}, "removed": []interface{}{map[string]interface{}{"agent_id": "bus-x.gone-1"}}},
			"timed out with data": {"cursor": stubLivenessCursor, "reset": false, "timed_out": true, "threshold_s": 90,
				"agents": []interface{}{map[string]interface{}{"agent_id": "bus-x.a-1", "state": "unknown"}}, "removed": []interface{}{}},
			"missing removed": {"cursor": stubLivenessCursor, "reset": false, "timed_out": false, "threshold_s": 90, "agents": []interface{}{}},
			"removed with a reason": {"cursor": stubLivenessCursor, "reset": false, "timed_out": false, "threshold_s": 90,
				"agents": []interface{}{}, "removed": []interface{}{map[string]interface{}{"agent_id": "bus-x.gone-1", "reason": "revoked"}}},
			"unqualified removed id": {"cursor": stubLivenessCursor, "reset": false, "timed_out": false, "threshold_s": 90,
				"agents": []interface{}{}, "removed": []interface{}{map[string]interface{}{"agent_id": "gone-1"}}},
		} {
			answer.Store(body)
			if _, err := c.LivenessWait(context.Background(), "", time.Second); KindOf(err) != KindServer {
				t.Errorf("%s: err = %v (kind %q), want a KindServer refusal", name, err, KindOf(err))
			}
		}

		if _, err := c.LivenessWait(context.Background(), "bad cursor\n", time.Second); KindOf(err) != KindUsage {
			t.Errorf("a malformed start cursor: err %v, want KindUsage", err)
		}
		if _, err := c.LivenessWait(context.Background(), "", MaxPollTimeout+time.Second); KindOf(err) != KindUsage {
			t.Errorf("a poll above the ceiling: err %v, want KindUsage", err)
		}
	})

	t.Run("409 is a rejection naming the one-poll rule", func(t *testing.T) {
		bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
			stubWriteJSON(w, http.StatusConflict, map[string]string{"error": "another liveness long poll is already active"})
		})
		_, err := bus.client(t, nil).LivenessWait(context.Background(), "", time.Second)
		if KindOf(err) != KindRejected {
			t.Fatalf("kind = %q, want rejected (err %v)", KindOf(err), err)
		}
		var e *Error
		if !errors.As(err, &e) || !strings.Contains(e.Remedy, "ONE liveness long poll") {
			t.Fatalf("remedy does not name the one-poll rule: %v", err)
		}
		if got := ExitCode(err); got != ExitRejected {
			t.Fatalf("exit code = %d, want %d", got, ExitRejected)
		}
	})

	t.Run("WatchLiveness hands over only non-empty updates and stops on a handler error", func(t *testing.T) {
		var n int32
		bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
			switch atomic.AddInt32(&n, 1) {
			case 1:
				stubWriteJSON(w, http.StatusOK, LivenessUpdate{Cursor: "boot.1", Reset: true, ThresholdS: 90,
					Agents: []LivenessEntry{{AgentID: "bus-x.agent-1", State: LivenessAlive, AgeS: ageS(0)}}, Removed: []LivenessRemoved{}})
			case 2:
				stubWriteJSON(w, http.StatusOK, LivenessUpdate{Cursor: "boot.1", TimedOut: true, ThresholdS: 90,
					Agents: []LivenessEntry{}, Removed: []LivenessRemoved{}})
			default:
				stubWriteJSON(w, http.StatusOK, LivenessUpdate{Cursor: "boot.2", ThresholdS: 90,
					Agents: []LivenessEntry{}, Removed: []LivenessRemoved{{AgentID: "bus-x.gone-1"}}})
			}
		})
		var got []LivenessUpdate
		stop := errors.New("stop")
		stats, err := bus.client(t, nil).WatchLiveness(context.Background(), LivenessWatchOptions{PollTimeout: time.Second},
			func(u LivenessUpdate) error {
				got = append(got, u)
				if len(got) == 2 {
					return stop
				}
				return nil
			})
		if err != stop {
			t.Fatalf("err = %v, want the handler's error", err)
		}
		if len(got) != 2 || !got[0].Reset || len(got[1].Removed) != 1 {
			t.Fatalf("handled %+v, want the reset then the removed update (the timed-out poll skipped)", got)
		}
		if stats.Polls != 3 || stats.Updates != 1 || stats.Cursor != "boot.1" {
			t.Fatalf("stats = %+v, want 3 polls, 1 accepted update, cursor boot.1 (not advanced past the refused update)", stats)
		}
		calls := bus.calls(routeLivenessWait)
		if calls[0].Query.Get("cursor") != "" || calls[1].Query.Get("cursor") != "boot.1" {
			t.Fatalf("cursors sent: %q then %q, want empty then boot.1", calls[0].Query.Get("cursor"), calls[1].Query.Get("cursor"))
		}
	})

	t.Run("WatchLiveness stops on a refusal and cleanly on For", func(t *testing.T) {
		bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
			stubWriteJSON(w, http.StatusConflict, map[string]string{"error": "busy"})
		})
		if _, err := bus.client(t, nil).WatchLiveness(context.Background(), LivenessWatchOptions{PollTimeout: time.Second},
			func(LivenessUpdate) error { return nil }); KindOf(err) != KindRejected {
			t.Fatalf("err = %v, want a rejection", err)
		}

		quiet := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(50 * time.Millisecond)
			stubWriteJSON(w, http.StatusOK, LivenessUpdate{Cursor: "boot.1", TimedOut: true, ThresholdS: 90,
				Agents: []LivenessEntry{}, Removed: []LivenessRemoved{}})
		})
		start := time.Now()
		stats, err := quiet.client(t, nil).WatchLiveness(context.Background(), LivenessWatchOptions{Cursor: "boot.1", PollTimeout: time.Second, For: 300 * time.Millisecond},
			func(LivenessUpdate) error { t.Error("handed a timed-out poll"); return nil })
		if err != nil || time.Since(start) > 5*time.Second || stats.Polls == 0 {
			t.Fatalf("bounded watch: err %v after %s, stats %+v", err, time.Since(start), stats)
		}
	})
}
