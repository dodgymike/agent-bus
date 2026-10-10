package main

// The fleet view (ADMIN-4): N buses read from a config file and polled
// concurrently. Key 6 opens it from the browse view. It is read-only.
//
// # The requirement this file exists for
//
// One hung or unreachable bus must not stall the others. Each bus is polled
// by its own asynchronous tea.Cmd under its own context.WithTimeout, and at
// most ONE call per bus is outstanding at any time. A call that ignores its
// deadline and never returns blocks only its own goroutine; that bus's row
// says "NOT RESPONDING" with how long the call has been outstanding, and no
// further call is started for it, so the goroutine count is bounded by the
// number of buses. Every other row keeps updating. A failed call is drawn as
// an error row, never as an absence.
//
// # One identity directory per bus
//
// Each config entry names its OWN identity directory: an ordinary agent
// credential store (written by `agent-busctl --identity <dir> enrol`) that
// holds identities for exactly one bus. The client TLS certificate is per
// directory (client-tls/), so one directory shared by two buses would present
// the same certificate to both: theft of one key would be fleet-wide, and each
// bus operator could recognise the console on every other bus. Two entries
// naming the same directory (by any spelling or symlink), an entry naming the
// TUI's own agent or operator identity directory, and a directory holding identities for
// more than one bus are all refused.
//
// # One pin per bus
//
// Each entry carries the bus certificate fingerprint. It is passed to the
// client as Config.BusFingerprint, which NARROWS the identity's stored pin set
// and is refused if it disagrees (client.resolvePinsWith). There is no
// trust-on-first-use path: an entry without a valid fingerprint is refused
// when the file is loaded (invariant 11).
//
// # What is drawn per bus
//
// The local identity record (bus id, this console's agent id on that bus, bus
// URL), reachability, the roster count (client.Agents), a liveness summary
// (client.Liveness: counts of alive, stale and unknown), a health status
// (client.Health) and the bus's build version (client.Info). Only counts and
// short strings are kept, so memory per bus does not grow with the size of
// its roster.
//
// Health and Info are unauthenticated routes and are each attempted
// independently of Liveness and of each other (ADMIN-2 follow-up): one
// failing does not withhold the others, since an unauthenticated call can
// succeed when an authenticated one does not, and vice versa. A failure in
// any of the three is drawn as its own "unavailable: <reason>" segment, never
// as a blank.
//
// # Nothing here writes HTTP or reads the environment for a bus
//
// Every request goes through client.Client (invariant 7). The per-bus Config
// is built from the config entry alone, never with ApplyEnv: AGENT_BUS_URL or
// AGENT_BUS_BUS_FINGERPRINT in the environment would otherwise point every
// fleet member at the same bus. Every string that reaches the screen goes
// through client.TerminalSafe (safe) in fleetRows.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/dodgymike/agent-bus/client"
)

// Configuration: the flag wins over the variable. There is no default path:
// the fleet view is configured only when the operator names a file.
const (
	envFleetConfig  = "AGENT_BUS_TUI_FLEET_CONFIG"
	flagFleetConfig = "fleet-config"
)

const (
	// fleetConfigVersion is the only accepted "version" in the config file.
	fleetConfigVersion = 1
	// fleetMaxBuses bounds the fleet, and therefore the number of
	// outstanding calls and goroutines.
	fleetMaxBuses = 32
	// fleetMaxConfigBytes bounds the config file read.
	fleetMaxConfigBytes = 64 << 10
	// fleetMaxNameBytes bounds an entry name.
	fleetMaxNameBytes = 64

	// fleetCallTimeout bounds one bus's poll (roster plus liveness, session
	// handshake included).
	fleetCallTimeout = 10 * time.Second
	// fleetRefreshEvery is how often each bus is polled while the view is open.
	fleetRefreshEvery = 15 * time.Second
	// fleetStaleAfter marks a bus STALE after three intervals without success.
	fleetStaleAfter = 3 * fleetRefreshEvery
	// fleetTickEvery redraws ages and starts polls that are due.
	fleetTickEvery = time.Second
	// fleetErrMax bounds an error detail drawn on screen.
	fleetErrMax = 200
)

var fleetNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// fleetConfigFile is the on-disk JSON shape. Unknown fields are refused.
type fleetConfigFile struct {
	Version int                `json:"version"`
	Buses   []fleetConfigEntry `json:"buses"`
}

// fleetConfigEntry is one bus.
type fleetConfigEntry struct {
	// Name is the operator's label for the bus. It is not an identity.
	Name string `json:"name"`
	// IdentityDir is an absolute path to an agent credential store enrolled
	// on this bus and no other.
	IdentityDir string `json:"identity_dir"`
	// BusFingerprint is the bus certificate's SHA-256, 64 hex characters.
	BusFingerprint string `json:"bus_fingerprint"`
	// AgentID optionally selects one identity in the store (fully qualified
	// or a unique short name); empty means the store's current identity.
	AgentID string `json:"agent_id,omitempty"`
}

// fleetConfig is a loaded, validated config file.
type fleetConfig struct {
	path  string
	buses []fleetConfigEntry
}

func fleetConfigErr(path, format string, args ...interface{}) error {
	// The message carries config-supplied paths and names and is printed to
	// stderr, so it is made terminal-safe as a whole.
	return errors.New(client.TerminalSafe(fmt.Sprintf("fleet config %s: "+format, append([]interface{}{path}, args...)...), false))
}

