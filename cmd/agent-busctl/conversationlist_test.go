package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

const (
	stubRouteConversations     = "/v1/conversations"
	stubRouteConversationShow  = "/v1/conversations/show"
	stubConvBusID              = "bus-x"
	stubConvSelf               = "bus-x.agent-1"
	stubConvOtherConversation  = "bus-x.11111111-1111-4111-8111-111111111111"
	stubConvMineConversation   = "bus-x.22222222-2222-4222-8222-222222222222"
	stubConvSecondConversation = "bus-x.33333333-3333-4333-8333-333333333333"
)

// convReadBus stands up a stub that serves GET /v1/conversations (list) and GET
// /v1/conversations/show. list is the response the bus would send for the
// authenticated principal; show returns showBody for showID and a 404 otherwise
// (the leak-less byte-identical 404 a real bus emits).
func convReadBus(t *testing.T, list map[string]interface{}, showID string, showBody map[string]interface{}) *stubBus {
	t.Helper()
	return newStubBus(t, stubConvSelf, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case stubRouteConversations:
			if r.Method != http.MethodGet {
				http.Error(w, "method", http.StatusMethodNotAllowed)
				return
			}
			stubWriteJSON(w, http.StatusOK, list)
		case stubRouteConversationShow:
			if r.Method != http.MethodGet {
				http.Error(w, "method", http.StatusMethodNotAllowed)
				return
			}
			if r.URL.Query().Get("conversation_id") == showID && showBody != nil {
				stubWriteJSON(w, http.StatusOK, showBody)
				return
			}
			// Leak-less 404: byte-identical for unknown and non-member.
			stubWriteJSON(w, http.StatusNotFound, map[string]string{"error": "conversation not found"})
		default:
			http.NotFound(w, r)
		}
	})
}

// TestConversationList is CONV-LIST-CLI's proof for the `conversation list`
// subcommand: it reaches GET /v1/conversations, renders the caller's
// conversations under --json and as a human table, and treats an empty list as a
// success (exit 0), not an error.
func TestConversationList(t *testing.T) {
	list := map[string]interface{}{
		"conversations": []map[string]interface{}{
			{
				"conversation_id": stubConvMineConversation,
				"name":            "launch",
				"creator":         stubConvSelf,
				"recipients":      []string{stubConvSelf, "bus-x.bob-1"},
				"created_at":      "2026-09-19T10:00:00Z",
			},
			{
				"conversation_id": stubConvSecondConversation,
				"name":            "",
				"creator":         "bus-x.carol-1",
				"recipients":      []string{"bus-x.carol-1", stubConvSelf},
				"created_at":      "2026-09-19T11:00:00Z",
			},
		},
		"count": 2,
	}

	t.Run("--json renders the caller's conversations and reaches GET /v1/conversations", func(t *testing.T) {
		bus := convReadBus(t, list, "", nil)
		res := bus.run(t, "", false, false, "conversation", "list", "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("list --json exit = %d, want %d; stdout=%q stderr=%q", res.Code, client.ExitOK, res.Stdout, res.Stderr)
		}
		var out struct {
			Conversations []struct {
				ConversationID string   `json:"conversation_id"`
				Creator        string   `json:"creator"`
				Recipients     []string `json:"recipients"`
			} `json:"conversations"`
			Count int `json:"count"`
		}
		if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
			t.Fatalf("list --json is not one JSON object: %v (%q)", err, res.Stdout)
		}
		if out.Count != 2 || len(out.Conversations) != 2 {
			t.Fatalf("count = %d / %d conversations, want 2", out.Count, len(out.Conversations))
		}
		if out.Conversations[0].ConversationID != stubConvMineConversation {
			t.Fatalf("first conversation id = %q, want %q", out.Conversations[0].ConversationID, stubConvMineConversation)
		}
		// It is a pure GET with no query, addressed to the collection path.
		calls := bus.calls(stubRouteConversations)
		if len(calls) != 1 {
			t.Fatalf("GET %s was called %d times, want 1", stubRouteConversations, len(calls))
		}
		if calls[0].Method != http.MethodGet {
			t.Fatalf("list used method %q, want GET", calls[0].Method)
		}
	})

	t.Run("human table lists each conversation", func(t *testing.T) {
		bus := convReadBus(t, list, "", nil)
		res := bus.run(t, "", true, false, "conversation", "list")
		if res.Code != client.ExitOK {
			t.Fatalf("list exit = %d, want %d; stderr=%q", res.Code, client.ExitOK, res.Stderr)
		}
		if !strings.Contains(res.Stdout, stubConvMineConversation) || !strings.Contains(res.Stdout, stubConvSecondConversation) {
			t.Fatalf("human table is missing a conversation id:\n%s", res.Stdout)
		}
	})

	t.Run("a caller in zero conversations is a success, not an error", func(t *testing.T) {
		empty := map[string]interface{}{"conversations": []map[string]interface{}{}, "count": 0}
		bus := convReadBus(t, empty, "", nil)
		res := bus.run(t, "", true, false, "conversation", "list")
		if res.Code != client.ExitOK {
			t.Fatalf("empty list exit = %d, want %d (empty is not an error); stdout=%q stderr=%q", res.Code, client.ExitOK, res.Stdout, res.Stderr)
		}
	})
}

