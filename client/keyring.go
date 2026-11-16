package client

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The trust store: where a recipient gets the key it verifies WITH.
//
// # How a key gets here (CORRECTED 2026-11-16, CRYPTO-4)
//
// The messaging public key IS registered at enrolment (RELAY-13), and CRYPTO-4's
// GET /v1/keys/bundle serves it bus-attested; Client.FetchKeyBundle verifies
// that bundle under the bus signing key from the invite and COMPARES it with
// this store, but never writes here. A key reaches this store only through
// Client.TrustPeer — an explicit act; the user-run `trust add` is PLUGIN-62.
//
// The consequence is not hidden and must not be softened: on a bus where nobody
// has exchanged keys, EVERY message is unverifiable, every body is discarded,
// and the cursor advances past all of them. That is the honest state of the
// world until CRYPTO-4 lands, and it is strictly better than the alternative.
//
// # DO NOT INVENT A FALLBACK
//
// There is no trust-on-first-use, no "trust the key the bus handed over", no
// verification-optional switch and no --insecure, and none may be added. Each of
// them turns the signature into theatre: a bus that can choose the verification
// key can forge any message from any sender, which is precisely the property the
// messaging key exists to deny it. If a test needs a trusted key, give it one —
// do not give the code a way to skip the check.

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
	info, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", ErrNoTrustedKey, safeText(agentID, 60))
	}
	if err != nil {
		return nil, fmt.Errorf("cannot read the trusted messaging key for %s: %v", safeText(agentID, 60), err)
	}
	if info.Size() > maxTrustedKeyFileBytes {
		return nil, fmt.Errorf("the trusted messaging key file for %s is %d bytes; a key file holds one base64 line", safeText(agentID, 60), info.Size())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cannot read the trusted messaging key for %s: %v", safeText(agentID, 60), err)
	}
	return decodeMessagingPublicKey(strings.TrimSpace(string(raw)))
}

// Trust records pub as the key agentID's messages are verified with, replacing
// any key already held.
//
// Replacement is allowed and is NOT silent trust-on-first-use: something outside
// this process — a human, a deployment system — has decided this key belongs to
// this agent, and the whole point of an out-of-band trust store is that it says
// what it was told. What the client must never do is decide that for itself from
// something on the wire.
func (r *DirKeyRing) Trust(agentID string, pub ed25519.PublicKey) error {
	if r == nil || r.dir == "" {
		return newError(KindConfig, "trust", "no trust store directory", "pass --identity <dir> or set "+EnvIdentityDir)
	}
	if len(pub) != MessagingPublicKeySize {
		return newError(KindUsage, "trust",
			fmt.Sprintf("a messaging public key is %d bytes, got %d", MessagingPublicKeySize, len(pub)),
			"pass the base64 key exactly as the peer obtained it from Client.MessagingPublicKey (32 bytes, standard base64)")
	}
	path, err := r.path(agentID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.dir, trustedKeyDirMode); err != nil {
		return wrapError(KindConfig, "trust", "cannot create the trust store directory "+r.dir,
			"check the path is writable, or point --identity somewhere else", err)
	}
	body := base64.StdEncoding.EncodeToString(pub) + "\n"
	// Written through a temp file and an atomic rename so a killed process can
	// never leave a HALF-WRITTEN key behind. A truncated key is not a harmless
	// corruption: it is a key that fails to decode, which turns every message
	// from that peer into a rejection until somebody notices.
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, trustedKeyFileMode)
	if err != nil {
		return wrapError(KindConfig, "trust", "cannot write the trust store entry for "+safeText(agentID, 60),
			"check the trust store directory is writable", err)
	}
	if _, werr := f.WriteString(body); werr != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return wrapError(KindConfig, "trust", "cannot write the trust store entry for "+safeText(agentID, 60),
			"check for a full or read-only filesystem", werr)
	}
	if serr := f.Sync(); serr != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return wrapError(KindConfig, "trust", "cannot flush the trust store entry for "+safeText(agentID, 60),
			"check for a full or read-only filesystem", serr)
	}
	if cerr := f.Close(); cerr != nil {
		_ = os.Remove(tmp)
		return wrapError(KindConfig, "trust", "cannot close the trust store entry for "+safeText(agentID, 60),
			"check for a full or read-only filesystem", cerr)
	}
	if rerr := os.Rename(tmp, path); rerr != nil {
		_ = os.Remove(tmp)
		return wrapError(KindConfig, "trust", "cannot replace the trust store entry for "+safeText(agentID, 60),
			"check the trust store directory is writable", rerr)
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
		return nil, wrapError(KindConfig, "trust", "cannot read the trust store directory "+r.dir,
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
// `trust remove` reports the same fingerprint `trust show` printed. It is
// stricter than MessagingKey: only a regular file of at most
// maxTrustedKeyFileBytes is read; anything else is reported as damaged.
// os.Remove deletes only the link.
//
// Before the pin is moved, its fingerprint is recorded durably in a tombstone
// (see Tombstone); if that write fails the pin is left in place. Remove never
// deletes a tombstone.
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
			return TrustedKey{}, false, wrapError(KindConfig, "trust", "the trust store entry for "+safeText(agentID, 60)+" was moved aside to "+staging+" but its tombstone could not be written",
				"check for a full or read-only filesystem; the moved-aside file is no longer read as a pin", terr)
		}
	}
	if derr := os.Remove(staging); derr != nil && !errors.Is(derr, fs.ErrNotExist) {
		return TrustedKey{}, false, wrapError(KindConfig, "trust", "the trust store entry for "+safeText(agentID, 60)+" was moved aside but could not be deleted: "+staging,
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
// only when nothing is at path.
func readPinFile(path string) (pub string, exists bool) {
	info, err := os.Stat(path)
	if err != nil {
		if _, lerr := os.Lstat(path); lerr != nil {
			return "", false
		}
		return "", true // a dangling symlink: a damaged pin
	}
	if !info.Mode().IsRegular() || info.Size() > maxTrustedKeyFileBytes {
		return "", true
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", true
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
		return nil, wrapError(KindConfig, "trust", "cannot read the trust store tombstone directory "+dir,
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
func readTombstoneFile(p string) (fingerprint string, removed bool) {
	if _, err := os.Lstat(p); err != nil {
		return "", false
	}
	info, err := os.Stat(p)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxTrustedKeyFileBytes {
		return "", true
	}
	raw, err := os.ReadFile(p)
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
			err = errors.New(dir + " is not a directory")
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
