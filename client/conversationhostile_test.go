package client

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// TestConversationCreateRejectsHostileServerFields (PLUGIN-6) pins that
// CreateConversation and ChangeConversationMembership validate the identity
// fields a bus returns (conversation id, creator, recipients, created_at) the
// way list/show do, instead of passing them to a caller that prints them.
// A refusal is KindServer and carries a zero-value result.
func TestConversationCreateRejectsHostileServerFields(t *testing.T) {
	const goodConv = "bus-x.6f1c2a3b-4d5e-4f60-8a7b-9c0d1e2f3a4b"
	const goodTS = "2026-08-02T00:00:00Z"
	hostile := "bus-x.a\x1b[2K\rforged"

	type fields struct {
		conv, creator, createdAt string
		recipients               []string
	}
	good := fields{goodConv, "bus-x.agent-1", goodTS, []string{"bus-x.agent-2"}}
	cases := []struct {
		name    string
		mutate  func(f *fields)
		wantErr bool
	}{
		{"well-formed passes", func(f *fields) {}, false},
		{"hostile conversation id", func(f *fields) { f.conv = hostile }, true},
		{"hostile creator", func(f *fields) { f.creator = hostile }, true},
		{"hostile recipient", func(f *fields) { f.recipients = []string{"bus-x.agent-2", hostile} }, true},
		{"hostile created_at", func(f *fields) { f.createdAt = "2026\x1b[2K" }, true},
	}

	check := func(t *testing.T, err error, wantErr bool) {
		t.Helper()
		if !wantErr {
			if err != nil {
				t.Fatalf("well-formed response refused: %v", err)
			}
			return
		}
		if err == nil {
			t.Fatalf("hostile response accepted, want KindServer")
		}
		if KindOf(err) != KindServer {
			t.Fatalf("KindOf(err) = %q, want %q: %v", KindOf(err), KindServer, err)
		}
		if strings.ContainsAny(err.Error(), "\x1b\r") {
			t.Fatalf("error carries a raw control byte: %q", err.Error())
		}
	}

	for _, tc := range cases {
		tc := tc
		f := good
		tc.mutate(&f)
		t.Run("create/"+tc.name, func(t *testing.T) {
			bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
				stubWriteJSON(w, http.StatusCreated, conversationCreateResponseBody{
					ConversationID: f.conv, Creator: f.creator, Recipients: f.recipients, CreatedAt: f.createdAt,
				})
			})
			res, err := bus.client(t, nil).CreateConversation(context.Background(), CreateConversationOptions{
				Recipients: []string{"bus-x.agent-2"},
			})
			check(t, err, tc.wantErr)
			if tc.wantErr && (res.ConversationID != "" || res.Creator != "" || len(res.Recipients) != 0) {
				t.Fatalf("refused create returned a populated result: %+v", res)
			}
		})
		if tc.name == "hostile created_at" {
			continue // the membership-change response carries no created_at
		}
		t.Run("members/"+tc.name, func(t *testing.T) {
			bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case routeConversationMembersMint:
					stubWriteJSON(w, http.StatusCreated, conversationMintResponseBody{
						MessageID: "bus-x-1", Seq: 1, Sender: "bus-x.agent-1", ConversationID: goodConv,
						Recipients: []string{"bus-x.agent-1", "bus-x.agent-2"},
					})
				case routeConversationMembers:
					stubWriteJSON(w, http.StatusOK, conversationMembersChangeResponseBody{
						ConversationID: f.conv, Creator: f.creator, Recipients: f.recipients,
					})
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
			})
			res, err := bus.client(t, nil).ChangeConversationMembership(context.Background(), ChangeMembershipOptions{
				ConversationID: goodConv,
				Recipients:     []string{"bus-x.agent-2"},
			})
			check(t, err, tc.wantErr)
			if tc.wantErr && (res.ConversationID != "" || res.Creator != "" || len(res.Recipients) != 0) {
				t.Fatalf("refused change returned a populated result: %+v", res)
			}
		})
	}
}
