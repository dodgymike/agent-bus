package main

// The operator view (ADMIN-10): mint an invite on a RUNNING bus, authenticated
// as the OPERATOR principal (DECISIONS.md 2026-10-04 INVMINT-1), never as the
// agent identity the rest of the TUI uses. Key 5 opens it from the browse view.
//
// # Configuration
//
// The operator credential is a SEPARATE identity directory, written by
// `agent-bus operator keygen` and registered with `agent-bus operator add`. The
// view takes the same four settings `agent-bus operator whoami` takes
// (INVMINT-10), from the same environment variables, with a TUI flag winning
// over its variable:
//
//	-operator-identity-dir     AGENT_BUS_OPERATOR_IDENTITY_DIR
//	-operator-bus-url          AGENT_BUS_OPERATOR_URL
//	-operator-bus-fingerprint  AGENT_BUS_OPERATOR_FINGERPRINT (comma-separated)
//	-operator-id               AGENT_BUS_OPERATOR_ID
//
// With none of them set the view shows the offline setup commands and nothing
// else: there is no action to take and no other way in. With some set, or with
// the operator directory equal to the agent identity directory, it shows the
// problem plus the same setup commands. An operator and an agent sharing one
// directory would share one TLS certificate, which `operator add` refuses
// because one key holder could then satisfy an admin check with an agent
// credential.
//
// # Nothing here writes HTTP or TLS
//
// Every request goes through client.Operator (invariant 7), whose transport is
// built in client/pin.go with the bus certificate pinned (invariant 11). There
// is no trust-on-first-use: without a fingerprint the view is not configured.
//
// # The invite secret
//
// The minted blob is the bearer credential that admits a new agent. It is held
// in one []byte field, opSecret, and rendered ONLY in the one-time panel, which
// replaces the whole view while it is open. It never enters the participant
// inbox, any status line, any error string or any log. Dismissing the panel
// zeroes the bytes in place (every copy of the bubbletea model shares that
// backing array) and drops the slice. The clearing is BEST-EFFORT: each
// render makes Go string copies (TerminalSafe, the drawn frame) that the
// garbage collector reclaims but nothing can zero. Saving writes it with O_CREATE|O_EXCL at
// mode 0600 to a path the operator types, and refuses an existing path.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// Operator settings, environment side. The names are INVMINT-10's
// (cmd/agent-bus/operator_online.go); the TUI cannot import that package.
const (
	envOperatorURL         = "AGENT_BUS_OPERATOR_URL"
	envOperatorFingerprint = "AGENT_BUS_OPERATOR_FINGERPRINT"
	envOperatorID          = "AGENT_BUS_OPERATOR_ID"
	envOperatorIdentityDir = "AGENT_BUS_OPERATOR_IDENTITY_DIR"
)

// Operator settings, flag side.
const (
	flagOperatorIdentityDir = "operator-identity-dir"
	flagOperatorURL         = "operator-bus-url"
	flagOperatorFingerprint = "operator-bus-fingerprint"
	flagOperatorID          = "operator-id"
)

const (
	// opCallTimeout bounds one operator call made from this view, handshake
	// included. client.Operator applies its own per-call timeout as well.
	opCallTimeout = client.DefaultOperatorTimeout
	// Input bounds. The label limit is the server's (invite.MaxLabelLen); it
	// is checked here only so the form can say so before a round trip.
	opMaxLabelBytes = 128
	opMaxTTLInput   = 32
	opMaxPathInput  = 4096
	// opErrMax bounds an error detail drawn on screen.
	opErrMax = 300
)

// operatorSettings are the four values that configure the operator view.
type operatorSettings struct {
	identityDir string
	busURL      string
	pins        []string
	operatorID  string
}

func (s operatorSettings) empty() bool {
	return s.identityDir == "" && s.busURL == "" && len(s.pins) == 0 && s.operatorID == ""
}

