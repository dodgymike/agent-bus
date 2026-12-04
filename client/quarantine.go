package client

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// The quarantine store (PLUGIN-52): message bodies from senders this agent
// holds no trusted messaging key for.
//
// # Why it exists
//
// A body from a sender with no key in the trust store (keyring.go) cannot be
// verified, so it must not be delivered as if it were. Discarding it outright
// loses it for good, even when the user later approves that sender's key. The
// quarantine keeps the body, unread and undelivered, until the sender is
// trusted (Release) or a bound evicts it (and the eviction is reported).
//
// # What is on disk
//
//	<store>/quarantine/                    0700
//	<store>/quarantine/<sender-id>/        0700, one per sender
//	<store>/quarantine/<sender-id>/<message-id>.json   0600, one per message
//
// Both path components come from untrusted input (the bus reports the sender
// and the message id), so both are validated before they reach a path:
// qualifyingBusID for the sender and parseSignedMessageID for the message id.
// Neither grammar admits '/', NUL, "." or "..".
//
// Each file is a small JSON document written by Store.saveJSON (temp file,
// fsync, rename), serialised by Store.lockFile and cleaned by
// Store.sweepTempFiles: the same helpers every other store document uses.
//
// # The bodies are UNTRUSTED
//
// Nothing here verifies, decodes or interprets a body. It is stored as opaque
// bytes and handed back as opaque bytes. The consumer that releases a body
// must still verify it against the now-trusted key before acting on it.
//
// # Local races that are accepted
//
// Symlinks are refused by Lstat before use, and a file is re-checked with
// os.SameFile after open. Between those checks and the use there is a window
// in which a process running as the SAME user, with write access to the 0700
// store directory, could swap in a symlink (redirecting a Mkdir, Chmod or the
// saveJSON rename) or a FIFO (making os.Open block). Closing it needs
// directory-relative, O_NOFOLLOW system calls that the stdlib does not offer
// portably. That user can already rewrite the credential file in the same
// directory, so the window grants nothing new. A remote peer controls only the
// two ids, and both are validated before they reach a path.
//
// # No cryptography
//
// This file adds no cipher, hash, MAC or signature. It stores bytes.

// QuarantineDirName is the quarantine directory inside the store directory.
const QuarantineDirName = "quarantine"

// quarantineFileSuffix is the extension of one quarantined message file.
const quarantineFileSuffix = ".json"

// The "version" field of a quarantined message document. This is a
// client-local file, not a bus on-disk record type or a wire protocol version.
//
//   - Version 1 (PLUGIN-52, written by Put) holds the body and the two ids
//     only. It has no signature, so it can NEVER be verified and is never
//     released (PLUGIN-58, DECISIONS.md): it waits for MaxAge and is pruned.
//   - Version 2 (PLUGIN-58, written by PutMessage) also holds the message
//     envelope: signature, recipients, sender timestamp, sequence and
//     correlation key, which verifySignedMessage needs.
const (
	quarantineFormatV1 = 1
	quarantineFormatV2 = 2
)

// quarantineReleasedSuffix marks a message that releaseMark has claimed for
// delivery (PLUGIN-58). A file with this suffix is never delivered again: it is
// removed by releaseFinish after the hand-off, or, if the process died, by a
// later releaseCollect once it is older than lockStaleAfter.
const quarantineReleasedSuffix = ".released"

// quarantineDirMode applies to the quarantine root and every sender directory.
const quarantineDirMode fs.FileMode = 0o700

// quarantineMaxWarnings caps how many quarantine conditions are appended to
// Store.Warnings by one QuarantineStore. A consumer should hold one
// QuarantineStore per Store for the life of the process. A hostile peer can cause an unbounded number of
// prunes; every one is still RETURNED to the caller (QuarantinePutResult.Pruned,
// Prune), but the warning slice must not grow without limit in a long-running
// watch.
const quarantineMaxWarnings = 256

// Default bounds. A zero or negative field in QuarantineLimits takes these.
const (
	DefaultQuarantineMaxPerSender = 64
	DefaultQuarantineMaxTotal     = 1024
	DefaultQuarantineMaxBodyBytes = MaxBodyBytes
	DefaultQuarantineMaxAge       = 7 * 24 * time.Hour
)

// Prune reasons, as reported in QuarantinePruned.Reason.
const (
	QuarantinePrunedExpired     = "expired"
	QuarantinePrunedSenderLimit = "sender_limit"
	QuarantinePrunedTotalLimit  = "total_limit"
)

// ErrQuarantineConflict reports a Put whose message id is already quarantined
// for that sender with DIFFERENT bytes (invariant 10: same key + different
// payload is refused and logged, and the stored original is kept).
var ErrQuarantineConflict = errors.New("client: a different body is already quarantined under this message id")

// quarantineLock gives the whole quarantine one lock, at the store root, that
// no other document shares. It is used only for lockFile; it is never passed to
// saveJSON or sweepTempFiles. Temp files are swept per sender by
// quarantineSweep, only after that sender directory has passed an Lstat check:
// a glob over "quarantine/*/" would follow a symlinked sender directory and
// delete files outside the store.
var quarantineLock = storeFile{
	op:       "quarantine",
	name:     QuarantineDirName + ".lock-only",
	lockName: QuarantineDirName + ".lock",
	what:     "the quarantine",
	lockWhat: "the quarantine lock",
	busyWhat: "the quarantine",
}

// quarantineSweep returns the sweepTempFiles descriptor for one sender
// directory. The glob is "quarantine/<sender>/*.tmp-*". sender must already
// have passed qualifyingBusID (so it holds no glob metacharacter) and its
// directory must have passed an Lstat check in this locked operation.
func quarantineSweep(sender string) storeFile {
	return storeFile{op: "quarantine", name: filepath.Join(QuarantineDirName, sender, "*")}
}

// QuarantineLimits bounds the quarantine. A zero or negative field takes its
// Default value.
type QuarantineLimits struct {
	// MaxPerSender is the most messages held for one sender.
	MaxPerSender int
	// MaxTotal is the most messages held across all senders.
	MaxTotal int
	// MaxBodyBytes is the largest body Put accepts. It also bounds how large a
	// quarantine file may be before it is refused unread.
	MaxBodyBytes int
	// MaxAge is how long a message is held before it is pruned as expired.
	MaxAge time.Duration
}

