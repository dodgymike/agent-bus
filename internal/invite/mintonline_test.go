package invite_test

// INVMINT-3: the store half of the online invite-mint route
// (POST /v1/operator/invites/mint). The route itself is tested in
// internal/httpapi/operatorinvites_test.go; these tests pin what the store
// guarantees on its own:
//
//   - same key + same payload returns the ORIGINAL invite, Replayed, with NO
//     secret, and writes nothing (DECISIONS.md 2026-10-04, INVMINT-3);
//   - same key + different payload is ErrKeyReuse and writes nothing;
//   - the key is scoped to the operator;
//   - the open-invite cap refuses with ErrOpenCapacity and never refuses a retry;
//   - concurrent requests with one key mint at most one invite;
//   - the attribution and the idempotency digests are durable and survive a
//     restart (invariant 10), and the record still fits MaxRecordBytes.

import (
	"bytes"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/idem"
	"github.com/dodgymike/agent-bus/internal/invite"
)

const (
	mintOpA = "op:" + testBusID + ".alice-abcdefghijklmnop"
	mintOpB = "op:" + testBusID + ".bob-qrstuvwxyz234567"
)

// onlineReq builds the MintRequest the route would build for this operator,
// key, label and ttl.
func onlineReq(op, key, label string, ttlSeconds int64) invite.MintRequest {
	return invite.MintRequest{
		Label:             label,
		TTL:               time.Duration(ttlSeconds) * time.Second,
		MintedBy:          op,
		IdempotencyDigest: invite.MintKeyDigest(op, key),
		PayloadDigest:     invite.MintPayloadDigest(label, ttlSeconds),
	}
}

func TestInviteMintRouteStoreRetryReturnsOriginal(t *testing.T) {
	t.Parallel()
	st, fl, _ := newFakeStore(t, nil)

	first, err := st.MintOnline(onlineReq(mintOpA, "k-1", "for ci", 3600), 0)
	if err != nil {
		t.Fatalf("MintOnline: %v", err)
	}
	if first.Replayed || first.Secret == "" {
		t.Fatalf("first mint: Replayed=%v secret set=%v, want a fresh invite with its secret", first.Replayed, first.Secret != "")
	}
	if first.MintedBy != mintOpA {
		t.Fatalf("MintedBy = %q, want %q", first.MintedBy, mintOpA)
	}
	if fl.len() != 1 {
		t.Fatalf("durable writes after one mint = %d, want 1", fl.len())
	}

	// Same key, same payload: the ORIGINAL invite, no secret, nothing written.
	again, err := st.MintOnline(onlineReq(mintOpA, "k-1", "for ci", 3600), 0)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	if !again.Replayed {
		t.Fatal("retry: Replayed = false, want true")
	}
	if again.Secret != "" {
		t.Fatal("retry: the secret was returned a second time; only the first response may carry it")
	}
	if again.ID != first.ID || !again.ExpiresAt.Equal(first.ExpiresAt) || !again.CreatedAt.Equal(first.CreatedAt) {
		t.Fatalf("retry returned invite %s expiring %s, want the original %s expiring %s", again.ID, again.ExpiresAt, first.ID, first.ExpiresAt)
	}
	if fl.len() != 1 {
		t.Fatalf("durable writes after a retry = %d, want still 1: the retry minted a second invite", fl.len())
	}

	// Same key, different payload (label, then ttl): ErrKeyReuse, nothing written.
	for _, req := range []invite.MintRequest{
		onlineReq(mintOpA, "k-1", "different label", 3600),
		onlineReq(mintOpA, "k-1", "for ci", 7200),
	} {
		if _, err := st.MintOnline(req, 0); !errors.Is(err, invite.ErrKeyReuse) {
			t.Fatalf("key reuse with a different payload: err = %v, want ErrKeyReuse", err)
		}
	}
	if fl.len() != 1 {
		t.Fatalf("durable writes after key reuse = %d, want still 1", fl.len())
	}

	// The key is scoped to the operator: B's "k-1" is a different key.
	other, err := st.MintOnline(onlineReq(mintOpB, "k-1", "for ci", 3600), 0)
	if err != nil {
		t.Fatalf("operator B, same key text: %v", err)
	}
	if other.Replayed || other.ID == first.ID {
		t.Fatalf("operator B's mint with the same key text replayed operator A's invite; keys must be scoped to the operator")
	}

	// A retry after the invite was revoked still names the original.
	if _, err := st.Revoke(first.ID, "test"); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	afterRevoke, err := st.MintOnline(onlineReq(mintOpA, "k-1", "for ci", 3600), 0)
	if err != nil || !afterRevoke.Replayed || afterRevoke.ID != first.ID || afterRevoke.Secret != "" {
		t.Fatalf("retry after revoke = (%s replayed=%v secret set=%v, %v), want the original invite replayed without a secret", afterRevoke.ID, afterRevoke.Replayed, afterRevoke.Secret != "", err)
	}
	rev := mustLookup(t, st, first.ID, "after revoke")
	if rev.MintedBy != mintOpA || rev.MintKey != invite.MintKeyDigest(mintOpA, "k-1") {
		t.Fatal("the revocation record lost the mint attribution; every record carries the complete post-transition state")
	}
}