// withEnv fills every value the flags left empty from its environment
// variable. A flag always wins.
func (s operatorSettings) withEnv(lookupEnv func(string) (string, bool)) operatorSettings {
	get := func(k string) string {
		if lookupEnv == nil {
			return ""
		}
		v, _ := lookupEnv(k)
		return strings.TrimSpace(v)
	}
	if s.identityDir == "" {
		s.identityDir = get(envOperatorIdentityDir)
	}
	if s.busURL == "" {
		s.busURL = get(envOperatorURL)
	}
	if len(s.pins) == 0 {
		for _, p := range strings.Split(get(envOperatorFingerprint), ",") {
			if p = strings.TrimSpace(p); p != "" {
				s.pins = append(s.pins, p)
			}
		}
	}
	if s.operatorID == "" {
		s.operatorID = get(envOperatorID)
	}
	return s
}

// opConn is the slice of *client.Operator the view uses. Tests pass a fake.
type opConn interface {
	WhoAmI(ctx context.Context) (client.OperatorWhoAmI, error)
	BusURL() string
	OperatorID() string
	Warnings() []string
}

// opMintResult is one mint's outcome as the view needs it. blob is the
// secret-bearing invite blob; it is nil when secretUnavailable is set.
type opMintResult struct {
	inviteID          string
	expiresAt         string
	blob              []byte
	secretUnavailable bool
}

// opMintFunc mints one invite. idemKey is the request's idempotency key: the
// view keeps it across a failed attempt so Enter retries the SAME request
// (invariant 10), and replaces it whenever the label or TTL changes.
type opMintFunc func(ctx context.Context, label string, ttl time.Duration, idemKey string) (opMintResult, error)

type opMode int

const (
	opBrowse opMode = iota
	opForm
	opSecret
	opSavePath
	// INVMINT-11: the invite list, the revoke reason prompt, and the y/n
	// confirmation (operator_invites.go). A pane registered later keeps its
	// own screens in its paneState rather than adding a mode here.
	opInvites
	opRevokeReason
	opRevokeConfirm
)

type (
	opWhoAmIMsg struct {
		me       client.OperatorWhoAmI
		err      error
		warnings []string
	}
	opMintMsg struct {
		res opMintResult
		err error
	}
)

// operatorView is the operator view's state.
type operatorView struct {
	ctx    context.Context
	active bool

	// Exactly one of these describes the configuration: unconfigured (no
	// setting at all), problem (set but unusable), or conn.
	unconfigured bool
	problem      string
	conn         opConn
	mint         opMintFunc
	list         opListFunc
	revoke       opRevokeFunc

	// The invite list and revoke flow (INVMINT-11), the invites pane's
	// state (operator_invites.go).
	inv opInviteState

	// State of the panes that keep it in the generic slot (paneState,
	// operator_panes.go). A new pane adds no field here.
	panes []opPaneSlot

	// Connection status (WhoAmI).
	whoInFlight bool
	who         *client.OperatorWhoAmI
	whoErr      string
	whoRemedy   string
	warnings    []string

	mode opMode

	// Mint form.
	label, ttl []rune
	field      int // 0 label, 1 ttl
	formErr    string
	minting    bool
	pendingKey string // idempotency key of the request last sent and not yet answered with success
	pendingFor string // the label/ttl pair pendingKey was issued for
	// pendingMaybeMinted: the last attempt under pendingKey got no conclusive
	// answer (network, server, still in flight), so the bus may have minted.
	pendingMaybeMinted bool

	// Safe results that may stay on screen.
	lastInviteID string
	lastExpires  string
	notice       string

	// The one-time panel. opSecret is the ONLY place the secret is held.
	opSecret []byte
	savePath []rune
	saveErr  string
	savedTo  string
}

