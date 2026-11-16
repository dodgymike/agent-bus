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

// quarantineFormatVersion is the "version" field of a quarantined message
// document. This is a client-local file, not a bus on-disk record type or a
// wire protocol version.
const quarantineFormatVersion = 1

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
// largest body plus a fixed allowance for the JSON framing, the two ids (at
// most 256 and 85 bytes) and the timestamp.
func (l QuarantineLimits) maxFileBytes() int64 {
	return int64(base64.StdEncoding.EncodedLen(l.MaxBodyBytes)) + 4096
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

	// warnMu guards warned and warnCount.
	warnMu    sync.Mutex
	warned    map[string]bool
	warnCount int
}

// Quarantine returns the quarantine store inside s with the given bounds.
// It creates nothing until the first Put.
func (s *Store) Quarantine(lim QuarantineLimits) *QuarantineStore {
	return &QuarantineStore{s: s, lim: lim.withDefaults(), now: time.Now, warned: map[string]bool{}}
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
			return false, wrapError(KindConfig, op, "cannot create "+dir,
				"check the store directory is writable", merr)
		}
		_ = syncDir(parent)
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return false, wrapError(KindConfig, op, "cannot stat "+dir, "check the store directory is readable", err)
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return false, newError(KindConfig, op, dir+" is a symlink; the quarantine refuses to follow it",
			"remove the symlink; nothing outside the store directory is read or written")
	}
	if !fi.IsDir() {
		return false, newError(KindConfig, op, dir+" exists and is not a directory",
			"move it out of the way")
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		if cerr := os.Chmod(dir, quarantineDirMode); cerr != nil {
			return false, wrapError(KindConfig, op,
				fmt.Sprintf("%s is mode %#o and could not be tightened to %#o", dir, perm, quarantineDirMode),
				"run: chmod 700 "+dir, cerr)
		}
		q.warn("", "directory %s was mode %#o; tightened to %#o", dir, perm, quarantineDirMode)
	}
	return true, nil
}

