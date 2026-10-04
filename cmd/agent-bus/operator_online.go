package main

// ONLINE operator commands: `agent-bus operator whoami` (INVMINT-10), and the
// shared plumbing the later online commands (`operator invite mint|list|revoke`,
// INVMINT-4/-5) reuse: operatorConnFlags for the flags and env fallbacks,
// connect() for the client, and classifyOperatorOnlineError for the exit code.
//
// # WHY THESE ARE ON `agent-bus` AND NOT ON `agent-busctl`
//
// AUTH-10 ruled that operator commands belong on `agent-bus`, the server
// binary, and NOT on `agent-busctl`, which is the AGENT's client: an admin
// capability does not go on the agent surface. That holds for online commands
// too. `agent-bus` already links the exported client package, so a network
// client adds no dependency and no new binary. Grouping the online commands
// under `agent-bus operator …` keeps the OFFLINE `agent-bus invite mint`
// unchanged and unambiguous: offline = filesystem authority, needs the bus
// STOPPED; `operator whoami` and its successors = operator credential, need the
// bus RUNNING. A separate `agent-busop` binary was rejected (one more artefact
// to build, ship and version for no isolation gain).
//
// # NOTHING HERE WRITES HTTP OR TLS
//
// Every request goes through client.Operator (invariant 7: the client package
// is THE client), which builds the pinned mutual-TLS transport in client/pin.go
// (invariant 11). This file parses flags, constructs the client and maps its
// typed errors onto exit codes. It never prints the session token or a key.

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

// Environment fallbacks for the online operator commands. A flag, when given,
// wins. They are separate from the AGENT client's AGENT_BUS_URL /
// AGENT_BUS_FINGERPRINT / AGENT_BUS_IDENTITY on purpose: an operator and an
// agent on one machine hold different credentials, and an operator command
// that silently picked up an agent's identity directory would fail in a
// confusing place (or, worse, the reverse).
const (
	envOperatorURL         = "AGENT_BUS_OPERATOR_URL"
	envOperatorFingerprint = "AGENT_BUS_OPERATOR_FINGERPRINT" // comma-separated; at most client.MaxBusPins
	envOperatorID          = "AGENT_BUS_OPERATOR_ID"
	envOperatorIdentityDir = "AGENT_BUS_OPERATOR_IDENTITY_DIR"
)

// stringList is a repeatable string flag (-bus-fingerprint given twice during a
// certificate rotation).
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// operatorConnFlags are the flags every ONLINE operator command takes. Register
// them on the command's FlagSet, parse, then call connect.
type operatorConnFlags struct {
	busURL      string
	pins        stringList
	operatorID  string
	identityDir string
	timeout     time.Duration
}

func (f *operatorConnFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.busURL, "bus-url", "", "the running bus's https:// URL (env "+envOperatorURL+")")
	fs.Var(&f.pins, "bus-fingerprint", "the bus certificate's sha256 fingerprint, 64 hex; repeat for a rotation (env "+envOperatorFingerprint+", comma-separated)")
	fs.StringVar(&f.operatorID, "operator-id", "", "the server-minted operator id `operator add` printed (env "+envOperatorID+")")
	fs.StringVar(&f.identityDir, "identity-dir", "", "the operator identity directory `operator keygen` wrote (env "+envOperatorIdentityDir+")")
	fs.DurationVar(&f.timeout, "timeout", client.DefaultOperatorTimeout, "bound on the whole command, handshake included")
}

// applyEnv fills every flag the command line left empty from its env fallback.
func (f *operatorConnFlags) applyEnv() {
	if f.busURL == "" {
		f.busURL = os.Getenv(envOperatorURL)
	}
	if len(f.pins) == 0 {
		for _, p := range strings.Split(os.Getenv(envOperatorFingerprint), ",") {
			if p = strings.TrimSpace(p); p != "" {
				f.pins = append(f.pins, p)
			}
		}
	}
	if f.operatorID == "" {
		f.operatorID = os.Getenv(envOperatorID)
	}
	if f.identityDir == "" {
		f.identityDir = os.Getenv(envOperatorIdentityDir)
	}
}

// connect validates the flags and builds the client. It performs no network
// I/O. A missing required value is a usage error naming both the flag and the
// env var; there is never a prompt and never trust-on-first-use.
func (f *operatorConnFlags) connect() (*client.Operator, *operatorCmdError) {
	f.applyEnv()
	for _, req := range []struct{ val, flag, env string }{
		{f.busURL, "-bus-url", envOperatorURL},
		{strings.Join(f.pins, ""), "-bus-fingerprint", envOperatorFingerprint},
		{f.operatorID, "-operator-id", envOperatorID},
		{f.identityDir, "-identity-dir", envOperatorIdentityDir},
	} {
		if strings.TrimSpace(req.val) == "" {
			remedy := "pass " + req.flag + " or set " + req.env
			if req.flag == "-bus-fingerprint" {
				remedy += "; `agent-bus operator add` printed it as bus_cert_fingerprint, and the bus logs it at startup. There is deliberately no trust-on-first-use (invariant 11)"
			}
			return nil, usageOperatorError(req.flag+" is required", remedy)
		}
	}
	// Bounded HERE because client.ParseBusPinSet does not enforce
	// client.MaxBusPins (that cap guards BusPinSet.With only). The documented
	// contract is one pin, or two during a rotation; more is a mistake.
	if len(f.pins) > client.MaxBusPins {
		return nil, usageOperatorError(
			fmt.Sprintf("%d bus fingerprints given; at most %d are accepted (one, or two during a certificate rotation)", len(f.pins), client.MaxBusPins),
			"pass the fingerprint(s) the bus currently serves")
	}
	if f.timeout <= 0 {
		return nil, usageOperatorError("-timeout must be positive", "pass a duration such as 30s")
	}
	op, err := client.NewOperator(client.OperatorConfig{
		BusURL:      f.busURL,
		BusPins:     f.pins,
		OperatorID:  f.operatorID,
		IdentityDir: f.identityDir,
		Timeout:     f.timeout,
	})
	if err != nil {
		return nil, classifyOperatorOnlineError(err)
	}
	return op, nil
}

