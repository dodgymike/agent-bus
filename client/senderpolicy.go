package client

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// senderPolicyFileName is the allowlist document inside an identity store
// directory.
const senderPolicyFileName = "sender-policy.json"

// maxAllowedSenders bounds the list (keyed and older unkeyed entries
// together), and therefore the file and the per-message lookup.
const maxAllowedSenders = 1024

// maxSenderPolicyFileBytes bounds the read. 1024 entries of at most 256 bytes
// of id plus a 64-character fingerprint and JSON framing fit inside it.
const maxSenderPolicyFileBytes = 1 << 20

// senderPolicyFile gives the policy its own lock, temp-file stem and error
// nouns (see storeFile). Its own lock means editing the list never contends
// with enrolment, the cursor or the session claim.
var senderPolicyFile = storeFile{
	op:       "sender-policy",
	name:     senderPolicyFileName,
	lockName: senderPolicyFileName + ".lock",
	what:     "the sender allowlist",
	lockWhat: "the sender allowlist lock",
	busyWhat: "the sender allowlist",
}

// senderPolicyDoc is the on-disk shape.
//
// Entries (PLUGIN-70) are the keyed entries: an id and the fingerprint of the
// messaging key pinned for it when it was added. Allowed is the format before
// PLUGIN-70: bare ids with no fingerprint. It is still READ, so an older file
// loads, but those ids never wake (SenderReasonEntryUnkeyed) and are reported
// as needing a re-add. Nothing new is written to it; a re-add moves the id to
// Entries, and remove deletes it. Both lists are sorted, unique and disjoint.
//
// An older binary reading a file that has Entries refuses it as damaged
// (DisallowUnknownFields), so it wakes nobody and does not overwrite it.
type senderPolicyDoc struct {
	Allowed []string               `json:"allowed,omitempty"`
	Entries []senderPolicyEntryDoc `json:"entries,omitempty"`
}

type senderPolicyEntryDoc struct {
	ID          string `json:"id"`
	Fingerprint string `json:"fingerprint"`
}

// SenderPolicy is a loaded sender allowlist: the senders that may WAKE this
// agent (PLUGIN-25, plan decision D7). The zero value is the default policy:
// an empty list that wakes nobody. It is a snapshot of the list; it does not
// see later edits. The trust store, by contrast, is read on every Decide, so
// a pin removed or changed after the load stops wakes at once.
//
// # What it gates, and what it does not
//
// D7: every message from an enrolled sender is delivered, labelled with its
// sender; the allowlist gates WAKE only. So this policy never filters Read,
// Watch or Inbox. A caller that is deciding whether to wake an idle session
// asks Decide; a sender not on the list yields a metadata-only signal (count
// and sender id) and no wake. The decision never carries a message body.
//
// # Off by default
//
// A store with no policy file has an EMPTY list, and an empty list wakes
// nobody. There is no separate "enabled" switch: adding the first sender is
// what turns wake on, and removing the last turns it off.
//
// # Keyed to the pinned messaging key, not to the bus-asserted id (PLUGIN-70)
//
// Message.From is asserted by the bus. Each entry therefore records the
// fingerprint (MessagingKeyFingerprint) of the messaging key pinned in the
// trust store for that id WHEN THE ENTRY WAS ADDED, and adding an id with no
// pinned key is refused. Decide wakes only when, at decision time:
//
//   - the sender has a keyed entry;
//   - the trust store still pins a key for the sender, and its fingerprint
//     equals the entry's (a pin removed or changed since the add does not
//     wake: SenderReasonNoPinnedKey, SenderReasonPinMismatch); and
//   - the message's signature verifies under that pinned key
//     (verifySignedMessage). Read has already checked this for every message
//     in Batch.Messages (SIGN-9); Decide checks it again against the key it
//     just compared, so a message whose signature failed on Read (key_changed
//     included), one quarantined (a new sender), or one verified under a pin
//     that has since been replaced, never wakes. Decide repeats ONLY the
//     signature check: Read's other refusals (for example the own-bus
//     correlation-key replay check in verifyReceivedMessageKey) are not
//     repeated, so pass only messages from Batch.Messages.
//
// A wake therefore means "the holder of the key the user approved, and bound
// to this entry, signed this message". The pin is still only as good as its
// approval: one approved without comparing the fingerprint with the sender
// out of band proves only that the bus chose the key (DECISIONS.md
// 2026-11-15 "Sender trust", residual risk).
//
// # Ids are refused, never normalised
//
// Every entry is a fully-qualified `<bus-id>.<agent-id>` (invariant 2). A
// shortened id ("alice") or a padded one (" bus1.alice") is REFUSED with a
// usage error. It is not trimmed or completed: a normalised entry would match
// an id the operator did not type, and an entry that cannot match anything
// gives a false sense of having allowed someone. Matching in Decide is exact
// byte equality, so a padded From never matches either.
//
// # Scope
//
// The list is per identity STORE, not per identity. That is unambiguous
// because every entry names its bus.
type SenderPolicy struct {
	keyed  []senderPolicyEntryDoc // sorted by ID, unique, every entry validated
	legacy []string               // sorted, unique, disjoint from keyed
	ring   KeyRing                // the trust store Decide reads; nil trusts nobody
}