func (l QuarantineLimits) withDefaults() QuarantineLimits {
	if l.MaxPerSender <= 0 {
		l.MaxPerSender = DefaultQuarantineMaxPerSender
	}
	if l.MaxTotal <= 0 {
		l.MaxTotal = DefaultQuarantineMaxTotal
	}
	if l.MaxBodyBytes <= 0 {
		l.MaxBodyBytes = DefaultQuarantineMaxBodyBytes
	}
	if l.MaxAge <= 0 {
		l.MaxAge = DefaultQuarantineMaxAge
	}
	return l
}

// maxFileBytes is the largest file the store will read: the base64 of the
// largest body plus a fixed allowance for the JSON framing, the ids, the
// timestamp and (version 2) the envelope, whose largest part is a recipient
// list of at most 64 fully-qualified ids.
func (l QuarantineLimits) maxFileBytes() int64 {
	return int64(base64.StdEncoding.EncodedLen(l.MaxBodyBytes)) + 64<<10
}

// QuarantinedMessage is one held message. Its json tags are a contract surface
// for the consumers (PLUGIN-58, PLUGIN-64).
type QuarantinedMessage struct {
	// Sender is the fully-qualified id the bus reported (invariant 2). It is
	// what the bus SAID; nothing has verified it.
	Sender string `json:"sender"`
	// MessageID is the server-minted message id.
	MessageID string `json:"message_id"`
	// ReceivedAt is when this agent quarantined the body.
	ReceivedAt time.Time `json:"received_at"`
	// Body is the raw, UNVERIFIED body.
	Body []byte `json:"body"`

	// envelope is the held message without its body (format version 2), or
	// nil for a version-1 file, which cannot be verified.
	envelope *Message
}

// QuarantinePruned names one message the store discarded to stay within its
// bounds.
type QuarantinePruned struct {
	Sender     string    `json:"sender"`
	MessageID  string    `json:"message_id"`
	ReceivedAt time.Time `json:"received_at"`
	// Reason is one of the QuarantinePruned* constants.
	Reason string `json:"reason"`
}

// QuarantinePutResult is what Put did.
type QuarantinePutResult struct {
	// Stored is true when a new file was written.
	Stored bool `json:"stored"`
	// Duplicate is true when the same bytes were already held under this id;
	// nothing was written (a legitimate retry, invariant 10).
	Duplicate bool `json:"duplicate"`
	// Pruned lists every message discarded to make room or because it expired.
	// Every entry has also been reported through Store.Warnings (up to
	// quarantineMaxWarnings per QuarantineStore).
	Pruned []QuarantinePruned `json:"pruned"`
}

// quarantineDoc is the on-disk shape of one quarantined message. Body is
// standard base64 through encoding/json's []byte handling.
type quarantineDoc struct {
	Version    int       `json:"version"`
	Sender     string    `json:"sender"`
	MessageID  string    `json:"message_id"`
	ReceivedAt time.Time `json:"received_at"`
	Body       []byte    `json:"body"`
	// Envelope is the message as the bus delivered it, with Body empty (the
	// body is the field above). Set in version 2 only.
	Envelope *Message `json:"envelope,omitempty"`
}

// envelopeOf returns m without its body, for the version-2 document.
func envelopeOf(m Message) *Message {
	e := m
	e.Body = nil
	e.To = append([]string(nil), m.To...)
	e.BusPath = append([]string(nil), m.BusPath...)
	return &e
}

// sameEnvelope reports whether two held envelopes are the same message. It
// compares the JSON encodings, so every field counts (PLUGIN-58: the
// idempotency compare covers the whole envelope, invariant 10).
func sameEnvelope(a, b *Message) bool {
	if a == nil || b == nil {
		return a == b
	}
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// QuarantineStore holds unverifiable bodies in the store directory. Use
// Store.Quarantine to get one. It is safe for concurrent use by several
// goroutines and several processes sharing the store directory.
type QuarantineStore struct {
	s   *Store
	lim QuarantineLimits

	// mu serialises this process's writers before they reach the cross-process
	// lock file, so goroutines do not spin on lockFile's poll loop.
	mu sync.Mutex

	// now is the clock. Tests replace it.
	now func() time.Time

	// warnMu guards warned, warnCount, notAddrWarned and notAddrCount.
	warnMu    sync.Mutex
	warned    map[string]bool
	warnCount int

	// notAddrWarned and notAddrCount are warnNotAddressed's own dedupe set
	// and counter. They are separate from warned and warnCount so a flood of
	// misaddressed messages cannot use up the quarantine's warning budget
	// (SIGN-9-FU-READ-RECIPIENT-WARN-CAP).
	notAddrWarned map[string]bool
	notAddrCount  int
}

// Quarantine returns the quarantine store inside s with the given bounds.
// It creates nothing until the first Put.
func (s *Store) Quarantine(lim QuarantineLimits) *QuarantineStore {
	return &QuarantineStore{s: s, lim: lim.withDefaults(), now: time.Now, warned: map[string]bool{}, notAddrWarned: map[string]bool{}}
}

// Limits returns the effective bounds, with defaults applied.
func (q *QuarantineStore) Limits() QuarantineLimits { return q.lim }

// warn appends a quarantine condition to Store.Warnings. key deduplicates
// repeat reports of the same standing condition (a symlink seen on every scan);
// an empty key always reports. After quarantineMaxWarnings it records one
// suppression notice and stops.
func (q *QuarantineStore) warn(key, format string, args ...interface{}) {
	q.warnMu.Lock()
	defer q.warnMu.Unlock()
	if q.warnCount >= quarantineMaxWarnings {
		return
	}
	if key != "" {
		if q.warned[key] {
			return
		}
		q.warned[key] = true
	}
	q.warnCount++
	switch {
	case q.warnCount < quarantineMaxWarnings:
		q.s.warnf("quarantine: "+format, args...)
	case q.warnCount == quarantineMaxWarnings:
		q.s.warnf("quarantine: further quarantine warnings from this store are suppressed; pruned ids are still returned by Put and Prune")
	}
}

// notAddressedMaxWarnings caps the not_addressed_to_reader warnings one
// QuarantineStore appends to Store.Warnings: notAddressedMaxWarnings-1 message
// lines, then one suppression line. This budget is separate from
// quarantineMaxWarnings (SIGN-9-FU-READ-RECIPIENT-WARN-CAP).
const notAddressedMaxWarnings = 256

// warnNotAddressed appends a not_addressed_to_reader warning to
// Store.Warnings. It uses its own counter and dedupe set, not warn's, so a bus
// that sends many misaddressed messages cannot suppress later quarantine
// warnings. msgID deduplicates: a message id already reported is not reported
// or counted again; an empty msgID always reports. After
// notAddressedMaxWarnings it records one suppression line and stops. The
// caller still lists every such message in Batch.Rejected.
func (q *QuarantineStore) warnNotAddressed(msgID, format string, args ...interface{}) {
	q.warnMu.Lock()
	defer q.warnMu.Unlock()
	if q.notAddrCount >= notAddressedMaxWarnings {
		return
	}
	if msgID != "" {
		if q.notAddrWarned[msgID] {
			return
		}
		q.notAddrWarned[msgID] = true
	}
	q.notAddrCount++
	switch {
	case q.notAddrCount < notAddressedMaxWarnings:
		q.s.warnf("quarantine: "+format, args...)
	case q.notAddrCount == notAddressedMaxWarnings:
		q.s.warnf("quarantine: further not_addressed_to_reader warnings from this store are suppressed; each such message is still reported in Batch.Rejected (reason not_addressed_to_reader)")
	}
}

// validate checks both untrusted ids before either reaches a path.
func quarantineValidate(op, sender, msgID string, checkMsg bool) error {
	if _, err := qualifyingBusID(sender); err != nil {
		return newError(KindUsage, op, "not a fully-qualified sender id: "+safeText(sender, 60),
			"the sender is \"<bus-id>.<agent-id>\" (invariant 2)")
	}
	if checkMsg {
		if _, _, err := parseSignedMessageID(msgID); err != nil {
			return newError(KindUsage, op, "not a valid message id: "+err.Error(),
				"the message id is the server-minted \"<bus-id>-<seq>\"")
		}
	}
	return nil
}

// rel names path by where it sits inside the store directory, for example
// "quarantine/<sender>/<id>.json", and never by the store directory's own path
// (task e73b6c0d). The store directory can be the identity-directory
// variable's value, and quarantine warnings and errors reach the model through
// Store warnings, --json errors and hook output. A text that needs to say
// where the store is appends storeDirWhere.
func (q *QuarantineStore) rel(path string) string {
	r, err := filepath.Rel(q.s.dir, path)
	if err != nil || filepath.IsAbs(r) || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "a quarantine path"
	}
	return safeText(filepath.ToSlash(r), 200)
}

