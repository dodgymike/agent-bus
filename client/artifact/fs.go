package artifact

// Receive-side filesystem safety for Phase 1 artifacts (ART-13; ART-1 rulings
// D7, D9, D10).
//
// What this file guarantees, and what it does not:
//
//   - The received bytes are written as ONE opaque regular file. Nothing is
//     scanned, executed, decompressed or extracted, so archive bombs and
//     decompression bombs have no reachable code path here. Tests assert that
//     no non-test file in this package imports archive/*, compress/*, os/exec
//     or plugin, that none of those is in the package's dependency closure,
//     and that no first-party package in the closure references
//     os.StartProcess or the syscall exec functions (ART-22).
//   - Malware and content scanning is an EXTERNAL boundary. "Received and
//     digest-verified" is the only claim made. It does not mean the content is
//     safe to open; a caller that wants scanning runs its own scanner on the
//     written file.
//   - The file name is advisory and must pass ValidateFileName. It is never a
//     path: it is joined to a destination directory the CALLER names.
//   - The file is published only after it is fsynced and its size and SHA-256
//     match what the caller expects, and it never replaces or writes through
//     anything already at the target name.
//
// Stdlib only (invariant 8). SHA-256 comes from crypto/sha256 and is used only
// as a digest to compare against the expected value (invariant 9).

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// FileMode is the permission of every published artifact file.
const FileMode os.FileMode = 0o600

// tempPrefix starts with '.', which ValidateFileName refuses, so a temp file
// name can never equal an allowed final name.
const tempPrefix = ".artifact-tmp-"

// Errors specific to WriteFile. Test with errors.Is; the returned error wraps
// one of these with detail.
//
// WriteFile also returns sentinels shared with the envelope (envelope.go), so
// one condition has one name across Decode and WriteFile:
//   - ErrInvalidName: the file name is outside the allow-list (ValidateFileName).
//   - ErrSizeMismatch: fewer bytes than the expected size.
//   - ErrTrailingBytes: more bytes than the expected size.
//   - ErrDigestMismatch: the bytes do not hash to the expected SHA-256.
var (
	// ErrDestination: the destination is missing, not a directory, a
	// symlink, owned by another user, or group- or world-writable without
	// the sticky bit (checkDestinationOwner).
	ErrDestination = errors.New("artifact: unusable destination directory")
	// ErrExists: something already exists at the target name. It is left as is.
	ErrExists = errors.New("artifact: target name already exists")
	// ErrPublished: the verified file WAS published at the returned path, but
	// a later step (directory fsync, temp-name removal) failed. WriteFile
	// returns the path together with this error. The file content is correct;
	// its name may not survive a crash if the directory fsync failed.
	ErrPublished = errors.New("artifact: published, but a step after publishing failed")
)

// ValidateFileName is the single implementation of the ruled artifact filename
// allow-list (ART-1 D9). Encode, Decode and WriteFile all call it. A name is
// valid when it is 1..MaxNameBytes bytes, every byte is in [A-Za-z0-9._-], and
// it does not start with '.'. The last rule also excludes "." and "..".
// Because '/' and '\' are outside the allow-list, a valid name has no path
// separator and cannot be absolute or traverse. Because the set is ASCII,
// there is no Unicode normalization, case-folding or homoglyph question. The
// allow-list also has no space, '=' or LF, which keeps the envelope header
// line unambiguous.
//
// A refusal wraps ErrInvalidName. The error text names the rule and never
// repeats the name's bytes, so it is safe to log when the name came from an
// untrusted envelope header.
//
// Not covered: Windows reserved device names (CON, NUL, ...) and a leading '-'
// are accepted. Both are valid on the POSIX filesystems this targets.
func ValidateFileName(name string) error {
	const rule = "want 1..%d bytes of [A-Za-z0-9._-], not starting with '.'"
	if len(name) == 0 {
		return fmt.Errorf("%w: name is empty; "+rule, ErrInvalidName, MaxNameBytes)
	}
	if len(name) > MaxNameBytes {
		return fmt.Errorf("%w: name is %d bytes; "+rule, ErrInvalidName, len(name), MaxNameBytes)
	}
	if name[0] == '.' {
		return fmt.Errorf("%w: name starts with '.'; "+rule, ErrInvalidName, MaxNameBytes)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '.', c == '_', c == '-':
		default:
			return fmt.Errorf("%w: byte at offset %d is not allowed; "+rule, ErrInvalidName, i, MaxNameBytes)
		}
	}
	return nil
}

