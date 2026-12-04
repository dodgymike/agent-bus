package client

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Adopt (PLUGIN-86) copies ONE enrolled identity from an existing credential
// store into another store, normally a project store (ProjectScopeDir). It is
// the user-run replacement for moving a store directory by hand.
//
// What is copied. The identity's credential (written as a fresh
// identities.json holding only that identity, selected as current, so its bus
// certificate pins and bus signing key move with it), and these store entries
// when present: client-tls/ (the mTLS key pair the bus bound to the agent id,
// invariant 11), trusted-keys/ (peer key pins, with their .removed/
// tombstones), sender-policy.json, cursors.json, inbox-seen.json and
// quarantine/. Everything else at the top of the source is skipped and named
// in AdoptResult.Skipped: lock files, temp files, persisted session tokens
// (session-*.json, session-claim.json), the wake budget, operator files and a
// projects/ subdirectory (the default store holds every project store there).
// Below the top, dot-names other than trusted-keys/.removed are skipped and
// listed too (temp files, pin-removal staging, the trust store lock).
//
// The source is read without its locks. Every store file is replaced by an
// atomic rename, so no file is torn, but a write running at the same time can
// leave the copy with one file from before it and another from after it.
//
// The source is never written. Every file is written to the target 0600 and
// every directory 0700, through a temp file, fsync and rename; identities.json
// is written last, so an interrupted adopt leaves a target with no identity
// and a re-run finishes it (a target file byte-identical to its source is
// accepted as already copied).
//
// Refused before anything is written:
//   - the source is missing, is a symlink, or is not a directory (KindUsage);
//   - the source and target are the same directory (KindUsage);
//   - the source holds no identity (KindConfig), or several and agentID is ""
//     (KindUsage), or not agentID (KindConfig);
//   - the source tree holds a symlink or a non-regular file, or a file over
//     adoptMaxFileBytes, or more than adoptMaxEntries entries (KindConfig);
//   - the target already holds an identity or a pending enrolment, or a file
//     the copy would replace with different content (KindConfig).
//
// No error message and no field of AdoptResult carries key material.

// adoptCopied lists the top-level store entries Adopt copies besides
// identities.json, which it rewrites.
var adoptCopied = map[string]bool{
	ClientTLSDirName:     true,
	TrustedKeysDirName:   true,
	senderPolicyFileName: true,
	cursorsFileName:      true,
	inboxSeenFileName:    true,
	QuarantineDirName:    true,
}

// Bounds on the source tree. A store is a few small JSON and PEM files plus
// the quarantine; these bound the work a damaged or hostile tree can cause.
const (
	adoptMaxFileBytes = 16 << 20
	adoptMaxEntries   = 10000
	adoptMaxDepth     = 4
)

// AdoptResult is what Adopt did. Every field is public data.
type AdoptResult struct {
	// Identity is the PUBLIC half of the adopted identity.
	Identity Identity `json:"identity"`

	// From is the source store directory as given.
	From string `json:"from"`

	// StoreDir is the target store directory.
	StoreDir string `json:"store_dir"`

	// Copied lists the store-relative paths written (or found already
	// identical), identities.json last. Never nil.
	Copied []string `json:"copied"`

	// Skipped lists the top-level source entries not copied. Never nil.
	Skipped []string `json:"skipped"`

	// SourceKept is always true: Adopt copies and never deletes the source.
	SourceKept bool `json:"source_kept"`
}

type adoptEntry struct {
	rel  string // slash-separated store-relative path
	dir  bool
	info fs.FileInfo
}

