package httpapi_test

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// newConversationMembersServer builds a server serving the whole conversation
// surface — create, send AND membership change — over ONE durable log and ONE
// roster, exactly as cmd/agent-bus wires it. The membership routes register
// only when a ConversationLookup, a ConversationMemberChanger and a Hub are all
// present (server.go), so this helper wires the SAME *store.ConversationStore
// as all three: a create, a send and a change can never disagree about a
// conversation's membership.
func newConversationMembersServer(t *testing.T) (*httpapi.Server, *store.ConversationStore) {
	t.Helper()

	dir := t.TempDir()
	logger := logging.New(&bytes.Buffer{}, logging.LevelDebug)

	walLog, err := wal.Open(wal.LogOptions{Dir: dir, Logger: logger})
	if err != nil {
		t.Fatalf("opening the write-ahead log in %q: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := walLog.Close(); err != nil {
			t.Errorf("closing the write-ahead log: %v", err)
		}
	})

	minter, err := ids.NewAgentIDMinter(msgTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	roster := auth.NewMemoryRoster()
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}

	h, err := hub.Open(hub.Options{
		BusID:   msgTestBusID,
		DataDir: filepath.Dir(walLog.Path()),
		Durable: walLog,
		Replay: func(fn func(wal.Committed) error) (wal.Recovered, error) {
			return wal.Replay(walLog.Path(), fn)
		},
		NextIndex: walLog.Recovered().NextIndex,
		Roster:    authRosterView{roster},
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("opening the hub: %v", err)
	}

	conv, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: msgTestBusID, Logger: logger})
	if err != nil {
		t.Fatalf("building the conversation store: %v", err)
	}
	if err := conv.Attach(walLog); err != nil {
		t.Fatalf("attaching the conversation store: %v", err)
	}

	srv := httpapi.New(httpapi.Options{
		Identity:            testIdentity(msgTestBusID),
		Logger:              logger,
		Durable:             walLog,
		Auth:                svc,
		Hub:                 h,
		Conversations:       conv,
		ConversationLookup:  conv,
		ConversationMembers: conv,
	})
	return srv, conv
}

// enrolAuthKeyed enrols the SAME name repeatedly under DISTINCT enrol keys, so
// the server mints a fresh suffix each time (planner-1, planner-2, ...). It is
// used to obtain two principals that differ ONLY in their server-minted suffix —
// enrolAndAuthenticate derives the enrol key from the name, so it would 409 on the
// second same-name enrol.
func enrolAuthKeyed(t *testing.T, srv *httpapi.Server, name, enrolKey string) testAgent {
	t.Helper()
	_, priv, pubB64 := newAuthKeypair(t)
	agentID := enrolOverHTTP(t, srv, name, pubB64, enrolKey)

	beginRec := postJSON(t, srv, httpapi.RouteSessionBegin, `{"agent_id":"`+agentID+`"}`)
	if beginRec.Code != http.StatusOK {
		t.Fatalf("session begin for %s = %d, want 200; body %s", agentID, beginRec.Code, beginRec.Body.String())
	}
	token, _ := decodeBody(t, beginRec)["token"].(string)
	if token == "" {
		t.Fatalf("session begin for %s returned no token", agentID)
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, []byte(auth.SessionSigningContext+token)))
	completeRec := postJSON(t, srv, httpapi.RouteSessionComplete, `{"token":"`+token+`","signature":"`+sig+`"}`)
	if completeRec.Code != http.StatusOK {
		t.Fatalf("session complete for %s = %d, want 200; body %s", agentID, completeRec.Code, completeRec.Body.String())
	}
	return testAgent{id: agentID, token: token}
}

// quoteIDs renders a slice of ids as JSON string elements, ready to splice into
// a `[...]` array literal.
func quoteIDs(ids []string) string {
	quoted := make([]string, 0, len(ids))
	for _, id := range ids {
		quoted = append(quoted, fmt.Sprintf("%q", id))
	}
	return join(quoted, ",")
}

