package httpapi_test

// AUTH-16 — a conversation create racing its creator's leave must not be
// durably accepted after the leave.
//
// POST /v1/leave commits the roster tombstone and only then drops the agent's
// sessions, and authMiddleware checks the session table, not the roster. So a
// create authenticated before the drop (or already past the middleware) reaches
// the conversation store after the tombstone has committed. Before AUTH-16 the
// create path checked enrolment nowhere, so it was durably committed and
// answered 201: a conversation created by an agent that had already left.
//
// The fix re-checks enrolment while the WAL's transaction lock is held, the lock
// the tombstone's commit also holds while it removes the agent (the AUTH-11
// shape, internal/hub/admission.go). This test builds the production shape —
// one wal.Log carrying the durable auth roster, the hub and the conversation
// store — and makes the race deterministic with parkingConvLog: it parks the
// conversation write AFTER the handler has run and BEFORE the WAL lock is
// taken. No sleeps.

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// parkingConvLog is the conversation store's durable log: a real *wal.Log that
// can park ONE conversation-create write. It parks identically in Write (the
// call the pre-AUTH-16 store makes) and Begin (the call the fixed store makes),
// so the same test drives both through the same window and is RED on the old
// code. Parking happens BEFORE delegating, so the parked goroutine does NOT hold
// the WAL's transaction lock and a leave can commit while it waits.
type parkingConvLog struct {
	*wal.Log
	armed   atomic.Bool
	parked  chan struct{}
	release chan struct{}
}

func (p *parkingConvLog) park(e wal.Entry) {
	if e.Kind == store.ConversationRecordKind && p.armed.CompareAndSwap(true, false) {
		close(p.parked)
		<-p.release
	}
}

func (p *parkingConvLog) Write(e wal.Entry) (wal.Committed, error) {
	p.park(e)
	return p.Log.Write(e)
}

func (p *parkingConvLog) Begin(e wal.Entry) (*wal.Txn, error) {
	p.park(e)
	return p.Log.Begin(e)
}

type auth16Server struct {
	srv    *httpapi.Server
	lg     *wal.Log
	park   *parkingConvLog
	conv   *store.ConversationStore
	roster *auth.WALRoster
}

// newAuth16Server wires the durable roster, the hub and the conversation store
// over ONE wal.Log, as cmd/agent-bus does; only the conversation store writes
// through the parking wrapper.
func newAuth16Server(t *testing.T) *auth16Server {
	t.Helper()
	dir := t.TempDir()
	logger := logging.New(io.Discard, logging.LevelError)

	roster := auth.NewWALRoster(logger)
	conv, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: msgTestBusID, Logger: logger})
	if err != nil {
		t.Fatalf("building the conversation store: %v", err)
	}
	applier, err := auth.NewMultiplexApplier(logger, map[string]wal.Applier{
		auth.RecordKind:                    roster,
		store.ConversationRecordKind:       conv,
		store.ConversationMemberRecordKind: conv,
		store.ConversationEvictKind:        conv,
	})
	if err != nil {
		t.Fatalf("building the applier: %v", err)
	}
	walLog, err := wal.Open(wal.LogOptions{Dir: dir, Logger: logger, Applier: applier})
	if err != nil {
		t.Fatalf("opening the write-ahead log in %q: %v", dir, err)
	}
	t.Cleanup(func() { _ = walLog.Close() })
	if err := roster.Attach(walLog); err != nil {
		t.Fatalf("attaching the roster: %v", err)
	}
	park := &parkingConvLog{Log: walLog, parked: make(chan struct{}), release: make(chan struct{})}
	if err := conv.Attach(park); err != nil {
		t.Fatalf("attaching the conversation store: %v", err)
	}

	minter, err := ids.NewAgentIDMinter(msgTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}
	h, err := hub.Open(hub.Options{
		BusID:   msgTestBusID,
		DataDir: filepath.Dir(walLog.Path()),
		Durable: walLog,
		Replay: func(fn func(wal.Committed) error) (wal.Recovered, error) {
			return wal.Replay(walLog.Path(), fn)
		},
		NextIndex: walLog.Recovered().NextIndex,
		Roster:    authRosterView{roster},
		Logger:    logger,
	})
	if err != nil {
		t.Fatalf("opening the hub: %v", err)
	}
	srv := httpapi.New(httpapi.Options{
		Identity:      testIdentity(msgTestBusID),
		Logger:        logger,
		Durable:       walLog,
		Auth:          svc,
		Hub:           h,
		Conversations: conv,
	})
	return &auth16Server{srv: srv, lg: walLog, park: park, conv: conv, roster: roster}
}

// committedConversationsBy replays the WAL and returns the commit index of every
// COMMITTED conversation record whose creator is creator.
func committedConversationsBy(t *testing.T, path, creator string) map[string]uint64 {
	t.Helper()
	out := map[string]uint64{}
	if _, err := wal.Replay(path, func(c wal.Committed) error {
		if c.Entry.Kind != store.ConversationRecordKind {
			return nil
		}
		r, err := store.DecodeConversationRecord(c.Entry.Body)
		if err != nil {
			return err
		}
		if r.Creator == creator {
			out[r.ID] = c.CommitIndex
		}
		return nil
	}); err != nil {
		t.Fatalf("wal.Replay(%s): %v", path, err)
	}
	return out
}

