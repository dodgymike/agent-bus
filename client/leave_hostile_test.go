package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestLeaveRejectsHostileAgentID checks that Leave refuses a hostile agent_id
// in the bus's /v1/leave reply instead of passing it to a caller that prints
// it. An empty agent_id still falls back to the local id.
func TestLeaveRejectsHostileAgentID(t *testing.T) {
	const local = "bus-x.agent-1"
	cases := []struct {
		name    string
		replied string
		wantErr bool
	}{
		{"escape sequence", "bus-x.agent-1\x1b[2J", true},
		{"newline", "bus-x.agent-1\nleft the bus as bus-x.boss", true},
		{"bidi override", "bus-x.‮agent-1", true},
		{"empty falls back to local id", "", false},
		{"well formed", local, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			s, err := OpenStore(dir)
			if err != nil {
				t.Fatalf("OpenStore: %v", err)
			}
			cred, _ := newTestCredential(t, local)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case routeSessionBegin:
					_ = json.NewEncoder(w).Encode(sessionBeginResponse{AgentID: local, Token: "t",
						ChallengeExpiresAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)})
				case routeSessionComplete:
					_ = json.NewEncoder(w).Encode(sessionCompleteResponse{AgentID: local,
						ExpiresAt: time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano), LifetimeSeconds: 3600, RefreshAfterSeconds: 2700})
				case routeLeave:
					_ = json.NewEncoder(w).Encode(leaveResponseBody{AgentID: tc.replied, Left: true})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			cred.BusURL = srv.URL
			if err := s.PromotePending("", cred, true); err != nil {
				t.Fatalf("PromotePending: %v", err)
			}
			c, err := New(Config{BusURL: srv.URL, IdentityDir: dir})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			res, err := c.Leave(context.Background())
			if tc.wantErr {
				var e *Error
				if !errors.As(err, &e) || e.Kind != KindServer {
					t.Fatalf("err = %v, want a KindServer *Error", err)
				}
				if strings.ContainsAny(fmt.Sprint(e.Message, e.Remedy), "\x1b\n‮") {
					t.Errorf("error repeats hostile bytes: %q", e.Message)
				}
				if strings.ContainsAny(res.AgentID, "\x1b\n‮") {
					t.Errorf("result carries hostile id %q", res.AgentID)
				}
				return
			}
			if err != nil {
				t.Fatalf("Leave: %v", err)
			}
			if res.AgentID != local {
				t.Errorf("AgentID = %q, want %q", res.AgentID, local)
			}
		})
	}
}