// newOperatorView builds the view from resolved settings. agentDir is the
// TUI's agent identity directory, which the operator directory must not be.
// It performs no network I/O: NewOperator only reads the identity directory.
func newOperatorView(ctx context.Context, s operatorSettings, agentDir string) operatorView {
	ov := operatorView{ctx: ctx}
	if s.empty() {
		ov.unconfigured = true
		return ov
	}
	for _, req := range []struct{ val, flag, env string }{
		{s.identityDir, "-" + flagOperatorIdentityDir, envOperatorIdentityDir},
		{s.busURL, "-" + flagOperatorURL, envOperatorURL},
		{strings.Join(s.pins, ""), "-" + flagOperatorFingerprint, envOperatorFingerprint},
		{s.operatorID, "-" + flagOperatorID, envOperatorID},
	} {
		if strings.TrimSpace(req.val) == "" {
			ov.problem = req.flag + " is not set (or set " + req.env + ")"
			if req.env == envOperatorFingerprint {
				ov.problem += "; `agent-bus operator add` printed it as bus_cert_fingerprint. There is no trust-on-first-use (invariant 11)"
			}
			return ov
		}
	}
	if len(s.pins) > client.MaxBusPins {
		ov.problem = fmt.Sprintf("%d bus fingerprints given; at most %d are accepted (one, or two during a certificate rotation)", len(s.pins), client.MaxBusPins)
		return ov
	}
	if agentDir != "" && sameDir(s.identityDir, agentDir) {
		ov.problem = "the operator identity directory is the agent identity directory (" + agentDir + "). " +
			"Use a SEPARATE directory written by `agent-bus operator keygen`: one certificate naming both an agent and an operator would let one key holder satisfy an admin check with an agent credential"
		return ov
	}
	op, err := client.NewOperator(client.OperatorConfig{
		BusURL:      s.busURL,
		BusPins:     s.pins,
		OperatorID:  s.operatorID,
		IdentityDir: s.identityDir,
	})
	if err != nil {
		msg, remedy := opErrorText(err)
		ov.problem = msg
		if remedy != "" {
			ov.problem += " -- " + remedy
		}
		return ov
	}
	ov.conn = op
	ov.mint = mintVia(op)
	ov.attachPanes(op)
	return ov
}

// sameDir reports whether a and b name the same directory: equal after
// cleaning and resolving symlinks, or the same file on disk.
func sameDir(a, b string) bool {
	canon := func(p string) string {
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		return filepath.Clean(p)
	}
	if canon(a) == canon(b) {
		return true
	}
	fa, errA := os.Stat(a)
	fb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(fa, fb)
}

// opPinRemedy replaces the client's pin-mismatch remedy, which is written for
// the AGENT plane and offers `agent-busctl pin add <the presented
// fingerprint>`: the wrong tool, and it hands the operator the value that
// answered -- possibly an attacker's -- as a command (the same replacement
// INVMINT-10 makes).
const opPinRemedy = "confirm the bus certificate fingerprint OUT OF BAND (`agent-bus operator add` printed it as bus_cert_fingerprint; the bus logs it at startup) and pass it as -operator-bus-fingerprint. Never copy the fingerprint this connection presented"

// opErrorText renders a client error for the screen: the message and the
// remedy, both terminal-safe and bounded.
func opErrorText(err error) (msg, remedy string) {
	msg = err.Error()
	var ce *client.Error
	if errors.As(err, &ce) {
		remedy = ce.Remedy
	}
	switch {
	case errors.Is(err, client.ErrBusFingerprintMismatch),
		errors.Is(err, client.ErrBusPresentedNoCertificate),
		errors.Is(err, client.ErrBusCertificateExpired),
		errors.Is(err, client.ErrBusCertificateUnusable):
		remedy = opPinRemedy
	}
	return truncate(client.TerminalSafe(msg, false), opErrMax), truncate(client.TerminalSafe(remedy, false), opErrMax)
}

// newIdemKey returns a fresh idempotency key: 32 hex characters, inside the
// server's [A-Za-z0-9_.-]{1,128}.
func newIdemKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// --- update ---------------------------------------------------------------

