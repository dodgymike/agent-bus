package client

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Wake budgets bound how often an unattended session is woken, and how often
// one sender can cause a reply. They are enforced here, in a CLI state file in
// the identity store, because the server has no such limit.
//
// The window is fixed, not sliding: the first consumption opens a window of
// WakeBudgetWindow, and the counter resets when it ends. State is per session
// (wake) and per session+sender (reply), so two sessions sharing one store do
// not spend each other's budget.

const (
	// DefaultWakeBudgetPerHour is the default number of wakes one session may
	// receive per WakeBudgetWindow.
	DefaultWakeBudgetPerHour = 60
	// DefaultReplyBudgetPerSender is the default number of replies a session may
	// send to one sender per WakeBudgetWindow.
	DefaultReplyBudgetPerSender = 3
	// WakeBudgetWindow is the length of every budget window.
	WakeBudgetWindow = time.Hour

	wakeBudgetFileName = "wake-budget.json"
	// wakeBudgetMaxEntries bounds the state file. When it is full of live
	// windows the call fails closed rather than growing the file.
	wakeBudgetEntriesDefault = 1024
)

// wakeBudgetMaxEntries is a variable only so a test can fill the table cheaply.
var wakeBudgetMaxEntries = wakeBudgetEntriesDefault

var wakeBudgetFile = storeFile{
	op:       "wake-budget",
	name:     wakeBudgetFileName,
	lockName: wakeBudgetFileName + ".lock",
	what:     "the wake budget",
	lockWhat: "the wake budget lock",
	busyWhat: "the wake budget",
}

// WakeLimits are the caller's chosen limits. A zero field means the documented
// default; a negative field is a usage error.
type WakeLimits struct {
	WakesPerWindow   int
	RepliesPerSender int
}

// Codes carried in BudgetResult.Code.
const (
	BudgetOK            = "ok"
	BudgetWakeExhausted = "wake-budget-exhausted"
	BudgetReplyExhaust  = "reply-budget-exhausted"
	BudgetStateCorrupt  = "state-corrupt"
	BudgetStateFull     = "state-full"
	BudgetBadSender     = "sender-not-qualified"
)

// BudgetResult is the outcome of a check-and-consume call.
type BudgetResult struct {
	// Allowed is true when one unit was consumed.
	Allowed bool
	// Code is one of the Budget* constants.
	Code string
	// Reason is a user-facing sentence; empty only when Allowed.
	Reason string
	// Used and Limit describe the counter after this call. Zero when unknown.
	Used  int
	Limit int
	// ResetsAt is when the window ends. Zero when unknown.
	ResetsAt time.Time
	// FailedClosed is true when the denial is because the state file could
	// not be trusted (corrupt or full), not because a budget was spent.
	FailedClosed bool
}

type budgetWindow struct {
	Start time.Time `json:"start"`
	Count int       `json:"count"`
}

type wakeBudgetState struct {
	Version int                     `json:"version"`
	Wakes   map[string]budgetWindow `json:"wakes"`
	Replies map[string]budgetWindow `json:"replies"`
}

func (l WakeLimits) resolve() (WakeLimits, error) {
	if l.WakesPerWindow < 0 || l.RepliesPerSender < 0 {
		return l, usagef("wake-budget", "pass limits of zero (default) or more",
			"negative wake budget limit")
	}
	if l.WakesPerWindow == 0 {
		l.WakesPerWindow = DefaultWakeBudgetPerHour
	}
	if l.RepliesPerSender == 0 {
		l.RepliesPerSender = DefaultReplyBudgetPerSender
	}
	return l, nil
}

// ConsumeWake spends one wake from sessionID's budget. A spent budget or an
// unreadable state file is a denial in the result, not an error (a corrupt
// file is treated as an exhausted budget). An error means the call could not
// run at all (bad arguments, lock timeout, write failure); the caller must
// treat that as "do not wake" too.
func (s *Store) ConsumeWake(sessionID string, limits WakeLimits, now time.Time) (BudgetResult, error) {
	return s.consumeBudget(sessionID, "", false, limits, now)
}

// ConsumeReply spends one reply from sessionID's budget for sender. Only a
// fully-qualified sender id counts; any other value is denied and consumes
// nothing.
func (s *Store) ConsumeReply(sessionID, sender string, limits WakeLimits, now time.Time) (BudgetResult, error) {
	if _, _, ok := splitQualifiedID(sender); !ok || !serverIDPattern.MatchString(sender) {
		return BudgetResult{
			Code:   BudgetBadSender,
			Reason: "reply refused: the sender is not a fully-qualified <bus-id>.<agent-id>, so it cannot be counted",
		}, nil
	}
	return s.consumeBudget(sessionID, sender, true, limits, now)
}

