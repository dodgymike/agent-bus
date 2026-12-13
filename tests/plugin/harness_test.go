package plugin

// PLUGIN-18 — hook fixture harness (plan W2-E).
//
// The harness runs the plugin's Claude Code hooks the way Claude Code runs
// them, against a real bus, and parses what they print:
//
//  1. It builds cmd/agent-bus and cmd/agent-busctl from this tree and starts
//     the server in a temp dir on a kernel-assigned loopback port. The launch
//     sequence is the one tests/e2e/liveness_e2e_test.go uses (liveBus): start
//     once so the server mints its identity, stop, mint invites offline with
//     `agent-bus invite mint`, start again, and wait on `agent-bus
//     healthcheck`. Test files in another package cannot be imported, so the
//     sequence is restated here rather than shared.
//  2. It enrols agents through the compiled agent-busctl with those invites.
//     enrolProject enrols into the per-project store that
//     `--project-scope <ProjectDir>` selects, which is the store the hook
//     commands read.
//  3. It reads hooks.json — plugins/agent-bus/hooks/hooks.json when that file
//     exists, otherwise tests/plugin/fixtures/hooks.json — and runs every
//     command hook registered for an event, with the fixture stdin from
//     tests/plugin/fixtures/stdin-<event>.json, ${CLAUDE_PROJECT_DIR} and
//     ${CLAUDE_PLUGIN_ROOT} substituted, and the hook's own timeout. stdout
//     must be empty or exactly one hook JSON object; anything else fails the
//     test.
//
// No HTTP is written here (invariant 7). The bus is reached only through the
// two compiled binaries.
//
// Every process the harness starts gets the ambient environment with every
// AGENT_BUS_* and CLAUDE_* entry removed, and HOME and XDG_CONFIG_HOME pointed
// at the test's temp dir, so no credential store outside the temp dir is read
// or written.
//
// The plugin root handed to the hooks is a temp dir, not plugins/agent-bus:
// bin/agent-busctl is a copy of the plugin's shim and libexec/ holds the
// binary built from this tree under the name the shim selects. That bin/ is
// also first on PATH, so a hook that names a bare `agent-busctl` and one that
// names "${CLAUDE_PLUGIN_ROOT}/bin/agent-busctl" both run that binary.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	// pluginHooksRel is the plugin's hooks file (PLUGIN-15). The harness
	// prefers it to the fixture whenever it exists.
	pluginHooksRel = "plugins/agent-bus/hooks/hooks.json"
	// fixtureHooksRel is used until pluginHooksRel exists. It follows plan
	// "Delivery, Phase 1".
	fixtureHooksRel = "tests/plugin/fixtures/hooks.json"
	// pluginShimRel is the plugin's platform shim (PLUGIN-17).
	pluginShimRel = "plugins/agent-bus/bin/agent-busctl"
	// defaultHookTimeout is Claude Code's default for a command hook with no
	// timeout field.
	defaultHookTimeout = 60 * time.Second
)

// hooksFile is the part of a Claude Code hooks.json the harness reads.
type hooksFile struct {
	Hooks map[string][]struct {
		Matcher string        `json:"matcher"`
		Hooks   []hookCommand `json:"hooks"`
	} `json:"hooks"`
}

// hookCommand is one command hook. With Args set, Command is run directly
// with Args (no shell). Without Args, Command is a shell string run by sh -c.
type hookCommand struct {
	Type    string   `json:"type"`
	Command string   `json:"command"`
	Args    []string `json:"args"`
	Timeout float64  `json:"timeout"`
	// Async and AsyncRewake hooks run in the background in Claude Code
	// (PLUGIN-142); runHook skips them and rewakeHooks returns them.
	Async       bool `json:"async"`
	AsyncRewake bool `json:"asyncRewake"`
}

// hookOutput is a hook's stdout JSON. Decoding rejects unknown fields, so a
// misspelled key fails instead of being ignored by Claude Code.
type hookOutput struct {
	Continue           *bool               `json:"continue,omitempty"`
	StopReason         string              `json:"stopReason,omitempty"`
	SuppressOutput     bool                `json:"suppressOutput,omitempty"`
	SystemMessage      string              `json:"systemMessage,omitempty"`
	Decision           string              `json:"decision,omitempty"`
	Reason             string              `json:"reason,omitempty"`
	HookSpecificOutput *hookSpecificOutput `json:"hookSpecificOutput,omitempty"`
}