// rootDir returns the quarantine directory. With create it is made 0700 when
// absent; without it, ok is false when absent. A symlink or non-directory is
// refused. A directory with group or other bits is tightened and reported,
// the same treatment OpenStore gives the store directory.
func (q *QuarantineStore) rootDir(op string, create bool) (dir string, ok bool, err error) {
	dir = filepath.Join(q.s.dir, QuarantineDirName)
	ok, err = q.checkDir(op, dir, q.s.dir, create)
	return dir, ok, err
}

// senderDir is rootDir for one sender's directory inside root.
func (q *QuarantineStore) senderDir(op, root, sender string, create bool) (string, bool, error) {
	dir := filepath.Join(root, sender)
	ok, err := q.checkDir(op, dir, root, create)
	return dir, ok, err
}

func (q *QuarantineStore) checkDir(op, dir, parent string, create bool) (bool, error) {
	fi, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if !create {
			return false, nil
		}
		if merr := os.Mkdir(dir, quarantineDirMode); merr != nil && !errors.Is(merr, fs.ErrExist) {
			return false, wrapError(KindConfig, op, "cannot create "+q.rel(dir),
				"check the store directory is writable", merr)
		}
		_ = syncDir(parent)
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return false, wrapError(KindConfig, op, "cannot stat "+q.rel(dir), "check the store directory is readable", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return false, newError(KindConfig, op, q.rel(dir)+" is a symlink; the quarantine refuses to follow it",
			"remove the symlink; nothing outside the store directory is read or written")
	}
	if !fi.IsDir() {
		return false, newError(KindConfig, op, q.rel(dir)+" exists and is not a directory",
			"move it out of "+storeDirWhere)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		if cerr := os.Chmod(dir, quarantineDirMode); cerr != nil {
			return false, wrapError(KindConfig, op,
				fmt.Sprintf("%s is mode %#o and could not be tightened to %#o", q.rel(dir), perm, quarantineDirMode),
				"run chmod 700 on "+q.rel(dir)+" in "+storeDirWhere, cerr)
		}
		q.warn("", "directory %s was mode %#o; tightened to %#o", q.rel(dir), perm, quarantineDirMode)
	}
	return true, nil
}

// readEntry reads one quarantined message file. It refuses a symlink, a
// non-regular file and a file over the size bound BEFORE reading it, and
// re-checks after open that the file opened is the file that was checked.
//
// Its own error texts name no path; a caller names the entry with q.rel and
// renders a filesystem error with causeText (task e73b6c0d).
func (q *QuarantineStore) readEntry(path, sender, msgID string) (QuarantinedMessage, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return QuarantinedMessage{}, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return QuarantinedMessage{}, errors.New("the file is a symlink; refused")
	}
	if !fi.Mode().IsRegular() {
		return QuarantinedMessage{}, errors.New("the file is not a regular file; refused")
	}
	max := q.lim.maxFileBytes()
	if fi.Size() > max {
		return QuarantinedMessage{}, fmt.Errorf("the file is %d bytes, over the %d-byte bound; refused unread", fi.Size(), max)
	}
	f, err := os.Open(path)
	if err != nil {
		return QuarantinedMessage{}, err
	}
	defer f.Close()
	ofi, err := f.Stat()
	if err != nil {
		return QuarantinedMessage{}, err
	}
	if !os.SameFile(fi, ofi) {
		return QuarantinedMessage{}, errors.New("the file changed while it was opened; refused")
	}
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return QuarantinedMessage{}, err
	}
	if int64(len(raw)) > max {
		return QuarantinedMessage{}, fmt.Errorf("the file grew past the %d-byte bound while it was read; refused", max)
	}
	var d quarantineDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return QuarantinedMessage{}, fmt.Errorf("the file is not a quarantine document: %v", err)
	}
	switch d.Version {
	case quarantineFormatV1:
		if d.Envelope != nil {
			return QuarantinedMessage{}, errors.New("the file is format version 1 but carries an envelope; refused")
		}
	case quarantineFormatV2:
		if d.Envelope == nil {
			return QuarantinedMessage{}, errors.New("the file is format version 2 but has no envelope; refused")
		}
		if d.Envelope.MessageID != msgID || d.Envelope.From != sender || len(d.Envelope.Body) != 0 {
			return QuarantinedMessage{}, errors.New("the file has an envelope that does not match its path; refused")
		}
	default:
		return QuarantinedMessage{}, fmt.Errorf("the file has format version %d, want %d or %d", d.Version, quarantineFormatV1, quarantineFormatV2)
	}
	if d.Sender != sender || d.MessageID != msgID {
		return QuarantinedMessage{}, fmt.Errorf("the file names sender %s message %s, which does not match its path",
			safeText(d.Sender, 60), safeText(d.MessageID, 90))
	}
	if len(d.Body) > q.lim.MaxBodyBytes {
		return QuarantinedMessage{}, fmt.Errorf("the file holds a %d-byte body, over the %d-byte bound; refused", len(d.Body), q.lim.MaxBodyBytes)
	}
	return QuarantinedMessage{Sender: d.Sender, MessageID: d.MessageID, ReceivedAt: d.ReceivedAt, Body: d.Body, envelope: d.Envelope}, nil
}

