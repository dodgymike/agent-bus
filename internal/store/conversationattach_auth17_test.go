// AUTH-17 — ConversationStore.Attach must refuse a Durable that lacks the
// txnLog seam, mirroring AUTH-14 (hub.Open) for the conversation-create path.
//
// Before this task, Attach accepted ANY ConversationDurableLog. writeAdmitted
// (conversationadmission.go, AUTH-16) type-asserts the attached log to its
// unexported conversationTxnLog interface and, on failure, silently fell back
// to a narrower check-then-write admission window instead of refusing a
// Durable it cannot run its re-check against — so a composition root that
// wired a Durable missing Begin (a typo, a half-finished wrapper, a future
// refactor) would start, serve, and only ever use the narrower window, with
// nothing anywhere saying so. AUTH-17 closes this the same way AUTH-14 closed
// it for hub.Open: refuse at Attach, unconditionally, and turn the fallback in
// writeAdmitted into a panic, since Attach's guarantee now makes it
// unreachable except as a programming error.
//
// Invariants read in full for this task: 1 (server-authoritative ids —
// Attach's existing nil/already-attached refusals are the pattern this
// follows), 3 (enrolment/roster — what the re-check this protects is FOR), 4
// (nothing acknowledged before durable), 10 (the create-vs-leave race AUTH-16
// closed, which is exactly what the narrower window reopens).
package store_test

import (
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// convWriteOnlyDurable implements ONLY Write — no Begin — which is exactly the
// shape Attach now refuses: it is what a *wal.Log would look like if someone
// wrapped it and forgot to forward Begin.
type convWriteOnlyDurable struct{ l *wal.Log }

func (w *convWriteOnlyDurable) Write(e wal.Entry) (wal.Committed, error) { return w.l.Write(e) }

// TestConversationStoreAttachRefusesNonTxnDurable pins the refusal: a Durable
// with no Begin must not be attachable, so writeAdmitted's AUTH-16 admission
// re-check can never silently run outside the WAL's transaction lock.
func TestConversationStoreAttachRefusesNonTxnDurable(t *testing.T) {
	dir := t.TempDir()
	lg := logging.New(&convCapLog{}, logging.LevelDebug)
	st, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: convBusID, Logger: lg})
	if err != nil {
		t.Fatalf("NewConversationStore: %v", err)
	}
	l, err := wal.Open(wal.LogOptions{Dir: dir, Logger: lg, Applier: st})
	if err != nil {
		t.Fatalf("wal.Open(%s): %v", dir, err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Errorf("closing the write-ahead log: %v", err)
		}
	})

	wo := &convWriteOnlyDurable{l: l}
	err = st.Attach(wo)
	if err == nil {
		t.Fatalf("Attach with a Durable that has no Begin method succeeded; writeAdmitted's AUTH-16 admission re-check cannot run under the WAL's transaction lock without Begin, and would silently fall back to the narrower check-then-write window this refusal exists to catch")
	}
	if !strings.Contains(err.Error(), "Begin") {
		t.Fatalf("Attach error = %q, want it to name Begin so the wiring mistake is obvious in a composition root", err)
	}
	if !strings.Contains(err.Error(), "AUTH-16") {
		t.Fatalf("Attach error = %q, want it to point at AUTH-16 (conversationadmission.go), the re-check Begin's absence silently weakens", err)
	}
}

// TestConversationStoreAttachAcceptsARealWALLogAsDurable pins the
// non-regression half: the production Durable (*wal.Log) always has Begin, so
// Attach's new check must never refuse it.
func TestConversationStoreAttachAcceptsARealWALLogAsDurable(t *testing.T) {
	dir := t.TempDir()
	lg := logging.New(&convCapLog{}, logging.LevelDebug)
	st, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: convBusID, Logger: lg})
	if err != nil {
		t.Fatalf("NewConversationStore: %v", err)
	}
	l, err := wal.Open(wal.LogOptions{Dir: dir, Logger: lg, Applier: st})
	if err != nil {
		t.Fatalf("wal.Open(%s): %v", dir, err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Errorf("closing the write-ahead log: %v", err)
		}
	})

	if err := st.Attach(l); err != nil {
		t.Fatalf("Attach with a real *wal.Log: %v, want no error", err)
	}
}