// TestConversationShow is CONV-LIST-CLI's proof for the `conversation show`
// subcommand: it renders a participant's conversation, maps the leak-less 404 to a
// refusal (exit 7) rather than a version-skew hint, and refuses a missing id
// locally.
func TestConversationShow(t *testing.T) {
	showBody := map[string]interface{}{
		"conversation_id": stubConvMineConversation,
		"name":            "launch",
		"creator":         stubConvSelf,
		"recipients":      []string{stubConvSelf, "bus-x.bob-1"},
		"created_at":      "2026-09-19T10:00:00Z",
	}

	t.Run("--json renders a participant's conversation", func(t *testing.T) {
		bus := convReadBus(t, nil, stubConvMineConversation, showBody)
		res := bus.run(t, "", false, false, "conversation", "show", stubConvMineConversation, "--json")
		if res.Code != client.ExitOK {
			t.Fatalf("show --json exit = %d, want %d; stdout=%q stderr=%q", res.Code, client.ExitOK, res.Stdout, res.Stderr)
		}
		var out struct {
			ConversationID string   `json:"conversation_id"`
			Creator        string   `json:"creator"`
			Recipients     []string `json:"recipients"`
		}
		if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
			t.Fatalf("show --json is not one JSON object: %v (%q)", err, res.Stdout)
		}
		if out.ConversationID != stubConvMineConversation || out.Creator != stubConvSelf {
			t.Fatalf("show returned %+v, want id %q creator %q", out, stubConvMineConversation, stubConvSelf)
		}
	})

	t.Run("a leak-less 404 is a refusal (exit 7), not a version-skew hint", func(t *testing.T) {
		// The bus serves show but 404s this id (unknown, or the caller is not a
		// member — indistinguishable). It must map to ExitRejected, not the
		// ExitVersionSkew the default 404 handling would give a fixed route.
		bus := convReadBus(t, nil, stubConvMineConversation, showBody)
		res := bus.run(t, "", true, false, "conversation", "show", stubConvOtherConversation)
		if res.Code != client.ExitRejected {
			t.Fatalf("show of a non-member/unknown id exit = %d, want %d (a per-resource refusal, not a missing route); stderr=%q", res.Code, client.ExitRejected, res.Stderr)
		}
	})

	t.Run("no conversation id is a local usage error (exit 2)", func(t *testing.T) {
		bus := convReadBus(t, nil, stubConvMineConversation, showBody)
		res := bus.run(t, "", true, false, "conversation", "show")
		if res.Code != client.ExitUsage {
			t.Fatalf("show with no id exit = %d, want %d; stderr=%q", res.Code, client.ExitUsage, res.Stderr)
		}
	})
}

// TestConversationListNeutralisesName is PLUGIN-4's proof: a conversation name is
// sender-chosen free text, so the human output of list and show must not carry
// ESC, other control characters or bidi overrides, while --json is unchanged.
func TestConversationListNeutralisesName(t *testing.T) {
	const hostile = "evil\x1b[2J\x07\u202elive\r\u009bx"
	const showID = stubConvMineConversation
	rec := map[string]interface{}{
		"conversation_id": showID,
		"name":            hostile,
		"creator":         stubConvSelf,
		"recipients":      []string{stubConvSelf, "bus-x.bob-1"},
		"created_at":      "2026-09-19T10:00:00Z",
	}
	list := map[string]interface{}{"conversations": []map[string]interface{}{rec}, "count": 1}

	bad := func(s string) bool {
		return strings.ContainsAny(s, "\x1b\x07\r\u009b\u202e")
	}
	for _, args := range [][]string{
		{"conversation", "list"},
		{"conversation", "show", showID},
	} {
		bus := convReadBus(t, list, showID, rec)
		res := bus.run(t, "", true, false, args...)
		if res.Code != client.ExitOK {
			t.Fatalf("%v exit = %d; stderr=%q", args, res.Code, res.Stderr)
		}
		if bad(res.Stdout) {
			t.Fatalf("%v human output carries a control/bidi character: %q", args, res.Stdout)
		}
		if !strings.Contains(res.Stdout, "evil") || !strings.Contains(res.Stdout, "live") {
			t.Fatalf("%v human output lost the visible name text: %q", args, res.Stdout)
		}
		// --json keeps the raw name (json-escaped), unchanged.
		jargs := append(append([]string{}, args...), "--json")
		jres := convReadBus(t, list, showID, rec).run(t, "", false, false, jargs...)
		var m map[string]interface{}
		if err := json.Unmarshal([]byte(jres.Stdout), &m); err != nil {
			t.Fatalf("%v --json not JSON: %v", jargs, err)
		}
		got := m["name"]
		if got == nil {
			got = m["conversations"].([]interface{})[0].(map[string]interface{})["name"]
		}
		if got != hostile {
			t.Fatalf("%v --json name = %q, want raw %q", jargs, got, hostile)
		}
	}
}