// msgIDFromName maps a directory entry name to a message id, or "" when the
// name is not a quarantine file name.
func msgIDFromName(name string) string {
	if strings.Contains(name, ".tmp-") || !strings.HasSuffix(name, quarantineFileSuffix) {
		return ""
	}
	id := strings.TrimSuffix(name, quarantineFileSuffix)
	if _, _, err := parseSignedMessageID(id); err != nil {
		return ""
	}
	return id
}

// Put quarantines body as message msgID from sender.
//
//   - Same id, same bytes already held: a no-op, reported as Duplicate.
//   - Same id, different bytes: refused with ErrQuarantineConflict (KindRejected)
//     and reported through Store.Warnings; the original is kept.
//   - A body over MaxBodyBytes is refused (KindUsage).
//
// After a write, the bounds are enforced: expired messages first, then the
// oldest of this sender's beyond MaxPerSender, then the oldest overall beyond
// MaxTotal. Every pruned message is in the result and in Store.Warnings. If
// pruning fails after the write succeeded, the result has Stored set, lists
// what was pruned before the failure, and the error is returned with it.
//
// Put writes a version-1 document, which holds no signature and so can never
// be released (PLUGIN-58). The read path uses PutMessage.
func (q *QuarantineStore) Put(sender, msgID string, body []byte) (QuarantinePutResult, error) {
	return q.put("quarantine put", sender, msgID, body, nil)
}

// PutMessage quarantines m with its envelope (format version 2): everything
// verifySignedMessage needs to check it once the sender's key is pinned, so
// Client.Inbox can release it (PLUGIN-58). The rules are Put's, and the
// idempotency compare covers the body AND the envelope: the same id with any
// field different is ErrQuarantineConflict. A version-1 file already held
// under the id with the same body is a Duplicate; it is not upgraded and stays
// unreleasable.
func (q *QuarantineStore) PutMessage(m Message) (QuarantinePutResult, error) {
	return q.put("quarantine put", m.From, m.MessageID, m.Body, envelopeOf(m))
}

func (q *QuarantineStore) put(op, sender, msgID string, body []byte, env *Message) (QuarantinePutResult, error) {
	if err := quarantineValidate(op, sender, msgID, true); err != nil {
		return QuarantinePutResult{}, err
	}
	if len(body) > q.lim.MaxBodyBytes {
		return QuarantinePutResult{}, newError(KindUsage, op,
			fmt.Sprintf("message %s body is %d bytes, over the %d-byte quarantine bound", msgID, len(body), q.lim.MaxBodyBytes),
			"the body is not quarantined")
	}

	q.mu.Lock()
	defer q.mu.Unlock()
	release, err := q.s.lockFile(quarantineLock)
	if err != nil {
		return QuarantinePutResult{}, err
	}
	defer release()

	root, _, err := q.rootDir(op, true)
	if err != nil {
		return QuarantinePutResult{}, err
	}
	sdir, _, err := q.senderDir(op, root, sender, true)
	if err != nil {
		return QuarantinePutResult{}, err
	}
	q.s.sweepTempFiles(quarantineSweep(sender))
	path := filepath.Join(sdir, msgID+quarantineFileSuffix)

	if _, lerr := os.Lstat(path); lerr == nil {
		held, rerr := q.readEntry(path, sender, msgID)
		if rerr != nil {
			return QuarantinePutResult{}, wrapError(KindConfig, op,
				"message "+msgID+" from "+sender+" is already on disk but cannot be read: "+causeText(rerr),
				"inspect or remove "+q.rel(path)+" in "+storeDirWhere+"; it is not overwritten", rerr)
		}
		if bytes.Equal(held.Body, body) && (held.envelope == nil || env == nil || sameEnvelope(held.envelope, env)) {
			return QuarantinePutResult{Duplicate: true, Pruned: []QuarantinePruned{}}, nil
		}
		q.warn("", "refused message %s from %s: a different body is already quarantined under that id (invariant 10); the original is kept",
			msgID, sender)
		return QuarantinePutResult{}, wrapError(KindRejected, op,
			"message "+msgID+" from "+sender+" is already quarantined with a different body; refused",
			"the original is kept; a message id names one body", ErrQuarantineConflict)
	} else if !errors.Is(lerr, fs.ErrNotExist) {
		return QuarantinePutResult{}, wrapError(KindConfig, op, "cannot stat "+q.rel(path), "check the quarantine is readable", lerr)
	}

	now := q.now()
	doc := quarantineDoc{Version: quarantineFormatV1, Sender: sender, MessageID: msgID, ReceivedAt: now, Body: body}
	if env != nil {
		doc.Version, doc.Envelope = quarantineFormatV2, env
	}
	if body == nil {
		doc.Body = []byte{}
	}
	f := storeFile{
		op:   op,
		name: filepath.Join(QuarantineDirName, sender, msgID+quarantineFileSuffix),
		what: "quarantined message " + msgID,
	}
	if err := q.s.saveJSON(f, doc); err != nil {
		return QuarantinePutResult{}, err
	}
	// The modification time is the prune order, so the scan does not have to
	// read every file. saveJSON fsyncs the store root; the rename landed in
	// the sender directory, so that is fsynced too.
	_ = os.Chtimes(path, now, now)
	_ = syncDir(sdir)

	res := QuarantinePutResult{Stored: true}
	res.Pruned, err = q.pruneLocked(op, root, now)
	return res, err
}