// membersMint runs the FIRST leg of a membership change — POST
// /v1/conversations/members/mint — and returns the raw recorder so a caller can
// assert on a status other than 201 (the authz cases below need the 404).
func membersMint(t *testing.T, srv *httpapi.Server, from testAgent, convID string, newRecipients []string, key string) *httptest.ResponseRecorder {
	t.Helper()
	body := fmt.Sprintf(`{"conversation_id":%q,"recipients":[%s],"idempotency_key":%q}`, convID, quoteIDs(newRecipients), key)
	return authed(t, srv, from, http.MethodPost, httpapi.RouteConversationMembersMint, body)
}

// membersMintOK is membersMint insisting on the 201, returning the minted
// reservation the caller signs the change event with.
func membersMintOK(t *testing.T, srv *httpapi.Server, from testAgent, convID string, newRecipients []string, key string) (messageID string, seq uint64) {
	t.Helper()
	rec := membersMint(t, srv, from, convID, newRecipients, key)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST %s = %d, want 201; body %s", httpapi.RouteConversationMembersMint, rec.Code, rec.Body.String())
	}
	body := decodeBody(t, rec)
	messageID, _ = body["message_id"].(string)
	rawSeq, _ := body["seq"].(float64)
	if messageID == "" || rawSeq == 0 {
		t.Fatalf("%s returned message_id %q seq %v; a reservation must carry both", httpapi.RouteConversationMembersMint, messageID, body["seq"])
	}
	return messageID, uint64(rawSeq)
}

// membersChangeBody is the POST /v1/conversations/members request a client
// builds once it holds a reservation. `sender` is INPUT to the SIGN-6 check, not
// an identity; the signature is the same well-formed placeholder the messaging
// tests use (the bus checks shape and never verifies).
func membersChangeBody(convID string, newRecipients []string, payloadB64, key, sender, messageID string, seq uint64) string {
	return fmt.Sprintf(`{"conversation_id":%q,"recipients":[%s],"body":%q,"idempotency_key":%q,"sender":%q,"message_id":%q,"seq":%d,"timestamp_ms":%d,"signature":%q}`,
		convID, quoteIDs(newRecipients), payloadB64, key, sender, messageID, seq, msgTestTimestampMs, msgTestSignature())
}

// changeMembership runs the WHOLE two-step — mint then change — as the creator
// `from`, and returns the change-event message id (the minted id the event was
// published under) plus the raw change recorder.
func changeMembership(t *testing.T, srv *httpapi.Server, from testAgent, convID string, newRecipients []string, payloadB64, key string) (changeEventID string, changeRec *httptest.ResponseRecorder) {
	t.Helper()
	msgID, seq := membersMintOK(t, srv, from, convID, newRecipients, key)
	rec := authed(t, srv, from, http.MethodPost, httpapi.RouteConversationMembers,
		membersChangeBody(convID, newRecipients, payloadB64, key, from.id, msgID, seq))
	return msgID, rec
}

// receiveCount reports how many copies of message id agent a can see in its
// history — the assertion "exactly once" needs a count, not a boolean.
func receiveCount(t *testing.T, srv *httpapi.Server, a testAgent, id string) int {
	t.Helper()
	rec := authed(t, srv, a, http.MethodGet, httpapi.RouteMessages, "")
	_, msgs := batchOf(t, rec)
	n := 0
	for _, m := range msgs {
		mm, _ := m.(map[string]interface{})
		if got, _ := mm["message_id"].(string); got == id {
			n++
		}
	}
	return n
}

// totalReceived reports how many messages agent a can currently see — the
// "no NEW delivery on a duplicate" assertion needs a total, not a per-id count.
func totalReceived(t *testing.T, srv *httpapi.Server, a testAgent) int {
	t.Helper()
	_, msgs := batchOf(t, authed(t, srv, a, http.MethodGet, httpapi.RouteMessages, ""))
	return len(msgs)
}

