package main

// INVMINT-4: `agent-bus operator invite mint`, and INVMINT-3-FU-409-DISAMBIG.
//
// TestInviteMintOnline runs the COMPILED agent-bus and agent-busctl binaries
// against ONE running bus: mint online, then enrol with the blob, with no
// restart in between. TestOperatorInviteMintCLI409 runs the command in process
// against a stub bus that answers each 409 variant, because the in-flight 409
// is a race on a real bus and cannot be produced on demand.

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/internal/buscert"
)

// buildAgentBusctlBinary compiles cmd/agent-busctl, the agent's client, so the
// blob is redeemed by the same program an agent runs.
func buildAgentBusctlBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agent-busctl")
	out, err := exec.Command("go", "build", "-o", bin, "../agent-busctl").CombinedOutput()
	if err != nil {
		t.Fatalf("building the agent-busctl binary: %v\n%s", err, out)
	}
	return bin
}

func TestInviteMintOnline(t *testing.T) {
	bin := buildAgentBusBinary(t)
	ctl := buildAgentBusctlBinary(t)
	dir, busID := operatorDataDir(t)
	material, err := buscert.LoadOrCreate(dir, buscert.Options{BusID: busID})
	if err != nil {
		t.Fatalf("loading the fixture's bus certificate: %v", err)
	}
	busFP := material.Fingerprint().String()

	var printed []string
	run := func(args ...string) (string, string, int) {
		t.Helper()
		out, errOut, code := runBinary(t, bin, args...)
		printed = append(printed, out, errOut)
		return out, errOut, code
	}

	identityDir := filepath.Join(t.TempDir(), "operator-identity")
	out, errOut, code := run("operator", "keygen", "-identity-dir", identityDir, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator keygen exit = %d\n%s\n%s", code, out, errOut)
	}
	var kg operatorKeygenResult
	if err := json.Unmarshal([]byte(out), &kg); err != nil {
		t.Fatalf("keygen --json: %v\n%s", err, out)
	}
	out, errOut, code = run("operator", "add", "-data-dir", dir, "-name", "minter",
		"-auth-pub", kg.AuthPublicKey, "-cert-fingerprint", kg.CertFingerprint, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add exit = %d\n%s\n%s", code, out, errOut)
	}
	operatorID := onlyOperatorID(t, out)

	seedSuffixFloorsFile(t, dir)
	proc := startServer(t, dir)
	addr := proc.awaitServerStarted(t)
	url := busURL(addr, "")
	conn := []string{"-bus-url", url, "-bus-fingerprint", busFP, "-operator-id", operatorID, "-identity-dir", identityDir}
	mint := func(extra ...string) (string, string, int) {
		t.Helper()
		return run(append(append([]string{"operator", "invite", "mint"}, conn...), extra...)...)
	}

	outDir := t.TempDir()
	blobPath := filepath.Join(outDir, "invite.json")
	const key = "invmint4-e2e-key-1"

	// --- mint, -json, -out <file> ---
	out, errOut, code = mint("-out", blobPath, "-label", "e2e", "-ttl", "2h", "-idempotency-key", key, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator invite mint exit = %d, want 0\nstdout: %s\nstderr: %s\n%s", code, out, errOut, proc.stderr())
	}
	var res map[string]interface{}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("mint --json is not one JSON object: %v\n%s", err, out)
	}
	if _, ok := res["invite_secret"]; ok {
		t.Fatalf("mint --json carries invite_secret: %v", keysOf(res))
	}
	inviteID, _ := res["invite_id"].(string)
	if res["ok"] != true || inviteID == "" || res["out"] != blobPath || res["idempotency_key"] != key ||
		res["bus_id"] != busID || res["bus_cert_fingerprint"] != busFP || res["bus_address"] != url {
		t.Fatalf("mint --json = %s", out)
	}
	// INVMINT-4-FU-LABEL-IN-BLOB: the operator's --json RESULT (not the blob
	// handed to the redeeming agent) keeps the label.
	if res["label"] != "e2e" {
		t.Fatalf("mint --json result does not carry the operator's label: %v", res["label"])
	}

	fi, err := os.Stat(blobPath)
	if err != nil {
		t.Fatalf("the blob file was not written: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("blob file mode = %04o, want 0600", perm)
	}
	raw, err := os.ReadFile(blobPath)
	if err != nil {
		t.Fatal(err)
	}
	// INVMINT-4-FU-LABEL-IN-BLOB: the blob handed to the redeeming agent must
	// NEVER carry the operator's -label. DisallowUnknownFields on a struct with
	// no Label field makes "label" present in the bytes a decode ERROR, not a
	// silently-dropped field, so this also catches the field reappearing with a
	// different json tag.
	var blob inviteBlob
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&blob); err != nil {
		t.Fatalf("the blob is not the offline `invite mint -json` shape (or carries a field it must not, such as label): %v\n%s", err, raw)
	}
	if blob.InviteID != inviteID || blob.InviteSecret == "" || blob.BusAddress != url || blob.BusCertFingerprint != busFP ||
		blob.BusID != busID || !blob.OK || blob.TransportInsecure {
		t.Fatalf("blob fields wrong (secret omitted): id=%s bus=%s addr=%s fp=%s", blob.InviteID, blob.BusID, blob.BusAddress, blob.BusCertFingerprint)
	}
	if bytes.Contains(raw, []byte(`"label"`)) || bytes.Contains(raw, []byte("e2e")) {
		t.Fatalf("the invite blob file carries the operator's -label; it must never reach the redeeming agent:\n%s", raw)
	}
	created, _ := time.Parse(time.RFC3339Nano, blob.CreatedAt)
	expires, _ := time.Parse(time.RFC3339Nano, blob.ExpiresAt)
	if d := expires.Sub(created); d != 2*time.Hour {
		t.Fatalf("expires_at - created_at = %s, want the -ttl 2h", d)
	}
	secret := blob.InviteSecret

	// --- retry with the SAME key: exit 11, secret unavailable, no file ---
	retryPath := filepath.Join(outDir, "retry.json")
	out, errOut, code = mint("-out", retryPath, "-label", "e2e", "-ttl", "2h", "-idempotency-key", key, "-json")
	if code != exitOperatorSecretUnavailable {
		t.Fatalf("retry with the same key exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorSecretUnavailable, out, errOut)
	}
	var retry map[string]interface{}
	if err := json.Unmarshal([]byte(out), &retry); err != nil {
		t.Fatalf("retry --json: %v\n%s", err, out)
	}
	if retry["secret_unavailable"] != true || retry["invite_id"] != inviteID || retry["ok"] != false {
		t.Fatalf("retry --json = %s, want secret_unavailable for %s", out, inviteID)
	}
	if rem, _ := retry["remedy"].(string); !strings.Contains(rem, "cannot be recovered") || !strings.Contains(rem, "Revoke invite "+inviteID) {
		t.Fatalf("retry remedy does not say the secret is unrecoverable and to revoke %s: %q", inviteID, rem)
	}
	if _, err := os.Lstat(retryPath); !os.IsNotExist(err) {
		t.Fatalf("exit 11 left a file at -out (%v)", err)
	}
	// Human form of the same retry.
	out, errOut, code = mint("-out", retryPath, "-label", "e2e", "-ttl", "2h", "-idempotency-key", key)
	if code != exitOperatorSecretUnavailable || !strings.Contains(errOut, "cannot be recovered") || !strings.Contains(errOut, inviteID) {
		t.Fatalf("human retry exit = %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}

	// --- same key, different payload: exit 12 (the key-reuse 409) ---
	out, errOut, code = mint("-out", retryPath, "-label", "other", "-ttl", "2h", "-idempotency-key", key, "-json")
	if code != exitOperatorKeyReused {
		t.Fatalf("key reuse exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorKeyReused, out, errOut)
	}
	if _, err := os.Lstat(retryPath); !os.IsNotExist(err) {
		t.Fatalf("exit 12 left a file at -out (%v)", err)
	}

	// --- an existing -out is refused, untouched, before anything is sent ---
	out, errOut, code = mint("-out", blobPath, "-json")
	if code != exitOperatorUsage || !strings.Contains(out, "already exists") {
		t.Fatalf("existing -out exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorUsage, out, errOut)
	}
	if again, _ := os.ReadFile(blobPath); !bytes.Equal(again, raw) {
		t.Fatal("an existing -out file was modified")
	}

	// --- -out is required ---
	if _, _, code = mint("-json"); code != exitOperatorUsage {
		t.Fatalf("no -out exit = %d, want %d", code, exitOperatorUsage)
	}

	// --- -out -: the blob on stdout, and nothing else there ---
	out, errOut, code = mint("-out", "-")
	if code != exitOperatorOK {
		t.Fatalf("-out - exit = %d\nstdout: %s\nstderr: %s", code, out, errOut)
	}
	var stdoutBlob client.Invite
	if err := json.Unmarshal([]byte(out), &stdoutBlob); err != nil || stdoutBlob.InviteSecret == "" {
		t.Fatalf("-out - stdout is not a blob with a secret (err %v)", err)
	}
	if !strings.Contains(errOut, stdoutBlob.InviteID) || strings.Contains(errOut, stdoutBlob.InviteSecret) {
		t.Fatal("-out - stderr must name the invite id and must not carry the secret")
	}
	// Only the blob itself may carry a secret; drop it from the leak check.
	printed[len(printed)-2] = ""

	// --- redeem the first blob with the compiled agent client, same bus ---
	agentDir := t.TempDir()
	var ctlOut, ctlErr strings.Builder
	cmd := exec.Command(ctl, "--identity", agentDir, "enrol", "--invite-file", blobPath, "--name", "minted-online", "--json")
	cmd.Stdout, cmd.Stderr = &ctlOut, &ctlErr
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	if err := cmd.Run(); err != nil {
		t.Fatalf("agent-busctl enrol --invite-file <online-minted blob>: %v\nstdout: %s\nstderr: %s\n%s", err, ctlOut.String(), ctlErr.String(), proc.stderr())
	}
	var enrolled map[string]interface{}
	if err := json.Unmarshal([]byte(ctlOut.String()), &enrolled); err != nil {
		t.Fatalf("enrol --json: %v\n%s", err, ctlOut.String())
	}
	if id, _ := enrolled["agent_id"].(string); !strings.HasPrefix(id, busID+".minted-online") {
		t.Fatalf("enrol agent_id = %v, want %s.minted-online…", enrolled["agent_id"], busID)
	}

	// The secret never appeared anywhere but the blob.
	for _, p := range printed {
		if strings.Contains(p, secret) {
			t.Fatal("the invite secret appeared in the command's stdout or stderr")
		}
	}
	if strings.Contains(proc.stderr(), secret) {
		t.Fatal("the invite secret appears in the bus log")
	}
}

// --- in-process 409 disambiguation against a stub bus -----------------------

// mintStub answers the operator session handshake (accepting any signature:
// the session plane is proven elsewhere) and serves the mint route from a
// script of responses.
type mintStub struct {
	srv *httptest.Server

	mu       sync.Mutex
	script   []func(w http.ResponseWriter)
	keys     []string
	requests int
}

func newMintStub(t *testing.T, operatorID string, script ...func(w http.ResponseWriter)) *mintStub {
	t.Helper()
	s := &mintStub{script: script}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/operator/session/begin", func(w http.ResponseWriter, r *http.Request) {
		writeStubJSON(w, http.StatusOK, map[string]string{
			"operator_id": operatorID, "token": base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
			"challenge_expires_at": time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano),
		})
	})
	mux.HandleFunc("/v1/operator/session/complete", func(w http.ResponseWriter, r *http.Request) {
		writeStubJSON(w, http.StatusOK, map[string]interface{}{
			"operator_id": operatorID, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
			"lifetime_seconds": 3600, "refresh_after_seconds": 2700,
		})
	})
	mux.HandleFunc("/v1/operator/invites/mint", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Label          string `json:"label"`
			TTLSeconds     int64  `json:"ttl_seconds"`
			IdempotencyKey string `json:"idempotency_key"`
		}
		dec := json.NewDecoder(io.LimitReader(r.Body, 4096))
		dec.DisallowUnknownFields()
		_ = dec.Decode(&body)
		s.mu.Lock()
		i := s.requests
		s.requests++
		s.keys = append(s.keys, body.IdempotencyKey)
		if i >= len(s.script) {
			i = len(s.script) - 1
		}
		respond := s.script[i]
		s.mu.Unlock()
		respond(w)
	})
	s.srv = httptest.NewUnstartedServer(mux)
	s.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	s.srv.StartTLS()
	t.Cleanup(s.srv.Close)
	return s
}

