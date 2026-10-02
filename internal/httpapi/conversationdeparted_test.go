package httpapi_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dodgymike/agent-bus/internal/httpapi"
)

// CONV-DOCS-FU-DEPARTED-MEMBER: a conversation with a member that has LEFT the
// bus (POST /v1/leave) must stay usable. Operator ruling 2026-10-02: a send
// SKIPS departed members and reports them; `members set` works and can remove a
// departed id (never 500); a creator-departed conversation stays sendable with
// frozen membership; a send whose every other member has left is a 409 with the
// stable code conversation_no_deliverable_members. Before the fix, every send
// answered 404 "unknown recipient" and every membership change answered 500.
//
// Every departure here is REAL: the agent calls POST /v1/leave with its own
// session, which commits the roster tombstone exactly as `agent-busctl leave`
// does.

// leaveBus makes agent a leave the bus through the real route.
func leaveBus(t *testing.T, srv *httpapi.Server, a testAgent) {
	t.Helper()
	if rec := authed(t, srv, a, http.MethodPost, httpapi.RouteLeave, `{}`); rec.Code != http.StatusOK {
		t.Fatalf("POST %s for %s = %d %s, want 200", httpapi.RouteLeave, a.id, rec.Code, rec.Body.String())
	}
}

// departedMint is the first leg, returning the raw body so the test can read
// both "recipients" (the set to sign) and "skipped".
func departedMint(t *testing.T, srv *httpapi.Server, from testAgent, convID, key string) (messageID string, seq uint64, recipients, skipped []string) {
	t.Helper()
	rec := authed(t, srv, from, http.MethodPost, httpapi.RouteConversationMint,
		fmt.Sprintf(`{"conversation_id":%q,"idempotency_key":%q}`, convID, key))
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST %s = %d, want 201; body %s", httpapi.RouteConversationMint, rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	messageID, _ = body["message_id"].(string)
	rawSeq, _ := body["seq"].(float64)
	return messageID, uint64(rawSeq), toStringSlice(body["recipients"]), toStringSlice(body["skipped"])
}

// departedSendBody is convSendBody plus an optional signed_recipients echo.
func departedSendBody(convID, payloadB64, key, sender, messageID string, seq uint64, signed []string) string {
	base := convSendBody(convID, payloadB64, key, sender, messageID, seq)
	if signed == nil {
		return base
	}
	return base[:len(base)-1] + fmt.Sprintf(`,"signed_recipients":[%s]}`, quoteIDs(signed))
}

func departedSend(t *testing.T, srv *httpapi.Server, from testAgent, convID, payloadB64, key, messageID string, seq uint64, signed []string) *httptest.ResponseRecorder {
	t.Helper()
	return authed(t, srv, from, http.MethodPost, httpapi.RouteConversationSend,
		departedSendBody(convID, payloadB64, key, from.id, messageID, seq, signed))
}

func sameIDs(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for _, w := range want {
		if !containsID(got, w) {
			return false
		}
	}
	return true
}