// SenderEntryState is the state of one allowlist entry against the trust
// store, as Entries reports it. The values are stable.
type SenderEntryState string

const (
	// SenderEntryKeyed: the pinned key's fingerprint equals the entry's; the
	// sender's verified messages wake.
	SenderEntryKeyed SenderEntryState = "keyed"
	// SenderEntryNeedsReAdd: an entry from before PLUGIN-70 with no
	// fingerprint. It never wakes; re-add it after checking the pin.
	SenderEntryNeedsReAdd SenderEntryState = "needs-re-add"
	// SenderEntryNoPinnedKey: the pin was removed since the entry was added.
	SenderEntryNoPinnedKey SenderEntryState = "no-pinned-key"
	// SenderEntryPinMismatch: the pin was changed since the entry was added.
	SenderEntryPinMismatch SenderEntryState = "pin-mismatch"
	// SenderEntryPinUnreadable: the pin file cannot be read or is damaged.
	SenderEntryPinUnreadable SenderEntryState = "pin-unreadable"
)

// SenderPolicyEntry is one allowlist entry as Entries reports it.
type SenderPolicyEntry struct {
	// ID is the fully-qualified sender id.
	ID string `json:"id"`
	// Fingerprint is the fingerprint recorded when the entry was added, or ""
	// for an entry from before PLUGIN-70.
	Fingerprint string `json:"fingerprint"`
	// State compares the entry with the trust store at the time Entries ran.
	State SenderEntryState `json:"state"`
	// PinnedFingerprint is the fingerprint pinned now when it differs from
	// Fingerprint (State pin-mismatch); otherwise "".
	PinnedFingerprint string `json:"pinned_fingerprint,omitempty"`
}

// SenderVerdict is what a caller does with one message.
type SenderVerdict string

const (
	// SenderWake: the sender is on the allowlist; the message may wake the
	// session.
	SenderWake SenderVerdict = "wake"
	// SenderMetadataOnly: do not wake; surface metadata only (count and
	// sender id), never the body.
	SenderMetadataOnly SenderVerdict = "metadata-only"
)

// SenderReason says why Decide reached its verdict. The values are stable.
type SenderReason string

const (
	// SenderReasonAllowed: From has a keyed entry, the pin matches it, and
	// the message verifies under the pin.
	SenderReasonAllowed SenderReason = "allowed"
	// SenderReasonAllowlistEmpty: the list is empty, the default; nobody wakes.
	SenderReasonAllowlistEmpty SenderReason = "allowlist-empty"
	// SenderReasonNotAllowed: From is well formed and not on the list.
	SenderReasonNotAllowed SenderReason = "not-allowed"
	// SenderReasonSenderMalformed: From is not a fully-qualified id, so it
	// names nobody and cannot be allowed.
	SenderReasonSenderMalformed SenderReason = "sender-malformed"
	// SenderReasonEntryUnkeyed: From is on the list only as an entry from
	// before PLUGIN-70, with no fingerprint. It is never bound to whatever
	// key is pinned now; the operator re-adds it.
	SenderReasonEntryUnkeyed SenderReason = "entry-unkeyed"
	// SenderReasonNoPinnedKey: From has a keyed entry, but no key is pinned
	// for it now (the pin was removed since the entry was added).
	SenderReasonNoPinnedKey SenderReason = "no-pinned-key"
	// SenderReasonPinMismatch: the key pinned for From now is not the one the
	// entry was added for (the pin was changed since).
	SenderReasonPinMismatch SenderReason = "pin-mismatch"
	// SenderReasonNotVerified: the pin matches the entry, but the message's
	// signature does not verify under it.
	SenderReasonNotVerified SenderReason = "not-verified"
	// SenderReasonPinUnreadable: From has a keyed entry, but the pin file
	// cannot be read or is damaged.
	SenderReasonPinUnreadable SenderReason = "pin-unreadable"
)

