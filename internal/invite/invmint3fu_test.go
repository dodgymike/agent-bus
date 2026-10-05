package invite_test

// Three INVMINT invite-store follow-ups, tested together because they share the
// replay path:
//
//   - INVMINT-3-FU-TERMINAL-RESTART: an online-minted invite's revocation and
//     redemption survive a restart, and a terminal record that does not repeat
//     the mint attribution still CLOSES the invite on replay (before the fix it
//     was refused and the invite came back OPEN — fail-open).
//   - INVMINT-3-FU-RETRY-BEFORE-VALIDATE: a keyed online mint answers a
//     legitimate retry from the idempotency index BEFORE the TTL and label
//     limits are checked, so a retry of a request that was valid when it was
//     made returns the original invite even after the limits were lowered.
//   - task fa75953c-59aa-4825-8ecf-ce34825eb335: Apply counts what it discards (Store.Discards) and reports it
//     at Attach, and an undecodable record that names an invite makes an OPEN
//     invite UNKNOWN and keeps a later readable OPEN record from re-opening it.

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/invite"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// openStoreWith is openStore with options: a FRESH store wired as the log's
// Applier over dir, so the whole committed history is replayed into it.
func openStoreWith(t *testing.T, dir string, mutate func(*invite.StoreOptions)) (*invite.Store, *wal.Log) {
	t.Helper()
	d := &lateLog{}
	o := invite.StoreOptions{BusID: testBusID, Durable: d}
	if mutate != nil {
		mutate(&o)
	}
	st, err := invite.NewStore(o)
	if err != nil {
		t.Fatalf("invite.NewStore: %v", err)
	}
	lg, err := wal.Open(wal.LogOptions{Dir: dir, Applier: st})
	if err != nil {
		t.Fatalf("wal.Open(%s): %v", dir, err)
	}
	d.l = lg
	return st, lg
}

// ---------------------------------------------------------------------------
// INVMINT-3-FU-TERMINAL-RESTART
// ---------------------------------------------------------------------------

