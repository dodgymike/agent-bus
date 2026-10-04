package invite_test

// INVMINT-5: the store half of the online invite LIST and REVOKE routes
// (GET /v1/operator/invites, POST /v1/operator/invites/revoke). The routes are
// tested in internal/httpapi/operatorinvitesadmin_test.go.
//
// Every test here is named TestInviteAdminRevokeAndList* (the task's proof
// pattern).

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/invite"
)

// TestInviteAdminRevokeAndListOrderAndDeepCopy: List is sorted by
// (CreatedAt, ID) and every element is a copy the caller may mutate.
func TestInviteAdminRevokeAndListOrderAndDeepCopy(t *testing.T) {
	t.Parallel()
	st, _, clk := newFakeStore(t, nil)

	if got := st.List(); len(got) != 0 {
		t.Fatalf("List on an empty store = %d records, want 0", len(got))
	}

	// Two invites at the SAME instant (the ID breaks the tie), then two later.
	a := mustMint(t, st, invite.MintRequest{Label: "a"})
	b := mustMint(t, st, invite.MintRequest{Label: "b"})
	clk.Advance(time.Second)
	c := mustMint(t, st, invite.MintRequest{Label: "c"})
	clk.Advance(time.Second)
	d := mustMint(t, st, invite.MintRequest{Label: "d"})
	// Redeem c so the list carries a Result slice to prove the deep copy on.
	mustRedeem(t, st, redeemReq(c, testKey, "payload"))

	first, second := a.ID, b.ID
	if second < first {
		first, second = second, first
	}
	want := []string{first, second, c.ID, d.ID}

	got := st.List()
	if len(got) != len(want) {
		t.Fatalf("List = %d records, want %d", len(got), len(want))
	}
	for i, r := range got {
		if r.ID != want[i] {
			t.Fatalf("List[%d] = %s, want %s (order is CreatedAt, then ID)", i, r.ID, want[i])
		}
	}

	// Mutate everything mutable in the returned copies.
	var redeemed *invite.Record
	for i := range got {
		if got[i].ID == c.ID {
			redeemed = &got[i]
		}
	}
	if redeemed == nil || len(redeemed.Result) == 0 {
		t.Fatal("the redeemed record in the list carries no Result; the deep-copy check below would check nothing")
	}
	orig := append([]byte(nil), redeemed.Result...)
	for i := range redeemed.Result {
		redeemed.Result[i] = 'X'
	}
	got[0].Label = "mutated"

	if r := mustLookup(t, st, c.ID, "after mutating a listed copy"); !bytes.Equal(r.Result, orig) {
		t.Fatalf("mutating a listed record's Result changed the store: %s, want %s", r.Result, orig)
	}
	again := st.List()
	for _, r := range again {
		if r.Label == "mutated" {
			t.Fatal("mutating a listed record's Label changed the store")
		}
		if r.ID == c.ID && !bytes.Equal(r.Result, orig) {
			t.Fatalf("a second List returned the mutated Result %s", r.Result)
		}
	}
}

// TestInviteAdminRevokeAndListSweepsRetiredRecords: List sweeps first, so an
// invite past its retention window is not listed.
func TestInviteAdminRevokeAndListSweepsRetiredRecords(t *testing.T) {
	t.Parallel()
	st, _, clk := newFakeStore(t, nil)
	mustMint(t, st, invite.MintRequest{TTL: time.Minute})
	if n := len(st.List()); n != 1 {
		t.Fatalf("List = %d, want 1", n)
	}
	clk.Advance(invite.SpentRetention + invite.MaxTTL + time.Hour)
	if n := len(st.List()); n != 0 {
		t.Fatalf("List after the retention window = %d records, want 0", n)
	}
}

// durableBody returns the body of durable entry i under the fake log's lock.
func durableBody(t *testing.T, fl *fakeLog, i int) []byte {
	t.Helper()
	fl.mu.Lock()
	defer fl.mu.Unlock()
	if i >= len(fl.entries) {
		t.Fatalf("durable entry %d requested, but the log holds %d", i, len(fl.entries))
	}
	return append([]byte(nil), fl.entries[i].Body...)
}

