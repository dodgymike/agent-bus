package main

// `agent-bus operator invite mint` (INVMINT-4): mint an invite on the RUNNING
// bus through the operator plane, so the operator does not have to stop the
// bus the way the offline `agent-bus invite mint` does. The offline command is
// unchanged and remains the bootstrap path (no operator credential exists
// before the bus has an identity) and the fallback.
//
// It is on `agent-bus`, under `operator`, for the reason operator_online.go
// gives: it is an operator capability, and `agent-busctl` is the agent's
// surface. Every request goes through client.Operator.MintInvite (invariant 7);
// nothing here writes HTTP or TLS.
//
// # WHERE THE SECRET GOES
//
// The invite secret is a bearer credential. It is written ONLY to -out: a file
// created here with O_EXCL and mode 0600 (an existing path is refused, never
// overwritten), or stdout when -out is "-". It is never in the --json result,
// the human output, an error, or a log line. The file is created BEFORE the
// request is sent, so a path that cannot be written is found before an invite
// exists rather than after its secret has been received.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

const operatorInviteUsage = `agent-bus operator invite — invites on the RUNNING bus, as an operator

USAGE
  agent-bus operator invite mint -out <path|-> [-label <text>] [-ttl <dur>]
        [-idempotency-key <key>] -bus-url <https-url> -bus-fingerprint <64 hex>
        -operator-id <operator-id> -identity-dir <dir> [-timeout <dur>] [-json]
  agent-bus operator invite list   <connection flags> [-json]
  agent-bus operator invite revoke -id <invite-id> -reason <text>
        <connection flags> [-json]

Mint an invite without stopping the bus. The bus must be RUNNING; the
connection flags are those of "agent-bus operator whoami" (same env fallbacks:
AGENT_BUS_OPERATOR_URL, AGENT_BUS_OPERATOR_FINGERPRINT, AGENT_BUS_OPERATOR_ID,
AGENT_BUS_OPERATOR_IDENTITY_DIR). The offline "agent-bus invite mint" still
works with the bus stopped.

FLAGS
  -out <path>               REQUIRED. Where the invite blob (which holds the
                            secret) is written: a NEW file, created mode 0600;
                            an existing path is refused. "-" writes the blob to
                            stdout instead. The blob is the same JSON object
                            "agent-bus invite mint -json" prints, and
                            "agent-busctl enrol --invite-file <path>" redeems it.
  -label <text>             optional operator note, at most 128 bytes; never
                            shown to whoever redeems the invite.
  -ttl <dur>                invite lifetime in whole seconds (e.g. 30m, 2h);
                            0 or absent = the bus default (24h); at most 168h.
  -idempotency-key <key>    1-128 bytes of [A-Za-z0-9._-]. Default: a fresh
                            random key per run. Repeating a run with the key it
                            reported tells you whether that mint happened: the
                            bus answers with the same invite, WITHOUT its
                            secret (exit 11).
  -json                     one JSON object on stdout. It never contains the
                            secret. With -out -, stdout is the blob itself.

The secret is printed nowhere except -out. The bus keeps only its digest: a
secret that is lost cannot be recovered -- revoke that invite and mint another.

EXIT CODES
  0  minted; the blob was written to -out
  1  failed (if an invite id is named, that invite may exist: revoke it)
  2  usage, or -out names a path that already exists
  7-10  as for "agent-bus operator whoami" (unreachable, pin mismatch,
        operator refused, unusable identity directory)
  11 the idempotency key already minted an invite; the secret is unavailable
     and no blob was written. Revoke that invite and mint again with a new key
  12 the idempotency key was used before with a different label or ttl;
     nothing was minted
  13 a mint with this idempotency key is still in progress; repeat with the
     same key shortly
  14 the bus refused the mint (invalid label or ttl, open-invite cap, invite
     table full); nothing was minted
` + operatorInviteAdminUsage

// operatorInviteMintResult is the --json success (and exit-11) shape. It has
// NO secret field, on purpose.
type operatorInviteMintResult struct {
	OK                 bool     `json:"ok"`
	InviteID           string   `json:"invite_id"`
	BusID              string   `json:"bus_id"`
	BusAddress         string   `json:"bus_address"`
	BusCertFingerprint string   `json:"bus_cert_fingerprint"`
	CreatedAt          string   `json:"created_at"`
	ExpiresAt          string   `json:"expires_at"`
	Label              string   `json:"label,omitempty"`
	Out                string   `json:"out,omitempty"`
	IdempotencyKey     string   `json:"idempotency_key"`
	SecretUnavailable  bool     `json:"secret_unavailable,omitempty"`
	Error              string   `json:"error,omitempty"`
	Remedy             string   `json:"remedy,omitempty"`
	ExitCode           int      `json:"exit_code,omitempty"`
	Warnings           []string `json:"warnings,omitempty"`
}