func TestInviteMintRouteTerminalSurvivesRestart(t *testing.T) {
	t.Run("revoke and redeem of online-minted invites survive a restart", func(t *testing.T) {
		dir := t.TempDir()
		st, lg := openStore(t, dir, nil)
		a, err := st.MintOnline(onlineReq(mintOpA, "k-term-a", "to revoke", 3600), 0)
		if err != nil {
			t.Fatalf("MintOnline(a): %v", err)
		}
		b, err := st.MintOnline(onlineReq(mintOpB, "k-term-b", "to redeem", 3600), 0)
		if err != nil {
			t.Fatalf("MintOnline(b): %v", err)
		}
		if _, _, err := st.RevokeOnline(a.ID, "leaked"); err != nil {
			t.Fatalf("RevokeOnline(a): %v", err)
		}
		redeemed := mustRedeem(t, st, redeemReq(b, testKey, "payload"))
		if err := lg.Close(); err != nil {
			t.Fatalf("closing the log: %v", err)
		}

		// The terminal records ON DISK carry the mint attribution: that is what
		// keeps them acceptable to upsertLocked's attribution check on replay.
		recs := inviteRecordsIn(t, replayCommitted(t, dir))
		if len(recs) != 4 {
			t.Fatalf("the log holds %d invite records, want 4 (two mints, a revocation, a redemption)", len(recs))
		}
		for _, r := range recs[2:] {
			want := a
			if r.ID == b.ID {
				want = b
			}
			if r.MintedBy != want.MintedBy || r.MintKey != want.MintKey || r.MintPayload != want.MintPayload {
				t.Fatalf("the durable %s record for %s does not carry the mint attribution: minted_by %q", r.State, r.ID, r.MintedBy)
			}
		}

		st2, lg2 := openStore(t, dir, nil)
		defer func() { _ = lg2.Close() }()
		if d := st2.Discards(); d.Total() != 0 {
			t.Fatalf("replay discarded %+v, want nothing", d)
		}
		ra := mustLookup(t, st2, a.ID, "after restart")
		if ra.State != invite.StateRevoked || ra.RevokedReason != "leaked" || ra.MintedBy != mintOpA {
			t.Fatalf("after restart invite a is %s (reason %q, minted_by %q), want revoked/leaked/%s", ra.State, ra.RevokedReason, ra.MintedBy, mintOpA)
		}
		rb := mustLookup(t, st2, b.ID, "after restart")
		assertRecordEqual(t, "recovered redemption", rb, redeemed)

		if _, err := st2.Begin(redeemReq(a, testKey, "payload")); !errors.Is(err, invite.ErrRevoked) {
			t.Fatalf("Begin on the revoked online invite after restart: %v, want ErrRevoked", err)
		}
		if _, err := st2.Begin(redeemReq(b, testOtherKey, "payload")); !errors.Is(err, invite.ErrAlreadyRedeemed) {
			t.Fatalf("Begin with a different key on the redeemed online invite after restart: %v, want ErrAlreadyRedeemed", err)
		}
		again, err := st2.Redeem(redeemReq(b, testKey, "payload"), standardResult())
		if err != nil {
			t.Fatalf("redemption retry after restart: %v, want the original", err)
		}
		assertRecordEqual(t, "redemption retry after restart", again, redeemed)

		// The mint idempotency index still answers both keys, with the terminal
		// records, and nothing new is written.
		ma, err := st2.MintOnline(onlineReq(mintOpA, "k-term-a", "to revoke", 3600), 0)
		if err != nil || !ma.Replayed || ma.ID != a.ID || ma.State != invite.StateRevoked {
			t.Fatalf("mint retry for a after restart = (%s replayed=%v state=%s, %v), want the original, revoked", ma.ID, ma.Replayed, ma.State, err)
		}
		if n := len(replayCommitted(t, dir)); n != 4 {
			t.Fatalf("after the retries the log holds %d entries, want still 4", n)
		}
	})

	// A terminal record that does not repeat the mint attribution must still
	// CLOSE the invite. Before the fix upsertLocked refused it and the invite
	// stayed OPEN and redeemable after the restart.
	f := newReplayFixture("inv-tttttttttttttttt")
	minted := f.open
	minted.MintedBy = mintOpA
	minted.MintKey = invite.MintKeyDigest(mintOpA, "k-scratch")
	minted.MintPayload = invite.MintPayloadDigest("fixture", 86400)
	req := invite.RedeemRequest{InviteID: f.open.ID, Secret: f.secret, Key: testOtherKey, Fingerprint: fingerprintOf("p")}

	cases := []struct {
		name    string
		term    invite.Record
		want    invite.State
		wantErr error
	}{
		{"a revocation with no attribution", f.revoked, invite.StateRevoked, invite.ErrRevoked},
		{"a redemption with no attribution", f.redeemed, invite.StateRedeemed, invite.ErrAlreadyRedeemed},
		{"a revocation with different attribution", func() invite.Record {
			r := f.revoked
			r.MintedBy = mintOpB
			r.MintKey = invite.MintKeyDigest(mintOpB, "k-other")
			r.MintPayload = invite.MintPayloadDigest("x", 1)
			return r
		}(), invite.StateRevoked, invite.ErrRevoked},
	}
	for _, tc := range cases {
		t.Run(tc.name+" still closes an online-minted invite across a restart", func(t *testing.T) {
			dir := t.TempDir()
			_, lg := openStore(t, dir, nil)
			for _, r := range []invite.Record{minted, tc.term} {
				body, err := r.Encode()
				if err != nil {
					t.Fatalf("Encode: %v", err)
				}
				if _, err := lg.Write(wal.Entry{Kind: invite.RecordKind, Body: body}); err != nil {
					t.Fatalf("writing the record: %v", err)
				}
			}
			if err := lg.Close(); err != nil {
				t.Fatalf("closing the log: %v", err)
			}

			var logBuf bytes.Buffer
			st, lg2 := openStoreWith(t, dir, func(o *invite.StoreOptions) {
				o.Logger = logging.New(&logBuf, logging.LevelDebug)
				o.Now = newTestClock().Now
			})
			defer func() { _ = lg2.Close() }()
			got := mustLookup(t, st, f.open.ID, "after restart")
			if got.State != tc.want {
				t.Fatalf("after restart the online-minted invite is %s, want %s: a terminal record was refused and the invite came back open (fail-open)\n--- log ---\n%s", got.State, tc.want, logBuf.String())
			}
			if got.MintedBy != minted.MintedBy || got.MintKey != minted.MintKey || got.MintPayload != minted.MintPayload {
				t.Fatalf("the closed invite lost its mint attribution: minted_by %q", got.MintedBy)
			}
			if _, err := st.Begin(req); !errors.Is(err, tc.wantErr) {
				t.Fatalf("Begin after restart: %v, want %v", err, tc.wantErr)
			}
			// The mint key still points at the invite, with its original payload.
			m, err := st.MintOnline(invite.MintRequest{
				Label: "fixture", TTL: 86400 * time.Second, MintedBy: mintOpA,
				IdempotencyDigest: minted.MintKey, PayloadDigest: minted.MintPayload,
			}, 0)
			if err != nil || !m.Replayed || m.ID != f.open.ID {
				t.Fatalf("mint retry = (%s replayed=%v, %v), want the original invite", m.ID, m.Replayed, err)
			}
			if !strings.Contains(logBuf.String(), "mint attribution") {
				t.Fatalf("closing the invite with a record whose attribution differs was not logged:\n%s", logBuf.String())
			}
		})
	}
}

