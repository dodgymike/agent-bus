package client

// PLUGIN-60-FU-INBOX-BUDGET: the sender-key check's bundle-fetch budget
// (keyCheckMaxFetches fetches, keyCheckBudget total, at most half of the
// caller's remaining deadline) covers one whole Client.Inbox call, not each
// Read page it makes. Before the fix every page started a fresh budget, so a
// slow /v1/keys/bundle route could spend most of a 3s hook deadline across
// pages that held only quarantined messages.

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestInboxKeyCheckBudgetSharedAcrossPages pages Inbox through
// inboxBudgetPages pages, each holding two messages from two new unknown
// senders (so each page is quarantine-only and Inbox keeps reading), against
// a bundle route that takes inboxBudgetSlow per request. The caller has a 3s
// deadline, as the UserPromptSubmit hook does.
//
// One budget for the whole call means: at most keyCheckMaxFetches bundle
// requests in total, and the bundle requests end within half of the 3s
// deadline. Per-page budgets made more than keyCheckMaxFetches requests and
// let the checks run on towards the deadline.
//
// The time assertions measure the bundle route's own activity window (from
// the first request to the end of the last one) against the half-deadline
// plus a fixed margin. Load slows the stub's page reads, which only shrinks
// the share of the budget the fetches can use; it cannot widen the window.
// Every quarantine notice must still be reported: running out of budget never
// blocks quarantine metadata.
func TestInboxKeyCheckBudgetSharedAcrossPages(t *testing.T) {
	const (
		inboxBudgetPages = 8
		perPage          = 2
		inboxBudgetSlow  = 400 * time.Millisecond
		deadline         = 3 * time.Second
	)
	busPub, _ := kbKey(t)

	pages := make([][]Message, inboxBudgetPages)
	seq := uint64(1)
	for p := range pages {
		for i := 0; i < perPage; i++ {
			pages[p] = append(pages[p], stubMessage(seq, fmt.Sprintf("bus-x.new-%d", seq), "held"))
			seq++
		}
	}
	total := inboxBudgetPages * perPage

	var (
		bundleCalls int64
		firstFetch  int64 // unix nanos of the first bundle request
		lastEnd     int64 // unix nanos at which the latest bundle request ended
	)
	b := newStubBus(t, kcReader, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case routeKeyBundle:
			atomic.AddInt64(&bundleCalls, 1)
			atomic.CompareAndSwapInt64(&firstFetch, 0, time.Now().UnixNano())
			select {
			case <-time.After(inboxBudgetSlow):
			case <-r.Context().Done():
			}
			for now := time.Now().UnixNano(); ; {
				prev := atomic.LoadInt64(&lastEnd)
				if now <= prev || atomic.CompareAndSwapInt64(&lastEnd, prev, now) {
					break
				}
			}
			// Never a usable bundle: the fetch's outcome does not matter here,
			// only how many there are and how long they take. A plain 404 (an
			// older bus without the route) is not retried by the client.
			http.NotFound(w, r)
		case routeMessages, routeWait:
			p := 0
			if cur := r.URL.Query().Get("cursor"); cur != "" {
				n, err := strconv.Atoi(strings.TrimPrefix(cur, "p-"))
				if err != nil || n < 1 || n > inboxBudgetPages {
					t.Errorf("unexpected cursor %q", cur)
					http.NotFound(w, r)
					return
				}
				p = n
			}
			if p == inboxBudgetPages {
				stubWriteJSON(w, http.StatusOK, Batch{Messages: []Message{}, Cursor: "p-" + strconv.Itoa(p)})
				return
			}
			stubWriteJSON(w, http.StatusOK, Batch{Messages: pages[p], Cursor: "p-" + strconv.Itoa(p+1), More: p+1 < inboxBudgetPages})
		default:
			http.NotFound(w, r)
		}
	})
	b.NoAutoPin = true
	s, err := OpenStore(b.Dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	cred, err := s.Resolve(kcReader)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	cred.BusSigningPublicKey = base64.StdEncoding.EncodeToString(busPub)
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
	c := b.client(t, nil)

	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	start := time.Now()
	res, err := c.Inbox(ctx, InboxOptions{})
	el := time.Since(start)
	if err != nil {
		t.Fatalf("Inbox: %v (after %s, %d bundle requests); the key checks of the pages used up the caller's deadline",
			err, el, atomic.LoadInt64(&bundleCalls))
	}

	if n := atomic.LoadInt64(&bundleCalls); n > keyCheckMaxFetches {
		t.Errorf("bundle requests %d across %d pages, want at most %d for the whole Inbox call", n, inboxBudgetPages, keyCheckMaxFetches)
	}
	if f, l := atomic.LoadInt64(&firstFetch), atomic.LoadInt64(&lastEnd); f != 0 {
		// The budget is fixed when Inbox starts: at most half of the 3s
		// deadline, measured from start. The margin covers the handler
		// noticing a cancelled request.
		window := time.Duration(l - start.UnixNano())
		if limit := deadline/2 + 250*time.Millisecond; window > limit {
			t.Errorf("bundle requests ran until %s after Inbox started, want within %s (half of the %s deadline plus margin)", window, limit, deadline)
		}
	}

	if len(res.Quarantined) != total {
		t.Fatalf("quarantined %d, want all %d reported", len(res.Quarantined), total)
	}
	var exhausted int
	for _, q := range res.Quarantined {
		if q.Fingerprint != "" || q.FingerprintStatus != FingerprintUnavailable {
			t.Errorf("notice %+v: want no fingerprint, status %q", q, FingerprintUnavailable)
		}
		switch q.FingerprintError {
		case FingerprintErrorBudgetExhausted:
			exhausted++
		case FingerprintErrorFetchFailed:
		default:
			t.Errorf("notice %s: fingerprint_error %q, want fetch_failed or fetch_budget_exhausted", q.MessageID, q.FingerprintError)
		}
	}
	if want := total - keyCheckMaxFetches; exhausted < want {
		t.Errorf("fetch_budget_exhausted on %d notices, want at least %d", exhausted, want)
	}
}