// TestConversationMembershipChangeEvent is CONV-MEMBER-CHANGE's load-bearing
// proof over the REAL HTTP surface (a real store, a real hub, one durable log):
// a REMOVED member gets exactly ONE final change event and then nothing, while
// the surviving members see the event and every message after it.
//
// # THE ORDERING BUG THIS CATCHES
//
// The natural, wrong implementation applies the new recipient list FIRST and
// then delivers the change event to the CURRENT membership — which no longer
// contains the removed member, so the removed member is never told. This test
// asserts the opposite: the event reaches the UNION of old and new membership,
// so the removed member (bob) receives it exactly once, and only THEN is he
// excluded from every subsequent send. Against the "deliver to current members"
// ordering, the "bob received the change event" assertion goes RED.
func TestConversationMembershipChangeEvent(t *testing.T) {
	t.Run("a removed member gets the change event once, then nothing; survivors see the expected messages", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		alice := enrolAndAuthenticate(t, srv, "alice")
		bob := enrolAndAuthenticate(t, srv, "bob")

		// Membership starts {creator, alice, bob}.
		convID := createConversation(t, srv, creator, []string{alice.id, bob.id}, "conv-create")

		// Change to {creator, alice}: bob is removed. The change event is published
		// to the UNION {creator, alice, bob}, sent BY the creator (so the creator,
		// as sender, is excluded from its own copy).
		changeEventID, rec := changeMembership(t, srv, creator, convID, []string{alice.id}, b64("bob removed"), "chg-1")
		if rec.Code != http.StatusOK {
			t.Fatalf("membership change = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		if got := toStringSlice(decodeBody(t, rec)["recipients"]); len(got) != 1 || got[0] != alice.id {
			t.Fatalf("change response recipients = %v, want exactly [%s]", got, alice.id)
		}

		// THE CENTRAL ASSERTION: the removed member received the change event, and
		// exactly once. A "deliver to current members only" ordering fails here.
		if n := receiveCount(t, srv, bob, changeEventID); n != 1 {
			t.Fatalf("bob (removed) holds %d copies of the change event %q, want exactly 1: the one final message announcing his removal", n, changeEventID)
		}
		// alice (a survivor) also received the change event; creator (the sender) did not.
		if n := receiveCount(t, srv, alice, changeEventID); n != 1 {
			t.Fatalf("alice holds %d copies of the change event, want 1", n)
		}
		if n := receiveCount(t, srv, creator, changeEventID); n != 0 {
			t.Fatalf("creator (the sender) holds %d copies of the change event, want 0 (the sender is excluded from its own copy)", n)
		}

		// A subsequent conversation message resolves the CURRENT membership
		// {creator, alice} at send time. bob must not be in it, and must not receive.
		msgID, seq, members := convMint(t, srv, creator, convID, "after-1")
		if containsID(members, bob.id) {
			t.Fatalf("after the change the mint resolved membership %v still including bob; the recipient list did not change", members)
		}
		if len(members) != 2 || !containsID(members, creator.id) || !containsID(members, alice.id) {
			t.Fatalf("after the change membership = %v, want {creator, alice}", members)
		}
		sendRec := authed(t, srv, creator, http.MethodPost, httpapi.RouteConversationSend,
			convSendBody(convID, b64("after removal"), "after-1", creator.id, msgID, seq))
		if sendRec.Code != http.StatusCreated {
			t.Fatalf("send after change = %d, want 201; body %s", sendRec.Code, sendRec.Body.String())
		}

		// bob is gone: he never sees the subsequent message. alice still does.
		if n := receiveCount(t, srv, bob, msgID); n != 0 {
			t.Fatalf("bob received a conversation message sent AFTER he was removed (%d copies); the removed member must see nothing after his final change event", n)
		}
		if n := receiveCount(t, srv, alice, msgID); n != 1 {
			t.Fatalf("alice holds %d copies of the post-change message, want 1", n)
		}
		// And bob STILL holds exactly the one change event and nothing more.
		if n := receiveCount(t, srv, bob, changeEventID); n != 1 {
			t.Fatalf("bob's copy count of the change event drifted to %d after the later send, want 1", n)
		}
	})

	t.Run("a duplicate change (same idempotency key) delivers no second event to the removed member", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		alice := enrolAndAuthenticate(t, srv, "alice")
		bob := enrolAndAuthenticate(t, srv, "bob")

		convID := createConversation(t, srv, creator, []string{alice.id, bob.id}, "conv-create")

		changeEventID, rec := changeMembership(t, srv, creator, convID, []string{alice.id}, b64("bob removed"), "chg-dup")
		if rec.Code != http.StatusOK {
			t.Fatalf("first change = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		if n := receiveCount(t, srv, bob, changeEventID); n != 1 {
			t.Fatalf("bob holds %d copies after the first change, want 1", n)
		}

		// Replay the SAME change under the SAME key + SAME new-recipient list. The
		// store short-circuits on OutcomeRetry and never re-publishes (CONV-IDEM
		// case 1): the applied-key table was made durable only after the original
		// event was, so a remembered key proves the event already reached bob.
		//
		// Note on the reservation id: the change is a TWO-STEP, and the mint leg is
		// idempotent only while its reservation is OUTSTANDING. The first change SPENT
		// its reservation into the change-event message, so the duplicate's mint leg
		// mints a FRESH reservation — which the change then leaves UNSPENT, because it
		// short-circuits on OutcomeRetry before publishing. So a differing reservation
		// id is expected and harmless; what must hold is that NO new message reaches
		// bob. This mirrors conversation SEND, whose post-completion retry also
		// re-mints and is deduplicated by the send applied-key.
		before := totalReceived(t, srv, bob)
		dupEventID, dupRec := changeMembership(t, srv, creator, convID, []string{alice.id}, b64("bob removed"), "chg-dup")
		if dupRec.Code != http.StatusOK {
			t.Fatalf("duplicate change = %d, want 200; body %s", dupRec.Code, dupRec.Body.String())
		}
		if dupRec.Header().Get(httpapi.IdempotencyReplayedHeader) != "true" {
			t.Fatalf("duplicate change did not carry %s: true; headers %v", httpapi.IdempotencyReplayedHeader, dupRec.Header())
		}
		// bob still holds exactly the ONE original change event, and nothing new was
		// delivered by the duplicate — not even under a freshly-minted reservation id.
		if n := receiveCount(t, srv, bob, changeEventID); n != 1 {
			t.Fatalf("bob holds %d copies of the original change event after a duplicate change, want exactly 1 (no second delivery)", n)
		}
		if dupEventID != changeEventID {
			if n := receiveCount(t, srv, bob, dupEventID); n != 0 {
				t.Fatalf("the duplicate's freshly-minted reservation %q was published and reached bob (%d copies), want 0 — the retry must not deliver a second event", dupEventID, n)
			}
		}
		if after := totalReceived(t, srv, bob); after != before {
			t.Fatalf("bob's delivered-message count went from %d to %d across a duplicate change; a retry must deliver nothing new", before, after)
		}
	})
}

