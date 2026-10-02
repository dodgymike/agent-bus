package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/internal/auth"
	"github.com/dodgymike/agent-bus/internal/dirlock"
	"github.com/dodgymike/agent-bus/internal/httpapi"
	"github.com/dodgymike/agent-bus/internal/hub"
	"github.com/dodgymike/agent-bus/internal/ids"
	"github.com/dodgymike/agent-bus/internal/logging"
	"github.com/dodgymike/agent-bus/internal/wal"
)

// TestParseFlags covers the accept path and every rejection validate() owes the
// operator: parseFlags deliberately never calls os.Exit so this is testable.
func TestParseFlags(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		args    []string
		want    Config
		errWant string // substring; empty means "must succeed"
	}{
		{
			name: "defaults",
			args: nil,
			want: Config{
				Listen:                        defaultListen,
				DataDir:                       defaultDataDir,
				PollTimeout:                   defaultPollTimeout,
				LogLevel:                      logging.LevelInfo,
				BusID:                         "",
				AuthRateLimitPerSecond:        defaultAuthRateLimitPerSecond,
				AuthRateLimitBurst:            defaultAuthRateLimitBurst,
				RelayOriginRateLimitPerSecond: defaultRelayOriginRateLimitPerSecond,
				RelayOriginRateLimitBurst:     defaultRelayOriginRateLimitBurst,
				ConvSweepInterval:             defaultConvSweepInterval,
				LivenessThreshold:             hub.DefaultLivenessThreshold,
			},
		},
		{
			name: "all flags set",
			args: []string{
				"-listen", "127.0.0.1:0",
				"-data-dir", "/tmp/agent-bus-test",
				"-poll-timeout", "5s",
				"-log-level", "DEBUG",
				"-bus-id", "bus_test-01",
				"-auth-rate-limit", "12.5",
				"-auth-rate-burst", "40",
				"-relay-origin-rate-limit", "8.5",
				"-relay-origin-rate-burst", "128",
			},
			want: Config{
				Listen:                        "127.0.0.1:0",
				DataDir:                       "/tmp/agent-bus-test",
				PollTimeout:                   5 * time.Second,
				LogLevel:                      logging.LevelDebug,
				BusID:                         "bus_test-01",
				AuthRateLimitPerSecond:        12.5,
				AuthRateLimitBurst:            40,
				RelayOriginRateLimitPerSecond: 8.5,
				RelayOriginRateLimitBurst:     128,
				ConvSweepInterval:             defaultConvSweepInterval,
				LivenessThreshold:             hub.DefaultLivenessThreshold,
			},
		},
		{
			// Burst 0 is the documented "disabled" state and needs no rate.
			name: "rate limiting disabled by zero burst",
			args: []string{"-auth-rate-burst", "0"},
			want: Config{
				Listen:                        defaultListen,
				DataDir:                       defaultDataDir,
				PollTimeout:                   defaultPollTimeout,
				LogLevel:                      logging.LevelInfo,
				AuthRateLimitPerSecond:        defaultAuthRateLimitPerSecond,
				AuthRateLimitBurst:            0,
				RelayOriginRateLimitPerSecond: defaultRelayOriginRateLimitPerSecond,
				RelayOriginRateLimitBurst:     defaultRelayOriginRateLimitBurst,
				ConvSweepInterval:             defaultConvSweepInterval,
				LivenessThreshold:             hub.DefaultLivenessThreshold,
			},
		},
		{
			// RELAY-22: the per-origin-agent relay limiter's zero-burst disable,
			// mirroring the auth limiter's disabled state.
			name: "relay origin rate limiting disabled by zero burst",
			args: []string{"-relay-origin-rate-burst", "0"},
			want: Config{
				Listen:                        defaultListen,
				DataDir:                       defaultDataDir,
				PollTimeout:                   defaultPollTimeout,
				LogLevel:                      logging.LevelInfo,
				AuthRateLimitPerSecond:        defaultAuthRateLimitPerSecond,
				AuthRateLimitBurst:            defaultAuthRateLimitBurst,
				RelayOriginRateLimitPerSecond: defaultRelayOriginRateLimitPerSecond,
				RelayOriginRateLimitBurst:     0,
				ConvSweepInterval:             defaultConvSweepInterval,
				LivenessThreshold:             hub.DefaultLivenessThreshold,
			},
		},
		{
			// RELAY-22: a bucket that never refills would 429 forever once drained.
			name:    "relay positive burst with non-positive rate",
			args:    []string{"-relay-origin-rate-limit", "0", "-relay-origin-rate-burst", "30"},
			errWant: "-relay-origin-rate-limit must be positive when -relay-origin-rate-burst is positive",
		},
		{
			name: "conv sweep interval set",
			args: []string{"-conv-sweep-interval", "15m"},
			want: Config{
				Listen:                        defaultListen,
				DataDir:                       defaultDataDir,
				PollTimeout:                   defaultPollTimeout,
				LogLevel:                      logging.LevelInfo,
				AuthRateLimitPerSecond:        defaultAuthRateLimitPerSecond,
				AuthRateLimitBurst:            defaultAuthRateLimitBurst,
				RelayOriginRateLimitPerSecond: defaultRelayOriginRateLimitPerSecond,
				RelayOriginRateLimitBurst:     defaultRelayOriginRateLimitBurst,
				ConvSweepInterval:             15 * time.Minute,
				LivenessThreshold:             hub.DefaultLivenessThreshold,
			},
		},
		{
			// A non-positive interval is the documented off switch for the
			// idle-conversation collector; it parses cleanly and disables the sweep.
			name: "conv sweep disabled by zero",
			args: []string{"-conv-sweep-interval", "0"},
			want: Config{
				Listen:                        defaultListen,
				DataDir:                       defaultDataDir,
				PollTimeout:                   defaultPollTimeout,
				LogLevel:                      logging.LevelInfo,
				AuthRateLimitPerSecond:        defaultAuthRateLimitPerSecond,
				AuthRateLimitBurst:            defaultAuthRateLimitBurst,
				RelayOriginRateLimitPerSecond: defaultRelayOriginRateLimitPerSecond,
				RelayOriginRateLimitBurst:     defaultRelayOriginRateLimitBurst,
				ConvSweepInterval:             0,
				LivenessThreshold:             hub.DefaultLivenessThreshold,
			},
		},
		{
			// A bucket that can hold tokens but never refills would 429 forever
			// once drained, locking enrolment out; rejected at parse time.
			name:    "positive burst with non-positive rate",
			args:    []string{"-auth-rate-limit", "0", "-auth-rate-burst", "30"},
			errWant: "-auth-rate-limit must be positive when -auth-rate-burst is positive",
		},
		{
			name:    "bad log level",
			args:    []string{"-log-level", "chatty"},
			errWant: "invalid -log-level",
		},
		{
			// LIVE-2: the liveness threshold is set within its range.
			name: "liveness threshold set",
			args: []string{"-liveness-threshold", "30s"},
			want: Config{
				Listen:                        defaultListen,
				DataDir:                       defaultDataDir,
				PollTimeout:                   defaultPollTimeout,
				LogLevel:                      logging.LevelInfo,
				AuthRateLimitPerSecond:        defaultAuthRateLimitPerSecond,
				AuthRateLimitBurst:            defaultAuthRateLimitBurst,
				RelayOriginRateLimitPerSecond: defaultRelayOriginRateLimitPerSecond,
				RelayOriginRateLimitBurst:     defaultRelayOriginRateLimitBurst,
				ConvSweepInterval:             defaultConvSweepInterval,
				LivenessThreshold:             30 * time.Second,
			},
		},
		{
			// LIVE-2: out of range refuses to start; it is never clamped.
			name:    "liveness threshold below the minimum",
			args:    []string{"-liveness-threshold", "9s"},
			errWant: "invalid -liveness-threshold",
		},
		{
			name:    "liveness threshold above the maximum",
			args:    []string{"-liveness-threshold", "3601s"},
			errWant: "invalid -liveness-threshold",
		},
		{
			name:    "liveness threshold zero",
			args:    []string{"-liveness-threshold", "0s"},
			errWant: "invalid -liveness-threshold",
		},
		{
			name:    "zero poll timeout",
			args:    []string{"-poll-timeout", "0s"},
			errWant: "-poll-timeout must be positive",
		},
		{
			name:    "negative poll timeout",
			args:    []string{"-poll-timeout", "-1s"},
			errWant: "-poll-timeout must be positive",
		},
		{
			name:    "empty listen",
			args:    []string{"-listen", ""},
			errWant: "-listen must not be empty",
		},
		{
			name:    "listen without port",
			args:    []string{"-listen", "localhost"},
			errWant: "invalid -listen",
		},
		{
			name:    "empty data dir",
			args:    []string{"-data-dir", ""},
			errWant: "-data-dir must not be empty",
		},
		{
			// Invariant 2: '.' is the <bus-id>.<agent-id> separator, so it can
			// never appear inside a bus id.
			name:    "bus id containing a dot",
			args:    []string{"-bus-id", "evil.bus"},
			errWant: "invalid -bus-id",
		},
		{
			name:    "bus id containing a space and a quote",
			args:    []string{"-bus-id", `bus id"x`},
			errWant: "invalid -bus-id",
		},
		{
			name:    "bus id too long",
			args:    []string{"-bus-id", strings.Repeat("b", 65)},
			errWant: "invalid -bus-id",
		},
		{
			name:    "stray positional argument",
			args:    []string{"serve"},
			errWant: `unexpected argument "serve"`,
		},
		{
			name:    "unknown flag",
			args:    []string{"-nope"},
			errWant: "flag provided but not defined",
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got, err := parseFlags("agent-bus", tt.args, io.Discard)
			if tt.errWant != "" {
				if err == nil {
					t.Fatalf("parseFlags(%q) = %+v, want error containing %q", tt.args, got, tt.errWant)
				}
				if !strings.Contains(err.Error(), tt.errWant) {
					t.Fatalf("parseFlags(%q) error = %q, want it to contain %q", tt.args, err, tt.errWant)
				}
				if got != (Config{}) {
					t.Errorf("parseFlags(%q) returned %+v alongside an error, want the zero Config", tt.args, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseFlags(%q) unexpected error: %v", tt.args, err)
			}
			if got != tt.want {
				t.Fatalf("parseFlags(%q) = %+v, want %+v", tt.args, got, tt.want)
			}
		})
	}
}