// WriteFile publishes data as dir/name and returns the published path.
//
// Order of operations (ART-1 D10):
//  1. name passes ValidateFileName; dir is an existing directory and is not a
//     symlink (checked with Lstat, so a symlinked final component is refused).
//     On Unix, dir must also be owned by this process's effective uid or by
//     root, and must not be group- or world-writable unless the sticky bit is
//     set (checkDestinationOwner).
//  2. Nothing may already exist at dir/name, including a dangling symlink.
//  3. A fresh temp file is created in dir with O_CREATE|O_EXCL at FileMode,
//     written, and fsynced.
//  4. The temp file is read back from disk and its size and SHA-256 compared
//     to wantSize and wantSHA256. On mismatch the temp file is deleted.
//  5. The temp file is hard-linked to dir/name. link(2) never replaces an
//     existing entry and never follows a symlink at the new name, so the
//     no-replace guarantee holds even if something appears at dir/name after
//     step 2. dir is fsynced, the temp name is removed, and dir is fsynced
//     again.
//
// Only after WriteFile returns nil is the artifact durable under its final name;
// that is the point at which a caller may acknowledge delivery. An error
// wrapping ErrPublished comes with a non-empty path: the file is there and
// verified, but the step named in the error failed. Every other error comes
// with an empty path and nothing published.
//
// dir is passed through filepath.Clean before it is checked, so a trailing
// "/" or "/." does not let a symlinked destination through.
//
// The filesystem must support hard links. If it does not, WriteFile fails; it
// does not fall back to rename(2), which would replace an existing file.
//
// The caller must own dir. Step 1 refuses the two cases in which another
// local user could rename or unlink the verified temp file and put their own
// file at the temp name before step 5 links it: dir owned by another user,
// and dir writable by other users without the sticky bit. An attacker who can
// rename entries in dir's PARENTS can still race the Lstat check in step 1;
// that is outside this function's threat model. A crash between steps 3 and 5 can leave a file
// named ".artifact-tmp-*" in dir; it is never mistaken for an artifact
// because valid names cannot start with '.'.
func WriteFile(dir, name string, data []byte, wantSize int64, wantSHA256 [sha256.Size]byte) (string, error) {
	if err := ValidateFileName(name); err != nil {
		return "", err
	}
	if dir == "" {
		return "", fmt.Errorf("%w: destination directory is empty", ErrDestination)
	}
	// Clean before Lstat: lstat(2) follows a symlink when the path ends in
	// "/" or "/.", which would let a symlinked destination through.
	dir = filepath.Clean(dir)
	dfi, err := os.Lstat(dir)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %v", ErrDestination, dir, err)
	}
	if dfi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %s is a symlink; name the real directory", ErrDestination, dir)
	}
	if !dfi.IsDir() {
		return "", fmt.Errorf("%w: %s is not a directory", ErrDestination, dir)
	}
	if err := checkDestinationOwner(dir, dfi); err != nil {
		return "", err
	}

	target := filepath.Join(dir, name)
	if _, err := os.Lstat(target); err == nil {
		return "", fmt.Errorf("%w: %s", ErrExists, target)
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("artifact: cannot check %s: %w", target, err)
	}

	if err := checkSize(int64(len(data)), wantSize, "received"); err != nil {
		return "", err
	}

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return "", fmt.Errorf("artifact: cannot generate a temporary file name: %w", err)
	}
	tmp := filepath.Join(dir, tempPrefix+hex.EncodeToString(suffix[:]))

	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL, FileMode)
	if err != nil {
		return "", fmt.Errorf("artifact: cannot create a temporary file in %s: %w", dir, err)
	}
	// From here on the temp file must not be left behind on any error path.
	fail := func(e error) (string, error) {
		_ = f.Close()
		_ = os.Remove(tmp)
		return "", e
	}
	// Set the mode explicitly: OpenFile's mode is filtered by the umask.
	if err := f.Chmod(FileMode); err != nil {
		return fail(fmt.Errorf("artifact: cannot set mode on %s: %w", tmp, err))
	}
	if _, err := f.Write(data); err != nil {
		return fail(fmt.Errorf("artifact: cannot write %s: %w", tmp, err))
	}
	if err := f.Sync(); err != nil {
		return fail(fmt.Errorf("artifact: cannot fsync %s: %w", tmp, err))
	}
	if err := verifyFile(f, wantSize, wantSHA256); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("artifact: cannot close %s: %w", tmp, err)
	}

	if err := publishNoReplace(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	// From here on the verified file exists at target. Every failure returns
	// target AND an error wrapping ErrPublished, so a caller can tell its own
	// publish from a file someone else put there (a retry would get ErrExists).
	// Fsync the directory first so the new name is durable even if removing
	// the temp name fails.
	if err := syncDir(dir); err != nil {
		_ = os.Remove(tmp)
		return target, fmt.Errorf("%w: %s: cannot fsync %s, so the new name may not survive a crash: %v", ErrPublished, target, dir, err)
	}
	if err := os.Remove(tmp); err != nil {
		return target, fmt.Errorf("%w: %s: cannot remove temporary %s (safe to delete): %v", ErrPublished, target, tmp, err)
	}
	if err := syncDir(dir); err != nil {
		return target, fmt.Errorf("%w: %s: cannot fsync %s after removing the temporary name: %v", ErrPublished, target, dir, err)
	}
	return target, nil
}