// runOperatorInvite dispatches `agent-bus operator invite <subcommand>`.
func runOperatorInvite(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, operatorInviteUsage)
		return exitOperatorUsage
	}
	switch args[0] {
	case "mint":
		return runOperatorInviteMint(args[1:], stdout, stderr)
	case "list":
		// operator_invite_admin.go (INVMINT-5).
		return runOperatorInviteList(args[1:], stdout, stderr)
	case "revoke":
		// operator_invite_admin.go (INVMINT-5).
		return runOperatorInviteRevoke(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		fmt.Fprint(stdout, operatorInviteUsage)
		return exitOperatorOK
	default:
		fmt.Fprintf(stderr, "agent-bus operator invite: unknown subcommand %q\n\n", client.TerminalSafe(args[0], false))
		fmt.Fprint(stderr, operatorInviteUsage)
		return exitOperatorUsage
	}
}

// inviteMintFingerprintWarning checks whether the bus's REPORTED certificate
// fingerprint (minted.BusCertFingerprint) is one of the pins this command
// connected with (-bus-fingerprint, already env-applied by connect), and
// returns a warning describing the mismatch, or "" when it matches one of
// them.
//
// This NEVER refuses the mint: the invite is already durable on the bus, and
// refusing here would lose the secret for nothing — a certificate rotation can
// legitimately report a new fingerprint mid-rollover (invariant 11 requires
// the bus to serve TWO certificates during one). It only warns, because the
// invite blob carries the REPORTED fingerprint (not the pin this command
// connected with), so a redeeming agent ends up pinning whatever the bus just
// said, and an operator handing that blob on deserves to know it did not match
// what they expected.
//
// A pin or fingerprint that fails to parse is not reported here: connect()
// already validated the pins before the request was ever sent, and an
// unparseable minted.BusCertFingerprint is caught elsewhere (mintedFromResponse
// in client/operatorinvite.go refuses the mint outright).
func inviteMintFingerprintWarning(pins []string, reportedFP string) string {
	pinSet, err := client.ParseBusPinSet(pins)
	if err != nil {
		return ""
	}
	fp, err := client.ParseBusFingerprint(reportedFP)
	if err != nil {
		return ""
	}
	if pinSet.Contains(fp) {
		return ""
	}
	return "the bus reported certificate fingerprint " + reportedFP +
		", which is not one of the -bus-fingerprint pins this command connected with (" + pinSet.String() + "); " +
		"the invite blob carries the reported fingerprint, so a redeeming agent will pin that certificate; " +
		"if the bus is not mid-rotation, check the bus before handing the blob over"
}

// secretUnavailableRemedy is what the operator is told on exit 11.
func secretUnavailableRemedy(inviteID, expiresAt string) string {
	return "the bus keeps only a digest of the secret, so it cannot be recovered. Revoke invite " + inviteID +
		" with `agent-bus operator invite revoke -id " + inviteID + " -reason <why>` (until then it stays redeemable by whoever holds the secret, until it expires at " + expiresAt +
		") and mint a new invite: omit -idempotency-key, or pass a new one"
}