// loadFleetConfig reads and validates the fleet config file at path.
// reservedDirs are the TUI's own identity directories (the agent identity
// and, when configured, the operator identity), which no fleet entry may
// reuse: each holds a client certificate the TUI already presents to a bus.
// It performs no network I/O and creates nothing.
func loadFleetConfig(path string, reservedDirs ...string) (fleetConfig, error) {
	raw, err := readFleetConfigFile(path)
	if err != nil {
		return fleetConfig{}, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var f fleetConfigFile
	if err := dec.Decode(&f); err != nil {
		return fleetConfig{}, fleetConfigErr(path, "not valid: %v", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return fleetConfig{}, fleetConfigErr(path, "trailing data after the JSON object")
	}
	if f.Version != fleetConfigVersion {
		return fleetConfig{}, fleetConfigErr(path, "version %d is not supported; want %d", f.Version, fleetConfigVersion)
	}
	if len(f.Buses) == 0 {
		return fleetConfig{}, fleetConfigErr(path, "lists no buses")
	}
	if len(f.Buses) > fleetMaxBuses {
		return fleetConfig{}, fleetConfigErr(path, "lists %d buses; at most %d are allowed", len(f.Buses), fleetMaxBuses)
	}

	reserved := map[string]bool{}
	var reservedInfos []os.FileInfo
	for _, d := range reservedDirs {
		if strings.TrimSpace(d) == "" {
			continue
		}
		if abs, err := filepath.Abs(d); err == nil {
			reserved[abs] = true
		}
		if fi, err := os.Stat(d); err == nil {
			reservedInfos = append(reservedInfos, fi)
		}
	}
	names := make(map[string]bool, len(f.Buses))
	dirs := make(map[string]string, len(f.Buses))
	var dirInfos []struct {
		name string
		fi   os.FileInfo
	}
	for i, b := range f.Buses {
		where := fmt.Sprintf("bus %d", i+1)
		if len(b.Name) == 0 || len(b.Name) > fleetMaxNameBytes || !fleetNameRE.MatchString(b.Name) {
			return fleetConfig{}, fleetConfigErr(path, "%s: name must be 1-%d characters of A-Z a-z 0-9 . _ -", where, fleetMaxNameBytes)
		}
		where = "bus " + b.Name
		if names[b.Name] {
			return fleetConfig{}, fleetConfigErr(path, "%s: the name is used twice", where)
		}
		names[b.Name] = true

		if _, err := client.ParseBusFingerprint(strings.TrimSpace(b.BusFingerprint)); err != nil {
			return fleetConfig{}, fleetConfigErr(path, "%s: bus_fingerprint is required and must be the bus certificate's SHA-256 as 64 hex characters (the bus logs bus_cert_fingerprint=... at startup): %v", where, err)
		}
		f.Buses[i].BusFingerprint = strings.TrimSpace(b.BusFingerprint)

		if !filepath.IsAbs(b.IdentityDir) {
			return fleetConfig{}, fleetConfigErr(path, "%s: identity_dir must be an absolute path", where)
		}
		dir := filepath.Clean(b.IdentityDir)
		f.Buses[i].IdentityDir = dir
		if other, dup := dirs[dir]; dup {
			return fleetConfig{}, fleetConfigErr(path, "%s and bus %s name the same identity directory %s; each bus needs its own, so no client certificate is shared across buses", where, other, dir)
		}
		dirs[dir] = b.Name
		if reserved[dir] {
			return fleetConfig{}, fleetConfigErr(path, "%s: identity directory %s is one of this TUI's own (the agent identity or the operator identity); give the fleet entry its own directory", where, dir)
		}
		// A directory reached by two spellings (a symlink, a bind mount) is
		// the same credential store. Only directories that exist can be
		// compared; a missing one is reported per bus when the fleet opens.
		if fi, err := os.Stat(dir); err == nil {
			for _, r := range reservedInfos {
				if os.SameFile(fi, r) {
					return fleetConfig{}, fleetConfigErr(path, "%s: identity directory %s is one of this TUI's own (the agent identity or the operator identity); give the fleet entry its own directory", where, dir)
				}
			}
			for _, o := range dirInfos {
				if os.SameFile(fi, o.fi) {
					return fleetConfig{}, fleetConfigErr(path, "%s and bus %s name the same identity directory (%s); each bus needs its own, so no client certificate is shared across buses", where, o.name, dir)
				}
			}
			dirInfos = append(dirInfos, struct {
				name string
				fi   os.FileInfo
			}{b.Name, fi})
		}
	}
	return fleetConfig{path: path, buses: f.Buses}, nil
}

// readFleetConfigFile reads path if it is a regular file (not a symlink) that
// no other local user can read or write, and no larger than
// fleetMaxConfigBytes. The file names which certificate each bus must
// present, so a file another user can write could redirect the console; it is
// refused rather than tightened, the same as the operator credential files.
func readFleetConfigFile(path string) ([]byte, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return nil, fleetConfigErr(path, "%v", err)
	}
	if !li.Mode().IsRegular() {
		return nil, fleetConfigErr(path, "is not a regular file (symlinks are refused)")
	}
	if perm := li.Mode().Perm(); perm&0o077 != 0 {
		return nil, fleetConfigErr(path, "has mode %#o; it must not be readable or writable by other users: chmod 600 %s", perm, path)
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, fleetConfigErr(path, "%v", err)
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return nil, fleetConfigErr(path, "%v", err)
	}
	// The file opened must be the file checked: refuse a swap between the
	// Lstat and the Open.
	if !os.SameFile(li, fi) || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 {
		return nil, fleetConfigErr(path, "changed while it was being opened")
	}
	raw, err := io.ReadAll(io.LimitReader(fh, fleetMaxConfigBytes+1))
	if err != nil {
		return nil, fleetConfigErr(path, "%v", err)
	}
	if len(raw) > fleetMaxConfigBytes {
		return nil, fleetConfigErr(path, "is larger than %d bytes", fleetMaxConfigBytes)
	}
	return raw, nil
}

// fleetBus is the slice of client.Client one fleet member uses.
type fleetBus interface {
	Agents(ctx context.Context) (client.AgentList, error)
	Liveness(ctx context.Context) (client.LivenessSnapshot, error)
	Health(ctx context.Context) (client.HealthStatus, error)
	Info(ctx context.Context) (client.BusInfo, error)
}

var _ fleetBus = (*client.Client)(nil)

// fleetMember is one bus: its configuration, its client and its last poll.
type fleetMember struct {
	name string
	// bus is nil when setupErr is set; such a member is never polled.
	bus      fleetBus
	setupErr string

	// From the local identity record, no network call.
	busID, agentID, busURL string
	warnings               []string

	inFlight  time.Time // start of the outstanding call; zero = none
	lastStart time.Time
	okAt      time.Time // last successful poll; zero = never
	errMsg    string    // last poll's error; empty after a success
	errAt     time.Time
	polls     int // successful polls

	agents      int
	livAlive    int
	livStale    int
	livUnknown  int
	livThreshS  int64
	livErr      string
	livHasValue bool

	healthStatus string
	healthErr    string
	busVersion   string
	versionErr   string
}

// openFleetMembers builds one client per config entry. An entry that cannot
// be opened becomes a member with setupErr and no client; the others are
// unaffected. It performs no network I/O and creates no directory.
func openFleetMembers(cfg fleetConfig) []fleetMember {
	out := make([]fleetMember, 0, len(cfg.buses))
	for _, e := range cfg.buses {
		out = append(out, openFleetMember(e))
	}
	return out
}

func openFleetMember(e fleetConfigEntry) fleetMember {
	m := fleetMember{name: e.Name}
	fi, err := os.Stat(e.IdentityDir)
	if err != nil || !fi.IsDir() {
		m.setupErr = "identity directory " + e.IdentityDir + " does not exist or is not a directory; enrol it first: agent-busctl --identity " + e.IdentityDir + " enrol --invite-file <file> --name <name>"
		return m
	}
	// Built from the entry alone: no ApplyEnv (see the file comment).
	cfg := client.DefaultConfig()
	cfg.IdentityDir = e.IdentityDir
	cfg.BusFingerprint = e.BusFingerprint
	cfg.AgentID = e.AgentID
	c, err := client.New(cfg)
	if err != nil {
		m.setupErr = err.Error()
		return m
	}
	m.warnings = c.Store().Warnings()
	ids, _, err := c.Identities()
	if err != nil {
		m.setupErr = err.Error()
		return m
	}
	urls := map[string]bool{}
	for _, id := range ids {
		urls[id.BusURL] = true
	}
	if len(urls) > 1 {
		m.setupErr = fmt.Sprintf("identity directory %s holds identities for %d buses; the fleet needs one directory per bus so no client certificate is shared across buses", e.IdentityDir, len(urls))
		return m
	}
	self, err := c.Identity()
	if err != nil {
		m.setupErr = err.Error()
		return m
	}
	// The config's pin must be one the identity already accepts. The client
	// would refuse the disagreement on every request anyway; checking here
	// makes it a setup error that is never polled, and names the config file
	// rather than a flag the operator never passed.
	if !fleetPinAccepted(e.BusFingerprint, self.BusFingerprints) {
		m.setupErr = fmt.Sprintf("bus_fingerprint in the fleet config (%s) is not a certificate identity %s accepts (%s); confirm out of band which certificate the bus serves (it logs bus_cert_fingerprint=... at startup) and correct the config file. Do not add a pin to make this entry work",
			e.BusFingerprint, self.AgentID, strings.Join(self.BusFingerprints, ", "))
		return m
	}
	m.bus, m.busID, m.agentID, m.busURL = c, self.BusID, self.AgentID, self.BusURL
	return m
}

// fleetPinAccepted reports whether pin (already validated at load) names one
// of the identity's stored certificates. An identity with no stored pin
// accepts nothing here: the fleet is https-only and has no TOFU path.
func fleetPinAccepted(pin string, stored []string) bool {
	want, err := client.ParseBusFingerprint(pin)
	if err != nil {
		return false
	}
	for _, s := range stored {
		if got, err := client.ParseBusFingerprint(s); err == nil && got == want {
			return true
		}
	}
	return false
}

type (
	fleetTickMsg struct{}
	fleetPollMsg struct {
		idx       int
		agents    int
		agentsErr error
		alive     int
		stale     int
		unknown   int
		threshS   int64
		livErr    error
		health    string
		healthErr error
		version   string
		infoErr   error
	}
)

// fleetView is the fleet view's state.
type fleetView struct {
	ctx context.Context
	now func() time.Time

	path       string
	configured bool
	members    []fleetMember

	active  bool
	ticking bool

	callTimeout  time.Duration
	refreshEvery time.Duration
	staleAfter   time.Duration
	tickEvery    time.Duration
}

func newFleetView(ctx context.Context, path string, members []fleetMember) fleetView {
	return fleetView{
		ctx:          ctx,
		path:         path,
		configured:   path != "",
		members:      members,
		callTimeout:  fleetCallTimeout,
		refreshEvery: fleetRefreshEvery,
		staleAfter:   fleetStaleAfter,
		tickEvery:    fleetTickEvery,
	}
}

func (fv *fleetView) clock() time.Time {
	if fv.now == nil {
		return time.Now()
	}
	return fv.now()
}

func (fv *fleetView) tickCmd() tea.Cmd {
	d := fv.tickEvery
	if d <= 0 {
		d = fleetTickEvery
	}
	return tea.Tick(d, func(time.Time) tea.Msg { return fleetTickMsg{} })
}

// open shows the view, starts its tick and polls every bus that is due.
func (fv *fleetView) open() tea.Cmd {
	fv.active = true
	cmds := fv.pollDue(false)
	if !fv.ticking {
		fv.ticking = true
		cmds = append(cmds, fv.tickCmd())
	}
	return tea.Batch(cmds...)
}

// tick polls whatever is due while the view is open; it stops when the view
// is left, and open restarts it.
func (fv *fleetView) tick() tea.Cmd {
	if !fv.active {
		fv.ticking = false
		return nil
	}
	return tea.Batch(append(fv.pollDue(false), fv.tickCmd())...)
}

// pollDue starts one poll for every member that has a client, has no call
// outstanding and is due (or, with force, regardless of the interval).
func (fv *fleetView) pollDue(force bool) []tea.Cmd {
	var cmds []tea.Cmd
	now := fv.clock()
	for i := range fv.members {
		m := &fv.members[i]
		if m.bus == nil || !m.inFlight.IsZero() {
			continue
		}
		if !force && !m.lastStart.IsZero() && now.Sub(m.lastStart) < fv.refreshEvery {
			continue
		}
		m.inFlight, m.lastStart = now, now
		cmds = append(cmds, fleetPoll(fv.ctx, i, m.bus, fv.callTimeout))
	}
	return cmds
}

// fleetPoll is one bus's poll, under one deadline. It runs on its own
// goroutine (a tea.Cmd) and touches no view state. Only counts and strings
// leave it. Agents is authenticated and is the reachability probe: on
// failure the call returns at once rather than spending the rest of the
// deadline on three more calls to the same unreachable bus. Once Agents
// succeeds, Liveness, Health and Info are each attempted independently and
// none is skipped because another failed: Health and Info are
// unauthenticated routes and may succeed (or fail) on their own, separately
// from the authenticated roster/liveness calls.
func fleetPoll(parent context.Context, idx int, bus fleetBus, timeout time.Duration) tea.Cmd {
	if parent == nil {
		parent = context.Background()
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(parent, timeout)
		defer cancel()
		msg := fleetPollMsg{idx: idx}
		l, err := bus.Agents(ctx)
		if err != nil {
			// The bus did not answer the roster call; do not spend the rest
			// of the deadline on further calls to the same bus.
			msg.agentsErr = err
			return msg
		}
		msg.agents = len(l.Agents)
		if snap, err := bus.Liveness(ctx); err != nil {
			msg.livErr = err
		} else {
			msg.threshS = snap.ThresholdS
			for _, e := range snap.Agents {
				switch e.State {
				case client.LivenessAlive:
					msg.alive++
				case client.LivenessStale:
					msg.stale++
				default:
					msg.unknown++
				}
			}
		}
		if hs, err := bus.Health(ctx); err != nil {
			msg.healthErr = err
		} else {
			msg.health = hs.Status
		}
		if info, err := bus.Info(ctx); err != nil {
			msg.infoErr = err
		} else {
			msg.version = info.Version
		}
		return msg
	}
}

func (fv *fleetView) pollDone(msg fleetPollMsg) {
	if msg.idx < 0 || msg.idx >= len(fv.members) {
		return
	}
	m := &fv.members[msg.idx]
	m.inFlight = time.Time{}
	now := fv.clock()
	if msg.agentsErr != nil {
		m.errMsg, m.errAt = msg.agentsErr.Error(), now
		return
	}
	m.okAt, m.errMsg, m.errAt = now, "", time.Time{}
	m.polls++
	m.agents = msg.agents
	if msg.livErr != nil {
		m.livErr = msg.livErr.Error()
	} else {
		m.livErr, m.livHasValue = "", true
		m.livAlive, m.livStale, m.livUnknown, m.livThreshS = msg.alive, msg.stale, msg.unknown, msg.threshS
	}
	if msg.healthErr != nil {
		m.healthErr = msg.healthErr.Error()
	} else {
		m.healthErr, m.healthStatus = "", msg.health
	}
	if msg.infoErr != nil {
		m.versionErr = msg.infoErr.Error()
	} else {
		m.versionErr, m.busVersion = "", msg.version
	}
}

// updateFleet routes the fleet view's messages and keys. It runs before the
// operator and monitor handlers, so it must pass on every key it does not own
// and must not take "6" while the operator view (which has text inputs) is
// open.
func (m *model) updateFleet(msg tea.Msg) (tea.Cmd, bool) {
	fv := &m.fleet
	switch msg := msg.(type) {
	case fleetTickMsg:
		return fv.tick(), true
	case fleetPollMsg:
		fv.pollDone(msg)
		return nil, true
	case tea.KeyMsg:
		if !fv.active {
			// Only from browse mode, and never over the operator view: in a
			// composer or a form "6" is text.
			if msg.String() == "6" && !m.op.active && m.p.mode == modeBrowse {
				m.mon.active = false
				return fv.open(), true
			}
			return nil, false
		}
		switch msg.String() {
		case "r":
			return tea.Batch(fv.pollDue(true)...), true
		case "1", "2", "3":
			fv.active = false
			return nil, false // the participant view selects the tab
		case "4", "5":
			fv.active = false
			return nil, false // the monitor or operator handler opens its view
		case "tab":
			fv.active = false
			m.p.view = viewInbox
			return nil, true
		case "shift+tab":
			fv.active = false
			m.p.view = viewConversations
			return nil, true
		case "q", "esc":
			return nil, false // global quit
		}
		// Every other key is swallowed: the participant view is not on screen.
		return nil, true
	}
	return nil, false
}

// fleetState is everything fleetRows reads.
type fleetState struct {
	now          time.Time
	path         string
	configured   bool
	members      []fleetMember
	callTimeout  time.Duration
	refreshEvery time.Duration
	staleAfter   time.Duration
}

func (fv *fleetView) state() fleetState {
	return fleetState{
		now:          fv.clock(),
		path:         fv.path,
		configured:   fv.configured,
		members:      fv.members,
		callTimeout:  fv.callTimeout,
		refreshEvery: fv.refreshEvery,
		staleAfter:   fv.staleAfter,
	}
}

// fleetStatus is one bus's reachability text and whether it is a warning.
func fleetStatus(s fleetState, m fleetMember) (string, bool) {
	if m.setupErr != "" {
		return "NOT POLLED: " + truncate(safe(m.setupErr), fleetErrMax), true
	}
	var parts []string
	warn := false
	switch {
	case !m.inFlight.IsZero() && s.callTimeout > 0 && s.now.Sub(m.inFlight) > s.callTimeout:
		parts = append(parts, "NOT RESPONDING: request outstanding "+age(s.now.Sub(m.inFlight))+", past its "+age(s.callTimeout)+" deadline")
		warn = true
	case m.errMsg != "":
		parts = append(parts, "UNREACHABLE: "+truncate(safe(m.errMsg), fleetErrMax))
		warn = true
	case m.okAt.IsZero():
		parts = append(parts, "connecting…")
	case s.staleAfter > 0 && s.now.Sub(m.okAt) >= s.staleAfter:
		parts = append(parts, "STALE")
		warn = true
	default:
		parts = append(parts, "ok")
	}
	if !m.okAt.IsZero() {
		label := "updated "
		if warn {
			label = "last ok "
		}
		parts = append(parts, label+age(s.now.Sub(m.okAt))+" ago")
	}
	return strings.Join(parts, " · "), warn
}

// fleetRow is one bus's line. The status comes right after the name because
// fitWidth cuts the right-hand end first.
func fleetRow(s fleetState, m fleetMember, nameWidth int) monitorRow {
	st, warn := fleetStatus(s, m)
	line := fmt.Sprintf("  %-*s  %s", nameWidth, safe(m.name), st)
	if !m.okAt.IsZero() {
		line += fmt.Sprintf(" · agents %d", m.agents)
		switch {
		case m.livErr != "":
			line += " · liveness unavailable: " + truncate(safe(m.livErr), fleetErrMax)
		case m.livHasValue:
			line += fmt.Sprintf(" · %d alive, %d stale, %d unknown (threshold %ds)", m.livAlive, m.livStale, m.livUnknown, m.livThreshS)
		}
		// Health/version are drawn only when the row is not in a warning
		// state: once a bus is UNREACHABLE, NOT RESPONDING or STALE, a
		// previous successful poll's health status and version must not
		// keep appearing next to the warning as if they were current.
		if !warn {
			switch {
			case m.healthErr != "":
				line += " · health unavailable: " + truncate(safe(m.healthErr), fleetErrMax)
			case m.healthStatus != "":
				line += " · health " + safe(m.healthStatus)
			}
			switch {
			case m.versionErr != "":
				line += " · version unavailable: " + truncate(safe(m.versionErr), fleetErrMax)
			case m.busVersion != "":
				line += " · v" + safe(m.busVersion)
			}
		}
	}
	if m.busID != "" {
		line += " · bus " + safe(m.busID) + " as " + safe(m.agentID)
	}
	if m.busURL != "" {
		line += " · " + safe(m.busURL)
	}
	r := monitorRow{rowPlain, line}
	if warn {
		r.kind = rowWarn
	}
	return r
}

// fleetRows is the view model: at most budget rows, each at most width cells.
func fleetRows(s fleetState, budget, width int) []monitorRow {
	if budget <= 0 {
		return nil
	}
	var rows []monitorRow
	if !s.configured {
		rows = []monitorRow{
			{rowHeading, "fleet      not configured"},
			{rowPlain, "Start agent-bus-tui with -" + flagFleetConfig + " <file> or set " + envFleetConfig + "."},
			{rowPlain, "The file must be mode 0600 (or stricter) and is JSON:"},
			{rowDim, `  {"version":1,"buses":[{"name":"prod-a","identity_dir":"/abs/dir-a","bus_fingerprint":"<64 hex>"}, ...]}`},
			{rowPlain, "Each bus needs its OWN identity directory, enrolled on that bus only:"},
			{rowDim, "  agent-busctl --identity /abs/dir-a enrol --invite-file <invite file for prod-a> --name <name>"},
			{rowPlain, "bus_fingerprint is the bus certificate's SHA-256 (the bus logs bus_cert_fingerprint=... at startup)."},
		}
	} else {
		ok, bad := 0, 0
		nameWidth := 0
		for _, m := range s.members {
			if _, warn := fleetStatus(s, m); warn {
				bad++
			} else {
				ok++
			}
			if w := len(safe(m.name)); w > nameWidth {
				nameWidth = w
			}
		}
		head := monitorRow{rowHeading, fmt.Sprintf("fleet      %d bus(es) from %s · %d ok, %d with a problem · each polled every %s, each call bounded by %s",
			len(s.members), safe(s.path), ok, bad, age(s.refreshEvery), age(s.callTimeout))}
		if bad > 0 {
			head.kind = rowWarn
		}
		rows = append(rows, head, monitorRow{rowPlain, ""})
		var body []monitorRow
		for _, m := range s.members {
			body = append(body, fleetRow(s, m, nameWidth))
			for _, w := range m.warnings {
				body = append(body, monitorRow{rowWarn, "    warning: " + truncate(safe(w), fleetErrMax)})
			}
		}
		rows = append(rows, clip(body, budget-len(rows), "line(s)")...)
	}
	if len(rows) > budget {
		rows = rows[:budget]
	}
	for i := range rows {
		rows[i].text = fitWidth(rows[i].text, width)
	}
	return rows
}

// render draws the fleet view in at most height-reserved lines.
func (fv *fleetView) render(p *participant, reserved int) string {
	header := []string{
		fitWidth("  1 inbox    2 agents    3 conversations    4 monitor    5 operator   [6 fleet]  (read-only)", p.width),
		"",
	}
	footer := []string{"", dimStyle.Render(fitWidth("1-3/Tab back · 4 monitor · 5 operator · r poll every bus now · q quit", p.width))}
	height := p.height
	if height <= 0 {
		height = defaultHeight
	}
	maxTotal := height - reserved
	if maxTotal < 1 {
		maxTotal = 1
	}
	budget := maxTotal - len(header) - len(footer)
	if budget < 1 {
		return fitWidth("[6 fleet] terminal too short · 1-3/Tab back · q quit", p.width)
	}
	out := append([]string(nil), header...)
	for _, r := range fleetRows(fv.state(), budget, p.width) {
		switch r.kind {
		case rowHeading:
			out = append(out, titleStyle.Render(r.text))
		case rowDim:
			out = append(out, dimStyle.Render(r.text))
		case rowWarn:
			out = append(out, warnStyle.Render(r.text))
		default:
			out = append(out, r.text)
		}
	}
	out = append(out, footer...)
	return strings.Join(out, "\n")
}

// newModelFleet is newModelOperator plus the fleet view. fleetPath is the
// -fleet-config flag; when empty, AGENT_BUS_TUI_FLEET_CONFIG is used. A file
// that is named but cannot be loaded is an error: the operator asked for a
// fleet, and an empty one would read as "every bus is gone".
func newModelFleet(lookupEnv func(string) (string, bool), opFlags operatorSettings, fleetPath string) (model, error) {
	if fleetPath == "" && lookupEnv != nil {
		v, _ := lookupEnv(envFleetConfig)
		fleetPath = strings.TrimSpace(v)
	}
	m, err := newModelOperator(lookupEnv, opFlags)
	if err != nil {
		return model{}, err
	}
	if fleetPath == "" {
		return m, nil
	}
	cfg, err := loadFleetConfig(fleetPath, m.identityDir, opFlags.withEnv(lookupEnv).identityDir)
	if err != nil {
		m.stop()
		return model{}, err
	}
	m.fleet = newFleetView(m.mon.ctx, cfg.path, openFleetMembers(cfg))
	return m, nil
}
