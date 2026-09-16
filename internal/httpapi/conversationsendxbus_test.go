package httpapi_test

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/signing"
	"github.com/dodgymike/agent-bus/internal/store"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// TestConversationSendCrossBusDelivers is CONV-XBUS-SEND's END-TO-END proof: a
// send addressed to a conversation this HOME bus only TRACKS from a peer is no
// longer refused with 501 — the send resolves the origin's membership cross-bus
// through the SAME query seam the mint uses, commits one directed multi-recipient
// message, and the REMOTE member on the ORIGIN bus actually RECEIVES it, carrying
// the advisory conversation_id (CONV-TRACK-WIRE).
//
// # THE TWO-BUS TOPOLOGY
//
// HOME (msgTestBusID) tracks trackedConvID from PEER (trackedPeerBusID). alice is
// a local HOME agent and a member of the conversation; mallory is a member on
// PEER. The HOME hub is wired with a RemoteRouter that routes mallory's id to
// PEER and an Egress that carries the committed message to the PEER hub's relay
// ingest — the same shape cmd/agent-bus wires (RemoteRouter + relayEgress over the
// pinned relay forwarder). The transport here is an in-process bridge rather than
// TLS HTTP; the pinned-transport egress itself is proven in internal/relay. What
// this test proves is the HTTP send path: the cross-bus RESOLVE now runs on send,
// the resolved remote member flows through publish -> routeRemote -> egress, and
// the member on the far bus reads the message with the conversation_id attached.
//
// RED-BEFORE: without the send-path allowCrossBus=true change, the send returns
// 501 and nothing is committed or egressed, so the status assertion fails before
// any delivery is checked.
func TestConversationSendCrossBusDelivers(t *testing.T) {
	// PEER / ORIGIN bus: where the conversation lives and where the remote member
	// mallory reads. Its hub is the delivery target of the HOME bus's egress.
	peerHub, peerSrv := newXBusPeer(t)
	mallory := enrolAndAuthenticate(t, peerSrv, "mallory")

	// The bridge stands in for the pinned relay forwarder: it carries a message the
	// HOME hub committed to the PEER hub's relay ingest, exactly as
	// relay.Forwarder -> peer /v1/relay -> hub.IngestRelayed does in production.
	bridge := &xbusEgressBridge{peer: peerHub, homeBus: msgTestBusID}

	// aliceID is filled after enrolment; the fake cross-bus query answers with the
	// origin's authoritative membership {alice (local), mallory (remote)}.
	var aliceID string
	query := httpapi.CrossBusConversationMembersQuery(func(_ context.Context, _, _ string) ([]string, error) {
		return []string{aliceID, mallory.id}, nil
	})

	homeSrv, tracker := newXBusHome(t, query, bridge)
	trackFromPeer(t, tracker, trackedConvID)
	alice := enrolAndAuthenticate(t, homeSrv, "alice")
	aliceID = alice.id

	// STEP ONE — mint against the tracked conversation. MINT already resolves
	// cross-bus (CONV-XBUS-MINT); it returns the reservation plus the membership
	// {alice, mallory} for the client to sign.
	const sendKey = "xbus-send-1"
	msgID, seq, members := convMint(t, homeSrv, alice, trackedConvID, sendKey)
	if len(members) != 2 || !containsID(members, alice.id) || !containsID(members, mallory.id) {
		t.Fatalf("mint returned members %v, want {alice, mallory}", members)
	}

	// STEP TWO — the signed send. It carries the SAME idempotency key the mint did,
	// which is how the reservation is spent. RED-BEFORE this task, the send resolves
	// with allowCrossBus=false and returns 501 here.
	payload := "cross-bus conversation body"
	rec := authed(t, homeSrv, alice, http.MethodPost, httpapi.RouteConversationSend,
		convSendBody(trackedConvID, b64(payload), sendKey, alice.id, msgID, seq))
	if rec.Code != http.StatusCreated {
		t.Fatalf("cross-bus conversation send = %d, want 201 (real delivery, not the 501 refusal); body %s", rec.Code, rec.Body.String())
	}

	// The egress must have carried exactly ONE relayed message — mallory's — to the
	// PEER hub. alice is local and is delivered locally, never egressed.
	if got := bridge.forwarded(); got != 1 {
		t.Fatalf("the egress forwarded %d messages to the peer, want exactly 1 (only the remote member mallory)", got)
	}
	if err := bridge.lastErr(); err != nil {
		t.Fatalf("the peer bus refused the egressed conversation message: %v", err)
	}

	// THE LOAD-BEARING ASSERTION: the remote member on the ORIGIN bus RECEIVES the
	// message, and it carries the advisory conversation_id.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	batch, err := peerHub.Wait(ctx, mallory.id, 0, 10, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("mallory waiting on the peer bus: %v", err)
	}
	if len(batch.Messages) != 1 {
		t.Fatalf("mallory received %d messages on the peer bus, want 1 (the cross-bus conversation send)", len(batch.Messages))
	}
	got := batch.Messages[0]
	if string(got.Body) != payload {
		t.Fatalf("mallory received body %q, want %q", string(got.Body), payload)
	}
	if got.ConversationID != trackedConvID {
		t.Fatalf("the delivered message carried conversation_id %q, want %q (the advisory tag must ride the cross-bus egress, CONV-TRACK-WIRE)", got.ConversationID, trackedConvID)
	}
	if got.Sender != alice.id {
		t.Fatalf("the delivered message names sender %q, want the HOME sender %q", got.Sender, alice.id)
	}
	// INVARIANT 1: the message id the PEER minted is in the PEER's own namespace,
	// never adopted from the HOME origin id.
	if !strings.HasPrefix(got.ID, trackedPeerBusID) {
		t.Fatalf("the peer-delivered message id %q is not peer-minted; the receiving bus mints its own id (invariant 1)", got.ID)
	}
}