func (s *mintStub) pin() string {
	sum := sha256.Sum256(s.srv.Certificate().Raw)
	return hex.EncodeToString(sum[:])
}

func writeStubJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func stubKeyReuse(w http.ResponseWriter) {
	writeStubJSON(w, http.StatusConflict, map[string]string{"error": "idempotency_key was already used for a mint with a different label or ttl_seconds"})
}

func stubInFlight(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeStubJSON(w, http.StatusConflict, map[string]string{"error": "a mint with this idempotency_key is in progress; retry"})
}

func stubReplay(fp string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		writeStubJSON(w, http.StatusOK, map[string]interface{}{
			"invite_id": "inv-stubreplayzzzzzzz", "bus_id": "bus-stub", "bus_cert_fingerprint": fp,
			"created_at": time.Now().UTC().Format(time.RFC3339Nano), "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
			"secret_unavailable": true,
		})
	}
}

func TestOperatorInviteMintCLI409(t *testing.T) {
	identityDir := filepath.Join(t.TempDir(), "op")
	var kgOut, kgErr bytes.Buffer
	if code := runOperatorCommand([]string{"keygen", "-identity-dir", identityDir, "-json"}, &kgOut, &kgErr); code != exitOperatorOK {
		t.Fatalf("keygen exit %d: %s", code, kgErr.String())
	}
	const operatorID = "op:bus-stub.minter-abcdef"

	cases := []struct {
		name      string
		script    func(fp string) []func(http.ResponseWriter)
		wantCode  int
		wantReqs  int
		wantInOut []string
	}{
		{
			name:      "key reuse: 409 without Retry-After is not retried",
			script:    func(string) []func(http.ResponseWriter) { return []func(http.ResponseWriter){stubKeyReuse} },
			wantCode:  exitOperatorKeyReused,
			wantReqs:  1,
			wantInOut: []string{"already used for a mint with a different label or ttl", "nothing was minted", "new idempotency key"},
		},
		{
			name: "in flight: 409 with Retry-After is retried under the same key until the attempts run out",
			script: func(string) []func(http.ResponseWriter) {
				return []func(http.ResponseWriter){stubInFlight}
			},
			wantCode:  exitOperatorMintInFlight,
			wantReqs:  4,
			wantInOut: []string{"still in progress", "same idempotency key"},
		},
		{
			name: "in flight, then the first request's invite: secret unavailable",
			script: func(fp string) []func(http.ResponseWriter) {
				return []func(http.ResponseWriter){stubInFlight, stubReplay(fp)}
			},
			wantCode:  exitOperatorSecretUnavailable,
			wantReqs:  2,
			wantInOut: []string{`"secret_unavailable":true`, "cannot be recovered", "Revoke invite inv-stubreplayzzzzzzz", "mint a new invite"},
		},
		{
			name: "open-invite cap: 429 is exit 14, not retried",
			script: func(string) []func(http.ResponseWriter) {
				return []func(http.ResponseWriter){func(w http.ResponseWriter) {
					writeStubJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many open invites"})
				}}
			},
			wantCode:  exitOperatorMintRefused,
			wantReqs:  1,
			wantInOut: []string{"revoke unused invites", "nothing was minted"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The stub's pin is only known once it is up; the script needs it
			// for the replay body, so start it, then load the script.
			stub := newMintStub(t, operatorID)
			stub.mu.Lock()
			stub.script = tc.script(stub.pin())
			stub.mu.Unlock()
			outPath := filepath.Join(t.TempDir(), "invite.json")
			var stdout, stderr bytes.Buffer
			code := runOperatorCommand([]string{"invite", "mint", "-bus-url", stub.srv.URL, "-bus-fingerprint", stub.pin(),
				"-operator-id", operatorID, "-identity-dir", identityDir, "-out", outPath, "-json"}, &stdout, &stderr)
			if code != tc.wantCode {
				t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, tc.wantCode, stdout.String(), stderr.String())
			}
			for _, want := range tc.wantInOut {
				if !strings.Contains(stdout.String(), want) {
					t.Errorf("stdout does not contain %q:\n%s", want, stdout.String())
				}
			}
			var doc map[string]interface{}
			if err := json.Unmarshal(stdout.Bytes(), &doc); err != nil || doc["ok"] != false {
				t.Fatalf("stdout is not one ok:false JSON object (err %v): %s", err, stdout.String())
			}
			if got, _ := doc["exit_code"].(float64); int(got) != tc.wantCode {
				t.Errorf("exit_code in JSON = %v, want %d", doc["exit_code"], tc.wantCode)
			}
			stub.mu.Lock()
			reqs, keys := stub.requests, append([]string(nil), stub.keys...)
			stub.mu.Unlock()
			if reqs != tc.wantReqs {
				t.Fatalf("mint requests = %d, want %d", reqs, tc.wantReqs)
			}
			for _, k := range keys {
				if k == "" || k != keys[0] {
					t.Fatalf("retries did not reuse one idempotency key: %q", keys)
				}
			}
			if _, err := os.Lstat(outPath); !os.IsNotExist(err) {
				t.Fatalf("a failed mint left a file at -out (%v)", err)
			}
		})
	}

	// A network failure is ambiguous (a request may have reached the bus), so
	// the remedy names the key to repeat the mint with.
	t.Run("unreachable bus: exit 7 and the remedy names the idempotency key", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		ln.Close()
		outPath := filepath.Join(t.TempDir(), "invite.json")
		var stdout, stderr bytes.Buffer
		code := runOperatorCommand([]string{"invite", "mint", "-bus-url", "https://" + addr, "-bus-fingerprint", strings.Repeat("ab", 32),
			"-operator-id", operatorID, "-identity-dir", identityDir, "-out", outPath, "-idempotency-key", "net-key-1", "-json"}, &stdout, &stderr)
		if code != exitOperatorBusUnreachable {
			t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorBusUnreachable, stdout.String(), stderr.String())
		}
		if !strings.Contains(stdout.String(), "-idempotency-key net-key-1") || !strings.Contains(stdout.String(), "may have been minted") {
			t.Fatalf("the remedy does not name the key to repeat with:\n%s", stdout.String())
		}
		if _, err := os.Lstat(outPath); !os.IsNotExist(err) {
			t.Fatalf("a failed mint left a file at -out (%v)", err)
		}
	})
}