func runOperatorInviteMint(args []string, stdout, stderr io.Writer) int {
	const sub = "invite mint"
	var (
		conn   operatorConnFlags
		out    string
		label  string
		ttl    time.Duration
		key    string
		asJSON bool
	)
	fs := flag.NewFlagSet("agent-bus operator invite mint", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	conn.register(fs)
	fs.StringVar(&out, "out", "", "REQUIRED: new file for the invite blob (created 0600), or - for stdout")
	fs.StringVar(&label, "label", "", "optional operator note, at most 128 bytes")
	fs.DurationVar(&ttl, "ttl", 0, "invite lifetime; 0 = the bus default (24h)")
	fs.StringVar(&key, "idempotency-key", "", "idempotency key; default: generated per run")
	fs.BoolVar(&asJSON, "json", false, "emit the result as one JSON object on stdout (never the secret)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, operatorInviteUsage)
			return exitOperatorOK
		}
		fmt.Fprint(stderr, operatorInviteUsage)
		return exitOperatorUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprint(stderr, "agent-bus operator invite mint: unexpected argument\n")
		return exitOperatorUsage
	}
	if out == "" {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError(
			"-out is required: the invite blob holds a secret and is written only where you ask",
			"pass -out <new file> (created mode 0600), or -out - to write the blob to stdout"))
	}
	if ttl < 0 || ttl%time.Second != 0 {
		return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError(
			"-ttl must be 0 or a positive whole number of seconds", "pass e.g. -ttl 30m or -ttl 2h, or omit it for the bus default (24h)"))
	}

	op, cmdErr := conn.connect()
	if cmdErr != nil {
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}

	// Create the destination BEFORE the invite exists. O_EXCL refuses an
	// existing path (and a symlink planted there), so nothing is overwritten.
	var f *os.File
	if out != "-" {
		var err error
		f, err = os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				return operatorFail(stdout, stderr, asJSON, sub, usageOperatorError(
					"-out "+client.TerminalSafe(out, false)+" already exists; it is never overwritten",
					"choose a new path, or remove the old file if you are sure it holds nothing you need"))
			}
			return operatorFail(stdout, stderr, asJSON, sub, &operatorCmdError{code: exitOperatorFailed,
				msg:    "cannot create -out " + client.TerminalSafe(out, false) + ": " + client.TerminalSafe(err.Error(), false),
				remedy: "check the directory exists and is writable; nothing was minted"})
		}
		// The mode argument is filtered by the umask; set it exactly.
		if err := f.Chmod(0o600); err != nil {
			discardOutFile(f, out)
			return operatorFail(stdout, stderr, asJSON, sub, &operatorCmdError{code: exitOperatorFailed,
				msg:    "cannot set mode 0600 on -out " + client.TerminalSafe(out, false) + ": " + client.TerminalSafe(err.Error(), false),
				remedy: "nothing was minted; choose a path on a filesystem that supports file modes"})
		}
	}

	minted, err := op.MintInvite(context.Background(), client.OperatorInviteMintOptions{
		Label: label, TTL: ttl, IdempotencyKey: key,
	})
	warnings := op.Warnings()
	if err != nil {
		if f != nil {
			discardOutFile(f, out)
		}
		cmdErr := classifyInviteMintError(err)
		cmdErr.warnings = warnings
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	// INVMINT-4-FU-FP-PINSET-WARN: applies on BOTH paths below (a fresh mint and
	// a SecretUnavailable retry answer), because both report
	// minted.BusCertFingerprint and both could be mid-rotation.
	if w := inviteMintFingerprintWarning(conn.pins, minted.BusCertFingerprint); w != "" {
		warnings = append(warnings, w)
	}

	res := operatorInviteMintResult{
		OK:                 true,
		InviteID:           minted.InviteID,
		BusID:              minted.BusID,
		BusAddress:         minted.BusAddress,
		BusCertFingerprint: minted.BusCertFingerprint,
		CreatedAt:          minted.CreatedAt.UTC().Format(time.RFC3339Nano),
		ExpiresAt:          minted.ExpiresAt.UTC().Format(time.RFC3339Nano),
		Label:              label,
		IdempotencyKey:     minted.IdempotencyKey,
		Warnings:           warnings,
	}

	if minted.SecretUnavailable {
		if f != nil {
			discardOutFile(f, out)
		}
		res.OK = false
		res.SecretUnavailable = true
		res.ExitCode = exitOperatorSecretUnavailable
		res.Error = "idempotency key " + minted.IdempotencyKey + " already minted invite " + minted.InviteID + "; the bus no longer has its secret, so no invite blob was written"
		res.Remedy = secretUnavailableRemedy(minted.InviteID, res.ExpiresAt)
		if asJSON {
			writeOperatorJSON(stdout, stderr, sub, res)
		} else {
			for _, w := range warnings {
				fmt.Fprintf(stderr, "agent-bus operator %s: warning: %s\n", sub, w)
			}
			fmt.Fprintf(stderr, "agent-bus operator %s: %s\n  remedy: %s\n", sub, res.Error, res.Remedy)
		}
		return exitOperatorSecretUnavailable
	}

	blob := inviteBlob{
		OK:                 true,
		InviteID:           minted.InviteID,
		BusID:              minted.BusID,
		BusAddress:         minted.BusAddress,
		BusCertFingerprint: minted.BusCertFingerprint,
		// CRYPTO-4: the bus signing public key, as the bus reported it over the
		// pinned operator connection ("" from a bus built before CRYPTO-4).
		BusSigningPublicKey: minted.BusSigningPublicKey,
		InviteSecret:        minted.Secret(),
		CreatedAt:           res.CreatedAt,
		ExpiresAt:           res.ExpiresAt,
		TransportInsecure:   strings.HasPrefix(minted.BusAddress, "http://"),
	}
	raw, err := json.Marshal(blob)
	if err == nil {
		raw = append(raw, '\n')
	}

	if f == nil {
		// -out -: stdout is the blob and nothing else.
		if err == nil {
			_, err = stdout.Write(raw)
		}
		if err != nil {
			return lostSecret(stdout, stderr, asJSON, sub, minted, err, warnings)
		}
		// Warnings go to stderr with or without -json: on this path stdout is
		// the blob, so no JSON result exists to carry them, and a pin-set
		// mismatch the operator never sees is a warning that does not exist.
		for _, w := range warnings {
			fmt.Fprintf(stderr, "agent-bus operator %s: warning: %s\n", sub, w)
		}
		if !asJSON {
			fmt.Fprintf(stderr, "Minted invite %s on bus %s; it expires at %s. The invite blob on stdout holds its secret.\n",
				res.InviteID, res.BusID, res.ExpiresAt)
		}
		return exitOperatorOK
	}

	if err == nil {
		_, err = f.Write(raw)
	}
	if err == nil {
		err = f.Sync()
	}
	if err != nil {
		// A partial file would hold part of the secret; remove it (only if
		// the path is still the file this run created).
		discardOutFile(f, out)
		return lostSecret(stdout, stderr, asJSON, sub, minted, err, warnings)
	}
	created, serr := f.Stat()
	if err := f.Close(); err != nil {
		if serr == nil {
			removeIfSameFile(created, out)
		}
		return lostSecret(stdout, stderr, asJSON, sub, minted, err, warnings)
	}
	res.Out = out

	if asJSON {
		return writeOperatorJSON(stdout, stderr, sub, res)
	}
	for _, w := range warnings {
		fmt.Fprintf(stdout, "WARNING: %s\n", w)
	}
	fmt.Fprintf(stdout, "Minted invite %s on bus %s; it expires at %s.\n", res.InviteID, res.BusID, res.ExpiresAt)
	fmt.Fprintf(stdout, "The invite blob, which holds the secret, is in %s (mode 0600). It is the only copy.\n", client.TerminalSafe(out, false))
	fmt.Fprintf(stdout, "Hand it to the agent over a channel you trust; the agent redeems it with:\n")
	fmt.Fprintf(stdout, "  agent-busctl enrol --invite-file <path> --name <agent-name>\n")
	return exitOperatorOK
}