// checkDestinationOwner refuses a destination directory in which a local
// user other than this process or root could rename or unlink entries. That
// user could replace the verified temp file between the read-back in step 4
// and the link in step 5, and WriteFile would publish their bytes under the
// artifact's name. The rule (ART-21):
//
//   - dir must be owned by the effective uid or by root (uid 0). The owner of
//     a directory can always change its mode and remove any entry in it, so
//     no mode is safe in a directory owned by another user. Root is allowed
//     because root can replace the file however dir is set up.
//   - dir must not be group- or world-writable (mode&0o022) unless the
//     sticky bit is set. With the sticky bit, only the owner of an entry,
//     the owner of dir, and root can rename or unlink it, and by the first
//     rule those are this process or root. Other users can still create
//     names in a sticky dir; that cannot change the temp file, and a name
//     created at the target makes link(2) fail with ErrExists.
//
// The check runs only where statUID can read the owner, which is every Unix
// (owner_unix.go). Elsewhere (owner_other.go, e.g. Windows) the permission
// bits are synthesized and do not describe who can write, so neither rule
// applies.
func checkDestinationOwner(dir string, fi os.FileInfo) error {
	uid, ok := statUID(fi)
	if !ok {
		return nil
	}
	return checkOwnerMode(dir, uid, os.Geteuid(), fi.Mode())
}

// checkOwnerMode applies the two rules above to an owner uid, this process's
// effective uid and the directory mode. It is separate from
// checkDestinationOwner so the owner rule can be tested without root.
func checkOwnerMode(dir string, uid uint64, euid int, m os.FileMode) error {
	if euid < 0 || (uid != uint64(euid) && uid != 0) {
		return fmt.Errorf("%w: %s is owned by uid %d, not by this user (uid %d) or root; another user could replace the file before it is published. Use a directory you own",
			ErrDestination, dir, uid, euid)
	}
	if m.Perm()&0o022 != 0 && m&os.ModeSticky == 0 {
		return fmt.Errorf("%w: %s has mode %04o, which is group- or world-writable without the sticky bit; another user could replace the file before it is published. Run chmod go-w on it, or use a directory only you can write",
			ErrDestination, dir, m.Perm())
	}
	return nil
}

// verifyFile re-reads f from the start and checks its size and SHA-256.
func verifyFile(f *os.File, wantSize int64, wantSHA256 [sha256.Size]byte) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("artifact: cannot re-read %s: %w", f.Name(), err)
	}
	h := sha256.New()
	// Read at most one byte past the expected size, so an oversized file is
	// detected without reading all of it.
	n, err := io.Copy(h, io.LimitReader(f, wantSize+1))
	if err != nil {
		return fmt.Errorf("artifact: cannot re-read %s: %w", f.Name(), err)
	}
	if err := checkSize(n, wantSize, "wrote"); err != nil {
		return err
	}
	if got := h.Sum(nil); !bytes.Equal(got, wantSHA256[:]) {
		return fmt.Errorf("%w: got %x, expected %x", ErrDigestMismatch, got, wantSHA256[:])
	}
	return nil
}

// checkSize compares a byte count with the expected size using the envelope's
// sentinels: ErrSizeMismatch when short, ErrTrailingBytes when long. A
// negative wantSize is always "long", since every count is >= 0.
func checkSize(got, wantSize int64, verb string) error {
	switch {
	case got < wantSize:
		return fmt.Errorf("%w: %s %d bytes, expected %d", ErrSizeMismatch, verb, got, wantSize)
	case got > wantSize:
		return fmt.Errorf("%w: %s %d bytes, expected %d", ErrTrailingBytes, verb, got, wantSize)
	}
	return nil
}

// publishNoReplace makes tmp visible as target without ever replacing or
// following anything at target. link(2) fails with EEXIST if target exists in
// any form, including a symlink or a dangling symlink.
func publishNoReplace(tmp, target string) error {
	if err := os.Link(tmp, target); err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("%w: %s", ErrExists, target)
		}
		return fmt.Errorf("artifact: cannot publish %s (the filesystem must support hard links): %w", target, err)
	}
	return nil
}

// syncDir fsyncs a directory so a link or unlink in it is durable.
func syncDir(dir string) error {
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