func TestInviteMintRouteStoreRequiresAttribution(t *testing.T) {
	t.Parallel()
	st, fl, _ := newFakeStore(t, nil)
	full := onlineReq(mintOpA, "k", "", 0)
	for name, req := range map[string]invite.MintRequest{
		"no operator": {IdempotencyDigest: full.IdempotencyDigest, PayloadDigest: full.PayloadDigest},
		"no key":      {MintedBy: mintOpA, PayloadDigest: full.PayloadDigest},
		"no payload":  {MintedBy: mintOpA, IdempotencyDigest: full.IdempotencyDigest},
	} {
		if _, err := st.MintOnline(req, 0); !errors.Is(err, invite.ErrInvalidRecord) {
			t.Errorf("%s: err = %v, want ErrInvalidRecord", name, err)
		}
	}
	// Plain Mint with a key but no operator is refused by the record check.
	if _, err := st.Mint(invite.MintRequest{IdempotencyDigest: full.IdempotencyDigest, PayloadDigest: full.PayloadDigest}); !errors.Is(err, invite.ErrInvalidRecord) {
		t.Errorf("Mint with digests but no operator: err = %v, want ErrInvalidRecord", err)
	}
	if fl.len() != 0 {
		t.Fatalf("refused mints wrote %d records, want 0", fl.len())
	}
}

func TestInviteMintRouteStoreOpenCap(t *testing.T) {
	t.Parallel()
	st, fl, clk := newFakeStore(t, nil)
	const capN = 4

	// One offline invite that will EXPIRE, so it must stop counting.
	mustMint(t, st, invite.MintRequest{TTL: time.Minute})
	var keyed []invite.Minted
	for i := 0; i < capN-1; i++ {
		m, err := st.MintOnline(onlineReq(mintOpA, "k-cap-"+string(rune('a'+i)), "", 3600), capN)
		if err != nil {
			t.Fatalf("mint %d under the cap: %v", i, err)
		}
		keyed = append(keyed, m)
	}
	// capN open now (1 offline + capN-1 online).
	if _, err := st.MintOnline(onlineReq(mintOpA, "k-cap-over", "", 3600), capN); !errors.Is(err, invite.ErrOpenCapacity) {
		t.Fatalf("mint over the open cap: err = %v, want ErrOpenCapacity", err)
	}
	writes := fl.len()

	// A RETRY at the cap is answered, not refused.
	r, err := st.MintOnline(onlineReq(mintOpA, "k-cap-a", "", 3600), capN)
	if err != nil || !r.Replayed || r.ID != keyed[0].ID {
		t.Fatalf("retry at the cap = (%v, %v), want the original replayed", r.ID, err)
	}
	// The offline path is not subject to the online cap.
	mustMint(t, st, invite.MintRequest{TTL: time.Minute})
	if fl.len() != writes+1 {
		t.Fatalf("writes = %d, want %d", fl.len(), writes+1)
	}

	// Expired invites stop counting: both offline ones expire after a minute.
	clk.Advance(2 * time.Minute)
	if _, err := st.MintOnline(onlineReq(mintOpA, "k-cap-over", "", 3600), capN); err != nil {
		t.Fatalf("mint after two invites expired: %v", err)
	}
}

