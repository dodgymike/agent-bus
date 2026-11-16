package main

import (
	"fmt"
	"io"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// Read-path verification notices (SIGN-9).
//
// client.Read verifies every message against the key pinned for its sender.
// What it does not deliver it reports: Batch.Rejected (a pinned sender's
// message that failed verification; body discarded) and Batch.Quarantined (a
// sender with no pinned key; body held in the quarantine). Every one is
// printed, on stderr in every mode, and as an NDJSON notice record on stdout
// where the command streams NDJSON. None carries a body.

// verifyNoticeRecord is the NDJSON shape of one notice on the `watch` stream.
// A notice record always has a "notice" field and never a "body"; a message
// record never has a "notice" field, so a consumer branches on it.
type verifyNoticeRecord struct {
	Notice string `json:"notice"` // "rejected", "quarantined" or "quarantine_pruned"

	MessageID string `json:"message_id"`
	Seq       uint64 `json:"seq,omitempty"`
	From      string `json:"from"`

	// rejected
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
	// rejected with reason key_changed only (PLUGIN-60)
	PinnedFingerprint   string `json:"pinned_fingerprint,omitempty"`
	AttestedFingerprint string `json:"attested_fingerprint,omitempty"`

	// quarantined
	SentAt            string  `json:"sent_at,omitempty"`
	Size              *int    `json:"size,omitempty"`
	Fingerprint       *string `json:"fingerprint,omitempty"`
	FingerprintStatus string  `json:"fingerprint_status,omitempty"`
	FingerprintError  string  `json:"fingerprint_error,omitempty"`
	AlreadyHeld       *bool   `json:"already_held,omitempty"`

	// quarantine_pruned
	ReceivedAt  string `json:"received_at,omitempty"`
	PruneReason string `json:"prune_reason,omitempty"`
}

// verifyNoticeRecords renders one batch's notices, in the order rejected,
// quarantined, pruned.
func verifyNoticeRecords(rejected []client.RejectedMessage, quarantined []client.QuarantineNotice, pruned []client.QuarantinePruned) []verifyNoticeRecord {
	out := make([]verifyNoticeRecord, 0, len(rejected)+len(quarantined)+len(pruned))
	for _, r := range rejected {
		out = append(out, verifyNoticeRecord{
			Notice: "rejected", MessageID: r.MessageID, Seq: r.Seq, From: r.From,
			Reason: string(r.Reason), Detail: r.Detail,
			PinnedFingerprint: r.PinnedFingerprint, AttestedFingerprint: r.AttestedFingerprint,
		})
	}
	for _, q := range quarantined {
		q := q
		out = append(out, verifyNoticeRecord{
			Notice: "quarantined", MessageID: q.MessageID, Seq: q.Seq, From: q.From,
			SentAt: q.SentAt, Size: &q.Size, Fingerprint: &q.Fingerprint,
			FingerprintStatus: q.FingerprintStatus, FingerprintError: q.FingerprintError,
			AlreadyHeld: &q.AlreadyHeld,
		})
	}
	for _, p := range pruned {
		out = append(out, verifyNoticeRecord{
			Notice: "quarantine_pruned", MessageID: p.MessageID, From: p.Sender,
			ReceivedAt: p.ReceivedAt.UTC().Format(time.RFC3339Nano), PruneReason: p.Reason,
		})
	}
	return out
}

// quarantineRemedy is the one-line remedy printed beside a quarantine notice.
// It never tells anyone to pin the bus's fingerprint: approval is a human act
// and the value must be confirmed with the sender, not taken from the bus
// (DECISIONS.md 2026-11-15). The bus-asserted fingerprint, when known, is
// printed separately and labelled as unapproved (quarantineFingerprintText).
const quarantineRemedy = "no key is pinned for this sender; the body is held in the quarantine, not delivered. " +
	"Ask the SENDER for their key fingerprint over a channel the bus does not control, then a human runs " +
	"`agent-busctl trust add <sender> --fingerprint <hex>`"

// keyChangedRemedy is printed beside a key_changed rejection (PLUGIN-60).
const keyChangedRemedy = "nothing was re-pinned and the body was discarded. Confirm with the sender over a channel the bus does not control which key is genuine; " +
	"only then may a human run `agent-busctl trust remove <sender>` and `agent-busctl trust add <sender> --fingerprint <hex>`"

// quarantineFingerprintText describes a quarantine notice's fingerprint for a
// human. The fingerprint is bus-asserted and unapproved and is labelled so.
func quarantineFingerprintText(q client.QuarantineNotice) string {
	if q.Fingerprint != "" {
		return "the bus asserts key fingerprint " + client.TerminalSafe(q.Fingerprint, false) +
			" (UNAPPROVED: compare it with the sender out of band before trusting it)"
	}
	return "no bus-asserted fingerprint (" + client.TerminalSafe(q.FingerprintError, false) + ")"
}

// keyChangedCount counts the rejections with reason key_changed.
func keyChangedCount(rejected []client.RejectedMessage) int {
	n := 0
	for _, r := range rejected {
		if r.Reason == client.RejectedKeyChanged {
			n++
		}
	}
	return n
}

// writeVerifyNotices prints one stderr line per notice. Every field is
// bus-supplied (the client validated the ids), and each is neutralised again
// with client.TerminalSafe before it reaches a terminal.
func writeVerifyNotices(w io.Writer, cmd string, rejected []client.RejectedMessage, quarantined []client.QuarantineNotice, pruned []client.QuarantinePruned) {
	safe := func(s string) string { return client.TerminalSafe(s, false) }
	for _, r := range rejected {
		if r.Reason == client.RejectedKeyChanged {
			fmt.Fprintf(w, "agent-busctl %s: KEY CHANGED for %s: message %s failed verification against the pinned key %s, and the bus now attests a different key %s; %s\n",
				cmd, safe(r.From), safe(r.MessageID), safe(r.PinnedFingerprint), safe(r.AttestedFingerprint), keyChangedRemedy)
			continue
		}
		fmt.Fprintf(w, "agent-busctl %s: REJECTED message %s claiming to be from %s: %s (%s); the body was discarded\n",
			cmd, safe(r.MessageID), safe(r.From), safe(string(r.Reason)), safe(r.Detail))
	}
	for _, q := range quarantined {
		held := ""
		if q.AlreadyHeld {
			held = " (already held)"
		}
		fmt.Fprintf(w, "agent-busctl %s: QUARANTINED message %s from %s, %d bytes%s; %s: %s\n",
			cmd, safe(q.MessageID), safe(q.From), q.Size, held, quarantineFingerprintText(q), quarantineRemedy)
	}
	for _, p := range pruned {
		fmt.Fprintf(w, "agent-busctl %s: the quarantine DISCARDED held message %s from %s (%s)\n",
			cmd, safe(p.MessageID), safe(p.Sender), safe(p.Reason))
	}
}
