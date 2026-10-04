package main

// INVMINT-5: `agent-bus operator invite list|revoke`, proven against the
// COMPILED binary and a REAL running bus, the same way TestOperatorWhoamiOnline
// proves whoami: argv dispatch in main(), the flag parsing in
// operator_invite_admin.go, client.Operator's pinned mutual TLS, and the
// server's operator invite routes are all exercised.

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// inviteAdminListDoc and inviteAdminRevokeDoc decode the -json output with the
// command's own result types, so a renamed field fails here.
func inviteAdminListDoc(t *testing.T, out string) operatorInviteListResult {
	t.Helper()
	var doc operatorInviteListResult
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("operator invite list -json is not one JSON object: %v\n%s", err, out)
	}
	if !doc.OK {
		t.Fatalf("operator invite list -json ok=false:\n%s", out)
	}
	return doc
}

func inviteAdminFind(t *testing.T, doc operatorInviteListResult, id string) operatorInviteJSON {
	t.Helper()
	for _, inv := range doc.Invites {
		if inv.InviteID == id {
			return inv
		}
	}
	t.Fatalf("invite %s is not in the list: %+v", id, doc.Invites)
	return operatorInviteJSON{}
}

// TestInviteAdminRevokeAndListOnline is INVMINT-5's CLI acceptance test:
// keygen -> add -> offline mint of two invites (bus stopped) -> start ->
// list, revoke, revoke again, refusals, redeem refused -> restart -> list.
func TestInviteAdminRevokeAndListOnline(t *testing.T) {
	bin := buildAgentBusBinary(t)
	dir, busID := operatorDataDir(t)

	var printed []string
	run := func(args ...string) (string, string, int) {
		t.Helper()
		out, errOut, code := runBinaryEnv(t, bin, nil, args...)
		printed = append(printed, out, errOut)
		return out, errOut, code
	}

	// --- operator identity and registration, bus stopped ---
	identityDir := filepath.Join(t.TempDir(), "operator-identity")
	out, errOut, code := run("operator", "keygen", "-identity-dir", identityDir, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator keygen exit = %d\n%s\n%s", code, out, errOut)
	}
	var kg operatorKeygenResult
	if err := json.Unmarshal([]byte(out), &kg); err != nil {
		t.Fatalf("keygen -json: %v\n%s", err, out)
	}
	out, errOut, code = run("operator", "add", "-data-dir", dir, "-name", "inviteadmin",
		"-auth-pub", kg.AuthPublicKey, "-cert-fingerprint", kg.CertFingerprint, "-json")
	if code != exitOperatorOK {
		t.Fatalf("operator add exit = %d\n%s\n%s", code, out, errOut)
	}
	operatorID := onlyOperatorID(t, out)
	busFP, _ := decodeOperatorJSON(t, out)["bus_cert_fingerprint"].(string)
	if busFP == "" {
		t.Fatalf("operator add printed no bus_cert_fingerprint:\n%s", out)
	}

	// --- two invites minted OFFLINE, bus stopped ---
	out, errOut, code = run("invite", "mint", "-data-dir", dir, "-bus-address", "https://127.0.0.1:8443",
		"-count", "2", "-label", "pool-a", "-json")
	if code != exitInviteOK {
		t.Fatalf("invite mint exit = %d\n%s\n%s", code, out, errOut)
	}
	var blobs []inviteBlob
	dec := json.NewDecoder(strings.NewReader(out))
	for dec.More() {
		var b inviteBlob
		if err := dec.Decode(&b); err != nil {
			t.Fatalf("decoding mint -json: %v\n%s", err, out)
		}
		blobs = append(blobs, b)
	}
	if len(blobs) != 2 || blobs[0].InviteSecret == "" || blobs[1].InviteSecret == "" {
		t.Fatalf("mint -count 2 printed %d invites (secrets present?):\n%s", len(blobs), out)
	}
	revokeID, keepID := blobs[0].InviteID, blobs[1].InviteID
	secrets := []string{blobs[0].InviteSecret, blobs[1].InviteSecret}

	// --- start the bus ---
	seedSuffixFloorsFile(t, dir)
	proc := startServer(t, dir)
	addr := proc.awaitServerStarted(t)
	url := busURL(addr, "")
	conn := []string{"-bus-url", url, "-bus-fingerprint", busFP, "-operator-id", operatorID, "-identity-dir", identityDir}
	listArgs := append([]string{"operator", "invite", "list"}, conn...)
	revokeArgs := func(extra ...string) []string {
		return append(append([]string{"operator", "invite", "revoke"}, conn...), extra...)
	}

	// --- list: both open, labels present, no secret material ---
	out, errOut, code = run(append(listArgs, "-json")...)
	if code != exitOperatorOK {
		t.Fatalf("operator invite list exit = %d\n%s\n%s\n%s", code, out, errOut, proc.stderr())
	}
	doc := inviteAdminListDoc(t, out)
	if len(doc.Invites) != 2 || doc.BusURL != url {
		t.Fatalf("list = %+v, want 2 invites on %s", doc, url)
	}
	for _, id := range []string{revokeID, keepID} {
		inv := inviteAdminFind(t, doc, id)
		if inv.State != "open" || inv.Label != "pool-a" || inv.BusID != busID || inv.ExpiresAt == "" || inv.CreatedAt == "" {
			t.Fatalf("invite %s = %+v, want open, label pool-a, bus %s, with times", id, inv, busID)
		}
	}
	if strings.Contains(out, "secret_sha256") || strings.Contains(out, secrets[0]) || strings.Contains(out, secrets[1]) {
		t.Fatalf("list -json carries a secret field:\n%s", out)
	}

	// --- revoke X ---
	out, errOut, code = run(revokeArgs("-id", revokeID, "-reason", "leaked", "-json")...)
	if code != exitOperatorOK {
		t.Fatalf("operator invite revoke exit = %d\n%s\n%s\n%s", code, out, errOut, proc.stderr())
	}
	var rev operatorInviteRevokeResult
	if err := json.Unmarshal([]byte(out), &rev); err != nil {
		t.Fatalf("revoke -json: %v\n%s", err, out)
	}
	if !rev.OK || rev.AlreadyRevoked || rev.Invite.InviteID != revokeID || rev.Invite.State != "revoked" ||
		rev.Invite.RevokedReason != "leaked" || rev.Invite.RevokedAt == "" {
		t.Fatalf("revoke = %+v, want ok, not already revoked, %s revoked (leaked)", rev, revokeID)
	}
	// No revoker on the record or the wire (a revoked_by key would fail open
	// on rollback); the bus log line below is the only attribution.
	if strings.Contains(out, "revoked_by") {
		t.Fatalf("revoke -json carries revoked_by:\n%s", out)
	}
	firstRevokedAt := rev.Invite.RevokedAt
	attributed := 0
	for _, l := range proc.snapshot() {
		kv := parseLogfmt(l)
		if kv["msg"] == "online invite revoke" && kv["operator_id"] == operatorID && kv["invite_id"] == revokeID {
			attributed++
		}
	}
	if attributed != 1 {
		t.Fatalf("the bus logged %d `online invite revoke` lines naming %s and %s, want 1\n%s", attributed, operatorID, revokeID, proc.stderr())
	}

	// --- revoke again, different reason: success, original revocation ---
	out, errOut, code = run(revokeArgs("-id", revokeID, "-reason", "second try", "-json")...)
	if code != exitOperatorOK {
		t.Fatalf("second revoke exit = %d, want 0\n%s\n%s", code, out, errOut)
	}
	rev = operatorInviteRevokeResult{}
	if err := json.Unmarshal([]byte(out), &rev); err != nil {
		t.Fatalf("second revoke -json: %v\n%s", err, out)
	}
	if !rev.OK || !rev.AlreadyRevoked || rev.Invite.RevokedReason != "leaked" || rev.Invite.RevokedAt != firstRevokedAt {
		t.Fatalf("second revoke = %+v, want already_revoked=true with the ORIGINAL reason and time", rev)
	}

	// --- an unknown, well-formed id: exit 15, error_code invite_unknown ---
	out, errOut, code = run(revokeArgs("-id", "inv-aaaaaaaaaaaaaaaa", "-reason", "nope", "-json")...)
	if code != exitOperatorInviteUnknown {
		t.Fatalf("revoke of an unknown id exit = %d, want %d\n%s\n%s", code, exitOperatorInviteUnknown, out, errOut)
	}
	var fail operatorInviteFailJSON
	if err := json.Unmarshal([]byte(out), &fail); err != nil {
		t.Fatalf("unknown-id failure -json: %v\n%s", err, out)
	}
	if fail.OK || fail.ExitCode != exitOperatorInviteUnknown || fail.ErrorCode != "invite_unknown" {
		t.Fatalf("unknown-id failure = %+v, want ok=false exit_code=15 error_code=invite_unknown\n%s", fail, out)
	}

	// --- usage: missing -reason, missing -id, malformed -id, control char ---
	for _, tc := range []struct {
		name  string
		extra []string
	}{
		{"missing -reason", []string{"-id", keepID}},
		{"missing -id", []string{"-reason", "x"}},
		{"malformed -id", []string{"-id", "inv-NOTBASE32!", "-reason", "x"}},
		{"control char in reason", []string{"-id", keepID, "-reason", "a\x1bb"}},
	} {
		out, errOut, code = run(revokeArgs(append(tc.extra, "-json")...)...)
		if code != exitOperatorUsage {
			t.Fatalf("%s: exit = %d, want %d\n%s\n%s", tc.name, code, exitOperatorUsage, out, errOut)
		}
		assertOperatorJSONFailure(t, out, exitOperatorUsage)
	}

	// --- the revoked invite cannot be redeemed ---
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	igeAssertInviteRefused(t, dir, addr, base64.StdEncoding.EncodeToString(pub), blobs[0], "revoked-online")

	// --- human list names the id and the revocation ---
	out, errOut, code = run(listArgs...)
	if code != exitOperatorOK {
		t.Fatalf("human list exit = %d\n%s\n%s", code, out, errOut)
	}
	var revLine string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, revokeID) {
			revLine = l
		}
	}
	if !strings.Contains(revLine, "revoked") || !strings.Contains(revLine, "(leaked)") || !strings.Contains(revLine, "label: pool-a") {
		t.Fatalf("human list line for %s = %q, want revoked (leaked) and the label\n%s", revokeID, revLine, out)
	}
	if !strings.Contains(out, keepID) {
		t.Fatalf("human list does not name %s:\n%s", keepID, out)
	}

	// --- RESTART: the revocation is durable (invariants 4, 5) ---
	proc.signal(t, syscall.SIGTERM)
	if c := proc.awaitExit(t, shutdownTimeout); c != 0 {
		t.Fatalf("server exit after SIGTERM = %d\n%s", c, proc.stderr())
	}
	proc2 := startServer(t, dir)
	addr2 := proc2.awaitServerStarted(t)
	conn[1] = busURL(addr2, "")
	listArgs = append([]string{"operator", "invite", "list"}, conn...)
	out, errOut, code = run(append(listArgs, "-json")...)
	if code != exitOperatorOK {
		t.Fatalf("list after restart exit = %d\n%s\n%s\n%s", code, out, errOut, proc2.stderr())
	}
	doc = inviteAdminListDoc(t, out)
	if got := inviteAdminFind(t, doc, revokeID); got.State != "revoked" || got.RevokedReason != "leaked" || got.RevokedAt != firstRevokedAt {
		t.Fatalf("after restart %s = %+v, want revoked (leaked) at %s", revokeID, got, firstRevokedAt)
	}
	if got := inviteAdminFind(t, doc, keepID); got.State != "open" {
		t.Fatalf("after restart %s = %+v, want open", keepID, got)
	}
	if strings.Contains(out, "revoked_by") {
		t.Fatalf("list -json after restart carries revoked_by:\n%s", out)
	}
	// No durable record carries revoked_by: a binary that predates the key
	// discards such a revocation on replay and re-opens the invite.
	var onDisk []byte
	if err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		onDisk = append(onDisk, b...)
		return err
	}); err != nil {
		t.Fatalf("reading the data dir: %v", err)
	}
	if !bytes.Contains(onDisk, []byte("revoked_reason")) {
		t.Fatal("control: the data dir holds no revoked_reason, so the revoked_by check below reads nothing")
	}
	if bytes.Contains(onDisk, []byte("revoked_by")) {
		t.Fatal("the data dir holds a revoked_by key; an older binary discards that revocation on replay and re-opens the invite")
	}

	// --- no command printed an invite secret except mint itself ---
	for _, p := range printed[2*3:] { // skip keygen, add, mint
		for _, s := range secrets {
			if strings.Contains(p, s) {
				t.Fatalf("an operator invite command printed an invite secret:\n%s", p)
			}
		}
	}
}

