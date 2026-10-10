package main

// `agent-bus operator audit` (ADMIN-7): read the running bus's message audit
// trail as an OPERATOR, through client.Operator.Audit and client.AuditFollower.
// ONLINE: the authority is the operator credential (operatorConnFlags), and the
// bus must be RUNNING. It writes nothing on the bus and never prompts.
//
// One-shot (default): read ONE page from -after (or the start) and print it,
// with the next cursor. -follow: poll every -interval from -after, print new
// entries as they appear, restart from the beginning when the trail is
// replaced (dropping entries already printed), and run until interrupted
// (SIGINT/SIGTERM, exit 0) or until -follow-for elapses.
//
// An entry is an AUDIT RECORD the bus wrote, not proof that the message was
// accepted; see client.AuditEntry and DECISIONS.md (2026-10-10, ADMIN-7).
//
// Exit codes are the `agent-bus operator` table (operator.go): 0 ok, 1 failed
// (including a bus that predates the route, or a malformed answer), 2 usage,
// 7 bus unreachable, 8 pin mismatch, 9 operator credential refused, 10
// operator identity unusable, 20 the -after cursor names a trail that was
// replaced or truncated (one-shot only; -follow restarts instead).

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/dodgymike/agent-bus/client"
)

// exitOperatorAuditReplaced: the -after cursor names a position in a trail
// that was replaced, quarantined or truncated since. Nothing was read. Remedy:
// run again without -after (and skip message ids already seen). APPENDED.
const exitOperatorAuditReplaced = 20

// Follow polling bounds.
const (
	operatorAuditDefaultInterval = 2 * time.Second
	operatorAuditMinInterval     = 500 * time.Millisecond
	operatorAuditMaxInterval     = time.Minute
)

// operatorAuditResult is `operator audit -json`'s one-shot shape, and the
// shape of each line -follow -json prints.
type operatorAuditResult struct {
	OK     bool   `json:"ok"`
	BusURL string `json:"bus_url"`
	// Restarted and Duplicates: -follow only. The trail was replaced and the
	// page was read from its start; Duplicates entries already printed were
	// dropped.
	Restarted  bool             `json:"restarted,omitempty"`
	Duplicates int              `json:"duplicates,omitempty"`
	Page       client.AuditPage `json:"page"`
	Warnings   []string         `json:"warnings,omitempty"`
}

// runOperatorAudit is `agent-bus operator audit`.
func runOperatorAudit(args []string, stdout, stderr io.Writer) int {
	const sub = "audit"
	var (
		conn      operatorConnFlags
		asJSON    bool
		after     string
		limit     int
		follow    bool
		interval  time.Duration
		followFor time.Duration
	)
	fs := flag.NewFlagSet("agent-bus operator audit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {}
	conn.register(fs)
	fs.BoolVar(&asJSON, "json", false, "emit the result as JSON on stdout (one object; one line per page with -follow)")
	fs.StringVar(&after, "after", "", "resume after this cursor (a next_cursor or skip_cursor from a previous read); default: the start of the trail")
	fs.IntVar(&limit, "limit", 0, "most entries per page, 1-1000 (default: the bus default, 100)")
	fs.BoolVar(&follow, "follow", false, "keep polling for new entries until interrupted or -follow-for elapses")
	fs.DurationVar(&interval, "interval", operatorAuditDefaultInterval, "with -follow, how long to wait between polls that found nothing new (500ms-1m)")
	fs.DurationVar(&followFor, "follow-for", 0, "with -follow, stop after this long and exit 0 (default: until interrupted)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprint(stdout, operatorAuditUsage)
			return exitOperatorOK
		}
		fmt.Fprint(stderr, operatorAuditUsage)
		return exitOperatorUsage
	}
	usage := func(msg string) int {
		return operatorFail(stdout, stderr, asJSON, sub, &operatorCmdError{code: exitOperatorUsage, msg: msg})
	}
	if fs.NArg() > 0 {
		return usage("unexpected argument")
	}
	if limit < 0 || limit > client.AuditMaxLimit {
		return usage(fmt.Sprintf("-limit must be 1-%d", client.AuditMaxLimit))
	}
	if !follow && (followFor != 0 || flagSet(fs, "interval")) {
		return usage("-interval and -follow-for need -follow")
	}
	if interval < operatorAuditMinInterval || interval > operatorAuditMaxInterval {
		return usage("-interval must be between 500ms and 1m")
	}
	if followFor < 0 {
		return usage("-follow-for must not be negative")
	}

	op, cmdErr := conn.connect()
	if cmdErr != nil {
		return operatorFail(stdout, stderr, asJSON, sub, cmdErr)
	}
	if !follow {
		page, err := op.Audit(context.Background(), client.AuditOptions{After: after, Limit: limit})
		if err != nil {
			return operatorFail(stdout, stderr, asJSON, sub, classifyOperatorAuditError(err, op.Warnings()))
		}
		res := operatorAuditResult{OK: true, BusURL: op.BusURL(), Page: page, Warnings: op.Warnings()}
		if asJSON {
			return writeOperatorAuditJSON(stdout, stderr, sub, res)
		}
		writeOperatorAuditHuman(stdout, res, true)
		return exitOperatorOK
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if followFor > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, followFor)
		defer cancel()
	}
	return followOperatorAudit(ctx, op.NewAuditFollower(after, limit), op, interval, asJSON, stdout, stderr)
}

