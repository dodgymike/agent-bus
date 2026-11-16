package client

// PLUGIN-70: the wake allowlist is keyed to the trusted messaging key pinned
// when an entry was added, not to the bus-asserted sender id alone.

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const keyedSender = "bus-x.alice-1"

// keyedOtherKey is a second, deterministic key for keyedSender: what the
// sender would hold after a re-enrolment, or what a lying bus would sign with.
func keyedOtherKey() (ed25519.PublicKey, ed25519.PrivateKey) {
	seed := sha256.Sum256([]byte("PLUGIN-70 other key"))
	priv := ed25519.NewKeyFromSeed(seed[:])
	return priv.Public().(ed25519.PublicKey), priv
}

// keyedSignWith returns m signed by priv instead of the sender's stub key.
func keyedSignWith(t *testing.T, m Message, priv ed25519.PrivateKey) Message {
	t.Helper()
	sm, err := m.signingMessage()
	if err != nil {
		t.Fatalf("signingMessage: %v", err)
	}
	raw, err := signSignedMessage(priv, sm)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	m.Signature = base64.StdEncoding.EncodeToString(raw)
	return m
}

func keyedRing(s *Store) *DirKeyRing {
	return NewDirKeyRing(filepath.Join(s.Dir(), TrustedKeysDirName))
}

func keyedDecide(t *testing.T, s *Store, m Message) SenderDecision {
	t.Helper()
	p, err := s.LoadSenderPolicy()
	if err != nil {
		t.Fatalf("LoadSenderPolicy: %v", err)
	}
	return p.Decide(m)
}

func wantDecision(t *testing.T, what string, d SenderDecision, wake bool, reason SenderReason) {
	t.Helper()
	if d.Wake != wake || d.Reason != reason {
		t.Fatalf("%s: Decide = wake %v reason %q, want wake %v reason %q", what, d.Wake, d.Reason, wake, reason)
	}
	if wake != (d.Verdict == SenderWake) {
		t.Fatalf("%s: verdict %q disagrees with wake %v", what, d.Verdict, wake)
	}
}

