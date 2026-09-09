package main

import (
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestSendMultipleRecipientsCLI is the load-bearing proof for CONV-MULTI-CLI:
// `agent-busctl send` addresses one OR many recipients, the single-recipient
// invocation is unchanged, and a malformed recipient list is refused LOCALLY
// (exit 2) rather than reaching the bus.
//
// It asserts on WHO the message was addressed to, not merely that a send
// happened: a multi-recipient send must carry EVERY recipient on the wire (the
// plural `recipients` field) and report every one back in --json `to`; a
// single-recipient send must carry the scalar `to` and NO `recipients` key, so
// the wire is byte-for-byte the pre-CONV-MULTI-CLI shape an older bus expects.
//
// The recipient list is SENDER-chosen but every id is server-minted and fully
// qualified (invariant 2); the local refusals cover the shapes a merely-buggy
// client produces — a bare name, a duplicate, both addressing forms at once —
// none of which is a disconnect (invariant 10: a bad recipient list is a 4xx/
// usage refusal, never the signed-replay hang-up).
func TestSendMultipleRecipientsCLI(t *testing.T) {
	// recipientsOnWire pulls the addressed set out of a captured /v1/send body,
	// tolerating either the scalar `to` or the plural `recipients` — the two are
	// mutually exclusive, so exactly one is present.
	recipientsOnWire := func(t *testing.T, body map[string]interface{}) []string {
		t.Helper()
		_, hasTo := body["to"]
		_, hasRecipients := body["recipients"]
		if hasTo && hasRecipients {
			t.Fatalf("the send request set BOTH `to` and `recipients`: %v — they are mutually exclusive", body)
		}
		if hasTo {
			s, ok := body["to"].(string)
			if !ok {
				t.Fatalf("`to` is %T, want a string: %v", body["to"], body)
			}
			return []string{s}
		}
		raw, ok := body["recipients"].([]interface{})
		if !ok {
			t.Fatalf("`recipients` is %T, want an array: %v", body["recipients"], body)
		}
		out := make([]string, 0, len(raw))
		for _, v := range raw {
			s, ok := v.(string)
			if !ok {
				t.Fatalf("a `recipients` entry is %T, want a string: %v", v, raw)
			}
			out = append(out, s)
		}
		return out
	}

	// An over-limit list: 65 distinct, valid recipients (the bus accepts at most
	// 64). The CLI must refuse it locally, with its actual count, rather than sign
	// and round-trip a list the bus will reject.
	overLimit := []string{"send"}
	for i := 0; i < client.MaxSendRecipients+1; i++ {
		overLimit = append(overLimit, "--to", "bus-x.r"+strconv.Itoa(i))
	}
	overLimit = append(overLimit, "too many")

	cases := []struct {
		name string
		args []string

		// wantAddressed is the recipient set the bus must be asked to deliver to,
		// order-independent. Empty means the send must be refused locally.
		wantAddressed []string

		// wantPluralWire asserts the wire form: true = the plural `recipients`
		// field, false = the scalar `to`. Ignored when the send is refused.
		wantPluralWire bool

		// wantRefused: the CLI must exit ExitUsage and reach the bus ZERO times.
		wantRefused bool
		wantErr     string
	}{
		{
			name:           "three recipients via repeated --to",
			args:           []string{"send", "--json", "--to", "bus-x.a-1", "--to", "bus-x.b-2", "--to", "bus-x.c-3", "hello all"},
			wantAddressed:  []string{"bus-x.a-1", "bus-x.b-2", "bus-x.c-3"},
			wantPluralWire: true,
		},
		{
			name:           "one recipient via --to still uses the plural field",
			args:           []string{"send", "--json", "--to", "bus-x.only-1", "hello one"},
			wantAddressed:  []string{"bus-x.only-1"},
			wantPluralWire: true,
		},
		{
			name:           "single-recipient positional backward-compat uses scalar to",
			args:           []string{"send", "--json", "bus-x.other-1", "legacy body"},
			wantAddressed:  []string{"bus-x.other-1"},
			wantPluralWire: false,
		},
		{
			name:        "duplicate recipients refused locally",
			args:        []string{"send", "--to", "bus-x.a-1", "--to", "bus-x.a-1", "dup body"},
			wantRefused: true,
			wantErr:     "more than once",
		},
		{
			name:        "unqualified recipient in the list refused locally",
			args:        []string{"send", "--to", "bus-x.a-1", "--to", "bare-name", "bad body"},
			wantRefused: true,
			wantErr:     "fully qualified",
		},
		{
			name:        "over-limit recipient list refused locally",
			args:        overLimit,
			wantRefused: true,
			wantErr:     "the limit is",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != stubRouteSend {
					http.NotFound(w, r)
					return
				}
				// Echo the addressed set straight back so --json `to` reflects
				// exactly what the client asked for.
				var body map[string]interface{}
				if err := json.Unmarshal(bodyOf(t, r), &body); err != nil {
					t.Errorf("send body is not JSON: %v", err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				to := recipientsOnWire(t, body)
				stubWriteJSON(w, http.StatusCreated, stubAccepted(5, "bus-x.agent-1", to, false, []byte("ignored")))
			})

			res := bus.run(t, "", false, false, tc.args...)
			calls := bus.calls(stubRouteSend)

			if tc.wantRefused {
				if res.Code != client.ExitUsage {
					t.Fatalf("exit = %d, want %d (ExitUsage); stdout=%q stderr=%q", res.Code, client.ExitUsage, res.Stdout, res.Stderr)
				}
				if tc.wantErr != "" && !strings.Contains(res.Stderr, tc.wantErr) {
					t.Fatalf("stderr = %q, want it to contain %q", res.Stderr, tc.wantErr)
				}
				if len(calls) != 0 {
					t.Fatalf("a refused recipient list reached the bus %d time(s); it must be refused locally", len(calls))
				}
				return
			}

			if res.Code != client.ExitOK {
				t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", res.Code, client.ExitOK, res.Stdout, res.Stderr)
			}
			if len(calls) != 1 {
				t.Fatalf("the bus saw %d sends, want 1", len(calls))
			}
			body := calls[0].JSON()
			if body == nil {
				t.Fatalf("send request body is not a JSON object: %q", calls[0].Body)
			}

			// The wire form: plural `recipients` for a --to send, scalar `to` for
			// the legacy positional form. Both are never present at once.
			_, hasTo := body["to"]
			_, hasRecipients := body["recipients"]
			if tc.wantPluralWire {
				if !hasRecipients || hasTo {
					t.Fatalf("want the plural `recipients` field and no `to`; got to=%v recipients=%v", body["to"], body["recipients"])
				}
			} else {
				if !hasTo || hasRecipients {
					t.Fatalf("single-recipient send must use the scalar `to` and no `recipients` (older-bus wire compat); got to=%v recipients=%v", body["to"], body["recipients"])
				}
			}

			assertSameSet(t, "on the wire", recipientsOnWire(t, body), tc.wantAddressed)

			// --json `to` must report EVERY recipient back.
			var out map[string]interface{}
			if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &out); err != nil {
				t.Fatalf("send --json stdout is not JSON: %v (%q)", err, res.Stdout)
			}
			rawTo, ok := out["to"].([]interface{})
			if !ok {
				t.Fatalf("--json `to` is %T, want an array of recipients: %v", out["to"], out)
			}
			got := make([]string, 0, len(rawTo))
			for _, v := range rawTo {
				got = append(got, v.(string))
			}
			assertSameSet(t, "in --json to", got, tc.wantAddressed)
		})
	}
}

// assertSameSet compares two recipient lists order-independently.
func assertSameSet(t *testing.T, where string, got, want []string) {
	t.Helper()
	g := append([]string(nil), got...)
	w := append([]string(nil), want...)
	sort.Strings(g)
	sort.Strings(w)
	if len(g) != len(w) {
		t.Fatalf("%s: addressed %v, want %v", where, got, want)
	}
	for i := range g {
		if g[i] != w[i] {
			t.Fatalf("%s: addressed %v, want %v", where, got, want)
		}
	}
}