// operatorPinRemedy is the remedy for exit 8. It replaces the client's
// agent-plane remedy (see classifyOperatorOnlineError).
const operatorPinRemedy = "confirm the bus certificate fingerprint OUT OF BAND -- `agent-bus operator add` printed it as bus_cert_fingerprint, and the bus logs bus_cert_fingerprint= at startup -- then pass it as -bus-fingerprint. Never copy the fingerprint this connection presented. If the pinned certificate is merely expired, check this machine's clock first"

// classifyOperatorOnlineError maps a client error onto the operator exit-code
// table. Order matters: the identity and pin checks look through the Unwrap
// chain at sentinels, so they are tested before the coarser Kind.
func classifyOperatorOnlineError(err error) *operatorCmdError {
	// client.Error renders "<op>: <message>" and omits the low-level cause.
	// The message can still carry operator-supplied text (an invalid -bus-url
	// is echoed), so it is made terminal-safe before it reaches a terminal.
	msg, remedy := client.TerminalSafe(err.Error(), false), ""
	var ce *client.Error
	if errors.As(err, &ce) {
		remedy = ce.Remedy
	}
	code := exitOperatorFailed
	switch {
	case errors.Is(err, client.ErrOperatorIdentityUnusable),
		errors.Is(err, client.ErrOperatorSessionFileNotPrivate):
		code = exitOperatorIdentityUnusable
	case errors.Is(err, client.ErrBusFingerprintMismatch),
		errors.Is(err, client.ErrBusPresentedNoCertificate),
		errors.Is(err, client.ErrBusCertificateExpired),
		errors.Is(err, client.ErrBusCertificateUnusable):
		code = exitOperatorPinMismatch
		// The client's remedy here is written for the AGENT plane: it offers a
		// paste-ready `agent-busctl pin add <the presented fingerprint>`, which
		// is the wrong tool and hands the operator the value that answered --
		// possibly an attacker's -- as a command. Replaced, not appended to.
		remedy = operatorPinRemedy
	default:
		switch client.KindOf(err) {
		case client.KindUsage, client.KindConfig:
			code = exitOperatorUsage
			if ce != nil && ce.Op == "config" {
				// The bus URL parser's remedies name the AGENT flags
				// (--bus / AGENT_BUS_URL).
				remedy = "pass the running bus's https:// base URL as -bus-url, or set " + envOperatorURL
			}
		case client.KindAuth:
			code = exitOperatorRejected
		case client.KindNetwork:
			code = exitOperatorBusUnreachable
		}
	}
	return &operatorCmdError{code: code, msg: msg, remedy: remedy}
}

// operatorWhoamiResult is `operator whoami`'s success shape. It carries the
// session's EXPIRY, never its token.
type operatorWhoamiResult struct {
	OK               bool     `json:"ok"`
	OperatorID       string   `json:"operator_id"`
	BusURL           string   `json:"bus_url"`
	SessionExpiresAt string   `json:"session_expires_at"`
	Warnings         []string `json:"warnings,omitempty"`
}

// runOperatorWhoami is `agent-bus operator whoami`: open (or reuse) an operator
// session on a RUNNING bus and report which operator it authenticates. It is
// the connection check for every later online operator command.
func runOperatorWhoami(args []string, stdout, stderr io.Writer) int {
	const sub = "whoami"
	var (
		conn   operatorConnFlags
		asJSON bool
	)
	fs := flag.NewFlagSet("agent-bus operator whoami", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	conn.register(fs)
	fs.BoolVar(&asJSON, "json", false, "emit the result as one JSON object on stdout")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, operatorUsage)
			return exitOperatorOK
		}
		fmt.Fprint(stderr, operatorUsage)
		return exitOperatorUsage
	}
	if fs.NArg() > 0 {
		fmt.Fprint(stderr, "agent-bus operator whoami: unexpected argument\n")
		return exitOperatorUsage
	}

	op, cmdErr := conn.connect()
	if cmdErr != nil {
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	me, err := op.WhoAmI(context.Background())
	warnings := op.Warnings()
	if err != nil {
		cmdErr := classifyOperatorOnlineError(err)
		cmdErr.warnings = warnings
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	res := operatorWhoamiResult{
		OK:               true,
		OperatorID:       me.OperatorID,
		BusURL:           op.BusURL(),
		SessionExpiresAt: me.ExpiresAt.UTC().Format(time.RFC3339Nano),
		Warnings:         warnings,
	}
	if asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(res); err != nil {
			fmt.Fprintf(stderr, "agent-bus operator %s: writing the JSON result failed: %v\n", sub, err)
			return exitOperatorFailed
		}
		return exitOperatorOK
	}
	fmt.Fprintf(stdout, "Connected to %s as operator %s.\n", res.BusURL, res.OperatorID)
	fmt.Fprintf(stdout, "Session expires at %s; later commands in this identity directory reuse it.\n", res.SessionExpiresAt)
	for _, w := range warnings {
		fmt.Fprintf(stdout, "WARNING: %s\n", w)
	}
	return exitOperatorOK
}