// TestInviteAdminRevokeAndListOnlineMintedRevocationIsDurable: an
// online-minted invite revoked online is one durable record carrying the
// reason, the time and the original minted_by, and NO revoked_by key (the
// operator is in the bus log line instead; see
// TestInviteAdminRevokeAndListRevocationRecordAddsNoNewKeys for why).
func TestInviteAdminRevokeAndListOnlineMintedRevocationIsDurable(t *testing.T) {
	t.Parallel()
	st, fl, clk := newFakeStore(t, nil)
	m, err := st.MintOnline(onlineReq(mintOpA, "k-rev", "to revoke", 3600), 0)
	if err != nil {
		t.Fatalf("MintOnline: %v", err)
	}
	clk.Advance(time.Minute)
	revokedAt := clk.Now()

	rec, already, err := st.RevokeOnline(m.ID, "leaked in chat")
	if err != nil {
		t.Fatalf("RevokeOnline: %v", err)
	}
	if already {
		t.Fatal("the first revocation reported alreadyRevoked")
	}
	if rec.State != invite.StateRevoked || rec.RevokedReason != "leaked in chat" || !rec.RevokedAt.Equal(revokedAt) {
		t.Fatalf("revoked record = state %s reason %q at %s; want revoked, reason %q, at %s",
			rec.State, rec.RevokedReason, rec.RevokedAt, "leaked in chat", revokedAt)
	}
	if rec.MintedBy != mintOpA {
		t.Fatalf("the revocation record lost minted_by: %q", rec.MintedBy)
	}
	if fl.len() != 2 {
		t.Fatalf("durable writes = %d, want 2 (mint, revoke)", fl.len())
	}
	durable := fl.records(t)[1]
	if durable.State != invite.StateRevoked || durable.RevokedReason != "leaked in chat" || durable.MintedBy != mintOpA {
		t.Fatalf("the DURABLE revocation record = %s reason %q minted_by %q", durable.State, durable.RevokedReason, durable.MintedBy)
	}
	if body := durableBody(t, fl, 1); bytes.Contains(body, []byte("revoked_by")) {
		t.Fatalf("the encoded revocation contains a revoked_by key; an older binary discards it on replay and the invite re-opens: %s", body)
	}
	if got := mustLookup(t, st, m.ID, "after RevokeOnline"); got.State != invite.StateRevoked {
		t.Fatalf("Lookup after RevokeOnline = %s, want revoked", got.State)
	}
}

// TestInviteAdminRevokeAndListOfflineMintedRevocation: an offline-minted
// invite revoked online gains no online-mint keys and no revoked_by key.
func TestInviteAdminRevokeAndListOfflineMintedRevocation(t *testing.T) {
	t.Parallel()
	st, fl, _ := newFakeStore(t, nil)
	m := mustMint(t, st, invite.MintRequest{Label: "offline"})

	rec, already, err := st.RevokeOnline(m.ID, "no longer needed")
	if err != nil || already {
		t.Fatalf("RevokeOnline = (already=%v, %v), want a fresh revocation", already, err)
	}
	if rec.State != invite.StateRevoked || rec.RevokedReason != "no longer needed" {
		t.Fatalf("record = %s reason %q", rec.State, rec.RevokedReason)
	}
	if fl.len() != 2 {
		t.Fatalf("durable writes = %d, want 2", fl.len())
	}
	body := durableBody(t, fl, 1)
	for _, k := range []string{"revoked_by", "minted_by", "mint_key_sha256", "mint_payload_sha256"} {
		if bytes.Contains(body, []byte(k)) {
			t.Fatalf("the encoded revocation of an offline-minted invite contains %q: %s", k, body)
		}
	}
	// The offline Revoke of an online-minted invite also writes no revoked_by.
	on, err := st.MintOnline(onlineReq(mintOpA, "k-off", "", 60), 0)
	if err != nil {
		t.Fatalf("MintOnline: %v", err)
	}
	r2, err := st.Revoke(on.ID, "offline revoke")
	if err != nil || r2.State != invite.StateRevoked {
		t.Fatalf("offline Revoke of an online-minted invite = (%s, %v), want revoked", r2.State, err)
	}
	if body := durableBody(t, fl, fl.len()-1); bytes.Contains(body, []byte("revoked_by")) {
		t.Fatalf("the offline revocation of an online-minted invite contains revoked_by: %s", body)
	}
}