// open shows the view and checks the connection once if it has not been.
func (ov *operatorView) open() tea.Cmd {
	ov.active = true
	if ov.conn != nil && ov.who == nil && ov.whoErr == "" {
		return ov.whoami()
	}
	return nil
}

func (ov *operatorView) whoami() tea.Cmd {
	if ov.conn == nil || ov.whoInFlight {
		return nil
	}
	ov.whoInFlight = true
	conn, parent := ov.conn, ov.ctx
	return func() tea.Msg {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, opCallTimeout)
		defer cancel()
		me, err := conn.WhoAmI(ctx)
		return opWhoAmIMsg{me: me, err: err, warnings: conn.Warnings()}
	}
}

func (ov *operatorView) whoDone(msg opWhoAmIMsg) {
	ov.whoInFlight = false
	ov.warnings = nil
	for _, w := range msg.warnings {
		ov.warnings = append(ov.warnings, truncate(client.TerminalSafe(w, false), opErrMax))
	}
	if msg.err != nil {
		ov.who = nil
		ov.whoErr, ov.whoRemedy = opErrorText(msg.err)
		return
	}
	me := msg.me
	ov.who, ov.whoErr, ov.whoRemedy = &me, "", ""
}

// submit validates the form and sends the mint. A retry of the same
// label/TTL reuses the key of the unanswered request.
func (ov *operatorView) submit() tea.Cmd {
	if ov.minting || ov.mint == nil {
		return nil
	}
	label := string(ov.label)
	ttlText := strings.TrimSpace(string(ov.ttl))
	if len(label) > opMaxLabelBytes {
		ov.formErr = fmt.Sprintf("the label is %d bytes; at most %d are allowed", len(label), opMaxLabelBytes)
		return nil
	}
	var ttl time.Duration
	if ttlText != "" {
		d, err := time.ParseDuration(ttlText)
		if err != nil || d < time.Second || d%time.Second != 0 {
			ov.formErr = "TTL must be a whole number of seconds written as a Go duration (for example 1h or 90m), or empty for the bus default"
			return nil
		}
		ttl = d
	}
	sig := label + "\x00" + ttlText
	if ov.pendingKey == "" || ov.pendingFor != sig {
		k, err := newIdemKey()
		if err != nil {
			ov.formErr = "could not generate an idempotency key: " + truncate(client.TerminalSafe(err.Error(), false), opErrMax)
			return nil
		}
		ov.pendingKey, ov.pendingFor = k, sig
	}
	ov.formErr, ov.notice, ov.minting = "", "", true
	mint, parent, key := ov.mint, ov.ctx, ov.pendingKey
	return func() tea.Msg {
		if parent == nil {
			parent = context.Background()
		}
		ctx, cancel := context.WithTimeout(parent, opCallTimeout)
		defer cancel()
		res, err := mint(ctx, label, ttl, key)
		return opMintMsg{res: res, err: err}
	}
}

func (ov *operatorView) mintDone(msg opMintMsg) {
	ov.minting = false
	if msg.err != nil {
		ov.formErr = mintErrorText(msg.err)
		ov.pendingMaybeMinted = mintMaybeApplied(msg.err)
		if errors.Is(msg.err, client.ErrInviteMintKeyReused) {
			// The bus holds this key for a different label/TTL; the next
			// Enter must carry a new one.
			ov.pendingKey, ov.pendingFor = "", ""
		}
		return
	}
	// Answered: the key is spent. The next mint, even with the same inputs,
	// is a new invite.
	ov.pendingKey, ov.pendingFor, ov.pendingMaybeMinted = "", "", false
	ov.lastInviteID = truncate(client.TerminalSafe(msg.res.inviteID, false), opErrMax)
	ov.lastExpires = truncate(client.TerminalSafe(msg.res.expiresAt, false), opErrMax)
	ov.label, ov.ttl, ov.field = nil, nil, 0
	if msg.res.secretUnavailable || len(msg.res.blob) == 0 {
		ov.mode = opBrowse
		ov.notice = "The bus had already minted invite " + ov.lastInviteID + " for this request and no longer holds its secret, so it cannot be shown. " +
			"No second invite was minted. Revoke invite " + ov.lastInviteID + " (i lists invites, d revokes the selected one; or `agent-bus operator invite revoke`) -- " +
			"otherwise it stays redeemable by whoever holds the secret until it expires at " + ov.lastExpires + " -- and mint again: m starts a new request with a new key."
		return
	}
	ov.opSecret = msg.res.blob
	ov.savePath, ov.saveErr, ov.savedTo = nil, "", ""
	ov.mode = opSecret
}