func TestSenderPolicyKeyedToTrustedKey(t *testing.T) {
	pubA, _ := stubSenderKey(keyedSender)
	pubB, privB := keyedOtherKey()
	fpA, fpB := MessagingKeyFingerprint(pubA), MessagingKeyFingerprint(pubB)
	msgA := stubMessage(7, keyedSender, "hello") // signed with key A

	t.Run("add refused without a pinned key", func(t *testing.T) {
		s := senderPolicyStore(t)
		_, _, err := s.AddAllowedSender(keyedSender)
		wantKind(t, err, KindConfig)
		var e *Error
		errors.As(err, &e)
		if !strings.Contains(e.Remedy, "trust add") || !strings.Contains(e.Remedy, "/agent-bus:trust") {
			t.Fatalf("remedy must name `trust add` and /agent-bus:trust, got %q", e.Remedy)
		}
		if _, err := os.Stat(filepath.Join(s.Dir(), senderPolicyFileName)); !os.IsNotExist(err) {
			t.Fatalf("a refused add must not write the policy file (stat err %v)", err)
		}
	})

	t.Run("entry records the pinned fingerprint and wakes only for that key", func(t *testing.T) {
		s := senderPolicyStore(t)
		if _, err := keyedRing(s).PinIfAbsent(keyedSender, pubA); err != nil {
			t.Fatal(err)
		}
		p, res, err := s.AddAllowedSender(keyedSender)
		if err != nil || res.Outcome != SenderAddAdded || res.Fingerprint != fpA {
			t.Fatalf("AddAllowedSender = %+v, %v; want added with %s", res, err, fpA)
		}
		es := p.Entries()
		if len(es) != 1 || es[0].ID != keyedSender || es[0].Fingerprint != fpA || es[0].State != SenderEntryKeyed {
			t.Fatalf("Entries = %+v", es)
		}
		raw, _ := os.ReadFile(filepath.Join(s.Dir(), senderPolicyFileName))
		if !strings.Contains(string(raw), fpA) {
			t.Fatalf("on-disk entry does not record the fingerprint: %s", raw)
		}

		wantDecision(t, "verified, pinned key A", keyedDecide(t, s, msgA), true, SenderReasonAllowed)

		// A message for the same id signed by another key (key_changed on
		// the read path) or not signed at all never wakes.
		wantDecision(t, "signed by key B", keyedDecide(t, s, keyedSignWith(t, msgA, privB)), false, SenderReasonNotVerified)
		unsigned := msgA
		unsigned.Signature = ""
		wantDecision(t, "unsigned", keyedDecide(t, s, unsigned), false, SenderReasonNotVerified)
		tampered := msgA
		tampered.Body = []byte("HELLO")
		wantDecision(t, "body changed after signing", keyedDecide(t, s, tampered), false, SenderReasonNotVerified)

		// Pin removed since the entry was added: no wake.
		if _, _, err := keyedRing(s).Remove(keyedSender); err != nil {
			t.Fatal(err)
		}
		wantDecision(t, "pin removed", keyedDecide(t, s, msgA), false, SenderReasonNoPinnedKey)
		pl, _ := s.LoadSenderPolicy()
		if es := pl.Entries(); es[0].State != SenderEntryNoPinnedKey {
			t.Fatalf("state after pin removal = %q", es[0].State)
		}

		// Pin changed to B: the entry still names A, so even a message
		// that verifies under the new pin does not wake.
		if _, err := keyedRing(s).PinIfAbsent(keyedSender, pubB); err != nil {
			t.Fatal(err)
		}
		msgB := keyedSignWith(t, msgA, privB)
		d := keyedDecide(t, s, msgB)
		wantDecision(t, "pin changed to B", d, false, SenderReasonPinMismatch)
		if d.EntryFingerprint != fpA || d.PinnedFingerprint != fpB {
			t.Fatalf("pin-mismatch fingerprints = %q / %q, want %q / %q", d.EntryFingerprint, d.PinnedFingerprint, fpA, fpB)
		}
		wantDecision(t, "pin changed to B, message signed by A", keyedDecide(t, s, msgA), false, SenderReasonPinMismatch)

		// Re-adding is the explicit act that binds the entry to B.
		_, res, err = s.AddAllowedSender(keyedSender)
		if err != nil || res.Outcome != SenderAddRebound || res.Fingerprint != fpB || res.PreviousFingerprint != fpA {
			t.Fatalf("re-add = %+v, %v; want rebound %s -> %s", res, err, fpA, fpB)
		}
		wantDecision(t, "re-added for B", keyedDecide(t, s, msgB), true, SenderReasonAllowed)
		wantDecision(t, "re-added for B, message signed by A", keyedDecide(t, s, msgA), false, SenderReasonNotVerified)
		if _, res, _ = s.AddAllowedSender(keyedSender); res.Outcome != SenderAddUnchanged {
			t.Fatalf("second re-add outcome %q, want unchanged", res.Outcome)
		}
	})

	t.Run("older entries without a fingerprint never wake and are reported", func(t *testing.T) {
		s := senderPolicyStore(t)
		if _, err := keyedRing(s).PinIfAbsent(keyedSender, pubA); err != nil {
			t.Fatal(err)
		}
		legacy := `{"allowed":["` + keyedSender + `"]}`
		if err := os.WriteFile(filepath.Join(s.Dir(), senderPolicyFileName), []byte(legacy), 0o600); err != nil {
			t.Fatal(err)
		}
		p, err := s.LoadSenderPolicy()
		if err != nil {
			t.Fatalf("an older file must still load: %v", err)
		}
		if len(p.Allowed()) != 0 {
			t.Fatalf("an unkeyed entry must not count as allowed: %v", p.Allowed())
		}
		es := p.Entries()
		if len(es) != 1 || es[0].State != SenderEntryNeedsReAdd || es[0].Fingerprint != "" {
			t.Fatalf("Entries = %+v, want one needs-re-add entry", es)
		}
		// The key IS pinned now, and the message verifies under it, but the
		// entry was never bound to it, so it is not silently bound now.
		wantDecision(t, "unkeyed entry", p.Decide(msgA), false, SenderReasonEntryUnkeyed)

		_, res, err := s.AddAllowedSender(keyedSender)
		if err != nil || res.Outcome != SenderAddMigrated || res.Fingerprint != fpA {
			t.Fatalf("re-add of an unkeyed entry = %+v, %v; want migrated", res, err)
		}
		wantDecision(t, "after re-add", keyedDecide(t, s, msgA), true, SenderReasonAllowed)
		raw, _ := os.ReadFile(filepath.Join(s.Dir(), senderPolicyFileName))
		if strings.Contains(string(raw), `"allowed"`) {
			t.Fatalf("the migrated id is still in the unkeyed list: %s", raw)
		}
	})

	t.Run("a damaged pin does not wake", func(t *testing.T) {
		s := senderPolicyStore(t)
		if _, err := keyedRing(s).PinIfAbsent(keyedSender, pubA); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.AddAllowedSender(keyedSender); err != nil {
			t.Fatal(err)
		}
		pin := filepath.Join(s.Dir(), TrustedKeysDirName, keyedSender+".pub")
		if err := os.WriteFile(pin, []byte("not base64!\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		wantDecision(t, "damaged pin", keyedDecide(t, s, msgA), false, SenderReasonPinUnreadable)
		pl, _ := s.LoadSenderPolicy()
		if es := pl.Entries(); es[0].State != SenderEntryPinUnreadable {
			t.Fatalf("state with a damaged pin = %q", es[0].State)
		}
	})

	t.Run("a damaged fingerprint is a damaged file", func(t *testing.T) {
		s := senderPolicyStore(t)
		for _, doc := range []string{
			`{"entries":[{"id":"` + keyedSender + `","fingerprint":""}]}`,
			`{"entries":[{"id":"` + keyedSender + `","fingerprint":"` + strings.ToUpper(fpA) + `"}]}`,
			`{"entries":[{"id":"` + keyedSender + `","fingerprint":"` + fpA + `"}],"allowed":["` + keyedSender + `"]}`,
		} {
			if err := os.WriteFile(filepath.Join(s.Dir(), senderPolicyFileName), []byte(doc), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := s.LoadSenderPolicy()
			wantKind(t, err, KindConfig)
		}
	})

	t.Run("only messages Read verified reach Decide, and they wake", func(t *testing.T) {
		const stranger = "bus-x.carol-3"
		forged := keyedSignWith(t, stubMessage(8, keyedSender, "forged"), privB)
		unknown := stubMessage(9, stranger, "who am i")
		served := []Message{msgA, forged, unknown}
		b, c, _ := kcBus(t, "", served, func(w http.ResponseWriter, _ string) { http.NotFound(w, nil) })
		s, err := OpenStore(b.Dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := kcRing(b).PinIfAbsent(keyedSender, pubA); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.AddAllowedSender(keyedSender); err != nil {
			t.Fatal(err)
		}
		batch, err := c.Read(context.Background(), ReadOptions{})
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		if len(batch.Messages) != 1 || batch.Messages[0].MessageID != msgA.MessageID {
			t.Fatalf("delivered %+v, want only %s", batch.Messages, msgA.MessageID)
		}
		if len(batch.Rejected) != 1 || len(batch.Quarantined) != 1 {
			t.Fatalf("rejected %d quarantined %d, want 1 and 1", len(batch.Rejected), len(batch.Quarantined))
		}
		p, err := c.LoadSenderPolicy()
		if err != nil {
			t.Fatal(err)
		}
		wantDecision(t, "verified message from the keyed entry", p.Decide(batch.Messages[0]), true, SenderReasonAllowed)
		// Even handed directly to Decide, the rejected and quarantined
		// messages do not wake.
		wantDecision(t, "forged (rejected on read)", p.Decide(forged), false, SenderReasonNotVerified)
		wantDecision(t, "unknown sender (quarantined on read)", p.Decide(unknown), false, SenderReasonNotAllowed)
	})
}
