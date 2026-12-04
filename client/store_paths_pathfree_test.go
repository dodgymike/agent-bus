package client

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// Task e73b6c0d: follow-up to a484af39. The cursor, inbox seen-set,
// quarantine and client TLS texts named the store directory or a path under
// it. The directory can be the identity-directory variable's value, and the
// CLI prints Store warnings on stderr in every mode and errors in --json and
// hook output. Every text below is path-free; kinds, sentinels and wrapped
// causes are unchanged.

const pfMarker = "pathfree-e73b6c0d-marker"

// pfStore opens a store whose directory name is the marker, so any text that
// names the directory or a path under it contains the marker.
func pfStore(t *testing.T) (*Store, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), pfMarker)
	s, err := OpenStore(dir)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return s, dir
}

func pfNoMarker(t *testing.T, where string, texts ...string) {
	t.Helper()
	for _, text := range texts {
		if strings.Contains(text, pfMarker) {
			t.Errorf("%s names the store path: %q", where, text)
		}
	}
}

// pfErr checks every rendering of err, and that it is a *client.Error.
func pfErr(t *testing.T, err error) *Error {
	t.Helper()
	var ce *Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %#v, want a *client.Error", err)
	}
	p := NewErrorPayload(err)
	pfNoMarker(t, "error", ce.Message, ce.Remedy, err.Error(), p.Error, p.Remedy)
	return ce
}

func pfWarnings(t *testing.T, s *Store, want string) {
	t.Helper()
	ws := s.Warnings()
	pfNoMarker(t, "warning", ws...)
	for _, w := range ws {
		if strings.Contains(w, want) {
			return
		}
	}
	t.Fatalf("no warning contains %q; warnings: %q", want, ws)
}

func pfWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStorePathsCursorWarnings(t *testing.T) {
	cases := []struct {
		name, want string
		setup      func(t *testing.T, dir string)
	}{
		{"not JSON", "is not valid JSON", func(t *testing.T, dir string) {
			pfWrite(t, filepath.Join(dir, cursorsFileName), "{")
		}},
		{"wrong version", "format version 99", func(t *testing.T, dir string) {
			pfWrite(t, filepath.Join(dir, cursorsFileName), `{"version":99}`)
		}},
		{"unreadable", "cannot read the cursor file", func(t *testing.T, dir string) {
			if err := os.Mkdir(filepath.Join(dir, cursorsFileName), 0o700); err != nil {
				t.Fatal(err)
			}
		}},
		{"dropped", "dropped 1 cursor record", func(t *testing.T, dir string) {
			pfWrite(t, filepath.Join(dir, cursorsFileName),
				`{"version":1,"cursors":[{"agent_id":"unqualified","cursor":"c"}]}`)
		}},
		{"collapsed", "collapsed 1 duplicate cursor record", func(t *testing.T, dir string) {
			pfWrite(t, filepath.Join(dir, cursorsFileName),
				`{"version":1,"cursors":[{"agent_id":"bus-x.a","cursor":"c1"},{"agent_id":"bus-x.a","cursor":"c2"}]}`)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := pfStore(t)
			tc.setup(t, dir)
			if _, err := s.Cursor("bus-x.a", "bus-x"); err != nil {
				t.Fatalf("Cursor: %v", err)
			}
			pfWarnings(t, s, tc.want)
		})
	}
}