// readEntry reads one quarantined message file. It refuses a symlink, a
// non-regular file and a file over the size bound BEFORE reading it, and
// re-checks after open that the file opened is the file that was checked.
func (q *QuarantineStore) readEntry(path, sender, msgID string) (QuarantinedMessage, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return QuarantinedMessage{}, err
	}
	if fi.Mode()&fs.ModeSymlink != 0 {
		return QuarantinedMessage{}, fmt.Errorf("%s is a symlink; refused", path)
	}
	if !fi.Mode().IsRegular() {
		return QuarantinedMessage{}, fmt.Errorf("%s is not a regular file; refused", path)
	}
	max := q.lim.maxFileBytes()
	if fi.Size() > max {
		return QuarantinedMessage{}, fmt.Errorf("%s is %d bytes, over the %d-byte bound; refused unread", path, fi.Size(), max)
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
		return QuarantinedMessage{}, fmt.Errorf("%s changed while it was opened; refused", path)
	}
	raw, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return QuarantinedMessage{}, err
	}
	if int64(len(raw)) > max {
		return QuarantinedMessage{}, fmt.Errorf("%s grew past the %d-byte bound while it was read; refused", path, max)
	}
	var d quarantineDoc
	if err := json.Unmarshal(raw, &d); err != nil {
		return QuarantinedMessage{}, fmt.Errorf("%s is not a quarantine document: %v", path, err)
	}
	if d.Version != quarantineFormatVersion {
		return QuarantinedMessage{}, fmt.Errorf("%s has format version %d, want %d", path, d.Version, quarantineFormatVersion)
	}
	if d.Sender != sender || d.MessageID != msgID {
		return QuarantinedMessage{}, fmt.Errorf("%s names sender %s message %s, which does not match its path",
			path, safeText(d.Sender, 60), safeText(d.MessageID, 90))
	}
	if len(d.Body) > q.lim.MaxBodyBytes {
		return QuarantinedMessage{}, fmt.Errorf("%s holds a %d-byte body, over the %d-byte bound; refused", path, len(d.Body), q.lim.MaxBodyBytes)
	}
	return QuarantinedMessage{Sender: d.Sender, MessageID: d.MessageID, ReceivedAt: d.ReceivedAt, Body: d.Body}, nil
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
func (q *QuarantineStore) Put(sender, msgID string, body []byte) (QuarantinePutResult, error) {
	const op = "quarantine put"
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
				"message "+msgID+" from "+sender+" is already on disk but cannot be read: "+rerr.Error(),
				"inspect or remove "+path+"; it is not overwritten", rerr)
		}
		if bytes.Equal(held.Body, body) {
			return QuarantinePutResult{Duplicate: true, Pruned: []QuarantinePruned{}}, nil
		}
		q.warn("", "refused message %s from %s: a different body is already quarantined under that id (invariant 10); the original is kept",
			msgID, sender)
		return QuarantinePutResult{}, wrapError(KindRejected, op,
			"message "+msgID+" from "+sender+" is already quarantined with a different body; refused",
			"the original is kept; a message id names one body", ErrQuarantineConflict)
	} else if !errors.Is(lerr, fs.ErrNotExist) {
		return QuarantinePutResult{}, wrapError(KindConfig, op, "cannot stat "+path, "check the quarantine is readable", lerr)
	}

	now := q.now()
	doc := quarantineDoc{Version: quarantineFormatVersion, Sender: sender, MessageID: msgID, ReceivedAt: now, Body: body}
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
		return nil, wrapError(KindConfig, op, "cannot read "+root, "check the quarantine is readable", err)
	}
	max := q.lim.maxFileBytes()
	var out []quarantineEntry
	for _, sd := range senders {
		sender := sd.Name()
		sdir := filepath.Join(root, sender)
		if _, err := qualifyingBusID(sender); err != nil {
			q.warn("name:"+sdir, "skipped %s: not a fully-qualified sender id", sdir)
			continue
		}
		if sd.Type()&fs.ModeSymlink != 0 || !sd.IsDir() {
			q.warn("type:"+sdir, "skipped %s: not a directory (a symlink is never followed)", sdir)
			continue
		}
		// Lstat here, not only the ReadDir type: this is the check that makes
		// the per-sender sweep below safe.
		if fi, lerr := os.Lstat(sdir); lerr != nil || fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir() {
			q.warn("type:"+sdir, "skipped %s: not a directory (a symlink is never followed)", sdir)
			continue
		}
		q.s.sweepTempFiles(quarantineSweep(sender))
		files, err := os.ReadDir(sdir)
		if err != nil {
			return nil, wrapError(KindConfig, op, "cannot read "+sdir, "check the quarantine is readable", err)
		}
		for _, fe := range files {
			path := filepath.Join(sdir, fe.Name())
			msgID := msgIDFromName(fe.Name())
			if msgID == "" {
				if !strings.Contains(fe.Name(), ".tmp-") {
					q.warn("name:"+path, "skipped %s: not a quarantine file name", path)
				}
				continue
			}
			fi, err := os.Lstat(path)
			if err != nil {
				continue // removed since ReadDir
			}
			if fi.Mode()&fs.ModeSymlink != 0 || !fi.Mode().IsRegular() {
				q.warn("type:"+path, "skipped %s: not a regular file (a symlink is never followed)", path)
				continue
			}
			if fi.Size() > max {
				q.warn("size:"+path, "skipped %s: %d bytes, over the %d-byte bound", path, fi.Size(), max)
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
			return wrapError(KindConfig, op, "cannot remove "+e.path+" while pruning the quarantine",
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
		return nil, wrapError(KindConfig, op, "cannot read "+sdir, "check the quarantine is readable", err)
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
			q.warn("read:"+path, "skipped %s: %v", path, err)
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
				fmt.Sprintf("delivered %d messages from %s but could not remove %s", len(msgs), sender, path),
				"remove it by hand; a later Release would deliver it again", err)
		}
	}
	_ = syncDir(sdir)
	if os.Remove(sdir) == nil {
		_ = syncDir(root)
	}
	return msgs, nil
}