// TestInviteAdminRevokeAndListRevocationRecordAddsNoNewKeys is a GUARD test
// (rollback safety). Do not delete it or widen allowedKeys without a
// DECISIONS.md entry.
//
// DecodeRecord refuses unknown fields. The binaries that predate INVMINT-5
// (c3fd178, 8b22abc, 2f66e40) decode exactly the keys in allowedKeys. If a
// revocation record carries ANY other key, such a binary DISCARDS that record
// on replay after a rollback, and the earlier OPEN record for the same invite
// stays in force: a revoked invite becomes redeemable again (fail-open). So a
// revocation record (of an offline-minted or an online-minted invite, through
// RevokeOnline or the offline Revoke) may only use keys an INVMINT-3 binary
// already decodes. This is why there is no revoked_by on the record; the
// revoking operator is in the bus log line "online invite revoke".
func TestInviteAdminRevokeAndListRevocationRecordAddsNoNewKeys(t *testing.T) {
	t.Parallel()
	// The recordJSON key set of c3fd178 (internal/invite/record.go).
	allowedKeys := map[string]bool{
		"id": true, "bus": true, "secret_sha256": true, "label": true,
		"created_at": true, "expires_at": true, "state": true,
		"redeemed_at": true, "redeemed_by": true, "redeem_key": true,
		"redeem_fp": true, "result": true, "cert_sha256": true,
		"revoked_at": true, "revoked_reason": true,
		"minted_by": true, "mint_key_sha256": true, "mint_payload_sha256": true,
	}

	st, fl, _ := newFakeStore(t, nil)
	off := mustMint(t, st, invite.MintRequest{Label: "offline"})
	on, err := st.MintOnline(onlineReq(mintOpA, "k-guard", "online", 3600), 0)
	if err != nil {
		t.Fatalf("MintOnline: %v", err)
	}
	offOld := mustMint(t, st, invite.MintRequest{Label: "offline, offline revoke"})

	cases := []struct {
		name   string
		revoke func() (invite.Record, error)
	}{
		{"offline-minted, RevokeOnline", func() (invite.Record, error) {
			r, _, err := st.RevokeOnline(off.ID, "guard offline")
			return r, err
		}},
		{"online-minted, RevokeOnline", func() (invite.Record, error) {
			r, _, err := st.RevokeOnline(on.ID, "guard online")
			return r, err
		}},
		{"offline-minted, offline Revoke", func() (invite.Record, error) {
			return st.Revoke(offOld.ID, "guard offline revoke")
		}},
	}
	for _, c := range cases {
		before := fl.len()
		rec, err := c.revoke()
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if fl.len() != before+1 {
			t.Fatalf("%s: durable writes = %d, want 1", c.name, fl.len()-before)
		}
		durable := durableBody(t, fl, before)
		encoded, err := rec.Encode()
		if err != nil {
			t.Fatalf("%s: Encode of the returned record: %v", c.name, err)
		}
		for _, src := range []struct {
			what string
			body []byte
		}{{"durable entry", durable}, {"Encode()", encoded}} {
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(src.body, &keys); err != nil {
				t.Fatalf("%s: %s is not a JSON object: %v", c.name, src.what, err)
			}
			if string(keys["state"]) != `"revoked"` {
				t.Fatalf("%s: %s has state %s, want \"revoked\"; the key check below would check the wrong record", c.name, src.what, keys["state"])
			}
			for k := range keys {
				if !allowedKeys[k] {
					t.Errorf("%s: the %s of a revocation carries key %q, which an INVMINT-3 binary (c3fd178) refuses; after a rollback it discards this record and the invite re-opens: %s",
						c.name, src.what, k, src.body)
				}
			}
		}
	}
}