// auditFollowSource is what followOperatorAudit needs from the client, so a
// test can drive it.
type auditFollowSource interface {
	Next(ctx context.Context) (client.AuditFollowPage, error)
}

type auditOperatorInfo interface {
	BusURL() string
	Warnings() []string
}

// operatorAuditFollowRetries is how many CONSECUTIVE transient failures
// (the bus unreachable, or 503 because its audit read slots are busy) -follow
// rides out, one -interval apart, before it exits with the failure.
const operatorAuditFollowRetries = 5

// followOperatorAudit polls f until ctx ends. A page is printed when it has
// entries, gaps, duplicates or a restart, or when its stop state differs from
// the last one printed. A full page whose cursor moved is followed
// immediately by the next poll; otherwise the next poll waits interval.
func followOperatorAudit(ctx context.Context, f auditFollowSource, op auditOperatorInfo, interval time.Duration, asJSON bool, stdout, stderr io.Writer) int {
	const sub = "audit"
	lastState := ""
	lastCursor := ""
	first := true
	failures := 0
	wait := func() bool {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(interval):
			return true
		}
	}
	for {
		if ctx.Err() != nil {
			return exitOperatorOK
		}
		p, err := f.Next(ctx)
		if err != nil {
			if ctx.Err() != nil {
				// Interrupted or -follow-for elapsed mid-request: a clean stop.
				return exitOperatorOK
			}
			if auditFollowTransient(err) && failures < operatorAuditFollowRetries {
				failures++
				fmt.Fprintf(stderr, "agent-bus operator %s: warning: %s; retrying (%d of %d)\n",
					sub, client.TerminalSafe(err.Error(), false), failures, operatorAuditFollowRetries)
				if !wait() {
					return exitOperatorOK
				}
				continue
			}
			return operatorFail(stdout, stderr, asJSON, sub, classifyOperatorAuditError(err, op.Warnings()))
		}
		failures = 0
		state := auditStopState(p.AuditPage)
		if first || len(p.Entries) > 0 || p.Gaps > 0 || p.Duplicates > 0 || p.Restarted || state != lastState {
			res := operatorAuditResult{OK: true, BusURL: op.BusURL(), Restarted: p.Restarted, Duplicates: p.Duplicates, Page: p.AuditPage}
			if first {
				res.Warnings = op.Warnings()
			}
			if asJSON {
				if code := writeOperatorAuditJSON(stdout, stderr, sub, res); code != exitOperatorOK {
					return code
				}
			} else {
				writeOperatorAuditHuman(stdout, res, false)
			}
			lastState = state
			first = false
		}
		moved := p.NextCursor != lastCursor
		lastCursor = p.NextCursor
		if p.Stop == client.AuditStopBound && moved {
			continue
		}
		if !wait() {
			return exitOperatorOK
		}
	}
}