type hookSpecificOutput struct {
	HookEventName     string `json:"hookEventName"`
	AdditionalContext string `json:"additionalContext"`
}

// hookResult is one hook command's run. Output is nil when stdout was empty.
type hookResult struct {
	Argv     []string
	Code     int
	Stdout   string
	Stderr   string
	Elapsed  time.Duration
	Output   *hookOutput
	Timeout  time.Duration
	HooksSrc string
}

// hookAgent is one enrolled agent. Exactly one of ProjectDir and Identity is
// set: ProjectDir for an agent in a --project-scope store, Identity for one in
// an explicit --identity directory.
type hookAgent struct {
	ID         string
	ProjectDir string
	Identity   string
}

// storeArgs are the global flags that select the agent's credential store.
func (a hookAgent) storeArgs() []string {
	if a.ProjectDir != "" {
		return []string{"--project-scope", a.ProjectDir}
	}
	return []string{"--identity", a.Identity, "--as", a.ID}
}

// hookHarness is one bus, its binaries, and the dirs the hooks run with.
type hookHarness struct {
	t          *testing.T
	Root       string // repository root
	Base       string // per-test temp dir; everything below lives here
	Ctl        string // compiled agent-busctl
	Server     string // compiled agent-bus
	Home       string // HOME for every child
	ConfigHome string // XDG_CONFIG_HOME for every child
	ProjectDir string // ${CLAUDE_PROJECT_DIR}
	PluginRoot string // ${CLAUDE_PLUGIN_ROOT}
	BusID      string

	dataDir string
	listen  string
	url     string
	logPath string
	invites []string
	enrolN  int

	// enrolled is every agent enrol created: its store flags, id and
	// messaging key fingerprint. enrol pins each new agent's key in every
	// earlier agent's trust store and the reverse (pinPeers).
	enrolled []enrolledAgent

	cmd  *exec.Cmd
	done chan struct{}
}