// ---------------------------------------------------------------------------
// INVMINT-3-FU-RETRY-BEFORE-VALIDATE
// ---------------------------------------------------------------------------

func TestInviteMintRouteRetryBeforeValidate(t *testing.T) {
	dir := t.TempDir()
	const longTTL = int64(40 * 3600)

	// Minted under a configured maximum of 48h.
	st, lg := openStoreWith(t, dir, func(o *invite.StoreOptions) { o.MaxTTL = 48 * time.Hour })
	orig, err := st.MintOnline(onlineReq(mintOpA, "k-before-validate", "long", longTTL), 0)
	if err != nil {
		t.Fatalf("MintOnline under the 48h maximum: %v", err)
	}
	if err := lg.Close(); err != nil {
		t.Fatalf("closing the log: %v", err)
	}

	// Restarted with the maximum LOWERED to 24h.
	st2, lg2 := openStoreWith(t, dir, func(o *invite.StoreOptions) { o.MaxTTL = 24 * time.Hour })
	defer func() { _ = lg2.Close() }()

	// Same key, same payload: the ORIGINAL invite, even though its lifetime is
	// now over the limit (invariant 10: a legitimate retry gets the original).
	again, err := st2.MintOnline(onlineReq(mintOpA, "k-before-validate", "long", longTTL), 0)
	if err != nil {
		t.Fatalf("retry after the maximum was lowered: %v, want the original invite", err)
	}
	if !again.Replayed || again.ID != orig.ID || again.Secret != "" || !again.ExpiresAt.Equal(orig.ExpiresAt) {
		t.Fatalf("retry = (%s replayed=%v secret set=%v), want the original %s replayed with no secret", again.ID, again.Replayed, again.Secret != "", orig.ID)
	}

	// Same key, different payload that is ALSO over the new limit: still the
	// protocol violation, not a validation error.
	if _, err := st2.MintOnline(onlineReq(mintOpA, "k-before-validate", "other", longTTL), 0); !errors.Is(err, invite.ErrKeyReuse) {
		t.Fatalf("key reuse with an over-limit payload: %v, want ErrKeyReuse", err)
	}
	// Same key, different oversized label: ErrKeyReuse as well.
	if _, err := st2.MintOnline(onlineReq(mintOpA, "k-before-validate", strings.Repeat("l", invite.MaxLabelLen+1), 60), 0); !errors.Is(err, invite.ErrKeyReuse) {
		t.Fatalf("key reuse with an oversized label: %v, want ErrKeyReuse", err)
	}

	// A NEW key with the same over-limit lifetime is validated and refused.
	if _, err := st2.MintOnline(onlineReq(mintOpA, "k-fresh", "long", longTTL), 0); !errors.Is(err, invite.ErrInvalidTTL) {
		t.Fatalf("a fresh mint over the lowered maximum: %v, want ErrInvalidTTL", err)
	}
	if _, err := st2.MintOnline(onlineReq(mintOpA, "k-fresh-label", strings.Repeat("l", invite.MaxLabelLen+1), 60), 0); !errors.Is(err, invite.ErrInvalidRecord) {
		t.Fatalf("a fresh mint with an oversized label: %v, want ErrInvalidRecord", err)
	}
	if n := len(replayCommitted(t, dir)); n != 1 {
		t.Fatalf("the log holds %d entries, want 1: a retry or a refusal wrote something", n)
	}

	// The lookup used by the HTTP route before its own validation.
	m, found, err := st2.ReplayMint(invite.MintKeyDigest(mintOpA, "k-before-validate"), invite.MintPayloadDigest("long", longTTL))
	if err != nil || !found || !m.Replayed || m.ID != orig.ID || m.Secret != "" {
		t.Fatalf("ReplayMint(hit) = (%s found=%v replayed=%v, %v), want the original", m.ID, found, m.Replayed, err)
	}
	if _, found, err := st2.ReplayMint(invite.MintKeyDigest(mintOpA, "k-before-validate"), invite.MintPayloadDigest("x", 1)); !found || !errors.Is(err, invite.ErrKeyReuse) {
		t.Fatalf("ReplayMint(reuse) = (found=%v, %v), want found and ErrKeyReuse", found, err)
	}
	if _, found, err := st2.ReplayMint(invite.MintKeyDigest(mintOpA, "k-never"), invite.MintPayloadDigest("x", 1)); found || err != nil {
		t.Fatalf("ReplayMint(miss) = (found=%v, %v), want not found and no error", found, err)
	}
	// Another operator's digest for the same key text is a different key.
	if _, found, _ := st2.ReplayMint(invite.MintKeyDigest(mintOpB, "k-before-validate"), invite.MintPayloadDigest("long", longTTL)); found {
		t.Fatal("ReplayMint found operator A's mint under operator B's key digest")
	}
}

