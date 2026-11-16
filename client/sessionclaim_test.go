package client

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func claimStore(t *testing.T) *Store {
	t.Helper()
	s, err := OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func setAlive(t *testing.T, f func(int) bool) {
	t.Helper()
	old := pidAlive
	pidAlive = f
	t.Cleanup(func() { pidAlive = old })
}

func TestSessionClaimFresh(t *testing.T) {
	s := claimStore(t)
	r, err := s.ClaimSession("s1")
	if err != nil || !r.Claimed || r.Holder.SessionID != "s1" || r.Holder.PID != os.Getpid() {
		t.Fatalf("got %+v %v", r, err)
	}
	fi, err := os.Stat(filepath.Join(s.Dir(), sessionClaimFileName))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode: %v %v", fi, err)
	}
	if m, _ := filepath.Glob(filepath.Join(s.Dir(), sessionClaimFileName+".tmp-*")); len(m) != 0 {
		t.Fatalf("temp files left: %v", m)
	}
}

func TestSessionClaimSameSessionRefreshes(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	if _, err := s.claimSession("s1", 111); err != nil {
		t.Fatal(err)
	}
	r, err := s.claimSession("s1", 222)
	if err != nil || !r.Claimed || r.Holder.PID != 222 {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestSessionClaimOtherLiveSessionNamesHolder(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	if _, err := s.claimSession("s1", 111); err != nil {
		t.Fatal(err)
	}
	r, err := s.claimSession("s2", 222)
	if err != nil || r.Claimed || r.Holder == nil || r.Holder.SessionID != "s1" || r.Holder.PID != 111 {
		t.Fatalf("got %+v %v", r, err)
	}
	c, _ := s.readClaim()
	if c.SessionID != "s1" {
		t.Fatalf("claim overwritten: %+v", c)
	}
}

func TestSessionClaimDeadHolderIsTakenOver(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	if _, err := s.claimSession("s1", 111); err != nil {
		t.Fatal(err)
	}
	setAlive(t, func(int) bool { return false })
	r, err := s.claimSession("s2", 222)
	if err != nil || !r.Claimed || r.Holder.SessionID != "s2" {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestSessionClaimRelease(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	if _, err := s.claimSession("s1", 111); err != nil {
		t.Fatal(err)
	}
	if err := s.ReleaseSession("s2"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.readClaim(); c == nil {
		t.Fatal("non-holder release removed the claim")
	}
	if err := s.ReleaseSession("s1"); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.readClaim(); c != nil {
		t.Fatal("claim not removed")
	}
	if err := s.ReleaseSession("s1"); err != nil {
		t.Fatalf("release of missing claim: %v", err)
	}
}

func TestSessionClaimCorruptFileIsOverwritten(t *testing.T) {
	s := claimStore(t)
	if err := os.WriteFile(filepath.Join(s.Dir(), sessionClaimFileName), []byte("{nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := s.ClaimSession("s1")
	if err != nil || !r.Claimed {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestSessionClaimEmptyIDRefused(t *testing.T) {
	if _, err := claimStore(t).ClaimSession(" "); err == nil {
		t.Fatal("want error")
	}
}

func TestSessionClaimProcessAlive(t *testing.T) {
	if !processAlive(os.Getpid()) {
		t.Fatal("own pid reported dead")
	}
	if processAlive(0) || processAlive(-1) {
		t.Fatal("non-positive pid reported alive")
	}
	if !processAlive(1) { // pid 1 exists; EPERM when not root still means alive
		t.Fatal("pid 1 reported dead")
	}
}

func TestSessionClaimLockBounded(t *testing.T) {
	s := claimStore(t)
	unlock, err := s.lockFile(sessionClaimFile)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	start := time.Now()
	if _, err = s.ClaimSession("s1"); err == nil {
		t.Fatal("want lock timeout")
	}
	if d := time.Since(start); d > lockAcquireTimeout+time.Second {
		t.Fatalf("blocked %v", d)
	}
}

func TestSessionClaimConcurrentOnlyOneWins(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r, err := s.claimSession(string(rune('a'+i)), 100+i)
			if err != nil {
				t.Error(err)
				return
			}
			if r.Claimed {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("wins=%d", wins)
	}
}

// writeClaimAt stores a claim for session s1 / pid 111 with the given time.
func writeClaimAt(t *testing.T, s *Store, at time.Time) {
	t.Helper()
	if err := s.saveJSON(sessionClaimFile, SessionClaim{SessionID: "s1", PID: 111, ClaimedAt: at}); err != nil {
		t.Fatal(err)
	}
}

func TestSessionClaimMaxAgeOldClaimWithLivePidIsReplaced(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	writeClaimAt(t, s, time.Now().Add(-2*time.Hour))
	r, err := s.claimSessionAge("s2", 222, time.Hour)
	if err != nil || !r.Claimed || r.Holder.SessionID != "s2" {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestSessionClaimMaxAgeYoungClaimHolds(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	writeClaimAt(t, s, time.Now().Add(-time.Minute))
	r, err := s.claimSessionAge("s2", 222, time.Hour)
	if err != nil || r.Claimed || r.Holder == nil || r.Holder.SessionID != "s1" {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestSessionClaimMaxAgeZeroKeepsOldBehaviour(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	writeClaimAt(t, s, time.Now().Add(-1000*time.Hour))
	r, err := s.ClaimSessionMaxAge("s2", 0)
	if err != nil || r.Claimed || r.Holder.SessionID != "s1" {
		t.Fatalf("got %+v %v", r, err)
	}
	r, err = s.claimSessionAge("s2", 222, -time.Hour)
	if err != nil || r.Claimed {
		t.Fatalf("negative max age must be disabled: %+v %v", r, err)
	}
}

func TestSessionClaimMaxAgeFutureClaimIsNotPermanent(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	writeClaimAt(t, s, time.Now().Add(1000*time.Hour))
	r, err := s.claimSessionAge("s2", 222, time.Hour)
	if err != nil || !r.Claimed || r.Holder.SessionID != "s2" {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestSessionClaimMaxAgeSkewTolerance(t *testing.T) {
	setAlive(t, func(int) bool { return true })
	for _, tc := range []struct {
		name    string
		offset  time.Duration // ClaimedAt relative to now
		claimed bool          // true: claim replaced (stale)
	}{
		{"one second ahead holds", time.Second, false},
		{"just inside tolerance holds", claimSkewTolerance - time.Second, false},
		{"beyond tolerance is stale", claimSkewTolerance + time.Minute, true},
		{"far future is stale", 1000 * time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := claimStore(t)
			writeClaimAt(t, s, time.Now().Add(tc.offset))
			r, err := s.claimSessionAge("s2", 222, time.Hour)
			if err != nil || r.Claimed != tc.claimed {
				t.Fatalf("got %+v %v, want Claimed=%v", r, err, tc.claimed)
			}
		})
	}
	// maxAge <= 0 unchanged: even a far-future claim holds.
	s := claimStore(t)
	writeClaimAt(t, s, time.Now().Add(1000*time.Hour))
	r, err := s.claimSessionAge("s2", 222, 0)
	if err != nil || r.Claimed {
		t.Fatalf("maxAge 0 must not change: %+v %v", r, err)
	}
}

func TestSessionClaimMaxAgePublicWrapper(t *testing.T) {
	s := claimStore(t)
	setAlive(t, func(int) bool { return true })
	writeClaimAt(t, s, time.Now().Add(-2*time.Hour))
	r, err := s.ClaimSessionMaxAge("s2", time.Hour)
	if err != nil || !r.Claimed || r.Holder.PID != os.Getpid() {
		t.Fatalf("got %+v %v", r, err)
	}
}