// Prune enforces the bounds now and returns every message it discarded. Put
// already does this; Prune is for a caller that wants expiry applied when no
// new message has arrived.
func (q *QuarantineStore) Prune() ([]QuarantinePruned, error) {
	const op = "quarantine prune"
	q.mu.Lock()
	defer q.mu.Unlock()
	release, err := q.s.lockFile(quarantineLock)
	if err != nil {
		return nil, err
	}
	defer release()
	root, ok, err := q.rootDir(op, false)
	if err != nil || !ok {
		return []QuarantinePruned{}, err
	}
	return q.pruneLocked(op, root, q.now())
}

type quarantineEntry struct {
	sender, msgID, path string
	mtime               time.Time
}

// scanLocked lists every countable entry, oldest first. Anything that is not a
// validly named directory or regular file of bounded size is reported and
// skipped: it is neither counted nor removed.
func (q *QuarantineStore) scanLocked(op, root string) ([]quarantineEntry, error) {
	senders, err := os.ReadDir(root)
	if err != nil {
		return nil, wrapError(KindConfig, op, "cannot read "+q.rel(root), "check the quarantine is readable", err)
	}
	max := q.lim.maxFileBytes()
	var out []quarantineEntry
	for _, sd := range senders {
		sender := sd.Name()
		sdir := filepath.Join(root, sender)
		if _, err := qualifyingBusID(sender); err != nil {
			q.warn("name:"+sdir, "skipped %s: not a fully-qualified sender id", q.rel(sdir))
			continue
		}
		if sd.Type()&fs.ModeSymlink != 0 || !sd.IsDir() {
			q.warn("type:"+sdir, "skipped %s: not a directory (a symlink is never followed)", q.rel(sdir))
			continue
		}
		// Lstat here, not only the ReadDir type: this is the check that makes
		// the per-sender sweep below safe.
		if fi, lerr := os.Lstat(sdir); lerr != nil || fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
			q.warn("type:"+sdir, "skipped %s: not a directory (a symlink is never followed)", q.rel(sdir))
			continue
		}
		q.s.sweepTempFiles(quarantineSweep(sender))
		files, err := os.ReadDir(sdir)
		if err != nil {
			return nil, wrapError(KindConfig, op, "cannot read "+q.rel(sdir), "check the quarantine is readable", err)
		}
		for _, fe := range files {
			path := filepath.Join(sdir, fe.Name())
			msgID := msgIDFromName(fe.Name())
			if msgID == "" {
				if !strings.Contains(fe.Name(), ".tmp-") && !strings.HasSuffix(fe.Name(), quarantineReleasedSuffix) {
					q.warn("name:"+path, "skipped %s: not a quarantine file name", q.rel(path))
				}
				continue
			}
			fi, err := os.Lstat(path)
			if err != nil {
				continue // removed since ReadDir
			}
			if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				q.warn("type:"+path, "skipped %s: not a regular file (a symlink is never followed)", q.rel(path))
				continue
			}
			if fi.Size() > max {
				q.warn("size:"+path, "skipped %s: %d bytes, over the %d-byte bound", q.rel(path), fi.Size(), max)
				continue
			}
			out = append(out, quarantineEntry{sender: sender, msgID: msgID, path: path, mtime: fi.ModTime()})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].mtime.Equal(out[j].mtime) {
			return out[i].mtime.Before(out[j].mtime)
		}
		if out[i].sender != out[j].sender {
			return out[i].sender < out[j].sender
		}
		return out[i].msgID < out[j].msgID
	})
	return out, nil
}

// pruneLocked enforces the bounds. Called with the lock held.
func (q *QuarantineStore) pruneLocked(op, root string, now time.Time) ([]QuarantinePruned, error) {
	entries, err := q.scanLocked(op, root)
	if err != nil {
		return []QuarantinePruned{}, err
	}
	pruned := []QuarantinePruned{}
	touched := map[string]bool{}
	drop := func(e quarantineEntry, reason string) error {
		if err := os.Remove(e.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return wrapError(KindConfig, op, "cannot remove "+q.rel(e.path)+" while pruning the quarantine",
				"check the quarantine is writable", err)
		}
		touched[filepath.Dir(e.path)] = true
		pruned = append(pruned, QuarantinePruned{Sender: e.sender, MessageID: e.msgID, ReceivedAt: e.mtime, Reason: reason})
		q.warn("", "discarded message %s from %s (%s, received %s)", e.msgID, e.sender, reason, e.mtime.UTC().Format(time.RFC3339))
		return nil
	}
	finish := func(err error) ([]QuarantinePruned, error) {
		for dir := range touched {
			_ = syncDir(dir)
			if os.Remove(dir) == nil { // succeeds only when empty
				_ = syncDir(root)
			}
		}
		return pruned, err
	}

	cutoff := now.Add(-q.lim.MaxAge)
	kept := entries[:0:0]
	for _, e := range entries {
		if e.mtime.Before(cutoff) {
			if err := drop(e, QuarantinePrunedExpired); err != nil {
				return finish(err)
			}
			continue
		}
		kept = append(kept, e)
	}

	counts := map[string]int{}
	for _, e := range kept {
		counts[e.sender]++
	}
	entries, kept = kept, nil
	for _, e := range entries { // oldest first
		if counts[e.sender] > q.lim.MaxPerSender {
			counts[e.sender]--
			if err := drop(e, QuarantinePrunedSenderLimit); err != nil {
				return finish(err)
			}
			continue
		}
		kept = append(kept, e)
	}

	for len(kept) > q.lim.MaxTotal {
		if err := drop(kept[0], QuarantinePrunedTotalLimit); err != nil {
			return finish(err)
		}
		kept = kept[1:]
	}
	return finish(nil)
}

// List returns every message held for sender, oldest first. It does not take
// the lock: every file is replaced by rename, so a reader sees whole files. A
// file that is a symlink, oversize, malformed or names a different sender or id
// than its path is reported through Store.Warnings and left out. A symlinked
// quarantine or sender directory is an error.
func (q *QuarantineStore) List(sender string) ([]QuarantinedMessage, error) {
	const op = "quarantine list"
	if err := quarantineValidate(op, sender, "", false); err != nil {
		return nil, err
	}
	return q.listSender(op, sender)
}