// ---------------------------------------------------------------------------
// task fa75953c-59aa-4825-8ecf-ce34825eb335: counting discards, and an undecodable record closing an invite
// ---------------------------------------------------------------------------

// undecodableBody is a record for id that this binary cannot decode: it carries
// a field a newer binary might add. state is the record's state spelling.
func undecodableBody(id, state string) []byte {
	return []byte(`{"id":"` + id + `","bus":"bus-test","secret_sha256":"` + hexDigest("s") + `","created_at":"2026-08-07T12:00:00Z","expires_at":"2026-08-08T12:00:00Z","state":"` + state + `","revoked_at":"2026-08-07T12:05:00Z","revoked_by":"op:from-a-newer-binary"}`)
}

func applyBody(t *testing.T, st *invite.Store, idx uint64, body []byte) {
	t.Helper()
	if err := st.Apply(wal.Committed{PrepareIndex: idx, CommitIndex: idx + 1, Entry: wal.Entry{Kind: invite.RecordKind, Body: body}}); err != nil {
		t.Fatalf("Apply returned %v, want nil always", err)
	}
}

func applyRecord(t *testing.T, st *invite.Store, idx uint64, r invite.Record) {
	t.Helper()
	if err := st.Apply(committedRecord(t, r, idx, idx+1)); err != nil {
		t.Fatalf("Apply returned %v, want nil always", err)
	}
}

