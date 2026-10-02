package main

import (
	"context"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestTUIConversationGroupsByID is TUI-19's TUI proof: the conversations view
// groups a delivered message by the conversation id the bus put on it, not by
// matching members.
//
// The two conversations below have IDENTICAL membership, which is exactly the
// case a membership match cannot separate. A message whose sender is no longer
// a member still groups by its id (membership changes over time). Only a
// message with NO id falls back to the membership match, and it is marked.
func TestTUIConversationGroupsByID(t *testing.T) {
	const (
		selfID = "bus-a.me"
		alice  = "bus-a.alice"
		c1     = "bus-a.11111111-1111-4111-8111-111111111111"
		c2     = "bus-a.22222222-2222-4222-8222-222222222222"
	)
	members := []string{selfID, alice}

	p := newParticipant(context.Background(), nil)
	p.self, p.hasSelf = client.Identity{AgentID: selfID, BusID: "bus-a"}, true
	p.convs = []client.ConversationSummary{
		{ConversationID: c1, Creator: alice, Recipients: []string{selfID}},
		{ConversationID: c2, Creator: alice, Recipients: []string{selfID}},
	}
	for _, m := range []client.Message{
		{MessageID: "bus-a-1", From: alice, To: members, ConversationID: c1, Body: []byte("BODY-FOR-C1")},
		{MessageID: "bus-a-2", From: alice, To: members, ConversationID: c2, Body: []byte("BODY-FOR-C2")},
		{MessageID: "bus-a-3", From: alice, To: members, Body: []byte("BODY-NO-ID")},
		{MessageID: "bus-a-4", From: "bus-a.zed", To: []string{selfID, "bus-a.zed"}, ConversationID: c1, Body: []byte("BODY-C1-NONMEMBER")},
	} {
		p.addInbound(m)
	}
	p.appendEntry(entry{outgoing: true, id: "bus-a-6", to: members, conv: c2, body: []byte("BODY-OUT-C2")})

	render := func(sel int) string {
		p.sel[viewConversations] = sel
		return strings.Join(p.conversationLines(200), "\n")
	}

	v1 := render(0)
	for _, want := range []string{"BODY-FOR-C1", "BODY-C1-NONMEMBER", "BODY-NO-ID"} {
		if !strings.Contains(v1, want) {
			t.Errorf("conversation c1 view is missing %s:\n%s", want, v1)
		}
	}
	for _, unwanted := range []string{"BODY-FOR-C2", "BODY-OUT-C2"} {
		if strings.Contains(v1, unwanted) {
			t.Errorf("conversation c1 view shows %s, which carries c2's id — grouping is by membership, not id:\n%s", unwanted, v1)
		}
	}

	v2 := render(1)
	for _, want := range []string{"BODY-FOR-C2", "BODY-OUT-C2"} {
		if !strings.Contains(v2, want) {
			t.Errorf("conversation c2 view is missing %s:\n%s", want, v2)
		}
	}
	for _, unwanted := range []string{"BODY-FOR-C1", "BODY-C1-NONMEMBER"} {
		if strings.Contains(v2, unwanted) {
			t.Errorf("conversation c2 view shows %s, which carries c1's id:\n%s", unwanted, v2)
		}
	}

	// The id-less message is shown under both by the membership fallback, and
	// marked each time; nothing that carries an id is marked.
	for name, v := range map[string]string{"c1": v1, "c2": v2} {
		if n := strings.Count(v, "matched by membership, no conversation id"); n != 1 {
			t.Errorf("%s view marks %d messages as membership-matched, want exactly 1 (BODY-NO-ID):\n%s", name, n, v)
		}
	}
}