func (q *QuarantineStore) listSender(op, sender string) ([]QuarantinedMessage, error) {
	root, ok, err := q.rootDir(op, false)
	if err != nil || !ok {
		return []QuarantinedMessage{}, err
	}
	sdir, ok, err := q.senderDir(op, root, sender, false)
	if err != nil || !ok {
		return []QuarantinedMessage{}, err
	}
	files, err := os.ReadDir(sdir)
	if err != nil {
		return nil, wrapError(KindConfig, op, "cannot read "+q.rel(sdir), "check the quarantine is readable", err)
	}
	out := []QuarantinedMessage{}
	for _, fe := range files {
		msgID := msgIDFromName(fe.Name())
		if msgID == "" {
			continue
		}
		path := filepath.Join(sdir, fe.Name())
		m, err := q.readEntry(path, sender, msgID)
		if errors.Is(err, fs.ErrNotExist) {
			continue // released or pruned since ReadDir
		}
		if err != nil {
			q.warn("read:"+path, "skipped %s: %s", q.rel(path), causeText(err))
			continue
		}
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].ReceivedAt.Equal(out[j].ReceivedAt) {
			return out[i].ReceivedAt.Before(out[j].ReceivedAt)
		}
		return out[i].MessageID < out[j].MessageID
	})
	return out, nil
}

// Release hands every message held for sender to deliver, oldest first, and
// removes them only after deliver returns nil. If deliver fails, nothing is
// removed and its error is returned, so a crash or failure before delivery
// completes leaves the messages quarantined (at-least-once; a consumer
// deduplicates by message id). The released messages are returned.
//
// The quarantine lock is held while deliver runs, so deliver should be quick.
// A concurrent Put waits at most lockAcquireTimeout (2s) and then fails with a
// lock-timeout error. A deliver that runs longer than lockStaleAfter (30s) can
// have its lock broken by another process; Release still removes only the ids
// it listed and handed to deliver.
//
// Release does not verify anything. The caller must verify each body against
// the sender's now-trusted key before acting on it.
func (q *QuarantineStore) Release(sender string, deliver func([]QuarantinedMessage) error) ([]QuarantinedMessage, error) {
	const op = "quarantine release"
	if err := quarantineValidate(op, sender, "", false); err != nil {
		return nil, err
	}
	if deliver == nil {
		return nil, newError(KindUsage, op, "no deliver function", "pass a function that takes the released messages")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	release, err := q.s.lockFile(quarantineLock)
	if err != nil {
		return nil, err
	}
	defer release()

	msgs, err := q.listSender(op, sender)
	if err != nil || len(msgs) == 0 {
		return msgs, err
	}
	if err := deliver(msgs); err != nil {
		return nil, err
	}
	root := filepath.Join(q.s.dir, QuarantineDirName)
	sdir := filepath.Join(root, sender)
	for i, m := range msgs {
		path := filepath.Join(sdir, m.MessageID+quarantineFileSuffix)
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			_ = syncDir(sdir)
			return msgs[:i], wrapError(KindConfig, op,
				fmt.Sprintf("delivered %d messages from %s but could not remove %s", len(msgs), sender, q.rel(path)),
				"remove it by hand; a later Release would deliver it again", err)
		}
	}
	_ = syncDir(sdir)
	if os.Remove(sdir) == nil {
		_ = syncDir(root)
	}
	return msgs, nil
}

// Release on trust (PLUGIN-58).
//
// Client.Inbox releases held messages from a sender once a key is pinned for
// it. Delivery is AT MOST ONCE per message id, in three steps:
//
//  1. releaseCollect (under the quarantine lock): every held message of a
//     sender with a pinned key is checked with verifyReceivedMessage, the
//     check Read applies (no new cryptography, invariant 9). One that fails
//     is removed, logged and reported as rejected. A version-1 file has no
//     signature: it is reported as unreleasable and left for MaxAge.
//  2. releaseMark (under the lock): each message to be delivered is renamed
//     from <id>.json to <id>.released and the sender directory is fsynced.
//     This is the durable "released" marker, written BEFORE the hand-off.
//  3. The caller hands the messages off, then releaseFinish removes the
//     .released files. If the hand-off reports an error, releaseUndo renames
//     them back so a later call delivers them.
//
// A process that dies after step 2 leaves .released files. They are never
// delivered again: releaseCollect removes any older than lockStaleAfter and
// logs each one, because it cannot tell whether the hand-off happened. A
// crash between step 2 and the hand-off therefore loses that message (it is
// logged); a crash after the hand-off does not deliver it twice.

// QuarantineUnreleasable names a held message from a now-trusted sender that
// can never be released. Its json tags are a contract surface
// (CONTRACTS-CLI.md, `inbox`).
type QuarantineUnreleasable struct {
	Sender     string    `json:"sender"`
	MessageID  string    `json:"message_id"`
	ReceivedAt time.Time `json:"received_at"`
	// Reason is QuarantineUnreleasableNoSignature.
	Reason string `json:"reason"`
}

// QuarantineUnreleasableNoSignature: the message was held in format version 1
// (by Put, or by a client older than PLUGIN-58), which kept the body but not
// the signature. It cannot be verified, so it is never delivered and never
// rejected early; it is pruned when it reaches MaxAge.
const QuarantineUnreleasableNoSignature = "no_signature_held"

// quarantineReleaseSet is what releaseCollect found.
type quarantineReleaseSet struct {
	// Verified are messages whose signature verified under the pinned key,
	// oldest first, with Body set. At most the limit passed in.
	Verified []Message
	// Rejected were held and failed verification; their files are removed.
	Rejected []RejectedMessage
	// Unreleasable are version-1 files of pinned senders.
	Unreleasable []QuarantineUnreleasable
	// Pending is how many held version-2 messages of pinned senders were not
	// examined because Verified reached the limit.
	Pending int
}

// releaseAddressedTo reports whether the reader self (a fully-qualified agent
// id) may take held message m. The quarantine is shared by every identity in
// the store, so a held message must only be released to an identity it was
// addressed to (security gate, PLUGIN-58). The recipient list To is covered
// by the signature, so a message that names recipients goes only to one of
// them; a tampered list fails verification. A message with NO recipients (a
// broadcast) cannot be signed or verified under signing format v1
// (canonical.go), so it is let through only to be rejected by
// verifyReceivedMessage, exactly as Read rejects one from a pinned sender; no
// body of it is ever delivered.
//
// Read uses the same function (verify.go verifyBatch,
// SIGN-9-FU-READ-RECIPIENT): a delivered message that does not name the
// reader is rejected as not_addressed_to_reader and is not quarantined. The
// comparison is exact, byte for byte: a case or whitespace variant of self is
// a different id (invariant 2). Keep one implementation for both paths.
func releaseAddressedTo(m Message, self string) bool {
	if self == "" {
		return false
	}
	if len(m.To) == 0 {
		return true
	}
	for _, to := range m.To {
		if to == self {
			return true
		}
	}
	return false
}

