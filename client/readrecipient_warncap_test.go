package client

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

// TestMisaddressedWarningsDoNotExhaustQuarantineWarnCap is
// SIGN-9-FU-READ-RECIPIENT-WARN-CAP's proof. It drives the REAL Client.Read
// over an httptest bus as reader bus-x.agent-1. All misaddressed messages come
// from an unpinned sender and are addressed to bus-x.carol-1.
//
//   - Read 1, below the cap: 10 distinct misaddressed messages with a second
//     copy of bus-x-5 directly after the first. All 11 are in Batch.Rejected
//     as not_addressed_to_reader; exactly 10 warning lines are logged, one
//     for bus-x-5 (the repeat is not counted twice).
//   - Read 2, still below the cap: the same 10 again. All are rejected again;
//     no warning is added.
//   - Read 3: 300 distinct misaddressed messages (the 10 plus 290 new). All
//     are rejected; the warnings stop at the cap with one suppression line.
//   - Read 4: a message for the reader whose id is already held in the
//     quarantine with a different body. Its quarantine warning ("refused
//     message ... a different body is already quarantined") must still be
//     logged: misaddressed warnings must not use up the quarantine's budget.
//
// It also asserts the misaddressed warnings total notAddressedMaxWarnings-1
// message lines plus exactly one suppression line, and that each message id
// appears in at most one warning line.
func TestMisaddressedWarningsDoNotExhaustQuarantineWarnCap(t *testing.T) {
	const (
		reader = "bus-x.agent-1"
		bob    = "bus-x.bob-1" // never pinned
		flood  = 300
		early  = 10
	)
	if flood <= notAddressedMaxWarnings || flood <= quarantineMaxWarnings {
		t.Fatalf("flood %d must exceed both caps (%d, %d)", flood, notAddressedMaxWarnings, quarantineMaxWarnings)
	}

	misaddressed := make([]Message, 0, flood)
	for i := 1; i <= flood; i++ {
		m := stubMessage(uint64(i), bob, fmt.Sprintf("for carol %d", i))
		m.To = []string{"bus-x.carol-1"}
		misaddressed = append(misaddressed, stubResign(m))
	}
	// The first 10, with bus-x-5 served twice in a row.
	first := append([]Message{}, misaddressed[:5]...)
	first = append(first, misaddressed[4])
	first = append(first, misaddressed[5:early]...)

	// A message for the reader whose id is already held with another body.
	conflictHeld := stubResign(stubMessage(1000, bob, "the body already held"))
	conflictServed := stubResign(stubMessage(1000, bob, "a different body under the same id"))

	var calls int32
	bus := newStubBus(t, reader, func(w http.ResponseWriter, r *http.Request) {
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			stubWriteJSON(w, http.StatusOK, Batch{Messages: first, Cursor: "c1"})
		case 2:
			stubWriteJSON(w, http.StatusOK, Batch{Messages: misaddressed[:early], Cursor: "c2"})
		case 3:
			stubWriteJSON(w, http.StatusOK, Batch{Messages: misaddressed, Cursor: "c3"})
		default:
			stubWriteJSON(w, http.StatusOK, Batch{Messages: []Message{conflictServed}, Cursor: "c4"})
		}
	})
	bus.NoAutoPin = true
	c := bus.client(t, nil)

	if res, err := c.quarantineStore().PutMessage(conflictHeld); err != nil || !res.Stored {
		t.Fatalf("seed quarantine: stored=%v err=%v", res.Stored, err)
	}

	countNotAddressed := func(b Batch) int {
		n := 0
		for _, rj := range b.Rejected {
			if rj.Reason == RejectedNotAddressedToReader {
				n++
			}
		}
		return n
	}
	// notAddressedLines counts the misaddressed message lines and suppression
	// lines in Store.Warnings, and how many lines name each message id.
	notAddressedLines := func() (lines, summaries int, perID map[string]int) {
		perID = map[string]int{}
		for _, w := range c.Store().Warnings() {
			switch {
			case strings.Contains(w, "further not_addressed_to_reader warnings from this store are suppressed"):
				summaries++
			case strings.Contains(w, "NOT HELD:") && strings.Contains(w, "not addressed to this reader"):
				lines++
				perID[strings.Fields(strings.SplitN(w, "message ", 2)[1])[0]]++
			}
		}
		return lines, summaries, perID
	}

	b1, err := c.Read(context.Background(), ReadOptions{})
	if err != nil {
		t.Fatalf("Read 1: %v", err)
	}
	if got := countNotAddressed(b1); got != len(first) || len(b1.Messages) != 0 {
		t.Fatalf("Read 1: %d not_addressed_to_reader rejections and %d delivered, want %d and 0: every copy must be rejected", got, len(b1.Messages), len(first))
	}
	if lines, _, perID := notAddressedLines(); lines != early || perID["bus-x-5"] != 1 {
		t.Fatalf("Read 1: %d warning lines (bus-x-5 in %d), want %d (bus-x-5 in 1): a repeated message id must not be warned or counted twice", lines, perID["bus-x-5"], early)
	}
	afterFirst := len(c.Store().Warnings())

	b2, err := c.Read(context.Background(), ReadOptions{})
	if err != nil {
		t.Fatalf("Read 2: %v", err)
	}
	if got := countNotAddressed(b2); got != early {
		t.Fatalf("Read 2: %d not_addressed_to_reader rejections, want %d: a repeat must still be rejected", got, early)
	}
	if n := len(c.Store().Warnings()); n != afterFirst {
		t.Fatalf("Read 2 added %d warnings below the cap; message ids already reported must add none", n-afterFirst)
	}

	b3, err := c.Read(context.Background(), ReadOptions{})
	if err != nil {
		t.Fatalf("Read 3: %v", err)
	}
	if got := countNotAddressed(b3); got != flood {
		t.Fatalf("Read 3: %d not_addressed_to_reader rejections, want %d", got, flood)
	}

	if _, err := c.Read(context.Background(), ReadOptions{}); err != nil {
		t.Fatalf("Read 4: %v", err)
	}

	warnings := c.Store().Warnings()
	if !strings.Contains(strings.Join(warnings, "\n"), "refused message bus-x-1000") {
		t.Fatalf("the quarantine conflict warning for bus-x-1000 was suppressed after a flood of misaddressed messages; last warnings:\n%s",
			strings.Join(warnings[max0(len(warnings)-3):], "\n"))
	}

	lines, summaries, perID := notAddressedLines()
	if lines != notAddressedMaxWarnings-1 || summaries != 1 {
		t.Fatalf("misaddressed warnings: %d message lines and %d suppression lines, want %d and 1", lines, summaries, notAddressedMaxWarnings-1)
	}
	for id, n := range perID {
		if n != 1 {
			t.Errorf("message %s warned %d times, want once", id, n)
		}
	}
}

func max0(n int) int {
	if n < 0 {
		return 0
	}
	return n
}
