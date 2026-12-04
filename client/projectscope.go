package client

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

// ProjectScopesSubdir is the directory, under DefaultIdentityDir, that holds
// one credential store per project directory (PLUGIN-11).
const ProjectScopesSubdir = "projects"

// ProjectScopeDir returns the credential store directory for the project
// directory projectDir:
//
//	DefaultIdentityDir()/projects/<sha256 hex of the absolute, symlink-resolved projectDir>
//
// On Linux that is $XDG_CONFIG_HOME/agent-bus/projects/<hex>, falling back to
// ~/.config exactly as the default store does, because the base is
// DefaultIdentityDir and nothing else.
//
// projectDir must name an EXISTING directory. It is resolved with
// filepath.Abs and then filepath.EvalSymlinks before it is hashed, so a
// symlink and its target, or a relative and an absolute spelling, select the
// SAME store. A path that does not exist is refused rather than hashed as
// spelled: hashing the unresolved spelling would give a different store from
// the one the same directory gets once it exists, and two stores for one
// project means two identities for one project.
//
// The store is NOT inside projectDir. Private keys beside a working tree get
// committed; that is the reason DefaultIdentityDir is never in the repository,
// and the same reason holds here.
//
// This function only computes the path. OpenStore creates it (0700, with every
// missing parent also created 0700) when the client first opens it.
func ProjectScopeDir(projectDir string) (string, error) {
	base, err := DefaultIdentityDir()
	if err != nil {
		return "", err
	}
	return projectScopeDirUnder(base, projectDir)
}

// projectScopeDirUnder is ProjectScopeDir with the base store directory
// supplied, so it can be tested without touching the process environment.
func projectScopeDirUnder(base, projectDir string) (string, error) {
	resolved, err := resolveProjectDir(projectDir)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(resolved))
	return filepath.Join(base, ProjectScopesSubdir, hex.EncodeToString(sum[:])), nil
}

// resolveProjectDir returns the absolute, symlink-resolved, cleaned form of
// projectDir, refusing anything that is not an existing directory.
//
// No refusal names projectDir (PLUGIN-110). The plugin hooks print this text
// on stderr and the trust skill shows --json errors to the model; the caller
// already holds the value it passed. The filesystem cause stays wrapped for
// errors.Is and errors.As, and Error.Error() does not render it.
func resolveProjectDir(projectDir string) (string, error) {
	if strings.TrimSpace(projectDir) == "" {
		return "", usagef("project-scope", "pass --project-scope <dir> naming an existing directory", "--project-scope needs a directory")
	}
	abs, err := filepath.Abs(projectDir)
	if err != nil {
		return "", wrapError(KindUsage, "project-scope",
			"cannot make the --project-scope directory absolute",
			"pass an absolute path to an existing directory", err)
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", wrapError(KindUsage, "project-scope",
			"the --project-scope directory cannot be resolved",
			"pass a path to an EXISTING directory; the store is keyed on its resolved path", err)
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return "", wrapError(KindUsage, "project-scope",
			"cannot stat the --project-scope directory",
			"pass a path to an existing directory", err)
	}
	if !info.IsDir() {
		return "", usagef("project-scope", "pass the project DIRECTORY, not a file inside it",
			"the --project-scope path is not a directory")
	}
	return filepath.Clean(resolved), nil
}

// SameStoreDir reports whether a and b name the same directory. Each side is
// made absolute and symlink-resolved up to its deepest existing ancestor, with
// the not-yet-existing remainder re-appended; a path that cannot be resolved
// (dangling symlink, loop) is never the same store. Existing directories
// are additionally compared with os.SameFile, which catches bind mounts and
// other aliases EvalSymlinks does not see.
func SameStoreDir(a, b string) bool {
	ca, aerr := canonicalStoreDir(a)
	cb, berr := canonicalStoreDir(b)
	if aerr != nil || berr != nil {
		return false
	}
	if ca == cb {
		return true
	}
	ia, aerr := os.Stat(ca)
	ib, berr := os.Stat(cb)
	return aerr == nil && berr == nil && os.SameFile(ia, ib)
}

// canonicalStoreDir resolves dir physically: symlinks are followed component by
// component (so "link/.." means the parent of link's target, not a lexical
// pop), and components below the deepest existing ancestor are appended as
// written. A dangling symlink is an error, so it cannot pass as a new path.
func canonicalStoreDir(dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd + string(filepath.Separator) + dir
	}
	sep := string(filepath.Separator)
	cur := sep
	missing := false
	for _, c := range strings.Split(dir, sep) {
		switch c {
		case "", ".":
			continue
		case "..":
			if missing {
				// Cannot be resolved physically below a missing component.
				return "", os.ErrNotExist
			}
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, c)
		if missing {
			cur = next
			continue
		}
		if _, err := os.Lstat(next); err != nil {
			if !os.IsNotExist(err) {
				return "", err
			}
			missing = true
			cur = next
			continue
		}
		resolved, err := filepath.EvalSymlinks(next)
		if err != nil {
			return "", err // dangling symlink, loop, or unreadable
		}
		cur = resolved
	}
	return filepath.Clean(cur), nil
}
