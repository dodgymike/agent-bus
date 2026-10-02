package auth_test

// LIVE-6-FU-REVOKE-TOMBSTONE: the agent-removed hook.
//
// Service.Leave is the one place an agent leaves the roster at runtime. After
// the durable Roster.Remove and the session drop it calls the hook registered
// with SetAgentRemovedHook, which the composition root wires to the hub's
// liveness tracker (Liveness.Remove). These tests pin when the hook runs:
//
//   - once, with the removed id, after the agent is already absent from the
//     roster and its sessions are gone;
//   - again on an idempotent retry (AlreadyLeft), which is harmless because a
//     liveness tombstone is idempotent, and covers a first attempt whose hook
//     never ran;
//   - never when the durable removal failed, and never for a malformed id;
//   - never panics when no hook is registered.

import (
	"errors"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
)

// failingRemoveRoster is a MemoryRoster whose Remove always fails, standing in
// for a durable write that did not commit.
type failingRemoveRoster struct {
	*auth.MemoryRoster
}

var errRemoveFailed = errors.New("test: durable removal failed")

func (failingRemoveRoster) Remove(string, time.Time) (bool, error) {
	return false, errRemoveFailed
}

func TestLeaveAgentRemovedHook(t *testing.T) {
	t.Run("called once after the removal is applied", func(t *testing.T) {
		roster := auth.NewMemoryRoster()
		svc, _ := newService(t, auth.Options{Roster: roster})
		agentID, priv := enrolAgent(t, svc, "worker", "hook-1")

		ch, err := svc.BeginSession(agentID)
		if err != nil {
			t.Fatalf("BeginSession: %v", err)
		}
		if _, err := svc.CompleteSession(ch.Token, signToken(priv, ch.Token)); err != nil {
			t.Fatalf("CompleteSession: %v", err)
		}

		var got []string
		svc.SetAgentRemovedHook(func(id string) {
			got = append(got, id)
			// Ordering: by the time the hook runs, the agent is gone from the
			// roster and its session no longer authenticates.
			if _, ok := roster.Get(id); ok {
				t.Errorf("hook ran while %q was still on the roster; it must run after the removal", id)
			}
			if _, err := svc.Authenticate(ch.Token); !errors.Is(err, auth.ErrUnknownSession) {
				t.Errorf("hook ran while the agent's session still authenticated (Authenticate = %v); it must run after the session drop", err)
			}
		})

		if _, err := svc.Leave(agentID); err != nil {
			t.Fatalf("Leave: %v", err)
		}
		if len(got) != 1 || got[0] != agentID {
			t.Fatalf("hook calls = %q, want exactly [%q]", got, agentID)
		}

		// The idempotent retry calls it again; a liveness tombstone is
		// idempotent, so this is harmless.
		res, err := svc.Leave(agentID)
		if err != nil {
			t.Fatalf("second Leave: %v", err)
		}
		if !res.AlreadyLeft {
			t.Fatalf("second Leave did not report AlreadyLeft")
		}
		if len(got) != 2 || got[1] != agentID {
			t.Fatalf("hook calls after retry = %q, want [%q %q]", got, agentID, agentID)
		}
	})

	t.Run("not called when the durable removal fails", func(t *testing.T) {
		roster := failingRemoveRoster{auth.NewMemoryRoster()}
		svc, _ := newService(t, auth.Options{Roster: roster})
		agentID, _ := enrolAgent(t, svc, "worker", "hook-2")

		called := 0
		svc.SetAgentRemovedHook(func(string) { called++ })
		if _, err := svc.Leave(agentID); !errors.Is(err, errRemoveFailed) {
			t.Fatalf("Leave = %v, want the roster's removal error", err)
		}
		if called != 0 {
			t.Fatalf("hook called %d times after a failed removal, want 0: a removal that did not commit must not tombstone liveness", called)
		}
	})

	t.Run("not called for a malformed id", func(t *testing.T) {
		svc, _ := newService(t, auth.Options{Roster: auth.NewMemoryRoster()})
		called := 0
		svc.SetAgentRemovedHook(func(string) { called++ })
		if _, err := svc.Leave("not-qualified"); !errors.Is(err, auth.ErrUnknownAgent) {
			t.Fatalf("Leave(malformed) = %v, want auth.ErrUnknownAgent", err)
		}
		if called != 0 {
			t.Fatalf("hook called %d times for a malformed id, want 0", called)
		}
	})

	t.Run("no hook registered, and a nil hook clears it", func(t *testing.T) {
		svc, _ := newService(t, auth.Options{Roster: auth.NewMemoryRoster()})
		a, _ := enrolAgent(t, svc, "worker", "hook-3")
		if _, err := svc.Leave(a); err != nil {
			t.Fatalf("Leave with no hook: %v", err)
		}

		called := 0
		svc.SetAgentRemovedHook(func(string) { called++ })
		svc.SetAgentRemovedHook(nil)
		b, _ := enrolAgent(t, svc, "worker", "hook-4")
		if _, err := svc.Leave(b); err != nil {
			t.Fatalf("Leave after clearing the hook: %v", err)
		}
		if called != 0 {
			t.Fatalf("a cleared hook was called %d times", called)
		}
	})
}