// newHookHarness builds the binaries, starts a bus with invites invites minted,
// and lays out the plugin root. The bus is stopped in t.Cleanup.
func newHookHarness(t *testing.T, invites int) *hookHarness {
	t.Helper()
	root := repoRoot(t)
	base := t.TempDir()
	h := &hookHarness{
		t:          t,
		Root:       root,
		Base:       base,
		Home:       filepath.Join(base, "home"),
		ConfigHome: filepath.Join(base, "home", ".config"),
		ProjectDir: filepath.Join(base, "project"),
		PluginRoot: filepath.Join(base, "plugin"),
		dataDir:    filepath.Join(base, "data"),
		logPath:    filepath.Join(base, "bus.log"),
	}
	binDir := filepath.Join(base, "bin")
	for _, d := range []string{h.Home, h.ConfigHome, h.ProjectDir, h.dataDir, binDir,
		filepath.Join(h.PluginRoot, "bin"), filepath.Join(h.PluginRoot, "libexec")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	h.Ctl = filepath.Join(binDir, "agent-busctl")
	h.Server = filepath.Join(binDir, "agent-bus")
	for _, b := range []struct{ out, pkg string }{{h.Ctl, "./cmd/agent-busctl"}, {h.Server, "./cmd/agent-bus"}} {
		cmd := exec.Command("go", "build", "-o", b.out, b.pkg)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("could not build %s: %v\n%s", b.pkg, err, out)
		}
	}
	h.layOutPluginRoot()

	port := hookFreePort(t)
	h.listen = fmt.Sprintf("127.0.0.1:%d", port)
	h.url = "https://" + h.listen
	t.Cleanup(h.stop)

	// First start mints the bus identity; invites are minted offline on the
	// stopped data dir, as in tests/e2e.
	h.start()
	h.stop()
	for i := 0; i < invites; i++ {
		label := fmt.Sprintf("hook-harness-%d", i)
		res := h.exec(nil, "", h.Server, "invite", "mint", "-data-dir", h.dataDir, "-bus-address", h.url, "-label", label, "-json")
		if res.Code != 0 {
			t.Fatalf("invite mint %s failed (exit %d)\nstdout:\n%s\nstderr:\n%s", label, res.Code, res.Stdout, res.Stderr)
		}
		var doc struct {
			OK    bool   `json:"ok"`
			BusID string `json:"bus_id"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &doc); err != nil || !doc.OK || doc.BusID == "" {
			t.Fatalf("invite mint %s returned an unusable document (%v): %s", label, err, res.Stdout)
		}
		h.BusID = doc.BusID
		h.invites = append(h.invites, strings.TrimSpace(res.Stdout))
	}
	h.start()
	return h
}

// layOutPluginRoot puts the plugin's shim at bin/agent-busctl and the built
// CLI at the libexec name the shim selects. Where the shim does not support
// this platform, or is absent, bin/agent-busctl is the built CLI itself.
func (h *hookHarness) layOutPluginRoot() {
	t := h.t
	t.Helper()
	ctl, err := os.ReadFile(h.Ctl)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(h.PluginRoot, "bin", "agent-busctl")
	shim, err := os.ReadFile(filepath.Join(h.Root, pluginShimRel))
	supported := (runtime.GOOS == "linux" || runtime.GOOS == "darwin") &&
		(runtime.GOARCH == "amd64" || runtime.GOARCH == "arm64")
	if err != nil || !supported {
		t.Logf("plugin root: bin/agent-busctl is the built CLI (shim read error %v, platform %s/%s)", err, runtime.GOOS, runtime.GOARCH)
		writeExec(t, bin, ctl)
		return
	}
	writeExec(t, bin, shim)
	writeExec(t, filepath.Join(h.PluginRoot, "libexec", "agent-busctl-"+runtime.GOOS+"-"+runtime.GOARCH), ctl)
}

func writeExec(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o700); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func hookFreePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("could not reserve a loopback port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	return port
}

// childEnv is the ambient environment without AGENT_BUS_* and CLAUDE_*
// entries and without HOME, XDG_CONFIG_HOME and PATH, then HOME and
// XDG_CONFIG_HOME for this harness, the ambient PATH with pathPrefix in front
// of it when set, and extra.
func (h *hookHarness) childEnv(extra []string, pathPrefix string) []string {
	var env []string
	path := ""
	for _, kv := range os.Environ() {
		switch {
		case strings.HasPrefix(kv, "AGENT_BUS_"), strings.HasPrefix(kv, "CLAUDE_"),
			strings.HasPrefix(kv, "HOME="), strings.HasPrefix(kv, "XDG_CONFIG_HOME="):
			continue
		case strings.HasPrefix(kv, "PATH="):
			path = strings.TrimPrefix(kv, "PATH=")
			continue
		}
		env = append(env, kv)
	}
	if pathPrefix != "" {
		path = pathPrefix + string(os.PathListSeparator) + path
	}
	env = append(env, "HOME="+h.Home, "XDG_CONFIG_HOME="+h.ConfigHome, "PATH="+path)
	return append(env, extra...)
}

// exec runs name with args and returns its result. A non-zero exit is data,
// not a failure; a process that cannot be started fails the test.
func (h *hookHarness) exec(extraEnv []string, stdin string, name string, args ...string) hookResult {
	h.t.Helper()
	return h.execCtx(context.Background(), extraEnv, "", stdin, name, args...)
}

func (h *hookHarness) execCtx(ctx context.Context, extraEnv []string, pathPrefix, stdin, name string, args ...string) hookResult {
	h.t.Helper()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = h.childEnv(extraEnv, pathPrefix)
	cmd.Dir = h.ProjectDir
	cmd.Stdin = strings.NewReader(stdin)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	start := time.Now()
	err := cmd.Run()
	res := hookResult{Argv: append([]string{name}, args...), Stdout: out.String(), Stderr: errb.String(), Elapsed: time.Since(start)}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.Code = ee.ExitCode()
	default:
		h.t.Fatalf("could not execute %s %v: %v", name, args, err)
	}
	return res
}

func (h *hookHarness) start() {
	t := h.t
	t.Helper()
	if h.cmd != nil {
		t.Fatalf("hookHarness.start: a bus process is already running")
	}
	logf, err := os.OpenFile(h.logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("opening bus log: %v", err)
	}
	cmd := exec.Command(h.Server, "-listen", h.listen, "-data-dir", h.dataDir, "-log-level", "info")
	cmd.Env = h.childEnv(nil, "")
	cmd.Stdout = logf
	cmd.Stderr = logf
	if err := cmd.Start(); err != nil {
		_ = logf.Close()
		t.Fatalf("starting %s: %v", h.Server, err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		_ = logf.Close()
		close(done)
	}()
	h.cmd, h.done = cmd, done

	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case <-done:
			t.Fatalf("the bus exited during start-up\n%s", h.logTail())
		default:
		}
		res := h.exec(nil, "", h.Server, "healthcheck", "-data-dir", h.dataDir, "-addr", h.listen, "-timeout", "2s")
		if res.Code == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the bus did not pass `agent-bus healthcheck` within 30s (last exit %d)\nstdout:\n%s\nstderr:\n%s\n%s",
				res.Code, res.Stdout, res.Stderr, h.logTail())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// stop sends SIGTERM and waits. It is a no-op when no bus is running.
func (h *hookHarness) stop() {
	if h.cmd == nil {
		return
	}
	_ = h.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-h.done:
	case <-time.After(20 * time.Second):
		_ = h.cmd.Process.Kill()
		<-h.done
		h.t.Errorf("the bus did not stop within 20s of SIGTERM and was killed\n%s", h.logTail())
	}
	h.cmd, h.done = nil, nil
}

func (h *hookHarness) logTail() string {
	b, err := os.ReadFile(h.logPath)
	if err != nil {
		return "(no bus log: " + err.Error() + ")"
	}
	s := string(b)
	if len(s) > 4000 {
		s = "..." + s[len(s)-4000:]
	}
	return "bus log tail:\n" + s
}

// enrol spends the next invite through the compiled CLI with the given store
// flags and returns the server-assigned, fully qualified agent id.
func (h *hookHarness) enrol(name string, storeArgs []string) string {
	t := h.t
	t.Helper()
	if h.enrolN >= len(h.invites) {
		t.Fatalf("enrol %s: no invite left; newHookHarness minted %d", name, len(h.invites))
	}
	inv := filepath.Join(h.Base, fmt.Sprintf("invite-%d.json", h.enrolN))
	if err := os.WriteFile(inv, []byte(h.invites[h.enrolN]+"\n"), 0o600); err != nil {
		t.Fatalf("writing invite: %v", err)
	}
	h.enrolN++
	args := append(append([]string{}, storeArgs...), "--json", "enrol", "--invite-file", inv, "--name", name)
	res := h.exec(nil, "", h.Ctl, args...)
	if res.Code != 0 {
		t.Fatalf("enrol %s failed (exit %d)\nstdout:\n%s\nstderr:\n%s", name, res.Code, res.Stdout, res.Stderr)
	}
	var doc struct {
		OK      bool   `json:"ok"`
		AgentID string `json:"agent_id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &doc); err != nil || !doc.OK {
		t.Fatalf("enrol %s returned an unusable document (%v): %s", name, err, res.Stdout)
	}
	if !strings.HasPrefix(doc.AgentID, h.BusID+".") || len(doc.AgentID) == len(h.BusID)+1 {
		t.Fatalf("enrol %s: agent id %q is not qualified by bus id %q", name, doc.AgentID, h.BusID)
	}
	h.pinPeers(enrolledAgent{args: append([]string{}, storeArgs...), id: doc.AgentID})
	return doc.AgentID
}

// enrolledAgent is one agent enrol created.
type enrolledAgent struct {
	args []string
	id   string
	fp   string
}

// pinPeers pins a's messaging key in every earlier agent's trust store and
// each earlier agent's key in a's, the way a user does: the fingerprint comes
// from the owner's own `whoami --json` (the out-of-band channel in a test)
// and the reader runs `agent-busctl trust add <id> --fingerprint <hex>`.
// Since SIGN-9 a reader delivers only messages from a pinned sender; an
// unpinned sender's messages are quarantined.
func (h *hookHarness) pinPeers(a enrolledAgent) {
	t := h.t
	t.Helper()
	whoArgs := append(append(append([]string{}, a.args...), "--as", a.id), "--json", "whoami")
	res := h.exec(nil, "", h.Ctl, whoArgs...)
	var who struct {
		Fingerprint string `json:"messaging_key_fingerprint"`
	}
	if res.Code != 0 || json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &who) != nil || who.Fingerprint == "" {
		t.Fatalf("whoami %s (exit %d): no messaging key fingerprint\nstdout:\n%s\nstderr:\n%s", a.id, res.Code, res.Stdout, res.Stderr)
	}
	a.fp = who.Fingerprint
	trust := func(reader, peer enrolledAgent) {
		args := append(append(append([]string{}, reader.args...), "--as", reader.id),
			"--json", "trust", "add", peer.id, "--fingerprint", peer.fp)
		r := h.exec(nil, "", h.Ctl, args...)
		if r.Code != 0 {
			t.Fatalf("trust add %s as %s failed (exit %d)\nstdout:\n%s\nstderr:\n%s", peer.id, reader.id, r.Code, r.Stdout, r.Stderr)
		}
	}
	for _, p := range h.enrolled {
		trust(p, a)
		trust(a, p)
	}
	h.enrolled = append(h.enrolled, a)
}

