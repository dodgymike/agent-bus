package client

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// The trust store: where a recipient gets the key it verifies WITH.
//
// # How a key gets here (PLUGIN-62, 2026-11-16)
//
// The messaging public key IS registered at enrolment (RELAY-13), and CRYPTO-4's
// GET /v1/keys/bundle serves it bus-attested; Client.FetchKeyBundle verifies
// that bundle under the bus signing key from the invite and COMPARES it with
// this store, but never writes here. A key reaches this store through:
//
//   - Client.TrustPeerByFingerprint (`agent-busctl trust add <id>
//     --fingerprint <hex>`, PLUGIN-62): it fetches and verifies the bundle and
//     pins through DirKeyRing.PinIfAbsent (PLUGIN-76) only when the key's
//     fingerprint equals the one the user passed; or
//   - Client.TrustPeer / DirKeyRing.Trust: an embedder supplying a key it got
//     out of band. It overwrites, so it is not a user-approval path.
//
// Until a sender's key is pinned, that sender's messages are unverifiable.
//
// # The consented rule: user-approved trust on first use (PLUGIN-50)
//
// DECISIONS.md "2026-11-15 — Sender trust" (PLUGIN-50) records the user's
// consent to replace the old no-TOFU rule FOR PEER MESSAGING KEYS ONLY with
// user-approved trust on first use. The bus TLS certificate is unaffected
// (invariant 11: pinned from the invite, no TOFU). The rule:
//
//   - The bus may SUPPLY a first key, attested under the bus signing key from
//     the invite. Supplying it does not make it trusted.
//   - A key is pinned only when a human passes its fingerprint and it matches
//     exactly. No auto-approve flag, setting, environment variable or hook may
//     pin a key, and none may be added: no default fingerprint, no prefix
//     match, no --yes, no prompt.
//   - A different pinned key is never replaced in one step: the user removes
//     it first, and the re-pin is reported as a key change (tombstone,
//     PLUGIN-56-FU).
//   - There is still no verification-optional switch and no --insecure.
//
// Residual risk, not hidden: a bus that can choose the first key can forge that
// sender's messages unless the user compared the fingerprint with the sender
// over a channel the bus does not control. If a test needs a trusted key, give
// it one; do not give the code a way to skip the check.

// TrustedKeysDirName is the trust store directory, inside the credential store
// directory. One file per peer.
const TrustedKeysDirName = "trusted-keys"

// trustedKeyFileSuffix is the extension of a trust-store file. The file NAME is
// the fully-qualified agent id, so `ls` answers "whose keys do I hold" without a
// parser, and a stale entry is removed with `rm`.
const trustedKeyFileSuffix = ".pub"

// trustedKeyFileMode is 0600 and trustedKeyDirMode is 0700 — the same posture
// the credential file has, and NOT for the same reason.
//
// These files hold PUBLIC keys; there is nothing here to keep secret. What is
// being protected is INTEGRITY: whoever can write this directory decides whose
// signatures this agent will accept, so a trust store any local user can modify
// is a trust store that proves nothing. Read permission is restricted only
// because a 0700 directory is the simplest way to get a 0700-equivalent write
// restriction, and the credential store is already 0700 anyway.
const (
	trustedKeyDirMode  fs.FileMode = 0o700
	trustedKeyFileMode fs.FileMode = 0o600
)

// maxTrustedKeyFileBytes bounds a trust-store file before it is read. A base64
// 32-byte key is 44 bytes; 4 KiB is three orders of magnitude of headroom and
// still finite, so a file that has been replaced with something enormous is
// refused rather than read into memory.
const maxTrustedKeyFileBytes = 4 << 10

// ErrNoTrustedKey reports that no messaging public key is held for a sender.
//
// It is a DISTINCT error from "the key I hold is malformed", because the two are
// different events with different remedies: the first is the ordinary state of
// the world before CRYPTO-4 (nobody has exchanged keys yet), the second means
// the local trust store is damaged or was written by hand incorrectly. Folding
// them together would bury an operator fault among a hundred routine ones.
var ErrNoTrustedKey = errors.New("client: no trusted messaging key for this sender")

// KeyRing resolves a fully-qualified sender id to the messaging public key this
// agent will verify that sender's messages with.
//
// It is an interface so an embedding agent can source trust from wherever it
// already keeps it — a config-management system, a hardware token, a directory
// service — without this package pretending to know. What it must NOT be is a
// source that takes the key from the message, the envelope or the bus: see the
// file comment, and verifySignedMessage's "WHICH KEY" section.
//
// A nil KeyRing is not an error condition to be worked around; it means "this
// agent trusts nobody", and every message is then unverifiable. Fail closed.
type KeyRing interface {
	// MessagingKey returns the trusted messaging public key for agentID, or an
	// error wrapping ErrNoTrustedKey when none is held.
	//
	// It must never return a key for an id it does not actually hold one for,
	// and must never derive one from the id.
	MessagingKey(agentID string) (ed25519.PublicKey, error)
}

// TrustedKey is one entry of the trust store: a peer and the key this agent
// will verify its messages with. Its json tags are a contract surface
// (CONTRACTS-CLI.md).
type TrustedKey struct {
	// AgentID is the fully-qualified `<bus-id>.<agent-id>` (invariant 2). It is
	// the ONLY thing a verification key is looked up by.
	AgentID string `json:"agent_id"`

	// PublicKey is the standard, padded base64 of the 32-byte Ed25519 messaging
	// public key. Public by definition; safe to print, and meant to be — this is
	// the value a peer hands over out of band.
	PublicKey string `json:"public_key"`
}

