package main

// INVMINT-10: `agent-bus operator whoami`, the first ONLINE operator command,
// proven against the COMPILED binary and a REAL running bus.
//
// runOperatorCommand is callable in process, but the acceptance bar is the
// path an operator's shell takes: argv dispatch in main(), the flag and env
// parsing in operator_online.go, client.NewOperator's pinned mutual TLS, and
// the server's operator session routes (INVMINT-8). Only the compiled binary
// exercises all four.

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/buscert"
)

// msgOperatorSessionActivated is the server's log line for a COMPLETED operator
// handshake (INVMINT-8). Counting it is how this test observes the server-side
// session count without an admin route to ask.
const msgOperatorSessionActivated = "operator session activated"

// runBinaryEnv is runBinary with extra environment variables. runBinary passes
// only PATH and HOME on purpose; the env fallbacks need a way in.
func runBinaryEnv(t *testing.T, bin string, env []string, args ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr strings.Builder
	cmd := exec.Command(bin, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, env...)
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", bin, err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			var ee *exec.ExitError
			if !asExitError(err, &ee) {
				t.Fatalf("running %s %s: %v\nstderr: %s", bin, strings.Join(args, " "), err, stderr.String())
			}
			return stdout.String(), stderr.String(), ee.ExitCode()
		}
		return stdout.String(), stderr.String(), 0
	case <-time.After(shutdownTimeout):
		_ = cmd.Process.Kill()
		t.Fatalf("%s %s did not exit within %s", bin, strings.Join(args, " "), shutdownTimeout)
	}
	return "", "", 0
}

// countLinesAll counts the server's stderr lines containing every one of wants.
func countLinesAll(lines []string, wants ...string) int {
	n := 0
next:
	for _, l := range lines {
		for _, w := range wants {
			if !strings.Contains(l, w) {
				continue next
			}
		}
		n++
	}
	return n
}

