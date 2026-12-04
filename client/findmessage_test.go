package client

// PLUGIN-103: FindMessage (`agent-busctl inbox --message`) makes up to
// 2*FindMessageMaxReads Reads. All of them draw on ONE sender-key-check budget,
// as Client.Inbox's do. Before the fix the scan ran in the CLI and each Read
// had its own budget, so a scan over pages of new senders could make up to
// keyCheckMaxFetches bundle requests per page.

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fmStub serves pages "p-0".."p-(n-1)" of msgs from the messages route and
// counts the bundle requests, which always answer 404 (an older bus without
// the route; not retried). Any other route is a test failure: the scan must
// not ack, and must not call anything but the read and the key check.
func fmStub(t *testing.T, pages [][]Message, bundleCalls *int64) *stubBus {
	t.Helper()
	busPub, _ := kbKey(t)
	b := newStubBus(t, kcReader, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case routeKeyBundle:
			atomic.AddInt64(bundleCalls, 1)
			http.NotFound(w, r)
		case routeMessages:
			p := 0
			if cur := r.URL.Query().Get("cursor"); cur != "" {
				n, err := strconv.Atoi(strings.TrimPrefix(cur, "p-"))
				if err != nil || n < 0 || n > len(pages) {
					t.Errorf("unexpected cursor %q", cur)
					http.NotFound(w, r)
					return
				}
				p = n
			}
			if p == len(pages) {
				stubWriteJSON(w, http.StatusOK, Batch{Messages: []Message{}, Cursor: "p-" + strconv.Itoa(p)})
				return
			}
			stubWriteJSON(w, http.StatusOK, Batch{Messages: pages[p], Cursor: "p-" + strconv.Itoa(p+1), More: p+1 < len(pages)})
		default:
			t.Errorf("FindMessage called %s %s; want only %s and %s", r.Method, r.URL.Path, routeMessages, routeKeyBundle)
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
	return b
}

// newSenderPages builds n pages of perPage messages, each from a distinct new
// (unpinned) sender, so every page is quarantine-only and every message costs
// a key check.
func newSenderPages(n, perPage int) [][]Message {
	pages := make([][]Message, n)
	seq := uint64(1)
	for p := range pages {
		for i := 0; i < perPage; i++ {
			pages[p] = append(pages[p], stubMessage(seq, fmt.Sprintf("bus-x.new-%d", seq), "held"))
			seq++
		}
	}
	return pages
}

// TestFindMessageKeyCheckBudgetShared: a scan over 8 pages of 2 new senders
// each (16 distinct senders) makes at most keyCheckMaxFetches bundle requests
// in total, across BOTH scans (from the stored cursor, then from the start of
// the window). A per-Read budget makes one request per sender, 16 or more.
func TestFindMessageKeyCheckBudgetShared(t *testing.T) {
	const nPages, perPage = 8, 2
	pages := newSenderPages(nPages, perPage)
	var bundleCalls int64
	b := fmStub(t, pages, &bundleCalls)
	c := b.client(t, nil)

	// A stored cursor in the middle makes FindMessage run both scans: p-4..end,
	// then p-0..end.
	if err := c.store.SetCursor(kcReader, "bus-x", "p-4"); err != nil {
		t.Fatalf("SetCursor: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f, err := c.FindMessage(ctx, "bus-x.no-such-message")
	if err != nil {
		t.Fatalf("FindMessage: %v", err)
	}
	if f.Message != nil || f.Quarantined || f.Rejected || f.Truncated {
		t.Errorf("FindMessage = %+v, want not found and not truncated", f)
	}
	if n := atomic.LoadInt64(&bundleCalls); n > keyCheckMaxFetches {
		t.Errorf("bundle requests %d across the scan of %d pages (%d new senders), want at most %d for the whole FindMessage call",
			n, nPages+nPages/2, nPages*perPage, keyCheckMaxFetches)
	}
	// The scan moved nothing.
	if cur, err := c.store.Cursor(kcReader, "bus-x"); err != nil || cur != "p-4" {
		t.Errorf("cursor after FindMessage = %q, %v; want p-4 unchanged", cur, err)
	}
	if _, err := os.Stat(c.store.inboxSeenPath()); !os.IsNotExist(err) {
		t.Errorf("seen list at %s after FindMessage: stat err %v; want none written", c.store.inboxSeenPath(), err)
	}
}

// TestFindMessageFindsHeldPastBudget: running out of key-check budget never
// hides a message. The id on the last page, from a new sender after the
// budget is spent, is still reported as held in the quarantine.
func TestFindMessageFindsHeldPastBudget(t *testing.T) {
	pages := newSenderPages(8, 2)
	target := pages[7][1].MessageID
	var bundleCalls int64
	b := fmStub(t, pages, &bundleCalls)
	c := b.client(t, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f, err := c.FindMessage(ctx, target)
	if err != nil {
		t.Fatalf("FindMessage: %v", err)
	}
	if !f.Quarantined || f.Message != nil || f.Rejected {
		t.Errorf("FindMessage(%s) = %+v, want Quarantined", target, f)
	}
	if n := atomic.LoadInt64(&bundleCalls); n > keyCheckMaxFetches {
		t.Errorf("bundle requests %d, want at most %d", n, keyCheckMaxFetches)
	}
}