// enrolProject enrols into the store `--project-scope ProjectDir` selects,
// which is the store the hook commands read.
func (h *hookHarness) enrolProject(name string) hookAgent {
	h.t.Helper()
	id := h.enrol(name, []string{"--project-scope", h.ProjectDir})
	return hookAgent{ID: id, ProjectDir: h.ProjectDir}
}

// enrolIdentity enrols into a fresh --identity directory under Base.
func (h *hookHarness) enrolIdentity(name string) hookAgent {
	h.t.Helper()
	dir := filepath.Join(h.Base, "identity-"+name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		h.t.Fatal(err)
	}
	id := h.enrol(name, []string{"--identity", dir})
	return hookAgent{ID: id, Identity: dir}
}

// ctl runs the compiled CLI as who and fails the test on a non-zero exit.
func (h *hookHarness) ctl(who hookAgent, args ...string) string {
	h.t.Helper()
	full := append(who.storeArgs(), args...)
	res := h.exec(nil, "", h.Ctl, full...)
	if res.Code != 0 {
		h.t.Fatalf("agent-busctl %s failed (exit %d)\nstdout:\n%s\nstderr:\n%s",
			strings.Join(full, " "), res.Code, res.Stdout, res.Stderr)
	}
	return res.Stdout
}

// send sends body from one agent to another and returns the server-minted
// message id.
func (h *hookHarness) send(from, to hookAgent, body string) string {
	h.t.Helper()
	raw := h.ctl(from, "--json", "send", to.ID, body)
	var doc struct {
		OK        bool   `json:"ok"`
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(raw)), &doc); err != nil || !doc.OK || doc.MessageID == "" {
		h.t.Fatalf("send returned an unusable document (%v): %s", err, raw)
	}
	return doc.MessageID
}