func TestInviteReplayDiscard(t *testing.T) {
	t.Run("every discard is counted by kind", func(t *testing.T) {
		st, _, _ := newFakeStore(t, nil)
		f := newReplayFixture("inv-cccccccccccccccc")
		g := newReplayFixture("inv-dddddddddddddddd")
		applyRecord(t, st, 1, f.open)
		applyBody(t, st, 3, []byte(`not json`))                                            // undecodable, no id
		applyBody(t, st, 5, []byte(`{"id":"../../etc","surprise":1}`))                     // undecodable, id not an invite id
		applyBody(t, st, 7, undecodableBody(g.open.ID, "revoked"))                         // undecodable, names an absent invite
		applyRecord(t, st, 9, f.redeemed)                                                  // valid transition
		applyRecord(t, st, 11, f.open)                                                     // refused: backwards
		applyBody(t, st, 13, undecodableBody(f.open.ID, "revoked"))                        // undecodable, names a REDEEMED invite: no change
		_ = st.Apply(wal.Committed{Entry: wal.Entry{Kind: "message", Body: []byte(`{}`)}}) // a neighbour: not counted

		got := st.Discards()
		want := invite.DiscardCounts{Undecodable: 4, Unattributed: 2, Refused: 1}
		if got != want {
			t.Fatalf("Discards() = %+v, want %+v", got, want)
		}
		if got.Total() != 5 {
			t.Fatalf("Total() = %d, want 5", got.Total())
		}
		if r := mustLookup(t, st, f.open.ID, "redeemed"); r.State != invite.StateRedeemed {
			t.Fatalf("an undecodable record changed a redeemed invite to %s", r.State)
		}
	})

	t.Run("an undecodable later record makes an OPEN invite unknown", func(t *testing.T) {
		var logBuf bytes.Buffer
		st, _, _ := newFakeStore(t, func(o *invite.StoreOptions) { o.Logger = logging.New(&logBuf, logging.LevelDebug) })
		f := newReplayFixture("inv-eeeeeeeeeeeeeeee")
		applyRecord(t, st, 1, f.open)
		applyBody(t, st, 3, undecodableBody(f.open.ID, "revoked"))

		if _, ok := st.Lookup(f.open.ID); ok {
			t.Fatal("the invite is still in the table after a later record for it could not be decoded; it may have been revoked")
		}
		if _, err := st.Begin(invite.RedeemRequest{InviteID: f.open.ID, Secret: f.secret, Key: testKey, Fingerprint: fingerprintOf("p")}); !errors.Is(err, invite.ErrUnknownInvite) {
			t.Fatalf("Begin: %v, want ErrUnknownInvite", err)
		}
		if d := st.Discards(); d.Withdrawn != 1 || d.Undecodable != 1 {
			t.Fatalf("Discards() = %+v, want Undecodable 1, Withdrawn 1", d)
		}
		out := logBuf.String()
		if !strings.Contains(out, "level=error") || !strings.Contains(out, f.open.ID) {
			t.Fatalf("the withdrawal was not logged at ERROR naming the invite:\n%s", out)
		}
	})

	t.Run("a later readable OPEN record cannot re-open it", func(t *testing.T) {
		st, _, _ := newFakeStore(t, nil)
		f := newReplayFixture("inv-ffffffffffffffff")
		applyBody(t, st, 1, undecodableBody(f.open.ID, "revoked"))
		applyRecord(t, st, 3, f.open)
		if _, ok := st.Lookup(f.open.ID); ok {
			t.Fatal("a readable OPEN record re-opened an invite whose earlier record could not be decoded")
		}
		if _, err := st.Begin(invite.RedeemRequest{InviteID: f.open.ID, Secret: f.secret, Key: testKey, Fingerprint: fingerprintOf("p")}); !errors.Is(err, invite.ErrUnknownInvite) {
			t.Fatalf("Begin: %v, want ErrUnknownInvite", err)
		}
		if d := st.Discards(); d.Refused != 1 {
			t.Fatalf("Discards() = %+v, want the OPEN record counted as Refused", d)
		}
		// A readable TERMINAL record for it is still accepted: it closes.
		applyRecord(t, st, 5, f.revoked)
		if r := mustLookup(t, st, f.open.ID, "terminal after quarantine"); r.State != invite.StateRevoked {
			t.Fatalf("state = %s, want revoked", r.State)
		}
	})

	t.Run("Attach reports a non-zero count at ERROR", func(t *testing.T) {
		var logBuf bytes.Buffer
		st, err := invite.NewStore(invite.StoreOptions{BusID: testBusID, Logger: logging.New(&logBuf, logging.LevelDebug)})
		if err != nil {
			t.Fatalf("NewStore: %v", err)
		}
		applyBody(t, st, 1, []byte(`not json`))
		logBuf.Reset()
		if err := st.Attach(&fakeLog{}); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		out := logBuf.String()
		if !strings.Contains(out, "level=error") || !strings.Contains(out, "invite_records_discarded=1") {
			t.Fatalf("Attach did not report the discard count at ERROR:\n%s", out)
		}

		var quiet bytes.Buffer
		st2, _ := invite.NewStore(invite.StoreOptions{BusID: testBusID, Logger: logging.New(&quiet, logging.LevelDebug)})
		if err := st2.Attach(&fakeLog{}); err != nil {
			t.Fatalf("Attach: %v", err)
		}
		if strings.Contains(quiet.String(), "level=error") {
			t.Fatalf("Attach logged an ERROR with nothing discarded:\n%s", quiet.String())
		}
	})

	t.Run("across a real restart", func(t *testing.T) {
		dir := t.TempDir()
		st, lg := openStore(t, dir, nil)
		keep := mustMint(t, st, invite.MintRequest{Label: "kept"})
		lost, err := st.MintOnline(onlineReq(mintOpA, "k-lost", "lost", 3600), 0)
		if err != nil {
			t.Fatalf("MintOnline: %v", err)
		}
		// A revocation written by a newer binary, which this one cannot decode.
		if _, err := lg.Write(wal.Entry{Kind: invite.RecordKind, Body: undecodableBody(lost.ID, "revoked")}); err != nil {
			t.Fatalf("writing the undecodable record: %v", err)
		}
		if err := lg.Close(); err != nil {
			t.Fatalf("closing: %v", err)
		}

		var logBuf bytes.Buffer
		st2, lg2 := openStoreWith(t, dir, func(o *invite.StoreOptions) { o.Logger = logging.New(&logBuf, logging.LevelDebug) })
		defer func() { _ = lg2.Close() }()
		if d := st2.Discards(); d.Undecodable != 1 || d.Withdrawn != 1 || d.Total() != 1 {
			t.Fatalf("after restart Discards() = %+v, want one undecodable record that withdrew one invite", d)
		}
		if _, ok := st2.Lookup(lost.ID); ok {
			t.Fatal("after restart the invite whose revocation could not be decoded is still known (and open)")
		}
		if r := mustLookup(t, st2, keep.ID, "bystander"); r.State != invite.StateOpen {
			t.Fatalf("the bystander invite is %s, want open", r.State)
		}
		// The withdrawn invite's mint key is a TOMBSTONE: a retry is refused
		// with ErrMintWithdrawn, never answered with a second invite (one key,
		// one invite -- invariant 10), and nothing is written.
		if _, found, err := st2.ReplayMint(invite.MintKeyDigest(mintOpA, "k-lost"), invite.MintPayloadDigest("lost", 3600)); !found || !errors.Is(err, invite.ErrMintWithdrawn) {
			t.Fatalf("ReplayMint on the withdrawn invite's key = (found=%v, %v), want found and ErrMintWithdrawn", found, err)
		}
		before := len(replayCommitted(t, dir))
		for _, label := range []string{"lost", "a different payload"} {
			if m, err := st2.MintOnline(onlineReq(mintOpA, "k-lost", label, 3600), 0); !errors.Is(err, invite.ErrMintWithdrawn) {
				t.Fatalf("MintOnline retry (%s) with the withdrawn invite's key = (%s, %v), want ErrMintWithdrawn and no second invite", label, m.ID, err)
			}
		}
		if after := len(replayCommitted(t, dir)); after != before {
			t.Fatalf("a refused retry wrote %d entries", after-before)
		}
		// A new key still mints.
		if _, err := st2.MintOnline(onlineReq(mintOpA, "k-new", "lost", 3600), 0); err != nil {
			t.Fatalf("MintOnline with a new key: %v", err)
		}
	})

	// The withdrawn-invite set is itself bounded at maxInvites (store.go,
	// discardUndecodableLocked). Past that bound a newly withdrawn id is NOT
	// remembered, and Discards().Unremembered counts it: a later OPEN record
	// for THAT id is then accepted, because nothing remembers it was ever
	// withdrawn. An id that WAS remembered keeps refusing an OPEN record, as
	// the sibling test above already covers; this proves the two ids end up
	// in opposite states after the set is full.
	t.Run("past the withdrawn-set bound a newly withdrawn id is not remembered", func(t *testing.T) {
		var logBuf bytes.Buffer
		st, _, _ := newFakeStore(t, func(o *invite.StoreOptions) {
			o.MaxInvites = 1
			o.Logger = logging.New(&logBuf, logging.LevelDebug)
		})
		a := newReplayFixture("inv-wwwwwwwwwwwwwwww")
		b := newReplayFixture("inv-xxxxxxxxxxxxxxxx")

		// a is the FIRST withdrawal: the set has room, so it is remembered.
		applyBody(t, st, 1, undecodableBody(a.open.ID, "revoked"))
		// b is the SECOND, naming a DIFFERENT id: the set (bounded at
		// MaxInvites=1) is already full, so it overflows.
		applyBody(t, st, 3, undecodableBody(b.open.ID, "revoked"))

		got := st.Discards()
		if got.Undecodable != 2 || got.Unremembered != 1 {
			t.Fatalf("Discards() = %+v, want 2 undecodable and 1 unremembered", got)
		}
		if !strings.Contains(logBuf.String(), "withdrawn-invite set is FULL") {
			t.Fatalf("the overflow was not logged:\n%s", logBuf.String())
		}

		// a is remembered: a later OPEN record for it is STILL refused.
		applyRecord(t, st, 5, a.open)
		if _, ok := st.Lookup(a.open.ID); ok {
			t.Fatalf("invite %s was re-opened although its withdrawal is remembered", a.open.ID)
		}

		// b overflowed the set and is NOT remembered: a later OPEN record for
		// it is accepted, because the full set could not hold it.
		applyRecord(t, st, 7, b.open)
		r, ok := st.Lookup(b.open.ID)
		if !ok || r.State != invite.StateOpen {
			t.Fatalf("invite %s (ok=%v state=%v) was not re-opened after its withdrawal overflowed the remembered set", b.open.ID, ok, r.State)
		}
	})
}

