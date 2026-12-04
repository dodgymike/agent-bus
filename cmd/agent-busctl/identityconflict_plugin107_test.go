package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// PLUGIN-107: the plain-command refusal for a conflicting identity variable
// carried the variable's raw value and both store paths. The trust skill shows
// that JSON error to the model, so the refusal is now path-free everywhere.

func TestPlugin107PlainRefusalHasNoPath(t *testing.T) {
	f := newPlugin85Fixture(t)
	for name, args := range map[string][]string{
		"json":  {"--project-scope", f.proj, "whoami", "--json"},
		"human": {"--project-scope", f.proj, "whoami"},
	} {
		t.Run(name, func(t *testing.T) {
			res := f.run(t, "", args...)
			if res.Code != client.ExitUsage {
				t.Fatalf("exit %d, want %d; stdout=%q stderr=%q", res.Code, client.ExitUsage, res.Stdout, res.Stderr)
			}
			out := res.Stdout + res.Stderr
			if !strings.Contains(out, "names a different store") {
				t.Fatalf("output does not report the conflict: %q", out)
			}
			f.assertNoPath(t, "plain refusal", out)
		})
	}
}

func TestPlugin107RefusalKeepsSentinelAndKind(t *testing.T) {
	f := newPlugin85Fixture(t)
	g := &globals{}
	g.projectScope.set = true
	g.projectScope.val = f.proj
	e := &cliEnv{g: g, lookupEnv: f.env}
	_, err := e.resolveIdentityDir()
	if !errors.Is(err, errIdentityConflict) {
		t.Fatalf("err = %v, want errIdentityConflict", err)
	}
	var ce *client.Error
	if !errors.As(err, &ce) || ce.Kind != client.KindUsage {
		t.Fatalf("err = %#v, want a usage client.Error", err)
	}
	f.assertNoPath(t, "Message", ce.Message)
	f.assertNoPath(t, "Remedy", ce.Remedy)
	f.assertNoPath(t, "Error()", err.Error())
}
