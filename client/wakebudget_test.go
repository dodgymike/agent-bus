package client

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

var wbT0 = time.Date(2026, 11, 15, 10, 0, 0, 0, time.UTC)

func TestWakeBudgetStopsAtLimitAndResets(t *testing.T) {
	s := claimStore(t)
	lim := WakeLimits{WakesPerWindow: 2}
	for i := 0; i < 2; i++ {
		r, err := s.ConsumeWake("sess", lim, wbT0)
		if err != nil || !r.Allowed {
			t.Fatalf("wake %d: %+v %v", i, r, err)
		}
	}
	r, _ := s.ConsumeWake("sess", lim, wbT0.Add(time.Minute))
	if r.Allowed || r.Code != BudgetWakeExhausted || r.Reason == "" || !r.ResetsAt.Equal(wbT0.Add(time.Hour)) {
		t.Fatalf("want denial with reset: %+v", r)
	}
	if r, _ := s.ConsumeWake("other", lim, wbT0); !r.Allowed {
		t.Fatalf("other session must have its own budget: %+v", r)
	}
	if r, _ := s.ConsumeWake("sess", lim, wbT0.Add(time.Hour)); !r.Allowed {
		t.Fatalf("budget must reset after the window: %+v", r)
	}
}

// TestWakeBudgetDefaultIsSixtyPerHour pins the user's 2026-12-12 decision:
// 60 wakes per one-hour window by default, and the 61st is still denied.
// The per-sender reply budget is a separate constant and stays at 3.
func TestWakeBudgetDefaultIsSixtyPerHour(t *testing.T) {
	if DefaultWakeBudgetPerHour != 60 || WakeBudgetWindow != time.Hour {
		t.Fatalf("default wake budget = %d per %v, want 60 per 1h", DefaultWakeBudgetPerHour, WakeBudgetWindow)
	}
	if DefaultReplyBudgetPerSender != 3 {
		t.Fatalf("reply budget per sender = %d, want 3 (unchanged)", DefaultReplyBudgetPerSender)
	}
	s := claimStore(t)
	for i := 0; i < 60; i++ {
		if r, err := s.ConsumeWake("s", WakeLimits{}, wbT0.Add(time.Duration(i)*time.Second)); err != nil || !r.Allowed {
			t.Fatalf("default wake %d denied: %+v, %v", i+1, r, err)
		}
	}
	r, err := s.ConsumeWake("s", WakeLimits{}, wbT0.Add(59*time.Minute))
	if err != nil || r.Allowed || r.Code != BudgetWakeExhausted || r.Limit != 60 || r.Used != 60 {
		t.Fatalf("wake 61 in the window: %+v, %v; want denied, %s, 60 of 60", r, err, BudgetWakeExhausted)
	}
}

func TestWakeBudgetDefaultsAndNegative(t *testing.T) {
	s := claimStore(t)
	for i := 0; i < DefaultWakeBudgetPerHour; i++ {
		if r, _ := s.ConsumeWake("s", WakeLimits{}, wbT0); !r.Allowed {
			t.Fatalf("default wake %d denied", i)
		}
	}
	if r, _ := s.ConsumeWake("s", WakeLimits{}, wbT0); r.Allowed || r.Limit != DefaultWakeBudgetPerHour {
		t.Fatalf("%+v", r)
	}
	if _, err := s.ConsumeWake("s", WakeLimits{WakesPerWindow: -1}, wbT0); err == nil {
		t.Fatal("negative limit must error")
	}
	if _, err := s.ConsumeWake(" ", WakeLimits{}, wbT0); err == nil {
		t.Fatal("blank session must error")
	}
}

func TestWakeBudgetCorruptFileFailsClosed(t *testing.T) {
	for _, body := range []string{"{not json", `{"version":2}`, `{"version":1}`, ""} {
		s := claimStore(t)
		p := filepath.Join(s.dir, wakeBudgetFileName)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		r, err := s.ConsumeWake("s", WakeLimits{}, wbT0)
		if err != nil || r.Allowed || !r.FailedClosed || r.Code != BudgetStateCorrupt || r.Reason == "" {
			t.Fatalf("body %q: %+v %v", body, r, err)
		}
		if r, _ := s.ConsumeReply("s", "bus.a", WakeLimits{}, wbT0); r.Allowed {
			t.Fatalf("reply must also fail closed: %+v", r)
		}
		if got, _ := os.ReadFile(p); string(got) != body {
			t.Fatalf("corrupt file must not be overwritten")
		}
	}
}

func TestWakeBudgetOnlyQualifiedSendersCount(t *testing.T) {
	s := claimStore(t)
	for _, bad := range []string{"", "alice", ".alice", "bus.", " bus.a", "bus.a "} {
		r, err := s.ConsumeReply("s", bad, WakeLimits{}, wbT0)
		if err != nil || r.Allowed || r.Code != BudgetBadSender || r.Reason == "" {
			t.Fatalf("sender %q: %+v %v", bad, r, err)
		}
	}
	if _, err := os.Stat(filepath.Join(s.dir, wakeBudgetFileName)); err == nil {
		t.Fatal("rejected senders must consume and persist nothing")
	}
}