func TestInviteMintRouteStoreConcurrentSameKey(t *testing.T) {
	t.Parallel()
	st, fl, _ := newFakeStore(t, nil)
	const n = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	ids := map[string]bool{}
	fresh := 0
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, err := st.MintOnline(onlineReq(mintOpA, "k-race", "x", 60), 0)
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
	wg.Wait()
	if fresh != 1 || len(ids) != 1 || fl.len() != 1 {
		t.Fatalf("%d concurrent mints with one key: fresh=%d distinct ids=%d durable writes=%d, want exactly 1 of each", n, fresh, len(ids), fl.len())
	}
}

func TestInviteMintRouteRecordRoundTrip(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	base := invite.Record{
		ID:           "inv-abcdefghijklmnop",
		BusID:        testBusID,
		SecretDigest: invite.HashSecret("s"),
		CreatedAt:    now,
		ExpiresAt:    now.Add(time.Hour),
		State:        invite.StateOpen,
	}

	// Offline record: none of the new keys appear, so an older binary reads it.
	off, err := base.Encode()
	if err != nil {
		t.Fatalf("Encode offline: %v", err)
	}
	for _, k := range []string{"minted_by", "mint_key_sha256", "mint_payload_sha256"} {
		if bytes.Contains(off, []byte(k)) {
			t.Fatalf("an offline-minted record encodes %q; it must stay byte-compatible with older binaries: %s", k, off)
		}
	}

	on := base
	on.MintedBy = mintOpA
	on.MintKey = invite.MintKeyDigest(mintOpA, "k")
	on.MintPayload = invite.MintPayloadDigest("", 0)
	body, err := on.Encode()
	if err != nil {
		t.Fatalf("Encode online: %v", err)
	}
	for _, k := range []string{`"minted_by":"` + mintOpA + `"`, `"mint_key_sha256":"`, `"mint_payload_sha256":"`} {
		if !bytes.Contains(body, []byte(k)) {
			t.Fatalf("online record %s lacks %s", body, k)
		}
	}
	back, err := invite.DecodeRecord(body)
	if err != nil {
		t.Fatalf("DecodeRecord: %v", err)
	}
	assertRecordEqual(t, "online record round trip", back, on)

	// Partial attribution, oversized or non-printable operator ids are refused
	// in both directions.
	bad := map[string]func(r *invite.Record){
		"by only":     func(r *invite.Record) { r.MintKey, r.MintPayload = idem.Fingerprint{}, idem.Fingerprint{} },
		"no payload":  func(r *invite.Record) { r.MintPayload = idem.Fingerprint{} },
		"no key":      func(r *invite.Record) { r.MintKey = idem.Fingerprint{} },
		"no operator": func(r *invite.Record) { r.MintedBy = "" },
		"oversized":   func(r *invite.Record) { r.MintedBy = strings.Repeat("o", invite.MaxMintedByLen+1) },
		"space":       func(r *invite.Record) { r.MintedBy = "op:a b" },
		"control":     func(r *invite.Record) { r.MintedBy = "op:a\nb" },
		"non-ascii":   func(r *invite.Record) { r.MintedBy = "op:é" },
	}
	for name, mutate := range bad {
		r := on
		mutate(&r)
		if _, err := r.Encode(); !errors.Is(err, invite.ErrInvalidRecord) {
			t.Errorf("%s: Encode err = %v, want ErrInvalidRecord", name, err)
		}
	}
	// On the way IN: a record with only minted_by injected.
	injected := bytes.Replace(off, []byte(`"state"`), []byte(`"minted_by":"op:x","state"`), 1)
	if _, err := invite.DecodeRecord(injected); !errors.Is(err, invite.ErrInvalidRecord) {
		t.Errorf("decoding a record with minted_by but no digests: err = %v, want ErrInvalidRecord", err)
	}
}