// TestConversationMembershipAuthz is CONV-AUTHZ-CREATOR's proof: only the
// creator may change a conversation's recipient list, and a refusal is a
// LEAK-LESS 404 — a non-creator (participant or not) cannot tell "you may not"
// from "no such conversation". The creator comparison is FULLY QUALIFIED
// (invariant 2): an id differing only in its server-minted suffix is refused.
func TestConversationMembershipAuthz(t *testing.T) {
	t.Run("a non-creator participant is refused with 404, indistinguishable from a nonexistent conversation", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		creator := enrolAndAuthenticate(t, srv, "creator")
		alice := enrolAndAuthenticate(t, srv, "alice") // a participant, but not the creator

		convID := createConversation(t, srv, creator, []string{alice.id}, "conv-create")

		// alice IS a member, yet the mint leg refuses her with 404 — the same
		// answer an unknown conversation returns.
		rec := membersMint(t, srv, alice, convID, []string{alice.id}, "alice-key")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("non-creator members mint = %d, want 404 (leak-less: a non-creator must not learn the conversation exists); body %s", rec.Code, rec.Body.String())
		}

		// The change leg refuses her too, even if she fabricates a reservation.
		changeRec := authed(t, srv, alice, http.MethodPost, httpapi.RouteConversationMembers,
			membersChangeBody(convID, []string{alice.id}, b64("x"), "alice-key", alice.id, msgTestBusID+".00000000-0000-4000-8000-000000000000", 999))
		if changeRec.Code != http.StatusNotFound {
			t.Fatalf("non-creator members change = %d, want 404; body %s", changeRec.Code, changeRec.Body.String())
		}

		// An unknown conversation id returns the SAME 404 the non-creator got.
		unknown := msgTestBusID + ".00000000-0000-4000-8000-000000000000"
		unknownRec := membersMint(t, srv, creator, unknown, []string{creator.id}, "u-key")
		if unknownRec.Code != http.StatusNotFound {
			t.Fatalf("members mint against an unknown conversation = %d, want 404; body %s", unknownRec.Code, unknownRec.Body.String())
		}
	})

	t.Run("a principal differing only in its minted suffix is not the creator", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		// Enrol the same NAME repeatedly; the server mints a distinct suffix each
		// time (planner-1, planner-2, ...). The creator and the caller then differ
		// only in that suffix — the exact "<bus>.planner-3 vs <bus>.planner-4" case.
		var planners []testAgent
		for i := 0; i < 4; i++ {
			planners = append(planners, enrolAuthKeyed(t, srv, "planner", fmt.Sprintf("enrol-planner-%d", i)))
		}
		creator := planners[2] // ...planner-3
		caller := planners[3]  // ...planner-4
		if !strings.HasSuffix(creator.id, "planner-3") || !strings.HasSuffix(caller.id, "planner-4") {
			t.Fatalf("suffix precondition not met: creator=%q caller=%q", creator.id, caller.id)
		}
		// The two ids share everything but the suffix — that is the whole point.
		if creator.id[:len(creator.id)-1] != caller.id[:len(caller.id)-1] {
			t.Fatalf("planner-3 and planner-4 differ by more than the suffix: %q vs %q", creator.id, caller.id)
		}

		convID := createConversation(t, srv, creator, []string{caller.id}, "conv-create")

		rec := membersMint(t, srv, caller, convID, []string{caller.id}, "adv-suffix-key")
		if rec.Code != http.StatusNotFound {
			t.Fatalf("a caller differing only in the minted suffix got %d, want 404; a fully-qualified creator match must not be satisfied by planner-4 for planner-3's conversation", rec.Code)
		}
	})

	t.Run("the store-level not-creator sentinel names the not-yet-available admin path", func(t *testing.T) {
		// CONV-AUTHZ-ADMIN is blocked on INVMINT-2 (there is no operator principal
		// yet), so the creator check fails CLOSED, and the sentinel says so rather
		// than silently diverging from "or an admin".
		msg := store.ErrConversationNotCreator.Error()
		for _, want := range []string{"admin", "not yet available"} {
			if !strings.Contains(msg, want) {
				t.Fatalf("ErrConversationNotCreator = %q, want it to mention %q so the blocked admin path is documented in the error", msg, want)
			}
		}
	})

	t.Run("the membership routes require authentication (invariant 3)", func(t *testing.T) {
		srv, _ := newConversationMembersServer(t)
		for _, p := range []string{httpapi.RouteConversationMembersMint, httpapi.RouteConversationMembers} {
			if httpapi.IsUnauthenticatedRoute(p) {
				t.Fatalf("%s is on the anonymous allow-list; a membership change reads and writes agents' traffic (invariant 3)", p)
			}
			rec := doRequest(t, srv, http.MethodPost, p, "", "")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s with NO credential = %d, want 401", p, rec.Code)
			}
		}
	})
}
