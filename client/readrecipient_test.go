package client

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestReadRejectsMessageNotAddressedToReader is SIGN-9-FU-READ-RECIPIENT's
// proof. It drives the REAL Client.Read over an httptest bus as reader
// bus-x.agent-1 and asserts that a message whose recipient list (To) does not
// contain the reader's exact fully-qualified id never reaches the caller:
//
//   - signed by a PINNED sender for ANOTHER agent: the signature verifies, and
//     the message is still rejected with not_addressed_to_reader;
//   - signed for the reader among several recipients: delivered;
//   - signed for a case variant of the reader's id: rejected (invariant 2,
//     ids compare byte for byte, as releaseAddressedTo does for PLUGIN-58);
//   - an UNPINNED sender's message for another agent, or for a case variant
//     of the reader, is rejected not_addressed_to_reader and NOT quarantined:
//     a message for someone else is not this reader's to hold or release;
//   - a whitespace-padded recipient is refused before verification:
//     validateBatch rejects the whole response (an id with characters no
//     agent id contains), so no body is delivered and nothing is held;
//   - an unpinned sender's message for the reader is still quarantined;
//   - no body of a rejected message is delivered, the rejection names the
//     reason, a warning is logged, the cursor advances, and a second Read on
//     the same connection succeeds (nothing disconnects, invariant 10).
func TestReadRejectsMessageNotAddressedToReader(t *testing.T) {
	const (
		reader = "bus-x.agent-1"
		alice  = "bus-x.alice-1" // pinned
		bob    = "bus-x.bob-1"   // never pinned
		poison = "POISON-BODY-READ-RECIPIENT"
	)

	withTo := func(m Message, to ...string) Message {
		m.To = to
		return stubResign(m)
	}

	forOther := withTo(stubMessage(1, alice, poison+" for carol"), "bus-x.carol-1")
	amongSeveral := withTo(stubMessage(2, alice, "for the reader among several"), "bus-x.carol-1", reader, "bus-o.dave-1")
	caseUpper := withTo(stubMessage(3, alice, poison+" agent half upper"), "bus-x.AGENT-1")
	caseBus := withTo(stubMessage(4, alice, poison+" bus half upper"), "BUS-X.agent-1")
	unpinnedOther := withTo(stubMessage(6, bob, poison+" unpinned for carol"), "bus-x.carol-1")
	unpinnedCase := withTo(stubMessage(8, bob, poison+" unpinned case"), "bus-x.Agent-1")
	unpinnedMine := withTo(stubMessage(9, bob, "unpinned for the reader"), reader)

	for _, m := range []Message{forOther, amongSeveral, caseUpper, caseBus} {
		if m.Signature == "" {
			t.Fatalf("fixture %s did not sign; it must verify so the recipient check is what refuses it", m.MessageID)
		}
	}

	served := []Message{forOther, amongSeveral, caseUpper, caseBus, unpinnedOther, unpinnedCase, unpinnedMine}
	bus := newStubBus(t, reader, func(w http.ResponseWriter, r *http.Request) {
		stubWriteJSON(w, http.StatusOK, Batch{Messages: served, Cursor: "cursor-after-9"})
	})
	bus.NoAutoPin = true
	c := bus.client(t, nil)
	ring, ok := c.Config().KeyRing.(*DirKeyRing)
	if !ok {
		t.Fatalf("default KeyRing is %T, want *DirKeyRing", c.Config().KeyRing)
	}
	alicePub, _ := stubSenderKey(alice)
	if _, err := ring.PinIfAbsent(alice, alicePub); err != nil {
		t.Fatalf("pin alice: %v", err)
	}

	batch, err := c.Read(context.Background(), ReadOptions{})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}

	if len(batch.Messages) != 1 || batch.Messages[0].MessageID != "bus-x-2" {
		var ids []string
		for _, m := range batch.Messages {
			ids = append(ids, m.MessageID)
		}
		t.Fatalf("delivered %v, want exactly [bus-x-2] (signed for the reader among several)", ids)
	}
	for _, m := range batch.Messages {
		if bytes.Contains(m.Body, []byte(poison)) {
			t.Errorf("a POISON body reached Batch.Messages in %s", m.MessageID)
		}
	}

	wantRejected := map[string]RejectionReason{
		"bus-x-1": RejectedNotAddressedToReader,
		"bus-x-3": RejectedNotAddressedToReader,
		"bus-x-4": RejectedNotAddressedToReader,
		"bus-x-6": RejectedNotAddressedToReader,
		"bus-x-8": RejectedNotAddressedToReader,
	}
	if len(batch.Rejected) != len(wantRejected) {
		t.Fatalf("Rejected has %d entries, want %d: %+v", len(batch.Rejected), len(wantRejected), batch.Rejected)
	}
	for _, rj := range batch.Rejected {
		want, ok := wantRejected[rj.MessageID]
		if !ok {
			t.Errorf("unexpected rejection %+v", rj)
			continue
		}
		if rj.Reason != want {
			t.Errorf("%s rejected as %q, want %q (detail %q)", rj.MessageID, rj.Reason, want, rj.Detail)
		}
		if strings.Contains(rj.Detail, poison) {
			t.Errorf("%s Detail carries the body: %q", rj.MessageID, rj.Detail)
		}
		if rj.Reason == RejectedNotAddressedToReader && !strings.Contains(rj.Detail, reader) {
			t.Errorf("%s Detail does not name the reader %s: %q", rj.MessageID, reader, rj.Detail)
		}
		if RejectionTrust(rj) != TrustRejected {
			t.Errorf("%s trust label %q, want %q", rj.MessageID, RejectionTrust(rj), TrustRejected)
		}
	}

	// Only the unpinned message actually addressed to the reader is held.
	if len(batch.Quarantined) != 1 || batch.Quarantined[0].MessageID != "bus-x-9" {
		t.Fatalf("Quarantined = %+v, want exactly bus-x-9", batch.Quarantined)
	}
	held, err := c.Store().Quarantine(QuarantineLimits{}).List(bob)
	if err != nil {
		t.Fatalf("quarantine List: %v", err)
	}
	if len(held) != 1 || held[0].MessageID != "bus-x-9" {
		t.Fatalf("quarantine on disk = %+v, want only bus-x-9: a message for someone else must not be held", held)
	}

	if batch.Cursor != "cursor-after-9" {
		t.Fatalf("cursor = %q, want cursor-after-9: the cursor must advance past rejected messages", batch.Cursor)
	}

	logged := strings.Join(c.Store().Warnings(), "\n")
	if !strings.Contains(logged, "not addressed to this reader") || !strings.Contains(logged, "bus-x-1") {
		t.Fatalf("no loud warning for the misaddressed message; warnings:\n%s", logged)
	}

	// Nothing disconnected: the same client reads again with the same verdicts.
	again, err := c.Read(context.Background(), ReadOptions{})
	if err != nil {
		t.Fatalf("second Read: %v", err)
	}
	if len(again.Messages) != 1 || len(again.Rejected) != len(wantRejected) {
		t.Fatalf("second read: %d delivered, %d rejected; want the same verdicts", len(again.Messages), len(again.Rejected))
	}

	// Whitespace variants: refused before verification, whole response.
	for _, tc := range []struct {
		name string
		m    Message
	}{
		{"pinned leading space", withTo(stubMessage(5, alice, poison+" ws pinned"), " "+reader)},
		{"unpinned trailing space", withTo(stubMessage(7, bob, poison+" ws unpinned"), reader+" ")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wsBus := newStubBus(t, reader, func(w http.ResponseWriter, r *http.Request) {
				stubWriteJSON(w, http.StatusOK, Batch{Messages: []Message{tc.m}, Cursor: "cursor-ws"})
			})
			wsBus.NoAutoPin = true
			wc := wsBus.client(t, nil)
			if _, err := wc.Config().KeyRing.(*DirKeyRing).PinIfAbsent(alice, alicePub); err != nil {
				t.Fatalf("pin alice: %v", err)
			}
			got, err := wc.Read(context.Background(), ReadOptions{})
			if err == nil {
				t.Fatalf("Read accepted a whitespace-padded recipient: %+v", got)
			}
			if !strings.Contains(err.Error(), "recipient id") {
				t.Fatalf("Read failed for another reason: %v", err)
			}
			if len(got.Messages) != 0 || len(got.Quarantined) != 0 {
				t.Fatalf("a whitespace-addressed message was delivered or held: %+v", got)
			}
			if held, _ := wc.Store().Quarantine(QuarantineLimits{}).List(bob); len(held) != 0 {
				t.Fatalf("quarantine holds %+v", held)
			}
		})
	}
}