// DirKeyRing is the directory-backed trust store: one 0600 file per peer, named
// "<fully-qualified-agent-id>.pub", holding the standard base64 of a 32-byte
// Ed25519 messaging public key.
//
// The format is deliberately the dullest thing that could work — one key, one
// file, no index, no JSON envelope — because an operator has to be able to
// inspect, add and remove entries with `cat`, `cp` and `rm` during an incident,
// and because a corrupt index would take out trust in every peer at once
// whereas a corrupt file takes out one.
//
// Its methods are low-level and do NO letter-case check: Trust, PinIfAbsent,
// Remove and Tombstone act on exactly the id given, so an id that differs only
// in case from this identity's bus or from a held id names a separate file (or,
// on a case-insensitive file system, the same one). The case refusal is
// Client.CheckTrustPeerIDCase, which the Client trust methods (TrustPeer,
// TrustPeerByKey, TrustPeerByFingerprint, UntrustPeer) call before acting. A
// program that calls these methods directly must call it itself. It is not in
// path(): MessagingKey calls path() for every message read, and the check
// needs the credential and a directory scan.
type DirKeyRing struct {
	dir string
}

// NewDirKeyRing returns a trust store rooted at dir. It creates nothing: a
// missing directory is an EMPTY trust store, which is the correct reading (this
// agent has been given nobody's key) and means the common read path never has to
// write to disk.
func NewDirKeyRing(dir string) *DirKeyRing { return &DirKeyRing{dir: dir} }

// Dir returns the directory this trust store reads and writes.
func (r *DirKeyRing) Dir() string { return r.dir }

// MessagingKey implements KeyRing.
//
// agentID is used as a FILE NAME, so it is validated first — and not merely for
// tidiness. An unvalidated id is a path-traversal primitive: a "sender" of
// "../../.ssh/id_ed25519.pub" would otherwise make this function read a file
// outside the trust store and treat its contents as a trusted key. serverIDPattern
// admits no '/' and no NUL, and the fully-qualified check rejects "." and ".."
// outright.
func (r *DirKeyRing) MessagingKey(agentID string) (ed25519.PublicKey, error) {
	if r == nil || r.dir == "" {
		return nil, fmt.Errorf("%w: %s", ErrNoTrustedKey, safeText(agentID, 60))
	}
	path, err := r.path(agentID)
	if err != nil {
		return nil, err
	}
	raw, err := readTrustedKeyFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNoTrustedKey, safeText(agentID, 60))
	}
	var nr *notRegularPinError
	if errors.As(err, &nr) {
		id := safeText(agentID, 60)
		return nil, fmt.Errorf("the trusted messaging key file for %s is not a regular file (it is a %s); it was not read. Remove it with `agent-busctl trust remove %s` and pin the key again", id, nr.kind, id)
	}
	var big *oversizedPinError
	if errors.As(err, &big) {
		return nil, fmt.Errorf("the trusted messaging key file for %s is %d bytes; a key file holds one base64 line", safeText(agentID, 60), big.size)
	}
	if err != nil {
		return nil, &pinReadError{id: safeText(agentID, 60), err: err}
	}
	return decodeMessagingPublicKey(strings.TrimSpace(string(raw)))
}

// trustDirWhere names the trust store directory without its path
// (PLUGIN-130). DirKeyRing error texts reach CLI --json through Error(), and
// the trust store is under the credential store directory, which can be the
// identity-directory variable's value. A ring built by NewDirKeyRing on
// another directory is not under the store, hence "by default".
const trustDirWhere = "the trust store directory (by default " + TrustedKeysDirName + " in " + storeDirWhere + ")"

// trustTombstoneDirWhere names the tombstone directory without its path.
const trustTombstoneDirWhere = "the trust store tombstone directory (" + TrustTombstoneDirName + " in " + trustDirWhere + ")"

// pinReadError reports a pin that exists but cannot be read (PLUGIN-130). It
// names the pin by peer id, never by path: Error() renders the cause through
// causeText, which drops the path an *fs.PathError carries. Unwrap keeps the
// cause, so errors.As and errors.Is still see it (PLUGIN-127). It is not an
// *Error, so its kind and exit code are those of a plain error, as before.
type pinReadError struct {
	id  string
	err error
}

func (e *pinReadError) Error() string {
	return "cannot read the trusted messaging key for " + e.id + ": " + causeText(e.err)
}

func (e *pinReadError) Unwrap() error { return e.err }

// notRegularPinError reports a pin path whose opened file is not a regular
// file. kind names what it is instead, for the operator.
type notRegularPinError struct{ kind string }

func (e *notRegularPinError) Error() string { return "not a regular file: " + e.kind }

// oversizedPinError reports a pin file larger than maxTrustedKeyFileBytes.
type oversizedPinError struct{ size int64 }

func (e *oversizedPinError) Error() string {
	return fmt.Sprintf("pin file is %d bytes, more than %d", e.size, maxTrustedKeyFileBytes)
}

