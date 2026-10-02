package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestCLIWatchSurfacesConversationID pins the agent-facing half of TUI-19: the
// NDJSON record carries conversation_id for a message sent to a conversation and
// OMITS the key for a directed send, and the human feed prints a neutralised
// "conversation:" line only for the former.
func TestCLIWatchSurfacesConversationID(t *testing.T) {
	const convID = "bus-x.0f8fad5b-d9cb-469f-a165-70867728950e"
	newBus := func(t *testing.T) *stubBus {
		return newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("cursor") != "" {
				<-r.Context().Done()
				return
			}
			inConv := stubMessage(1, "bus-x.other-1", "bus-x.agent-1", "in the conversation")
			inConv.ConversationID = convID
			stubWriteJSON(w, http.StatusOK, client.Batch{
				Messages: []client.Message{inConv, stubMessage(2, "bus-x.other-1", "bus-x.agent-1", "a plain dm")},
				Cursor:   "cursor-2",
			})
		})
	}

	t.Run("ndjson", func(t *testing.T) {
		res := newBus(t).run(t, "", false, false, "watch", "--json", "--poll-timeout", "5s", "--count", "2")
		if res.Code != client.ExitOK {
			t.Fatalf("watch exit = %d, want %d; stderr=%q", res.Code, client.ExitOK, res.Stderr)
		}
		lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
		if len(lines) != 2 {
			t.Fatalf("got %d NDJSON lines, want 2: %q", len(lines), res.Stdout)
		}
		var first, second map[string]interface{}
		if err := json.Unmarshal([]byte(lines[0]), &first); err != nil {
			t.Fatalf("line 1 is not JSON: %v", err)
		}
		if err := json.Unmarshal([]byte(lines[1]), &second); err != nil {
			t.Fatalf("line 2 is not JSON: %v", err)
		}
		if got, _ := first["conversation_id"].(string); got != convID {
			t.Fatalf("conversation message: conversation_id = %v, want %q", first["conversation_id"], convID)
		}
		if v, present := second["conversation_id"]; present {
			t.Fatalf("directed send: conversation_id = %v, want the key omitted", v)
		}
	})

	t.Run("human", func(t *testing.T) {
		res := newBus(t).run(t, "", true, false, "watch", "--poll-timeout", "5s", "--count", "2")
		if res.Code != client.ExitOK {
			t.Fatalf("watch exit = %d, want %d; stderr=%q", res.Code, client.ExitOK, res.Stderr)
		}
		if n := strings.Count(res.Stdout, "  conversation: "+convID+"\n"); n != 1 {
			t.Fatalf("the human feed printed the conversation line %d times, want exactly once (the conversation message only): %q", n, res.Stdout)
		}
	})
}
