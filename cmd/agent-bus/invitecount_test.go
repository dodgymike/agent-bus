package main

// Tests for `agent-bus invite mint -count N` (INVMINT-6): a pool of invites in
// ONE process start, with exact partial-failure reporting.
//
// Every test here runs against a real data directory, a real dirlock and a real
// write-ahead log. The fault-injection subtests wrap the store's durable log
// through inviteMintDurableWrap, the one test seam, and then check the RESULT
// ON DISK by replaying the log — the claim under test is "every reported invite
// is durable and nothing else was reported", and only a replay can show that.
//
// TestInviteMintCountFaults is deliberately NOT parallel: it sets the
// package-level seam. Go starts parallel tests only after every sequential
// top-level test has returned, and the seam is restored before it returns, so no
// parallel mint can observe it.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/internal/invite"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// countJSONLines splits -json output into its lines and decodes each one into a
// generic map, failing on a line that is not exactly one JSON object.
func countJSONLines(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	if stdout == "" {
		return nil
	}
	if !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("-json output does not end in a newline: %q", stdout)
	}
	var out []map[string]any
	for i, line := range strings.Split(strings.TrimSuffix(stdout, "\n"), "\n") {
		dec := json.NewDecoder(strings.NewReader(line))
		var m map[string]any
		if err := dec.Decode(&m); err != nil {
			t.Fatalf("line %d of -json output is not a JSON object: %v\nline: %s", i+1, err, line)
		}
		if dec.More() {
			t.Fatalf("line %d of -json output holds more than one JSON value: %s", i+1, line)
		}
		out = append(out, m)
	}
	return out
}