// TestInviteAdminRevokeAndListRetryReturnsOriginal: re-revoking returns the
// ORIGINAL revocation, alreadyRevoked=true, and writes nothing (invariant 10).
func TestInviteAdminRevokeAndListRetryReturnsOriginal(t *testing.T) {
	t.Parallel()
	st, fl, clk := newFakeStore(t, nil)
	m, err := st.MintOnline(onlineReq(mintOpA, "k-retry", "", 3600), 0)
	if err != nil {
		t.Fatalf("MintOnline: %v", err)
	}
	first, already, err := st.RevokeOnline(m.ID, "first reason")
	if err != nil || already {
		t.Fatalf("first RevokeOnline = (already=%v, %v)", already, err)
	}
	writes := fl.len()
	clk.Advance(time.Hour)

	for _, reason := range []string{"first reason", "a different reason"} {
		again, already, err := st.RevokeOnline(m.ID, reason)
		if err != nil {
			t.Fatalf("re-revoke (%q): %v", reason, err)
		}
		if !already {
			t.Fatalf("re-revoke (%q): alreadyRevoked = false, want true", reason)
		}
		if again.RevokedReason != "first reason" || !again.RevokedAt.Equal(first.RevokedAt) {
			t.Fatalf("re-revoke (%q) returned reason %q at %s; want the ORIGINAL %q at %s",
				reason, again.RevokedReason, again.RevokedAt, "first reason", first.RevokedAt)
		}
	}
	if fl.len() != writes {
		t.Fatalf("durable writes after re-revokes = %d, want still %d: a retry was re-applied", fl.len(), writes)
	}
	// The offline path also treats a revoked invite as done and writes nothing.
	if r, err := st.Revoke(m.ID, "offline again"); err != nil || r.RevokedReason != "first reason" {
		t.Fatalf("offline Revoke of a revoked invite = (%q, %v)", r.RevokedReason, err)
	}
	if fl.len() != writes {
		t.Fatalf("durable writes = %d, want %d", fl.len(), writes)
	}
}

// TestInviteAdminRevokeAndListRefusals: redeemed, unknown, malformed id, empty
// and oversized reason; each writes nothing and changes nothing.
func TestInviteAdminRevokeAndListRefusals(t *testing.T) {
	t.Parallel()
	st, fl, _ := newFakeStore(t, nil)
	red := mustMint(t, st, invite.MintRequest{})
	mustRedeem(t, st, redeemReq(red, testKey, "payload"))
	open := mustMint(t, st, invite.MintRequest{})
	writes := fl.len()

	// Redeemed: E5 refusal, nothing written, state unchanged.
	if _, already, err := st.RevokeOnline(red.ID, "too late"); !errors.Is(err, invite.ErrAlreadyRedeemed) || already {
		t.Fatalf("revoking a redeemed invite = (already=%v, %v), want ErrAlreadyRedeemed", already, err)
	}
	if r := mustLookup(t, st, red.ID, "after refused revoke"); r.State != invite.StateRedeemed || r.RevokedReason != "" {
		t.Fatalf("after a refused revoke the redeemed invite is %s (reason %q), want unchanged", r.State, r.RevokedReason)
	}

	// Unknown id (well-formed).
	if _, _, err := st.RevokeOnline("inv-zzzzzzzzzzzzzzzz", "x"); !errors.Is(err, invite.ErrUnknownInvite) {
		t.Fatalf("revoking an unknown invite: err = %v, want ErrUnknownInvite", err)
	}
	// Malformed id.
	if _, _, err := st.RevokeOnline("not-an-invite", "x"); err == nil || errors.Is(err, invite.ErrUnknownInvite) {
		t.Fatalf("revoking a malformed id: err = %v, want an id validation error", err)
	}
	// Empty reason.
	if _, _, err := st.RevokeOnline(open.ID, ""); !errors.Is(err, invite.ErrReasonRequired) {
		t.Fatalf("empty reason: err = %v, want ErrReasonRequired", err)
	}
	// Oversized reason.
	if _, _, err := st.RevokeOnline(open.ID, strings.Repeat("r", invite.MaxReasonLen+1)); !errors.Is(err, invite.ErrInvalidRecord) {
		t.Fatalf("oversized reason: err = %v, want ErrInvalidRecord", err)
	}

	if fl.len() != writes {
		t.Fatalf("refused revocations wrote %d records, want 0", fl.len()-writes)
	}
	if r := mustLookup(t, st, open.ID, "after refusals"); r.State != invite.StateOpen {
		t.Fatalf("after refused revocations the open invite is %s, want open", r.State)
	}
}

