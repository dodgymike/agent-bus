package httpapi_test

import (
	"bytes"
	"net/http"
	"testing"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// newConversationReadServer builds a server that serves the participant-scoped
// READ surface (CONV-LIST-CLI): GET /v1/conversations (list), GET
// /v1/conversations/show, plus POST /v1/conversations (create) and the credential
// routes. Conversations and ConversationLister are the SAME store, exactly as
// cmd/agent-bus wires them, so a create and a list can never disagree. The WAL
// lives under t.TempDir(): NEVER the tracked data/.
func newConversationReadServer(t *testing.T) (*httpapi.Server, *store.ConversationStore) {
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
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: auth.NewMemoryRoster()})
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}

	conv, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: msgTestBusID, Logger: logger})
	if err != nil {
		t.Fatalf("building the conversation store: %v", err)
	}
	if err := conv.Attach(walLog); err != nil {
		t.Fatalf("attaching the conversation store: %v", err)
	}

	srv := httpapi.New(httpapi.Options{
		Identity:           testIdentity(msgTestBusID),
		Logger:             logger,
		Durable:            walLog,
		Auth:               svc,
		Conversations:      conv,
		ConversationLookup: conv,
		ConversationLister: conv,
	})
	return srv, conv
}

// seedConversation writes one durable conversation directly through the store, so
// a read test can arrange a known participant graph without going through the
// two-step signed create. It returns the minted id.
func seedConversation(t *testing.T, conv *store.ConversationStore, creator, name string, recipients []string, key string) string {
	t.Helper()
	rec, _, err := conv.CreateIdempotent(creator, name, recipients, key)
	if err != nil {
		t.Fatalf("seeding conversation (creator %q): %v", creator, err)
	}
	return rec.ID
}