// TestInviteReplayDiscardRedeemedRecordAcceptedAfterWithdrawal is the REDEEMED
// sibling of TestInviteReplayDiscard's "a later readable OPEN record cannot
// re-open it" case. That case proves a withdrawn id's later REVOKED record
// still closes it; upsertLocked's withdrawn check excludes only StateOpen, so
// a REDEEMED record for a withdrawn id takes the SAME "insert" branch a
// REVOKED one does (there is no existing table entry to transition from,
// since the withdrawal removed it or it was never applied) and must be
// accepted the same way -- including answering the retry its RedeemKey and
// RedeemFingerprint name.
func TestInviteReplayDiscardRedeemedRecordAcceptedAfterWithdrawal(t *testing.T) {
	st, _, _ := newFakeStore(t, nil)
	f := newReplayFixture("inv-gggggggggggggggg")
	applyBody(t, st, 1, undecodableBody(f.open.ID, "revoked"))
	applyRecord(t, st, 3, f.open)
	if _, ok := st.Lookup(f.open.ID); ok {
		t.Fatal("a readable OPEN record re-opened an invite whose earlier record could not be decoded")
	}

	// A readable REDEEMED record for the same withdrawn id is still accepted.
	applyRecord(t, st, 5, f.redeemed)
	got := mustLookup(t, st, f.open.ID, "redeemed after withdrawal")
	if got.State != invite.StateRedeemed {
		t.Fatalf("state = %s, want redeemed", got.State)
	}

	// And the retry it was minted to answer still replays the original result.
	r, err := st.Begin(invite.RedeemRequest{InviteID: f.open.ID, Secret: f.secret, Key: testKey, Fingerprint: fingerprintOf("payload")})
	if err != nil || r.Outcome() != invite.OutcomeReplay {
		t.Fatalf("Begin against the redeemed-after-withdrawal invite = (%v, %v), want a replay of the original", r, err)
	}
}