// TestInviteMintRouteRecordSizeBound asserts the worst-case online-minted,
// redeemed record still fits the derivation in retention.go, leaving the 200 B
// it allots for Go overhead.
func TestInviteMintRouteRecordSizeBound(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 4, 12, 0, 0, 123456789, time.UTC)
	result := []byte(`"` + strings.Repeat("r", idem.MaxResultBytes-2) + `"`)
	r := invite.Record{
		ID:                "inv-" + strings.Repeat("a", 32),
		BusID:             strings.Repeat("b", invite.MaxBusIDLen),
		SecretDigest:      invite.HashSecret("s"),
		Label:             strings.Repeat("l", invite.MaxLabelLen),
		CreatedAt:         now,
		ExpiresAt:         now.Add(time.Hour),
		State:             invite.StateRedeemed,
		RedeemedAt:        now.Add(time.Minute),
		RedeemedBy:        strings.Repeat("a", idem.MaxAgentLen),
		RedeemKey:         strings.Repeat("k", idem.MaxKeyLen),
		RedeemFingerprint: idem.ComputeFingerprint([]byte("p")),
		Result:            result,
		CertFingerprint:   invite.HashSecret("c"),
		MintedBy:          strings.Repeat("o", invite.MaxMintedByLen),
		MintKey:           invite.MintKeyDigest("o", "k"),
		MintPayload:       invite.MintPayloadDigest("l", 1),
	}
	body, err := r.Encode()
	if err != nil {
		t.Fatalf("Encode worst case: %v", err)
	}
	if limit := invite.MaxRecordBytes - 200; len(body) > limit {
		t.Fatalf("worst-case encoded record is %d bytes, over the %d the MaxRecordBytes derivation allows", len(body), limit)
	}
	if invite.MaxInvites != 8192 {
		t.Fatalf("MaxInvites = %d, want 8192: lowering it discards records an older binary accepted", invite.MaxInvites)
	}
}

// TestInviteMintRouteIdempotencySurvivesRestart: the key index is rebuilt from
// the durable records, so a retry after a clean restart is answered with the
// original invite and still writes nothing (invariant 10).
func TestInviteMintRouteIdempotencySurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	st, lg := openStore(t, dir, nil)
	first, err := st.MintOnline(onlineReq(mintOpA, "k-restart", "restart", 600), 0)
	if err != nil {
		t.Fatalf("MintOnline: %v", err)
	}
	if err := lg.Close(); err != nil {
		t.Fatalf("closing the log: %v", err)
	}

	st2, lg2 := openStore(t, dir, nil)
	defer func() { _ = lg2.Close() }()
	rec := mustLookup(t, st2, first.ID, "after restart")
	assertRecordEqual(t, "recovered online-minted record", rec, first.Record)

	again, err := st2.MintOnline(onlineReq(mintOpA, "k-restart", "restart", 600), 0)
	if err != nil || !again.Replayed || again.ID != first.ID || again.Secret != "" {
		t.Fatalf("retry after restart = (%s replayed=%v secret set=%v, %v), want the original invite replayed with no secret", again.ID, again.Replayed, again.Secret != "", err)
	}
	if _, err := st2.MintOnline(onlineReq(mintOpA, "k-restart", "other", 600), 0); !errors.Is(err, invite.ErrKeyReuse) {
		t.Fatalf("key reuse after restart: err = %v, want ErrKeyReuse", err)
	}
	if n := len(replayCommitted(t, dir)); n != 1 {
		t.Fatalf("the log holds %d committed entries after the retries, want 1", n)
	}
	raw, err := readWAL(dir)
	if err != nil {
		t.Fatalf("reading the log: %v", err)
	}
	if bytes.Contains(raw, []byte(first.Secret)) {
		t.Fatal("the plaintext invite secret is in bus.wal")
	}
	if bytes.Contains(raw, []byte("k-restart")) {
		t.Fatal("the plaintext idempotency key is in bus.wal; only its digest is stored")
	}
}