// loadHooks reads the plugin's hooks.json when it exists, else the fixture,
// and returns it with the repo-relative path it came from.
func (h *hookHarness) loadHooks() (hooksFile, string) {
	t := h.t
	t.Helper()
	rel := pluginHooksRel
	b, err := os.ReadFile(filepath.Join(h.Root, rel))
	if errors.Is(err, os.ErrNotExist) {
		rel = fixtureHooksRel
		b, err = os.ReadFile(filepath.Join(h.Root, rel))
	}
	if err != nil {
		t.Fatalf("reading hooks file %s: %v", rel, err)
	}
	var hf hooksFile
	if err := json.Unmarshal(b, &hf); err != nil {
		t.Fatalf("%s is not valid hooks JSON: %v", rel, err)
	}
	return hf, rel
}

// substitute replaces ${CLAUDE_PROJECT_DIR} and ${CLAUDE_PLUGIN_ROOT} (and
// their $NAME spellings). Any other variable reference fails the test: the
// harness supplies only those two, so another name in a hook is a mistake.
func (h *hookHarness) substitute(what, s string) string {
	h.t.Helper()
	var unknown []string
	out := os.Expand(s, func(name string) string {
		switch name {
		case "CLAUDE_PROJECT_DIR":
			return h.ProjectDir
		case "CLAUDE_PLUGIN_ROOT":
			return h.PluginRoot
		}
		unknown = append(unknown, name)
		return ""
	})
	if len(unknown) > 0 {
		h.t.Fatalf("%s: references variable(s) %v; the harness supplies only CLAUDE_PROJECT_DIR and CLAUDE_PLUGIN_ROOT", what, unknown)
	}
	return out
}

