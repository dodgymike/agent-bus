package httpapi_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// TUI-19: a delivered message carries the conversation id it was sent to.
//
// store.Message.ConversationID was already durable and already rode the relay
// envelope (CONV-TRACK-WIRE); the read path (/v1/messages, /v1/wait) dropped it
// in toWireMessage, so a client could only guess a message's conversation by
// matching members. These tests pin that the read path now carries it, that a
// directed send carries NO conversation_id key at all, and that a relayed
// conversation message carries it on the receiving bus.

// wireConversationID returns the conversation_id of message id in a raw batch,
// and whether the key was present at all.
func wireConversationID(t *testing.T, msgs []interface{}, id string) (string, bool) {
	t.Helper()
	for _, m := range msgs {
		mm, _ := m.(map[string]interface{})
		if got, _ := mm["message_id"].(string); got != id {
			continue
		}
		raw, present := mm["conversation_id"]
		s, _ := raw.(string)
		return s, present
	}
	t.Fatalf("message %q is not in the batch %v", id, msgs)
	return "", false
}

func TestWireMessageCarriesConversationID(t *testing.T) {
	srv, _ := newConversationSendServer(t)
	alice := enrolAndAuthenticate(t, srv, "alice")
	bob := enrolAndAuthenticate(t, srv, "bob")

	convID := createConversation(t, srv, alice, []string{bob.id}, "tui19-create")
	convMsgID, seq, _ := convMint(t, srv, alice, convID, "tui19-conv-send")
	rec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationSend,
		convSendBody(convID, b64("in the conversation"), "tui19-conv-send", alice.id, convMsgID, seq))
	if rec.Code != http.StatusCreated {
		t.Fatalf("conversation send = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	dm := sendOK(t, srv, alice, bob.id, b64("a plain dm"), "tui19-dm")
	dmID, _ := dm["message_id"].(string)

	for _, route := range []string{httpapi.RouteMessages, httpapi.RouteWait + "?timeout=1"} {
		t.Run(route, func(t *testing.T) {
			_, msgs := batchOf(t, authed(t, srv, bob, http.MethodGet, route, ""))
			got, present := wireConversationID(t, msgs, convMsgID)
			if !present || got != convID {
				t.Fatalf("the conversation message carries conversation_id %q (present=%v), want %q", got, present, convID)
			}
			if got, present := wireConversationID(t, msgs, dmID); present {
				t.Fatalf("the directed send carries conversation_id %q; a message sent to no conversation must omit the key", got)
			}
		})
	}
}

// TestWireMessageCarriesRelayedConversationID: the receiving bus serves the
// conversation id a relayed message arrived with, on its own read path.
func TestWireMessageCarriesRelayedConversationID(t *testing.T) {
	peerHub, peerSrv := newXBusPeer(t)
	mallory := enrolAndAuthenticate(t, peerSrv, "mallory")
	bridge := &xbusEgressBridge{peer: peerHub, homeBus: msgTestBusID}

	var aliceID string
	query := httpapi.CrossBusConversationMembersQuery(func(_ context.Context, _, _ string) ([]string, error) {
		return []string{aliceID, mallory.id}, nil
	})
	homeSrv, tracker := newXBusHome(t, query, bridge)
	trackFromPeer(t, tracker, trackedConvID)
	alice := enrolAndAuthenticate(t, homeSrv, "alice")
	aliceID = alice.id

	const key = "tui19-xbus"
	msgID, seq, _ := convMint(t, homeSrv, alice, trackedConvID, key)
	rec := authed(t, homeSrv, alice, http.MethodPost, httpapi.RouteConversationSend,
		convSendBody(trackedConvID, b64("relayed"), key, alice.id, msgID, seq))
	if rec.Code != http.StatusCreated {
		t.Fatalf("cross-bus conversation send = %d, want 201; body %s", rec.Code, rec.Body.String())
	}
	if err := bridge.lastErr(); err != nil {
		t.Fatalf("the peer bus refused the relayed message: %v", err)
	}

	_, msgs := batchOf(t, authed(t, peerSrv, mallory, http.MethodGet, httpapi.RouteMessages, ""))
	if len(msgs) != 1 {
		t.Fatalf("mallory reads %d messages on the peer bus, want 1", len(msgs))
	}
	mm, _ := msgs[0].(map[string]interface{})
	if got, _ := mm["conversation_id"].(string); got != trackedConvID {
		t.Fatalf("the relayed message on the receiving bus's read path carries conversation_id %q, want %q", got, trackedConvID)
	}
}

// TestWatchDeliversConversationID drives the REAL client against the REAL
// server (the composition discipline of TestClientSendVerifiesEndToEnd): the
// strict client decoder accepts the new field, validates it, and hands it to a
// Watch handler; a directed send arrives with no conversation id.
func TestWatchDeliversConversationID(t *testing.T) {
	srv, _ := newConversationSendServer(t)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	bus := composedBus{url: ts.URL}
	alice, aliceID := bus.enrolClient(t, "alice")
	bob, bobID := bus.enrolClient(t, "bob")
	pinComposedPeer(t, bob, alice, aliceID)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conv, err := alice.CreateConversation(ctx, client.CreateConversationOptions{Recipients: []string{bobID}})
	if err != nil {
		t.Fatalf("CreateConversation: %v", err)
	}
	convSent, err := alice.SendToConversation(ctx, client.ConversationSendOptions{ConversationID: conv.ConversationID, Body: []byte("in the conversation")})
	if err != nil {
		t.Fatalf("SendToConversation: %v", err)
	}
	dmSent, err := alice.Send(ctx, client.SendOptions{To: bobID, Body: []byte("a plain dm")})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}

	got := map[string]string{}
	if _, err := bob.Watch(ctx, client.WatchOptions{Max: 2, PollTimeout: time.Second}, func(m client.Message) error {
		got[m.MessageID] = m.ConversationID
		return nil
	}); err != nil {
		t.Fatalf("Watch: %v", err)
	}
	if c, ok := got[convSent.MessageID]; !ok || c != conv.ConversationID {
		t.Fatalf("the conversation message arrived with conversation id %q (delivered=%v), want %q", c, ok, conv.ConversationID)
	}
	if c, ok := got[dmSent.MessageID]; !ok || c != "" {
		t.Fatalf("the directed send arrived with conversation id %q (delivered=%v), want none", c, ok)
	}
}