// SenderDecision is the outcome of Decide. It carries metadata only; it has no
// field that could carry a message body.
type SenderDecision struct {
	// Sender is Message.From verbatim. On a wake it is the id whose pinned
	// key signed the message; otherwise it is only what the bus asserted.
	// Pass it through safeText (or equivalent) before printing it.
	Sender string `json:"sender"`
	// MessageID is the server-minted message id, for counting and dedupe.
	MessageID string `json:"message_id"`
	// Verdict is SenderWake or SenderMetadataOnly.
	Verdict SenderVerdict `json:"verdict"`
	// Wake is Verdict == SenderWake.
	Wake bool `json:"wake"`
	// Reason is why.
	Reason SenderReason `json:"reason"`
	// EntryFingerprint and PinnedFingerprint are set for
	// SenderReasonPinMismatch: the fingerprint the entry was added for and
	// the one pinned now. Both are lowercase hex.
	EntryFingerprint  string `json:"entry_fingerprint,omitempty"`
	PinnedFingerprint string `json:"pinned_fingerprint,omitempty"`
}

// Allowed returns the ids of the KEYED entries, sorted. An entry from before
// PLUGIN-70 (no fingerprint) is not included: it cannot wake. Being listed
// here is necessary for a wake, not sufficient; see Decide.
func (p SenderPolicy) Allowed() []string {
	if len(p.keyed) == 0 {
		return nil
	}
	out := make([]string, 0, len(p.keyed))
	for _, e := range p.keyed {
		out = append(out, e.ID)
	}
	return out
}

// Allows reports whether id has a keyed entry, by exact match. It does not
// trim, fold case or complete a short name, and it does not consult the trust
// store; Decide does.
func (p SenderPolicy) Allows(id string) bool {
	_, ok := p.keyedEntry(id)
	return ok
}

func (p SenderPolicy) keyedEntry(id string) (senderPolicyEntryDoc, bool) {
	i := sort.Search(len(p.keyed), func(i int) bool { return p.keyed[i].ID >= id })
	if i < len(p.keyed) && p.keyed[i].ID == id {
		return p.keyed[i], true
	}
	return senderPolicyEntryDoc{}, false
}

func (p SenderPolicy) isLegacy(id string) bool {
	i := sort.SearchStrings(p.legacy, id)
	return i < len(p.legacy) && p.legacy[i] == id
}

// WithKeyRing returns p bound to ring, the trust store Decide and Entries
// read. Store.LoadSenderPolicy binds the store's own DirKeyRing and
// Client.LoadSenderPolicy binds Config.KeyRing. A nil ring trusts nobody, so
// nothing wakes.
func (p SenderPolicy) WithKeyRing(ring KeyRing) SenderPolicy {
	p.ring = ring
	return p
}

