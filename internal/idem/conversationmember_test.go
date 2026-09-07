package idem_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/idem"
)

// TestConversationIdempotency is CONV-IDEM's proof at the applied-key layer the
// conversation plane reuses (internal/idem): the OpConversationMemberChange scope
// distinguishes the three invariant-10 cases and survives a "restart" via
// Recover. The full HTTP-level integration lives in
// internal/httpapi/conversationmembers_test.go; this pins the primitive the store
// leans on (ConversationStore.ChangeMembership writes exactly this Record kind in
// the same wal.Entry as the convmember record), so a regression in the scope or
// the outcome logic surfaces here rather than only end to end.
func TestConversationIdempotency(t *testing.T) {
	at := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	result := json.RawMessage(`{"conversation_id":"testbus.00000000-0000-4000-8000-000000000000"}`)

	newRecord := func(fpByte byte) idem.Record {
		return idem.Record{
			Agent:       testAgent,
			Op:          idem.OpConversationMemberChange,
			Key:         "chg-1",
			Fingerprint: fp(fpByte),
			Result:      result,
			CommittedAt: at,
		}
	}

	s := idem.NewStore(idem.StoreOptions{Now: func() time.Time { return at }})
	sc, err := idem.NewAgentScope(testAgent, idem.OpConversationMemberChange, "chg-1")
	if err != nil {
		t.Fatalf("NewAgentScope(OpConversationMemberChange): %v", err)
	}

	// Never seen -> OutcomeNew.
	if _, out := s.Lookup(sc, fp(1)); out != idem.OutcomeNew {
		t.Fatalf("an unseen membership-change key is %v, want OutcomeNew", out)
	}
	if err := s.Remember(newRecord(1)); err != nil {
		t.Fatalf("Remember: %v", err)
	}

	// CASE 1 — same key + SAME payload (same fingerprint) is a legitimate retry.
	rec, out := s.Lookup(sc, fp(1))
	if out != idem.OutcomeRetry {
		t.Fatalf("same key + same payload is %v, want OutcomeRetry", out)
	}
	if string(rec.Result) != string(result) {
		t.Fatalf("a retry must return the ORIGINAL result, got %s", rec.Result)
	}

	// CASE 2 — same key + DIFFERENT payload (a different new-recipient list, hence
	// a different fingerprint) is a protocol violation. It does NOT disconnect
	// (that is the caller's concern; here it is simply a distinct outcome).
	if _, out := s.Lookup(sc, fp(2)); out != idem.OutcomeViolation {
		t.Fatalf("same key + different payload is %v, want OutcomeViolation", out)
	}

	// A DIFFERENT agent's identical key is a different scope — no collision.
	other, err := idem.NewAgentScope("bus1.bob-2", idem.OpConversationMemberChange, "chg-1")
	if err != nil {
		t.Fatalf("NewAgentScope(other): %v", err)
	}
	if _, out := s.Lookup(other, fp(1)); out != idem.OutcomeNew {
		t.Fatalf("another agent's identical membership-change key is %v, want OutcomeNew", out)
	}
	// And the same key on the conversation CREATE operation is a different scope,
	// so a create and a membership change never dedup against each other.
	crossOp, err := idem.NewAgentScope(testAgent, idem.OpConversationCreate, "chg-1")
	if err != nil {
		t.Fatalf("NewAgentScope(create): %v", err)
	}
	if _, out := s.Lookup(crossOp, fp(1)); out != idem.OutcomeNew {
		t.Fatalf("the same key on conversation-create is %v, want OutcomeNew (domain separation)", out)
	}

	// CASE 3 — DURABLE ACROSS RESTART. The record round-trips through the on-disk
	// encoding and Recover rebuilds the applied key in a FRESH store, so a retry
	// after a restart still returns OutcomeRetry rather than re-applying.
	encoded, err := newRecord(1).Encode()
	if err != nil {
		t.Fatalf("Record.Encode: %v", err)
	}
	decoded, err := idem.DecodeRecord(encoded)
	if err != nil {
		t.Fatalf("DecodeRecord: %v", err)
	}
	if decoded.Op != idem.OpConversationMemberChange {
		t.Fatalf("decoded Op = %q, want %q", decoded.Op, idem.OpConversationMemberChange)
	}
	fresh := idem.NewStore(idem.StoreOptions{Now: func() time.Time { return at }})
	if err := fresh.Recover(decoded); err != nil {
		t.Fatalf("Recover after restart: %v", err)
	}
	if _, out := fresh.Lookup(sc, fp(1)); out != idem.OutcomeRetry {
		t.Fatalf("after a restart a same-payload retry is %v, want OutcomeRetry (durable across restart)", out)
	}
	if _, out := fresh.Lookup(sc, fp(2)); out != idem.OutcomeViolation {
		t.Fatalf("after a restart a different-payload reuse is %v, want OutcomeViolation", out)
	}
}
