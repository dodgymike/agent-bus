package hub

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/store"
)

// TestSendRequestResolveRecipients is the durable-layer half of CONV-MULTI-CLI:
// hub.SendRequest.resolveRecipients is the ONE place To/Recipients are turned
// into the recipient list publish writes, so the recipient-list rules — mutual
// exclusion of the two fields, at least one recipient, the store.MaxRecipients
// bound, no duplicates, and a well-formed fully-qualified id per entry
// (invariant 2) — are enforced here regardless of which caller (the /v1/send
// handler, a test, an embedder) built the request. A bad list is
// ErrInvalidRecipient, never a disconnect (invariant 10).
//
// This proves the CLI's earlier, local refusals cannot be BYPASSED by a caller
// that skips them: the same list reaches the same rule at the durable boundary.
func TestSendRequestResolveRecipients(t *testing.T) {
	overLimit := make([]string, store.MaxRecipients+1)
	for i := range overLimit {
		overLimit[i] = fmt.Sprintf("bus-x.r-%d", i)
	}

	cases := []struct {
		name    string
		req     SendRequest
		want    []string
		wantErr bool
		errFrag string
	}{
		{
			name: "single To shorthand, unchanged",
			req:  SendRequest{To: "bus-x.a-1"},
			want: []string{"bus-x.a-1"},
		},
		{
			name: "recipients list preserved verbatim (order kept for signing)",
			req:  SendRequest{Recipients: []string{"bus-x.c-3", "bus-x.a-1", "bus-x.b-2"}},
			want: []string{"bus-x.c-3", "bus-x.a-1", "bus-x.b-2"},
		},
		{
			name:    "both To and Recipients set is refused",
			req:     SendRequest{To: "bus-x.a-1", Recipients: []string{"bus-x.b-2"}},
			wantErr: true,
			errFrag: "never both",
		},
		{
			name:    "neither To nor Recipients set is refused",
			req:     SendRequest{},
			wantErr: true,
		},
		{
			name:    "over-limit list is refused at store.MaxRecipients",
			req:     SendRequest{Recipients: overLimit},
			wantErr: true,
			errFrag: "the limit is",
		},
		{
			name:    "duplicate recipient is rejected, not collapsed",
			req:     SendRequest{Recipients: []string{"bus-x.a-1", "bus-x.a-1"}},
			wantErr: true,
			errFrag: "more than once",
		},
		{
			name:    "unqualified recipient is refused",
			req:     SendRequest{Recipients: []string{"bus-x.a-1", "bare-name"}},
			wantErr: true,
		},
		{
			name:    "unqualified single To is refused",
			req:     SendRequest{To: "bare-name"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.req.resolveRecipients()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveRecipients() = %v, want an error", got)
				}
				if !errors.Is(err, ErrInvalidRecipient) {
					t.Fatalf("error %v is not ErrInvalidRecipient — a bad list must map to 400, never a disconnect (invariant 10)", err)
				}
				if tc.errFrag != "" && !strings.Contains(err.Error(), tc.errFrag) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.errFrag)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveRecipients() error = %v, want nil", err)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("resolveRecipients() = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("resolveRecipients()[%d] = %q, want %q (order must be preserved so the stored set matches what was signed)", i, got[i], tc.want[i])
				}
			}
		})
	}
}