// newXBusPeer builds the ORIGIN/PEER bus (busID trackedPeerBusID): a real WAL,
// auth service and hub, with the relay ingest path reachable via hub.IngestRelayed.
func newXBusPeer(t *testing.T) (*hub.Hub, *httpapi.Server) {
	t.Helper()

	dir := t.TempDir()
	logger := logging.New(&bytes.Buffer{}, logging.LevelDebug)

	walLog, err := wal.Open(wal.LogOptions{Dir: dir, Logger: logger})
	if err != nil {
		t.Fatalf("opening the peer write-ahead log in %q: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := walLog.Close(); err != nil {
			t.Errorf("closing the peer write-ahead log: %v", err)
		}
	})

	minter, err := ids.NewAgentIDMinter(trackedPeerBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the peer agent id minter: %v", err)
	}
	roster := auth.NewMemoryRoster()
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatalf("building the peer auth service: %v", err)
	}

	h, err := hub.Open(hub.Options{
		BusID:   trackedPeerBusID,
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
		t.Fatalf("opening the peer hub: %v", err)
	}

	srv := httpapi.New(httpapi.Options{
		Identity: testIdentity(trackedPeerBusID),
		Logger:   logger,
		Durable:  walLog,
		Auth:     svc,
		Hub:      h,
	})
	return h, srv
}

