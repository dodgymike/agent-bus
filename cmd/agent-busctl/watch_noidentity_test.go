package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// `watch --signal` with no enrolled identity (the plugin monitor in a
// project nobody has joined). The monitor prints nothing on stdout, stays
// running, does not create the store directory, and starts watching once an
// identity appears. Plain `watch` still exits 3.
//
// These tests set XDG_CONFIG_HOME and HOME with t.Setenv and change
// watchIdentityPollInterval, so they are NOT parallel.

// noIdentityScope points the default store at a fresh directory and returns a
// project directory and the --project-scope store it selects.
func noIdentityScope(t *testing.T) (project, scoped string) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	project = t.TempDir()
	scoped, err := client.ProjectScopeDir(project)
	if err != nil {
		t.Fatalf("ProjectScopeDir: %v", err)
	}
	return project, scoped
}

func shortIdentityPoll(t *testing.T) {
	t.Helper()
	old := watchIdentityPollInterval
	watchIdentityPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { watchIdentityPollInterval = old })
}

// startWatch runs the CLI in a goroutine and returns its buffers and a
// channel that receives the exit code.
func startWatch(ctx context.Context, args ...string) (stdout, stderr *syncBuffer, done chan int) {
	stdout, stderr = &syncBuffer{}, &syncBuffer{}
	done = make(chan int, 1)
	go func() {
		done <- runWithTTY(ctx, args, strings.NewReader(""), stdout, stderr, emptyEnv, false, false)
	}()
	return stdout, stderr, done
}

func waitExit(t *testing.T, done chan int, stdout, stderr *syncBuffer) int {
	t.Helper()
	select {
	case code := <-done:
		return code
	case <-time.After(10 * time.Second):
		t.Fatalf("watch did not exit within 10s of cancel\nstdout: %q\nstderr: %q", stdout.String(), stderr.String())
		return -1
	}
}

func assertNoDir(t *testing.T, dir string) {
	t.Helper()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("store directory %s exists (stat err %v); watch --signal must not create it", dir, err)
	}
}

