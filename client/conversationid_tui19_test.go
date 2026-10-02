package client

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestReadValidatesConversationID pins the read-path boundary for the
// conversation id a bus puts on a delivered message (TUI-19): a well-formed one
// is handed to the caller verbatim, an absent one is not an error (a directed
// send, or a bus that predates the field), and a malformed one fails the WHOLE
// batch as KindServer — the same treatment every other id the bus returns gets.
func TestReadValidatesConversationID(t *testing.T) {
	const good = "bus-x.0f8fad5b-d9cb-469f-a165-70867728950e"
	cases := []struct {
		name    string
		conv    string
		wantErr string
	}{
		{name: "well-formed id is carried", conv: good},
		{name: "absent id is not an error", conv: ""},
		{name: "control character refused", conv: "bus-x.evil\x1b[2K\rok", wantErr: "characters an agent id cannot contain"},
		{name: "bidi override refused", conv: "bus-x.ab‮cd", wantErr: "characters an agent id cannot contain"},
		{name: "no bus half refused", conv: "0f8fad5b-d9cb-469f-a165-70867728950e", wantErr: "not `<bus-id>.<uuid>`"},
		{name: "trailing dot refused", conv: "bus-x.", wantErr: "not `<bus-id>.<uuid>`"},
		{name: "oversized refused without echo", conv: "bus-x." + strings.Repeat("a", 200), wantErr: "over the 101-byte limit"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			m := stubMessage(1, "bus-x.other-1", "hello")
			m.ConversationID = tc.conv
			bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
				stubWriteJSON(w, http.StatusOK, Batch{Messages: []Message{m}, Cursor: "cursor-1"})
			})
			c := bus.client(t, nil)

			b, err := c.Read(context.Background(), ReadOptions{})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Read: %v", err)
				}
				if len(b.Messages) != 1 || b.Messages[0].ConversationID != tc.conv {
					t.Fatalf("Read returned %+v, want one message with conversation id %q", b.Messages, tc.conv)
				}
				return
			}
			if err == nil {
				t.Fatalf("Read with conversation id %q = nil error, want the batch refused", tc.conv)
			}
			if KindOf(err) != KindServer {
				t.Fatalf("KindOf(err) = %q, want %q: %v", KindOf(err), KindServer, err)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error %q does not say %q", err.Error(), tc.wantErr)
			}
			if len(b.Messages) != 0 {
				t.Fatalf("Read returned %d messages alongside the error; a malformed batch must yield none", len(b.Messages))
			}
			if len(tc.conv) > maxConversationIDLen && strings.Contains(err.Error(), tc.conv[6:40]) {
				t.Fatalf("the oversized id was echoed in the error: %q", err.Error())
			}
		})
	}
}