// TestInviteAdminRevokeAndListBusyWhileRedemptionInFlight: a held redemption
// reservation refuses the revoke with ErrRedemptionInFlight; after Abort the
// revoke goes through.
func TestInviteAdminRevokeAndListBusyWhileRedemptionInFlight(t *testing.T) {
	t.Parallel()
	st, fl, _ := newFakeStore(t, nil)
	m := mustMint(t, st, invite.MintRequest{})
	r, err := st.Begin(redeemReq(m, testKey, "payload"))
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	writes := fl.len()
	if _, _, err := st.RevokeOnline(m.ID, "busy"); !errors.Is(err, invite.ErrRedemptionInFlight) {
		t.Fatalf("revoke during a redemption: err = %v, want ErrRedemptionInFlight", err)
	}
	if fl.len() != writes {
		t.Fatal("the refused revoke wrote a record")
	}
	r.Abort()
	if _, already, err := st.RevokeOnline(m.ID, "now"); err != nil || already {
		t.Fatalf("revoke after Abort = (already=%v, %v), want a fresh revocation", already, err)
	}
}

// TestInviteAdminRevokeAndListFailedWriteLeavesInviteOpen: nothing is
// acknowledged before it is durable (invariant 4). A failed write returns an
// error, leaves the invite open, and releases the hold.
func TestInviteAdminRevokeAndListFailedWriteLeavesInviteOpen(t *testing.T) {
	t.Parallel()
	st, fl, _ := newFakeStore(t, nil)
	m, err := st.MintOnline(onlineReq(mintOpA, "k-fail", "", 3600), 0)
	if err != nil {
		t.Fatalf("MintOnline: %v", err)
	}
	fl.failWith(errors.New("injected fsync failure"))
	rec, already, err := st.RevokeOnline(m.ID, "will fail")
	if err == nil {
		t.Fatalf("RevokeOnline over a failing durable log succeeded (record %s); nothing may be acknowledged before it is durable", rec.State)
	}
	if already || rec.State == invite.StateRevoked {
		t.Fatalf("failed RevokeOnline returned already=%v state=%s", already, rec.State)
	}
	if got := mustLookup(t, st, m.ID, "after a failed revoke"); got.State != invite.StateOpen || got.RevokedReason != "" {
		t.Fatalf("after a failed durable write the invite is %s (reason %q), want open", got.State, got.RevokedReason)
	}
	fl.failWith(nil)
	if _, already, err := st.RevokeOnline(m.ID, "after recovery"); err != nil || already {
		t.Fatalf("revoke after the log recovered = (already=%v, %v), want a fresh revocation", already, err)
	}
}

// TestInviteAdminRevokeAndListNotDurableRefused: a store with no durable log
// refuses an online revocation.
func TestInviteAdminRevokeAndListNotDurableRefused(t *testing.T) {
	t.Parallel()
	st, err := invite.NewStore(invite.StoreOptions{BusID: testBusID})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	if _, _, err := st.RevokeOnline("inv-aaaaaaaaaaaaaaaa", "x"); !errors.Is(err, invite.ErrNotDurable) {
		t.Fatalf("RevokeOnline without a durable log: err = %v, want ErrNotDurable", err)
	}
}

// TestInviteAdminRevokeAndListDecodeRecordRefusesRevokedBy: a record carrying
// a revoked_by key is refused like any unknown field. This is the decoder
// behaviour that makes a new key on a revocation record fail open on rollback
// (TestInviteAdminRevokeAndListRevocationRecordAddsNoNewKeys); the base
// fixture without the key is the control.
func TestInviteAdminRevokeAndListDecodeRecordRefusesRevokedBy(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"open", "redeemed", "revoked"} {
		if _, err := invite.DecodeRecord(renderRecordJSON(t, state, nil)); err != nil {
			t.Fatalf("control: the %s base fixture does not decode: %v", state, err)
		}
		b := renderRecordJSON(t, state, map[string]interface{}{"revoked_by": mintOpA})
		_, err := invite.DecodeRecord(b)
		if !errors.Is(err, invite.ErrInvalidRecord) {
			t.Errorf("DecodeRecord of a %s record with revoked_by: err = %v, want ErrInvalidRecord", state, err)
			continue
		}
		if !strings.Contains(err.Error(), "revoked_by") {
			t.Errorf("DecodeRecord of a %s record with revoked_by failed for another reason: %v", state, err)
		}
	}
}