// auditFollowTransient reports a failure -follow retries: the bus could not be
// reached (it may be restarting), or it answered 503 (its audit read slots are
// busy). Everything else -- a refused credential, a pin mismatch, a malformed
// answer -- ends -follow at once.
//
// A certificate failure is reported as KindNetwork too, and is NEVER retried
// (client/pin.go: a retried certificate problem reads as a flaky
// connection): a pin mismatch, no certificate, an expired or unusable pinned
// certificate, or an x509 verification error ends -follow at once.
func auditFollowTransient(err error) bool {
	if errors.Is(err, client.ErrBusFingerprintMismatch) ||
		errors.Is(err, client.ErrBusPresentedNoCertificate) ||
		errors.Is(err, client.ErrBusCertificateExpired) ||
		errors.Is(err, client.ErrBusCertificateUnusable) {
		return false
	}
	var (
		unknownCA x509.UnknownAuthorityError
		invalid   x509.CertificateInvalidError
		hostname  x509.HostnameError
	)
	if errors.As(err, &unknownCA) || errors.As(err, &invalid) || errors.As(err, &hostname) {
		return false
	}
	if client.KindOf(err) == client.KindNetwork {
		return true
	}
	var ce *client.Error
	return errors.As(err, &ce) && ce.Status == http.StatusServiceUnavailable
}

// auditStopState summarises a page's stop so -follow prints a state change
// once rather than on every poll.
func auditStopState(p client.AuditPage) string {
	if p.Tail == nil {
		return p.Stop
	}
	return fmt.Sprintf("%s@%d alarm=%v", p.Stop, p.Tail.Offset, p.Tail.Alarm)
}

// classifyOperatorAuditError is classifyOperatorOnlineError plus exit 20 for a
// replaced trail.
func classifyOperatorAuditError(err error, warnings []string) *operatorCmdError {
	e := classifyOperatorOnlineError(err)
	var ce *client.Error
	if errors.As(err, &ce) && ce.Code == client.ErrorCodeAuditStreamReplaced {
		e.code = exitOperatorAuditReplaced
		e.remedy = "run again without -after, and skip entries whose message_id you already have (or use -follow, which does both)"
	}
	e.warnings = warnings
	return e
}

func writeOperatorAuditJSON(stdout, stderr io.Writer, sub string, res operatorAuditResult) int {
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(res); err != nil {
		fmt.Fprintf(stderr, "agent-bus operator %s: writing the JSON result failed: %v\n", sub, err)
		return exitOperatorFailed
	}
	return exitOperatorOK
}