// mintErrorText is the form's text for a failed mint. Only client.Error's
// Op, Message and Remedy reach it (through opErrorText); a failed mint
// carries no secret, and the bus's refusal bodies are fixed strings. Whether
// Enter may retry the SAME request depends on the failure:
//   - key reused (409, no Retry-After): the bus holds this key for other
//     inputs; nothing was minted and the next Enter uses a new key.
//   - in flight (409 + Retry-After, after the client's own retries): the
//     same key is the only way to get that attempt's invite back.
//   - network or server failure: the bus may have minted, so the same key
//     is the safe retry.
//   - anything else (bad input, capacity, auth, an old bus): retrying the
//     same request will fail the same way; the remedy says what to change.
func mintErrorText(err error) string {
	e, r := opErrorText(err)
	text := "mint failed: " + e
	if r != "" {
		text += " -- " + r
	}
	switch {
	case errors.Is(err, client.ErrInviteMintKeyReused):
		return "mint refused: this request's idempotency key was already used with a different label or TTL; nothing was minted. Enter sends it again with a new key"
	case errors.Is(err, client.ErrInviteMintInFlight):
		return "the bus is still processing an earlier attempt of this request. Enter retries the SAME request: it returns the invite that attempt minted, without its secret if that answer was already delivered"
	case client.KindOf(err) == client.KindNetwork, client.KindOf(err) == client.KindServer:
		return text + ". Enter retries the SAME request; the bus returns the original invite rather than minting a second one -- " +
			"without its secret if the bus already delivered that answer, in which case revoke it and mint again"
	}
	return text
}

// mintMaybeApplied reports whether a failed mint may nonetheless have minted:
// the bus gave no conclusive answer, or an earlier attempt is still running.
func mintMaybeApplied(err error) bool {
	if errors.Is(err, client.ErrInviteMintInFlight) {
		return true
	}
	k := client.KindOf(err)
	return k == client.KindNetwork || k == client.KindServer
}

// editWarning is the form text after an edit that abandons a request the bus
// may already have applied: the next Enter is a NEW request with a new key,
// and the earlier attempt's invite, if it was minted, is not retried.
const editWarning = "the earlier attempt may already have minted an invite; after this edit Enter sends a NEW request and that attempt is not retried. " +
	"Restore the earlier label and TTL to retry it instead, or check the invite list (Esc, then i) and revoke any invite you do not want"

// dismiss clears the secret from the model: the bytes are zeroed in place,
// which every copy of the model sees, and the slice is dropped.
func (ov *operatorView) dismiss() {
	for i := range ov.opSecret {
		ov.opSecret[i] = 0
	}
	ov.opSecret = nil
	ov.savePath, ov.saveErr, ov.savedTo = nil, "", ""
	ov.mode = opBrowse
}

// saveSecretExclusive writes data to path, creating it with mode 0600 and
// refusing a path that already exists (including a symlink). A partial file
// is removed. The error names the path, never the content.
func saveSecretExclusive(path string, data []byte) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("type a path to save to")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	if werr == nil {
		_, werr = f.Write([]byte("\n"))
	}
	if werr == nil {
		werr = f.Sync()
	}
	cerr := f.Close()
	if werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(path)
		return werr
	}
	return nil
}