// releaseCollect is step 1. self is the reading identity's fully-qualified
// agent id; ring and ownBus are as for verifyReceivedMessage. Only messages
// addressed to self are considered (releaseAddressedTo); the rest stay held
// for the identity they were sent to. delivered names message ids already
// delivered (the inbox seen-set): a held copy of one is removed without
// delivery and logged. skip names ids to leave alone this time (the same id
// was read from the bus in this call).
func (q *QuarantineStore) releaseCollect(ring KeyRing, self, ownBus string, delivered, skip map[string]bool, limit int) (quarantineReleaseSet, error) {
	const op = "quarantine release"
	out := quarantineReleaseSet{Verified: []Message{}, Rejected: []RejectedMessage{}, Unreleasable: []QuarantineUnreleasable{}}
	if ring == nil {
		return out, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	release, err := q.s.lockFile(quarantineLock)
	if err != nil {
		return out, err
	}
	defer release()

	root, ok, err := q.rootDir(op, false)
	if err != nil || !ok {
		return out, err
	}
	senders, err := os.ReadDir(root)
	if err != nil {
		return out, wrapError(KindConfig, op, "cannot read "+q.rel(root), "check the quarantine is readable", err)
	}
	type held struct {
		m    QuarantinedMessage
		path string
	}
	var cands []held
	for _, sd := range senders {
		sender := sd.Name()
		if _, err := qualifyingBusID(sender); err != nil {
			continue // reported by scanLocked on the next Put or Prune
		}
		sdir, ok, err := q.senderDir(op, root, sender, false)
		if err != nil {
			q.warn("type:"+filepath.Join(root, sender), "skipped %s while releasing: %s", q.rel(filepath.Join(root, sender)), causeText(err))
			continue
		}
		if !ok {
			continue
		}
		q.releaseSweepStale(sdir, sender)

		if _, kerr := ring.MessagingKey(sender); kerr != nil {
			if !errors.Is(kerr, ErrNoTrustedKey) {
				// A damaged pin is an operator fault. Held messages are kept,
				// not rejected, until it is repaired.
				q.warn("key:"+sender, "not releasing held messages from %s: the pinned key cannot be used: %s", sender, causeText(kerr))
			}
			continue
		}
		msgs, err := q.listSender(op, sender)
		if err != nil {
			return out, err
		}
		for _, m := range msgs {
			cands = append(cands, held{m: m, path: filepath.Join(sdir, m.MessageID+quarantineFileSuffix)})
		}
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if !cands[i].m.ReceivedAt.Equal(cands[j].m.ReceivedAt) {
			return cands[i].m.ReceivedAt.Before(cands[j].m.ReceivedAt)
		}
		if cands[i].m.Sender != cands[j].m.Sender {
			return cands[i].m.Sender < cands[j].m.Sender
		}
		return cands[i].m.MessageID < cands[j].m.MessageID
	})

	touched := map[string]bool{}
	for _, h := range cands {
		m := h.m
		switch {
		case skip[m.MessageID]:
			continue
		case m.envelope == nil:
			out.Unreleasable = append(out.Unreleasable, QuarantineUnreleasable{
				Sender: m.Sender, MessageID: m.MessageID, ReceivedAt: m.ReceivedAt, Reason: QuarantineUnreleasableNoSignature,
			})
			q.warn("v1:"+h.path, "held message %s from %s CANNOT be released: it was quarantined without its signature (format version 1) and cannot be verified; it is not delivered and is pruned when it is %s old",
				m.MessageID, m.Sender, q.lim.MaxAge)
			continue
		case !releaseAddressedTo(*m.envelope, self):
			// Held for another identity in this store; it stays held.
			continue
		case delivered[m.MessageID]:
			if err := os.Remove(h.path); err == nil || errors.Is(err, fs.ErrNotExist) {
				touched[filepath.Dir(h.path)] = true
				q.warn("", "removed held message %s from %s without delivering it: that message id was already delivered", m.MessageID, m.Sender)
			}
			continue
		}
		if len(out.Verified) >= limit {
			out.Pending++
			continue
		}
		msg := *m.envelope
		msg.Body = m.Body
		// The read path's field checks first (bounded, printable ids, a
		// well-formed sent_at and bus path, the body against its size and
		// hash): the file is local, but nothing about it is trusted.
		var reason RejectionReason
		var verr error
		if verr = validateBatch(op, &Batch{Messages: []Message{msg}}); verr != nil {
			reason = RejectedNotCanonical
		} else {
			reason, verr = verifyReceivedMessage(ring, ownBus, msg)
		}
		if reason == "" && verr == nil {
			out.Verified = append(out.Verified, msg)
			continue
		}
		if reason == RejectedNoTrustedKey || reason == RejectedMalformedKey {
			// The pin went away or broke since the check above: keep it.
			continue
		}
		if reason == "" {
			reason = RejectedSignatureInvalid
		}
		if err := os.Remove(h.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return out, wrapError(KindConfig, op, "cannot remove "+q.rel(h.path)+" after it failed verification",
				"check the quarantine is writable", err)
		}
		touched[filepath.Dir(h.path)] = true
		detail := "verification failed"
		if verr != nil {
			detail = verr.Error()
		}
		q.warn("", "REJECTED held message %s from %s: it failed verification against the key now pinned for the sender (%s: %s); the body was discarded",
			m.MessageID, m.Sender, reason, safeText(detail, maxRejectionDetail))
		out.Rejected = append(out.Rejected, RejectedMessage{
			MessageID: msg.MessageID, Seq: msg.Seq, From: msg.From, Reason: reason,
			Detail: safeText("held in quarantine; failed verification against the key now pinned for the sender, body discarded: "+detail, maxRejectionDetail),
		})
	}
	q.syncTouched(root, touched)
	return out, nil
}

// releaseSweepStale removes .released files in sdir older than lockStaleAfter:
// markers left by a process that died after step 2. Each is logged. A younger
// one may belong to a release in progress in another process and is left.
func (q *QuarantineStore) releaseSweepStale(sdir, sender string) {
	files, err := os.ReadDir(sdir)
	if err != nil {
		return
	}
	now := q.now()
	removed := false
	for _, fe := range files {
		name := fe.Name()
		if !strings.HasSuffix(name, quarantineReleasedSuffix) {
			continue
		}
		id := strings.TrimSuffix(name, quarantineReleasedSuffix)
		if _, _, err := parseSignedMessageID(id); err != nil {
			continue
		}
		path := filepath.Join(sdir, name)
		fi, err := os.Lstat(path)
		if err != nil || !fi.Mode().IsRegular() {
			continue
		}
		if now.Sub(fi.ModTime()) <= lockStaleAfter {
			continue
		}
		if os.Remove(path) == nil {
			removed = true
			q.warn("", "held message %s from %s was marked released by a run that did not finish; it is NOT delivered again (at most once), and it may not have been delivered at all", id, sender)
		}
	}
	if removed {
		_ = syncDir(sdir)
	}
}

