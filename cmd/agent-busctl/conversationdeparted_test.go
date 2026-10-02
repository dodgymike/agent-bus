package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// CONV-DOCS-FU-DEPARTED-MEMBER at the CLI (invariant 7): `conversation send` and
// `conversation members set` surface the members a bus skipped because they left,
// surface the stable 409 codes under --json, echo the signed recipient set only
// to a bus that advertises support, and re-mint/re-sign/re-send under the SAME
// key on conversation_membership_changed.

const (
	depConv    = "bus-x.44444444-4444-4444-8444-444444444444"
	depSelf    = "bus-x.agent-1"
	depBob     = "bus-x.bob-1"
	depCarol   = "bus-x.carol-1"
	depMintSeq = 7
)

// departedBus is a stub that serves the conversation mint/send and
// members mint/change legs. sendReplies is consumed in order, one per send-leg
// call; the last entry repeats. advertise controls whether the mint carries
// "skipped" (a bus that accepts signed_recipients).
type departedBus struct {
	mu          sync.Mutex
	sendReplies []func(w http.ResponseWriter)
	sendBodies  []map[string]interface{}
	mints       int
}

func newDepartedStub(t *testing.T, advertise bool, d *departedBus) *stubBus {
	t.Helper()
	return newStubBus(t, depSelf, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/conversations/mint", "/v1/conversations/members/mint":
			d.mu.Lock()
			d.mints++
			d.mu.Unlock()
			body := map[string]interface{}{
				"message_id":      fmt.Sprintf("bus-x-%d", depMintSeq),
				"seq":             depMintSeq,
				"sender":          depSelf,
				"op":              "send",
				"conversation_id": depConv,
				"recipients":      []string{depSelf, depBob},
				"expires_at":      time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339Nano),
			}
			if advertise {
				body["skipped"] = []string{depCarol}
			}
			stubWriteJSON(w, http.StatusCreated, body)
		case "/v1/conversations/send", "/v1/conversations/members":
			var got map[string]interface{}
			raw := stubBodyOf(t, r)
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Errorf("send body is not JSON: %v", err)
			}
			d.mu.Lock()
			d.sendBodies = append(d.sendBodies, got)
			i := len(d.sendBodies) - 1
			if i >= len(d.sendReplies) {
				i = len(d.sendReplies) - 1
			}
			reply := d.sendReplies[i]
			d.mu.Unlock()
			reply(w)
		default:
			http.NotFound(w, r)
		}
	})
}

func stubBodyOf(t *testing.T, r *http.Request) []byte {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("reading the request body: %v", err)
	}
	return raw
}

func depAccepted(w http.ResponseWriter) {
	res := stubAccepted(depMintSeq, depSelf, []string{depSelf, depBob}, false, []byte("hi"))
	stubWriteJSON(w, http.StatusCreated, map[string]interface{}{
		"message_id": res.MessageID, "seq": res.Seq, "from": res.From, "broadcast": false,
		"to": res.To, "sent_at": res.SentAt, "content_sha256": res.ContentSHA256,
		"skipped": []string{depCarol},
	})
}

func depConflict(code string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		stubWriteJSON(w, http.StatusConflict, map[string]string{"error": "refused", "code": code})
	}
}

