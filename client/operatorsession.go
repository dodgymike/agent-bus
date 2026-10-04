package client

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Operator session reuse.
//
// The bus caps ACTIVE operator sessions at 8 per operator
// (auth.DefaultMaxActiveOperatorSessionsPerOperator) and evicts nothing. A
// one-shot command that handshook on every run would lock the operator out of
// the operator plane after 8 runs in an hour — the same failure AUTH-7 hit on
// the agent plane (client/sessionstore.go has that history). So the active
// token is persisted in the identity directory and reused until the bus's
// refresh_after point.
//
// Unlike the agent plane, persistence is ON by default here, not opt-in: the
// operator credential directory already holds two private keys at 0600 in a
// 0700 directory, so a one-hour bearer token beside them adds less exposure
// than it does in a shared agent credential store, and the lockout is
// otherwise reached by ordinary use.
//
// Discipline, mirroring client/sessionstore.go:
//   - written atomically: a fresh O_EXCL 0600 temp file, fsynced, renamed;
//   - read with Lstat, and a file that is not a regular 0600-or-tighter file is
//     REFUSED with an error, not silently used and not silently replaced (the
//     file is left in place as evidence);
//   - bound to operator id, bus URL and client-certificate fingerprint, so a
//     token is never presented to a bus it was not issued by;
//   - the token never appears in String/GoString or an error.

// OperatorSessionFileName is the session cache inside the identity directory.
const OperatorSessionFileName = "operator-session.json"

// operatorSessionFileVersion is the cache format version. Any other value is a
// cache miss, not an error.
const operatorSessionFileVersion = 1

// maxOperatorSessionFileBytes bounds the cache read.
const maxOperatorSessionFileBytes = 64 << 10

// ErrOperatorSessionFileNotPrivate is wrapped when the session cache is not a
// regular file readable and writable only by this user. The token in it must
// be treated as disclosed.
var ErrOperatorSessionFileNotPrivate = errors.New("client: the operator session file is not private")

// operatorSession is a live operator bearer credential.
type operatorSession struct {
	operatorID string
	token      string
	expiresAt  time.Time
	refreshAt  time.Time
	lifetime   time.Duration
}

func (s *operatorSession) String() string {
	if s == nil {
		return "<nil operatorSession>"
	}
	return "operatorSession{operator:" + s.operatorID + " token:[REDACTED] expires:" + s.expiresAt.Format(time.RFC3339) + "}"
}

func (s *operatorSession) GoString() string { return s.String() }

// persistedOperatorSession is the on-disk form. Its json tags are a contract
// surface (CONTRACTS-AGENT.md).
type persistedOperatorSession struct {
	Version         int       `json:"version"`
	OperatorID      string    `json:"operator_id"`
	BusURL          string    `json:"bus_url"`
	CertFingerprint string    `json:"cert_fingerprint"`
	Token           string    `json:"token"`
	ExpiresAt       time.Time `json:"expires_at"`
	RefreshAt       time.Time `json:"refresh_at"`
	LifetimeSeconds float64   `json:"lifetime_seconds"`
}

func (p persistedOperatorSession) String() string {
	return fmt.Sprintf("persistedOperatorSession{operator:%s bus:%s token:[REDACTED] expires:%s}",
		p.OperatorID, p.BusURL, p.ExpiresAt.Format(time.RFC3339))
}

func (p persistedOperatorSession) GoString() string { return p.String() }

// sessionPath is the cache path for this Operator.
func (o *Operator) sessionPath() string {
	return filepath.Join(o.identity.dir, OperatorSessionFileName)
}

// usable reports whether s may be presented now: before the refresh point and
// not within sessionExpiryGrace of expiry.
func (o *Operator) usable(s *operatorSession) bool {
	if s == nil || s.token == "" {
		return false
	}
	now := o.now()
	return now.Before(s.expiresAt.Add(-sessionExpiryGrace)) && now.Before(s.refreshAt)
}

