package main

// LIVE-6-FU-REVOKE-TOMBSTONE: the composition-root wiring that makes an agent
// removal through auth.Service tombstone liveness at once.
//
// Deterministic: no sweep runs and no clock advances. Every assertion is made
// immediately after Leave returns, so a pass cannot come from
// Hub.SweepLiveness (which these tests never start).

import (
	"crypto/ed25519"
	"crypto/rand"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
)

func newTombstoneFixture(t *testing.T) (*auth.Service, *hub.Liveness) {
	t.Helper()
	minter, err := ids.NewAgentIDMinter("bus_tomb", ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: auth.NewMemoryRoster()})
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}
	lv, err := hub.NewLiveness(hub.DefaultLivenessThreshold, nil)
	if err != nil {
		t.Fatalf("NewLiveness: %v", err)
	}
	connectLivenessTombstones(svc, lv)
	return svc, lv
}

func enrolForTombstone(t *testing.T, svc *auth.Service, name string) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating a key: %v", err)
	}
	res, err := svc.Enrol(auth.EnrolRequest{Name: name, PublicKey: pub, IdempotencyKey: "tomb-" + name})
	if err != nil {
		t.Fatalf("enrolling %q: %v", name, err)
	}
	return res.AgentID
}

func TestConnectLivenessTombstones(t *testing.T) {
	t.Run("never observed agent is tombstoned and watchers are woken", func(t *testing.T) {
		svc, lv := newTombstoneFixture(t)
		id := enrolForTombstone(t, svc, "quiet")

		if got := lv.State(id).State; got != hub.LivenessUnknown {
			t.Fatalf("before removal: state = %s, want unknown", got)
		}
		w, err := lv.Watch("bus_tomb.watcher-1")
		if err != nil {
			t.Fatalf("Watch: %v", err)
		}
		defer w.Close()
		v0 := lv.Version()

		if _, err := svc.Leave(id); err != nil {
			t.Fatalf("Leave: %v", err)
		}

		e := lv.State(id)
		if e.State != hub.LivenessRemoved {
			t.Fatalf("after removal, with no sweep: state = %s, want removed; a removal through auth.Service must tombstone liveness at once, observed or not", e.State)
		}
		if lv.Version() <= v0 || e.Changed <= v0 {
			t.Fatalf("version %d -> %d, entry changed at %d; the tombstone must be published so a watcher's cursor moves", v0, lv.Version(), e.Changed)
		}
		select {
		case <-w.C():
		default:
			t.Fatalf("the liveness watcher was not signalled by the removal")
		}
	})

	t.Run("observed agent with its leave in flight is removed and not revived", func(t *testing.T) {
		svc, lv := newTombstoneFixture(t)
		id := enrolForTombstone(t, svc, "busy")

		// The leave request itself is an authenticated request, so the
		// middleware has called Begin before Leave runs.
		lv.Begin(id)
		if got := lv.State(id).State; got != hub.LivenessAlive {
			t.Fatalf("before removal: state = %s, want alive", got)
		}
		if _, err := svc.Leave(id); err != nil {
			t.Fatalf("Leave: %v", err)
		}
		if got := lv.State(id).State; got != hub.LivenessRemoved {
			t.Fatalf("after removal, with no sweep: state = %s, want removed", got)
		}
		// The request finishing must not revive it.
		lv.End(id)
		lv.Observe(id)
		if got := lv.State(id).State; got != hub.LivenessRemoved {
			t.Fatalf("after End/Observe following removal: state = %s, want removed (terminal)", got)
		}
	})
}