// readTrustedKeyFile returns the contents of the pin file at path
// (PLUGIN-56-FU-MESSAGINGKEY-REGULAR). A symlink is followed, as before, so a
// pin symlinked to a regular file still reads; but the contents are returned
// only if the file actually OPENED is a regular file of at most
// maxTrustedKeyFileBytes. A symlink to a FIFO, device or directory is refused
// without reading from it.
//
// The deciding check is on the open descriptor (f.Stat), not only on a path
// stat taken before the open, so a path swapped for a FIFO or device between a check and
// the read is still refused. The open is O_NONBLOCK, as in LoadInviteFile, so
// opening a FIFO with no writer returns at once instead of blocking. The read
// is also bounded by an io.LimitReader, so a file that grows after the fstat
// cannot be read without limit. A missing file returns an error wrapping
// fs.ErrNotExist.
//
// A path stat runs first so that a path that is already a device, FIFO or
// directory is refused without being opened (some devices act on open). The
// open also passes O_NOCTTY so that a tty swapped in after that stat cannot
// become the controlling terminal. The fstat after the open remains the check
// that decides.
func readTrustedKeyFile(path string) ([]byte, error) {
	pre, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !pre.Mode().IsRegular() {
		return nil, &notRegularPinError{kind: describeFileKind(pre.Mode())}
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &notRegularPinError{kind: describeFileKind(info.Mode())}
	}
	if info.Size() > maxTrustedKeyFileBytes {
		return nil, &oversizedPinError{size: info.Size()}
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxTrustedKeyFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxTrustedKeyFileBytes {
		return nil, &oversizedPinError{size: int64(len(raw))}
	}
	return raw, nil
}

// describeFileKind names a non-regular file mode in words for an error
// message.
//
// Every device, character or block, is reported as "device". Telling the two
// apart needs a character-device test, and the no-prompt guard
// (cmd/agent-busctl/noprompt_guard_test.go, check 4) allows that test only in
// cmd/agent-busctl/main.go, because it is how a terminal is detected. The
// refusal does not depend on the device type, and the operator's fix (trust
// remove, then pin again) is the same for both.
func describeFileKind(m fs.FileMode) string {
	switch {
	case m.IsDir():
		return "directory"
	case m&fs.ModeNamedPipe != 0:
		return "named pipe (FIFO)"
	case m&fs.ModeSocket != 0:
		return "socket"
	case m&fs.ModeDevice != 0:
		return "device"
	default:
		return "non-regular file (mode " + m.String() + ")"
	}
}

// Trust records pub as the key agentID's messages are verified with, REPLACING
// any key already held.
//
// Replacement is allowed and is NOT silent trust-on-first-use: something outside
// this process — a human, a deployment system — has decided this key belongs to
// this agent, and the whole point of an out-of-band trust store is that it says
// what it was told. What the client must never do is decide that for itself from
// something on the wire.
//
// Trust KEEPS its overwrite semantics (PLUGIN-76, DECISIONS.md 2026-11-16). It
// is for a caller that has already decided the key replaces whatever is held.
// `trust add` (PLUGIN-62) and any user-approval flow MUST use PinIfAbsent,
// which never replaces a different key and reports a key change after
// `trust remove`. Do not build "MessagingKey, compare, then Trust": that is a
// check-then-act gap PinIfAbsent closes by holding the trust store lock.
//
// The write holds the trust store lock and goes through a unique O_EXCL temp
// file, fsync, rename, then a directory fsync, so concurrent calls cannot
// interleave inside one file, a symlink planted at a predictable temp name is
// never followed, and a killed process cannot leave a half-written key behind.
func (r *DirKeyRing) Trust(agentID string, pub ed25519.PublicKey) error {
	path, err := r.preparePin(agentID, pub)
	if err != nil {
		return err
	}
	unlock, err := r.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return r.writePin(agentID, path, pub, true)
}

// PinOutcome says what PinIfAbsent did (PLUGIN-76).
type PinOutcome string

const (
	// PinFirstContact: no pin was held and no pin for this id was ever
	// removed (no tombstone). The key is now pinned.
	PinFirstContact PinOutcome = "first_contact"

	// PinKeyChange: no pin was held, but a pin for this id was removed
	// earlier (a tombstone exists) and its fingerprint differs from the new
	// key, or is unknown because the removed pin was damaged. The key is now
	// pinned. A caller MUST present this differently from a first contact,
	// with PreviousFingerprint.
	PinKeyChange PinOutcome = "key_change"

	// PinReinstated: no pin was held, a tombstone exists and its fingerprint
	// equals the new key's. The key that was removed is pinned again.
	PinReinstated PinOutcome = "reinstated"

	// PinAlreadyPinned: this exact key was already pinned. Nothing was
	// written; a retry is not an error.
	PinAlreadyPinned PinOutcome = "already_pinned"

	// PinRefused: a DIFFERENT key, or a damaged pin file, is held. Nothing
	// was written. Always returned with an error wrapping ErrPinConflict.
	PinRefused PinOutcome = "refused"
)

// ErrPinConflict reports that PinIfAbsent refused because a different key (or
// an undecodable pin file) is already pinned for the agent id. The pinned key
// is NOT replaced; the user removes it first (`trust remove`).
var ErrPinConflict = errors.New("client: a different messaging key is already pinned for this agent")

// PinResult is what PinIfAbsent reports. It has no json tags: the CLI output
// shape is PLUGIN-62's to define.
type PinResult struct {
	Outcome PinOutcome

	// Pinned is the key held for the agent after the call. On PinRefused it
	// is the EXISTING pin, left in place; its PublicKey is "" when that pin
	// file is damaged.
	Pinned TrustedKey

	// Fingerprint is MessagingKeyFingerprint of Pinned ("" when damaged).
	Fingerprint string

	// PreviousFingerprint is the tombstone's fingerprint of the last removed
	// key, set for PinKeyChange and PinReinstated. It is "" on PinKeyChange
	// when the removed pin was damaged (fingerprint unknown).
	PreviousFingerprint string
}

// PinIfAbsent pins pub for agentID only if no key is pinned for it. It is the
// primitive `trust add` (PLUGIN-62) must use (PLUGIN-76).
//
//   - A DIFFERENT pinned key, or a damaged pin file, is never replaced: the
//     result is PinRefused naming the pinned key and its fingerprint, and the
//     error wraps ErrPinConflict and quotes that fingerprint.
//   - The SAME key is PinAlreadyPinned with a nil error, so a retry returns
//     the original result and writes nothing (invariant 10).
//   - With no pin, the tombstone (Tombstone) decides the outcome: none is
//     PinFirstContact; a different or unknown removed fingerprint is
//     PinKeyChange with PreviousFingerprint; the same fingerprint is
//     PinReinstated. A re-pin after `trust remove` is never reported as a
//     first contact.
//
// The check and the write happen under the trust store lock, so two
// PinIfAbsent calls, or a PinIfAbsent and a Trust, cannot both see "absent".
// The write is a unique O_EXCL temp file, fsynced, then os.Link to the pin
// name. os.Link fails with EEXIST rather than replace a file that appeared
// outside the lock (a hand `cp`, an older binary); that case is re-read and
// reported as above. The directory is fsynced before returning.
//
// The fingerprint is MessagingKeyFingerprint (crypto/sha256); nothing here is
// new crypto (invariant 9).
func (r *DirKeyRing) PinIfAbsent(agentID string, pub ed25519.PublicKey) (PinResult, error) {
	path, err := r.preparePin(agentID, pub)
	if err != nil {
		return PinResult{}, err
	}
	unlock, err := r.lock()
	if err != nil {
		return PinResult{}, err
	}
	defer unlock()

	want := base64.StdEncoding.EncodeToString(pub)
	if res, held, perr := r.heldPin(agentID, path, want); held {
		return res, perr
	}
	res := PinResult{
		Outcome:     PinFirstContact,
		Pinned:      TrustedKey{AgentID: agentID, PublicKey: want},
		Fingerprint: MessagingKeyFingerprint(pub),
	}
	prev, removed, err := r.Tombstone(agentID)
	if err != nil {
		return PinResult{}, err
	}
	if removed {
		res.PreviousFingerprint = prev
		res.Outcome = PinKeyChange
		if prev != "" && prev == res.Fingerprint {
			res.Outcome = PinReinstated
		}
	}
	if werr := r.writePin(agentID, path, pub, false); werr != nil {
		if errors.Is(werr, fs.ErrExist) {
			// A pin appeared outside the lock between the check and the link.
			if res2, held, perr := r.heldPin(agentID, path, want); held {
				return res2, perr
			}
			return PinResult{}, wrapError(KindConfig, "trust",
				"the trust store entry for "+safeText(agentID, 60)+" changed while it was being pinned; nothing was pinned",
				"another process is editing the trust store outside agent-busctl; re-run", werr)
		}
		return PinResult{}, werr
	}
	return res, nil
}

// heldPin reports the PinIfAbsent result when a pin file exists at path:
// PinAlreadyPinned for the same key, PinRefused with ErrPinConflict
// otherwise. held is false when nothing is at path.
func (r *DirKeyRing) heldPin(agentID, path, want string) (res PinResult, held bool, err error) {
	cur, exists := readPinFile(path)
	if !exists {
		return PinResult{}, false, nil
	}
	res.Pinned = TrustedKey{AgentID: agentID, PublicKey: cur}
	if cur != "" {
		if k, derr := decodeMessagingPublicKey(cur); derr == nil {
			res.Fingerprint = MessagingKeyFingerprint(k)
		}
	}
	if cur != "" && cur == want {
		res.Outcome = PinAlreadyPinned
		return res, true, nil
	}
	res.Outcome = PinRefused
	what := "a different messaging key (fingerprint " + res.Fingerprint + ")"
	if res.Fingerprint == "" {
		what = "a damaged pin file that holds no valid key"
	}
	id := safeText(agentID, 60)
	return res, true, wrapError(KindRejected, "trust",
		id+" already has "+what+" pinned; it was NOT replaced",
		"if the key change is expected, confirm the new fingerprint with the sender out of band, run `agent-busctl trust remove "+id+"`, then pin the new key",
		ErrPinConflict)
}

// trustStoreLock is the trust store's one lock, "<trust store>/.trust.lock",
// taken through Store.lockFile so the ownership-token and stale-break logic is
// the shared implementation. The name is dot-prefixed and does not end in
// ".pub", so List never reads it as a pin. name is never written: nothing
// passes this descriptor to saveJSON or sweepTempFiles.
var trustStoreLock = storeFile{
	op:       "trust",
	name:     ".trust.lock-only",
	lockName: ".trust.lock",
	what:     "the trust store",
	lockWhat: "the trust store lock",
	busyWhat: "the trust store",
}

// lock takes the trust store lock. The directory must already exist.
// lockFile reads only Store.dir, so a Store rooted at the trust store
// directory is sufficient.
func (r *DirKeyRing) lock() (func(), error) {
	return (&Store{dir: r.dir}).lockFile(trustStoreLock)
}

// preparePin validates agentID and pub, then creates the store directory and
// returns the pin path. Nothing is created on invalid input.
func (r *DirKeyRing) preparePin(agentID string, pub ed25519.PublicKey) (string, error) {
	if r == nil || r.dir == "" {
		return "", newError(KindConfig, "trust", "no trust store directory", "pass --identity <dir> or set "+EnvIdentityDir)
	}
	if len(pub) != MessagingPublicKeySize {
		return "", newError(KindUsage, "trust",
			fmt.Sprintf("a messaging public key is %d bytes, got %d", MessagingPublicKeySize, len(pub)),
			"pass the base64 key exactly as the peer obtained it from Client.MessagingPublicKey (32 bytes, standard base64)")
	}
	path, err := r.path(agentID)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(r.dir, trustedKeyDirMode); err != nil {
		return "", wrapError(KindConfig, "trust", "cannot create "+trustDirWhere,
			"check the path is writable, or point --identity somewhere else", err)
	}
	return path, nil
}

// writePin writes pub to path through a unique O_EXCL temp file in the store
// directory (".tmp-<16 hex>", outside the ".pub" namespace), fsynced, then
// either renamed over path (replace) or hard-linked to it (no replace: the
// returned error wraps fs.ErrExist when path exists). The directory is fsynced
// afterwards. The caller holds the trust store lock.
//
// O_EXCL on a fresh random name means a symlink planted at a predictable temp
// name is never followed and two writers never share a temp file. A crash can
// leave a ".tmp-*" file behind; it is never read as a pin.
func (r *DirKeyRing) writePin(agentID, path string, pub ed25519.PublicKey, replace bool) error {
	id := safeText(agentID, 60)
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return wrapError(KindInternal, "trust", "cannot generate a temporary name", "re-run the command", err)
	}
	tmp := filepath.Join(r.dir, ".tmp-"+hex.EncodeToString(nonce[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, trustedKeyFileMode)
	if err != nil {
		return wrapError(KindConfig, "trust", "cannot write the trust store entry for "+id,
			"check the trust store directory is writable", err)
	}
	_, werr := f.WriteString(base64.StdEncoding.EncodeToString(pub) + "\n")
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return wrapError(KindConfig, "trust", "cannot write the trust store entry for "+id,
			"check for a full or read-only filesystem", werr)
	}
	if replace {
		if rerr := os.Rename(tmp, path); rerr != nil {
			_ = os.Remove(tmp)
			return wrapError(KindConfig, "trust", "cannot replace the trust store entry for "+id,
				"check the trust store directory is writable", rerr)
		}
	} else {
		lerr := os.Link(tmp, path)
		// The temp name is removed either way. If that fails after a
		// successful link, the pin is in place and the leftover ".tmp-*"
		// file is never read as a pin.
		_ = os.Remove(tmp)
		if lerr != nil {
			if errors.Is(lerr, fs.ErrExist) {
				return lerr
			}
			return wrapError(KindConfig, "trust", "cannot create the trust store entry for "+id,
				"check the trust store directory is writable and the filesystem supports hard links", lerr)
		}
	}
	if serr := syncTrustDir(r.dir); serr != nil {
		return wrapError(KindConfig, "trust", "wrote the trust store entry for "+id+" but could not flush the directory",
			"check for a full or read-only filesystem, then re-run", serr)
	}
	return nil
}

// List returns every entry in the trust store, sorted by agent id.
//
// A file whose contents do not decode is reported as an ENTRY WITH AN EMPTY
// PublicKey rather than dropped, because "you hold a broken key for this peer"
// and "you hold no key for this peer" produce the same symptom — every message
// rejected — with completely different remedies, and a listing that hides the
// first sends the operator looking for the wrong one.
func (r *DirKeyRing) List() ([]TrustedKey, error) {
	if r == nil || r.dir == "" {
		return []TrustedKey{}, nil
	}
	entries, err := os.ReadDir(r.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []TrustedKey{}, nil
	}
	if err != nil {
		return nil, wrapError(KindConfig, "trust", "cannot read "+trustDirWhere,
			"check the directory is readable by this user", err)
	}
	out := make([]TrustedKey, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, trustedKeyFileSuffix) {
			continue
		}
		agentID := strings.TrimSuffix(name, trustedKeyFileSuffix)
		entry := TrustedKey{AgentID: agentID}
		if pub, kerr := r.MessagingKey(agentID); kerr == nil {
			entry.PublicKey = base64.StdEncoding.EncodeToString(pub)
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out, nil
}

// Remove deletes the pin for agentID and reports what was pinned (PLUGIN-56).
//
// existed is false, with a nil error, when no pin was held: removing an absent
// pin is the same end state, so a retry is not an error. removed.PublicKey is
// "" when the file existed but did not hold a decodable key; it is removed
// anyway, because a damaged pin cannot be used and removing it is the
// remedy.
//
// The file is first RENAMED to a random, short, dot-prefixed name in the same
// directory (".removing-<16 hex>"), outside the ".pub" namespace, and only then
// read and deleted. The rename is atomic and the name is unique per call, so
// the key reported is the key this call actually removed, even if a concurrent
// Trust or Remove runs between the steps. The short name also means any pin
// that Trust could create can be removed (a suffix on a long id could exceed
// the 255-byte filename limit). A crash between rename and delete leaves a
// ".removing-*" file that is never read as a pin. The directory is fsynced
// after the delete so a crash cannot bring a revoked pin back.
//
// The staged file is read by following a symlink, as MessagingKey does, so
// `trust remove` reports the same fingerprint `trust show` printed. Both read
// through readTrustedKeyFile: only a regular file of at most
// maxTrustedKeyFileBytes is read; anything else is reported as damaged.
// os.Remove deletes only the link.
//
// Before the pin is moved, its fingerprint is recorded durably in a tombstone
// (see Tombstone); if that write fails the pin is left in place. Remove never
// deletes a tombstone.
//
// Remove holds the trust store lock (PLUGIN-76), as Trust and PinIfAbsent do.
// The rename-and-reread above still covers a pin written outside the lock.
//
// agentID is validated by path() first; an unqualified or traversal id is a
// usage error and nothing is touched.
func (r *DirKeyRing) Remove(agentID string) (removed TrustedKey, existed bool, err error) {
	if r == nil || r.dir == "" {
		return TrustedKey{}, false, newError(KindConfig, "trust", "no trust store directory", "pass --identity <dir> or set "+EnvIdentityDir)
	}
	path, err := r.path(agentID)
	if err != nil {
		return TrustedKey{}, false, err
	}
	removed = TrustedKey{AgentID: agentID}
	// A missing store holds no pin; do not create it just to take the lock.
	if _, serr := os.Stat(r.dir); errors.Is(serr, fs.ErrNotExist) {
		return removed, false, nil
	}
	// The trust store lock (PLUGIN-76) serialises Remove with Trust and
	// PinIfAbsent, so a PinIfAbsent never observes "no pin" between this
	// call's rename and its tombstone write.
	unlock, lerr := r.lock()
	if lerr != nil {
		return TrustedKey{}, false, lerr
	}
	defer unlock()
	var nonce [8]byte
	if _, rerr := rand.Read(nonce[:]); rerr != nil {
		return TrustedKey{}, false, wrapError(KindInternal, "trust", "cannot generate a staging name", "re-run the command", rerr)
	}
	// The tombstone is written BEFORE the pin is moved, so no crash can leave
	// the pin gone with nothing recording it (PLUGIN-56-FU-REMOVE-DOWNGRADE).
	// If the tombstone cannot be written, nothing is removed.
	pre, preExists := readPinFile(path)
	if preExists {
		if terr := r.writeTombstone(agentID, pre); terr != nil {
			return TrustedKey{}, false, wrapError(KindConfig, "trust", "cannot record a tombstone for "+safeText(agentID, 60)+"; the pin was NOT removed",
				"check the trust store directory is writable and the filesystem is not full, then re-run", terr)
		}
	}
	staging := filepath.Join(r.dir, ".removing-"+hex.EncodeToString(nonce[:]))
	if rerr := os.Rename(path, staging); rerr != nil {
		if errors.Is(rerr, fs.ErrNotExist) {
			return removed, false, nil
		}
		return TrustedKey{}, false, wrapError(KindConfig, "trust", "cannot remove the trust store entry for "+safeText(agentID, 60),
			"check the trust store directory is writable", rerr)
	}
	// Read as MessagingKey does: follow a symlink, regular file only, size
	// bounded. Anything else is reported as damaged and deleted.
	removed.PublicKey, _ = readPinFile(staging)
	// A concurrent Trust may have replaced the pin between the first read and
	// the rename. Record the key actually removed; the staged file is not
	// deleted until that record is durable.
	if !preExists || removed.PublicKey != pre {
		if terr := r.writeTombstone(agentID, removed.PublicKey); terr != nil {
			return TrustedKey{}, false, wrapError(KindConfig, "trust", "the trust store entry for "+safeText(agentID, 60)+" was moved aside to "+filepath.Base(staging)+" in "+trustDirWhere+" but its tombstone could not be written",
				"check for a full or read-only filesystem; the moved-aside file is no longer read as a pin", terr)
		}
	}
	if derr := os.Remove(staging); derr != nil && !errors.Is(derr, fs.ErrNotExist) {
		return TrustedKey{}, false, wrapError(KindConfig, "trust", "the trust store entry for "+safeText(agentID, 60)+" was moved aside but could not be deleted: "+filepath.Base(staging)+" in "+trustDirWhere,
			"delete that file by hand; it is no longer read as a pin", derr)
	}
	if serr := syncTrustDir(r.dir); serr != nil {
		return TrustedKey{}, false, wrapError(KindConfig, "trust", "removed the trust store entry for "+safeText(agentID, 60)+" but could not flush the directory",
			"check for a full or read-only filesystem, then re-run; removal is idempotent", serr)
	}
	return removed, true, nil
}

// readPinFile reads a pin file the way Remove reports it: follow a symlink,
// regular file only, at most maxTrustedKeyFileBytes. pub is the standard
// base64 of the key, or "" when the file holds no valid key. exists is false
// only when the path is genuinely absent (fs.ErrNotExist); any other Lstat
// error (EACCES, ENOTDIR, EIO) reports exists=true with no key, a damaged pin,
// so PinIfAbsent refuses rather than pinning over a path it could not inspect.
func readPinFile(path string) (pub string, exists bool) {
	raw, err := readTrustedKeyFile(path)
	if err != nil {
		if _, lerr := os.Lstat(path); errors.Is(lerr, fs.ErrNotExist) {
			return "", false
		}
		return "", true // dangling symlink, not a regular file, oversized or unreadable: a damaged pin
	}
	key, err := decodeMessagingPublicKey(strings.TrimSpace(string(raw)))
	if err != nil {
		return "", true
	}
	return base64.StdEncoding.EncodeToString(key), true
}

// Tombstones (PLUGIN-56-FU-REMOVE-DOWNGRADE).
//
// Remove records the fingerprint of every pin it deletes in a tombstone:
// "<trust store>/.removed/<agent-id>.fpr", one line holding the lowercase hex
// SHA-256 fingerprint (MessagingKeyFingerprint) of the removed key, or the
// word "unknown" when the removed pin file held no valid key. Without it, a
// pin removed by mistake or by a prompt-injected model would make a later
// approval of a DIFFERENT key look like a first contact rather than a key
// change; with it, `trust add` (PLUGIN-62) can show the old fingerprint
// against the new one.
//
// Tombstones have no expiry and nothing in this package deletes one: Remove
// only replaces it with the fingerprint of a newer removed key, and never
// replaces a known fingerprint with "unknown". An expiry would reopen the
// downgrade after the window. A tombstone is removed only by hand (`rm`).
//
// The directory is dot-prefixed and the suffix is not ".pub", so a tombstone
// is never read as a pin. The name is no longer than the pin's, so every id
// that can be pinned can be tombstoned.

// TrustTombstoneDirName is the tombstone directory inside the trust store.
const TrustTombstoneDirName = ".removed"

const (
	trustTombstoneSuffix  = ".fpr"
	trustTombstoneUnknown = "unknown"
)

// TrustTombstone records that a pin for AgentID was removed. Its json tags
// are a contract surface (CONTRACTS-CLI.md).
type TrustTombstone struct {
	AgentID string `json:"agent_id"`
	// Fingerprint is the lowercase hex SHA-256 of the last removed key, or ""
	// when that pin was damaged or the tombstone itself is unreadable. A
	// tombstone with an empty Fingerprint still means "not a first contact".
	Fingerprint string `json:"fingerprint"`
}

func (r *DirKeyRing) tombstonePath(agentID string) (string, error) {
	if _, err := r.path(agentID); err != nil {
		return "", err
	}
	return filepath.Join(r.dir, TrustTombstoneDirName, agentID+trustTombstoneSuffix), nil
}

// Tombstone reports whether a pin for agentID has ever been removed through
// Remove, and the fingerprint of the last removed key ("" if unknown). It
// does not look at the current pin: an id can be pinned AND tombstoned after
// a re-pin. A missing store or tombstone is (removed=false, nil error).
func (r *DirKeyRing) Tombstone(agentID string) (fingerprint string, removed bool, err error) {
	if r == nil || r.dir == "" {
		return "", false, nil
	}
	p, err := r.tombstonePath(agentID)
	if err != nil {
		return "", false, err
	}
	fingerprint, removed = readTombstoneFile(p)
	return fingerprint, removed, nil
}

// Tombstones lists every tombstone, sorted by agent id.
func (r *DirKeyRing) Tombstones() ([]TrustTombstone, error) {
	if r == nil || r.dir == "" {
		return []TrustTombstone{}, nil
	}
	dir := filepath.Join(r.dir, TrustTombstoneDirName)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []TrustTombstone{}, nil
	}
	if err != nil {
		return nil, wrapError(KindConfig, "trust", "cannot read "+trustTombstoneDirWhere,
			"check the directory is readable by this user", err)
	}
	out := make([]TrustTombstone, 0, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, trustTombstoneSuffix) {
			continue
		}
		fp, _ := readTombstoneFile(filepath.Join(dir, name))
		out = append(out, TrustTombstone{AgentID: strings.TrimSuffix(name, trustTombstoneSuffix), Fingerprint: fp})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out, nil
}

// readTombstoneFile reads one tombstone. Anything present but unreadable or
// malformed is reported as removed with an unknown fingerprint, so it fails
// toward "key change" and never toward "first contact".
//
// The read goes through readTrustedKeyFile: the decision is made on the opened
// descriptor (regular file only, O_NONBLOCK, bounded), so a FIFO or device
// swapped in after a path stat can neither block nor be read without limit.
// A tombstone is 64 hex characters, far under maxTrustedKeyFileBytes.
func readTombstoneFile(p string) (fingerprint string, removed bool) {
	if _, err := os.Lstat(p); err != nil {
		// Only a genuine not-exist means "never pinned". Any other error
		// (EACCES, ENOTDIR, EIO, ...) fails toward key change (PLUGIN-111).
		return "", !errors.Is(err, fs.ErrNotExist)
	}
	raw, err := readTrustedKeyFile(p)
	if err != nil {
		return "", true
	}
	v := strings.TrimSpace(string(raw))
	if len(v) == 64 && strings.Trim(v, "0123456789abcdef") == "" {
		return v, true
	}
	return "", true
}

// writeTombstone records pubB64 (standard base64, "" for a damaged pin) as
// the last removed key for agentID: temp file, fsync, rename, fsync the
// directory. A damaged pin does not overwrite an existing tombstone.
func (r *DirKeyRing) writeTombstone(agentID, pubB64 string) error {
	p, err := r.tombstonePath(agentID)
	if err != nil {
		return err
	}
	body := trustTombstoneUnknown
	if pubB64 != "" {
		pub, derr := decodeMessagingPublicKey(pubB64)
		if derr != nil {
			return wrapError(KindInternal, "trust", "cannot fingerprint the removed key for "+safeText(agentID, 60), "re-run the command", derr)
		}
		body = MessagingKeyFingerprint(pub)
	} else if _, had := readTombstoneFile(p); had {
		return nil
	}
	fail := func(msg string, e error) error {
		return wrapError(KindConfig, "trust", msg+" for "+safeText(agentID, 60),
			"check the trust store directory is writable and the filesystem is not full", e)
	}
	dir := filepath.Dir(p)
	if err := os.Mkdir(dir, trustedKeyDirMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return fail("cannot create the tombstone directory", err)
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New(trustTombstoneDirWhere + " is not a directory")
		}
		return fail("cannot use the tombstone directory", err)
	}
	if err := syncTrustDir(r.dir); err != nil {
		return fail("cannot flush the trust store directory", err)
	}
	var nonce [8]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return fail("cannot generate a temporary name", err)
	}
	tmp := filepath.Join(dir, ".tmp-"+hex.EncodeToString(nonce[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, trustedKeyFileMode)
	if err != nil {
		return fail("cannot write the tombstone", err)
	}
	_, werr := f.WriteString(body + "\n")
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, p)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return fail("cannot write the tombstone", werr)
	}
	if err := syncTrustDir(dir); err != nil {
		return fail("cannot flush the tombstone directory", err)
	}
	return nil
}