// TestInviteMintRouteReplayMintDuringConcurrentMint runs ReplayMint and
// MintOnline against the SAME idempotency key concurrently, under -race.
// ReplayMint is now consulted on two more paths (mint's own retry-before-
// validate check, and the HTTP route's label/TTL fallback,
// INVMINT-3-FU-RETRY-BEFORE-VALIDATE) that run WITHOUT any lock held across
// the call into the store, so a caller reading the idempotency index while
// another mint of the same key is between its key lookup and its durable
// write must never observe a torn record and must never cause a second
// invite to be minted.
func TestInviteMintRouteReplayMintDuringConcurrentMint(t *testing.T) {
	const racers = 16
	st, fl, _ := newFakeStore(t, nil)
	req := onlineReq(mintOpA, "k-replay-race", "x", 60)

	var wg sync.WaitGroup
	var mu sync.Mutex
	ids := map[string]bool{}
	fresh := 0
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, err := st.MintOnline(req, 0)
			if errors.Is(err, invite.ErrMintInFlight) {
				return
			}
			if err != nil {
				t.Errorf("MintOnline: %v", err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ids[m.ID] = true
			if !m.Replayed {
				fresh++
			}
		}()
	}
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, found, err := st.ReplayMint(req.IdempotencyDigest, req.PayloadDigest)
			if err != nil {
				t.Errorf("ReplayMint: %v", err)
				return
			}
			if !found {
				// Legitimate: the mint has not folded in yet, or has not even
				// reached its key lookup.
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ids[m.ID] = true
		}()
	}
	wg.Wait()

	if fresh != 1 {
		t.Fatalf("%d fresh mints among %d concurrent MintOnline callers, want exactly 1", fresh, racers)
	}
	if len(ids) != 1 {
		t.Fatalf("%d distinct invite ids observed across MintOnline and ReplayMint, want 1", len(ids))
	}
	if n := fl.len(); n != 1 {
		t.Fatalf("durable writes = %d, want 1: a concurrent ReplayMint caused a second invite", n)
	}
}
