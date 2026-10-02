package e2e

// CONV-DOCS-FU-CLIENT-404-SKEW — single-bus reproduction, driven through the
// COMPILED agent-busctl against one real bus started by scripts/bus-serve.sh.
// No HTTP calls here (invariant 7).
//
// The conversation send and membership routes answer a per-resource 404
// ("conversation not found") for a caller who is not a member (send) or not
// the creator (members set). Until this task the client classified every 404
// on those routes as version skew: exit 9, "the bus has no route", "upgrade
// the bus". The bus HAS the route; it refused the request. The correct answer
// is exit 7 (refused), with the bus's reason carried in the --json `error`
// field and `status` 404.
//
// The other direction — a 404 that really is a missing route still exits 9 —
// cannot be produced by a current bus, which serves every route; it is pinned
// by client/transport_test.go against the server's catch-all body.

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

type conv404ErrorDoc struct {
	OK       bool   `json:"ok"`
	Error    string `json:"error"`
	Kind     string `json:"kind"`
	Status   int    `json:"status"`
	ExitCode int    `json:"exit_code"`
}

type conv404CreateDoc struct {
	OK             bool   `json:"ok"`
	ConversationID string `json:"conversation_id"`
}

func TestConversationApplicationNotFoundIsRefusedNotVersionSkew(t *testing.T) {
	repo := repoRoot(t)
	base := t.TempDir()
	port := freePorts(t, 1)[0]

	bs := &bus{
		name:    "conv404",
		root:    filepath.Join(base, "bus"),
		listen:  fmt.Sprintf("127.0.0.1:%d", port),
		url:     fmt.Sprintf("https://127.0.0.1:%d", port),
		runDir:  filepath.Join(base, "bus", "run"),
		dataDir: filepath.Join(base, "bus", "data"),
	}
	bs.server = filepath.Join(bs.runDir, "bin", "agent-bus")
	mustMkdir(t, bs.runDir)
	mustMkdir(t, bs.dataDir)

	f := &fixture{repo: repo}
	binDir := filepath.Join(base, "bin")
	mustMkdir(t, binDir)
	f.ctl = filepath.Join(binDir, "agent-busctl")
	build := exec.Command("go", "build", "-o", f.ctl, "./cmd/agent-busctl")
	build.Dir = repo
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("BLOCKED: could not build cmd/agent-busctl: %v\n%s", err, out)
	}

	t.Cleanup(func() { _ = f.serve(t, bs, "stop") })
	// First start mints the bus identity and certificate; invites are minted
	// offline on the stopped data dir, as in setup().
	f.mustServe(t, bs, "start")
	f.mustServe(t, bs, "stop")

	enrolOne := func(name string) agent {
		raw := mustRun(t, "invite mint for "+name, nil, bs.server,
			"invite", "mint", "-data-dir", bs.dataDir, "-bus-address", bs.url,
			"-label", name, "-json")
		var inv inviteDoc
		decode(t, "invite mint for "+name, raw, &inv)
		if !inv.OK || inv.BusID == "" {
			t.Fatalf("invite mint for %s returned an unusable document: %s", name, raw)
		}
		dir := filepath.Join(base, "identity-"+name)
		mustMkdir(t, dir)
		path := filepath.Join(dir, "invite.json")
		if err := os.WriteFile(path, []byte(strings.TrimSpace(raw)+"\n"), 0o600); err != nil {
			t.Fatalf("writing invite: %v", err)
		}
		return agent{identity: dir, id: path} // id filled after enrol
	}
	pending := map[string]agent{}
	for _, n := range []string{"conv404-creator", "conv404-member", "conv404-outsider"} {
		pending[n] = enrolOne(n)
	}
	f.mustServe(t, bs, "start")

	enrolled := map[string]agent{}
	for n, a := range pending {
		raw := mustRun(t, "enrol "+n, nil, f.ctl,
			"--identity", a.identity, "--json", "enrol", "--invite-file", a.id, "--name", n)
		var doc enrolDoc
		decode(t, "enrol "+n, raw, &doc)
		if !doc.OK || doc.AgentID == "" {
			t.Fatalf("enrol %s returned an unusable document: %s", n, raw)
		}
		enrolled[n] = agent{identity: a.identity, id: doc.AgentID}
	}
	creator, member, outsider := enrolled["conv404-creator"], enrolled["conv404-member"], enrolled["conv404-outsider"]

	raw := f.mustCtl(t, "conversation create", creator,
		"--json", "conversation", "create", "--recipient", member.id)
	var conv conv404CreateDoc
	decode(t, "conversation create", raw, &conv)
	if !conv.OK || conv.ConversationID == "" {
		t.Fatalf("conversation create returned an unusable document: %s", raw)
	}

	// Positive control: the routes exist and work for an authorised caller, so
	// a 404 below cannot be a missing route.
	f.mustCtl(t, "conversation send by a member", member,
		"--json", "conversation", "send", conv.ConversationID, "--body", "conv404 control")

	cases := []struct {
		name string
		who  agent
		args []string
	}{
		{"send by a non-member", outsider,
			[]string{"--json", "conversation", "send", conv.ConversationID, "--body", "conv404 probe"}},
		{"members set by a non-creator", member,
			[]string{"--json", "conversation", "members", "set", conv.ConversationID, "--recipient", outsider.id}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := f.ctlRun(t, tc.who, tc.args...)
			if res.code != 7 {
				t.Fatalf("exit = %d, want 7 (the bus refused it); a 404 carrying the bus's own reason is not version skew (9)\nstdout:\n%s\nstderr:\n%s",
					res.code, res.stdout, res.stderr)
			}
			var doc conv404ErrorDoc
			if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &doc); err != nil {
				t.Fatalf("--json failure output is not one JSON object: %v\nstdout:\n%s\nstderr:\n%s", err, res.stdout, res.stderr)
			}
			if doc.OK || doc.Kind != "rejected" || doc.Status != 404 || doc.ExitCode != 7 {
				t.Fatalf("failure document = %+v, want ok=false kind=rejected status=404 exit_code=7", doc)
			}
			if !strings.Contains(doc.Error, "conversation not found") {
				t.Fatalf("error = %q, want the bus's own reason \"conversation not found\" carried through", doc.Error)
			}
			if strings.Contains(doc.Error, "has no route") {
				t.Fatalf("error = %q still claims the bus has no route", doc.Error)
			}
		})
	}
}
