package client

import (
	"encoding/json"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// sessionClaimFileName is the advisory claim document inside an identity
// store directory.
const sessionClaimFileName = "session-claim.json"

// sessionClaimFile describes the claim document to Store.lockFile, which gives
// it the same bounded wait (lockAcquireTimeout), ownership token and stale-lock
// handling as the credential store. It has its own lock file so a claim never
// contends with enrolment or the cursor.
var sessionClaimFile = storeFile{
	op:       "session-claim",
	name:     sessionClaimFileName,
	lockName: sessionClaimFileName + ".lock",
	what:     "the session claim",
	lockWhat: "the session claim lock",
	busyWhat: "the session claim",
}

// SessionClaim records which session currently reads this identity's
// messages. It is ADVISORY: nothing in this package consults it to refuse
// another operation.
type SessionClaim struct {
	SessionID string    `json:"session_id"`
	PID       int       `json:"pid"`
	ClaimedAt time.Time `json:"claimed_at"`
}

// ClaimResult is the outcome of ClaimSession. When Claimed is false, Holder
// names the live session that holds the claim.
type ClaimResult struct {
	Claimed bool
	Holder  *SessionClaim
}

// pidAlive reports whether a process with this pid exists. Replaceable in
// tests.
var pidAlive = processAlive

// processAlive uses signal 0 (Linux/macOS): no signal is sent, only the
// existence and permission checks run. EPERM means the process exists but is
// owned by another user, so it is alive. Any other unexpected error is treated
// as alive: wrongly evicting a live holder is worse than keeping a dead claim.
func processAlive(pid int) bool {
	if pid <= 0 || pid > math.MaxInt32 {
		// Signal 0 to pid 0 or a negative pid targets a process group.
		return false
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = p.Signal(syscall.Signal(0))
	switch {
	case err == nil:
		return true
	case errors.Is(err, os.ErrProcessDone), errors.Is(err, syscall.ESRCH):
		return false
	default:
		// EPERM and anything unexpected: alive.
		return true
	}
}

// ClaimSession claims the store for sessionID on behalf of this process. It
// succeeds when there is no claim, the claim is the same session (the pid and
// time are refreshed), or the holder's pid is gone. Otherwise it returns
// Claimed=false with the holder. It waits for the claim lock for at most
// lockAcquireTimeout.
func (s *Store) ClaimSession(sessionID string) (ClaimResult, error) {
	return s.claimSession(sessionID, os.Getpid())
}

func (s *Store) claimSession(sessionID string, pid int) (ClaimResult, error) {
	return s.claimSessionAge(sessionID, pid, 0)
}

// ClaimSessionMaxAge is ClaimSession with an opt-in maximum claim age. A claim
// held by another session whose ClaimedAt is older than maxAge is treated as
// stale and replaced even if its pid is alive (the pid may have been reused by
// an unrelated process). A ClaimedAt more than claimSkewTolerance in the
// future (clock skew or a tampered file) is also treated as stale, so it cannot
// make a claim permanent; a smaller backwards step of the wall clock is
// tolerated so it does not make a live holder's claim replaceable.
// maxAge <= 0 disables the check and behaves exactly like ClaimSession. A live
// session that outlives maxAge must call this again to refresh ClaimedAt.
func (s *Store) ClaimSessionMaxAge(sessionID string, maxAge time.Duration) (ClaimResult, error) {
	return s.claimSessionAge(sessionID, os.Getpid(), maxAge)
}

// claimSkewTolerance is how far in the future a claim's ClaimedAt may be before
// it is treated as stale. It absorbs small backwards steps of the wall clock
// (for example NTP adjustments) without letting a skewed clock make a claim
// permanent.
const claimSkewTolerance = 5 * time.Second

// claimExpired reports whether c is stale by age. Disabled when maxAge <= 0.
func claimExpired(c *SessionClaim, maxAge time.Duration, now time.Time) bool {
	if maxAge <= 0 {
		return false
	}
	age := now.Sub(c.ClaimedAt)
	return age < -claimSkewTolerance || age > maxAge
}

func (s *Store) claimSessionAge(sessionID string, pid int, maxAge time.Duration) (ClaimResult, error) {
	if strings.TrimSpace(sessionID) == "" {
		return ClaimResult{}, usagef("session-claim", "pass a non-empty session id", "empty session id")
	}
	unlock, err := s.lockFile(sessionClaimFile)
	if err != nil {
		return ClaimResult{}, err
	}
	defer unlock()
	s.sweepTempFiles(sessionClaimFile)

	cur, err := s.readClaim()
	if err != nil {
		return ClaimResult{}, err
	}
	if cur != nil && cur.SessionID != sessionID && pidAlive(cur.PID) && !claimExpired(cur, maxAge, time.Now()) {
		return ClaimResult{Claimed: false, Holder: cur}, nil
	}
	mine := SessionClaim{SessionID: sessionID, PID: pid, ClaimedAt: time.Now().UTC()}
	if err := s.saveJSON(sessionClaimFile, mine); err != nil {
		return ClaimResult{}, err
	}
	return ClaimResult{Claimed: true, Holder: &mine}, nil
}

// ReleaseSession removes the claim if sessionID holds it. A missing claim or
// one held by another session is not an error and is left untouched.
func (s *Store) ReleaseSession(sessionID string) error {
	unlock, err := s.lockFile(sessionClaimFile)
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := s.readClaim()
	if err != nil {
		return err
	}
	if cur == nil || cur.SessionID != sessionID {
		return nil
	}
	if err := os.Remove(filepath.Join(s.dir, sessionClaimFileName)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return wrapError(KindConfig, "session-claim", "cannot remove the session claim",
			"check the store directory is writable", err)
	}
	return nil
}

// readClaim returns nil for a missing or unparseable file. An unparseable
// claim names nobody, so it is treated as absent and overwritten.
func (s *Store) readClaim() (*SessionClaim, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, sessionClaimFileName))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, wrapError(KindConfig, "session-claim", "cannot read the session claim",
			"check the store directory permissions", err)
	}
	var c SessionClaim
	if json.Unmarshal(b, &c) != nil || c.SessionID == "" {
		return nil, nil
	}
	return &c, nil
}