// updateOperator routes the operator view's messages and keys. handled is
// false for anything the other views or the global bindings should see.
func (m *model) updateOperator(msg tea.Msg) (tea.Cmd, bool) {
	ov := &m.op
	switch msg := msg.(type) {
	case opWhoAmIMsg:
		ov.whoDone(msg)
		return nil, true
	case opMintMsg:
		ov.mintDone(msg)
		return nil, true
	case tea.KeyMsg:
		if !ov.active {
			// Only from browse mode: in a composer "5" is text.
			if msg.String() == "5" && m.p.mode == modeBrowse {
				m.mon.active = false
				return ov.open(), true
			}
			return nil, false
		}
		switch ov.mode {
		case opSecret:
			return ov.keySecret(msg), true
		case opSavePath:
			return ov.keySavePath(msg), true
		case opForm:
			return ov.keyForm(msg), true
		}
		if p, ok := ov.paneOnScreen(); ok {
			return p.handleKey(ov, msg)
		}
		if p, ok := paneForKey(msg.String()); ok {
			if p.isAvailable(ov) {
				return p.open(ov), true
			}
			return nil, true
		}
		switch msg.String() {
		case "m":
			if ov.mint != nil && !ov.minting {
				ov.mode, ov.formErr, ov.notice = opForm, "", ""
			}
			return nil, true
		case "r":
			return ov.whoami(), true
		case "1", "2", "3":
			ov.active = false
			return nil, false // the participant view selects the tab
		case "4":
			ov.active = false
			return m.mon.open(), true
		case "6":
			// Reached only on the home screen: a form, the secret panel and
			// every pane took the key above, so in an input "6" stays text.
			ov.active = false
			return m.fleet.open(), true
		case "tab":
			ov.active = false
			m.p.view = viewInbox
			return nil, true
		case "shift+tab":
			ov.active = false
			m.p.view = viewConversations
			return nil, true
		case "q", "esc":
			return nil, false // global quit
		}
		// The participant view is not on screen; it must not act on keys.
		return nil, true
	default:
		// A registered pane's result (operator_panes.go).
		return ov.paneMsg(msg)
	}
}

func editRunes(buf []rune, k tea.KeyMsg, max int) []rune {
	switch k.Type {
	case tea.KeyBackspace:
		if len(buf) > 0 {
			buf = buf[:len(buf)-1]
		}
	case tea.KeySpace:
		if len(buf) < max {
			buf = append(buf, ' ')
		}
	case tea.KeyRunes:
		for _, r := range k.Runes {
			if len(buf) >= max {
				break
			}
			if r < 0x20 || r == 0x7f {
				continue
			}
			buf = append(buf, r)
		}
	}
	return buf
}

func (ov *operatorView) keyForm(k tea.KeyMsg) tea.Cmd {
	switch k.String() {
	case "esc":
		if ov.minting {
			// The answer may carry the secret; leaving now would let it
			// arrive with the view closed and sit unseen in the model.
			ov.formErr = "a mint is in flight; wait for its answer"
			return nil
		}
		ov.mode, ov.formErr = opBrowse, ""
		return nil
	case "tab", "shift+tab", "up", "down":
		ov.field = 1 - ov.field
		return nil
	case "enter":
		return ov.submit()
	}
	if ov.minting {
		return nil // inputs are frozen while their request is outstanding
	}
	if ov.field == 0 {
		ov.label = editRunes(ov.label, k, opMaxLabelBytes)
	} else {
		ov.ttl = editRunes(ov.ttl, k, opMaxTTLInput)
	}
	if ov.pendingKey != "" && ov.pendingMaybeMinted {
		if string(ov.label)+"\x00"+strings.TrimSpace(string(ov.ttl)) != ov.pendingFor {
			ov.formErr = editWarning
		} else if ov.formErr == editWarning {
			ov.formErr = ""
		}
	}
	return nil
}