// TestInviteAdminRevokeAndListUsage covers the dispatcher in process.
func TestInviteAdminRevokeAndListUsage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		want     int
		wantOut  bool // usage on stdout (help) rather than stderr
		wantText string
	}{
		{"no args", nil, exitOperatorUsage, false, "USAGE"},
		{"unknown verb", []string{"frobnicate"}, exitOperatorUsage, false, "unknown subcommand"},
		{"-h", []string{"-h"}, exitOperatorOK, true, "USAGE"},
		{"list -h", []string{"list", "-h"}, exitOperatorOK, true, "USAGE"},
		{"revoke -h", []string{"revoke", "-h"}, exitOperatorOK, true, "USAGE"},
		{"list stray arg", []string{"list", "extra"}, exitOperatorUsage, false, "unexpected argument"},
		{"revoke bad flag", []string{"revoke", "-nosuch"}, exitOperatorUsage, false, "USAGE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := runOperatorInvite(tc.args, &stdout, &stderr); got != tc.want {
				t.Fatalf("exit = %d, want %d\nstdout: %s\nstderr: %s", got, tc.want, stdout.String(), stderr.String())
			}
			where := stderr.String()
			if tc.wantOut {
				where = stdout.String()
			}
			if !strings.Contains(where, tc.wantText) {
				t.Fatalf("output does not contain %q\nstdout: %s\nstderr: %s", tc.wantText, stdout.String(), stderr.String())
			}
		})
	}

	// Dispatch from `agent-bus operator`.
	var stdout, stderr bytes.Buffer
	if got := runOperatorCommand([]string{"invite"}, &stdout, &stderr); got != exitOperatorUsage ||
		!strings.Contains(stderr.String(), "agent-bus operator invite") {
		t.Fatalf("operator invite (no verb) exit = %d\nstderr: %s", got, stderr.String())
	}
}