// stubMint201 answers a fresh, successful mint (never a retry): a 201 with a
// fresh secret, used by TestInviteBlobOmitsLabel's online subtests.
func stubMint201(fp string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		writeStubJSON(w, http.StatusCreated, map[string]interface{}{
			"invite_id": "inv-stubmintcreatedxx", "bus_id": "bus-stub", "bus_cert_fingerprint": fp,
			"invite_secret": base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{9}, 32)),
			"created_at":    time.Now().UTC().Format(time.RFC3339Nano),
			"expires_at":    time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
		})
	}
}

// TestOperatorInviteMintWarnsOnUnpinnedReportedFingerprint is
// INVMINT-4-FU-FP-PINSET-WARN. The mint is never refused over this — the
// secret would be lost, and rotation can legitimately report a new
// certificate — but the operator must be told the bus answered with a
// certificate fingerprint this command did not connect expecting.
func TestOperatorInviteMintWarnsOnUnpinnedReportedFingerprint(t *testing.T) {
	identityDir := filepath.Join(t.TempDir(), "op")
	var kgOut, kgErr bytes.Buffer
	if code := runOperatorCommand([]string{"keygen", "-identity-dir", identityDir, "-json"}, &kgOut, &kgErr); code != exitOperatorOK {
		t.Fatalf("keygen exit %d: %s", code, kgErr.String())
	}
	const operatorID = "op:bus-stub.minter-abcdef"

	otherSum := sha256.Sum256([]byte("a different certificate entirely"))
	otherFP := hex.EncodeToString(otherSum[:])

	mintWith := func(t *testing.T, reportedFP string) map[string]interface{} {
		t.Helper()
		stub := newMintStub(t, operatorID)
		stub.mu.Lock()
		stub.script = []func(http.ResponseWriter){stubMint201(reportedFP)}
		stub.mu.Unlock()

		outPath := filepath.Join(t.TempDir(), "invite.json")
		var stdout, stderr bytes.Buffer
		code := runOperatorCommand([]string{"invite", "mint", "-bus-url", stub.srv.URL, "-bus-fingerprint", stub.pin(),
			"-operator-id", operatorID, "-identity-dir", identityDir, "-out", outPath, "-json"}, &stdout, &stderr)
		if code != exitOperatorOK {
			t.Fatalf("exit = %d, want %d (the mint must never be refused over an unpinned reported fingerprint)\nstdout: %s\nstderr: %s",
				code, exitOperatorOK, stdout.String(), stderr.String())
		}
		var res map[string]interface{}
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("mint --json: %v\n%s", err, stdout.String())
		}
		return res
	}

	t.Run("reported fingerprint is not one of the -bus-fingerprint pins: warns", func(t *testing.T) {
		res := mintWith(t, otherFP)
		warnings, _ := res["warnings"].([]interface{})
		var found string
		for _, w := range warnings {
			if s, ok := w.(string); ok && strings.Contains(s, otherFP) {
				found = s
			}
		}
		if found == "" {
			t.Fatalf("--json result carries no warning naming the unpinned reported fingerprint %s: %v", otherFP, res["warnings"])
		}
		if !strings.Contains(found, "-bus-fingerprint") {
			t.Errorf("the warning does not name -bus-fingerprint: %q", found)
		}
	})

	t.Run("control: reported fingerprint matches the connected pin: no warning", func(t *testing.T) {
		stub := newMintStub(t, operatorID)
		pin := stub.pin()
		res := func() map[string]interface{} {
			stub.mu.Lock()
			stub.script = []func(http.ResponseWriter){stubMint201(pin)}
			stub.mu.Unlock()
			outPath := filepath.Join(t.TempDir(), "invite.json")
			var stdout, stderr bytes.Buffer
			code := runOperatorCommand([]string{"invite", "mint", "-bus-url", stub.srv.URL, "-bus-fingerprint", pin,
				"-operator-id", operatorID, "-identity-dir", identityDir, "-out", outPath, "-json"}, &stdout, &stderr)
			if code != exitOperatorOK {
				t.Fatalf("exit = %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
			}
			var r map[string]interface{}
			if err := json.Unmarshal(stdout.Bytes(), &r); err != nil {
				t.Fatalf("mint --json: %v\n%s", err, stdout.String())
			}
			return r
		}()
		if w, ok := res["warnings"]; ok && len(w.([]interface{})) > 0 {
			t.Errorf("a reported fingerprint matching the connected pin must not warn: %v", w)
		}
	})

	t.Run("secret_unavailable retry (exit 11) also carries the warning", func(t *testing.T) {
		// INVMINT-4-FU-FP-PINSET-WARN's comment says the warning "applies on
		// BOTH paths": a fresh mint AND a SecretUnavailable retry answer. Both
		// report minted.BusCertFingerprint, so both must be checked.
		stub := newMintStub(t, operatorID)
		stub.mu.Lock()
		stub.script = []func(http.ResponseWriter){stubReplay(otherFP)}
		stub.mu.Unlock()

		outPath := filepath.Join(t.TempDir(), "invite.json")
		var stdout, stderr bytes.Buffer
		code := runOperatorCommand([]string{"invite", "mint", "-bus-url", stub.srv.URL, "-bus-fingerprint", stub.pin(),
			"-operator-id", operatorID, "-identity-dir", identityDir, "-out", outPath, "-json"}, &stdout, &stderr)
		if code != exitOperatorSecretUnavailable {
			t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", code, exitOperatorSecretUnavailable, stdout.String(), stderr.String())
		}
		var res map[string]interface{}
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("mint --json: %v\n%s", err, stdout.String())
		}
		warnings, _ := res["warnings"].([]interface{})
		var found string
		for _, w := range warnings {
			if s, ok := w.(string); ok && strings.Contains(s, otherFP) {
				found = s
			}
		}
		if found == "" {
			t.Fatalf("the secret_unavailable (exit 11) --json result carries no warning naming the unpinned reported fingerprint %s: %v", otherFP, res["warnings"])
		}
	})

	t.Run("two-pin rotation set: reported fingerprint is the SECOND pin: no warning", func(t *testing.T) {
		// A rotation set is -bus-fingerprint given twice (old pin, new pin).
		// The bus's reported fingerprint matching EITHER one must not warn,
		// not only the first.
		stub := newMintStub(t, operatorID)
		pin := stub.pin()
		stub.mu.Lock()
		stub.script = []func(http.ResponseWriter){stubMint201(pin)}
		stub.mu.Unlock()

		outPath := filepath.Join(t.TempDir(), "invite.json")
		var stdout, stderr bytes.Buffer
		code := runOperatorCommand([]string{"invite", "mint", "-bus-url", stub.srv.URL,
			"-bus-fingerprint", otherFP, "-bus-fingerprint", pin,
			"-operator-id", operatorID, "-identity-dir", identityDir, "-out", outPath, "-json"}, &stdout, &stderr)
		if code != exitOperatorOK {
			t.Fatalf("exit = %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
		}
		var res map[string]interface{}
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("mint --json: %v\n%s", err, stdout.String())
		}
		if w, ok := res["warnings"]; ok && len(w.([]interface{})) > 0 {
			t.Errorf("a reported fingerprint matching the SECOND pin in a rotation set must not warn: %v", w)
		}
	})

	t.Run("-out - -json: stdout is only the blob, the warning goes to stderr", func(t *testing.T) {
		// Security LOW on this change: with -out - there is no JSON result
		// object, so before the fix -json dropped every warning on this path.
		stub := newMintStub(t, operatorID)
		stub.mu.Lock()
		stub.script = []func(http.ResponseWriter){stubMint201(otherFP)}
		stub.mu.Unlock()

		var stdout, stderr bytes.Buffer
		code := runOperatorCommand([]string{"invite", "mint", "-bus-url", stub.srv.URL, "-bus-fingerprint", stub.pin(),
			"-operator-id", operatorID, "-identity-dir", identityDir, "-out", "-", "-json"}, &stdout, &stderr)
		if code != exitOperatorOK {
			t.Fatalf("exit = %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
		}
		if !strings.Contains(stderr.String(), "warning: ") || !strings.Contains(stderr.String(), otherFP) {
			t.Fatalf("-out - -json: stderr carries no warning naming the unpinned reported fingerprint %s:\n%s", otherFP, stderr.String())
		}
		if strings.Contains(stdout.String(), "warning") {
			t.Errorf("-out - -json: stdout must be the blob only, got a warning in it:\n%s", stdout.String())
		}
	})
}