// keySecret: while the panel is open only s, x and Ctrl-C (handled globally)
// do anything, so the panel cannot be left by a stray key with the secret
// still in the model.
func (ov *operatorView) keySecret(k tea.KeyMsg) tea.Cmd {
	switch k.String() {
	case "s":
		ov.mode, ov.saveErr, ov.savePath = opSavePath, "", nil
	case "x":
		ov.dismiss()
	}
	return nil
}

func (ov *operatorView) keySavePath(k tea.KeyMsg) tea.Cmd {
	switch k.String() {
	case "esc":
		ov.mode = opSecret
		return nil
	case "enter":
		path := string(ov.savePath)
		if err := saveSecretExclusive(path, ov.opSecret); err != nil {
			ov.saveErr = truncate(client.TerminalSafe(err.Error(), false), opErrMax)
			if errors.Is(err, os.ErrExist) {
				ov.saveErr += " -- refusing to overwrite; type a new path"
			}
			return nil
		}
		ov.savedTo = truncate(client.TerminalSafe(path, false), opErrMax)
		ov.saveErr, ov.mode = "", opSecret
		return nil
	}
	ov.savePath = editRunes(ov.savePath, k, opMaxPathInput)
	return nil
}

// --- render ---------------------------------------------------------------

// setupCommands is the whole of the unconfigured view: how to make an
// operator identity, offline, and how to point the TUI at it.
func setupCommands(agentDir string) []string {
	return []string{
		"No operator identity is configured. This view has no actions until one is.",
		"",
		"1. On this machine, in a directory SEPARATE from the agent identity" + agentDirNote(agentDir) + ":",
		"     agent-bus operator keygen -identity-dir <operator-dir>",
		"2. On the bus host (the bus must be stopped for add):",
		"     agent-bus operator add -data-dir <data-dir> -name <name> -auth-pub <auth_public_key> -cert-fingerprint <cert_fingerprint>",
		"   It prints the operator id and the bus certificate fingerprint.",
		"3. Restart agent-bus-tui with:",
		"     " + envOperatorIdentityDir + "=<operator-dir>",
		"     " + envOperatorURL + "=https://<bus-host>:<port>",
		"     " + envOperatorFingerprint + "=<bus_cert_fingerprint>",
		"     " + envOperatorID + "=<operator id>",
		"   or the flags -" + flagOperatorIdentityDir + ", -" + flagOperatorURL + ", -" + flagOperatorFingerprint + ", -" + flagOperatorID + ".",
	}
}

func agentDirNote(agentDir string) string {
	if agentDir == "" {
		return ""
	}
	return " (" + client.TerminalSafe(agentDir, false) + ")"
}

// rows is the view's content, before fitting to the terminal.
func (ov *operatorView) rows(agentDir string, width int) (lines []string, keys string) {
	if ov.mode == opSecret || ov.mode == opSavePath {
		return ov.secretRows(width)
	}
	if ov.unconfigured {
		return setupCommands(agentDir), "1-4/Tab back · q quit"
	}
	if ov.problem != "" {
		lines = append(lines, "The operator identity is not usable: "+client.TerminalSafe(ov.problem, false), "")
		lines = append(lines, setupCommands(agentDir)[2:]...)
		return lines, "1-4/Tab back · q quit"
	}
	bus := client.TerminalSafe(ov.conn.BusURL(), false)
	switch {
	case ov.whoInFlight && ov.who == nil:
		lines = append(lines, "connecting to "+bus+" as "+client.TerminalSafe(ov.conn.OperatorID(), false)+"…")
	case ov.who != nil:
		lines = append(lines, "connected to "+bus+" as operator "+client.TerminalSafe(ov.who.OperatorID, false)+
			"; session expires "+ov.who.ExpiresAt.UTC().Format(time.RFC3339))
	case ov.whoErr != "":
		lines = append(lines, "NOT connected to "+bus+": "+ov.whoErr)
		if ov.whoRemedy != "" {
			lines = append(lines, "  remedy: "+ov.whoRemedy)
		}
	default:
		lines = append(lines, "not checked yet; r connects")
	}
	for _, w := range ov.warnings {
		lines = append(lines, "WARNING: "+w)
	}
	lines = append(lines, "")
	if ov.mint == nil {
		lines = append(lines, "minting is not available in this build")
	}
	if ov.lastInviteID != "" {
		lines = append(lines, "last invite: "+ov.lastInviteID+" (expires "+ov.lastExpires+")")
	}
	if ov.notice != "" {
		lines = append(lines, ov.notice)
	}
	if ov.mode == opForm {
		cur := func(f int) string {
			if ov.field == f {
				return "▌"
			}
			return ""
		}
		lines = append(lines, "", "mint an invite",
			"  label: "+client.TerminalSafe(string(ov.label), false)+cur(0),
			"  ttl:   "+client.TerminalSafe(string(ov.ttl), false)+cur(1)+"   (Go duration, e.g. 24h; empty = bus default)")
		if ov.minting {
			lines = append(lines, "  minting…")
		}
		if ov.formErr != "" {
			lines = append(lines, "  "+ov.formErr)
		}
		return lines, "Tab switch field · Enter mint · Esc cancel"
	}
	return lines, ov.homeLegend(operatorPanes)
}