// TestOperatorWhoamiOnline is INVMINT-10's acceptance test:
// keygen -> add (bus stopped) -> start -> whoami, and every documented failure
// code a caller branches on.
func TestOperatorWhoamiOnline(t *testing.T) {
	bin := buildAgentBusBinary(t)
	dir, busID := operatorDataDir(t)

	// The fingerprint the bus will serve, read independently of the CLI so the
	// value `add` prints is checked against the truth, not against itself.
	material, err := buscert.LoadOrCreate(dir, buscert.Options{BusID: busID})
	if err != nil || material.Generated() {
		t.Fatalf("loading the fixture's bus certificate: generated=%v err=%v", material != nil && material.Generated(), err)
	}
	wantBusFP := material.Fingerprint().String()

	// Every line either binary prints, collected for the token-leak check.
	var printed []string
	run := func(env []string, args ...string) (string, string, int) {
		t.Helper()
		out, errOut, code := runBinaryEnv(t, bin, env, args...)
		printed = append(printed, out, errOut)
		return out, errOut, code
	}

	// --- keygen, on the "operator's machine" ---
	identityDir := filepath.Join(t.TempDir(), "operator-identity")
	out, errOut, code := run(nil, "operator", "keygen", "-identity-dir", identityDir, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator keygen exit = %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	var kg operatorKeygenResult
	if err := json.Unmarshal([]byte(out), &kg); err != nil {
		t.Fatalf("keygen --json: %v\n%s", err, out)
	}

	// --- add, with the bus STOPPED ---
	out, errOut, code = run(nil, "operator", "add", "-data-dir", dir, "-name", "online",
		"-auth-pub", kg.AuthPublicKey, "-cert-fingerprint", kg.CertFingerprint, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add exit = %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	added := decodeOperatorJSON(t, out)
	operatorID := onlyOperatorID(t, out)
	if got, _ := added["bus_id"].(string); got != busID {
		t.Fatalf("add bus_id = %q, want %q\n%s", got, busID, out)
	}
	if got, _ := added["bus_cert_fingerprint"].(string); got != wantBusFP {
		t.Fatalf("add bus_cert_fingerprint = %q, want the certificate the bus serves, %q\n%s", got, wantBusFP, out)
	}

	// The HUMAN output of add prints a ready-to-copy whoami line carrying the
	// pin. A second operator, so the first record is not disturbed.
	kg2Dir := filepath.Join(t.TempDir(), "operator-identity-2")
	out, errOut, code = run(nil, "operator", "keygen", "-identity-dir", kg2Dir, "-json")
	if code != exitOperatorOK {
		t.Fatalf("second keygen exit = %d\n%s\n%s", code, out, errOut)
	}
	var kg2 operatorKeygenResult
	if err := json.Unmarshal([]byte(out), &kg2); err != nil {
		t.Fatalf("second keygen --json: %v", err)
	}
	out, errOut, code = run(nil, "operator", "add", "-data-dir", dir, "-name", "human",
		"-auth-pub", kg2.AuthPublicKey, "-cert-fingerprint", kg2.CertFingerprint)
	if code != exitOperatorOK {
		t.Fatalf("human add exit = %d\n%s\n%s", code, out, errOut)
	}
	if !strings.Contains(out, "agent-bus operator whoami") || !strings.Contains(out, "-bus-fingerprint "+wantBusFP) {
		t.Fatalf("human add output does not print a whoami line pinning %s:\n%s", wantBusFP, out)
	}
	if !strings.Contains(out, "bus cert fingerprint  "+wantBusFP) {
		t.Fatalf("human add output does not print the bus certificate fingerprint:\n%s", out)
	}

	// --- start the bus ---
	seedSuffixFloorsFile(t, dir)
	proc := startServer(t, dir)
	addr := proc.awaitServerStarted(t)
	url := busURL(addr, "")

	whoamiArgs := []string{"operator", "whoami", "-bus-url", url, "-bus-fingerprint", wantBusFP,
		"-operator-id", operatorID, "-identity-dir", identityDir, "-json"}

	// --- whoami #1, flags ---
	out, errOut, code = run(nil, whoamiArgs...)
	if code != exitOperatorOK {
		t.Fatalf("operator whoami exit = %d, want 0\nstdout: %s\nstderr: %s\n%s", code, out, errOut, proc.stderr())
	}
	var me operatorWhoamiResult
	if err := json.Unmarshal([]byte(out), &me); err != nil {
		t.Fatalf("whoami --json: %v\n%s", err, out)
	}
	if !me.OK || me.OperatorID != operatorID || me.BusURL != url || me.SessionExpiresAt == "" {
		t.Fatalf("whoami result = %+v, want ok, operator %s on %s with an expiry", me, operatorID, url)
	}

	sessionFile := filepath.Join(identityDir, client.OperatorSessionFileName)
	token1 := readSessionToken(t, sessionFile)

	// --- whoami #2, ENV fallbacks only, human output ---
	env := []string{
		envOperatorURL + "=" + url,
		envOperatorFingerprint + "=" + wantBusFP,
		envOperatorID + "=" + operatorID,
		envOperatorIdentityDir + "=" + identityDir,
	}
	out, errOut, code = run(env, "operator", "whoami")
	if code != exitOperatorOK {
		t.Fatalf("whoami via env exit = %d, want 0\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	if !strings.Contains(out, operatorID) {
		t.Fatalf("human whoami does not name the operator:\n%s", out)
	}
	if token2 := readSessionToken(t, sessionFile); token2 != token1 {
		t.Fatal("the second whoami opened a NEW session; it must reuse the persisted one")
	}

	// --- a wrong pin: the pin-mismatch code ---
	wrong := strings.Repeat("ab", 32)
	out, errOut, code = run(nil, "operator", "whoami", "-bus-url", url, "-bus-fingerprint", wrong,
		"-operator-id", operatorID, "-identity-dir", identityDir, "-json")
	if code != exitOperatorPinMismatch {
		t.Fatalf("whoami with a wrong -bus-fingerprint exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorPinMismatch, out, errOut)
	}
	assertOperatorJSONFailure(t, out, exitOperatorPinMismatch)
	// The remedy is the OPERATOR's, not the agent plane's: it must not offer
	// `agent-busctl pin add <the presented fingerprint>` (security gate LOW-1).
	var pinFail operatorError
	_ = json.Unmarshal([]byte(out), &pinFail)
	if strings.Contains(pinFail.Remedy, "agent-busctl") || !strings.Contains(pinFail.Remedy, "OUT OF BAND") {
		t.Fatalf("the pin-failure remedy is not the operator remedy:\n%s", pinFail.Remedy)
	}

	// --- an AGENT identity directory: refused before any network I/O ---
	agentDir := filepath.Join(t.TempDir(), "agent-identity")
	if _, err := client.LoadOrCreateClientCertificate(agentDir); err != nil {
		t.Fatalf("minting an agent client certificate: %v", err)
	}
	if err := os.WriteFile(filepath.Join(agentDir, "identities.json"), []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, errOut, code = run(nil, "operator", "whoami", "-bus-url", url, "-bus-fingerprint", wantBusFP,
		"-operator-id", operatorID, "-identity-dir", agentDir, "-json")
	if code != exitOperatorIdentityUnusable {
		t.Fatalf("whoami with an AGENT identity dir exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorIdentityUnusable, out, errOut)
	}
	if !strings.Contains(out, client.OperatorAuthKeyFileName) {
		t.Fatalf("the refusal does not name the missing %s:\n%s", client.OperatorAuthKeyFileName, out)
	}

	// --- an operator id the bus does not know: credential rejected ---
	ghost := "op:" + busID + ".ghost-aaaaaaaaaaaaaaaa"
	out, errOut, code = run(nil, "operator", "whoami", "-bus-url", url, "-bus-fingerprint", wantBusFP,
		"-operator-id", ghost, "-identity-dir", identityDir, "-json")
	if code != exitOperatorRejected {
		t.Fatalf("whoami as an unknown operator exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorRejected, out, errOut)
	}

	// --- missing pin: usage, never a prompt and never trust-on-first-use ---
	out, errOut, code = run(nil, "operator", "whoami", "-bus-url", url,
		"-operator-id", operatorID, "-identity-dir", identityDir, "-json")
	if code != exitOperatorUsage {
		t.Fatalf("whoami with no -bus-fingerprint exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorUsage, out, errOut)
	}

	// --- stop the bus; exactly ONE session was ever activated for the operator ---
	proc.signal(t, syscall.SIGTERM)
	if c := proc.awaitExit(t, shutdownTimeout); c != 0 {
		t.Fatalf("server exit after SIGTERM = %d\n%s", c, proc.stderr())
	}
	if n := countLinesAll(proc.snapshot(), msgOperatorSessionActivated, operatorID); n != 1 {
		t.Fatalf("the server activated %d sessions for %s across two whoami runs, want 1 (the second must reuse the persisted session)\n%s",
			n, operatorID, proc.stderr())
	}
	for _, l := range proc.snapshot() {
		if strings.Contains(l, token1) {
			t.Fatal("the operator session token appears in the server log")
		}
	}

	// --- the bus is down: unreachable ---
	out, errOut, code = run(nil, whoamiArgs...)
	if code != exitOperatorBusUnreachable {
		t.Fatalf("whoami against a stopped bus exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorBusUnreachable, out, errOut)
	}

	// --- revoke (bus stopped), restart: the revoked operator is rejected ---
	out, errOut, code = run(nil, "operator", "revoke", "-data-dir", dir, "-id", operatorID, "-reason", "INVMINT-10 test", "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator revoke exit = %d\n%s\n%s", code, out, errOut)
	}
	proc2 := startServer(t, dir)
	addr2 := proc2.awaitServerStarted(t)
	out, errOut, code = run(nil, "operator", "whoami", "-bus-url", busURL(addr2, ""), "-bus-fingerprint", wantBusFP,
		"-operator-id", operatorID, "-identity-dir", identityDir, "-json")
	if code != exitOperatorRejected {
		t.Fatalf("whoami as a REVOKED operator exit = %d, want %d\nstdout: %s\nstderr: %s\n%s", code, exitOperatorRejected, out, errOut, proc2.stderr())
	}
	assertOperatorJSONFailure(t, out, exitOperatorRejected)

	// --- no line any command printed carries the session token ---
	for _, p := range printed {
		if strings.Contains(p, token1) {
			t.Fatalf("a command printed the operator session token:\n%s", p)
		}
	}
}

// readSessionToken reads the token out of the client's session cache. The test
// reads it only to prove reuse and to search output for it; it never prints it.
func readSessionToken(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the operator session cache %s: %v", path, err)
	}
	var doc struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &doc); err != nil || doc.Token == "" {
		t.Fatalf("the operator session cache %s holds no token (err %v)", path, err)
	}
	return doc.Token
}

// assertOperatorJSONFailure checks the --json failure shape: ok=false and the
// exit code repeated in the document.
func assertOperatorJSONFailure(t *testing.T, out string, wantCode int) {
	t.Helper()
	var e operatorError
	if err := json.Unmarshal([]byte(out), &e); err != nil {
		t.Fatalf("--json failure is not one JSON object: %v\n%s", err, out)
	}
	if e.OK || e.ExitCode != wantCode || e.Error == "" {
		t.Fatalf("--json failure = %+v, want ok=false exit_code=%d and an error", e, wantCode)
	}
}

// ---------------------------------------------------------------------------
// TestClassifyOperatorOnlineError: the exit-code table, IN PROCESS.
//
// Order matters (operator_online.go's own comment): the identity and pin
// sentinels are checked by errors.Is through the Unwrap chain BEFORE the
// coarser client.Kind switch, so a pin sentinel wrapped under KindNetwork
// (which alone maps to exitOperatorBusUnreachable, 7) must still come out as
// exitOperatorPinMismatch (8), and an identity sentinel wrapped under any Kind
// must come out as exitOperatorIdentityUnusable (10). The table below pins
// that ordering explicitly rather than only exercising the "natural" Kind for
// each sentinel.
// ---------------------------------------------------------------------------
func TestClassifyOperatorOnlineError(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		wantCode   int
		wantRemedy string
	}{
		{
			name:       "ErrOperatorIdentityUnusable wrapped under KindNetwork still maps to identity-unusable",
			err:        &client.Error{Kind: client.KindNetwork, Op: "x", Message: "m1", Remedy: "remedy1", Err: client.ErrOperatorIdentityUnusable},
			wantCode:   exitOperatorIdentityUnusable,
			wantRemedy: "remedy1",
		},
		{
			name:       "ErrOperatorSessionFileNotPrivate wrapped under KindAuth still maps to identity-unusable",
			err:        &client.Error{Kind: client.KindAuth, Op: "x", Message: "m2", Remedy: "remedy2", Err: client.ErrOperatorSessionFileNotPrivate},
			wantCode:   exitOperatorIdentityUnusable,
			wantRemedy: "remedy2",
		},
		{
			name:       "ErrBusFingerprintMismatch wrapped under KindNetwork maps to pin-mismatch, NOT bus-unreachable (ordering)",
			err:        &client.Error{Kind: client.KindNetwork, Op: "x", Message: "m3", Remedy: "remedy3", Err: client.ErrBusFingerprintMismatch},
			wantCode:   exitOperatorPinMismatch,
			wantRemedy: operatorPinRemedy, // replaced: remedy3 is the agent-plane text
		},
		{
			name:       "ErrBusPresentedNoCertificate wrapped under KindNetwork maps to pin-mismatch",
			err:        &client.Error{Kind: client.KindNetwork, Op: "x", Message: "m4", Remedy: "remedy4", Err: client.ErrBusPresentedNoCertificate},
			wantCode:   exitOperatorPinMismatch,
			wantRemedy: operatorPinRemedy, // replaced: remedy4 is the agent-plane text
		},
		{
			name:       "ErrBusCertificateExpired wrapped under KindNetwork maps to pin-mismatch",
			err:        &client.Error{Kind: client.KindNetwork, Op: "x", Message: "m5", Remedy: "remedy5", Err: client.ErrBusCertificateExpired},
			wantCode:   exitOperatorPinMismatch,
			wantRemedy: operatorPinRemedy, // replaced: remedy5 is the agent-plane text
		},
		{
			name:       "ErrBusCertificateUnusable wrapped under KindNetwork maps to pin-mismatch",
			err:        &client.Error{Kind: client.KindNetwork, Op: "x", Message: "m6", Remedy: "remedy6", Err: client.ErrBusCertificateUnusable},
			wantCode:   exitOperatorPinMismatch,
			wantRemedy: operatorPinRemedy, // replaced: remedy6 is the agent-plane text
		},
		{
			name:       "bare KindUsage, no sentinel, maps to usage",
			err:        &client.Error{Kind: client.KindUsage, Op: "x", Message: "m7", Remedy: "remedy7"},
			wantCode:   exitOperatorUsage,
			wantRemedy: "remedy7",
		},
		{
			name:       "bare KindConfig, no sentinel, maps to usage",
			err:        &client.Error{Kind: client.KindConfig, Op: "x", Message: "m8", Remedy: "remedy8"},
			wantCode:   exitOperatorUsage,
			wantRemedy: "remedy8",
		},
		{
			name:       "the bus URL parser's usage error (Op config) gets the OPERATOR flag in its remedy",
			err:        &client.Error{Kind: client.KindUsage, Op: "config", Message: "bus URL is not a valid URL", Remedy: "pass --bus <url> or set AGENT_BUS_URL"},
			wantCode:   exitOperatorUsage,
			wantRemedy: "pass the running bus's https:// base URL as -bus-url, or set " + envOperatorURL,
		},
		{
			name:       "bare KindAuth, no sentinel, maps to rejected",
			err:        &client.Error{Kind: client.KindAuth, Op: "x", Message: "m9", Remedy: "remedy9"},
			wantCode:   exitOperatorRejected,
			wantRemedy: "remedy9",
		},
		{
			name:       "bare KindNetwork, no sentinel, maps to bus-unreachable",
			err:        &client.Error{Kind: client.KindNetwork, Op: "x", Message: "m10", Remedy: "remedy10"},
			wantCode:   exitOperatorBusUnreachable,
			wantRemedy: "remedy10",
		},
		{
			name:       "bare KindServer falls back to the generic failure code (no 1:1 mapping)",
			err:        &client.Error{Kind: client.KindServer, Op: "x", Message: "m11", Remedy: "remedy11"},
			wantCode:   exitOperatorFailed,
			wantRemedy: "remedy11",
		},
		{
			name:       "bare KindVersionSkew falls back to the generic failure code",
			err:        &client.Error{Kind: client.KindVersionSkew, Op: "x", Message: "m12", Remedy: "remedy12"},
			wantCode:   exitOperatorFailed,
			wantRemedy: "remedy12",
		},
		{
			name:       "a plain, non-client error carries no remedy and falls back to the generic failure code",
			err:        errors.New("boom"),
			wantCode:   exitOperatorFailed,
			wantRemedy: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := classifyOperatorOnlineError(tc.err)
			if got.code != tc.wantCode {
				t.Fatalf("classifyOperatorOnlineError(%v).code = %d, want %d", tc.err, got.code, tc.wantCode)
			}
			if got.remedy != tc.wantRemedy {
				t.Fatalf("classifyOperatorOnlineError(%v).remedy = %q, want %q (the remedy must be carried through from the client.Error)", tc.err, got.remedy, tc.wantRemedy)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// TestOperatorWhoamiFlagValidation: `operator whoami`'s flag/env handling, IN
// PROCESS (no server, no network). Covers the four required values, the flag
// winning over its env fallback, -timeout, a stray positional argument, and
// how many -bus-fingerprint values connect() accepts before client.NewOperator
// even runs.
// ---------------------------------------------------------------------------
func TestOperatorWhoamiFlagValidation(t *testing.T) {
	const (
		validURL        = "https://127.0.0.1:9"
		validOperatorID = "op:bus-optest.ops-aaaaaaaaaaaaaaaa"
	)
	validPin := strings.Repeat("ab", 32)
	validPin2 := strings.Repeat("cd", 32)
	validPin3 := strings.Repeat("ef", 32)

	// clearEnv resets all four env fallbacks so no run observes a value a
	// PRIOR subtest (or the ambient environment) left behind; t.Setenv
	// restores the previous value when the subtest ends.
	clearEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv(envOperatorURL, "")
		t.Setenv(envOperatorFingerprint, "")
		t.Setenv(envOperatorID, "")
		t.Setenv(envOperatorIdentityDir, "")
	}

	t.Run("each of the four required values missing is exit 2, naming the flag", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			args      []string
			wantNamed string
		}{
			{
				name:      "missing -bus-url",
				args:      []string{"whoami", "-bus-fingerprint", validPin, "-operator-id", validOperatorID, "-identity-dir", t.TempDir(), "-json"},
				wantNamed: "-bus-url",
			},
			{
				name:      "missing -bus-fingerprint",
				args:      []string{"whoami", "-bus-url", validURL, "-operator-id", validOperatorID, "-identity-dir", t.TempDir(), "-json"},
				wantNamed: "-bus-fingerprint",
			},
			{
				name:      "missing -operator-id",
				args:      []string{"whoami", "-bus-url", validURL, "-bus-fingerprint", validPin, "-identity-dir", t.TempDir(), "-json"},
				wantNamed: "-operator-id",
			},
			{
				name:      "missing -identity-dir",
				args:      []string{"whoami", "-bus-url", validURL, "-bus-fingerprint", validPin, "-operator-id", validOperatorID, "-json"},
				wantNamed: "-identity-dir",
			},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				clearEnv(t)
				code, stdout, stderr := runOperator(t, tc.args...)
				if code != exitOperatorUsage {
					t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorUsage, stdout, stderr)
				}
				fail := decodeOperatorJSON(t, stdout)
				msg, _ := fail["error"].(string)
				if !strings.Contains(msg, tc.wantNamed) {
					t.Fatalf("the usage error does not name %s: %q", tc.wantNamed, msg)
				}
			})
		}
	})

	t.Run("env-only config that reaches client.NewOperator is still refused (plaintext http URL)", func(t *testing.T) {
		clearEnv(t)
		t.Setenv(envOperatorURL, "http://127.0.0.1:9")
		t.Setenv(envOperatorFingerprint, validPin)
		t.Setenv(envOperatorID, validOperatorID)
		t.Setenv(envOperatorIdentityDir, t.TempDir())
		code, stdout, stderr := runOperator(t, "whoami", "-json")
		if code != exitOperatorUsage {
			t.Fatalf("exit = %d, want %d (a plaintext operator URL is a usage error, client.KindUsage)\nstdout: %s\nstderr: %s", code, exitOperatorUsage, stdout, stderr)
		}
	})

	t.Run("a flag overrides a garbage env value for the SAME setting", func(t *testing.T) {
		clearEnv(t)
		t.Setenv(envOperatorURL, "not-a-url-at-all")
		nonexistent := filepath.Join(t.TempDir(), "no-such-identity-dir")
		code, stdout, stderr := runOperator(t, "whoami",
			"-bus-url", validURL, "-bus-fingerprint", validPin,
			"-operator-id", validOperatorID, "-identity-dir", nonexistent, "-json")
		// If the garbage ENV value were used, this would fail with a URL parse
		// error (usage, 2) rather than ever reaching identity loading. Exit 10
		// (identity unusable) is proof the FLAG, not the env var, was used.
		if code != exitOperatorIdentityUnusable {
			t.Fatalf("exit = %d, want %d; the -bus-url FLAG must win over a garbage %s\nstdout: %s\nstderr: %s",
				code, exitOperatorIdentityUnusable, envOperatorURL, stdout, stderr)
		}
	})

	t.Run("-timeout 0s is a usage error", func(t *testing.T) {
		clearEnv(t)
		code, stdout, stderr := runOperator(t, "whoami",
			"-bus-url", validURL, "-bus-fingerprint", validPin,
			"-operator-id", validOperatorID, "-identity-dir", t.TempDir(),
			"-timeout", "0s", "-json")
		if code != exitOperatorUsage {
			t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorUsage, stdout, stderr)
		}
		fail := decodeOperatorJSON(t, stdout)
		msg, _ := fail["error"].(string)
		if !strings.Contains(msg, "-timeout") {
			t.Fatalf("the usage error does not name -timeout: %q", msg)
		}
	})

	t.Run("a positional argument is a usage error", func(t *testing.T) {
		clearEnv(t)
		code, stdout, stderr := runOperator(t, "whoami",
			"-bus-url", validURL, "-bus-fingerprint", validPin,
			"-operator-id", validOperatorID, "-identity-dir", t.TempDir(),
			"-json", "unexpected")
		if code != exitOperatorUsage {
			t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorUsage, stdout, stderr)
		}
	})

	t.Run("two -bus-fingerprint values are accepted (a rotation) and reach identity loading", func(t *testing.T) {
		clearEnv(t)
		nonexistent := filepath.Join(t.TempDir(), "no-such-identity-dir")
		code, stdout, stderr := runOperator(t, "whoami",
			"-bus-url", validURL,
			"-bus-fingerprint", validPin, "-bus-fingerprint", validPin2,
			"-operator-id", validOperatorID, "-identity-dir", nonexistent, "-json")
		if code != exitOperatorIdentityUnusable {
			t.Fatalf("two -bus-fingerprint values exit = %d, want %d (a rotation pin count must reach identity loading)\nstdout: %s\nstderr: %s",
				code, exitOperatorIdentityUnusable, stdout, stderr)
		}
	})

	t.Run("three -bus-fingerprint values are a usage error", func(t *testing.T) {
		// client.ParseBusPinSet does not enforce client.MaxBusPins (it bounds
		// BusPinSet.With only), so operatorConnFlags.connect bounds the count
		// itself: one pin, or two during a rotation. Found by the test-engineer
		// pass on INVMINT-10; before the bound, three pins reached identity
		// loading (exit 10).
		clearEnv(t)
		nonexistent := filepath.Join(t.TempDir(), "no-such-identity-dir")
		code, stdout, stderr := runOperator(t, "whoami",
			"-bus-url", validURL,
			"-bus-fingerprint", validPin, "-bus-fingerprint", validPin2, "-bus-fingerprint", validPin3,
			"-operator-id", validOperatorID, "-identity-dir", nonexistent, "-json")
		if code != exitOperatorUsage {
			t.Fatalf("three -bus-fingerprint values exit = %d, want %d\nstdout: %s\nstderr: %s",
				code, exitOperatorUsage, stdout, stderr)
		}
		if !strings.Contains(stdout, "at most 2") {
			t.Fatalf("the refusal does not state the bound:\n%s", stdout)
		}
	})
}

// ---------------------------------------------------------------------------
// TestReadBusCertFingerprint: readBusCertFingerprint (operator.go) is
// READ-ONLY — it must never call buscert.LoadOrCreate or otherwise mint or
// repair bus key material, because a certificate minted BY `operator add`
// would be one no running bus serves, and pinning it would look exactly like
// the substitution the pin exists to detect.
// ---------------------------------------------------------------------------
func TestReadBusCertFingerprint(t *testing.T) {
	t.Run("happy path matches the certificate buscert itself would load", func(t *testing.T) {
		dir, busID := operatorDataDir(t)
		material, err := buscert.LoadOrCreate(dir, buscert.Options{BusID: busID})
		if err != nil {
			t.Fatalf("buscert.LoadOrCreate: %v", err)
		}
		if material.Generated() {
			t.Fatalf("the fixture's certificate was GENERATED by this call; operatorDataDir should already have created it")
		}
		want := material.Fingerprint().String()

		got, warn := readBusCertFingerprint(dir, busID)
		if got != want || warn != "" {
			t.Fatalf("readBusCertFingerprint = (%q, %q), want (%q, \"\")", got, warn, want)
		}
	})

	t.Run("a missing certificate is empty with a warning, and is NOT recreated", func(t *testing.T) {
		dir, busID := operatorDataDir(t)
		certPath := filepath.Join(dir, buscert.CertFileName)
		if err := os.Remove(certPath); err != nil {
			t.Fatalf("removing the fixture's certificate: %v", err)
		}

		got, warn := readBusCertFingerprint(dir, busID)
		if got != "" || warn == "" {
			t.Fatalf("readBusCertFingerprint over a missing certificate = (%q, %q), want (\"\", non-empty)", got, warn)
		}
		if _, err := os.Stat(certPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the certificate file was recreated by a READ-ONLY call: stat err = %v, want ErrNotExist", err)
		}
	})

	t.Run("a certificate naming a DIFFERENT bus id is refused, naming both ids", func(t *testing.T) {
		dir, busID := operatorDataDir(t)
		if _, err := buscert.LoadOrCreate(dir, buscert.Options{BusID: busID}); err != nil {
			t.Fatalf("buscert.LoadOrCreate: %v", err)
		}
		otherBusID := busID + "-other"

		got, warn := readBusCertFingerprint(dir, otherBusID)
		if got != "" {
			t.Fatalf("readBusCertFingerprint on a CN mismatch returned a fingerprint: %q", got)
		}
		if !strings.Contains(warn, busID) || !strings.Contains(warn, otherBusID) {
			t.Fatalf("the CN-mismatch warning does not name both ids (%q, %q): %q", busID, otherBusID, warn)
		}
	})

	t.Run("garbage file content is empty with a warning", func(t *testing.T) {
		dir, busID := operatorDataDir(t)
		certPath := filepath.Join(dir, buscert.CertFileName)
		if err := os.WriteFile(certPath, []byte("this is not PEM at all\n"), 0o644); err != nil {
			t.Fatalf("writing garbage over the certificate: %v", err)
		}

		got, warn := readBusCertFingerprint(dir, busID)
		if got != "" || warn == "" {
			t.Fatalf("readBusCertFingerprint over garbage content = (%q, %q), want (\"\", non-empty)", got, warn)
		}
	})

	t.Run("two PEM blocks is empty with a warning", func(t *testing.T) {
		dir, busID := operatorDataDir(t)
		certPath := filepath.Join(dir, buscert.CertFileName)
		raw, err := os.ReadFile(certPath)
		if err != nil {
			t.Fatalf("reading the fixture's certificate: %v", err)
		}
		doubled := append(append([]byte{}, raw...), raw...)
		if err := os.WriteFile(certPath, doubled, 0o644); err != nil {
			t.Fatalf("writing two PEM blocks over the certificate: %v", err)
		}

		got, warn := readBusCertFingerprint(dir, busID)
		if got != "" || warn == "" {
			t.Fatalf("readBusCertFingerprint over two PEM blocks = (%q, %q), want (\"\", non-empty)", got, warn)
		}
	})
}

// ---------------------------------------------------------------------------
// TestOperatorAddReportsBusCertFingerprintWarningWhenCertMissing: a durable
// `operator add` must never be reported as FAILED just because the bus
// certificate cannot be read afterwards — the operator record is already
// durable at that point, and reporting the add as failed would lead the
// operator to add again and mint a second principal (operator.go's own
// comment on this ordering).
// ---------------------------------------------------------------------------
func TestOperatorAddReportsBusCertFingerprintWarningWhenCertMissing(t *testing.T) {
	dir, _ := operatorDataDir(t)
	certPath := filepath.Join(dir, buscert.CertFileName)
	if err := os.Remove(certPath); err != nil {
		t.Fatalf("removing the fixture's certificate: %v", err)
	}
	authPub, certFP := operatorCredential(t, 0x51)

	code, stdout, stderr := runOperator(t, "add", "-data-dir", dir,
		"-name", "ops", "-auth-pub", authPub, "-cert-fingerprint", certFP, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add with no bus certificate present exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorOK, stdout, stderr)
	}
	added := decodeOperatorJSON(t, stdout)
	if fp, ok := added["bus_cert_fingerprint"]; ok {
		t.Fatalf("bus_cert_fingerprint is present (%v) despite the certificate being unreadable; it must be omitted", fp)
	}
	warns, _ := added["warnings"].([]interface{})
	if len(warns) == 0 {
		t.Fatalf("operator add over a missing bus certificate reported no warnings: %v", added)
	}

	if _, err := os.Stat(certPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("`operator add` recreated the bus certificate: stat err = %v, want ErrNotExist (add must never mint bus key material)", err)
	}
}
