package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-60 CLI surface: key_changed rejections and the bus-asserted
// quarantine fingerprint, in the watch notice records, the stderr notices and
// the hook systemMessage (counts only).

const (
	kcnSender   = "bus-x.carol-1"
	kcnPinned   = "1111111111111111111111111111111111111111111111111111111111111111"
	kcnAttested = "2222222222222222222222222222222222222222222222222222222222222222"
	kcnQuarFP   = "3333333333333333333333333333333333333333333333333333333333333333"
)

func kcnFixture() ([]client.RejectedMessage, []client.QuarantineNotice) {
	rej := []client.RejectedMessage{
		{MessageID: "bus-x-1", Seq: 1, From: kcnSender, Reason: client.RejectedKeyChanged, Detail: "KEY CHANGED: ...",
			PinnedFingerprint: kcnPinned, AttestedFingerprint: kcnAttested},
		{MessageID: "bus-x-2", Seq: 2, From: "bus-x.dave-1", Reason: client.RejectedNoSignature, Detail: "unsigned"},
	}
	quar := []client.QuarantineNotice{
		{MessageID: "bus-x-3", Seq: 3, From: "bus-x.erin-1", Size: 4, Fingerprint: kcnQuarFP, FingerprintStatus: client.FingerprintBusAssertedUnapproved},
		{MessageID: "bus-x-4", Seq: 4, From: "bus-y.fred-1", Size: 4, FingerprintStatus: client.FingerprintUnavailable, FingerprintError: client.FingerprintErrorOtherBus},
	}
	return rej, quar
}

func TestKeyChangedNoticeRecords(t *testing.T) {
	rej, quar := kcnFixture()
	recs := verifyNoticeRecords(rej, quar, nil)
	raw, err := json.Marshal(recs)
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]interface{}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("got %d records, want 4", len(got))
	}
	if got[0]["reason"] != "key_changed" || got[0]["pinned_fingerprint"] != kcnPinned || got[0]["attested_fingerprint"] != kcnAttested {
		t.Errorf("key_changed record %v lacks reason or fingerprints", got[0])
	}
	if _, ok := got[1]["pinned_fingerprint"]; ok {
		t.Errorf("a routine rejection carries pinned_fingerprint: %v", got[1])
	}
	if got[2]["fingerprint"] != kcnQuarFP || got[2]["fingerprint_status"] != "bus_asserted_unapproved" {
		t.Errorf("quarantined record %v lacks the labelled fingerprint", got[2])
	}
	if got[3]["fingerprint"] != "" || got[3]["fingerprint_status"] != "unavailable" || got[3]["fingerprint_error"] != "sender_on_other_bus" {
		t.Errorf("quarantined record %v: want empty fingerprint with a reason", got[3])
	}

	var stderr bytes.Buffer
	writeVerifyNotices(&stderr, "watch", rej, quar, nil)
	s := stderr.String()
	for _, want := range []string{
		"KEY CHANGED for " + kcnSender, kcnPinned, kcnAttested, "nothing was re-pinned",
		"REJECTED message bus-x-2",
		"the bus asserts key fingerprint " + kcnQuarFP + " (UNAPPROVED",
		"no bus-asserted fingerprint (sender_on_other_bus)",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("stderr notices lack %q:\n%s", want, s)
		}
	}
}

func TestKeyChangedHookSystemMessageCountsOnly(t *testing.T) {
	rej, quar := kcnFixture()
	msg := hookDeliveryNotice(client.InboxResult{Rejected: rej, Quarantined: quar}, client.HookContext{})
	if !strings.Contains(msg, "2 rejected on read (1 KEY CHANGED") {
		t.Errorf("systemMessage %q does not count the key change", msg)
	}
	for _, leak := range []string{kcnSender, kcnPinned, kcnAttested, kcnQuarFP} {
		if strings.Contains(msg, leak) {
			t.Errorf("systemMessage %q carries %q; it must carry counts only", msg, leak)
		}
	}
}