// decodeBlobLine decodes one -json success line strictly into inviteBlob.
func decodeBlobLine(t *testing.T, line map[string]any) inviteBlob {
	t.Helper()
	raw, err := json.Marshal(line)
	if err != nil {
		t.Fatalf("re-marshal: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var b inviteBlob
	if err := dec.Decode(&b); err != nil {
		t.Fatalf("a -json success line does not decode as an invite blob: %v\nline: %s", err, raw)
	}
	return b
}

// assertReportedAreDurableAndRedeemable replays the log and checks that every
// reported blob is an OPEN invite whose durable digest matches the printed
// secret — i.e. that the secret the operator was given actually redeems it.
func assertReportedAreDurableAndRedeemable(t *testing.T, dir, busID string, blobs []inviteBlob) {
	t.Helper()
	st := replayInvites(t, dir, busID)
	for _, b := range blobs {
		rec, ok := st.Lookup(b.InviteID)
		if !ok {
			t.Errorf("REPORTED invite %s is not in the log after replay — the command printed an invite that is not durable", b.InviteID)
			continue
		}
		if rec.State != invite.StateOpen {
			t.Errorf("reported invite %s replays as %s, want %s", b.InviteID, rec.State, invite.StateOpen)
		}
		if rec.SecretDigest != invite.HashSecret(b.InviteSecret) {
			t.Errorf("reported invite %s: the printed secret does not match the durable digest, so it would not redeem", b.InviteID)
		}
	}
}

func sortedCopy(s []string) []string {
	c := append([]string(nil), s...)
	sort.Strings(c)
	return c
}

func TestInviteMintCount(t *testing.T) {
	t.Parallel()

	t.Run("absent and -count 1 both emit exactly ONE JSON object, the shape the enrol pipeline reads", func(t *testing.T) {
		for _, extra := range [][]string{nil, {"-count", "1"}} {
			dir, _, _ := initDataDir(t)
			args := append([]string{"-data-dir", dir, "-bus-address", "https://127.0.0.1:8443", "-json"}, extra...)
			code, stdout, stderr := runMint(t, args...)
			if code != exitInviteOK {
				t.Fatalf("%v: exit = %d, want 0\nstdout: %s\nstderr: %s", extra, code, stdout, stderr)
			}
			// What client.LoadInvite requires of an --invite-file: ONE object and
			// nothing after it but whitespace.
			dec := json.NewDecoder(strings.NewReader(stdout))
			var blob inviteBlob
			if err := dec.Decode(&blob); err != nil {
				t.Fatalf("%v: stdout is not a JSON object: %v", extra, err)
			}
			if dec.More() {
				t.Fatalf("%v: stdout carries more than one JSON value; `| agent-busctl enrol --invite-file -` would refuse it:\n%s", extra, stdout)
			}
			if strings.Count(stdout, "\n") != 1 || !strings.HasSuffix(stdout, "}\n") {
				t.Errorf("%v: stdout must be one object followed by one newline, as before -count existed: %q", extra, stdout)
			}
			lines := countJSONLines(t, stdout)
			for _, k := range []string{"requested", "minted"} {
				if _, ok := lines[0][k]; ok {
					t.Errorf("%v: the single-invite success object gained a %q field; N==1 output must be unchanged", extra, k)
				}
			}
		}
	})

	t.Run("-count 5 -json emits five JSON Lines, all distinct, all durable and redeemable", func(t *testing.T) {
		dir, busID, material := initDataDir(t)
		code, stdout, stderr := runMint(t,
			"-data-dir", dir, "-bus-address", "https://127.0.0.1:8443",
			"-ttl", "3h", "-label", "pool", "-count", "5", "-json")
		if code != exitInviteOK {
			t.Fatalf("exit = %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		lines := countJSONLines(t, stdout)
		if len(lines) != 5 {
			t.Fatalf("got %d JSON lines, want 5:\n%s", len(lines), stdout)
		}
		var blobs []inviteBlob
		var ids []string
		seenID, seenSecret := map[string]bool{}, map[string]bool{}
		for _, l := range lines {
			b := decodeBlobLine(t, l)
			if !b.OK {
				t.Errorf(`a success line has "ok": false: %+v`, l)
			}
			if seenID[b.InviteID] || seenSecret[b.InviteSecret] {
				t.Errorf("invite id or secret repeated across the pool: %s", b.InviteID)
			}
			seenID[b.InviteID], seenSecret[b.InviteSecret] = true, true
			if b.BusID != busID || b.BusCertFingerprint != material.Fingerprint().String() {
				t.Errorf("pool member %s does not carry this bus's trust anchor: %+v", b.InviteID, b)
			}
			blobs = append(blobs, b)
			ids = append(ids, b.InviteID)
		}
		assertReportedAreDurableAndRedeemable(t, dir, busID, blobs)
		if got := walInviteIDs(t, dir); !reflect.DeepEqual(sortedCopy(got), sortedCopy(ids)) {
			t.Errorf("the log holds %v, want exactly the five reported ids %v", got, ids)
		}
		// INVMINT-4-FU-LABEL-IN-BLOB: -label is an operator note and must never
		// travel with the credential. The -json output IS the blob, so "label"
		// must not appear in it at all, not even as an omitted-when-empty field
		// with the wrong value.
		if strings.Contains(stdout, `"label"`) || strings.Contains(stdout, "pool") {
			t.Errorf("-json output carries the -label value; it must never leave the blob/-json output:\n%s", stdout)
		}
	})

	t.Run("-count 3 human output lists every invite id and secret", func(t *testing.T) {
		dir, busID, _ := initDataDir(t)
		code, stdout, stderr := runMint(t, "-data-dir", dir, "-bus-address", "https://127.0.0.1:8443", "-count", "3")
		if code != exitInviteOK {
			t.Fatalf("exit = %d, want 0\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		ids := walInviteIDs(t, dir)
		if len(ids) != 3 {
			t.Fatalf("log holds %d invites, want 3", len(ids))
		}
		for _, id := range ids {
			if !strings.Contains(stdout, id) {
				t.Errorf("human output does not name minted invite %s:\n%s", id, stdout)
			}
		}
		if n := strings.Count(stdout, "invite secret"); n != 3 {
			t.Errorf("human output shows %d secrets, want 3:\n%s", n, stdout)
		}
		if !strings.Contains(stdout, "3 invites minted") {
			t.Errorf("human output does not say how many were minted:\n%s", stdout)
		}
		_ = busID
	})

	t.Run("a bad -count is a usage error and touches nothing", func(t *testing.T) {
		for _, bad := range []string{"0", "-1", strconv.Itoa(maxInviteMintCount + 1), "many", ""} {
			dir, _, _ := initDataDir(t)
			code, stdout, stderr := runMint(t, "-data-dir", dir, "-bus-address", "https://127.0.0.1:8443", "-count", bad, "-json")
			if code != exitInviteUsage {
				t.Errorf("-count %q: exit = %d, want %d (usage)\nstdout: %s\nstderr: %s", bad, code, exitInviteUsage, stdout, stderr)
			}
			if _, err := os.Stat(filepath.Join(dir, "bus.lock")); err == nil {
				t.Errorf("-count %q: a refused count took the dirlock; the refusal must come before the lock", bad)
			}
			if ids := walInviteIDs(t, dir); len(ids) != 0 {
				t.Errorf("-count %q: a refused count wrote %d invites", bad, len(ids))
			}
		}
	})

	t.Run("the maximum count is accepted, not clamped", func(t *testing.T) {
		if testing.Short() {
			t.Skip("mints maxInviteMintCount invites")
		}
		dir, _, _ := initDataDir(t)
		code, stdout, stderr := runMint(t, "-data-dir", dir, "-bus-address", "https://127.0.0.1:8443",
			"-count", strconv.Itoa(maxInviteMintCount), "-ttl", "1m", "-json")
		if code != exitInviteOK {
			t.Fatalf("exit = %d, want 0\nstderr: %s", code, stderr)
		}
		if got := strings.Count(stdout, "\n"); got != maxInviteMintCount {
			t.Errorf("got %d lines, want %d", got, maxInviteMintCount)
		}
	})

	t.Run("the maximum is within the invite table's capacity", func(t *testing.T) {
		if maxInviteMintCount > invite.MaxInvites {
			t.Errorf("maxInviteMintCount %d exceeds invite.MaxInvites %d: a -count that can never succeed would be accepted", maxInviteMintCount, invite.MaxInvites)
		}
	})
}

// faultLog wraps the store's durable log and injects a failure on the failAt-th
// write (1-based). afterWrite chooses WHERE: false fails before the record
// reaches the log (nothing written); true lets the record become durable and
// then reports failure — the ambiguous case where an invite exists on disk that
// the command must NOT report.
type faultLog struct {
	inner      invite.DurableLog
	failAt     int
	afterWrite bool
	n          int
}

var errInjected = errors.New("injected write fault")

func (f *faultLog) Write(e wal.Entry) (wal.Committed, error) {
	f.n++
	if f.n != f.failAt {
		return f.inner.Write(e)
	}
	if f.afterWrite {
		if _, err := f.inner.Write(e); err != nil {
			return wal.Committed{}, err
		}
	}
	return wal.Committed{}, errInjected
}

func withFault(t *testing.T, failAt int, afterWrite bool) {
	t.Helper()
	inviteMintDurableWrap = func(d invite.DurableLog) invite.DurableLog {
		return &faultLog{inner: d, failAt: failAt, afterWrite: afterWrite}
	}
	t.Cleanup(func() { inviteMintDurableWrap = nil })
}

// TestInviteMintCountFaults is the PARTIAL-FAILURE half of INVMINT-6. It is NOT
// parallel: it sets a package-level seam. See the file comment.
func TestInviteMintCountFaults(t *testing.T) {
	for _, tc := range []struct {
		name       string
		afterWrite bool
	}{
		{"the third write fails before reaching the log", false},
		{"the third record lands but its write reports failure", true},
	} {
		t.Run(tc.name+" (-json)", func(t *testing.T) {
			dir, busID, _ := initDataDir(t)
			withFault(t, 3, tc.afterWrite)
			code, stdout, stderr := runMint(t, "-data-dir", dir, "-bus-address", "https://127.0.0.1:8443", "-count", "5", "-json")
			if code != exitInvitePartial {
				t.Fatalf("exit = %d, want %d (partial)\nstdout: %s\nstderr: %s", code, exitInvitePartial, stdout, stderr)
			}
			lines := countJSONLines(t, stdout)
			if len(lines) != 3 {
				t.Fatalf("got %d lines, want 2 invites + 1 error object:\n%s", len(lines), stdout)
			}
			var blobs []inviteBlob
			for _, l := range lines[:2] {
				blobs = append(blobs, decodeBlobLine(t, l))
			}
			last := lines[2]
			if last["ok"] != false {
				t.Errorf(`the final line must be the failure object with "ok": false: %v`, last)
			}
			if last["exit_code"] != float64(exitInvitePartial) || last["requested"] != float64(5) || last["minted"] != float64(2) {
				t.Errorf("failure object must carry exit_code=%d requested=5 minted=2: %v", exitInvitePartial, last)
			}
			if !strings.Contains(fmt.Sprint(last["error"]), errInjected.Error()) {
				t.Errorf("failure object does not name the cause: %v", last["error"])
			}

			// ON DISK: every reported invite is durable and redeemable...
			assertReportedAreDurableAndRedeemable(t, dir, busID, blobs)
			// ...and the log holds exactly the reported ones, plus — only in the
			// after-write case — the one orphan whose secret was discarded.
			onDisk := walInviteIDs(t, dir)
			wantOnDisk := 2
			if tc.afterWrite {
				wantOnDisk = 3
			}
			if len(onDisk) != wantOnDisk {
				t.Fatalf("log holds %d invites, want %d: %v", len(onDisk), wantOnDisk, onDisk)
			}
			reported := map[string]bool{blobs[0].InviteID: true, blobs[1].InviteID: true}
			for _, id := range onDisk {
				if reported[id] {
					continue
				}
				// The orphan: it must be NAMED (so it can be revoked) and must
				// not appear as a reported blob.
				if !strings.Contains(fmt.Sprint(last["error"]), id) {
					t.Errorf("orphan invite %s is on disk but the failure object does not name it: %v", id, last["error"])
				}
			}
		})
	}

	t.Run("human mode: invites printed on stdout, the partial count and ids on stderr", func(t *testing.T) {
		dir, _, _ := initDataDir(t)
		withFault(t, 3, false)
		code, stdout, stderr := runMint(t, "-data-dir", dir, "-bus-address", "https://127.0.0.1:8443", "-count", "5")
		if code != exitInvitePartial {
			t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitInvitePartial, stdout, stderr)
		}
		ids := walInviteIDs(t, dir)
		if len(ids) != 2 {
			t.Fatalf("log holds %d invites, want 2", len(ids))
		}
		for _, id := range ids {
			if !strings.Contains(stdout, id) || !strings.Contains(stderr, id) {
				t.Errorf("durable invite %s must appear on stdout (with its secret) and be named on stderr\nstdout: %s\nstderr: %s", id, stdout, stderr)
			}
		}
		if !strings.Contains(stderr, "2 of 5") {
			t.Errorf("stderr does not state how many of the requested invites exist:\n%s", stderr)
		}
	})

	t.Run("a failure on the FIRST invite is exit 1 with the unchanged failure shape", func(t *testing.T) {
		for _, count := range []string{"1", "4"} {
			dir, _, _ := initDataDir(t)
			withFault(t, 1, false)
			code, stdout, stderr := runMint(t, "-data-dir", dir, "-bus-address", "https://127.0.0.1:8443", "-count", count, "-json")
			if code != exitInviteFailed {
				t.Fatalf("-count %s: exit = %d, want %d\nstdout: %s\nstderr: %s", count, code, exitInviteFailed, stdout, stderr)
			}
			lines := countJSONLines(t, stdout)
			if len(lines) != 1 {
				t.Fatalf("-count %s: got %d lines, want one failure object:\n%s", count, len(lines), stdout)
			}
			keys := make([]string, 0, len(lines[0]))
			for k := range lines[0] {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			if want := []string{"error", "exit_code", "ok"}; !reflect.DeepEqual(keys, want) {
				t.Errorf("-count %s: exit-1 failure object keys = %v, want %v (unchanged shape)", count, keys, want)
			}
			if ids := walInviteIDs(t, dir); len(ids) != 0 {
				t.Errorf("-count %s: log holds %v after a first-write failure", count, ids)
			}
		}
	})
}