// TestInviteAdminRevokeAndListRefusalExitCodes pins the revoke refusal codes
// to exits 15-17 (appended after invite mint's 11-14) and the -json
// error_code, in process. Any other client error keeps
// classifyOperatorOnlineError's code.
func TestInviteAdminRevokeAndListRefusalExitCodes(t *testing.T) {
	for _, tc := range []struct {
		status   int
		code     string
		wantExit int
		wantJSON string
	}{
		{404, client.ErrorCodeInviteUnknown, exitOperatorInviteUnknown, "invite_unknown"},
		{409, client.ErrorCodeInviteAlreadyRedeemed, exitOperatorInviteRedeemed, "invite_already_redeemed"},
		{409, client.ErrorCodeInviteBusy, exitOperatorInviteBusy, "invite_busy"},
		{409, "something_else", exitOperatorFailed, ""},
	} {
		err := &client.Error{Kind: client.KindRejected, Op: "operator invite revoke", Message: "refused", Status: tc.status, Code: tc.code}
		var out, errOut strings.Builder
		if got := operatorInviteFail(&out, &errOut, true, "invite revoke", err, nil); got != tc.wantExit {
			t.Errorf("code %q: exit = %d, want %d", tc.code, got, tc.wantExit)
		}
		var doc struct {
			ExitCode  int    `json:"exit_code"`
			ErrorCode string `json:"error_code"`
		}
		if jerr := json.Unmarshal([]byte(out.String()), &doc); jerr != nil {
			t.Fatalf("code %q: -json failure is not JSON: %v\n%s", tc.code, jerr, out.String())
		}
		if doc.ExitCode != tc.wantExit || (tc.wantJSON != "" && doc.ErrorCode != tc.wantJSON) {
			t.Errorf("code %q: json = %+v, want exit_code=%d error_code=%q", tc.code, doc, tc.wantExit, tc.wantJSON)
		}
	}
}