func (s *Store) consumeBudget(sessionID, sender string, reply bool, limits WakeLimits, now time.Time) (BudgetResult, error) {
	if !serverIDPattern.MatchString(sessionID) {
		return BudgetResult{}, usagef("wake-budget", "pass a session id of letters, digits, '.', '_' or '-' (1-256 bytes)", "invalid session id")
	}
	lim, err := limits.resolve()
	if err != nil {
		return BudgetResult{}, err
	}
	now = now.UTC()
	unlock, err := s.lockFile(wakeBudgetFile)
	if err != nil {
		return BudgetResult{}, err
	}
	defer unlock()
	s.sweepTempFiles(wakeBudgetFile)

	st, corrupt, err := s.readWakeBudget()
	if err != nil {
		return BudgetResult{}, err
	}
	if corrupt {
		return BudgetResult{
			Code:         BudgetStateCorrupt,
			FailedClosed: true,
			Reason: "refused: the wake budget file " + filepath.Join(s.dir, wakeBudgetFileName) +
				" is unreadable, so the budget is treated as spent; remove the file to reset it",
		}, nil
	}

	// Drop expired windows so the file stays bounded.
	for _, m := range []map[string]budgetWindow{st.Wakes, st.Replies} {
		for k, w := range m {
			if windowExpired(w, now) {
				delete(m, k)
			}
		}
	}

	table, key, limit := st.Wakes, sessionID, lim.WakesPerWindow
	code, what := BudgetWakeExhausted, "wake budget"
	if reply {
		table, key, limit = st.Replies, sessionID+"\x00"+sender, lim.RepliesPerSender
		code, what = BudgetReplyExhaust, "reply budget for "+sender
	}
	w, exists := table[key]
	if !exists {
		// Separate caps: reply traffic from many senders cannot deny wakes.
		if len(table) >= wakeBudgetMaxEntries {
			return BudgetResult{
				Code:         BudgetStateFull,
				FailedClosed: true,
				Reason:       "refused: the " + what + " table is full of active windows; try again after the hour",
			}, nil
		}
		w = budgetWindow{Start: now}
	}
	resets := w.Start.Add(WakeBudgetWindow)
	if w.Count >= limit {
		return BudgetResult{
			Code: code, Used: w.Count, Limit: limit, ResetsAt: resets,
			Reason: fmt.Sprintf("%s spent: %d of %d used this hour; resets at %s",
				what, w.Count, limit, resets.Format(time.RFC3339)),
		}, nil
	}
	w.Count++
	table[key] = w
	if err := s.saveJSON(wakeBudgetFile, st); err != nil {
		return BudgetResult{}, err
	}
	return BudgetResult{Allowed: true, Code: BudgetOK, Used: w.Count, Limit: limit, ResetsAt: resets}, nil
}

// windowExpired is true when the window has ended. A start far in the future
// (clock moved backwards) is also expired, so a bad clock cannot hold a
// budget for longer than one window.
func windowExpired(w budgetWindow, now time.Time) bool {
	return !now.Before(w.Start.Add(WakeBudgetWindow)) || w.Start.After(now.Add(WakeBudgetWindow))
}

// readWakeBudget returns an empty state for a missing file and corrupt=true
// for one that cannot be parsed or is structurally invalid. It does not
// overwrite a corrupt file.
func (s *Store) readWakeBudget() (st *wakeBudgetState, corrupt bool, err error) {
	fresh := &wakeBudgetState{Version: 1, Wakes: map[string]budgetWindow{}, Replies: map[string]budgetWindow{}}
	b, rerr := os.ReadFile(filepath.Join(s.dir, wakeBudgetFileName))
	if errors.Is(rerr, fs.ErrNotExist) {
		return fresh, false, nil
	}
	if rerr != nil {
		return nil, false, wrapError(KindConfig, "wake-budget", "cannot read the wake budget",
			"check the store directory permissions", rerr)
	}
	var got wakeBudgetState
	if json.Unmarshal(b, &got) != nil || got.Version != 1 || got.Wakes == nil || got.Replies == nil {
		return nil, true, nil
	}
	for _, m := range []map[string]budgetWindow{got.Wakes, got.Replies} {
		for _, w := range m {
			if w.Count < 0 || w.Start.IsZero() {
				return nil, true, nil
			}
		}
	}
	return &got, false, nil
}