// runHook runs every command hook hooks.json registers for event, in file
// order, with tests/plugin/fixtures/stdin-<event>.json on stdin (variables
// substituted). Claude Code runs matching hooks in parallel; the harness runs
// them one at a time so each result is attributable. Matchers are not
// evaluated: every entry for the event runs.
//
// Each result has Output decoded from stdout. The test fails if stdout is
// anything other than empty or one JSON object on one line, if the object has
// a field Claude Code does not define, if its hookEventName names another
// event, or if the hook outruns its timeout.
func (h *hookHarness) runHook(event string) []hookResult {
	t := h.t
	t.Helper()
	hf, src := h.loadHooks()
	stdinRaw, err := os.ReadFile(filepath.Join(h.Root, "tests/plugin/fixtures", "stdin-"+event+".json"))
	if err != nil {
		t.Fatalf("fixture stdin for %s: %v", event, err)
	}
	stdin := h.substitute("stdin-"+event+".json", string(stdinRaw))
	if !json.Valid([]byte(stdin)) {
		t.Fatalf("stdin-%s.json is not valid JSON after substitution:\n%s", event, stdin)
	}
	env := []string{"CLAUDE_PROJECT_DIR=" + h.ProjectDir, "CLAUDE_PLUGIN_ROOT=" + h.PluginRoot}
	pathPrefix := filepath.Join(h.PluginRoot, "bin")

	var results []hookResult
	for gi, group := range hf.Hooks[event] {
		for hi, hc := range group.Hooks {
			what := fmt.Sprintf("%s %s[%d].hooks[%d]", src, event, gi, hi)
			if hc.Async || hc.AsyncRewake {
				// Claude Code starts these in the background and does not
				// wait for them; rewake_test.go runs them (PLUGIN-142).
				continue
			}
			if hc.Type != "command" {
				t.Fatalf("%s: type %q; the harness runs only command hooks", what, hc.Type)
			}
			timeout := defaultHookTimeout
			if hc.Timeout > 0 {
				timeout = time.Duration(hc.Timeout * float64(time.Second))
			}
			name, args := "/bin/sh", []string{"-c", h.substitute(what, hc.Command)}
			if hc.Args != nil {
				name = h.substitute(what, hc.Command)
				args = make([]string, len(hc.Args))
				for i, a := range hc.Args {
					args[i] = h.substitute(what, a)
				}
			}
			if !strings.Contains(name, "/") {
				resolved, err := lookPathIn(name, pathPrefix)
				if err != nil {
					t.Fatalf("%s: command %q: %v", what, name, err)
				}
				name = resolved
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			res := h.execCtx(ctx, env, pathPrefix, stdin, name, args...)
			timedOut := ctx.Err() != nil
			cancel()
			res.Timeout, res.HooksSrc = timeout, src
			if timedOut {
				t.Fatalf("%s: did not finish within its %s timeout\nstderr:\n%s", what, timeout, res.Stderr)
			}
			res.Output = parseHookStdout(t, what, event, res.Stdout)
			t.Logf("%s: %v exit %d in %s, stdout %d bytes", what, res.Argv, res.Code, res.Elapsed.Round(time.Millisecond), len(res.Stdout))
			results = append(results, res)
		}
	}
	return results
}

// lookPathIn resolves a bare command name against dir first, then PATH, the
// same order the child's PATH gives it.
func lookPathIn(name, dir string) (string, error) {
	p := filepath.Join(dir, name)
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0 {
		return p, nil
	}
	return exec.LookPath(name)
}

// parseHookStdout returns nil for empty stdout, else the one hook JSON object
// it holds.
func parseHookStdout(t *testing.T, what, event, stdout string) *hookOutput {
	t.Helper()
	if stdout == "" {
		return nil
	}
	line := strings.TrimSuffix(stdout, "\n")
	if strings.Contains(line, "\n") {
		t.Fatalf("%s: stdout is more than one line:\n%s", what, stdout)
	}
	dec := json.NewDecoder(strings.NewReader(line))
	dec.DisallowUnknownFields()
	var out hookOutput
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("%s: stdout is not one hook JSON object: %v\n%s", what, err, stdout)
	}
	if _, err := dec.Token(); err != io.EOF {
		t.Fatalf("%s: stdout has data after the JSON object:\n%s", what, stdout)
	}
	if o := out.HookSpecificOutput; o != nil && o.HookEventName != event {
		t.Fatalf("%s: hookSpecificOutput.hookEventName is %q, want %q", what, o.HookEventName, event)
	}
	return &out
}