// Entries returns every entry, keyed and older unkeyed ones, sorted by id,
// each with its state against the trust store now.
func (p SenderPolicy) Entries() []SenderPolicyEntry {
	out := make([]SenderPolicyEntry, 0, len(p.keyed)+len(p.legacy))
	for _, e := range p.keyed {
		pe := SenderPolicyEntry{ID: e.ID, Fingerprint: e.Fingerprint}
		pub, err := p.pinnedKey(e.ID)
		switch {
		case errors.Is(err, ErrNoTrustedKey):
			pe.State = SenderEntryNoPinnedKey
		case err != nil:
			pe.State = SenderEntryPinUnreadable
		case MessagingKeyFingerprint(pub) != e.Fingerprint:
			pe.State = SenderEntryPinMismatch
			pe.PinnedFingerprint = MessagingKeyFingerprint(pub)
		default:
			pe.State = SenderEntryKeyed
		}
		out = append(out, pe)
	}
	for _, id := range p.legacy {
		out = append(out, SenderPolicyEntry{ID: id, State: SenderEntryNeedsReAdd})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// pinnedKey reads the key pinned for id through the bound ring. A nil ring is
// ErrNoTrustedKey; a key of the wrong length is a damaged pin.
func (p SenderPolicy) pinnedKey(id string) (ed25519.PublicKey, error) {
	return pinnedMessagingKey(p.ring, id)
}

func pinnedMessagingKey(ring KeyRing, id string) (ed25519.PublicKey, error) {
	if ring == nil {
		return nil, fmt.Errorf("%w: %s", ErrNoTrustedKey, safeText(id, 60))
	}
	pub, err := ring.MessagingKey(id)
	if err != nil {
		return nil, err
	}
	if len(pub) != MessagingPublicKeySize {
		return nil, fmt.Errorf("the trusted messaging key for %s is %d bytes, want %d", safeText(id, 60), len(pub), MessagingPublicKeySize)
	}
	return pub, nil
}

// Decide says whether m may wake the session. See SenderPolicy, "Keyed to
// the pinned messaging key": m wakes only if From has a keyed entry, the key
// pinned for From NOW has the entry's fingerprint, and m's signature verifies
// under that key. Pass only messages from Batch.Messages: Decide repeats the
// signature check, so a quarantined message or one whose signature failed on
// Read does not wake, but it does not repeat Read's other refusals (the
// own-bus correlation-key replay check). A caller whose LoadSenderPolicy failed must not wake.
//
// Decide reads the trust store on every call. It never writes it and never
// pins.
func (p SenderPolicy) Decide(m Message) SenderDecision {
	d := SenderDecision{Sender: m.From, MessageID: m.MessageID, Verdict: SenderMetadataOnly}
	if validateSenderID(m.From) != nil {
		d.Reason = SenderReasonSenderMalformed
		return d
	}
	if len(p.keyed) == 0 && len(p.legacy) == 0 {
		d.Reason = SenderReasonAllowlistEmpty
		return d
	}
	e, ok := p.keyedEntry(m.From)
	if !ok {
		if p.isLegacy(m.From) {
			d.Reason = SenderReasonEntryUnkeyed
		} else {
			d.Reason = SenderReasonNotAllowed
		}
		return d
	}
	pub, err := p.pinnedKey(m.From)
	if errors.Is(err, ErrNoTrustedKey) {
		d.Reason = SenderReasonNoPinnedKey
		return d
	}
	if err != nil {
		d.Reason = SenderReasonPinUnreadable
		return d
	}
	// Fingerprints are public values printed for humans; a plain comparison
	// leaks nothing.
	if fp := MessagingKeyFingerprint(pub); fp != e.Fingerprint {
		d.Reason = SenderReasonPinMismatch
		d.EntryFingerprint, d.PinnedFingerprint = e.Fingerprint, fp
		return d
	}
	// The same check Read ran (SIGN-9), against the key just compared.
	// Invariant 9: a caller of verifySignedMessage, nothing more.
	sig, err := base64.StdEncoding.Strict().DecodeString(m.Signature)
	if err != nil {
		d.Reason = SenderReasonNotVerified
		return d
	}
	sm, err := m.signingMessage()
	if err != nil {
		d.Reason = SenderReasonNotVerified
		return d
	}
	if reason, verr := verifySignedMessage(pub, sm, sig); reason != "" || verr != nil {
		d.Reason = SenderReasonNotVerified
		return d
	}
	d.Verdict, d.Wake, d.Reason = SenderWake, true, SenderReasonAllowed
	return d
}

// validateSenderID checks that id is a fully-qualified `<bus-id>.<agent-id>`,
// using the same shape checks as the read path (serverIDPattern,
// splitQualifiedID). It returns a bare error; callers wrap it.
func validateSenderID(id string) error {
	if !serverIDPattern.MatchString(id) {
		return errors.New("not a well-formed agent id")
	}
	if _, _, ok := splitQualifiedID(id); !ok {
		return errors.New("not fully qualified")
	}
	return nil
}

// validFingerprint reports whether fp is what MessagingKeyFingerprint
// produces: 64 lowercase hex characters.
func validFingerprint(fp string) bool {
	if len(fp) != 64 {
		return false
	}
	for i := 0; i < len(fp); i++ {
		c := fp[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// checkSenderArg validates an id a caller passed to Add or Remove.
func checkSenderArg(id string) error {
	if err := validateSenderID(id); err != nil {
		return usagef(senderPolicyFile.op,
			"pass the exact fully-qualified `<bus-id>.<agent-id>` with no surrounding whitespace; find it with `agent-busctl agents`",
			"sender %q is %v", truncateRawID(id), err)
	}
	return nil
}

// truncateRawID bounds an id for an error message WITHOUT trimming or
// replacing anything, so %q shows exactly why it was refused (padding, a
// control or format character). safeText is not used here because it trims
// whitespace, which hides the reason a padded id was refused. %q escapes
// every non-printable rune, including bidi controls, and invalid UTF-8 left
// by the byte cut.
func truncateRawID(id string) string {
	const max = 80
	if len(id) > max {
		return id[:max] + "..."
	}
	return id
}

// storeKeyRing is the trust store beside this store's credentials: the
// DirKeyRing a Client opened on this directory uses when Config.KeyRing is
// nil (client.go New), and the one `agent-busctl trust add` writes.
func (s *Store) storeKeyRing() KeyRing {
	return NewDirKeyRing(filepath.Join(s.dir, TrustedKeysDirName))
}

// LoadSenderPolicy reads the allowlist and binds it to this store's own trust
// store (trusted-keys/ in the store directory). A missing file is the default,
// empty policy. A file that does not parse, has unknown fields, holds a
// malformed or duplicate entry or fingerprint, or is over the cap is an error
// (KindConfig), not an empty list: treating damage as "empty" would let the
// next Add overwrite the operator's list without a word. A caller deciding
// wake should not wake when this errors.
//
// It does not take the lock: saveJSON replaces the file by rename, so a reader
// sees either the old or the new document, never a torn one.
func (s *Store) LoadSenderPolicy() (SenderPolicy, error) {
	p, err := s.readSenderPolicy()
	if err != nil {
		return SenderPolicy{}, err
	}
	return p.WithKeyRing(s.storeKeyRing()), nil
}

// LoadSenderPolicy is Store.LoadSenderPolicy bound to Config.KeyRing, the
// trust store this client's reads verify with.
func (c *Client) LoadSenderPolicy() (SenderPolicy, error) {
	p, err := c.store.readSenderPolicy()
	if err != nil {
		return SenderPolicy{}, err
	}
	return p.WithKeyRing(c.keyRing()), nil
}

// ListAllowedSenders returns the ids of the keyed entries, sorted.
func (s *Store) ListAllowedSenders() ([]string, error) {
	p, err := s.readSenderPolicy()
	if err != nil {
		return nil, err
	}
	return p.Allowed(), nil
}

// SenderAddOutcome is what AddAllowedSender did. The values are stable.
type SenderAddOutcome string

const (
	// SenderAddAdded: a new entry, bound to the key pinned now.
	SenderAddAdded SenderAddOutcome = "added"
	// SenderAddUnchanged: the entry existed with the same fingerprint.
	SenderAddUnchanged SenderAddOutcome = "unchanged"
	// SenderAddRebound: the entry existed for a different fingerprint (the
	// pin changed since it was added); it is now bound to the key pinned now.
	SenderAddRebound SenderAddOutcome = "rebound"
	// SenderAddMigrated: the id was an entry from before PLUGIN-70 with no
	// fingerprint; it is now a keyed entry bound to the key pinned now.
	SenderAddMigrated SenderAddOutcome = "migrated"
)

// SenderAddResult reports an AddAllowedSender.
type SenderAddResult struct {
	Outcome SenderAddOutcome
	// Fingerprint is the fingerprint of the key the entry is now bound to.
	Fingerprint string
	// PreviousFingerprint is the fingerprint the entry had, for
	// SenderAddRebound; otherwise "".
	PreviousFingerprint string
}

// Changed reports whether the list was written.
func (r SenderAddResult) Changed() bool { return r.Outcome != SenderAddUnchanged }

// AddAllowedSender binds id to the messaging key pinned for it in this store's
// trust store now, and returns the resulting policy. id must be fully
// qualified and exactly as the bus reports it; see checkSenderArg.
//
// With no key pinned for id it is REFUSED (KindConfig) and nothing is written:
// the remedy is to pin the sender's key first with `trust add`, after
// comparing its fingerprint with the sender. Re-adding an id whose pin has
// changed rebinds it to the new pin, and re-adding an entry from before
// PLUGIN-70 binds it for the first time; both are explicit acts, which is why
// Decide never does either on its own.
func (s *Store) AddAllowedSender(id string) (SenderPolicy, SenderAddResult, error) {
	return s.addAllowedSender(id, s.storeKeyRing())
}

// AddAllowedSenderKeyRing is AddAllowedSender reading the pin from ring, for
// an embedder whose Config.KeyRing is not the store's own trust store.
func (s *Store) AddAllowedSenderKeyRing(id string, ring KeyRing) (SenderPolicy, SenderAddResult, error) {
	return s.addAllowedSender(id, ring)
}

func (s *Store) addAllowedSender(id string, ring KeyRing) (p SenderPolicy, res SenderAddResult, err error) {
	if err := checkSenderArg(id); err != nil {
		return SenderPolicy{}, res, err
	}
	err = s.updateSenderPolicy(func(cur SenderPolicy) (*SenderPolicy, error) {
		pub, err := pinnedMessagingKey(ring, id)
		if errors.Is(err, ErrNoTrustedKey) {
			return nil, newError(KindConfig, senderPolicyFile.op,
				fmt.Sprintf("no messaging key is pinned for %s; a wake-senders entry is bound to the sender's pinned key, so there is nothing to bind it to", safeText(id, 80)),
				fmt.Sprintf("pin the sender's key first: run `agent-busctl trust show %s` (or /agent-bus:trust %s), compare the fingerprint with the sender out of band, run `agent-busctl trust add %s --fingerprint <hex>`, then run `agent-busctl wake-senders add %s` again",
					safeText(id, 80), safeText(id, 80), safeText(id, 80), safeText(id, 80)))
		}
		if err != nil {
			return nil, wrapError(KindConfig, senderPolicyFile.op,
				fmt.Sprintf("the messaging key pinned for %s cannot be read", safeText(id, 80)),
				"run `agent-busctl trust show "+safeText(id, 80)+"`; if the pin is damaged, `trust remove` it and pin it again with `trust add`", err)
		}
		fp := MessagingKeyFingerprint(pub)
		res.Fingerprint = fp
		if e, ok := cur.keyedEntry(id); ok {
			if e.Fingerprint == fp {
				res.Outcome = SenderAddUnchanged
				return nil, nil
			}
			res.Outcome, res.PreviousFingerprint = SenderAddRebound, e.Fingerprint
		} else if cur.isLegacy(id) {
			res.Outcome = SenderAddMigrated
		} else {
			if len(cur.keyed)+len(cur.legacy) >= maxAllowedSenders {
				return nil, usagef(senderPolicyFile.op,
					"remove a sender before adding another",
					"the sender allowlist is full (%d entries)", maxAllowedSenders)
			}
			res.Outcome = SenderAddAdded
		}
		next := SenderPolicy{legacy: removeString(cur.legacy, id)}
		next.keyed = append([]senderPolicyEntryDoc(nil), cur.keyed...)
		i := sort.Search(len(next.keyed), func(i int) bool { return next.keyed[i].ID >= id })
		if i < len(next.keyed) && next.keyed[i].ID == id {
			next.keyed[i].Fingerprint = fp
		} else {
			next.keyed = append(next.keyed, senderPolicyEntryDoc{})
			copy(next.keyed[i+1:], next.keyed[i:])
			next.keyed[i] = senderPolicyEntryDoc{ID: id, Fingerprint: fp}
		}
		return &next, nil
	}, &p)
	if err != nil {
		return SenderPolicy{}, SenderAddResult{}, err
	}
	return p.WithKeyRing(ring), res, nil
}

// removeString returns a copy of sorted list without id.
func removeString(list []string, id string) []string {
	out := make([]string, 0, len(list))
	for _, v := range list {
		if v != id {
			out = append(out, v)
		}
	}
	return out
}

// RemoveAllowedSender removes id, keyed or older unkeyed, and returns the
// resulting policy. removed is false when id was not present, which is not an
// error. A malformed id is refused (it cannot be on the list). Removing needs
// no pinned key.
func (s *Store) RemoveAllowedSender(id string) (p SenderPolicy, removed bool, err error) {
	if err := checkSenderArg(id); err != nil {
		return SenderPolicy{}, false, err
	}
	err = s.updateSenderPolicy(func(cur SenderPolicy) (*SenderPolicy, error) {
		_, keyed := cur.keyedEntry(id)
		if !keyed && !cur.isLegacy(id) {
			return nil, nil
		}
		removed = true
		next := SenderPolicy{legacy: removeString(cur.legacy, id)}
		for _, e := range cur.keyed {
			if e.ID != id {
				next.keyed = append(next.keyed, e)
			}
		}
		return &next, nil
	}, &p)
	if err != nil {
		return SenderPolicy{}, false, err
	}
	return p.WithKeyRing(s.storeKeyRing()), removed, nil
}

// updateSenderPolicy runs mutate under the policy lock. mutate returns the new
// policy, or nil for "no change" (nothing is written). The resulting policy,
// unbound to any key ring, is stored in *out either way.
func (s *Store) updateSenderPolicy(mutate func(SenderPolicy) (*SenderPolicy, error), out *SenderPolicy) error {
	unlock, err := s.lockFile(senderPolicyFile)
	if err != nil {
		return err
	}
	defer unlock()
	s.sweepTempFiles(senderPolicyFile)

	cur, err := s.readSenderPolicy()
	if err != nil {
		return err
	}
	next, err := mutate(cur)
	if err != nil {
		return err
	}
	if next == nil {
		*out = cur
		return nil
	}
	doc := senderPolicyDoc{Entries: next.keyed}
	if len(next.legacy) > 0 {
		doc.Allowed = next.legacy
	}
	if err := s.saveJSON(senderPolicyFile, doc); err != nil {
		return err
	}
	*out = *next
	return nil
}

// readSenderPolicy reads and validates the document. See LoadSenderPolicy. The
// result is not bound to a key ring.
func (s *Store) readSenderPolicy() (SenderPolicy, error) {
	path := filepath.Join(s.dir, senderPolicyFileName)
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return SenderPolicy{}, nil
	}
	if err != nil {
		return SenderPolicy{}, wrapError(KindConfig, senderPolicyFile.op,
			"cannot read the sender allowlist "+path, "check the store directory permissions", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSenderPolicyFileBytes+1))
	if err != nil {
		return SenderPolicy{}, wrapError(KindConfig, senderPolicyFile.op,
			"cannot read the sender allowlist "+path, "check the store directory permissions", err)
	}
	damaged := func(why string) (SenderPolicy, error) {
		return SenderPolicy{}, newError(KindConfig, senderPolicyFile.op,
			"the sender allowlist "+path+" is damaged: "+why,
			"fix or delete the file; deleting it restores the default, where no sender can wake this agent")
	}
	if len(b) > maxSenderPolicyFileBytes {
		return damaged("it is larger than the size limit")
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var doc senderPolicyDoc
	if err := dec.Decode(&doc); err != nil {
		return damaged("it is not a valid allowlist document")
	}
	if _, err := dec.Token(); err != io.EOF {
		return damaged("it has data after the document")
	}
	if len(doc.Allowed)+len(doc.Entries) > maxAllowedSenders {
		return damaged("it has more than the maximum number of entries")
	}
	legacy := append([]string(nil), doc.Allowed...)
	sort.Strings(legacy)
	for i, id := range legacy {
		if validateSenderID(id) != nil {
			return damaged(fmt.Sprintf("entry %q is not a fully-qualified agent id", truncateRawID(id)))
		}
		if i > 0 && legacy[i-1] == id {
			return damaged(fmt.Sprintf("entry %q appears twice", truncateRawID(id)))
		}
	}
	keyed := append([]senderPolicyEntryDoc(nil), doc.Entries...)
	sort.Slice(keyed, func(i, j int) bool { return keyed[i].ID < keyed[j].ID })
	p := SenderPolicy{legacy: legacy}
	for i, e := range keyed {
		if validateSenderID(e.ID) != nil {
			return damaged(fmt.Sprintf("entry %q is not a fully-qualified agent id", truncateRawID(e.ID)))
		}
		if i > 0 && keyed[i-1].ID == e.ID {
			return damaged(fmt.Sprintf("entry %q appears twice", truncateRawID(e.ID)))
		}
		if p.isLegacy(e.ID) {
			return damaged(fmt.Sprintf("entry %q appears twice", truncateRawID(e.ID)))
		}
		if !validFingerprint(e.Fingerprint) {
			return damaged(fmt.Sprintf("entry %q has no valid key fingerprint (want 64 lowercase hex characters)", truncateRawID(e.ID)))
		}
	}
	if len(legacy) == 0 {
		p.legacy = nil
	}
	if len(keyed) > 0 {
		p.keyed = keyed
	}
	return p, nil
}
