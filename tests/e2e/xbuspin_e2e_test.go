package e2e

import (
	"bufio"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// TestCrossBusPinEndToEnd (SIGN-9-FU-XBUS-PIN) drives the cross-bus pin through
// the compiled CLI on the real A -> B -> C relay:
//
//  1. the recipient on C removes its pin for the sender on A, so a relayed
//     message from that sender is quarantined, not delivered;
//  2. the sender's `whoami --json` supplies messaging_public_key and
//     messaging_key_fingerprint (the out-of-band hand-over, done here by the
//     test process);
//  3. the recipient runs `trust add <sender> --public-key --fingerprint`;
//  4. the next relayed message is delivered, verified by SIGN-9's read path.
//
// Every step is a compiled command; no HTTP is written here (invariant 7).
func TestCrossBusPinEndToEnd(t *testing.T) {
	f := setup(t)
	assertQualified(t, "cross-bus sender", f.sender.id, f.a.busID)
	assertQualified(t, "recipient", f.recipient.id, f.c.busID)

	// setup pins every pair through the library; undo it for the sender so
	// the CLI path is the only thing that can re-establish trust.
	f.mustCtl(t, "trust remove sender", f.recipient, "--json", "trust", "remove", f.sender.id)

	const before = "xbus-pin: sent while the sender is NOT pinned"
	f.send(t, f.sender, f.recipient.id, before, "xbus-pin-before-v1")
	f.waitForQuarantineNotice(t, f.sender.id)
	if got := f.watchMatches(t, before, f.sender.id); len(got) != 0 {
		t.Fatalf("a message from an unpinned cross-bus sender was delivered: %+v", got)
	}

	var who struct {
		AgentID     string `json:"agent_id"`
		PublicKey   string `json:"messaging_public_key"`
		Fingerprint string `json:"messaging_key_fingerprint"`
	}
	decode(t, "sender whoami", f.mustCtl(t, "sender whoami", f.sender, "--json", "whoami"), &who)
	if who.AgentID != f.sender.id || len(who.PublicKey) != 44 || len(who.Fingerprint) != 64 {
		t.Fatalf("sender whoami returned an unusable document: %+v", who)
	}

	// Refusals through the real binary, before the pin.
	if res := f.ctlRun(t, f.recipient, "--json", "trust", "add", f.sender.id,
		"--public-key", who.PublicKey, "--fingerprint", strings.Repeat("0", 64)); res.code != 17 {
		t.Fatalf("wrong fingerprint: exit %d, want 17\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	if res := f.ctlRun(t, f.recipient, "--json", "trust", "add", f.local.id,
		"--public-key", who.PublicKey, "--fingerprint", who.Fingerprint); res.code != 2 {
		t.Fatalf("same-bus id with --public-key: exit %d, want 2\n%s\n%s", res.code, res.stdout, res.stderr)
	}
	if res := f.ctlRun(t, f.recipient, "--json", "trust", "add", f.sender.id,
		"--fingerprint", who.Fingerprint); res.code != 2 || !strings.Contains(res.stdout, "--public-key") {
		t.Fatalf("cross-bus id without --public-key: exit %d, want 2 naming --public-key\n%s\n%s", res.code, res.stdout, res.stderr)
	}

	var added struct {
		OK          bool   `json:"ok"`
		Outcome     string `json:"outcome"`
		Source      string `json:"source"`
		Fingerprint string `json:"fingerprint"`
	}
	decode(t, "trust add --public-key", f.mustCtl(t, "trust add --public-key", f.recipient,
		"--json", "trust", "add", f.sender.id, "--public-key", who.PublicKey, "--fingerprint", who.Fingerprint), &added)
	// setup's pin was this same key, then removed: so this is a reinstatement.
	if !added.OK || added.Outcome != "reinstated" || added.Source != "user_supplied" || added.Fingerprint != who.Fingerprint {
		t.Fatalf("trust add result %+v, want reinstated/user_supplied", added)
	}

	const after = "xbus-pin: sent after the user-supplied pin"
	f.send(t, f.sender, f.recipient.id, after, "xbus-pin-after-v1")
	rec := f.waitForDelivery(t, after, f.sender.id)
	if len(rec.BusPath) != 3 || rec.BusPath[0] != f.a.busID || rec.BusPath[2] != f.c.busID {
		t.Fatalf("bus_path = %v, want the three-hop relay A -> B -> C", rec.BusPath)
	}
}

// waitForQuarantineNotice runs bounded replay-watches as the recipient until a
// `quarantined` notice record for a message from `from` appears.
func (f *fixture) waitForQuarantineNotice(t *testing.T, from string) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		res := f.ctlRun(t, f.recipient,
			"--json", "watch", "--replay", "--no-cursor", "--for", "15s", "--poll-timeout", "1s")
		if res.code != 0 && res.code != 8 {
			t.Fatalf("recipient watch failed with exit %d\nstdout:\n%s\nstderr:\n%s", res.code, res.stdout, res.stderr)
		}
		sc := bufio.NewScanner(strings.NewReader(res.stdout))
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var n struct {
				Notice string `json:"notice"`
				From   string `json:"from"`
			}
			if json.Unmarshal([]byte(sc.Text()), &n) == nil && n.Notice == "quarantined" && n.From == from {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no quarantined notice for %s within 60s\nlast stdout:\n%s\nstderr:\n%s", from, res.stdout, res.stderr)
		}
	}
}
