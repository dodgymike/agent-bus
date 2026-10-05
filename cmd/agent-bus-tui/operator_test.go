package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// fakeOpConn stands in for *client.Operator.
type fakeOpConn struct {
	mu    sync.Mutex
	calls int
	me    client.OperatorWhoAmI
	err   error
}

func (f *fakeOpConn) WhoAmI(context.Context) (client.OperatorWhoAmI, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.me, f.err
}
func (f *fakeOpConn) BusURL() string     { return "https://127.0.0.1:1" }
func (f *fakeOpConn) OperatorID() string { return "op:bus-x.alice-1" }
func (f *fakeOpConn) Warnings() []string { return nil }

// fakeMinter records every mint call and answers from a queue.
type fakeMinter struct {
	mu      sync.Mutex
	keys    []string
	labels  []string
	ttls    []time.Duration
	answers []fakeMintAnswer
}

type fakeMintAnswer struct {
	res opMintResult
	err error
}

func (f *fakeMinter) mint(_ context.Context, label string, ttl time.Duration, key string) (opMintResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys, f.labels, f.ttls = append(f.keys, key), append(f.labels, label), append(f.ttls, ttl)
	if len(f.answers) == 0 {
		return opMintResult{}, errors.New("fakeMinter: no answer queued")
	}
	a := f.answers[0]
	f.answers = f.answers[1:]
	return a.res, a.err
}

func (f *fakeMinter) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.keys)
}

// operatorHarness is a participant harness whose model has a configured
// operator view over fakes.
func operatorHarness(t *testing.T, conn opConn, mint opMintFunc) *harness {
	t.Helper()
	h := newHarness(t, newFake())
	h.m.op = operatorView{ctx: context.Background(), conn: conn, mint: mint}
	return h
}

func runeKey(s string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)} }

// holdsBytes walks v (unexported fields included) and reports whether any
// string or []byte inside it contains needle. Channels and funcs are not
// followed; pointers are followed once.
func holdsBytes(v reflect.Value, needle []byte, seen map[uintptr]bool, depth int) bool {
	if depth > 40 || !v.IsValid() {
		return false
	}
	switch v.Kind() {
	case reflect.String:
		return bytes.Contains([]byte(v.String()), needle)
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return bytes.Contains(v.Bytes(), needle)
		}
		for i := 0; i < v.Len(); i++ {
			if holdsBytes(v.Index(i), needle, seen, depth+1) {
				return true
			}
		}
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			if holdsBytes(v.Index(i), needle, seen, depth+1) {
				return true
			}
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if holdsBytes(v.Field(i), needle, seen, depth+1) {
				return true
			}
		}
	case reflect.Ptr:
		if v.IsNil() || seen[v.Pointer()] {
			return false
		}
		seen[v.Pointer()] = true
		return holdsBytes(v.Elem(), needle, seen, depth+1)
	case reflect.Interface:
		// The bus fakes, the operator connection and contexts are owned by
		// other goroutines (reading them would race) and never receive the
		// secret; everything else behind an interface is walked.
		if v.IsNil() {
			return false
		}
		for _, skip := range []reflect.Type{
			reflect.TypeOf((*busClient)(nil)).Elem(),
			reflect.TypeOf((*opConn)(nil)).Elem(),
			reflect.TypeOf((*context.Context)(nil)).Elem(),
		} {
			if v.Elem().Type().Implements(skip) {
				return false
			}
		}
		return holdsBytes(v.Elem(), needle, seen, depth+1)
	case reflect.Map:
		it := v.MapRange()
		for it.Next() {
			if holdsBytes(it.Key(), needle, seen, depth+1) || holdsBytes(it.Value(), needle, seen, depth+1) {
				return true
			}
		}
	}
	return false
}

func modelHolds(m model, needle string) bool {
	return holdsBytes(reflect.ValueOf(m), []byte(needle), map[uintptr]bool{}, 0)
}

const testSecret = "SECRET-7f3a9c-do-not-leak"