// TestInboxKeyCheckCacheSharedAcrossPages: one unknown sender on several pages
// of one Inbox call costs one bundle request, and every page's notice carries
// the fingerprint from it. A Read outside Inbox keeps its own budget and
// cache, so it fetches again.
func TestInboxKeyCheckCacheSharedAcrossPages(t *testing.T) {
	const bob = "bus-x.bob-1"
	const nPages = 3
	busPub, busPriv := kbKey(t)
	bobPub, _ := stubSenderKey(bob)
	attested := kcAttest(t, busPriv, func(string) ed25519.PublicKey { return bobPub })
	// Built once: a re-served message must be byte-identical, or the
	// quarantine refuses it as a different body under the same id.
	msgs := make([]Message, nPages)
	for p := range msgs {
		msgs[p] = stubMessage(uint64(p+1), bob, "held")
	}

	var bundleCalls int64
	b := newStubBus(t, kcReader, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case routeKeyBundle:
			atomic.AddInt64(&bundleCalls, 1)
			attested(w, r.URL.Query().Get("agent_id"))
		case routeMessages, routeWait:
			p := 0
			if cur := r.URL.Query().Get("cursor"); cur != "" {
				p, _ = strconv.Atoi(strings.TrimPrefix(cur, "p-"))
			}
			if p >= nPages {
				stubWriteJSON(w, http.StatusOK, Batch{Messages: []Message{}, Cursor: "p-" + strconv.Itoa(p)})
				return
			}
			stubWriteJSON(w, http.StatusOK, Batch{Messages: []Message{msgs[p]}, Cursor: "p-" + strconv.Itoa(p+1), More: p+1 < nPages})
		default:
			http.NotFound(w, r)
		}
	})
	b.NoAutoPin = true
	s, err := OpenStore(b.Dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	cred, err := s.Resolve(kcReader)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	cred.BusSigningPublicKey = base64.StdEncoding.EncodeToString(busPub)
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
	c := b.client(t, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := c.Inbox(ctx, InboxOptions{Peek: true})
	if err != nil {
		t.Fatalf("Inbox: %v", err)
	}
	if len(res.Quarantined) != nPages {
		t.Fatalf("quarantined %d, want %d", len(res.Quarantined), nPages)
	}
	for _, q := range res.Quarantined {
		if q.Fingerprint != MessagingKeyFingerprint(bobPub) || q.FingerprintStatus != FingerprintBusAssertedUnapproved {
			t.Errorf("notice %+v, want bob's bus-asserted fingerprint", q)
		}
	}
	if n := atomic.LoadInt64(&bundleCalls); n != 1 {
		t.Errorf("bundle requests %d for one sender across %d pages of one Inbox call, want 1", n, nPages)
	}
	// A Read outside Inbox (watch, an embedder) has its own budget and
	// cache: it fetches bob's bundle again.
	if b2, err := c.Read(ctx, ReadOptions{}); err != nil || len(b2.Quarantined) != 1 {
		t.Fatalf("Read: %v, quarantined %+v; want one notice", err, b2.Quarantined)
	}
	if n := atomic.LoadInt64(&bundleCalls); n != 2 {
		t.Errorf("bundle requests %d after a later Read, want 2 (a Read outside Inbox has its own budget)", n)
	}
}