// TestParseFlagsHelp checks -h is reported as flag.ErrHelp (main exits 0 on it)
// rather than as a configuration error.
func TestParseFlagsHelp(t *testing.T) {
	t.Parallel()

	if _, err := parseFlags("agent-bus", []string{"-h"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("parseFlags(-h) error = %v, want flag.ErrHelp", err)
	}
}

// TestValidateNoBusIDOverride pins that validate() no longer validates a
// placeholder default id: with the ID epic wired in (internal/ids), the real
// bus id is minted and persisted from the data dir at run() time, so an
// unset -bus-id has nothing to validate here. This replaces the old
// TestValidateDefaultBusID, which asserted validateBusID(httpapi.DefaultBusID)
// and Config.resolveBusID() — both removed now that main.go delegates id
// validation to ids.ValidateBusID and no longer needs a placeholder resolver.
func TestValidateNoBusIDOverride(t *testing.T) {
	t.Parallel()

	cfg := Config{Listen: defaultListen, DataDir: defaultDataDir, PollTimeout: defaultPollTimeout, LivenessThreshold: hub.DefaultLivenessThreshold}
	if err := cfg.validate(); err != nil {
		t.Fatalf("validate() with no -bus-id = %v, want nil", err)
	}
}

// TestShutdownReleasesLongPoll is the regression guard for the ordering inside
// waitAndShutdown: the server-lifetime context MUST be cancelled before
// Shutdown, because Shutdown waits for active handlers and a parked long-poll
// only returns when its request context is done. If the two statements are
// swapped, Shutdown blocks for the whole shutdownGrace and this test fails on
// its own (much shorter) deadline instead of hanging the suite.
func TestShutdownReleasesLongPoll(t *testing.T) {
	// The bound must be well under shutdownGrace so a reversed ordering FAILS.
	const bound = 2 * time.Second
	if bound >= shutdownGrace {
		t.Fatalf("test bound %s must be well under shutdownGrace %s", bound, shutdownGrace)
	}

	rootCtx, cancelRoot := context.WithCancel(context.Background())
	defer cancelRoot()

	// Point the guard at the REAL GET /v1/wait surface, not a synthetic park:
	// the ordering below only matters for a handler that actually blocks in
	// hub.Wait until its request context is done. Build the same composition
	// the production root uses -- a real WAL, a real auth service and a real
	// hub -- so the request parks in handleWait.
	lg := logging.New(io.Discard, logging.LevelError)

	dir := t.TempDir()
	walLog, err := wal.Open(wal.LogOptions{Dir: dir, Logger: lg})
	if err != nil {
		t.Fatalf("opening the write-ahead log in %q: %v", dir, err)
	}
	t.Cleanup(func() {
		if err := walLog.Close(); err != nil {
			t.Errorf("closing the write-ahead log: %v", err)
		}
	})

	const busID = "bus-shutdown-poll"
	minter, err := ids.NewAgentIDMinter(busID, ids.NewNameSuffixes())
	if err != nil {
		t.Fatalf("building the agent id minter: %v", err)
	}
	roster := auth.NewMemoryRoster()
	svc, err := auth.NewService(auth.Options{Minter: minter, Roster: roster})
	if err != nil {
		t.Fatalf("building the auth service: %v", err)
	}

	h, err := hub.Open(hub.Options{
		BusID:   busID,
		DataDir: dir,
		Durable: walLog,
		Replay: func(fn func(wal.Committed) error) (wal.Recovered, error) {
			return wal.Replay(walLog.Path(), fn)
		},
		NextIndex:   walLog.Recovered().NextIndex,
		Roster:      hubRoster{roster: roster},
		Logger:      lg,
		PollTimeout: defaultPollTimeout,
	})
	if err != nil {
		t.Fatalf("opening the messaging hub: %v", err)
	}

	apiSrv := httpapi.New(httpapi.Options{
		Identity:    ids.BusIdentity(busID),
		Logger:      lg,
		Durable:     walLog,
		Auth:        svc,
		Hub:         h,
		PollTimeout: defaultPollTimeout,
	})

	// Enrol one agent and mint a live session the way a client does, so the
	// poll below carries a credential the real authMiddleware accepts.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generating the enrolment keypair: %v", err)
	}
	enrol, err := svc.Enrol(auth.EnrolRequest{
		Name:           "shutdown-poll",
		PublicKey:      pub,
		IdempotencyKey: "shutdown-poll-1",
	})
	if err != nil {
		t.Fatalf("enrolling the polling agent: %v", err)
	}
	chal, err := svc.BeginSession(enrol.AgentID)
	if err != nil {
		t.Fatalf("beginning a session for %q: %v", enrol.AgentID, err)
	}
	sig := ed25519.Sign(priv, []byte(auth.SessionSigningContext+chal.Token))
	if _, err := svc.CompleteSession(chal.Token, sig); err != nil {
		t.Fatalf("completing the session: %v", err)
	}

	srv := &http.Server{
		Handler:           apiSrv,
		BaseContext:       func(net.Listener) context.Context { return rootCtx },
		ReadHeaderTimeout: readHeaderTimeout,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(ln) }()

	// Park a request inside the real GET /v1/wait handler.
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		req, err := http.NewRequest(http.MethodGet,
			"http://"+ln.Addr().String()+httpapi.RouteWait+"?timeout=60", nil)
		if err != nil {
			t.Errorf("building the long-poll request: %v", err)
			return
		}
		req.Header.Set("Authorization", "Bearer "+chal.Token)
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}()

	// The real handler is parked once its waiter is registered in the hub.
	// Poll rather than wait on a synthetic channel: WaiterCount only rises
	// after the request has authenticated and entered hub.Wait.
	waitForWaiter(t, h, bound)

	sigCh := make(chan os.Signal, 1)
	sigCh <- syscall.SIGTERM

	done := make(chan error, 1)
	start := time.Now()
	go func() { done <- waitAndShutdown(lg, srv, cancelRoot, sigCh, serveErr) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waitAndShutdown() = %v, want nil", err)
		}
	case <-time.After(bound):
		t.Fatalf("waitAndShutdown did not return within %s: the parked long-poll was not released "+
			"before Shutdown (cancelRoot must run BEFORE srv.Shutdown)", bound)
	}

	select {
	case <-reqDone:
	case <-time.After(bound):
		t.Fatal("client request never completed after shutdown")
	}

	if elapsed := time.Since(start); elapsed >= bound {
		t.Fatalf("shutdown took %s, want well under the %s grace period", elapsed, shutdownGrace)
	}

	if n := h.WaiterCount(); n != 0 {
		t.Fatalf("hub still holds %d parked waiters after shutdown, want 0", n)
	}
}