// Adopt copies one identity from the store at from into the store at to.
// agentID selects the identity when the source holds several; "" means the
// source must hold exactly one. warnings are conditions to show the user (a
// source readable by other local users) and never contain key material.
func Adopt(from, to, agentID string) (res AdoptResult, warnings []string, err error) {
	const op = "adopt"
	if strings.TrimSpace(from) == "" {
		return res, nil, usagef(op, "pass --from <dir>, the store directory that holds the identity", "no source store named")
	}
	if strings.TrimSpace(to) == "" {
		return res, nil, usagef(op, "pass --project-scope <dir>", "no target store named")
	}
	info, lerr := os.Lstat(from)
	switch {
	case errors.Is(lerr, fs.ErrNotExist):
		return res, nil, usagef(op, "pass the directory that holds identities.json", "the source store %s does not exist", from)
	case lerr != nil:
		return res, nil, wrapError(KindUsage, op, "cannot stat the source store "+from, "pass a readable directory", lerr)
	case info.Mode()&fs.ModeSymlink != 0:
		return res, nil, usagef(op, "pass the real directory the link points to, not the link", "the source store %s is a symlink; adopt does not follow links", from)
	case !info.IsDir():
		return res, nil, usagef(op, "pass the store DIRECTORY, not a file in it", "the source store %s is not a directory", from)
	}
	if SameStoreDir(from, to) {
		return res, nil, usagef(op, "the identity is already in this store; nothing to do", "the source and target are the same store %s", to)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		warnings = append(warnings, fmt.Sprintf("source store directory %s is mode %#o (other local users could reach it); treat its keys as possibly compromised", from, perm))
	}

	// The source credential file: a regular file, not a link.
	src := &Store{dir: from}
	fi, lerr := os.Lstat(src.Path())
	switch {
	case errors.Is(lerr, fs.ErrNotExist):
		return res, warnings, newError(KindConfig, op, "the source store "+from+" holds no enrolled identity ("+storeFileName+" is missing)",
			"pass the store directory that `agent-busctl --identity <dir> whoami` reports an identity for")
	case lerr != nil:
		return res, warnings, wrapError(KindConfig, op, "cannot stat "+src.Path(), "check the file is readable by this user", lerr)
	case !fi.Mode().IsRegular():
		return res, warnings, newError(KindConfig, op, src.Path()+" is not a regular file", "adopt copies only regular files; replace the link with the file it points to")
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		warnings = append(warnings, fmt.Sprintf("source credential file %s is mode %#o (readable by other local users); treat every key in it as compromised", src.Path(), perm))
	}
	raw, err := adoptRead(src.Path(), fi)
	if err != nil {
		return res, warnings, err
	}
	d, err := src.parse(raw)
	if err != nil {
		return res, warnings, err
	}
	cred, err := adoptPick(d, from, agentID)
	if err != nil {
		return res, warnings, err
	}

	// The rest of the source tree, checked in full before anything is written.
	var entries []adoptEntry
	top, rerr := os.ReadDir(from)
	if rerr != nil {
		return res, warnings, wrapError(KindConfig, op, "cannot list the source store "+from, "check the directory is readable", rerr)
	}
	res.Skipped = []string{}
	for _, e := range top {
		name := e.Name()
		if name == storeFileName {
			continue
		}
		if !adoptCopied[name] {
			res.Skipped = append(res.Skipped, name)
			continue
		}
		if entries, err = adoptWalk(from, name, 1, entries, &res.Skipped); err != nil {
			return res, warnings, err
		}
	}

	// The target: lock it, then check it holds no identity and that no file
	// would be replaced.
	if ti, terr := os.Lstat(to); terr == nil && ti.Mode()&fs.ModeSymlink != 0 {
		return res, warnings, newError(KindConfig, op, "the target store "+to+" is a symlink", "remove the link; adopt writes only into a real directory")
	}
	dst, err := OpenStore(to)
	if err != nil {
		return res, warnings, err
	}
	warnings = append(warnings, dst.Warnings()...)
	release, err := dst.lock()
	if err != nil {
		return res, warnings, err
	}
	defer release()
	td, err := dst.load()
	if err != nil {
		return res, warnings, err
	}
	if len(td.Credentials) > 0 || len(td.Pending) > 0 {
		ids := make([]string, 0, len(td.Credentials))
		for _, c := range td.Credentials {
			ids = append(ids, c.AgentID)
		}
		what := "an enrolled identity (" + strings.Join(ids, ", ") + ")"
		if len(ids) == 0 {
			what = "a pending enrolment"
		}
		return res, warnings, newError(KindConfig, op, "the target store "+to+" already holds "+what+"; adopt never replaces an identity",
			"use the identity already there, or remove it first with `agent-busctl --project-scope <dir> logout`")
	}
	if tf, terr := os.Lstat(dst.Path()); terr == nil && !tf.Mode().IsRegular() {
		return res, warnings, newError(KindConfig, op, dst.Path()+" exists and is not a regular file", "move it aside, then re-run adopt")
	}
	skipSame := map[string]bool{}
	var conflicts []string
	for _, e := range entries {
		same, conflict, cerr := adoptCompare(from, to, e)
		if cerr != nil {
			return res, warnings, cerr
		}
		if conflict {
			conflicts = append(conflicts, e.rel)
		} else if same {
			skipSame[e.rel] = true
		}
	}
	if len(conflicts) > 0 {
		sort.Strings(conflicts)
		return res, warnings, newError(KindConfig, op,
			"the target store "+to+" already has different content at: "+strings.Join(conflicts, ", "),
			"move those entries out of the target store, then re-run adopt")
	}

	// Write. Directories first (entries are in walk order, parents first),
	// then files, then identities.json.
	res.Copied = []string{}
	touched := map[string]bool{to: true}
	for _, e := range entries {
		target := filepath.Join(to, filepath.FromSlash(e.rel))
		if e.dir {
			if err := os.Mkdir(target, storeDirMode); err != nil && !errors.Is(err, fs.ErrExist) {
				return res, warnings, wrapError(KindConfig, op, "cannot create "+target, "check the target store is writable", err)
			}
			if err := os.Chmod(target, storeDirMode); err != nil {
				return res, warnings, wrapError(KindConfig, op, "cannot set the mode of "+target, "check the target store is writable", err)
			}
			touched[filepath.Dir(target)] = true
			continue
		}
		if skipSame[e.rel] {
			// Already there with the same bytes: hold it to the same mode
			// as a copied file (PLUGIN-86 security finding 2).
			if ti, err := os.Lstat(target); err == nil && ti.Mode().Perm()&0o077 != 0 {
				if err := os.Chmod(target, storeFileMode); err != nil {
					return res, warnings, wrapError(KindConfig, op, "cannot set the mode of "+target, "run: chmod 600 "+target, err)
				}
				warnings = append(warnings, fmt.Sprintf("%s was mode %#o (readable by other local users); tightened to %#o — treat its contents as possibly exposed", target, ti.Mode().Perm(), storeFileMode))
			}
		} else {
			if err := adoptCopyFile(filepath.Join(from, filepath.FromSlash(e.rel)), target, e.info, !strings.Contains(e.rel, "/")); err != nil {
				return res, warnings, err
			}
			touched[filepath.Dir(target)] = true
		}
		res.Copied = append(res.Copied, e.rel)
	}
	for dir := range touched {
		if fh, err := os.Open(dir); err == nil {
			_ = fh.Sync()
			_ = fh.Close()
		}
	}
	dst.sweepTempFiles(identitiesFile)
	out := storeData{Version: storeFormatVersion, Current: cred.AgentID, Credentials: []Credential{cred}}
	if err := dst.save(out); err != nil {
		return res, warnings, err
	}
	res.Copied = append(res.Copied, storeFileName)
	res.Identity = cred.Identity
	res.From = from
	res.StoreDir = to
	res.SourceKept = true
	return res, warnings, nil
}

