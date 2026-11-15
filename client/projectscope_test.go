package client

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// PLUGIN-11: one credential store per project directory.

func TestProjectScopeDirTwoDirectoriesTwoStores(t *testing.T) {
	base := t.TempDir()
	a, b := t.TempDir(), t.TempDir()
	da, err := projectScopeDirUnder(base, a)
	if err != nil {
		t.Fatalf("projectScopeDirUnder(a): %v", err)
	}
	db, err := projectScopeDirUnder(base, b)
	if err != nil {
		t.Fatalf("projectScopeDirUnder(b): %v", err)
	}
	if da == db {
		t.Fatalf("two project directories mapped to one store %s", da)
	}
	// The exact layout: base/projects/<sha256 hex of the resolved path>.
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(ra))
	want := filepath.Join(base, "projects", hex.EncodeToString(sum[:]))
	if da != want {
		t.Fatalf("store = %s, want %s", da, want)
	}
}

func TestProjectScopeDirSymlinkResolvesToOneStore(t *testing.T) {
	base := t.TempDir()
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	dReal, err := projectScopeDirUnder(base, real)
	if err != nil {
		t.Fatal(err)
	}
	dLink, err := projectScopeDirUnder(base, link)
	if err != nil {
		t.Fatal(err)
	}
	if dReal != dLink {
		t.Fatalf("symlink %s -> %s gave store %s, target gave %s; want one store", link, real, dLink, dReal)
	}
	// A relative spelling with redundant elements resolves the same way.
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(wd, real)
	if err != nil {
		t.Fatal(err)
	}
	dRel, err := projectScopeDirUnder(base, rel+string(filepath.Separator)+".")
	if err != nil {
		t.Fatal(err)
	}
	if dRel != dReal {
		t.Fatalf("relative spelling gave %s, want %s", dRel, dReal)
	}
}

func TestProjectScopeDirRefusesMissingFileAndEmpty(t *testing.T) {
	base := t.TempDir()
	file := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{
		"missing": filepath.Join(t.TempDir(), "absent"),
		"file":    file,
		"empty":   "",
		"blank":   "  ",
	} {
		t.Run(name, func(t *testing.T) {
			_, err := projectScopeDirUnder(base, dir)
			if err == nil {
				t.Fatalf("projectScopeDirUnder(%q) succeeded, want a usage error", dir)
			}
			if got := ExitCode(err); got != ExitUsage {
				t.Fatalf("exit code = %d, want %d (%v)", got, ExitUsage, err)
			}
		})
	}
}

// The store is created 0700 by OpenStore, and so is the projects/ parent that
// did not exist before.
func TestProjectScopeStoreIs0700(t *testing.T) {
	base := filepath.Join(t.TempDir(), "agent-bus")
	dir, err := projectScopeDirUnder(base, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenStore(dir); err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	for _, p := range []string{dir, filepath.Dir(dir)} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0o700 {
			t.Errorf("%s is mode %#o, want 0700", p, perm)
		}
	}
}

// ProjectScopeDir uses the same base as the default store, so XDG_CONFIG_HOME
// (or its absence) behaves identically for both.
func TestProjectScopeDirFollowsDefaultIdentityDir(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	base, err := DefaultIdentityDir()
	if err != nil {
		t.Fatal(err)
	}
	proj := t.TempDir()
	got, err := ProjectScopeDir(proj)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := projectScopeDirUnder(base, proj)
	if got != want {
		t.Fatalf("ProjectScopeDir = %s, want %s", got, want)
	}
	if filepath.Dir(filepath.Dir(got)) != base {
		t.Fatalf("ProjectScopeDir %s is not under the default store %s", got, base)
	}
}

func TestSameStoreDirSymlinkedConfigDir(t *testing.T) {
	root := t.TempDir()
	realCfg := filepath.Join(root, "real")
	if err := os.Mkdir(realCfg, 0o700); err != nil {
		t.Fatal(err)
	}
	linkCfg := filepath.Join(root, "link")
	if err := os.Symlink(realCfg, linkCfg); err != nil {
		t.Fatal(err)
	}
	// The store dir does not exist yet under either spelling.
	if !SameStoreDir(filepath.Join(realCfg, "store", "x"), filepath.Join(linkCfg, "store", "x")) {
		t.Errorf("same not-yet-existing store via symlinked config dir refused")
	}
	if SameStoreDir(filepath.Join(realCfg, "store", "x"), filepath.Join(linkCfg, "store", "y")) {
		t.Errorf("different not-yet-existing stores reported as same")
	}
	other := filepath.Join(root, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if SameStoreDir(filepath.Join(other, "store"), filepath.Join(linkCfg, "store")) {
		t.Errorf("different directory passed")
	}
	// A dangling symlink must not pass as a new path.
	dang := filepath.Join(root, "dang")
	if err := os.Symlink(filepath.Join(root, "nowhere"), dang); err != nil {
		t.Fatal(err)
	}
	if SameStoreDir(filepath.Join(dang, "store"), filepath.Join(root, "nowhere", "store")) {
		t.Errorf("dangling symlink treated as same store")
	}
	// ".." after a symlink is physical: real/.. is root.
	if !SameStoreDir(linkCfg+"/../other/s", filepath.Join(other, "s")) {
		t.Errorf("link/.. not resolved physically")
	}
	if SameStoreDir(linkCfg+"/../other/s", filepath.Join(realCfg, "other", "s")) {
		t.Errorf(".. let a different directory pass")
	}
	// Symlink and target in different parents: link/.. is the target's parent.
	deep := filepath.Join(root, "far", "deep")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	h := filepath.Join(root, "h")
	if err := os.Mkdir(h, 0o700); err != nil {
		t.Fatal(err)
	}
	lk := filepath.Join(h, "lk")
	if err := os.Symlink(deep, lk); err != nil {
		t.Fatal(err)
	}
	if !SameStoreDir(lk+"/..", filepath.Join(root, "far")) {
		t.Errorf("lk/.. is not the target's parent")
	}
	if SameStoreDir(lk+"/..", h) {
		t.Errorf("lexical .. let the symlink's own parent pass")
	}
	// A missing component followed by .. then a symlink is unresolvable.
	if SameStoreDir(h+"/m/../lk/..", h) {
		t.Errorf("missing/../symlink/.. let a different directory pass")
	}
}

func TestProjectScopeSameStoreDir(t *testing.T) {
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if !SameStoreDir(real, link) {
		t.Errorf("SameStoreDir(%s, %s) = false, want true", real, link)
	}
	if SameStoreDir(real, t.TempDir()) {
		t.Errorf("two different directories reported as the same store")
	}
	absent := filepath.Join(real, "not-yet")
	if !SameStoreDir(absent, absent+"/") {
		t.Errorf("one not-yet-existing path in two spellings reported as different")
	}
}
