package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
)

// SIGN-9-FU-OWNBUS-CASE-REFUSAL: every user-entered peer id in `trust show`,
// `trust remove` and `trust add` (both forms) is refused with exit 2 and the
// correct spelling when it is this identity's bus in another letter case, or
// when the trust store already holds the id under a different letter case.
// Nothing is fetched, read from a pin, or written, and no pin or tombstone
// file is ever named by the caller's casing.

// trustCaseNames lists every file name under the trust store and its
// tombstone directory, so a test can assert that no name differs from the
// minted id by letter case alone.
func trustCaseNames(t *testing.T, bus *stubBus) []string {
	t.Helper()
	dir := filepath.Join(bus.Dir, client.TrustedKeysDirName)
	var names []string
	for _, d := range []string{dir, filepath.Join(dir, client.TrustTombstoneDirName)} {
		entries, err := os.ReadDir(d)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, e := range entries {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestTrustOwnBusIDCaseRefusedEverywhere(t *testing.T) {
	busPub, busPriv := kbCLIKey(t)
	busB64 := base64.StdEncoding.EncodeToString(busPub)
	msgPub, _ := kbCLIKey(t)
	key := base64.StdEncoding.EncodeToString(msgPub)
	fp := client.MessagingKeyFingerprint(msgPub)
	otherPub, _ := kbCLIKey(t)
	otherKey := base64.StdEncoding.EncodeToString(otherPub)
	otherFP := client.MessagingKeyFingerprint(otherPub)

	ringOf := func(bus *stubBus) *client.DirKeyRing {
		return client.NewDirKeyRing(filepath.Join(bus.Dir, client.TrustedKeysDirName))
	}
	// refused asserts exit 2, the "did you mean <want>?" hint in both the
	// --json failure object and the human stderr, and no key-bundle request.
	refused := func(t *testing.T, bus *stubBus, want string, args ...string) {
		t.Helper()
		res := bus.run(t, "", false, false, append(args, "--json")...)
		if res.Code != client.ExitUsage {
			t.Fatalf("%v: exit %d, want 2; %s %s", args, res.Code, res.Stdout, res.Stderr)
		}
		m := trustDecode(t, res.Stdout)
		text, _ := m["error"].(string)
		rem, _ := m["remedy"].(string)
		if !strings.Contains(text+" "+rem, "did you mean "+want+"?") {
			t.Fatalf("%v: refusal %q / %q does not name %s", args, text, rem, want)
		}
		human := bus.run(t, "", false, false, args...)
		if human.Code != client.ExitUsage || !strings.Contains(human.Stderr, "did you mean "+want+"?") {
			t.Fatalf("%v human: exit %d stderr %s", args, human.Code, human.Stderr)
		}
		if n := len(bus.calls(keyBundleRoute)); n != 0 {
			t.Fatalf("%v: %d key-bundle requests; the id must be refused before any request", args, n)
		}
	}
	// noCaseVariantFiles asserts every trust-store file name is either the
	// minted spelling of one of ids or unrelated to them.
	noCaseVariantFiles := func(t *testing.T, bus *stubBus, ids ...string) {
		t.Helper()
		for _, name := range trustCaseNames(t, bus) {
			stem := strings.TrimSuffix(strings.TrimSuffix(name, ".pub"), ".fpr")
			for _, id := range ids {
				if stem != id && strings.EqualFold(stem, id) {
					t.Fatalf("trust store file %q is %s in another letter case", name, id)
				}
			}
		}
	}

	for _, mixed := range []string{"BUS-X.peer-2", "Bus-X.peer-2", "bus-X.peer-2"} {
		mixed := mixed
		t.Run("own bus "+mixed, func(t *testing.T) {
			t.Run("show unpinned", func(t *testing.T) {
				bus := kbCLIBus(t, busB64, busPriv, msgPub)
				refused(t, bus, kbCLIPeer, "trust", "show", mixed)
			})
			t.Run("show pinned", func(t *testing.T) {
				bus := kbCLIBus(t, busB64, busPriv, msgPub)
				if _, err := ringOf(bus).PinIfAbsent(kbCLIPeer, msgPub); err != nil {
					t.Fatal(err)
				}
				refused(t, bus, kbCLIPeer, "trust", "show", mixed)
			})
			t.Run("show removed", func(t *testing.T) {
				bus := kbCLIBus(t, busB64, busPriv, msgPub)
				if _, err := ringOf(bus).PinIfAbsent(kbCLIPeer, msgPub); err != nil {
					t.Fatal(err)
				}
				if r := bus.run(t, "", false, false, "trust", "remove", kbCLIPeer); r.Code != 0 {
					t.Fatalf("remove: exit %d %s", r.Code, r.Stderr)
				}
				refused(t, bus, kbCLIPeer, "trust", "show", mixed)
				noCaseVariantFiles(t, bus, kbCLIPeer)
			})
			t.Run("remove pinned leaves the pin and writes no tombstone", func(t *testing.T) {
				bus := kbCLIBus(t, busB64, busPriv, msgPub)
				if _, err := ringOf(bus).PinIfAbsent(kbCLIPeer, msgPub); err != nil {
					t.Fatal(err)
				}
				refused(t, bus, kbCLIPeer, "trust", "remove", mixed)
				if got, err := ringOf(bus).MessagingKey(kbCLIPeer); err != nil || !got.Equal(msgPub) {
					t.Fatalf("the pin was touched: %x %v", got, err)
				}
				if tombs, err := ringOf(bus).Tombstones(); err != nil || len(tombs) != 0 {
					t.Fatalf("tombstones %v (err %v); none may be written", tombs, err)
				}
				noCaseVariantFiles(t, bus, kbCLIPeer)
			})
			t.Run("add --fingerprint pins nothing", func(t *testing.T) {
				bus := kbCLIBus(t, busB64, busPriv, msgPub)
				refused(t, bus, kbCLIPeer, "trust", "add", mixed, "--fingerprint", fp)
				if keys, err := ringOf(bus).List(); err != nil || len(keys) != 0 {
					t.Fatalf("pinned %v (err %v)", keys, err)
				}
			})
			t.Run("add --public-key pins nothing", func(t *testing.T) {
				bus := kbCLIBus(t, busB64, busPriv, msgPub)
				refused(t, bus, kbCLIPeer, "trust", "add", mixed, "--public-key", key, "--fingerprint", fp)
				if keys, err := ringOf(bus).List(); err != nil || len(keys) != 0 {
					t.Fatalf("pinned %v (err %v)", keys, err)
				}
			})
		})
	}

	// The exact own-bus spelling still works.
	t.Run("own bus exact spelling is accepted", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if _, err := ringOf(bus).PinIfAbsent(kbCLIPeer, msgPub); err != nil {
			t.Fatal(err)
		}
		if r := bus.run(t, "", false, false, "trust", "show", kbCLIPeer); r.Code != 0 {
			t.Fatalf("show: exit %d %s", r.Code, r.Stderr)
		}
		if r := bus.run(t, "", false, false, "trust", "remove", kbCLIPeer); r.Code != 0 {
			t.Fatalf("remove: exit %d %s", r.Code, r.Stderr)
		}
	})

	// Cross-bus: the only known spelling is one the store already holds.
	const xmixed = "BUS-O.carol-1" // xbusCLIPeer is bus-o.carol-1
	t.Run("cross bus id held under another case", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if r := bus.run(t, "", false, false, "trust", "add", xbusCLIPeer, "--public-key", key, "--fingerprint", fp); r.Code != 0 {
			t.Fatalf("add: exit %d %s", r.Code, r.Stderr)
		}
		refused(t, bus, xbusCLIPeer, "trust", "add", xmixed, "--public-key", otherKey, "--fingerprint", otherFP)
		refused(t, bus, xbusCLIPeer, "trust", "show", xmixed)
		refused(t, bus, xbusCLIPeer, "trust", "remove", xmixed)
		if got, err := ringOf(bus).MessagingKey(xbusCLIPeer); err != nil || !got.Equal(msgPub) {
			t.Fatalf("the pin was touched: %x %v", got, err)
		}
		noCaseVariantFiles(t, bus, xbusCLIPeer)

		// After a remove only the tombstone holds the spelling.
		if r := bus.run(t, "", false, false, "trust", "remove", xbusCLIPeer); r.Code != 0 {
			t.Fatalf("remove: exit %d %s", r.Code, r.Stderr)
		}
		refused(t, bus, xbusCLIPeer, "trust", "add", xmixed, "--public-key", otherKey, "--fingerprint", otherFP)
		refused(t, bus, xbusCLIPeer, "trust", "show", xmixed)
		noCaseVariantFiles(t, bus, xbusCLIPeer)
	})

	// DECISIONS: a cross-bus id the store does not hold under any case is
	// taken as given. No local source knows its minted case, and BusIDPattern
	// admits upper case, so a mixed-case bus id can be genuine.
	t.Run("cross bus id unknown in any case is taken as given", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		res := bus.run(t, "", false, false, "trust", "add", xmixed, "--public-key", key, "--fingerprint", fp, "--json")
		if res.Code != 0 {
			t.Fatalf("exit %d %s %s", res.Code, res.Stdout, res.Stderr)
		}
		if got, err := ringOf(bus).MessagingKey(xmixed); err != nil || !got.Equal(msgPub) {
			t.Fatalf("pinned %x err %v", got, err)
		}
	})

	// An own-bus entry held in the wrong case (written by older code or by
	// hand) can still be shown and removed under that exact spelling, is
	// never suggested, and does not block the correct spelling. Add still
	// refuses the wrong case. Reviewer finding, SIGN-9-FU-OWNBUS-CASE-REFUSAL.
	const legacy = "BUS-X.peer-2"
	notRefused := func(t *testing.T, bus *stubBus, args ...string) cliResult {
		t.Helper()
		res := bus.run(t, "", false, false, append(args, "--json")...)
		if res.Code == client.ExitUsage || strings.Contains(res.Stdout, "did you mean") {
			t.Fatalf("%v: refused (exit %d): %s %s", args, res.Code, res.Stdout, res.Stderr)
		}
		return res
	}
	t.Run("legacy own-bus pin in the wrong case", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if err := ringOf(bus).Trust(legacy, otherPub); err != nil {
			t.Fatal(err)
		}
		refused(t, bus, kbCLIPeer, "trust", "add", legacy, "--fingerprint", fp)
		refused(t, bus, kbCLIPeer, "trust", "add", legacy, "--public-key", key, "--fingerprint", fp)
		if r := notRefused(t, bus, "trust", "show", legacy); r.Code != 0 || trustDecode(t, r.Stdout)["fingerprint"] != otherFP {
			t.Fatalf("show legacy: exit %d %s", r.Code, r.Stdout)
		}
		notRefused(t, bus, "trust", "show", kbCLIPeer)
		if r := notRefused(t, bus, "trust", "add", kbCLIPeer, "--fingerprint", fp); r.Code != 0 {
			t.Fatalf("add correct spelling: exit %d %s", r.Code, r.Stdout)
		}
		if r := notRefused(t, bus, "trust", "remove", legacy); r.Code != 0 || trustDecode(t, r.Stdout)["removed"] != true {
			t.Fatalf("remove legacy: exit %d %s", r.Code, r.Stdout)
		}
		if got, err := ringOf(bus).MessagingKey(kbCLIPeer); err != nil || !got.Equal(msgPub) {
			t.Fatalf("correct-spelling pin %x err %v", got, err)
		}
	})
	t.Run("legacy own-bus tombstone in the wrong case", func(t *testing.T) {
		bus := kbCLIBus(t, busB64, busPriv, msgPub)
		if err := ringOf(bus).Trust(legacy, otherPub); err != nil {
			t.Fatal(err)
		}
		if _, _, err := ringOf(bus).Remove(legacy); err != nil {
			t.Fatal(err)
		}
		refused(t, bus, kbCLIPeer, "trust", "add", legacy, "--fingerprint", fp)
		if r := notRefused(t, bus, "trust", "show", legacy); r.Code != 0 || trustDecode(t, r.Stdout)["removed_before"] != true {
			t.Fatalf("show legacy tombstone: exit %d %s", r.Code, r.Stdout)
		}
		notRefused(t, bus, "trust", "remove", kbCLIPeer)
		notRefused(t, bus, "trust", "show", kbCLIPeer)
		if r := notRefused(t, bus, "trust", "add", kbCLIPeer, "--fingerprint", fp); r.Code != 0 {
			t.Fatalf("add correct spelling: exit %d %s", r.Code, r.Stdout)
		}
	})
}