// newXBusHome builds the HOME bus (busID msgTestBusID) wired for cross-bus
// conversation send: the tracking table, the outbound membership-query seam, and
// the RemoteRouter + Egress pair that carries a committed message to the peer.
func newXBusHome(t *testing.T, query httpapi.CrossBusConversationMembersQuery, egress hub.Egress) (*httpapi.Server, *store.ConversationTracker) {
	t.Helper()

	dir := t.TempDir()
	logger := logging.New(&bytes.Buffer{}, logging.LevelDebug)

	walLog, err := wal.Open(wal.LogOptions{Dir: dir, Logger: logger})
	if err != nil {
		t.Fatalf("opening the home write-ahead log in %q: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := walLog.Close(); err != nil {
			t.Errorf("closing the home write-ahead log: %v", err)
		}
	})

	minter, err := ids.NewAgentIDMinter(msgTestBusID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the home agent id minter: %v", err)
	}
	roster := auth.NewMemoryRoster()
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatalf("building the home auth service: %v", err)
	}

	h, err := hub.Open(hub.Options{
		BusID:   msgTestBusID,
		DataDir: filepath.Dir(walLog.Path()),
		Durable: walLog,
		Replay: func(fn func(wal.Committed) error) (wal.Recovered, error) {
			return wal.Replay(walLog.Path(), fn)
		},
		NextIndex:    walLog.Recovered().NextIndex,
		Roster:       authRosterView{roster},
		Logger:       logger,
		RemoteRouter: xbusRouter{homeBus: msgTestBusID},
		Egress:       egress,
	})
	if err != nil {
		t.Fatalf("opening the home hub: %v", err)
	}

	conv, err := store.NewConversationStore(store.ConversationStoreOptions{BusID: msgTestBusID, Logger: logger})
	if err != nil {
		t.Fatalf("building the home conversation store: %v", err)
	}
	if err := conv.Attach(walLog); err != nil {
		t.Fatalf("attaching the home conversation store: %v", err)
	}

	tracker, err := store.NewConversationTracker(store.ConversationTrackerOptions{LocalBusID: msgTestBusID, Logger: logger})
	if err != nil {
		t.Fatalf("building the home conversation tracker: %v", err)
	}

	srv := httpapi.New(httpapi.Options{
		Identity:                 testIdentity(msgTestBusID),
		Logger:                   logger,
		Durable:                  walLog,
		Auth:                     svc,
		Hub:                      h,
		Conversations:            conv,
		ConversationLookup:       conv,
		ConversationTracking:     tracker,
		ConversationMembersQuery: query,
	})
	return srv, tracker
}

// xbusRouter admits any fully-qualified id NOT in the home namespace as a remote
// recipient reachable through its own bus — the minimal RemoteRouter a two-bus
// topology needs. It mirrors routeRemote's local-namespace refusal.
type xbusRouter struct{ homeBus string }

func (r xbusRouter) Route(agentID string) (string, bool) {
	bus, _, _, err := ids.ParseAgentID(agentID)
	if err != nil {
		return "", false
	}
	if strings.EqualFold(bus, r.homeBus) {
		return "", false
	}
	return bus, true
}

// xbusEgressBridge is the in-process stand-in for the pinned relay forwarder: it
// takes a message the HOME hub committed and carries every REMOTE recipient to the
// PEER hub's relay ingest (hub.IngestRelayed), exactly as
// relay.Forwarder -> peer /v1/relay -> hub.IngestRelayed does over TLS.
type xbusEgressBridge struct {
	peer    *hub.Hub
	homeBus string

	mu    sync.Mutex
	count int
	err   error
}

func (b *xbusEgressBridge) Forward(m store.Message) {
	for _, rcpt := range m.Recipients {
		bus, _, _, err := ids.ParseAgentID(rcpt)
		if err != nil || strings.EqualFold(bus, b.homeBus) {
			continue // local recipient — delivered by the home hub, never egressed
		}
		_, ierr := b.peer.IngestRelayed(context.Background(), hub.RelayedIngestRequest{
			Sender:             m.Sender,
			Recipients:         []string{rcpt},
			Body:               m.Body,
			OriginMessageID:    m.ID,
			OriginAttestation:  atOriginAttestation(m.Sender),
			BusPath:            []string{b.homeBus},
			TimestampUnixMilli: msgTestTimestampMs,
			Signature:          bytes.Repeat([]byte{0xAB}, signing.SignatureSize),
			ConversationID:     m.ConversationID,
		})
		b.mu.Lock()
		b.count++
		if ierr != nil {
			b.err = ierr
		}
		b.mu.Unlock()
	}
}

func (b *xbusEgressBridge) forwarded() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.count
}

func (b *xbusEgressBridge) lastErr() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}