// soleHook returns the single result of runHook, failing when hooks.json
// registers zero or several command hooks for the event.
func soleHook(t *testing.T, event string, rs []hookResult) hookResult {
	t.Helper()
	if len(rs) != 1 {
		t.Fatalf("want exactly one command hook for %s, got %d", event, len(rs))
	}
	return rs[0]
}

// TestHookHarnessSmoke: a second agent sends a message, the UserPromptSubmit
// hook delivers it as framed additionalContext, and a second prompt delivers
// nothing because the cursor moved.
func TestHookHarnessSmoke(t *testing.T) {
	h := newHookHarness(t, 2)
	recv := h.enrolProject("hook-recv")
	sender := h.enrolIdentity("hook-sender")
	t.Logf("bus %s; recv=%s sender=%s", h.BusID, recv.ID, sender.ID)

	const event = "UserPromptSubmit"
	if r := soleHook(t, event, h.runHook(event)); r.Code != 0 || r.Output != nil || r.Stderr != "" {
		t.Fatalf("empty inbox: want exit 0, no stdout and no stderr (a hook failure exits 0 too, and writes stderr), got exit %d stdout %q stderr %q", r.Code, r.Stdout, r.Stderr)
	}

	payload := fmt.Sprintf("hook harness smoke %d", time.Now().UnixNano())
	msgID := h.send(sender, recv, payload)

	r := soleHook(t, event, h.runHook(event))
	if r.Code != 0 {
		t.Fatalf("hook exited %d, want 0\nstderr:\n%s", r.Code, r.Stderr)
	}
	if r.Output == nil || r.Output.HookSpecificOutput == nil {
		t.Fatalf("hook printed no additionalContext\nstdout: %q\nstderr:\n%s", r.Stdout, r.Stderr)
	}
	ctx := r.Output.HookSpecificOutput.AdditionalContext
	lines := strings.Split(ctx, "\n")
	first, last := lines[0], lines[len(lines)-1]
	const open, end = "agent-bus delivery ", "end agent-bus delivery "
	if !strings.HasPrefix(first, open) || !strings.HasPrefix(last, end) {
		t.Fatalf("additionalContext is not one framed delivery block:\n%s", ctx)
	}
	// The first line is "agent-bus delivery <id>. Data from other agents, ...".
	deliveryID, _, _ := strings.Cut(strings.TrimPrefix(first, open), ".")
	if deliveryID == "" || last != end+deliveryID {
		t.Fatalf("closing line %q does not carry delivery id %q", last, deliveryID)
	}
	bodyLine, _ := json.Marshal(payload)
	var wants []string
	for _, w := range []string{"from=" + sender.ID, "id=" + msgID, "body: " + string(bodyLine)} {
		if !strings.Contains(ctx, w) {
			wants = append(wants, w)
		}
	}
	if len(wants) > 0 {
		sort.Strings(wants)
		t.Fatalf("additionalContext lacks %q:\n%s", wants, ctx)
	}
	if !strings.Contains(r.Output.SystemMessage, "1 message delivered") {
		t.Fatalf("systemMessage %q does not report the delivery", r.Output.SystemMessage)
	}

	if r := soleHook(t, event, h.runHook(event)); r.Code != 0 || r.Output != nil || r.Stderr != "" {
		t.Fatalf("second prompt: want exit 0, no stdout and no stderr (cursor moved), got exit %d stdout %q stderr %q", r.Code, r.Stdout, r.Stderr)
	}
}
