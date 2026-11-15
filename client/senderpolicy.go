package client

import (
	"bytes"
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

// maxAllowedSenders bounds the list, and therefore the file and the per-message
// lookup.
const maxAllowedSenders = 1024

// maxSenderPolicyFileBytes bounds the read. 1024 entries of at most 256 bytes
// plus JSON framing fit well inside it.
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

// senderPolicyDoc is the on-disk shape. Allowed is sorted and unique.
type senderPolicyDoc struct {
	Allowed []string `json:"allowed"`
}

// SenderPolicy is a loaded sender allowlist: the senders that may WAKE this
// agent (PLUGIN-25, plan decision D7). The zero value is the default policy:
// an empty list that wakes nobody. It is a snapshot; it does not see later
// edits.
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
// # THE SENDER ID IS ASSERTED BY THE BUS, NOT PROVEN
//
// Decide matches Message.From, which is the sender the BUS reports. Recipients
// cannot verify message signatures today (Message.Signature: Read does not
// verify it, pinned by TestReadDoesNotYetVerifyReceivedMessages). So this
// allowlist trusts the bus this identity enrolled with, over a pinned mTLS
// connection, to report senders honestly. A compromised or malicious bus — or
// a peer bus upstream of it on a relayed message — can put an allowed id in
// From. Treat a wake as "the bus says an allowed sender wrote", never as proof
// of who wrote.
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
	allowed []string // sorted, unique, every entry validated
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
	// SenderReasonAllowed: From is on the list.
	SenderReasonAllowed SenderReason = "allowed"
	// SenderReasonAllowlistEmpty: the list is empty, the default; nobody wakes.
	SenderReasonAllowlistEmpty SenderReason = "allowlist-empty"
	// SenderReasonNotAllowed: From is well formed and not on the list.
	SenderReasonNotAllowed SenderReason = "not-allowed"
	// SenderReasonSenderMalformed: From is not a fully-qualified id, so it
	// names nobody and cannot be allowed.
	SenderReasonSenderMalformed SenderReason = "sender-malformed"
)

// SenderDecision is the outcome of Decide. It carries metadata only; it has no
// field that could carry a message body.
type SenderDecision struct {
	// Sender is Message.From verbatim: the BUS-ASSERTED sender, which is the
	// label delivery carries. It is not a verified identity. Pass it through
	// safeText (or equivalent) before printing it.
	Sender string `json:"sender"`
	// MessageID is the server-minted message id, for counting and dedupe.
	MessageID string `json:"message_id"`
	// Verdict is SenderWake or SenderMetadataOnly.
	Verdict SenderVerdict `json:"verdict"`
	// Wake is Verdict == SenderWake.
	Wake bool `json:"wake"`
	// Reason is why.
	Reason SenderReason `json:"reason"`
}

// Allowed returns a copy of the list, sorted.
func (p SenderPolicy) Allowed() []string {
	return append([]string(nil), p.allowed...)
}

// Allows reports whether id is on the list, by exact match. It does not trim,
// fold case or complete a short name.
func (p SenderPolicy) Allows(id string) bool {
	i := sort.SearchStrings(p.allowed, id)
	return i < len(p.allowed) && p.allowed[i] == id
}