// adoptPick selects the credential to adopt.
func adoptPick(d storeData, from, agentID string) (Credential, error) {
	const op = "adopt"
	if len(d.Credentials) == 0 {
		return Credential{}, newError(KindConfig, op, "the source store "+from+" holds no enrolled identity",
			"pass the store directory that `agent-busctl --identity <dir> whoami` reports an identity for")
	}
	var cred Credential
	switch {
	case agentID != "":
		i := findCredential(d.Credentials, agentID)
		if i < 0 {
			return Credential{}, newError(KindConfig, op, "the source store "+from+" holds no identity "+safeText(agentID, 120),
				"list its identities with `agent-busctl --identity <dir> whoami --all` and pass the full agent id to --as")
		}
		cred = d.Credentials[i]
	case len(d.Credentials) > 1:
		ids := make([]string, 0, len(d.Credentials))
		for _, c := range d.Credentials {
			ids = append(ids, c.AgentID)
		}
		sort.Strings(ids)
		return Credential{}, usagef(op, "pass --as <agent-id> to choose one",
			"the source store %s holds %d identities (%s); adopt copies one", from, len(ids), strings.Join(ids, ", "))
	default:
		cred = d.Credentials[0]
	}
	if _, _, ok := splitQualifiedID(cred.AgentID); !ok || cred.PrivateKeySeed == "" {
		return Credential{}, newError(KindConfig, op, "the identity in "+from+" is incomplete (no fully-qualified agent id or no key)",
			"re-enrol from a fresh invite instead of adopting this store")
	}
	return cred, nil
}