// raceCreateAgainstLeave parks a conversation create by a after the handler has
// run and before the WAL lock is taken, makes a leave over HTTP while it is
// parked (when leave is true), then releases it and returns the create's answer.
func raceCreateAgainstLeave(t *testing.T, s *auth16Server, a testAgent, leave bool) *httptest.ResponseRecorder {
	t.Helper()
	s.park.armed.Store(true)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		done <- authed(t, s.srv, a, http.MethodPost, httpapi.RouteConversations,
			`{"recipients":["bus-other.bob-1"],"name":"racing","idempotency_key":"auth16-create"}`)
	}()
	select {
	case <-s.park.parked:
	case rec := <-done:
		t.Fatalf("the create answered %d %s without reaching the durable write; the race was never set up", rec.Code, rec.Body.String())
	}
	if leave {
		// The leave runs to completion while the create is parked: tombstone
		// committed and applied, sessions dropped, 200 answered.
		if rec := authed(t, s.srv, a, http.MethodPost, httpapi.RouteLeave, `{}`); rec.Code != http.StatusOK {
			t.Fatalf("POST /v1/leave = %d %s, want 200", rec.Code, rec.Body.String())
		}
	}
	close(s.park.release)
	return <-done
}

// TestConversationCreateRaceAgainstSelfLeave is AUTH-16's proof for the one
// route its audit classified VULNERABLE.
func TestConversationCreateRaceAgainstSelfLeave(t *testing.T) {
	t.Run("creator_leaves_while_create_is_parked", func(t *testing.T) {
		s := newAuth16Server(t)
		a := enrolAndAuthenticate(t, s.srv, "creator")

		rec := raceCreateAgainstLeave(t, s, a, true)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("a create whose creator left (durably, answered 200) before the create was written answered %d %s, want 403. A 201 here is AUTH-16: a conversation durably created by an agent that had already left", rec.Code, rec.Body.String())
		}
		if !bytes.Contains(rec.Body.Bytes(), []byte("creator is not enrolled on this bus")) {
			t.Fatalf("refusal body = %s, want the not-enrolled refusal", rec.Body.String())
		}
		if got := committedConversationsBy(t, s.lg.Path(), a.id); len(got) != 0 {
			t.Fatalf("the WAL holds %d committed conversation(s) from %s after its leave: %v", len(got), a.id, got)
		}
		if s.conv.Len() != 0 {
			t.Fatalf("the serving copy holds %d conversation(s) after a refused create, want 0", s.conv.Len())
		}
		// The refusal is a PREPARE resolved by an ABORT: nothing committed, and
		// nothing left dangling.
		r, err := wal.Replay(s.lg.Path(), func(wal.Committed) error { return nil })
		if err != nil {
			t.Fatalf("wal.Replay: %v", err)
		}
		if r.Aborted != 1 || len(r.Dangling) != 0 {
			t.Fatalf("the WAL records %d aborted and %d dangling transactions, want exactly 1 aborted (the refused create's prepare) and 0 dangling", r.Aborted, len(r.Dangling))
		}
	})

	t.Run("control_no_leave_parked_create_is_admitted", func(t *testing.T) {
		// Without this, the refusal above could pass because parking itself broke
		// the create.
		s := newAuth16Server(t)
		a := enrolAndAuthenticate(t, s.srv, "creator")

		rec := raceCreateAgainstLeave(t, s, a, false)
		if rec.Code != http.StatusCreated {
			t.Fatalf("a parked create with no leave answered %d %s, want 201", rec.Code, rec.Body.String())
		}
		if got := committedConversationsBy(t, s.lg.Path(), a.id); len(got) != 1 {
			t.Fatalf("the WAL holds %d committed conversation(s) from %s, want 1", len(got), a.id)
		}
	})

	t.Run("creator_already_left_is_refused_before_anything_is_written", func(t *testing.T) {
		// The pre-check outside the lock: a create from an agent whose tombstone
		// is already applied writes nothing at all, not even a prepare. The
		// session survives here only because the leave goes straight to the
		// roster, which is the gap POST /v1/leave leaves open between the
		// tombstone and the session drop.
		s := newAuth16Server(t)
		a := enrolAndAuthenticate(t, s.srv, "creator")
		before, err := wal.Replay(s.lg.Path(), func(wal.Committed) error { return nil })
		if err != nil {
			t.Fatalf("wal.Replay: %v", err)
		}
		if removed, err := s.roster.Remove(a.id, time.Now()); err != nil || !removed {
			t.Fatalf("Remove(%s) = (%v, %v), want (true, nil)", a.id, removed, err)
		}
		rec := authed(t, s.srv, a, http.MethodPost, httpapi.RouteConversations,
			`{"recipients":["bus-other.bob-1"],"idempotency_key":"auth16-after"}`)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("a create from a departed creator with a live session answered %d %s, want 403", rec.Code, rec.Body.String())
		}
		after, err := wal.Replay(s.lg.Path(), func(wal.Committed) error { return nil })
		if err != nil {
			t.Fatalf("wal.Replay: %v", err)
		}
		if after.Aborted != before.Aborted || len(after.Dangling) != 0 {
			t.Fatalf("the pre-check refusal wrote a prepare (aborted %d -> %d, dangling %d); it must write nothing", before.Aborted, after.Aborted, len(after.Dangling))
		}
	})
}