// TestInviteAdminRevokeAndListSurvivesRestart (invariants 4 and 5): an online
// revocation is on stable storage and a fresh store rebuilt from the real WAL
// has the invite revoked, with its reason. An offline-minted invite revoked
// online is also still revoked. No durable record carries revoked_by.
func TestInviteAdminRevokeAndListSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	st, lg := openStore(t, dir, nil)
	on, err := st.MintOnline(onlineReq(mintOpA, "k-restart-rev", "online", 3600), 0)
	if err != nil {
		t.Fatalf("MintOnline: %v", err)
	}
	off := mustMint(t, st, invite.MintRequest{Label: "offline"})
	open := mustMint(t, st, invite.MintRequest{Label: "stays open"})

	revOn, _, err := st.RevokeOnline(on.ID, "leaked")
	if err != nil {
		t.Fatalf("RevokeOnline(online-minted): %v", err)
	}
	revOff, _, err := st.RevokeOnline(off.ID, "unused")
	if err != nil {
		t.Fatalf("RevokeOnline(offline-minted): %v", err)
	}
	if err := lg.Close(); err != nil {
		t.Fatalf("closing the log: %v", err)
	}

	st2, lg2 := openStore(t, dir, nil)
	defer func() { _ = lg2.Close() }()

	got := mustLookup(t, st2, on.ID, "online-minted after restart")
	if got.State != invite.StateRevoked || got.RevokedReason != "leaked" || got.MintedBy != mintOpA {
		t.Fatalf("online-minted invite after restart = %s reason %q minted_by %q; want revoked, %q, minted by %q",
			got.State, got.RevokedReason, got.MintedBy, "leaked", mintOpA)
	}
	assertRecordEqual(t, "online-minted revocation after restart", got, revOn)

	gotOff := mustLookup(t, st2, off.ID, "offline-minted after restart")
	if gotOff.State != invite.StateRevoked || gotOff.RevokedReason != "unused" {
		t.Fatalf("offline-minted invite after restart = %s reason %q; want revoked, %q",
			gotOff.State, gotOff.RevokedReason, "unused")
	}
	assertRecordEqual(t, "offline-minted revocation after restart", gotOff, revOff)

	if r := mustLookup(t, st2, open.ID, "open after restart"); r.State != invite.StateOpen {
		t.Fatalf("the untouched invite is %s after restart, want open", r.State)
	}

	// A retry after the restart is the original, and writes nothing.
	before := len(replayCommitted(t, dir))
	again, already, err := st2.RevokeOnline(on.ID, "different")
	if err != nil || !already || again.RevokedReason != "leaked" {
		t.Fatalf("re-revoke after restart = (%q, already=%v, %v), want the original", again.RevokedReason, already, err)
	}
	if after := len(replayCommitted(t, dir)); after != before {
		t.Fatalf("a re-revoke after restart wrote %d entries, want 0", after-before)
	}

	// The listing after restart has all three, in creation order.
	list := st2.List()
	if len(list) != 3 {
		t.Fatalf("List after restart = %d records, want 3", len(list))
	}

	// No durable record carries revoked_by; the control proves the log was read.
	raw, err := readWAL(dir)
	if err != nil {
		t.Fatalf("reading the log: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"revoked_reason"`)) {
		t.Fatal("control: the log holds no revoked_reason key, so the revoked_by check below reads nothing")
	}
	if n := bytes.Count(raw, []byte(`revoked_by`)); n != 0 {
		t.Fatalf("the log holds %d revoked_by keys, want 0: an older binary discards such a revocation on replay and re-opens the invite", n)
	}
}