// adoptWalk appends rel (relative to root) and, for a directory, everything
// under it. A symlink or a non-regular file anywhere refuses the adopt.
func adoptWalk(root, rel string, depth int, entries []adoptEntry, skipped *[]string) ([]adoptEntry, error) {
	const op = "adopt"
	path := filepath.Join(root, filepath.FromSlash(rel))
	info, err := os.Lstat(path)
	if err != nil {
		return nil, wrapError(KindConfig, op, "cannot stat "+path, "check the source store is readable", err)
	}
	if len(entries) >= adoptMaxEntries {
		return nil, newError(KindConfig, op, fmt.Sprintf("the source store %s holds more than %d entries", root, adoptMaxEntries), "prune the quarantine, then re-run adopt")
	}
	switch {
	case info.Mode()&fs.ModeSymlink != 0:
		return nil, newError(KindConfig, op, path+" is a symlink; adopt copies only regular files and directories", "replace the link with what it points to, then re-run adopt")
	case info.IsDir():
		if depth > adoptMaxDepth {
			return nil, newError(KindConfig, op, path+" is nested deeper than a credential store is", "move it out of the source store, then re-run adopt")
		}
		entries = append(entries, adoptEntry{rel: rel, dir: true, info: info})
		kids, err := os.ReadDir(path)
		if err != nil {
			return nil, wrapError(KindConfig, op, "cannot list "+path, "check the source store is readable", err)
		}
		for _, k := range kids {
			if adoptTransient(k.Name()) {
				*skipped = append(*skipped, rel+"/"+k.Name())
				continue
			}
			if entries, err = adoptWalk(root, rel+"/"+k.Name(), depth+1, entries, skipped); err != nil {
				return nil, err
			}
		}
		return entries, nil
	case info.Mode().IsRegular():
		if info.Size() > adoptMaxFileBytes {
			return nil, newError(KindConfig, op, fmt.Sprintf("%s is larger than %d bytes", path, adoptMaxFileBytes), "move it out of the source store, then re-run adopt")
		}
		return append(entries, adoptEntry{rel: rel, info: info}), nil
	default:
		return nil, newError(KindConfig, op, path+" is not a regular file or directory", "move it out of the source store, then re-run adopt")
	}
}

// adoptTransient reports a name below the top of the store that is not
// identity state: every dot-name except the trust tombstone directory. That
// covers temp files (".tmp-<hex>"), pin-removal staging (".removing-<hex>")
// and the trust store lock (".trust.lock"). Pins, tombstones and quarantine
// entries are named by agent id, and an agent id starts with its bus id, which
// never starts with a dot, so no identity state is skipped. (Matching ".tmp-"
// anywhere in a name skipped the pin of a peer named "tmp-...": PLUGIN-86
// security finding 1.) A quarantine temp file left by a crash is named
// "<msgid>.json.tmp-<hex>", not dot-named, so it is copied; the quarantine
// reader ignores and sweeps such names, and the copy is 0600.
func adoptTransient(name string) bool {
	return strings.HasPrefix(name, ".") && name != TrustTombstoneDirName
}