// syncTrustDir fsyncs a directory so a rename or unlink in it is durable. It
// is separate from clientcert.go's syncDir because that one labels its errors
// as client-cert failures.
func syncTrustDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	serr := d.Sync()
	cerr := d.Close()
	if serr != nil {
		return serr
	}
	return cerr
}

// CaseVariants reports how this store holds agentID across letter case
// (SIGN-9-FU-OWNBUS-CASE-REFUSAL): exact is true when a pin or tombstone is
// held under exactly that spelling, and variants lists, sorted and without
// duplicates, every held id that equals agentID when letter case is ignored
// but is spelled differently.
//
// It compares directory entry NAMES only and reads no pin, so it is cheap and
// a damaged pin does not hide a variant. A name that is not itself a valid
// fully-qualified id is ignored. It takes no lock: it is a check on a
// user-typed id before a CLI command acts, not part of the read path, and
// MessagingKey does not call it.
func (r *DirKeyRing) CaseVariants(agentID string) (exact bool, variants []string, err error) {
	if r == nil || r.dir == "" {
		return false, nil, nil
	}
	seen := map[string]bool{}
	scan := func(dir, suffix, where string) error {
		// Something that is not a directory holds no entries; the
		// subcommand that runs next reports it with its own message.
		if info, serr := os.Stat(dir); serr == nil && !info.IsDir() {
			return nil
		}
		entries, rerr := os.ReadDir(dir)
		if errors.Is(rerr, fs.ErrNotExist) {
			return nil
		}
		if rerr != nil {
			return wrapError(KindConfig, "trust", "cannot read "+where,
				"check the directory is readable by this user", rerr)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || strings.HasPrefix(name, ".") || !strings.HasSuffix(name, suffix) {
				continue
			}
			id := strings.TrimSuffix(name, suffix)
			// Only a name that is itself a valid id is compared:
			// strings.EqualFold folds some non-ASCII runes to ASCII (U+212A
			// to 'k', U+017F to 's'), so a planted non-ASCII name would
			// otherwise block an ASCII id with a suggestion that cannot be used.
			if _, qerr := qualifyingBusID(id); qerr != nil {
				continue
			}
			switch {
			case id == agentID:
				exact = true
			case strings.EqualFold(id, agentID) && !seen[id]:
				seen[id] = true
				variants = append(variants, id)
			}
		}
		return nil
	}
	if err := scan(r.dir, trustedKeyFileSuffix, trustDirWhere); err != nil {
		return false, nil, err
	}
	if err := scan(filepath.Join(r.dir, TrustTombstoneDirName), trustTombstoneSuffix, trustTombstoneDirWhere); err != nil {
		return false, nil, err
	}
	sort.Strings(variants)
	return exact, variants, nil
}

