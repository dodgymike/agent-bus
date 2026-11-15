package client

import (
	"context"
	"net/http"
	"testing"
)

// TestConversationRefusalCarriesIdempotencyKey (PLUGIN-29) pins that every
// refusal AFTER the request reached the bus carries the idempotency key on the
// error (IdempotencyKeyOf), because the bus may already have applied the write
// and the key is the only handle for a retry that is the SAME write (invariant
// 10). The caller supplies the key, so it is asserted verbatim.
func TestConversationRefusalCarriesIdempotencyKey(t *testing.T) {
	const goodConv = "bus-x.6f1c2a3b-4d5e-4f60-8a7b-9c0d1e2f3a4b"
	const key = "plugin29-key-0001"
	hostile := "bus-x.a\x1b[2K\rforged"

	goodMint := conversationMintResponseBody{
		MessageID: "bus-x-1", Seq: 1, Sender: "bus-x.agent-1", ConversationID: goodConv,
		Recipients: []string{"bus-x.agent-1", "bus-x.agent-2"},
	}
	membersRun := func(t *testing.T, bus *stubBus) error {
		_, err := bus.client(t, nil).ChangeConversationMembership(context.Background(), ChangeMembershipOptions{
			ConversationID: goodConv, Recipients: []string{"bus-x.agent-2"}, IdempotencyKey: key,
		})
		return err
	}
	cases := []struct {
		name string
		h    http.HandlerFunc
		run  func(t *testing.T, bus *stubBus) error
	}{
		{
			name: "create/hostile response fields",
			h: func(w http.ResponseWriter, r *http.Request) {
				stubWriteJSON(w, http.StatusCreated, conversationCreateResponseBody{
					ConversationID: hostile, Creator: "bus-x.agent-1", Recipients: []string{"bus-x.agent-2"}, CreatedAt: "2026-08-02T00:00:00Z",
				})
			},
			run: func(t *testing.T, bus *stubBus) error {
				_, err := bus.client(t, nil).CreateConversation(context.Background(), CreateConversationOptions{
					Recipients: []string{"bus-x.agent-2"}, IdempotencyKey: key,
				})
				return err
			},
		},
		{
			name: "members/hostile mint field",
			h: func(w http.ResponseWriter, r *http.Request) {
				m := goodMint
				m.MessageID = hostile
				stubWriteJSON(w, http.StatusCreated, m)
			},
			run: membersRun,
		},
		{
			name: "members/hostile skipped member",
			h: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == routeConversationMembersMint {
					stubWriteJSON(w, http.StatusCreated, goodMint)
					return
				}
				stubWriteJSON(w, http.StatusOK, conversationMembersChangeResponseBody{
					ConversationID: goodConv, Creator: "bus-x.agent-1", Recipients: []string{"bus-x.agent-2"},
					Skipped: []string{hostile},
				})
			},
			run: membersRun,
		},
		{
			name: "members/hostile response fields",
			h: func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == routeConversationMembersMint {
					stubWriteJSON(w, http.StatusCreated, goodMint)
					return
				}
				stubWriteJSON(w, http.StatusOK, conversationMembersChangeResponseBody{
					ConversationID: hostile, Creator: "bus-x.agent-1", Recipients: []string{"bus-x.agent-2"},
				})
			},
			run: membersRun,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			bus := newStubBus(t, "bus-x.agent-1", tc.h)
			err := tc.run(t, bus)
			if err == nil {
				t.Fatal("hostile response accepted, want a refusal")
			}
			if got := IdempotencyKeyOf(err); got != key {
				t.Fatalf("IdempotencyKeyOf(err) = %q, want %q: %v", got, key, err)
			}
			if got := NewErrorPayload(err).IdempotencyKey; got != key {
				t.Fatalf("error payload idempotency_key = %q, want %q", got, key)
			}
		})
	}
}