// adoptCompare reports whether the target already holds e: same is true when
// it holds identical content (a file) or a real directory (a directory);
// conflict is true when it holds something else.
func adoptCompare(from, to string, e adoptEntry) (same, conflict bool, err error) {
	target := filepath.Join(to, filepath.FromSlash(e.rel))
	ti, lerr := os.Lstat(target)
	if errors.Is(lerr, fs.ErrNotExist) {
		return false, false, nil
	}
	if lerr != nil {
		return false, false, wrapError(KindConfig, "adopt", "cannot stat "+target, "check the target store is readable", lerr)
	}
	if e.dir {
		return ti.IsDir() && ti.Mode()&fs.ModeSymlink == 0, !(ti.IsDir() && ti.Mode()&fs.ModeSymlink == 0), nil
	}
	if !ti.Mode().IsRegular() || ti.Size() != e.info.Size() {
		return false, true, nil
	}
	a, err := adoptRead(filepath.Join(from, filepath.FromSlash(e.rel)), e.info)
	if err != nil {
		return false, false, err
	}
	b, err := adoptRead(target, ti)
	if err != nil {
		return false, false, err
	}
	if bytes.Equal(a, b) {
		return true, false, nil
	}
	return false, true, nil
}

// adoptRead reads a regular file, refusing one that is no longer the file
// that was checked (replaced by a link or another file since) or that grew
// past adoptMaxFileBytes.
func adoptRead(path string, want fs.FileInfo) ([]byte, error) {
	const op = "adopt"
	fh, err := os.Open(path)
	if err != nil {
		return nil, wrapError(KindConfig, op, "cannot open "+path, "check the file is readable by this user", err)
	}
	defer fh.Close()
	got, err := fh.Stat()
	if err != nil {
		return nil, wrapError(KindConfig, op, "cannot stat "+path, "check the file is readable by this user", err)
	}
	if !got.Mode().IsRegular() || !os.SameFile(got, want) {
		return nil, newError(KindConfig, op, path+" changed while adopt was reading it", "re-run adopt when nothing else is writing the store")
	}
	b, err := io.ReadAll(io.LimitReader(fh, adoptMaxFileBytes+1))
	if err != nil {
		return nil, wrapError(KindConfig, op, "cannot read "+path, "check the file is readable by this user", err)
	}
	if len(b) > adoptMaxFileBytes {
		return nil, newError(KindConfig, op, fmt.Sprintf("%s is larger than %d bytes", path, adoptMaxFileBytes), "move it out of the source store, then re-run adopt")
	}
	return b, nil
}

// adoptCopyFile copies src to dst as a new 0600 file: temp file with O_EXCL,
// fsync, rename. dst was checked absent (or identical) under the target lock.
// The temp name follows the convention of the code that owns the directory,
// so a temp file left by a crash is one that code already ignores or sweeps:
// "<name>.tmp-" at the top of the store (Store.sweepTempFiles), ".tmp-" in a
// subdirectory (the trust store's writer).
func adoptCopyFile(src, dst string, info fs.FileInfo, topLevel bool) error {
	const op = "adopt"
	b, err := adoptRead(src, info)
	if err != nil {
		return err
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return wrapError(KindInternal, op, "cannot generate a temporary file name", "", err)
	}
	tmp := filepath.Join(filepath.Dir(dst), ".tmp-"+hex.EncodeToString(suffix[:]))
	if topLevel {
		tmp = dst + ".tmp-" + hex.EncodeToString(suffix[:])
	}
	fh, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, storeFileMode)
	if err != nil {
		return wrapError(KindConfig, op, "cannot create a temporary file beside "+dst, "check the target store is writable", err)
	}
	if _, err := fh.Write(b); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmp)
		return wrapError(KindConfig, op, "cannot write "+dst, "check for a full or read-only filesystem", err)
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmp)
		return wrapError(KindConfig, op, "cannot flush "+dst+" to disk", "check for a full or read-only filesystem", err)
	}
	if err := fh.Close(); err != nil {
		_ = os.Remove(tmp)
		return wrapError(KindConfig, op, "cannot close "+dst, "check for a full or read-only filesystem", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return wrapError(KindConfig, op, "cannot write "+dst, "check the target store is writable", err)
	}
	return nil
}
