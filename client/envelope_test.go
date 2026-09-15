package client

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// TestClientRejectsMalformedEnvelope is the proof for CLI-VALIDATE: a
// malformed, truncated or unexpectedly-shaped response from a (possibly
// relay-hopped) bus must be rejected BEFORE anything reaches the caller, and
// the caller must get back NOTHING usable — never a partially-populated batch.
//
// The table covers the five required classes: truncated JSON, wrong types,
// missing required fields, oversized fields, and an unparseable qualified id —
// plus unknown fields, which is the case a plain json.Unmarshal silently
// accepted before strict decoding landed (decode.go).
func TestClientRejectsMalformedEnvelope(t *testing.T) {
	t.Run("read path", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want string
		}{
			{
				name: "truncated JSON",
				body: `{"messages":[{"message_id":"bus-x-1","seq":1`,
				want: "unexpected end of JSON input",
			},
			{
				name: "trailing data after the top-level value",
				body: `{"messages":[],"cursor":"c"} {"messages":[]}`,
				want: "after top-level value",
			},
			{
				name: "wrong type for messages",
				body: `{"messages":"not-an-array","cursor":"c"}`,
				want: "cannot unmarshal string",
			},
			{
				name: "unknown top-level field",
				body: `{"messages":[],"cursor":"c","spurious":true}`,
				want: `unknown field "spurious"`,
			},
			{
				name: "unknown message field",
				body: `{"messages":[{"message_id":"bus-x-1","seq":1,"from":"bus-x.agent-1","sent_at":"2026-08-02T08:00:00Z","to":["bus-x.agent-1"],"bus_path":["bus-x"],"correlation_key":"bus-x-1","body":"","spurious":true}],"cursor":"c"}`,
				want: `unknown field "spurious"`,
			},
			{
				name: "missing required top-level field",
				body: `{"cursor":"c"}`,
				want: `missing required field "messages"`,
			},
			{
				name: "missing required message field",
				body: `{"messages":[{"message_id":"bus-x-1","seq":1,"sent_at":"2026-08-02T08:00:00Z","to":["bus-x.agent-1"],"bus_path":["bus-x"],"body":""}],"cursor":"c"}`,
				want: "empty sender id",
			},
			{
				name: "oversized message id",
				body: `{"messages":[{"message_id":"` + strings.Repeat("x", 300) + `","seq":1,"from":"bus-x.agent-1","sent_at":"2026-08-02T08:00:00Z","to":["bus-x.agent-1"],"bus_path":["bus-x"],"body":""}],"cursor":"c"}`,
				want: "characters an agent id cannot contain",
			},
			{
				name: "unparseable qualified sender id",
				body: `{"messages":[{"message_id":"bus-x-1","seq":1,"from":"unqualified","sent_at":"2026-08-02T08:00:00Z","to":["bus-x.agent-1"],"bus_path":["bus-x"],"body":""}],"cursor":"c"}`,
				want: "not fully qualified",
			},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.body))
				})
				c := bus.client(t, nil)

				batch, err := c.Read(context.Background(), ReadOptions{})
				assertEnvelopeRejected(t, err, tc.want)
				if !reflect.DeepEqual(batch, Batch{}) {
					t.Fatalf("Read returned a partially-populated batch on a malformed response: %+v", batch)
				}
			})
		}
	})

	t.Run("roster path", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want string
		}{
			{
				name: "missing required top-level field",
				body: `{"count":0}`,
				want: `missing required field "agents"`,
			},
			{
				name: "unknown field",
				body: `{"agents":[],"count":0,"spurious":1}`,
				want: `unknown field "spurious"`,
			},
			{
				name: "truncated JSON",
				body: `{"agents":[`,
				want: "unexpected end of JSON input",
			},
		}

		for _, tc := range cases {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte(tc.body))
				})
				c := bus.client(t, nil)

				list, err := c.Agents(context.Background())
				assertEnvelopeRejected(t, err, tc.want)
				if !reflect.DeepEqual(list, AgentList{}) {
					t.Fatalf("Agents returned a partially-populated list on a malformed response: %+v", list)
				}
			})
		}
	})
}

// assertEnvelopeRejected checks the two invariants every malformed-envelope
// case must satisfy: the error is a typed, server-kind *Error, and its text —
// in the Message for a post-decode validation failure, in the wrapped cause for
// a decode failure — names the reason the caller was given.
func assertEnvelopeRejected(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil {
		t.Fatalf("call succeeded on a malformed response; it must fail closed with nothing usable returned")
	}
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("error is %T, want *client.Error so a caller can branch on Kind", err)
	}
	if ce.Kind != KindServer {
		t.Fatalf("Kind = %q, want %q: a malformed response is a fault on the bus's side of this client, not a rejected request (%v)", ce.Kind, KindServer, err)
	}

	got := ce.Message
	if ce.Err != nil {
		got = ce.Err.Error()
	}
	if !strings.Contains(got, want) {
		t.Fatalf("error text %q does not contain %q; it must name the reason the envelope was rejected", got, want)
	}
}