// path maps a fully-qualified agent id to its file, refusing anything that is
// not one. See MessagingKey for why this is a security check and not validation
// for its own sake.
func (r *DirKeyRing) path(agentID string) (string, error) {
	if _, err := qualifyingBusID(agentID); err != nil {
		return "", newError(KindUsage, "trust",
			"not a fully-qualified agent id: "+safeText(agentID, 60),
			"use the fully-qualified `<bus-id>.<agent-id>`; find it with `agent-busctl agents`")
	}
	return filepath.Join(r.dir, agentID+trustedKeyFileSuffix), nil
}

// decodeMessagingPublicKey parses the base64 form of a 32-byte Ed25519
// messaging public key.
//
// The length check is not cosmetic: ed25519.Verify PANICS on a wrong-size public
// key rather than returning false, so a key that never gets past this function
// is a key that can never reach that panic. Strict() base64 rejects
// non-canonical padding, so one key has exactly one spelling.
func decodeMessagingPublicKey(encoded string) (ed25519.PublicKey, error) {
	if encoded == "" {
		return nil, errors.New("the messaging public key is empty")
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("the messaging public key is not valid standard base64: %v", err)
	}
	if len(raw) != MessagingPublicKeySize {
		return nil, fmt.Errorf("a messaging public key is %d bytes, got %d", MessagingPublicKeySize, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}