// TestStorePathsCursorClearWarning: the cursor file is a directory, so the
// clear after an enrolment cannot rewrite it and PromotePending warns.
func TestStorePathsCursorClearWarning(t *testing.T) {
	s, dir := pfStore(t)
	if err := os.Mkdir(filepath.Join(dir, cursorsFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	cred := Credential{Identity: Identity{AgentID: "bus-x.alice", BusID: "bus-x"}, PrivateKeySeed: "seed"}
	if err := s.PromotePending("", cred, true); err != nil {
		t.Fatalf("PromotePending: %v", err)
	}
	pfWarnings(t, s, "could not clear the stored read position")
	pfWarnings(t, s, "delete "+cursorsFileName+" in "+storeDirWhere)
}

func TestStorePathsInboxSeenWarnings(t *testing.T) {
	cases := []struct {
		name, want, data string
		dir              bool
	}{
		{"not JSON", "is not valid JSON", "{", false},
		{"wrong version", "format version 99", `{"version":99}`, false},
		{"unreadable", "cannot read the inbox seen-set file", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := pfStore(t)
			p := filepath.Join(dir, inboxSeenFileName)
			if tc.dir {
				if err := os.Mkdir(p, 0o700); err != nil {
					t.Fatal(err)
				}
			} else {
				pfWrite(t, p, tc.data)
			}
			s.loadInboxSeen()
			pfWarnings(t, s, tc.want)
		})
	}
}

func TestStorePathsInboxRecordWarning(t *testing.T) {
	s, dir := pfStore(t)
	if err := os.Mkdir(filepath.Join(dir, inboxSeenFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	c := &Client{store: s}
	res := InboxResult{Messages: []Message{{MessageID: "bus-x-1", From: "bus-x.bob"}}}
	c.inboxRecordPeekSeen("bus-x.alice", "bus-x", res, []string{"bus-x-1"})
	pfWarnings(t, s, "could not record delivered message ids in "+inboxSeenFileName)
}

func TestStorePathsQuarantineRootErrors(t *testing.T) {
	cases := []struct {
		name, want string
		setup      func(t *testing.T, root string)
	}{
		{"not a directory", "exists and is not a directory", func(t *testing.T, root string) {
			pfWrite(t, root, "x")
		}},
		{"symlink", "is a symlink", func(t *testing.T, root string) {
			if err := os.Symlink(t.TempDir(), root); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, dir := pfStore(t)
			tc.setup(t, filepath.Join(dir, QuarantineDirName))
			_, err := s.Quarantine(QuarantineLimits{}).Put(qSenderA, qID(1), []byte("b"))
			if err == nil {
				t.Fatal("Put succeeded, want an error")
			}
			ce := pfErr(t, err)
			if ce.Kind != KindConfig || !strings.Contains(ce.Message, tc.want) {
				t.Fatalf("kind/message = %q/%q, want config and %q", ce.Kind, ce.Message, tc.want)
			}
		})
	}
}

func TestStorePathsQuarantineWarnings(t *testing.T) {
	s, dir := pfStore(t)
	root := filepath.Join(dir, QuarantineDirName)
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	q := s.Quarantine(QuarantineLimits{})
	if _, err := q.Put(qSenderA, qID(1), []byte("b")); err != nil {
		t.Fatalf("Put: %v", err)
	}
	pfWarnings(t, s, "was mode 0755")

	if err := os.Mkdir(filepath.Join(root, "unqualified"), 0o700); err != nil {
		t.Fatal(err)
	}
	pfWrite(t, filepath.Join(root, qSenderA, "not-a-quarantine-name"), "x")
	pfWrite(t, filepath.Join(root, qSenderA, qID(2)+quarantineFileSuffix), "{")
	if _, err := q.Prune(); err != nil {
		t.Fatalf("Prune: %v", err)
	}
	pfWarnings(t, s, "not a fully-qualified sender id")
	pfWarnings(t, s, "not a quarantine file name")

	if _, err := q.List(qSenderA); err != nil {
		t.Fatalf("List: %v", err)
	}
	pfWarnings(t, s, "is not a quarantine document")

	// Put onto the unreadable file: the error names the entry, not the path.
	_, err := q.Put(qSenderA, qID(2), []byte("b"))
	if err == nil {
		t.Fatal("Put onto an unreadable entry succeeded, want an error")
	}
	if ce := pfErr(t, err); ce.Kind != KindConfig || !strings.Contains(ce.Remedy, storeDirWhere) {
		t.Fatalf("kind/remedy = %q/%q, want config and the store named by how it was chosen", ce.Kind, ce.Remedy)
	}
}

func TestStorePathsClientCertErrors(t *testing.T) {
	cases := []struct {
		name, want string
		sentinel   error
		setup      func(t *testing.T, tls string)
	}{
		{"key only", "holds a private key but no certificate", ErrClientCertIncomplete, func(t *testing.T, tls string) {
			pfWrite(t, filepath.Join(tls, ClientKeyFileName), "k")
		}},
		{"cert only", "holds a certificate but no private key", ErrClientCertIncomplete, func(t *testing.T, tls string) {
			pfWrite(t, filepath.Join(tls, ClientCertFileName), "c")
		}},
		{"not usable", "is not a usable certificate and key", nil, func(t *testing.T, tls string) {
			pfWrite(t, filepath.Join(tls, ClientCertFileName), "c")
			pfWrite(t, filepath.Join(tls, ClientKeyFileName), "k")
		}},
		{"oversized", "a PEM certificate or key is under", nil, func(t *testing.T, tls string) {
			pfWrite(t, filepath.Join(tls, ClientCertFileName), strings.Repeat("c", maxClientCertFileBytes+1))
			pfWrite(t, filepath.Join(tls, ClientKeyFileName), "k")
		}},
		{"not a file", "is not an ordinary file", nil, func(t *testing.T, tls string) {
			if err := os.MkdirAll(filepath.Join(tls, ClientCertFileName), 0o700); err != nil {
				t.Fatal(err)
			}
			pfWrite(t, filepath.Join(tls, ClientKeyFileName), "k")
		}},
		{"empty directory", "already exists but does not hold usable client TLS material", nil, func(t *testing.T, tls string) {
			if err := os.MkdirAll(tls, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, dir := pfStore(t)
			tc.setup(t, filepath.Join(dir, ClientTLSDirName))
			_, err := LoadOrCreateClientCertificate(dir)
			if err == nil {
				t.Fatal("LoadOrCreateClientCertificate succeeded, want an error")
			}
			ce := pfErr(t, err)
			if ce.Kind != KindConfig || ExitCode(err) != ExitConfig || ce.Op != "client-cert" {
				t.Fatalf("kind/exit/op = %q/%d/%q, want config/%d/client-cert", ce.Kind, ExitCode(err), ce.Op, ExitConfig)
			}
			if !strings.Contains(ce.Message, tc.want) {
				t.Fatalf("Message = %q, want %q", ce.Message, tc.want)
			}
			if tc.sentinel != nil && !errors.Is(err, tc.sentinel) {
				t.Fatalf("err = %v, want errors.Is %v", err, tc.sentinel)
			}
		})
	}
}

// TestStorePathsClientCertReadError: the store path runs through a regular
// file, so stat of the certificate fails with ENOTDIR, not "absent".
func TestStorePathsClientCertReadError(t *testing.T) {
	base := filepath.Join(t.TempDir(), pfMarker)
	pfWrite(t, base, "file")
	_, err := LoadOrCreateClientCertificate(filepath.Join(base, "store"))
	if err == nil {
		t.Fatal("LoadOrCreateClientCertificate under a regular file succeeded, want an error")
	}
	ce := pfErr(t, err)
	if ce.Kind != KindConfig || !strings.Contains(ce.Message, "cannot read "+ClientCertFileName) {
		t.Fatalf("kind/message = %q/%q", ce.Kind, ce.Message)
	}
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("err = %v, want the ENOTDIR cause kept", err)
	}
}

// TestStorePathsClientCertMkdirError: the store's parent is read-only, so the
// material is absent and the store directory cannot be created.
func TestStorePathsClientCertMkdirError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions; the create failure cannot be provoked")
	}
	base := filepath.Join(t.TempDir(), pfMarker)
	if err := os.Mkdir(base, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(base, 0o700) })
	_, err := LoadOrCreateClientCertificate(filepath.Join(base, "store"))
	if err == nil {
		t.Fatal("LoadOrCreateClientCertificate under a read-only directory succeeded, want an error")
	}
	ce := pfErr(t, err)
	if ce.Kind != KindConfig || !strings.Contains(ce.Message, "cannot create the credential store directory") {
		t.Fatalf("kind/message = %q/%q", ce.Kind, ce.Message)
	}
	if !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("err = %v, want the permission cause kept", err)
	}
}

func TestStorePathsClientCertWarnings(t *testing.T) {
	_, dir := pfStore(t)
	if _, err := LoadOrCreateClientCertificate(dir); err != nil {
		t.Fatalf("mint: %v", err)
	}
	tls := filepath.Join(dir, ClientTLSDirName)
	if err := os.Chmod(tls, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(tls, ClientKeyFileName), 0o644); err != nil {
		t.Fatal(err)
	}
	cc, err := LoadOrCreateClientCertificate(dir)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(cc.Warnings) != 2 {
		t.Fatalf("warnings = %q, want the directory and the key", cc.Warnings)
	}
	pfNoMarker(t, "client TLS warning", cc.Warnings...)
	if _, err := os.Stat(tls); errors.Is(err, fs.ErrNotExist) {
		t.Fatal("client TLS directory vanished")
	}
}