// waitForWaiter polls the hub until a long-poll waiter is registered or the
// deadline expires. TestShutdownReleasesLongPoll needs this because the REAL
// GET /v1/wait handler has no synthetic channel to close: its only observable
// park signal is the waiter count inside the hub.
func waitForWaiter(t *testing.T, h *hub.Hub, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if h.WaiterCount() > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the real GET /v1/wait handler never registered a parked waiter within %s", timeout)
}

// TestRunRefusesALockedDataDir is the regression guard for the wiring in run():
// dirlock.Acquire must happen AFTER os.MkdirAll but BEFORE ids.LoadOrCreateBusID
// (DUR-8). It holds the lock itself, then calls run() and asserts run() fails
// fast with ErrLocked instead of blocking or proceeding. run() never reaches
// net.Listen here, so this cannot hang and binds no port.
func TestRunRefusesALockedDataDir(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lock, err := dirlock.Acquire(dir)
	if err != nil {
		t.Fatalf("dirlock.Acquire(%q) = %v, want a held lock to provoke run()'s refusal", dir, err)
	}
	defer lock.Release()

	cfg := Config{
		Listen:      "127.0.0.1:0",
		DataDir:     dir,
		PollTimeout: time.Second,
		LogLevel:    logging.LevelError,
	}

	err = run(cfg)
	if err == nil {
		t.Fatalf("run() with a pre-locked -data-dir %q = nil, want an error", dir)
	}
	if !errors.Is(err, dirlock.ErrLocked) {
		t.Fatalf("run() error = %v, want errors.Is(err, dirlock.ErrLocked)", err)
	}
	if !strings.Contains(err.Error(), dir) {
		t.Fatalf("run() error %q does not name the data dir %q", err.Error(), dir)
	}

	// Regression guard for DUR-9's "lock before wal.Open" ordering: if run()
	// ever moves the Acquire call after any data-dir I/O (e.g. after
	// ids.LoadOrCreateBusID or a future wal.Open), that I/O would happen before
	// the (correctly still-failing) lock check and leave extra files behind
	// even though we hold the lock throughout. The ONLY entry a refused run()
	// may have touched is the lock file itself, which already existed because
	// we created it above by acquiring the lock.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("os.ReadDir(%q) = %v", dir, err)
	}
	if len(entries) != 1 || entries[0].Name() != dirlock.LockFileName {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("data dir %q contains %v after a refused run(), want only %q; "+
			"a regression here means the data directory is read/written OUTSIDE the lock",
			dir, names, dirlock.LockFileName)
	}
}