func TestConversationDepartedMember(t *testing.T) {
	t.Run("a send skips a member that left and reports it", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		alice := enrolAndAuthenticate(t, srv, "alice")
		bob := enrolAndAuthenticate(t, srv, "bob")
		convID := createConversation(t, srv, creator, []string{alice.id, bob.id}, "dep-create-1")

		leaveBus(t, srv, bob)

		msgID, seq, recipients, mintSkipped := departedMint(t, srv, creator, convID, "dep-send-1")
		rec := departedSend(t, srv, creator, convID, b64("bob has left"), "dep-send-1", msgID, seq, nil) // no signed_recipients echo: an older client
		if rec.Code != http.StatusCreated {
			t.Fatalf("send to a conversation with a departed member = %d, want 201 (skip the departed member); body %s", rec.Code, rec.Body.String())
		}
		if !sameIDs(recipients, []string{creator.id, alice.id}) || !sameIDs(mintSkipped, []string{bob.id}) {
			t.Fatalf("mint returned recipients %v skipped %v, want {creator, alice} and [bob]", recipients, mintSkipped)
		}
		body := decodeBody(t, rec)
		if got := toStringSlice(body["skipped"]); !sameIDs(got, []string{bob.id}) {
			t.Fatalf("send result skipped = %v, want [%s]; body %s", got, bob.id, rec.Body.String())
		}
		if got := toStringSlice(body["to"]); containsID(got, bob.id) {
			t.Fatalf("send result to = %v still names the departed member", got)
		}
		if !receives(t, srv, alice, msgID) {
			t.Fatalf("alice (still a member) did not receive %s", msgID)
		}
	})

	t.Run("a conversation whose creator left stays sendable with frozen membership", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		alice := enrolAndAuthenticate(t, srv, "alice")
		bob := enrolAndAuthenticate(t, srv, "bob")
		convID := createConversation(t, srv, creator, []string{alice.id, bob.id}, "dep-create-2")

		leaveBus(t, srv, creator)

		msgID, seq, recipients, _ := departedMint(t, srv, alice, convID, "dep-send-2")
		rec := departedSend(t, srv, alice, convID, b64("creator has left"), "dep-send-2", msgID, seq, recipients)
		if rec.Code != http.StatusCreated {
			t.Fatalf("send after the creator left = %d, want 201; body %s", rec.Code, rec.Body.String())
		}
		if got := toStringSlice(decodeBody(t, rec)["skipped"]); !sameIDs(got, []string{creator.id}) {
			t.Fatalf("skipped = %v, want [%s]", got, creator.id)
		}
		if !receives(t, srv, bob, msgID) {
			t.Fatalf("bob did not receive %s", msgID)
		}
	})

	t.Run("every other member gone is 409 conversation_no_deliverable_members and nothing is sent", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		bob := enrolAndAuthenticate(t, srv, "bob")
		convID := createConversation(t, srv, creator, []string{bob.id}, "dep-create-3")

		leaveBus(t, srv, bob)

		msgID, seq, _, _ := departedMint(t, srv, creator, convID, "dep-send-3")
		rec := departedSend(t, srv, creator, convID, b64("anyone?"), "dep-send-3", msgID, seq, nil)
		if rec.Code != http.StatusConflict {
			t.Fatalf("send with every other member gone = %d, want 409; body %s", rec.Code, rec.Body.String())
		}
		if code, _ := decodeBody(t, rec)["code"].(string); code != httpapi.CodeConversationNoDeliverableMembers {
			t.Fatalf("error code = %q, want %q; body %s", code, httpapi.CodeConversationNoDeliverableMembers, rec.Body.String())
		}
		if n := totalReceived(t, srv, creator); n != 0 {
			t.Fatalf("creator sees %d messages after a refused send, want 0", n)
		}
	})

	t.Run("members set removes a departed member (no 500) and reports it skipped", func(t *testing.T) {
		srv, conv := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		alice := enrolAndAuthenticate(t, srv, "alice")
		bob := enrolAndAuthenticate(t, srv, "bob")
		convID := createConversation(t, srv, creator, []string{alice.id, bob.id}, "dep-create-4")

		leaveBus(t, srv, bob)

		eventID, rec := changeMembership(t, srv, creator, convID, []string{alice.id}, b64("removing bob"), "dep-chg-4")
		if rec.Code != http.StatusOK {
			t.Fatalf("members set removing a departed member = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		body := decodeBody(t, rec)
		if got := toStringSlice(body["recipients"]); !sameIDs(got, []string{alice.id}) {
			t.Fatalf("new recipients = %v, want [%s]", got, alice.id)
		}
		if got := toStringSlice(body["skipped"]); !sameIDs(got, []string{bob.id}) {
			t.Fatalf("change event skipped = %v, want [%s]", got, bob.id)
		}
		if rec2, ok := conv.Get(convID); !ok || !sameIDs(rec2.Recipients, []string{alice.id}) {
			t.Fatalf("durable membership = %+v, want [%s]", rec2.Recipients, alice.id)
		}
		if n := receiveCount(t, srv, alice, eventID); n != 1 {
			t.Fatalf("alice holds %d copies of the change event, want 1", n)
		}

		// The repaired conversation sends with nothing skipped.
		msgID, seq, recipients, skipped := departedMint(t, srv, creator, convID, "dep-send-4")
		if len(skipped) != 0 {
			t.Fatalf("after removing bob the mint still skips %v", skipped)
		}
		if rec := departedSend(t, srv, creator, convID, b64("repaired"), "dep-send-4", msgID, seq, recipients); rec.Code != http.StatusCreated {
			t.Fatalf("send after the repair = %d, want 201; body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("members set works when every other member has left", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		bob := enrolAndAuthenticate(t, srv, "bob")
		dave := enrolAndAuthenticate(t, srv, "dave")
		convID := createConversation(t, srv, creator, []string{bob.id, dave.id}, "dep-create-5")

		leaveBus(t, srv, bob)
		leaveBus(t, srv, dave)

		_, rec := changeMembership(t, srv, creator, convID, []string{dave.id}, b64("removing bob"), "dep-chg-5")
		if rec.Code != http.StatusOK {
			t.Fatalf("members set with every other member gone = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		if got := toStringSlice(decodeBody(t, rec)["skipped"]); !sameIDs(got, []string{bob.id, dave.id}) {
			t.Fatalf("change event skipped = %v, want [bob dave]", got)
		}
	})

	t.Run("a retry after a member left between attempts returns the ORIGINAL result", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		alice := enrolAndAuthenticate(t, srv, "alice")
		bob := enrolAndAuthenticate(t, srv, "bob")
		convID := createConversation(t, srv, creator, []string{alice.id, bob.id}, "dep-create-6")

		msgID, seq, _, _ := departedMint(t, srv, creator, convID, "dep-send-6")
		first := departedSend(t, srv, creator, convID, b64("before bob left"), "dep-send-6", msgID, seq, nil)
		if first.Code != http.StatusCreated {
			t.Fatalf("original send = %d, want 201; body %s", first.Code, first.Body.String())
		}

		leaveBus(t, srv, bob)

		// The SAME request again: same key, same body, same reservation.
		retry := departedSend(t, srv, creator, convID, b64("before bob left"), "dep-send-6", msgID, seq, nil)
		if retry.Code != http.StatusCreated {
			t.Fatalf("retry after bob left = %d, want 201 with the original result (invariant 10); body %s", retry.Code, retry.Body.String())
		}
		if retry.Header().Get(httpapi.IdempotencyReplayedHeader) != "true" {
			t.Fatalf("retry was not marked replayed; a second message may have been written")
		}
		if retry.Body.String() != first.Body.String() {
			t.Fatalf("retry body differs from the original:\n original %s\n retry    %s", first.Body.String(), retry.Body.String())
		}
		if n := receiveCount(t, srv, alice, msgID); n != 1 {
			t.Fatalf("alice holds %d copies, want exactly 1 (no re-apply)", n)
		}

		// The same key with a DIFFERENT body is still a violation, not a replay.
		bad := departedSend(t, srv, creator, convID, b64("something else"), "dep-send-6", msgID, seq, nil)
		if bad.Code != http.StatusConflict {
			t.Fatalf("same key, different body after a departure = %d, want 409; body %s", bad.Code, bad.Body.String())
		}
	})

	t.Run("a member leaving between mint and send is 409 conversation_membership_changed; re-mint recovers", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		alice := enrolAndAuthenticate(t, srv, "alice")
		bob := enrolAndAuthenticate(t, srv, "bob")
		convID := createConversation(t, srv, creator, []string{alice.id, bob.id}, "dep-create-7")

		msgID, seq, recipients, _ := departedMint(t, srv, creator, convID, "dep-send-7")
		leaveBus(t, srv, bob)

		rec := departedSend(t, srv, creator, convID, b64("raced"), "dep-send-7", msgID, seq, recipients)
		if rec.Code != http.StatusConflict {
			t.Fatalf("send with a stale signed set = %d, want 409; body %s", rec.Code, rec.Body.String())
		}
		if code, _ := decodeBody(t, rec)["code"].(string); code != httpapi.CodeConversationMembershipChanged {
			t.Fatalf("error code = %q, want %q", code, httpapi.CodeConversationMembershipChanged)
		}

		msgID2, seq2, recipients2, skipped2 := departedMint(t, srv, creator, convID, "dep-send-7")
		if msgID2 != msgID || seq2 != seq {
			t.Fatalf("re-mint under the same key gave %s/%d, want the unspent %s/%d", msgID2, seq2, msgID, seq)
		}
		if !sameIDs(skipped2, []string{bob.id}) {
			t.Fatalf("re-mint skipped = %v, want [bob]", skipped2)
		}
		if rec := departedSend(t, srv, creator, convID, b64("raced"), "dep-send-7", msgID2, seq2, recipients2); rec.Code != http.StatusCreated {
			t.Fatalf("re-sent after re-mint = %d, want 201; body %s", rec.Code, rec.Body.String())
		}
	})
}
