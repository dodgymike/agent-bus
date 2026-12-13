package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Wake claims (PLUGIN-142): one announcement per message per store.
//
// Three paths can announce the same allowlisted message: the plugin monitor
// (`watch --signal`, where the client runs monitors), the asyncRewake hook
// (`watch --signal --rewake`, which also runs where monitors do not, such as
// the desktop app) and the Stop hook (`inbox --hook-context Stop`). Where more
// than one runs for a session, each would wake it for the same message. Each
// path therefore CLAIMS the message ids it is about to announce, under one
// lock in the credential store: only ids no path has claimed before are
// announced, and they are recorded only when the announcement was made (the
// wake budget allowed it). The first path to take the lock announces a
// message; every later path finds it claimed and announces nothing for it.
//
// The record holds message ids only: server-minted, never a body or a sender.
// It is bounded to wakeClaimMaxIDs, oldest dropped first. A file that cannot
// be read or parsed is treated as empty (a later duplicate wake is the only
// cost) and replaced on the next claim.

const (
	wakeClaimFileName = "wake-announced.json"
	wakeClaimLockName = "wake-announced.lock"

	// wakeClaimMaxIDs bounds the record. It matches the inbox seen-set bound
	// (client maxInboxSeenIDs), so an id leaves this record no sooner than a
	// read could still return it as unread in normal use.
	wakeClaimMaxIDs = 1024

	// wakeClaimMaxBytes bounds the read of the record: 1024 ids of at most
	// 256 bytes each, plus JSON framing.
	wakeClaimMaxBytes = wakeClaimMaxIDs*260 + 1024

	wakeClaimFormatVersion = 1
)

// wakeClaimLockTimeout is how long a claim waits for the lock. A var so tests
// can shorten it.
var wakeClaimLockTimeout = 2 * time.Second

type wakeClaimDoc struct {
	Version int      `json:"version"`
	IDs     []string `json:"ids"`
}

// errWakeClaimBusy is returned when the lock was not taken in time.
var errWakeClaimBusy = errors.New("the wake claim lock is held by another process")

// claimWake runs announce under the store's wake claim lock with the subset of
// ids that no wake path has claimed. announce returns true when it announced
// them (wrote a wake); only then are they recorded. announce is not called
// when every id is already claimed. ids that are empty strings are ignored.
//
// called reports whether announce ran. An error with called false means the
// lock could not be taken and nothing was announced; the caller decides what
// to do (the wake paths report it on stderr and announce without a claim,
// which is the behaviour before PLUGIN-142). An error with called true means
// the announcement was made and could not be recorded; the caller must not
// announce again.
func claimWake(storeDir string, ids []string, announce func(fresh []string) bool) (called bool, err error) {
	release, err := lockWakeClaim(filepath.Join(storeDir, wakeClaimLockName), wakeClaimLockTimeout)
	if err != nil {
		return false, err
	}
	defer release()

	path := filepath.Join(storeDir, wakeClaimFileName)
	claimed, _ := readWakeClaims(path) // unreadable: treated as empty
	have := make(map[string]bool, len(claimed))
	for _, id := range claimed {
		have[id] = true
	}
	var fresh []string
	for _, id := range ids {
		if id == "" || have[id] {
			continue
		}
		have[id] = true
		fresh = append(fresh, id)
	}
	if len(fresh) == 0 {
		return false, nil
	}
	if !announce(fresh) {
		return true, nil
	}
	all := append(claimed, fresh...)
	if len(all) > wakeClaimMaxIDs {
		all = all[len(all)-wakeClaimMaxIDs:]
	}
	if err := writeWakeClaims(path, all); err != nil {
		return true, fmt.Errorf("the wake was sent but could not be recorded: %w", err)
	}
	return true, nil
}

// readWakeClaims reads the record. A missing file is an empty record.
func readWakeClaims(path string) ([]string, error) {
	f, err := openNoFollow(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	b, err := io.ReadAll(io.LimitReader(f, wakeClaimMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > wakeClaimMaxBytes {
		return nil, errors.New("too large")
	}
	var doc wakeClaimDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, err
	}
	if doc.Version != wakeClaimFormatVersion {
		return nil, fmt.Errorf("format version %d", doc.Version)
	}
	if len(doc.IDs) > wakeClaimMaxIDs {
		doc.IDs = doc.IDs[len(doc.IDs)-wakeClaimMaxIDs:]
	}
	return doc.IDs, nil
}

// writeWakeClaims replaces the record atomically (temp file and rename in the
// store directory), mode 0600.
func writeWakeClaims(path string, ids []string) error {
	b, err := json.Marshal(wakeClaimDoc{Version: wakeClaimFormatVersion, IDs: ids})
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'))
}

// writeFileAtomic writes b to a new temp file beside path and renames it over
// path. rename replaces a symlink at path rather than following it.
func writeFileAtomic(path string, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := io.Copy(tmp, bytes.NewReader(b)); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	ok = true
	return nil
}