// lostSecret reports a mint that succeeded whose blob could not be written.
// The invite exists and its secret is gone.
func lostSecret(stdout, stderr io.Writer, asJSON bool, sub string, m *client.OperatorMintedInvite, cause error, warnings []string) int {
	return operatorFail(stdout, stderr, asJSON, sub, &operatorCmdError{
		code: exitOperatorFailed,
		msg: "invite " + m.InviteID + " WAS minted, but writing its blob failed (" + client.TerminalSafe(cause.Error(), false) +
			"); its secret is not recoverable",
		remedy:   secretUnavailableRemedy(m.InviteID, m.ExpiresAt.UTC().Format(time.RFC3339Nano)),
		warnings: warnings,
	})
}

// discardOutFile closes and removes the empty -out file this run created,
// when no blob will be written to it. It removes the path only if it is still
// the file this run created.
func discardOutFile(f *os.File, path string) {
	created, serr := f.Stat()
	_ = f.Close()
	if serr != nil {
		return
	}
	removeIfSameFile(created, path)
}

// removeIfSameFile removes path only if it is still the file described by
// created, so a path swapped after creation is left alone.
func removeIfSameFile(created os.FileInfo, path string) {
	if now, err := os.Lstat(path); err == nil && os.SameFile(created, now) {
		_ = os.Remove(path)
	}
}

func writeOperatorJSON(stdout, stderr io.Writer, sub string, v interface{}) int {
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(stderr, "agent-bus operator %s: writing the JSON result failed: %v\n", sub, err)
		return exitOperatorFailed
	}
	return exitOperatorOK
}

// classifyInviteMintError maps a MintInvite error onto the exit-code table:
// the mint-specific codes first, then classifyOperatorOnlineError's.
func classifyInviteMintError(err error) *operatorCmdError {
	e := classifyOperatorOnlineError(err)
	var ce *client.Error
	switch {
	case errors.Is(err, client.ErrInviteMintKeyReused):
		e.code = exitOperatorKeyReused
	case errors.Is(err, client.ErrInviteMintInFlight):
		e.code = exitOperatorMintInFlight
	case errors.As(err, &ce) && (ce.Status == 400 || ce.Status == 429 || ce.Status == 503):
		e.code = exitOperatorMintRefused
	case errors.As(err, &ce) && ce.IdempotencyKey != "" && (ce.Kind == client.KindNetwork || ce.Kind == client.KindServer):
		// Ambiguous: a request may have reached the bus. The key is what lets
		// the operator find out without minting a second invite.
		e.remedy = strings.TrimSpace(e.remedy + " An invite may have been minted: repeat this command with -idempotency-key " +
			ce.IdempotencyKey + " and the same -label and -ttl to find out (exit 11 names it; exit 0 means it was not minted before and is now).")
	}
	return e
}
