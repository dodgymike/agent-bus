// AUTH-14 — Open must refuse a Durable that lacks the txnLog seam.
//
// Before this task, hub.Open accepted ANY DurableLog. writeAdmitted
// (admission.go, AUTH-11) type-asserts h.durable to its unexported txnLog
// interface and, on failure, silently takes a narrower check-then-write path
// instead of refusing to admit a Durable it cannot run its re-check against —
// so a composition root that wired a Durable missing Begin (by a typo, a
// half-finished wrapper, or a future refactor) would start, serve, and only
// ever use the narrower window, with nothing anywhere saying so.
//
// There is NO exception: every DurableLog test double in this repo was
// instead given a real Begin, and the one case that looked like it could not
// (wait_test.go's probeLog, which needs to observe the commit instant) uses
// wal.LogOptions.Applier — a seam that already exists for exactly this —
// rather than wrapping Durable at all (reliability-reviewer, AUTH-14 review).
//
// Invariants read in full for this task: 1 (server-authoritative ids —
// Open's existing hard-refusal checks are the pattern this follows), 4
// (nothing acknowledged before durable), 10 (idempotency's send-vs-leave
// race AUTH-11 closed, which is exactly what the narrower window reopens).
package hub_test

import (
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// writeOnlyDurable implements ONLY Write — no Begin — which is exactly the
// shape Open now refuses: it is what a *wal.Log would look like if someone
// wrapped it and forgot to forward Begin.
type writeOnlyDurable struct{ l *wal.Log }

func (w *writeOnlyDurable) Write(e wal.Entry) (wal.Committed, error) { return w.l.Write(e) }

func openOptsOverWriteOnly(t *testing.T, dir string, lg *wal.Log, durable hub.DurableLog) hub.Options {
	t.Helper()
	return hub.Options{
		BusID:     testBusID,
		DataDir:   dir,
		Durable:   durable,
		Replay:    func(fn func(wal.Committed) error) (wal.Recovered, error) { return wal.Replay(lg.Path(), fn) },
		NextIndex: lg.Recovered().NextIndex,
		Roster:    hub.NewStaticRoster(),
	}
}

// TestOpenRefusesANonTransactionalDurable pins the refusal: a Durable with no
// Begin must not produce a usable hub.
func TestOpenRefusesANonTransactionalDurable(t *testing.T) {
	dir := t.TempDir()
	lg := openTestLog(t, dir, true)
	wo := &writeOnlyDurable{l: lg}

	h, err := hub.Open(openOptsOverWriteOnly(t, dir, lg, wo))
	if err == nil {
		t.Fatalf("hub.Open with a Durable that has no Begin method returned a usable hub (%p); writeAdmitted's AUTH-11 admission re-check cannot run under the WAL's transaction lock without Begin, and silently fell back to the narrower check-then-write window this refusal exists to catch", h)
	}
	if !strings.Contains(err.Error(), "Begin") {
		t.Fatalf("hub.Open error = %q, want it to name Begin so the wiring mistake is obvious in a composition root", err)
	}
	if !strings.Contains(err.Error(), "AUTH-11") {
		t.Fatalf("hub.Open error = %q, want it to point at AUTH-11 (admission.go), the re-check Begin's absence silently weakens", err)
	}
}

// TestOpenAcceptsARealWALLogAsDurable pins the non-regression half: the
// production Durable (*wal.Log) always has Begin, so Open's new check must
// never refuse it.
func TestOpenAcceptsARealWALLogAsDurable(t *testing.T) {
	dir := t.TempDir()
	lg := openTestLog(t, dir, true)

	if _, err := hub.Open(openOptsOverWriteOnly(t, dir, lg, lg)); err != nil {
		t.Fatalf("hub.Open with a real *wal.Log as Durable: %v, want no error", err)
	}
}