// TestConversationList is CONV-LIST-CLI's proof for GET /v1/conversations: the
// list is PARTICIPANT-SCOPED to the authenticated principal (creator OR current
// recipient), never reveals another agent's conversations, is empty (not an error)
// for a caller in none, and is refused without a session.
func TestConversationList(t *testing.T) {
	t.Run("returns exactly the caller's conversations, as creator AND as recipient, and NOT another principal's", func(t *testing.T) {
		srv, conv := newConversationReadServer(t)
		a := enrolAndAuthenticate(t, srv, "alice")
		b := enrolAndAuthenticate(t, srv, "bob")

		// A is the CREATOR of conv1.
		conv1 := seedConversation(t, conv, a.id, "a-owns", []string{"bus-other.x-1"}, "seed-1")
		// A is a RECIPIENT of conv2 (created by B).
		conv2 := seedConversation(t, conv, b.id, "b-owns-a-in", []string{a.id}, "seed-2")
		// A is NOT in conv3 (created by B, recipient someone else). This is the leak
		// case: it must NEVER appear in A's list.
		conv3 := seedConversation(t, conv, b.id, "b-only", []string{"bus-other.y-1"}, "seed-3")

		rec := authed(t, srv, a, http.MethodGet, httpapi.RouteConversations, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("list = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		body := decodeBody(t, rec)
		got := listedIDs(t, body)

		if !got[conv1] {
			t.Errorf("A's list is missing conv1 %q (A is its creator)", conv1)
		}
		if !got[conv2] {
			t.Errorf("A's list is missing conv2 %q (A is a recipient)", conv2)
		}
		// THE LEAK ASSERTION (RED before participant scoping): conv3 must not appear.
		if got[conv3] {
			t.Errorf("A's list LEAKED conv3 %q, which A is not a member of (invariant 3, participant scope)", conv3)
		}
		if n, _ := body["count"].(float64); int(n) != 2 || len(got) != 2 {
			t.Errorf("A's list count = %v / %d ids, want exactly 2 (conv1, conv2)", body["count"], len(got))
		}

		// B sees conv2 and conv3 (creator of both) but NOT conv1 (B is not in it).
		recB := authed(t, srv, b, http.MethodGet, httpapi.RouteConversations, "")
		if recB.Code != http.StatusOK {
			t.Fatalf("B list = %d, want 200; body %s", recB.Code, recB.Body.String())
		}
		gotB := listedIDs(t, decodeBody(t, recB))
		if gotB[conv1] {
			t.Errorf("B's list LEAKED conv1 %q, which B is not a member of", conv1)
		}
		if !gotB[conv2] || !gotB[conv3] {
			t.Errorf("B's list = %v, want conv2 %q and conv3 %q", gotB, conv2, conv3)
		}
	})

	t.Run("a caller in zero conversations gets an empty list, not an error and not a leak", func(t *testing.T) {
		srv, conv := newConversationReadServer(t)
		a := enrolAndAuthenticate(t, srv, "alice")
		loner := enrolAndAuthenticate(t, srv, "loner")

		// A has a conversation; loner is in none. Loner's list must be empty even
		// though the bus holds a conversation (no existence leak).
		seedConversation(t, conv, a.id, "a-owns", []string{"bus-other.x-1"}, "seed-1")

		rec := authed(t, srv, loner, http.MethodGet, httpapi.RouteConversations, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("loner list = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		body := decodeBody(t, rec)
		if n, _ := body["count"].(float64); int(n) != 0 {
			t.Fatalf("loner count = %v, want 0", body["count"])
		}
		// conversations is an ARRAY, not null, and empty.
		raw, ok := body["conversations"].([]interface{})
		if !ok {
			t.Fatalf("conversations is not an array: %v", body["conversations"])
		}
		if len(raw) != 0 {
			t.Fatalf("loner conversations = %v, want empty", raw)
		}
	})

	t.Run("without a session the list route is 401 (invariant 3, default-deny)", func(t *testing.T) {
		srv, _ := newConversationReadServer(t)
		rec := doRequest(t, srv, http.MethodGet, httpapi.RouteConversations, "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated list = %d, want 401; body %s", rec.Code, rec.Body.String())
		}
	})
}

// TestConversationShow is CONV-LIST-CLI's proof for GET
// /v1/conversations/show?conversation_id=…: a participant sees the record; a
// non-member and an unknown id both get the SAME byte-identical leak-less 404; a
// malformed id is a 400; and it is refused without a session.
func TestConversationShow(t *testing.T) {
	t.Run("returns a participant's conversation", func(t *testing.T) {
		srv, conv := newConversationReadServer(t)
		a := enrolAndAuthenticate(t, srv, "alice")
		id := seedConversation(t, conv, a.id, "a-owns", []string{"bus-other.x-1"}, "seed-1")

		rec := authed(t, srv, a, http.MethodGet, httpapi.RouteConversationShow+"?conversation_id="+id, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("show = %d, want 200; body %s", rec.Code, rec.Body.String())
		}
		body := decodeBody(t, rec)
		if got, _ := body["conversation_id"].(string); got != id {
			t.Fatalf("conversation_id = %q, want %q", got, id)
		}
		if got, _ := body["creator"].(string); got != a.id {
			t.Fatalf("creator = %q, want %q", got, a.id)
		}
		if got, _ := body["name"].(string); got != "a-owns" {
			t.Fatalf("name = %q, want %q", got, "a-owns")
		}
	})

	t.Run("a non-member and an unknown id return the SAME byte-identical leak-less 404", func(t *testing.T) {
		srv, conv := newConversationReadServer(t)
		a := enrolAndAuthenticate(t, srv, "alice")
		b := enrolAndAuthenticate(t, srv, "bob")

		// A conversation A is NOT a member of (B's, recipient someone else).
		notMineID := seedConversation(t, conv, b.id, "b-only", []string{"bus-other.y-1"}, "seed-1")
		// A well-formed but unknown id under this bus.
		unknownID := msgTestBusID + ".00000000-0000-4000-8000-000000000000"

		nonMember := authed(t, srv, a, http.MethodGet, httpapi.RouteConversationShow+"?conversation_id="+notMineID, "")
		unknown := authed(t, srv, a, http.MethodGet, httpapi.RouteConversationShow+"?conversation_id="+unknownID, "")

		if nonMember.Code != http.StatusNotFound {
			t.Fatalf("show of a non-member conversation = %d, want 404 (leak-less); body %s", nonMember.Code, nonMember.Body.String())
		}
		if unknown.Code != http.StatusNotFound {
			t.Fatalf("show of an unknown id = %d, want 404; body %s", unknown.Code, unknown.Body.String())
		}
		// BYTE-IDENTICAL: a non-member cannot tell "not a member" from "does not
		// exist" (invariant 3). RED before the leak-less choice.
		if !bytes.Equal(nonMember.Body.Bytes(), unknown.Body.Bytes()) {
			t.Fatalf("non-member 404 body %q differs from unknown-id 404 body %q; the two must be indistinguishable",
				nonMember.Body.String(), unknown.Body.String())
		}
	})

	t.Run("a malformed conversation id is a 400, told apart from a genuine miss", func(t *testing.T) {
		srv, _ := newConversationReadServer(t)
		a := enrolAndAuthenticate(t, srv, "alice")
		rec := authed(t, srv, a, http.MethodGet, httpapi.RouteConversationShow+"?conversation_id=not-an-id", "")
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("show of a malformed id = %d, want 400; body %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("without a session the show route is 401 (invariant 3, default-deny)", func(t *testing.T) {
		srv, _ := newConversationReadServer(t)
		id := msgTestBusID + ".00000000-0000-4000-8000-000000000000"
		rec := doRequest(t, srv, http.MethodGet, httpapi.RouteConversationShow+"?conversation_id="+id, "", "")
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated show = %d, want 401; body %s", rec.Code, rec.Body.String())
		}
	})
}

// listedIDs collects the conversation_id of every element in a list response into
// a set, so a test can assert membership without depending on order.
func listedIDs(t *testing.T, body map[string]interface{}) map[string]bool {
	t.Helper()
	raw, ok := body["conversations"].([]interface{})
	if !ok {
		t.Fatalf("conversations is not an array: %v", body["conversations"])
	}
	out := make(map[string]bool, len(raw))
	for _, e := range raw {
		m, ok := e.(map[string]interface{})
		if !ok {
			t.Fatalf("conversation element is not an object: %v", e)
		}
		id, _ := m["conversation_id"].(string)
		out[id] = true
	}
	return out
}