func TestWakeBudgetReplyPerSender(t *testing.T) {
	s := claimStore(t)
	lim := WakeLimits{RepliesPerSender: 1}
	if r, _ := s.ConsumeReply("s", "bus.a", lim, wbT0); !r.Allowed {
		t.Fatal("first reply denied")
	}
	r, _ := s.ConsumeReply("s", "bus.a", lim, wbT0)
	if r.Allowed || r.Code != BudgetReplyExhaust || !strings.Contains(r.Reason, "bus.a") {
		t.Fatalf("%+v", r)
	}
	if r, _ := s.ConsumeReply("s", "bus.b", lim, wbT0); !r.Allowed {
		t.Fatal("other sender has its own budget")
	}
}

func TestWakeBudgetPersistsAcrossStoreHandles(t *testing.T) {
	s := claimStore(t)
	lim := WakeLimits{WakesPerWindow: 1}
	if _, err := s.ConsumeWake("s", lim, wbT0); err != nil {
		t.Fatal(err)
	}
	s2, err := OpenStore(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := s2.ConsumeWake("s", lim, wbT0); r.Allowed {
		t.Fatal("state must persist across handles")
	}
	fi, err := os.Stat(filepath.Join(s.dir, wakeBudgetFileName))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestWakeBudgetClockBackwardsDoesNotLockOut(t *testing.T) {
	s := claimStore(t)
	lim := WakeLimits{WakesPerWindow: 1}
	if _, err := s.ConsumeWake("s", lim, wbT0.Add(10*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r, _ := s.ConsumeWake("s", lim, wbT0); !r.Allowed {
		t.Fatalf("a window starting far in the future must not hold: %+v", r)
	}
}

func TestWakeBudgetTableFullFailsClosed(t *testing.T) {
	defer func(old int) { wakeBudgetMaxEntries = old }(wakeBudgetMaxEntries)
	wakeBudgetMaxEntries = 8
	s := claimStore(t)
	for i := 0; i < wakeBudgetMaxEntries; i++ {
		r, err := s.ConsumeWake(fmt.Sprintf("sess-%d", i), WakeLimits{}, wbT0)
		if err != nil || !r.Allowed {
			t.Fatalf("fill %d: %+v %v", i, r, err)
		}
	}
	r, _ := s.ConsumeWake("new", WakeLimits{}, wbT0)
	if r.Allowed || r.Code != BudgetStateFull || !r.FailedClosed {
		t.Fatalf("%+v", r)
	}
	if r, _ := s.ConsumeWake("new", WakeLimits{}, wbT0.Add(time.Hour)); !r.Allowed {
		t.Fatalf("expired windows must be pruned: %+v", r)
	}
}

func TestWakeBudgetRejectsNonASCIIIDs(t *testing.T) {
	s := claimStore(t)
	for _, id := range []string{"s\xff", "s\x00x", " s", "s\n", "s é"} {
		if _, err := s.ConsumeWake(id, WakeLimits{}, wbT0); err == nil {
			t.Fatalf("session id %q must be rejected", id)
		}
	}
	for _, snd := range []string{"b.a\xff", "b.a\x00c", "b.a\x1b[2J", "b.é"} {
		r, err := s.ConsumeReply("s", snd, WakeLimits{}, wbT0)
		if err != nil || r.Allowed || r.Code != BudgetBadSender {
			t.Fatalf("sender %q: %+v %v", snd, r, err)
		}
	}
}

func TestWakeBudgetReplyTableCannotBlockWakes(t *testing.T) {
	defer func(old int) { wakeBudgetMaxEntries = old }(wakeBudgetMaxEntries)
	wakeBudgetMaxEntries = 3
	s := claimStore(t)
	for i := 0; i < 3; i++ {
		if r, _ := s.ConsumeReply("s", fmt.Sprintf("b.a%d", i), WakeLimits{}, wbT0); !r.Allowed {
			t.Fatalf("reply %d: %+v", i, r)
		}
	}
	if r, _ := s.ConsumeReply("s", "b.new", WakeLimits{}, wbT0); r.Code != BudgetStateFull {
		t.Fatalf("reply table should be full: %+v", r)
	}
	if r, _ := s.ConsumeWake("victim", WakeLimits{}, wbT0); !r.Allowed {
		t.Fatalf("wakes must not be blocked by reply entries: %+v", r)
	}
}

// Two sessions reply to each other on every wake. The loop must stop at the
// budget and say why.
func TestWakeBudgetPingPongStops(t *testing.T) {
	stores := map[string]*Store{"bus.a": claimStore(t), "bus.b": claimStore(t)}
	lim := WakeLimits{WakesPerWindow: 100, RepliesPerSender: 4}
	turn, other := "bus.a", "bus.b"
	total := 0
	var last BudgetResult
	for i := 0; i < 1000; i++ {
		st := stores[turn]
		w, err := st.ConsumeWake(turn, lim, wbT0)
		if err != nil || !w.Allowed {
			t.Fatalf("wake: %+v %v", w, err)
		}
		last, err = st.ConsumeReply(turn, other, lim, wbT0)
		if err != nil {
			t.Fatal(err)
		}
		if !last.Allowed {
			break
		}
		total++
		turn, other = other, turn
	}
	if last.Allowed {
		t.Fatal("ping-pong never stopped")
	}
	if total != 2*lim.RepliesPerSender {
		t.Fatalf("stopped after %d replies, want %d", total, 2*lim.RepliesPerSender)
	}
	if last.Code != BudgetReplyExhaust || last.Reason == "" || last.ResetsAt.IsZero() {
		t.Fatalf("result must carry a user-facing reason: %+v", last)
	}
}