func testBlob() []byte {
	return []byte(`{"bus_id":"bus-x","bus_address":"https://127.0.0.1:1","bus_cert_fingerprint":"ab","invite_id":"inv-1","invite_secret":"` + testSecret + `"}`)
}

// TestTUIOperatorMint is ADMIN-10's proof: an operator mints an invite from
// the operator view; the secret is shown ONLY in the one-time panel, never in
// the status line, inbox or form error; dismissing clears it from the model
// (the bytes are zeroed, so no copy of the model keeps them); a saved file is
// 0600 and an existing path is refused; a failed mint retried with Enter
// reuses its idempotency key, a changed input does not; a retry the bus
// answers with secret_unavailable shows the revoke-and-mint-again guidance.
func TestTUIOperatorMint(t *testing.T) {
	t.Run("mint shows the secret once and dismiss clears it", func(t *testing.T) {
		conn := &fakeOpConn{me: client.OperatorWhoAmI{OperatorID: "op:bus-x.alice-1", ExpiresAt: time.Now().Add(time.Hour)}}
		fm := &fakeMinter{answers: []fakeMintAnswer{{res: opMintResult{
			// A hostile bus chooses these bytes: the escape must not reach the terminal.
			inviteID: "inv-1\x1b[2J", expiresAt: "2026-10-05T00:00:00Z", blob: testBlob(),
		}}}}
		h := operatorHarness(t, conn, fm.mint)

		h.key(runeKey("5"))
		if !h.m.op.active {
			t.Fatal("5 did not open the operator view")
		}
		h.until("whoami to answer", func(m model) bool { return m.op.who != nil })
		if v := h.m.View(); !strings.Contains(v, "connected to https://127.0.0.1:1 as operator op:bus-x.alice-1") || !strings.Contains(v, "m mint invite") {
			t.Fatalf("connected view missing status or mint key:\n%s", v)
		}

		h.key(runeKey("m"))
		h.typ("for ci")
		h.press(tea.KeyTab)
		h.typ("2h")
		h.press(tea.KeyEnter)
		h.until("the mint to answer", func(m model) bool { return m.op.mode == opSecret })
		if fm.labels[0] != "for ci" || fm.ttls[0] != 2*time.Hour || fm.keys[0] == "" {
			t.Fatalf("mint called with label %q ttl %v key %q", fm.labels[0], fm.ttls[0], fm.keys[0])
		}

		v := h.m.View()
		if !strings.Contains(strings.ReplaceAll(v, "\n", ""), testSecret) {
			t.Fatalf("the one-time panel does not show the secret:\n%s", v)
		}
		if strings.Contains(v, "\x1b[2J") {
			t.Fatalf("a bus-supplied escape sequence reached the screen:\n%q", v)
		}
		for what, s := range map[string]string{"participant status": h.m.p.status, "form error": h.m.op.formErr, "notice": h.m.op.notice, "last invite": h.m.op.lastInviteID} {
			if strings.Contains(s, testSecret) {
				t.Errorf("the secret is in the %s: %q", what, s)
			}
		}
		for _, e := range h.m.p.inbox {
			if bytes.Contains(e.body, []byte(testSecret)) {
				t.Errorf("the secret was appended to the inbox (scrollback)")
			}
		}

		// While the panel is open, stray keys do not leave it.
		for _, k := range []tea.KeyMsg{runeKey("q"), {Type: tea.KeyEsc}, runeKey("1"), runeKey("4"), {Type: tea.KeyTab}} {
			_, cmd := h.m.Update(k)
			if cmd != nil {
				if _, quit := cmd().(tea.QuitMsg); quit {
					t.Fatalf("key %q quit with the secret panel open", k.String())
				}
			}
			nm, _ := h.m.Update(k)
			h.m = nm.(model)
			if h.m.op.mode != opSecret || !h.m.op.active {
				t.Fatalf("key %q left the secret panel", k.String())
			}
		}

		// The walker must see the secret while the panel is open, or the
		// post-dismiss check below proves nothing.
		if !modelHolds(h.m, testSecret) {
			t.Fatal("holdsBytes cannot find the secret while the panel is open; the post-dismiss check would be vacuous")
		}
		backing := h.m.op.opSecret
		h.key(runeKey("x"))
		if h.m.op.opSecret != nil || h.m.op.mode != opBrowse {
			t.Fatalf("dismiss left the secret in the model (mode %v)", h.m.op.mode)
		}
		if bytes.Contains(backing, []byte(testSecret)) || len(bytes.Trim(backing, "\x00")) != 0 {
			t.Fatalf("dismiss did not zero the secret's bytes: %q", backing)
		}
		if strings.Contains(h.m.View(), testSecret) {
			t.Fatalf("the secret is still on screen after dismiss")
		}
		if modelHolds(h.m, testSecret) {
			t.Fatalf("the secret is still reachable from the model after dismiss")
		}
		if !strings.Contains(h.m.View(), "last invite: inv-1") {
			t.Fatalf("the invite id (safe) should stay on screen:\n%s", h.m.View())
		}
	})

	t.Run("save is exclusive and 0600", func(t *testing.T) {
		fm := &fakeMinter{answers: []fakeMintAnswer{{res: opMintResult{inviteID: "inv-2", expiresAt: "x", blob: testBlob()}}}}
		h := operatorHarness(t, &fakeOpConn{}, fm.mint)
		h.key(runeKey("5"))
		h.key(runeKey("m"))
		h.press(tea.KeyEnter)
		h.until("the mint to answer", func(m model) bool { return m.op.mode == opSecret })
		if fm.ttls[0] != 0 {
			t.Fatalf("empty TTL sent as %v, want 0 (bus default)", fm.ttls[0])
		}

		dir := t.TempDir()
		path := filepath.Join(dir, "invite.json")
		h.key(runeKey("s"))
		h.typ(path)
		h.press(tea.KeyEnter)
		if h.m.op.saveErr != "" {
			t.Fatalf("save failed: %s", h.m.op.saveErr)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("saved file mode %v, want 0600", fi.Mode().Perm())
		}
		got, _ := os.ReadFile(path)
		if !bytes.Equal(bytes.TrimSpace(got), testBlob()) {
			t.Fatalf("saved content %q, want the blob", got)
		}
		if !strings.Contains(h.m.View(), "saved to "+path) {
			t.Fatalf("view does not confirm the save:\n%s", h.m.View())
		}

		// Saving again to the same path is refused and leaves the file alone.
		if err := os.WriteFile(path, []byte("operator's own file"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.key(runeKey("s"))
		h.typ(path)
		h.press(tea.KeyEnter)
		if !strings.Contains(h.m.op.saveErr, "refusing to overwrite") {
			t.Fatalf("an existing path was not refused: %q", h.m.op.saveErr)
		}
		if strings.Contains(h.m.op.saveErr, testSecret) {
			t.Fatalf("the save error carries the secret")
		}
		if got, _ := os.ReadFile(path); string(got) != "operator's own file" {
			t.Fatalf("an existing file was overwritten: %q", got)
		}
		// A symlink at the path is an existing path too.
		link := filepath.Join(dir, "link.json")
		if err := os.Symlink(filepath.Join(dir, "target-does-not-exist"), link); err != nil {
			t.Fatal(err)
		}
		h.press(tea.KeyEsc)
		h.key(runeKey("s"))
		h.typ(link)
		h.press(tea.KeyEnter)
		if h.m.op.saveErr == "" {
			t.Fatalf("a symlink path was written through")
		}
		if _, err := os.Stat(filepath.Join(dir, "target-does-not-exist")); err == nil {
			t.Fatalf("the save followed a symlink")
		}
	})

	t.Run("a failed mint retries with the same key; an edit gets a new one", func(t *testing.T) {
		netErr := &client.Error{Kind: client.KindNetwork, Op: "operator invite mint", Message: "connection reset"}
		fm := &fakeMinter{answers: []fakeMintAnswer{
			{err: netErr},
			{err: netErr},
			{err: netErr},
		}}
		h := operatorHarness(t, &fakeOpConn{}, fm.mint)
		h.key(runeKey("5"))
		h.key(runeKey("m"))
		h.typ("a")
		h.press(tea.KeyEnter)
		h.until("the first attempt to fail", func(m model) bool { return !m.op.minting && m.op.formErr != "" })
		if !strings.Contains(h.m.op.formErr, "Enter retries the SAME request") {
			t.Fatalf("failure text does not explain the retry: %q", h.m.op.formErr)
		}
		h.press(tea.KeyEnter)
		h.until("the retry to fail", func(m model) bool { return fm.count() == 2 && !m.op.minting })
		if fm.keys[0] != fm.keys[1] {
			t.Fatalf("a retry of the same request used a new key: %q then %q", fm.keys[0], fm.keys[1])
		}
		h.typ("b")
		h.press(tea.KeyEnter)
		h.until("the edited request to fail", func(m model) bool { return fm.count() == 3 && !m.op.minting })
		if fm.keys[2] == fm.keys[1] {
			t.Fatalf("an edited request reused the old key %q (same key + different payload is a protocol violation)", fm.keys[2])
		}
	})

	t.Run("409 sentinels: key reused drops the key, in flight keeps it", func(t *testing.T) {
		reused := &client.Error{Kind: client.KindRejected, Op: "operator invite mint", Status: 409, Message: "key reused", Err: client.ErrInviteMintKeyReused}
		inFlight := &client.Error{Kind: client.KindRejected, Op: "operator invite mint", Status: 409, Message: "in progress", Err: client.ErrInviteMintInFlight}
		bad := &client.Error{Kind: client.KindRejected, Op: "operator invite mint", Status: 400, Message: "label must be at most 128 bytes", Remedy: "correct the label or ttl and try again; nothing was minted"}
		fm := &fakeMinter{answers: []fakeMintAnswer{{err: inFlight}, {err: reused}, {err: bad}}}
		h := operatorHarness(t, &fakeOpConn{}, fm.mint)
		h.key(runeKey("5"))
		h.key(runeKey("m"))
		h.press(tea.KeyEnter)
		h.until("in-flight refusal", func(m model) bool { return fm.count() == 1 && !m.op.minting })
		if !strings.Contains(h.m.op.formErr, "still processing") || !strings.Contains(h.m.op.formErr, "SAME request") {
			t.Fatalf("in-flight text: %q", h.m.op.formErr)
		}
		h.press(tea.KeyEnter)
		h.until("key-reused refusal", func(m model) bool { return fm.count() == 2 && !m.op.minting })
		if fm.keys[1] != fm.keys[0] {
			t.Fatalf("in-flight retry changed the key")
		}
		if !strings.Contains(h.m.op.formErr, "nothing was minted") || !strings.Contains(h.m.op.formErr, "new key") {
			t.Fatalf("key-reused text: %q", h.m.op.formErr)
		}
		h.press(tea.KeyEnter)
		h.until("bad-input refusal", func(m model) bool { return fm.count() == 3 && !m.op.minting })
		if fm.keys[2] == fm.keys[1] {
			t.Fatalf("after key-reused the same key was sent again")
		}
		if strings.Contains(h.m.op.formErr, "SAME request") || !strings.Contains(h.m.op.formErr, "correct the label") {
			t.Fatalf("a 400 should not invite a same-request retry: %q", h.m.op.formErr)
		}
	})

	t.Run("secret_unavailable shows guidance and no panel", func(t *testing.T) {
		fm := &fakeMinter{answers: []fakeMintAnswer{{res: opMintResult{inviteID: "inv-9", expiresAt: "2026-10-05T00:00:00Z", secretUnavailable: true}}}}
		h := operatorHarness(t, &fakeOpConn{}, fm.mint)
		h.key(runeKey("5"))
		h.key(runeKey("m"))
		h.press(tea.KeyEnter)
		h.until("the mint to answer", func(m model) bool { return !m.op.minting && m.op.notice != "" })
		if h.m.op.mode == opSecret || h.m.op.opSecret != nil {
			t.Fatalf("a secret_unavailable answer opened the secret panel")
		}
		v := h.m.View()
		for _, want := range []string{"no longer holds its secret", "Revoke invite inv-9", "mint again", "No second invite was minted"} {
			if !strings.Contains(v, want) {
				t.Errorf("guidance missing %q:\n%s", want, v)
			}
		}
	})

	t.Run("bad inputs are refused before a round trip", func(t *testing.T) {
		fm := &fakeMinter{}
		h := operatorHarness(t, &fakeOpConn{}, fm.mint)
		h.key(runeKey("5"))
		h.key(runeKey("m"))
		h.press(tea.KeyTab)
		h.typ("1.5s")
		h.press(tea.KeyEnter)
		if fm.count() != 0 || !strings.Contains(h.m.op.formErr, "TTL must be") {
			t.Fatalf("a fractional TTL was sent (calls %d, err %q)", fm.count(), h.m.op.formErr)
		}
	})
}

// TestTUIOperatorSetupOnly: with no operator identity configured the view
// shows the setup commands and offers no action.
func TestTUIOperatorSetupOnly(t *testing.T) {
	agentDir := t.TempDir()
	m, err := newModel(func(k string) (string, bool) {
		if k == client.EnvIdentityDir {
			return agentDir, true
		}
		return "", false
	})
	if err != nil {
		t.Fatal(err)
	}
	defer m.stop()
	if !m.op.unconfigured || m.op.conn != nil || m.op.mint != nil {
		t.Fatalf("no operator settings, yet the view is configured: %+v", m.op)
	}
	nm, cmd := m.Update(runeKey("5"))
	m = nm.(model)
	if cmd != nil {
		t.Fatalf("opening an unconfigured view made a call")
	}
	v := m.View()
	for _, want := range []string{"No operator identity is configured", "agent-bus operator keygen -identity-dir", "agent-bus operator add", envOperatorIdentityDir, envOperatorFingerprint, "-" + flagOperatorIdentityDir} {
		if !strings.Contains(v, want) {
			t.Errorf("setup view missing %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "m mint") || strings.Contains(v, "r reconnect") {
		t.Errorf("the unconfigured view offers an action:\n%s", v)
	}
	nm, _ = m.Update(runeKey("m"))
	m = nm.(model)
	if m.op.mode != opBrowse {
		t.Fatalf("m opened a mint form with no operator configured")
	}
	// The other views still work: 1 returns to the inbox, 4 opens the monitor.
	nm, _ = m.Update(runeKey("4"))
	m = nm.(model)
	if m.op.active || !m.mon.active {
		t.Fatalf("4 from the operator view did not open the monitor")
	}
	nm, _ = m.Update(runeKey("5"))
	m = nm.(model)
	if !m.op.active || m.mon.active {
		t.Fatalf("5 from the monitor did not open the operator view")
	}
	nm, _ = m.Update(runeKey("2"))
	m = nm.(model)
	if m.op.active || m.p.view != viewAgents {
		t.Fatalf("2 from the operator view did not return to the agents view")
	}
}

// TestTUIOperatorConfig covers the settings resolution: a partial set, the
// agent identity directory reused, flags over env, and the run() flag parser.
func TestTUIOperatorConfig(t *testing.T) {
	agentDir := t.TempDir()
	fp := strings.Repeat("ab", 32)

	t.Run("partial settings name the missing one", func(t *testing.T) {
		ov := newOperatorView(context.Background(), operatorSettings{identityDir: t.TempDir()}, agentDir)
		if ov.conn != nil || !strings.Contains(ov.problem, "-"+flagOperatorURL) || !strings.Contains(ov.problem, envOperatorURL) {
			t.Fatalf("problem = %q", ov.problem)
		}
	})

	t.Run("the agent identity directory is refused", func(t *testing.T) {
		link := filepath.Join(t.TempDir(), "same")
		if err := os.Symlink(agentDir, link); err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{agentDir, agentDir + "/", link} {
			ov := newOperatorView(context.Background(), operatorSettings{identityDir: dir, busURL: "https://127.0.0.1:1", pins: []string{fp}, operatorID: "op:bus-x.alice-1"}, agentDir)
			if ov.conn != nil || !strings.Contains(ov.problem, "is the agent identity directory") {
				t.Errorf("dir %q: problem = %q", dir, ov.problem)
			}
		}
	})

	t.Run("an empty operator directory is reported, not crashed on", func(t *testing.T) {
		ov := newOperatorView(context.Background(), operatorSettings{identityDir: t.TempDir(), busURL: "https://127.0.0.1:1", pins: []string{fp}, operatorID: "op:bus-x.alice-1"}, agentDir)
		if ov.conn != nil || ov.problem == "" {
			t.Fatalf("an empty operator directory was accepted")
		}
		v, _ := (&ov).rows(agentDir, 200)
		if !strings.Contains(strings.Join(v, "\n"), "not usable") {
			t.Fatalf("rows = %q", v)
		}
	})

	t.Run("flags win over env; both spellings parse", func(t *testing.T) {
		env := map[string]string{
			client.EnvIdentityDir:  agentDir,
			envOperatorIdentityDir: "/env/should/lose",
			envOperatorURL:         "https://127.0.0.1:2",
			envOperatorFingerprint: fp,
			envOperatorID:          "op:bus-x.env-1",
		}
		lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
		var got model
		start := func(tm tea.Model) error { got = tm.(model); return nil }
		var out, errOut bytes.Buffer
		code := run([]string{"--operator-identity-dir=" + agentDir, "-operator-id", "op:bus-x.flag-1"}, &out, &errOut, lookup, start)
		if code != exitOK {
			t.Fatalf("exit %d: %s", code, errOut.String())
		}
		// The flag's directory (the agent's) wins over the env's, and is refused.
		if !strings.Contains(got.op.problem, "is the agent identity directory") {
			t.Fatalf("flag did not win over env: problem = %q", got.op.problem)
		}
	})

	t.Run("a flag without a value is a usage error", func(t *testing.T) {
		var out, errOut bytes.Buffer
		never := func(tea.Model) error { t.Fatal("program started"); return nil }
		if code := run([]string{"-operator-id"}, &out, &errOut, noEnv, never); code != exitUsage {
			t.Fatalf("exit %d, want %d", code, exitUsage)
		}
	})
}

// TestTUIOperatorConnectionStatus: a pin failure shows the operator remedy,
// never the client's agent-plane `agent-busctl pin add <presented>`.
func TestTUIOperatorConnectionStatus(t *testing.T) {
	presented := strings.Repeat("cd", 32)
	pinErr := &client.Error{Kind: client.KindNetwork, Op: "operator whoami",
		Message: "the bus's certificate does not match the pinned fingerprint\x1b]0;pwned\x07",
		Remedy:  "agent-busctl pin add " + presented, Err: client.ErrBusFingerprintMismatch}
	h := operatorHarness(t, &fakeOpConn{err: pinErr}, nil)
	h.key(runeKey("5"))
	h.until("whoami to fail", func(m model) bool { return m.op.whoErr != "" })
	v := h.m.View()
	if !strings.Contains(v, "NOT connected") || !strings.Contains(v, "OUT OF BAND") {
		t.Fatalf("pin failure view:\n%s", v)
	}
	if strings.Contains(v, presented) || strings.Contains(v, "agent-busctl pin add") {
		t.Fatalf("the view offers the presented fingerprint as a command:\n%s", v)
	}
	if strings.Contains(v, "\x1b]0;") {
		t.Fatalf("a control sequence from the error reached the screen: %q", v)
	}
	if strings.Contains(v, "m mint") {
		t.Fatalf("a build without a mint function offers mint:\n%s", v)
	}
}

// TestTUIOperatorMintInFlightHoldsTheView: while a mint is outstanding, Esc
// does not leave the form, so the answer (which may carry the secret) cannot
// arrive with the view closed.
func TestTUIOperatorMintInFlightHoldsTheView(t *testing.T) {
	release := make(chan struct{})
	mint := func(ctx context.Context, label string, ttl time.Duration, key string) (opMintResult, error) {
		<-release
		return opMintResult{inviteID: "inv-3", expiresAt: "x", blob: testBlob()}, nil
	}
	h := operatorHarness(t, &fakeOpConn{}, mint)
	h.key(runeKey("5"))
	h.key(runeKey("m"))
	h.press(tea.KeyEnter)
	if !h.m.op.minting {
		t.Fatal("mint not in flight")
	}
	h.press(tea.KeyEsc)
	h.key(runeKey("1"))
	if h.m.op.mode != opForm || !h.m.op.active {
		t.Fatalf("left the form with a mint in flight (mode %v active %v)", h.m.op.mode, h.m.op.active)
	}
	close(release)
	h.until("the mint to answer", func(m model) bool { return m.op.mode == opSecret })
	if !h.m.op.active {
		t.Fatal("the secret arrived with the view closed")
	}
	h.key(runeKey("x"))
}

// TestTUIRunProgramClearsTheFinalSecret: quitting with the secret panel open
// (Ctrl-C) leaves the secret only in bubbletea's final model, which
// runProgram must clear; the starting model's stop() cannot see it.
func TestTUIRunProgramClearsTheFinalSecret(t *testing.T) {
	h := operatorHarness(t, &fakeOpConn{}, nil)
	h.m.op.active, h.m.op.mode = true, opSecret
	h.m.op.opSecret = testBlob()
	backing := h.m.op.opSecret

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out bytes.Buffer
	p := tea.NewProgram(h.m, tea.WithInput(strings.NewReader("\x03")), tea.WithOutput(&out), tea.WithContext(ctx))
	if err := runProgram(p); err != nil {
		t.Fatalf("program did not quit cleanly on Ctrl-C: %v", err)
	}
	if bytes.Contains(backing, []byte(testSecret)) || len(bytes.Trim(backing, "\x00")) != 0 {
		t.Fatalf("the final model's secret was not cleared on exit: %q", backing)
	}
}

// TestTUIOperatorMintRetryWarnings covers two ADMIN-10 follow-ups fixed with
// INVMINT-11: the retry text says a same-key retry may return the invite
// WITHOUT its secret, and editing the label/TTL after an inconclusive failure
// warns that the earlier attempt may have minted and will not be retried
// (restoring the inputs clears the warning and keeps the key). A conclusive
// refusal (400) does not warn.
func TestTUIOperatorMintRetryWarnings(t *testing.T) {
	netErr := &client.Error{Kind: client.KindNetwork, Op: "operator invite mint", Message: "connection reset"}
	bad := &client.Error{Kind: client.KindRejected, Op: "operator invite mint", Status: 400, Message: "bad label"}
	fm := &fakeMinter{answers: []fakeMintAnswer{{err: netErr}, {err: netErr}, {err: bad}}}
	h := operatorHarness(t, &fakeOpConn{}, fm.mint)
	h.key(runeKey("5"))
	h.key(runeKey("m"))
	h.typ("a")
	h.press(tea.KeyEnter)
	h.until("the network failure", func(m model) bool { return fm.count() == 1 && !m.op.minting })
	if !strings.Contains(h.m.op.formErr, "without its secret") {
		t.Fatalf("retry text does not say the invite may come back without its secret: %q", h.m.op.formErr)
	}
	h.typ("b")
	if !strings.Contains(h.m.op.formErr, "may already have minted") || !strings.Contains(h.m.op.formErr, "not retried") {
		t.Fatalf("editing after an inconclusive failure did not warn: %q", h.m.op.formErr)
	}
	h.press(tea.KeyBackspace)
	if h.m.op.formErr == editWarning {
		t.Fatalf("restoring the inputs left the warning up")
	}
	h.press(tea.KeyEnter)
	h.until("the retry", func(m model) bool { return fm.count() == 2 && !m.op.minting })
	if fm.keys[1] != fm.keys[0] {
		t.Fatalf("restored inputs did not retry with the same key")
	}

	// After a conclusive refusal an edit carries no warning.
	h.typ("c")
	h.press(tea.KeyEnter)
	h.until("the 400", func(m model) bool { return fm.count() == 3 && !m.op.minting })
	h.typ("d")
	if strings.Contains(h.m.op.formErr, "may already have minted") {
		t.Fatalf("an edit after a conclusive refusal warned: %q", h.m.op.formErr)
	}
}