// secretRows is the one-time panel. The blob is wrapped, never truncated, so
// every byte of it is on screen.
func (ov *operatorView) secretRows(width int) ([]string, string) {
	lines := []string{
		"INVITE " + ov.lastInviteID + " -- expires " + ov.lastExpires,
		"This is the ONLY time the invite secret is shown. Anyone holding it can enrol one agent on this bus.",
		"Save it (s) or copy it now; after x it is cleared and cannot be shown again.",
		"",
	}
	w := width
	if w <= 0 {
		w = 80
	}
	safe := []rune(client.TerminalSafe(string(ov.opSecret), false))
	for len(safe) > w {
		lines = append(lines, string(safe[:w]))
		safe = safe[w:]
	}
	lines = append(lines, string(safe), "")
	if ov.savedTo != "" {
		lines = append(lines, "saved to "+ov.savedTo+" (mode 0600)")
	}
	if ov.mode == opSavePath {
		lines = append(lines, "save to (new file, mode 0600): "+client.TerminalSafe(string(ov.savePath), false)+"▌")
		if ov.saveErr != "" {
			lines = append(lines, "  "+ov.saveErr)
		}
		return lines, "Enter save · Esc back"
	}
	return lines, "s save to a file · x dismiss and clear"
}

// render draws the view within the terminal height.
func (ov *operatorView) render(p *participant, agentDir string, reserved int) string {
	header := []string{fitWidth("  1 inbox    2 agents    3 conversations    4 monitor   [5 operator]  6 fleet", p.width), ""}
	height := p.height
	if height <= 0 {
		height = defaultHeight
	}
	budget := height - reserved - len(header) - 2 // the footer's two lines
	var lines []string
	var keys string
	if pane, ok := ov.paneOnScreen(); ok && ov.conn != nil {
		lines, keys = pane.rows(ov, p.width, budget)
	} else {
		lines, keys = ov.rows(agentDir, p.width)
	}
	footer := []string{"", dimStyle.Render(fitWidth(keys, p.width))}
	secret := ov.mode == opSecret || ov.mode == opSavePath
	if len(lines) > budget {
		if secret {
			// Never draw part of the secret.
			return fitWidth("[5 operator] terminal too short to show the invite secret · enlarge it, or s to save · x dismiss", p.width)
		}
		if budget < 1 {
			return fitWidth("[5 operator] terminal too short · 1-4/Tab back · q quit", p.width)
		}
		lines = lines[:budget]
	}
	out := append([]string(nil), header...)
	for _, l := range lines {
		if secret {
			out = append(out, l) // already wrapped to width
		} else {
			out = append(out, fitWidth(l, p.width))
		}
	}
	return strings.Join(append(out, footer...), "\n")
}
