package client

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// PLUGIN-75: InboxOptions.PeekSeen, the subset delivery behind
// `agent-busctl inbox --wake-read`.

func TestInboxPeekSeenRecordsOnlyDeliveredSubset(t *testing.T) {
	l := newInboxLog(t, 4)
	_, c := newInboxBus(t, l)

	// Admit 3 of 4. PeekSeen names one admitted id (bus-x-2), one read but
	// not admitted (bus-x-4) and one never read; only bus-x-2 is recorded.
	res, err := c.Inbox(context.Background(), InboxOptions{
		Peek:     true,
		Admit:    func([]Message) int { return 3 },
		PeekSeen: func(InboxResult) []string { return []string{"bus-x-2", "bus-x-4", "bus-x-99", "bus-x-2"} },
	})
	if err != nil {
		t.Fatalf("peek: %v", err)
	}
	if res.Cursor != "" || storedCursor(t, c) != "" {
		t.Fatalf("PeekSeen moved the cursor: result %q stored %q", res.Cursor, storedCursor(t, c))
	}

	// The next read starts from the same cursor and skips only bus-x-2.
	res, err = c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	wantIDs(t, "read after PeekSeen", res.Messages, "bus-x-1", "bus-x-3", "bus-x-4")
	if res.Duplicates != 1 {
		t.Fatalf("duplicates = %d, want 1 (bus-x-2)", res.Duplicates)
	}
}

func TestInboxPeekSeenNotCalledOnDeliverError(t *testing.T) {
	l := newInboxLog(t, 2)
	_, c := newInboxBus(t, l)
	called := false
	writeErr := errors.New("stdout closed")
	_, err := c.Inbox(context.Background(), InboxOptions{
		Peek:     true,
		Deliver:  func(InboxResult) error { return writeErr },
		PeekSeen: func(InboxResult) []string { called = true; return []string{"bus-x-1"} },
	})
	if !errors.Is(err, writeErr) || called {
		t.Fatalf("err %v, PeekSeen called %v; want the Deliver error and no call", err, called)
	}
	if _, err := os.Stat(filepath.Join(c.Store().Dir(), inboxSeenFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("seen-set written after a failed Deliver (stat err %v)", err)
	}
}

func TestInboxPeekSeenIgnoredWithoutPeek(t *testing.T) {
	l := newInboxLog(t, 3)
	_, c := newInboxBus(t, l)
	called := false
	res, err := c.Inbox(context.Background(), InboxOptions{
		Admit:    func([]Message) int { return 1 },
		PeekSeen: func(InboxResult) []string { called = true; return []string{"bus-x-3"} },
	})
	if err != nil || called {
		t.Fatalf("err %v, PeekSeen called %v; want it ignored without Peek", err, called)
	}
	wantIDs(t, "read", res.Messages, "bus-x-1")
	res, err = c.Inbox(context.Background(), InboxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wantIDs(t, "next read", res.Messages, "bus-x-2", "bus-x-3")
}