// syncTouched fsyncs each touched sender directory and removes it when empty.
func (q *QuarantineStore) syncTouched(root string, touched map[string]bool) {
	for dir := range touched {
		_ = syncDir(dir)
		if os.Remove(dir) == nil {
			_ = syncDir(root)
		}
	}
}

// releasePaths returns m's sender directory, held path and released path.
func (q *QuarantineStore) releasePaths(m Message) (sdir, heldPath, markPath string, err error) {
	if err := quarantineValidate("quarantine release", m.From, m.MessageID, true); err != nil {
		return "", "", "", err
	}
	sdir = filepath.Join(q.s.dir, QuarantineDirName, m.From)
	return sdir, filepath.Join(sdir, m.MessageID+quarantineFileSuffix), filepath.Join(sdir, m.MessageID+quarantineReleasedSuffix), nil
}

// releaseMark is step 2: the durable released marker, before the hand-off.
// If any message cannot be marked (it was pruned since releaseCollect, or the
// rename or fsync failed) every mark made here is undone and an error is
// returned, so the caller delivers nothing.
func (q *QuarantineStore) releaseMark(msgs []Message) error {
	const op = "quarantine release"
	if len(msgs) == 0 {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	release, err := q.s.lockFile(quarantineLock)
	if err != nil {
		return err
	}
	defer release()

	dirs := map[string]bool{}
	var done []Message
	fail := func(err error) error {
		q.undoLocked(done)
		return err
	}
	now := q.now()
	for _, m := range msgs {
		sdir, held, mark, err := q.releasePaths(m)
		if err != nil {
			return fail(err)
		}
		fi, err := os.Lstat(held)
		if err != nil || !fi.Mode().IsRegular() {
			return fail(wrapError(KindConfig, op, "held message "+m.MessageID+" from "+m.From+" is no longer in the quarantine; nothing was released",
				"run the read again", err))
		}
		if err := os.Rename(held, mark); err != nil {
			return fail(wrapError(KindConfig, op, "cannot mark held message "+m.MessageID+" as released; nothing was released",
				"check the quarantine is writable", err))
		}
		done = append(done, m)
		// The marker's age is what releaseSweepStale judges. Left at the
		// receive time it would look stale at once, so a failure here undoes
		// the whole mark.
		if err := os.Chtimes(mark, now, now); err != nil {
			return fail(wrapError(KindConfig, op, "cannot set the time of the released marker for "+m.MessageID+"; nothing was released",
				"check the quarantine is writable", err))
		}
		dirs[sdir] = true
	}
	for dir := range dirs {
		if err := syncDir(dir); err != nil {
			return fail(wrapError(KindConfig, op, "cannot flush the released marker in "+q.rel(dir)+" to disk; nothing was released",
				"check for a full or read-only filesystem", err))
		}
	}
	return nil
}

// releaseFinish is step 3 after a successful hand-off: the markers go. A
// marker that cannot be removed is logged; it is never delivered again.
func (q *QuarantineStore) releaseFinish(msgs []Message) {
	if len(msgs) == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	// Removing a marker needs no lock for correctness (no other step reads
	// a .released file except the stale sweep, which removes it too); the
	// lock only orders this with a concurrent prune of the same directory.
	if release, err := q.s.lockFile(quarantineLock); err == nil {
		defer release()
	}
	root := filepath.Join(q.s.dir, QuarantineDirName)
	touched := map[string]bool{}
	for _, m := range msgs {
		sdir, _, mark, perr := q.releasePaths(m)
		if perr != nil {
			continue
		}
		if rerr := os.Remove(mark); rerr != nil && !errors.Is(rerr, fs.ErrNotExist) {
			q.warn("", "delivered held message %s from %s but could not remove %s (%s); it is not delivered again", m.MessageID, m.From, q.rel(mark), causeText(rerr))
		}
		touched[sdir] = true
	}
	q.syncTouched(root, touched)
}

// releaseUndo is step 3 after a FAILED hand-off: the markers are renamed back
// so a later call delivers the messages.
func (q *QuarantineStore) releaseUndo(msgs []Message) {
	if len(msgs) == 0 {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	release, err := q.s.lockFile(quarantineLock)
	if err != nil {
		q.warn("", "could not return %d released message(s) to the quarantine after a failed hand-off (%s); they are not delivered again", len(msgs), causeText(err))
		return
	}
	defer release()
	q.undoLocked(msgs)
}

func (q *QuarantineStore) undoLocked(msgs []Message) {
	dirs := map[string]bool{}
	for _, m := range msgs {
		sdir, held, mark, err := q.releasePaths(m)
		if err != nil {
			continue
		}
		// Only a genuinely absent path is safe to rename onto: rename replaces an
		// existing file, and any other Lstat error means we cannot tell.
		if _, lerr := os.Lstat(held); !errors.Is(lerr, fs.ErrNotExist) {
			if lerr == nil {
				q.warn("", "could not return held message %s from %s to the quarantine: %s exists; it is not delivered again", m.MessageID, m.From, q.rel(held))
			} else {
				q.warn("", "could not return held message %s from %s to the quarantine: %s cannot be inspected (%s); it is not delivered again", m.MessageID, m.From, q.rel(held), causeText(lerr))
			}
			continue
		}
		if rerr := os.Rename(mark, held); rerr != nil {
			q.warn("", "could not return held message %s from %s to the quarantine (%s); it is not delivered again", m.MessageID, m.From, causeText(rerr))
			continue
		}
		// releaseMark set the mtime to the mark time; put back the receive
		// time, which is the prune order and the age bound.
		if back, rerr := q.readEntry(held, m.From, m.MessageID); rerr == nil && !back.ReceivedAt.IsZero() {
			_ = os.Chtimes(held, back.ReceivedAt, back.ReceivedAt)
		}
		dirs[sdir] = true
	}
	for dir := range dirs {
		_ = syncDir(dir)
	}
}