// TestInviteBlobOmitsLabel is INVMINT-4-FU-LABEL-IN-BLOB: an operator -label is
// an operator note, and it must never travel in the invite blob handed to the
// redeeming agent, offline or online — only in the operator-facing output
// (the offline command's human output, and the online command's --json
// RESULT, which is NOT the blob).
func TestInviteBlobOmitsLabel(t *testing.T) {
	const label = "do-not-leak-this-label"

	t.Run("offline: -json output IS the blob and carries no label", func(t *testing.T) {
		dir, _, _ := initDataDir(t)
		code, stdout, stderr := runMint(t, "-data-dir", dir, "-bus-address", "https://bus.example:8443", "-label", label, "-json")
		if code != exitInviteOK {
			t.Fatalf("exit = %d\nstdout: %s\nstderr: %s", code, stdout, stderr)
		}
		if strings.Contains(stdout, `"label"`) || strings.Contains(stdout, label) {
			t.Fatalf("offline -json output carries the -label value:\n%s", stdout)
		}
		var blob inviteBlob
		if err := json.Unmarshal([]byte(stdout), &blob); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
	})

	t.Run("online: -out <file> blob carries no label, but the --json RESULT does", func(t *testing.T) {
		identityDir := filepath.Join(t.TempDir(), "op")
		var kgOut, kgErr bytes.Buffer
		if code := runOperatorCommand([]string{"keygen", "-identity-dir", identityDir, "-json"}, &kgOut, &kgErr); code != exitOperatorOK {
			t.Fatalf("keygen exit %d: %s", code, kgErr.String())
		}
		const operatorID = "op:bus-stub.minter-abcdef"
		stub := newMintStub(t, operatorID)
		stub.mu.Lock()
		stub.script = []func(http.ResponseWriter){stubMint201(stub.pin())}
		stub.mu.Unlock()

		outPath := filepath.Join(t.TempDir(), "invite.json")
		var stdout, stderr bytes.Buffer
		code := runOperatorCommand([]string{"invite", "mint", "-bus-url", stub.srv.URL, "-bus-fingerprint", stub.pin(),
			"-operator-id", operatorID, "-identity-dir", identityDir, "-out", outPath, "-label", label, "-json"}, &stdout, &stderr)
		if code != exitOperatorOK {
			t.Fatalf("exit = %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
		}
		var res map[string]interface{}
		if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
			t.Fatalf("unmarshal result: %v\n%s", err, stdout.String())
		}
		if res["label"] != label {
			t.Fatalf("--json RESULT does not carry the operator's label: %v", res["label"])
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("reading blob file: %v", err)
		}
		if bytes.Contains(raw, []byte(`"label"`)) || bytes.Contains(raw, []byte(label)) {
			t.Fatalf("the blob FILE carries the -label value; it must never reach the redeeming agent:\n%s", raw)
		}
	})

	t.Run("online: -out - blob on stdout carries no label", func(t *testing.T) {
		identityDir := filepath.Join(t.TempDir(), "op")
		var kgOut, kgErr bytes.Buffer
		if code := runOperatorCommand([]string{"keygen", "-identity-dir", identityDir, "-json"}, &kgOut, &kgErr); code != exitOperatorOK {
			t.Fatalf("keygen exit %d: %s", code, kgErr.String())
		}
		const operatorID = "op:bus-stub.minter-abcdef"
		stub := newMintStub(t, operatorID)
		stub.mu.Lock()
		stub.script = []func(http.ResponseWriter){stubMint201(stub.pin())}
		stub.mu.Unlock()

		var stdout, stderr bytes.Buffer
		code := runOperatorCommand([]string{"invite", "mint", "-bus-url", stub.srv.URL, "-bus-fingerprint", stub.pin(),
			"-operator-id", operatorID, "-identity-dir", identityDir, "-out", "-", "-label", label}, &stdout, &stderr)
		if code != exitOperatorOK {
			t.Fatalf("exit = %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
		}
		if strings.Contains(stdout.String(), `"label"`) || strings.Contains(stdout.String(), label) {
			t.Fatalf("-out - stdout (the blob) carries the -label value:\n%s", stdout.String())
		}
		var stdoutBlob client.Invite
		if err := json.Unmarshal(stdout.Bytes(), &stdoutBlob); err != nil || stdoutBlob.InviteSecret == "" {
			t.Fatalf("-out - stdout is not a blob with a secret (err %v): %s", err, stdout.String())
		}
	})
}