// TestWatchNoIdentitySignalWaitsSilently: no store directory at all.
func TestWatchNoIdentitySignalWaitsSilently(t *testing.T) {
	project, scoped := noIdentityScope(t)
	shortIdentityPoll(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdout, stderr, done := startWatch(ctx, "--project-scope", project, "watch", "--signal", "--poll-timeout", "5s")

	// Ten poll intervals.
	select {
	case code := <-done:
		t.Fatalf("watch --signal exited %d with no identity; it must keep waiting\nstdout: %q\nstderr: %q", code, stdout.String(), stderr.String())
	case <-time.After(10 * watchIdentityPollInterval):
	}
	if got := stdout.String(); got != "" {
		t.Fatalf("stdout = %q while waiting for an identity; want nothing", got)
	}
	assertNoDir(t, scoped)
	assertNoDir(t, filepath.Dir(scoped))

	cancel()
	if code := waitExit(t, done, stdout, stderr); code != client.ExitOK {
		t.Fatalf("exit = %d after cancel, want 0\nstderr: %q", code, stderr.String())
	}
	if got := stdout.String(); got != "" {
		t.Fatalf("stdout = %q after cancel; want nothing", got)
	}
	assertNoDir(t, scoped)
}

// TestWatchNoIdentitySignalEmptyStoreWaits: the store directory exists but
// holds no identity.
func TestWatchNoIdentitySignalEmptyStoreWaits(t *testing.T) {
	project, scoped := noIdentityScope(t)
	shortIdentityPoll(t)
	if err := os.MkdirAll(scoped, 0o700); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdout, stderr, done := startWatch(ctx, "--project-scope", project, "watch", "--signal", "--poll-timeout", "5s")
	select {
	case code := <-done:
		t.Fatalf("watch --signal exited %d on an empty store; it must keep waiting\nstdout: %q\nstderr: %q", code, stdout.String(), stderr.String())
	case <-time.After(10 * watchIdentityPollInterval):
	}
	if got := stdout.String(); got != "" {
		t.Fatalf("stdout = %q while waiting for an identity; want nothing", got)
	}
	cancel()
	if code := waitExit(t, done, stdout, stderr); code != client.ExitOK {
		t.Fatalf("exit = %d after cancel, want 0\nstderr: %q", code, stderr.String())
	}
}

// TestWatchNoIdentitySignalStartsWhenEnrolled: an identity appears while the
// monitor waits (the user ran /agent-bus:join). The same process starts
// watching and wakes on an allowlisted, pinned sender. Run with the store
// directory absent, and with it present but empty (the client is then built
// before the credential file exists, and must be re-opened so the file's mode
// is checked).
func TestWatchNoIdentitySignalStartsWhenEnrolled(t *testing.T) {
	for _, emptyDir := range []bool{false, true} {
		name := "dir absent"
		if emptyDir {
			name = "dir empty"
		}
		t.Run(name, func(t *testing.T) { watchStartsWhenEnrolled(t, emptyDir) })
	}
}

func watchStartsWhenEnrolled(t *testing.T, emptyDir bool) {
	project, scoped := noIdentityScope(t)
	shortIdentityPoll(t)
	if emptyDir {
		// rename(2) replaces an empty directory.
		if err := os.MkdirAll(scoped, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	bus := signalBus(t, []client.Message{sigMessage(1, sigAllowed)})
	bus.mu.Lock()
	bus.PinDirs = append(bus.PinDirs, scoped)
	bus.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stdout, stderr, done := startWatch(ctx, "--project-scope", project, "--bus", bus.srv.URL,
		"watch", "--signal", "--poll-timeout", "5s")

	select {
	case code := <-done:
		t.Fatalf("watch --signal exited %d before an identity existed\nstdout: %q\nstderr: %q", code, stdout.String(), stderr.String())
	case <-time.After(5 * watchIdentityPollInterval):
	}
	if got := stdout.String(); got != "" {
		t.Fatalf("stdout = %q before an identity existed; want nothing", got)
	}

	// Build the complete store elsewhere, then move it into place in one
	// rename, so the watch never sees a credential without its cursor and
	// allowlist.
	staging := filepath.Join(t.TempDir(), "store")
	copyStoreFiles(t, bus.Dir, staging)
	seedSignalStore(t, staging, true)
	// A loose credential-file mode must still be tightened and warned about,
	// although the file appeared after the store directory was opened.
	if err := os.Chmod(filepath.Join(staging, "identities.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(scoped), 0o700); err != nil {
		t.Fatal(err)
	}
	if !emptyDir {
		if err := os.Rename(staging, scoped); err != nil {
			t.Fatal(err)
		}
	} else {
		// The waiting client may already have written files into the
		// directory. Move each staged entry in, the credential file last.
		entries, err := os.ReadDir(staging)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if e.Name() == "identities.json" {
				continue
			}
			dst := filepath.Join(scoped, e.Name())
			_ = os.RemoveAll(dst)
			if err := os.Rename(filepath.Join(staging, e.Name()), dst); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Rename(filepath.Join(staging, "identities.json"), filepath.Join(scoped, "identities.json")); err != nil {
			t.Fatal(err)
		}
	}

	want := "agent-bus: 1 new message(s) from " + sigAllowed + ". Run agent-busctl inbox --wake-read to read them.\n"
	deadline := time.Now().Add(10 * time.Second)
	for stdout.String() != want && time.Now().Before(deadline) {
		select {
		case code := <-done:
			t.Fatalf("watch exited %d after the identity appeared\nstdout: %q\nstderr: %q", code, stdout.String(), stderr.String())
		case <-time.After(20 * time.Millisecond):
		}
	}
	if got := stdout.String(); got != want {
		t.Fatalf("stdout = %q, want the wake line %q\nstderr: %q", got, want, stderr.String())
	}
	if !strings.Contains(stderr.String(), "readable by other local users") {
		t.Fatalf("no warning about the 0644 credential file on stderr: %q", stderr.String())
	}
	if fi, err := os.Stat(filepath.Join(scoped, "identities.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("credential file mode not tightened: %v %v", fi.Mode(), err)
	}
	cancel()
	if code := waitExit(t, done, stdout, stderr); code != client.ExitOK {
		t.Fatalf("exit = %d after cancel, want 0\nstderr: %q", code, stderr.String())
	}
}

// TestWatchNoIdentitySignalForBounds: --for still bounds the run. With no
// identity by then it exits 3 (no usable identity), stdout empty, no store
// directory created.
func TestWatchNoIdentitySignalForBounds(t *testing.T) {
	project, scoped := noIdentityScope(t)
	shortIdentityPoll(t)

	stdout, stderr, done := startWatch(context.Background(), "--project-scope", project, "watch", "--signal", "--for", "200ms", "--poll-timeout", "5s")
	start := time.Now()
	code := waitExit(t, done, stdout, stderr)
	if code != client.ExitConfig {
		t.Fatalf("exit = %d, want %d\nstderr: %q", code, client.ExitConfig, stderr.String())
	}
	if el := time.Since(start); el < 150*time.Millisecond {
		t.Fatalf("watch --signal --for 200ms exited after %s; it must wait for the identity until --for elapses", el)
	}
	if got := stdout.String(); got != "" {
		t.Fatalf("stdout = %q; want nothing", got)
	}
	if !strings.Contains(stderr.String(), "no identity has been enrolled") {
		t.Fatalf("stderr does not say no identity was enrolled: %q", stderr.String())
	}
	assertNoDir(t, scoped)
}

// TestWatchNoIdentityRemedyMatchesStore: the --for-elapsed error repeats the
// store's no-identity remedy; the two must not drift apart.
func TestWatchNoIdentityRemedyMatchesStore(t *testing.T) {
	s, err := client.OpenStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, rerr := s.Resolve("")
	ce, ok := rerr.(*client.Error)
	if !ok {
		t.Fatalf("Resolve on an empty store: %v, want *client.Error", rerr)
	}
	if ce.Remedy != signalNoIdentityRemedy {
		t.Fatalf("store remedy %q != watch remedy %q", ce.Remedy, signalNoIdentityRemedy)
	}
}

// TestWatchNoIdentitySignalOtherErrorsExit: only "no identity has been
// enrolled" waits. Each case must exit promptly with its own code, print
// nothing on stdout, and (for the empty-store cases) create no store.
func TestWatchNoIdentitySignalOtherErrorsExit(t *testing.T) {
	project, scoped := noIdentityScope(t)
	shortIdentityPoll(t)

	// A store with an identity but none selected.
	bus := signalBus(t)
	unselected := filepath.Join(t.TempDir(), "unselected")
	copyStoreFiles(t, bus.Dir, unselected)
	idPath := filepath.Join(unselected, "identities.json")
	raw, err := os.ReadFile(idPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	doc["current"] = ""
	if raw, err = json.Marshal(doc); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(idPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	elsewhere := t.TempDir()
	cases := []struct {
		name     string
		env      map[string]string
		args     []string
		want     int
		inStderr string
	}{
		{"identities but none selected", nil,
			[]string{"--identity", unselected, "watch", "--signal"}, client.ExitConfig, "no identity is selected"},
		{"project-scope conflicts with AGENT_BUS_IDENTITY", map[string]string{client.EnvIdentityDir: elsewhere},
			[]string{"--project-scope", project, "watch", "--signal"}, client.ExitUsage, "names a different store"},
		{"project-scope with --identity", nil,
			[]string{"--project-scope", project, "--identity", elsewhere, "watch", "--signal"}, client.ExitUsage, "both choose the credential store"},
		{"whitespace-only AGENT_BUS_IDENTITY", map[string]string{client.EnvIdentityDir: "   "},
			[]string{"watch", "--signal"}, client.ExitUsage, "no credential store directory"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lookup := func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok }
			stdout, stderr := &syncBuffer{}, &syncBuffer{}
			done := make(chan int, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			go func() {
				done <- runWithTTY(ctx, tc.args, strings.NewReader(""), stdout, stderr, lookup, false, false)
			}()
			var code int
			select {
			case code = <-done:
			case <-time.After(5 * time.Second):
				cancel()
				<-done
				t.Fatalf("watch --signal kept waiting; want exit %d\nstderr: %q", tc.want, stderr.String())
			}
			if code != tc.want {
				t.Fatalf("exit = %d, want %d\nstderr: %q", code, tc.want, stderr.String())
			}
			if got := stdout.String(); got != "" {
				t.Fatalf("stdout = %q; want nothing", got)
			}
			if tc.inStderr != "" && !strings.Contains(stderr.String(), tc.inStderr) {
				t.Fatalf("stderr %q does not contain %q", stderr.String(), tc.inStderr)
			}
		})
	}
	assertNoDir(t, scoped)
}

// TestWatchNoIdentityPlainExits3: without --signal nothing changes.
func TestWatchNoIdentityPlainExits3(t *testing.T) {
	project, _ := noIdentityScope(t)
	shortIdentityPoll(t)

	stdout, stderr, done := startWatch(context.Background(), "--project-scope", project, "watch", "--for", "5s")
	code := waitExit(t, done, stdout, stderr)
	if code != client.ExitConfig {
		t.Fatalf("exit = %d, want %d\nstdout: %q\nstderr: %q", code, client.ExitConfig, stdout.String(), stderr.String())
	}
	if !strings.Contains(stderr.String(), "no identity has been enrolled") {
		t.Fatalf("stderr does not say no identity was enrolled: %q", stderr.String())
	}
}