// writeOperatorAuditHuman prints entries one per line. Every id comes from the
// trail, which accepts any bytes, so each is passed through TerminalSafe.
func writeOperatorAuditHuman(w io.Writer, res operatorAuditResult, oneShot bool) {
	p := res.Page
	safe := func(s string) string { return client.TerminalSafe(s, false) }
	safeList := func(xs []string, sep string) string {
		out := make([]string, len(xs))
		for i, x := range xs {
			out[i] = safe(x)
		}
		return strings.Join(out, sep)
	}
	if oneShot {
		fmt.Fprintf(w, "Audit trail of %s: %d entries, stop %s\n", safe(res.BusURL), len(p.Entries), p.Stop)
	}
	if res.Restarted {
		fmt.Fprintf(w, "WARNING: the audit trail was replaced or truncated; reading it again from the start (%d entries already printed were skipped)\n", res.Duplicates)
	} else if res.Duplicates > 0 {
		fmt.Fprintf(w, "%d entries already printed were skipped\n", res.Duplicates)
	}
	for _, e := range p.Entries {
		to := safeList(e.Recipients, ",")
		if e.Broadcast {
			to = "(broadcast)"
		}
		fmt.Fprintf(w, "%s seq %d %s -> %s size %d sha256 %s id %s path %s prepare %d\n",
			e.SentAt.UTC().Format(time.RFC3339Nano), e.Seq, safe(e.Sender), to, e.Size, e.ContentSHA256,
			safe(e.MessageID), safeList(e.BusPath, ">"), e.PrepareIndex)
	}
	if p.Gaps > 0 {
		fmt.Fprintf(w, "WARNING: %d gap(s) in the trail: records the bus discarded at recovery (losses)\n", p.Gaps)
	}
	if t := p.Tail; t != nil {
		switch {
		case p.Stop == client.AuditStopTornTail && t.Alarm:
			fmt.Fprintf(w, "ALARM: the trail has ended in an incomplete record at offset %d for %.0fs, longer than an append takes: damage or a stuck writer (%s)\n",
				t.Offset, t.PersistedSeconds, safe(t.Reason))
		case p.Stop == client.AuditStopTornTail:
			fmt.Fprintf(w, "the trail ends in an incomplete record at offset %d (an append in flight, so far): %s\n", t.Offset, safe(t.Reason))
		default:
			fmt.Fprintf(w, "WARNING: the trail is damaged at offset %d: %s; nothing at or after it was read\n", t.Offset, safe(t.Reason))
			if t.SkipCursor != "" {
				fmt.Fprintf(w, "  to skip that one record (it is then a loss): -after %s\n", t.SkipCursor)
			}
		}
	}
	if oneShot {
		fmt.Fprintf(w, "next cursor: %s\n", p.NextCursor)
	}
	for _, warn := range res.Warnings {
		fmt.Fprintf(w, "WARNING: %s\n", safe(warn))
	}
}

// flagSet reports whether the named flag was given on the command line.
func flagSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

const operatorAuditUsage = `agent-bus operator audit — read the running bus's message audit trail

USAGE
  agent-bus operator audit <whoami's connection flags> [-after <cursor>] [-limit N] [-json]
  agent-bus operator audit <whoami's connection flags> -follow [-after <cursor>]
                           [-limit N] [-interval 2s] [-follow-for <dur>] [-json]

The audit trail records, for every message the bus wrote: message id, sequence,
sender, recipients (or broadcast), the bus path it traversed, the time the bus
recorded it, its size and its content hash. It NEVER holds a message body. Only
an operator can read it; agents cannot.

AN ENTRY IS NOT PROOF OF ACCEPTANCE. The bus writes the audit record before the
WAL commit, so a crash or an aborted write can leave a record for a message that
was never acknowledged. prepare_index pairs an entry with the WAL.

ONE-SHOT (default) reads one page and prints next_cursor; pass it as -after to
continue. -follow keeps polling, prints new entries as they appear, and when the
trail has been replaced restarts from the start and skips message ids it already
printed. It rides out up to 5 consecutive transient failures (bus unreachable,
or 503 busy), one -interval apart. It stops on SIGINT/SIGTERM or after
-follow-for, exit 0. With -json,
-follow prints one JSON object per line, only for pages with something new.

STOPS. end: everything was read. bound: the page filled. torn-tail: the trail
ends partway through a record, usually an append in flight; "alarm" means it
has stayed at the same offset longer than an append takes (damage or a stuck
writer). damaged: a record does not verify; nothing at or after it was read. If
the record's length was verified the bus offers a skip_cursor; passing it as
-after skips that one record, which is then a loss. Gaps are records the bus
discarded at recovery: losses.

EXIT CODES (the agent-bus operator table)
  0  success
  1  the command failed (including a bus that predates this route)
  2  usage
  7  the bus could not be reached
  8  the bus certificate failed the pin check; nothing was sent
  9  the bus refused the operator credential
  10 -identity-dir is not a usable operator identity
  20 the -after cursor names a trail that was replaced or truncated; run again
     without -after (-follow restarts by itself)
`
