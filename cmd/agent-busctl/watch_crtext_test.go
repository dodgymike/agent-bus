package main

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// TestCLIWatchNDJSONTextOmittedForControls pins WHEN the NDJSON `text` field is
// present, through the real `watch --json` path against a stub bus
// (TUI-16-FU-CRTEXT).
//
// `jq -r .text` strips the JSON escaping and writes the raw string to a
// terminal, so `text` must never carry a character that moves the cursor
// backwards or starts an escape sequence. A bare carriage return was let
// through before this task: "fake\rreal" printed as "real", the sender
// repainting the line. A CRLF body is disqualified too — the rule is per
// character, and a CR is a CR whatever follows it. Tab and newline stay
// allowed: both only move the cursor forward or down, so neither can overwrite
// text already printed.
//
// `body` (base64) must be present and lossless in every row, including the
// rows where `text` is omitted.
func TestCLIWatchNDJSONTextOmittedForControls(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantText bool
	}{
		{"plain", "hello world", true},
		{"newline only", "\n", true},
		{"multi-line LF", "line one\nline two\n", true},
		{"tab", "col1\tcol2", true},
		{"bare CR", "fake\rreal", false},
		{"CRLF", "line one\r\nline two\r\n", false},
		{"trailing CR", "status ok\r", false},
		{"ESC", "a\x1b[2Kb", false},
		{"BEL", "ding\x07", false},
		{"backspace", "adm\bin", false},
		{"NUL", "a\x00b", false},
		{"DEL", "a\x7fb", false},
		{"C1 CSI U+009B", "a\u009b2Kb", false},
		{"C1 NEL U+0085", "a\u0085b", false},
		{"bidi U+202E", "a‮b", false},
		{"line separator U+2028", "a b", false},
		{"invalid UTF-8", "a\xffb", false},
		{"one variation selector", "\u2764\uFE0F ok", true},
		{"variation selector run", "a\U000E0100\U000E0101b", false},
		{"leading variation selector", "\uFE0Fa", false},
		{"variation selector after U+FFFD", "a\uFFFD\uFE0F", false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			bus := newStubBus(t, "bus-x.agent-1", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("cursor") != "" {
					<-r.Context().Done()
					return
				}
				stubWriteJSON(w, http.StatusOK, client.Batch{
					Messages: []client.Message{stubMessage(1, "bus-x.other-1", "bus-x.agent-1", tc.body)},
					Cursor:   "cursor-1",
				})
			})
			res := bus.run(t, "", false, false, "watch", "--json", "--poll-timeout", "5s", "--count", "1")
			if res.Code != client.ExitOK {
				t.Fatalf("exit = %d, want %d; stderr=%q", res.Code, client.ExitOK, res.Stderr)
			}
			lines := strings.Split(strings.TrimSuffix(res.Stdout, "\n"), "\n")
			if len(lines) != 1 {
				t.Fatalf("want exactly one NDJSON record, got %d: %q", len(lines), res.Stdout)
			}
			var rec map[string]interface{}
			if err := json.Unmarshal([]byte(lines[0]), &rec); err != nil {
				t.Fatalf("record is not JSON: %v (%q)", err, lines[0])
			}

			b64, _ := rec["body"].(string)
			raw, err := base64.StdEncoding.DecodeString(b64)
			if err != nil || string(raw) != tc.body {
				t.Fatalf("body = %q (decode err %v), want the original bytes %q — body is always present and lossless", b64, err, tc.body)
			}

			text, present := rec["text"]
			switch {
			case tc.wantText && !present:
				t.Fatalf("text is absent for %q; want it present", tc.body)
			case tc.wantText && text != tc.body:
				t.Fatalf("text = %q, want %q verbatim (never rewritten)", text, tc.body)
			case !tc.wantText && present:
				t.Fatalf("text = %q is present for %q; it must be OMITTED — `jq -r .text` would write this control to a terminal", text, tc.body)
			}
		})
	}
}