func TestConversationDepartedCLI(t *testing.T) {
	t.Run("send --json reports skipped members and echoes the signed set", func(t *testing.T) {
		d := &departedBus{sendReplies: []func(http.ResponseWriter){depAccepted}}
		bus := newDepartedStub(t, true, d)
		res := bus.run(t, "", false, false, "conversation", "send", depConv, "--body", "hi", "--json")
		if res.Code != 0 {
			t.Fatalf("exit %d, want 0; stdout %s stderr %s", res.Code, res.Stdout, res.Stderr)
		}
		var out map[string]interface{}
		if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
			t.Fatalf("--json output is not JSON: %v; %s", err, res.Stdout)
		}
		sk, _ := out["skipped"].([]interface{})
		if len(sk) != 1 || sk[0] != depCarol {
			t.Fatalf("--json skipped = %v, want [%s]; stdout %s", out["skipped"], depCarol, res.Stdout)
		}
		echo, _ := d.sendBodies[0]["signed_recipients"].([]interface{})
		if len(echo) != 2 {
			t.Fatalf("send leg signed_recipients = %v, want the mint's recipients [%s %s]", d.sendBodies[0]["signed_recipients"], depSelf, depBob)
		}
	})

	t.Run("human output names the skipped members", func(t *testing.T) {
		d := &departedBus{sendReplies: []func(http.ResponseWriter){depAccepted}}
		bus := newDepartedStub(t, true, d)
		res := bus.run(t, "", false, false, "conversation", "send", depConv, "--body", "hi")
		if res.Code != 0 || !strings.Contains(res.Stdout, "skipped    "+depCarol) {
			t.Fatalf("exit %d, stdout %q: want a skipped line naming %s", res.Code, res.Stdout, depCarol)
		}
	})

	t.Run("an older bus (no skipped on the mint) gets no signed_recipients field", func(t *testing.T) {
		d := &departedBus{sendReplies: []func(http.ResponseWriter){depAccepted}}
		bus := newDepartedStub(t, false, d)
		res := bus.run(t, "", false, false, "conversation", "send", depConv, "--body", "hi", "--json")
		if res.Code != 0 {
			t.Fatalf("exit %d, want 0; stdout %s", res.Code, res.Stdout)
		}
		if _, present := d.sendBodies[0]["signed_recipients"]; present {
			t.Fatalf("signed_recipients sent to a bus that did not advertise it: %v", d.sendBodies[0])
		}
	})

	t.Run("conversation_membership_changed is retried under the same key", func(t *testing.T) {
		d := &departedBus{sendReplies: []func(http.ResponseWriter){depConflict("conversation_membership_changed"), depAccepted}}
		bus := newDepartedStub(t, true, d)
		res := bus.run(t, "", false, false, "conversation", "send", depConv, "--body", "hi", "--json")
		if res.Code != 0 {
			t.Fatalf("exit %d, want 0 after one automatic re-mint; stdout %s", res.Code, res.Stdout)
		}
		if d.mints != 2 || len(d.sendBodies) != 2 {
			t.Fatalf("mints=%d sends=%d, want 2 and 2", d.mints, len(d.sendBodies))
		}
		if d.sendBodies[0]["idempotency_key"] != d.sendBodies[1]["idempotency_key"] {
			t.Fatalf("the retry used a different idempotency key: %v vs %v", d.sendBodies[0]["idempotency_key"], d.sendBodies[1]["idempotency_key"])
		}
	})

	t.Run("conversation_no_deliverable_members is exit 7 with the code under --json", func(t *testing.T) {
		d := &departedBus{sendReplies: []func(http.ResponseWriter){depConflict("conversation_no_deliverable_members")}}
		bus := newDepartedStub(t, true, d)
		res := bus.run(t, "", false, false, "conversation", "send", depConv, "--body", "hi", "--json")
		if res.Code != 7 {
			t.Fatalf("exit %d, want 7; stdout %s", res.Code, res.Stdout)
		}
		var out map[string]interface{}
		if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
			t.Fatalf("--json failure is not JSON: %v; %s", err, res.Stdout)
		}
		if out["code"] != "conversation_no_deliverable_members" || out["kind"] != "rejected" {
			t.Fatalf("failure object = %v, want code conversation_no_deliverable_members, kind rejected", out)
		}
		// A coded 409 is not an idempotency conflict and must not be reworded as
		// one (found by the live run: the generic 409 annotation said "already
		// used with a DIFFERENT payload").
		if msg, _ := out["error"].(string); strings.Contains(msg, "DIFFERENT payload") {
			t.Fatalf("error text %q describes an idempotency conflict; the bus said every other member left", msg)
		}
		if len(d.sendBodies) != 1 {
			t.Fatalf("sends = %d, want 1 (no retry on this code)", len(d.sendBodies))
		}
	})

	t.Run("members set --json reports members the change event skipped", func(t *testing.T) {
		changed := func(w http.ResponseWriter) {
			stubWriteJSON(w, http.StatusOK, map[string]interface{}{
				"conversation_id": depConv, "creator": depSelf,
				"recipients": []string{depBob}, "skipped": []string{depCarol},
			})
		}
		d := &departedBus{sendReplies: []func(http.ResponseWriter){changed}}
		bus := newDepartedStub(t, true, d)
		res := bus.run(t, "", false, false, "conversation", "members", "set", depConv, "--recipient", depBob, "--json")
		if res.Code != 0 {
			t.Fatalf("exit %d, want 0; stdout %s stderr %s", res.Code, res.Stdout, res.Stderr)
		}
		var out map[string]interface{}
		if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
			t.Fatalf("--json output is not JSON: %v; %s", err, res.Stdout)
		}
		sk, _ := out["skipped"].([]interface{})
		if len(sk) != 1 || sk[0] != depCarol {
			t.Fatalf("--json skipped = %v, want [%s]", out["skipped"], depCarol)
		}
		if _, present := d.sendBodies[0]["signed_recipients"]; !present {
			t.Fatalf("members change leg carried no signed_recipients: %v", d.sendBodies[0])
		}
	})
}