// Decide says whether m may wake the session.
//
// It matches m.From, which is the sender the BUS asserts. Recipients cannot
// verify message signatures, so a wake means "the bus says an allowed sender
// wrote this", not proof of who wrote it (see SenderPolicy). A caller whose
// LoadSenderPolicy failed must not wake.
func (p SenderPolicy) Decide(m Message) SenderDecision {
	d := SenderDecision{Sender: m.From, MessageID: m.MessageID, Verdict: SenderMetadataOnly}
	switch {
	case validateSenderID(m.From) != nil:
		d.Reason = SenderReasonSenderMalformed
	case len(p.allowed) == 0:
		d.Reason = SenderReasonAllowlistEmpty
	case p.Allows(m.From):
		d.Verdict, d.Wake, d.Reason = SenderWake, true, SenderReasonAllowed
	default:
		d.Reason = SenderReasonNotAllowed
	}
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

// LoadSenderPolicy reads the allowlist. A missing file is the default, empty
// policy. A file that does not parse, has unknown fields, holds a malformed or
// duplicate entry, or is over the cap is an error (KindConfig), not an empty
// list: treating damage as "empty" would let the next Add overwrite the
// operator's list without a word. A caller deciding wake should not wake when
// this errors.
//
// It does not take the lock: saveJSON replaces the file by rename, so a reader
// sees either the old or the new document, never a torn one.
func (s *Store) LoadSenderPolicy() (SenderPolicy, error) {
	return s.readSenderPolicy()
}

// ListAllowedSenders returns the allowlist, sorted.
func (s *Store) ListAllowedSenders() ([]string, error) {
	p, err := s.readSenderPolicy()
	if err != nil {
		return nil, err
	}
	return p.Allowed(), nil
}

// AddAllowedSender adds id to the allowlist and returns the resulting policy.
// added is false when id was already present, which is not an error. id must
// be fully qualified and exactly as the bus reports it; see checkSenderArg.
func (s *Store) AddAllowedSender(id string) (p SenderPolicy, added bool, err error) {
	if err := checkSenderArg(id); err != nil {
		return SenderPolicy{}, false, err
	}
	err = s.updateSenderPolicy(func(list []string) ([]string, error) {
		i := sort.SearchStrings(list, id)
		if i < len(list) && list[i] == id {
			return nil, nil
		}
		if len(list) >= maxAllowedSenders {
			return nil, usagef(senderPolicyFile.op,
				"remove a sender before adding another",
				"the sender allowlist is full (%d entries)", maxAllowedSenders)
		}
		added = true
		list = append(list, "")
		copy(list[i+1:], list[i:])
		list[i] = id
		return list, nil
	}, &p)
	if err != nil {
		return SenderPolicy{}, false, err
	}
	return p, added, nil
}

// RemoveAllowedSender removes id and returns the resulting policy. removed is
// false when id was not present, which is not an error. A malformed id is
// refused (it cannot be on the list).
func (s *Store) RemoveAllowedSender(id string) (p SenderPolicy, removed bool, err error) {
	if err := checkSenderArg(id); err != nil {
		return SenderPolicy{}, false, err
	}
	err = s.updateSenderPolicy(func(list []string) ([]string, error) {
		i := sort.SearchStrings(list, id)
		if i >= len(list) || list[i] != id {
			return nil, nil
		}
		removed = true
		return append(list[:i], list[i+1:]...), nil
	}, &p)
	if err != nil {
		return SenderPolicy{}, false, err
	}
	return p, removed, nil
}

// updateSenderPolicy runs mutate under the policy lock. mutate returns the new
// list, or nil for "no change" (nothing is written). The resulting policy is
// stored in *out either way.
func (s *Store) updateSenderPolicy(mutate func([]string) ([]string, error), out *SenderPolicy) error {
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
	next, err := mutate(cur.Allowed())
	if err != nil {
		return err
	}
	if next == nil {
		*out = cur
		return nil
	}
	if err := s.saveJSON(senderPolicyFile, senderPolicyDoc{Allowed: next}); err != nil {
		return err
	}
	*out = SenderPolicy{allowed: next}
	return nil
}

// readSenderPolicy reads and validates the document. See LoadSenderPolicy.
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
	if len(doc.Allowed) > maxAllowedSenders {
		return damaged("it has more than the maximum number of entries")
	}
	list := append([]string(nil), doc.Allowed...)
	sort.Strings(list)
	for i, id := range list {
		if validateSenderID(id) != nil {
			return damaged(fmt.Sprintf("entry %q is not a fully-qualified agent id", truncateRawID(id)))
		}
		if i > 0 && list[i-1] == id {
			return damaged(fmt.Sprintf("entry %q appears twice", truncateRawID(id)))
		}
	}
	return SenderPolicy{allowed: list}, nil
}