// ensureSession returns a usable session token: the in-memory one, else the
// persisted one, else a fresh handshake (which is then persisted). o.mu is
// held throughout so one process runs at most one handshake at a time.
func (o *Operator) ensureSession(ctx context.Context) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.usable(o.sess) {
		return o.sess.token, nil
	}
	o.sess = nil
	loaded, err := o.loadSession()
	if err != nil {
		return "", err
	}
	if loaded != nil {
		o.sess = loaded
		return loaded.token, nil
	}
	s, err := o.handshake(ctx)
	if err != nil {
		return "", err
	}
	o.sess = s
	if err := o.saveSession(s); err != nil {
		// The session works in memory, so the call goes ahead; the failure is
		// reported through Warnings because without the cache every later
		// process handshakes again and counts against the per-operator cap.
		o.warnings = append(o.warnings, "cannot persist the operator session to "+o.sessionPath()+
			" (each later run will open a new session; the bus allows 8 active per operator for up to an hour): "+err.Error())
	}
	return s.token, nil
}

// dropSession forgets token in memory and on disk, after the bus refused it.
// A cache file holding a DIFFERENT token (another process refreshed it) is
// left alone.
//
// Accepted race (security gate F4): the read-compare-remove is not atomic
// across processes. If another process renames a fresh token into place
// between the read and the remove, that fresh token is deleted. The cost is
// one extra handshake (one more server-side session slot until it expires);
// no token is disclosed or presented to the wrong bus.
func (o *Operator) dropSession(token string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.sess != nil && o.sess.token == token {
		o.sess = nil
	}
	path := o.sessionPath()
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 {
		return
	}
	doc, ok := readOperatorSessionFile(path, fi)
	if ok && doc.Token == token {
		_ = os.Remove(path)
	}
}

// loadSession returns the persisted session if it is usable and bound to this
// operator, bus and certificate; (nil, nil) on any cache miss; and an error
// ONLY when the file exists but is not private.
func (o *Operator) loadSession() (*operatorSession, error) {
	path := o.sessionPath()
	fi, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, wrapError(KindConfig, "operator session", "cannot inspect the operator session file "+path,
			"check the identity directory is readable by this user", err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o077 != 0 {
		return nil, wrapError(KindConfig, "operator session",
			fmt.Sprintf("the operator session file %s is not a private regular file (mode %s); it was NOT used", path, fi.Mode()),
			"treat the session token in it as disclosed: delete "+path+" (the bus expires the session within an hour, or revoke the operator with `agent-bus operator revoke`) and run again",
			ErrOperatorSessionFileNotPrivate)
	}
	doc, ok := readOperatorSessionFile(path, fi)
	if !ok {
		return nil, nil
	}
	if doc.Version != operatorSessionFileVersion || doc.Token == "" ||
		doc.OperatorID != o.operatorID || doc.BusURL != o.busURL ||
		doc.CertFingerprint != o.identity.CertificateFingerprint() {
		return nil, nil
	}
	// The token passed validateChallengeToken when it was issued; re-check it
	// so a hand-edited file cannot put arbitrary bytes into a header.
	if validateChallengeToken(doc.Token) != nil {
		return nil, nil
	}
	s := &operatorSession{
		operatorID: doc.OperatorID,
		token:      doc.Token,
		expiresAt:  doc.ExpiresAt,
		refreshAt:  doc.RefreshAt,
		lifetime:   time.Duration(doc.LifetimeSeconds * float64(time.Second)),
	}
	if !o.usable(s) {
		return nil, nil
	}
	return s, nil
}

func readOperatorSessionFile(path string, fi os.FileInfo) (persistedOperatorSession, bool) {
	var doc persistedOperatorSession
	if fi.Size() > maxOperatorSessionFileBytes {
		return doc, false
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return doc, false
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return persistedOperatorSession{}, false
	}
	return doc, true
}

// saveSession writes s atomically, 0600.
func (o *Operator) saveSession(s *operatorSession) error {
	doc := persistedOperatorSession{
		Version:         operatorSessionFileVersion,
		OperatorID:      s.operatorID,
		BusURL:          o.busURL,
		CertFingerprint: o.identity.CertificateFingerprint(),
		Token:           s.token,
		ExpiresAt:       s.expiresAt,
		RefreshAt:       s.refreshAt,
		LifetimeSeconds: s.lifetime.Seconds(),
	}
	body, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	path := o.sessionPath()

	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmp := path + ".tmp-" + hex.EncodeToString(suffix[:])
	// Created 0600 with O_EXCL: there is no moment at which the token exists
	// under a looser mode, and a planted file or link at tmp is not followed.
	fh, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := fh.Write(body); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := fh.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// Warnings returns and clears the non-fatal conditions this Operator has hit
// (today: a session that could not be persisted). An embedder shows them to
// the operator; the CLI prints them on stderr.
func (o *Operator) Warnings() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	w := o.warnings
	o.warnings = nil
	return w
}
