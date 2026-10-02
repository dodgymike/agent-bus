package main

// CONV-EXPIRY-SWEEP-FU-SEND-TOUCH wiring proof. internal/store proves
// ConversationStore.Apply raises a conversation's idle clock from a member
// message record; that only happens in the server if run() routes the "message"
// kind to the conversation store in its applier map. This test starts the real
// binary over a data dir whose log already holds two idle conversations, one of
// them with a recent member message, and lets the real idle sweep run. The
// untouched control is evicted; the touched one must not be.
//
// The control is what makes the negative assertion bounded. EvictIdle snapshots
// every candidate and then writes and logs their tombstones one at a time, so the
// control's EVICTED line alone does NOT prove the pass has finished; the touched
// conversation's tombstone may still be pending. The test therefore also waits
// for the sweeper's end-of-pass line ("conversation eviction sweep collected idle
// conversations", logged after EvictIdle returns). After that line, every
// eviction the pass made has been logged.

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/signing"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

const (
	sendTouchBusID     = "touchwire"
	sendTouchCreator   = sendTouchBusID + ".alice-1"
	sendTouchRecipient = sendTouchBusID + ".bob-1"
	msgConvEvicted     = "EVICTED an idle conversation"
	msgConvSweepPass   = "conversation eviction sweep collected idle conversations"
)

func TestConversationSendTouchWiredIntoServerReplay(t *testing.T) {
	dir := t.TempDir()
	created := time.Now().UTC().Add(-(store.MaxConversationIdle + 2*time.Hour))

	var touchedID, controlID string
	func() {
		lg := logging.New(&bytes.Buffer{}, logging.LevelError)
		st, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: sendTouchBusID, Logger: lg, Now: func() time.Time { return created }})
		if err != nil {
			t.Fatalf("NewConversationStore: %v", err)
		}
		l, err := wal.Open(wal.LogOptions{Dir: dir, Logger: lg, Applier: st})
		if err != nil {
			t.Fatalf("wal.Open(%s): %v", dir, err)
		}
		defer l.Close()
		if err := st.Attach(l); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		touched, err := st.Create(sendTouchCreator, "touched", []string{sendTouchRecipient})
		if err != nil {
			t.Fatalf("Create touched: %v", err)
		}
		control, err := st.Create(sendTouchCreator, "control", []string{sendTouchRecipient})
		if err != nil {
			t.Fatalf("Create control: %v", err)
		}
		touchedID, controlID = touched.ID, control.ID

		// A member send one hour ago, tagged with the touched conversation.
		sentAt := time.Now().UTC().Add(-time.Hour)
		m, err := store.NewMessage(sendTouchBusID, sendTouchRecipient, false, []string{sendTouchCreator}, 1, sentAt,
			[]byte("keep alive"), "", sentAt.UnixMilli(), bytes.Repeat([]byte{0xAB}, signing.SignatureSize))
		if err != nil {
			t.Fatalf("NewMessage: %v", err)
		}
		if m, err = m.WithConversationID(touchedID); err != nil {
			t.Fatalf("WithConversationID: %v", err)
		}
		raw, err := m.Encode()
		if err != nil {
			t.Fatalf("Encode: %v", err)
		}
		if _, err := l.Write(wal.Entry{Kind: store.RecordKind, Body: raw}); err != nil {
			t.Fatalf("writing the member message record: %v", err)
		}
	}()

	// -backfill-suffix-floors: this dir has history (agent ids in the message
	// record) and no floors file; the backfill derives the floors from the log.
	proc := startServerArgs(t, dir, "-bus-id", sendTouchBusID, "-backfill-suffix-floors", "-conv-sweep-interval", "50ms")
	proc.awaitServerStarted(t)

	// Wait for the control's eviction: proof a sweep pass has run over both.
	deadline := time.Now().Add(startupTimeout)
	for !sendTouchHasEviction(proc.snapshot(), controlID) {
		if time.Now().After(deadline) {
			t.Fatalf("the idle control conversation %s was never evicted; the sweep did not run, so nothing below would be evidence\n%s", controlID, proc.stderr())
		}
		time.Sleep(pollInterval)
	}
	// Then wait for the END of a pass: the control's line can be logged before the
	// same pass writes a tombstone for the touched conversation.
	for !sendTouchHasLine(proc.snapshot(), msgConvSweepPass) {
		if time.Now().After(deadline) {
			t.Fatalf("the sweeper never logged the end of a pass that collected something, although the control %s was evicted\n%s", controlID, proc.stderr())
		}
		time.Sleep(pollInterval)
	}
	if sendTouchHasEviction(proc.snapshot(), touchedID) {
		t.Fatalf("the server evicted conversation %s although its log holds a member message sent 1h ago; run() must route store.RecordKind to the conversation store so replay raises its idle clock\n%s", touchedID, proc.stderr())
	}
}

func sendTouchHasEviction(lines []string, id string) bool {
	for _, l := range lines {
		if strings.Contains(l, msgConvEvicted) && strings.Contains(l, "conversation_id="+id) {
			return true
		}
	}
	return false
}

func sendTouchHasLine(lines []string, msg string) bool {
	for _, l := range lines {
		if strings.Contains(l, msg) {
			return true
		}
	}
	return false
}
