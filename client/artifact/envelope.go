package artifact

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Envelope v1 constants.
//
// Version 1 is RESERVED in the Spec Server namespace
// `artifact-envelope-version` (ART-2, 2026-10-01). That namespace is its own:
// the envelope is an application payload inside a message body, not a wire
// protocol version, a signing-format version or an on-disk record type. The
// next version must be allocated there, never picked.
const (
	// Version is the only envelope version this package encodes or accepts.
	Version = 1

	// EncNone is the only permitted value of the enc field (ART-1
	// RULING_ENCRYPTION). Any other value is refused with
	// ErrUnsupportedEncoding, so a future encrypted envelope can never be
	// read as plaintext.
	EncNone = "none"

	// MaxEnvelopeBytes is the largest whole envelope: the bus's message body
	// limit, DECODED. It mirrors client.MaxBodyBytes, which mirrors
	// store.MaxBodyBytes (internal/store/message.go). Pinned as a literal
	// because this package must not import internal/; a test asserts it
	// equals client.MaxBodyBytes.
	MaxEnvelopeBytes = 64 << 10

	// MaxHeaderBytes bounds the header line, including its terminating LF.
	// A decoder looks for the LF only within this many bytes.
	MaxHeaderBytes = 1024

	// MaxContentBytes is the guaranteed content capacity: 64512 bytes
	// (ART-1 RULING_SIZES). It is fixed at the body limit minus the header
	// cap rather than computed from the actual header length, so the limit
	// a sender sees does not depend on the filename it chose.
	MaxContentBytes = MaxEnvelopeBytes - MaxHeaderBytes

	// MaxMediaTypeBytes bounds the media type: two RFC 6838 restricted
	// names of at most 127 bytes each, joined by '/'.
	MaxMediaTypeBytes = 127 + 1 + 127

	// MaxNameBytes bounds the filename (ART-1 RULING_FILENAME).
	MaxNameBytes = 128
)

// magic is the first token of every envelope. A body that does not start
// with magic followed by a space is not an artifact (ErrNotArtifact) and
// should be treated as an ordinary message.
const magic = "agent-bus-artifact"

// Errors returned by Encode and Decode. Each is wrapped with a short
// description of which field failed; match with errors.Is. Error text never
// repeats the untrusted header bytes, so it is safe to log.
//
// For ACK/NACK mapping (ART-15): ErrInvalidName and ErrInvalidMediaType are
// policy refusals; every other Decode error is an undecodable envelope.
var (
	ErrNotArtifact         = errors.New("artifact: body is not an artifact envelope")
	ErrMalformed           = errors.New("artifact: malformed envelope header")
	ErrNonCanonical        = errors.New("artifact: envelope header is not in canonical form")
	ErrHeaderTooLarge      = errors.New("artifact: envelope header exceeds MaxHeaderBytes")
	ErrTooLarge            = errors.New("artifact: artifact exceeds the inline size limit")
	ErrUnknownVersion      = errors.New("artifact: unknown envelope version")
	ErrUnsupportedEncoding = errors.New(`artifact: unsupported enc (only "none" is defined)`)
	ErrInvalidMediaType    = errors.New("artifact: invalid media type")
	ErrInvalidName         = errors.New("artifact: invalid filename")
	ErrSizeMismatch        = errors.New("artifact: content is shorter than the declared size")
	ErrTrailingBytes       = errors.New("artifact: content is longer than the declared size")
	ErrDigestMismatch      = errors.New("artifact: content does not match the declared sha256")
)

// Header is the decoded v1 envelope header.
type Header struct {
	Version   int      // always Version
	Enc       string   // always EncNone
	MediaType string   // lowercase type/subtype, no parameters
	Name      string   // advisory filename; never use it as a path
	Size      int      // content length in bytes
	SHA256    [32]byte // crypto/sha256 digest of the content
}

// Encode builds the canonical v1 envelope for content. It refuses content
// over MaxContentBytes and a media type or filename outside the v1 rules;
// it never truncates or rewrites a field to make it fit.
func Encode(mediaType, name string, content []byte) ([]byte, error) {
	if err := checkMediaType(mediaType); err != nil {
		return nil, err
	}
	if err := checkName(name); err != nil {
		return nil, err
	}
	if len(content) > MaxContentBytes {
		return nil, fmt.Errorf("%w: content is %d bytes, the limit is %d", ErrTooLarge, len(content), MaxContentBytes)
	}
	h := Header{Version: Version, Enc: EncNone, MediaType: mediaType, Name: name,
		Size: len(content), SHA256: sha256.Sum256(content)}
	hdr := h.line()
	if len(hdr) > MaxHeaderBytes {
		// Unreachable with the field bounds above; kept so a future field
		// cannot silently push the header past the cap.
		return nil, fmt.Errorf("%w: %d bytes", ErrHeaderTooLarge, len(hdr))
	}
	out := make([]byte, 0, len(hdr)+len(content))
	out = append(out, hdr...)
	return append(out, content...), nil
}

// line renders the canonical header line, LF included. It is the single
// definition of the byte form: Encode writes it and Decode compares against it.
func (h Header) line() string {
	return magic +
		" v=" + strconv.Itoa(h.Version) +
		" enc=" + h.Enc +
		" type=" + h.MediaType +
		" name=" + h.Name +
		" size=" + strconv.Itoa(h.Size) +
		" sha256=" + hex.EncodeToString(h.SHA256[:]) +
		"\n"
}

// Decode parses and verifies a v1 envelope. It succeeds only if body is
// byte-for-byte what Encode produces for the returned header and content:
// the header is canonical, the content length equals size, and the content's
// SHA-256 equals the declared digest. The returned content is a copy; it
// does not alias body. On error the Header is zero and the content is nil.
func Decode(body []byte) (Header, []byte, error) {
	h, c, err := decode(body)
	if err != nil {
		return Header{}, nil, err
	}
	return h, c, nil
}

func decode(body []byte) (Header, []byte, error) {
	var h Header
	if len(body) > MaxEnvelopeBytes {
		return h, nil, fmt.Errorf("%w: envelope is %d bytes, the limit is %d", ErrTooLarge, len(body), MaxEnvelopeBytes)
	}
	if !bytes.HasPrefix(body, []byte(magic+" ")) {
		return h, nil, ErrNotArtifact
	}
	window := body
	if len(window) > MaxHeaderBytes {
		window = window[:MaxHeaderBytes]
	}
	nl := bytes.IndexByte(window, '\n')
	if nl < 0 {
		if len(body) > MaxHeaderBytes {
			return h, nil, fmt.Errorf("%w: no header terminator within %d bytes", ErrHeaderTooLarge, MaxHeaderBytes)
		}
		return h, nil, fmt.Errorf("%w: header has no terminating LF", ErrMalformed)
	}
	line := string(body[:nl])
	content := body[nl+1:]

	tok := strings.Split(line, " ")
	// The version is checked before the shape of the rest, so a later
	// version with different fields is reported as an unknown version.
	if len(tok) < 2 || tok[1] != "v="+strconv.Itoa(Version) {
		return h, nil, ErrUnknownVersion
	}
	h.Version = Version
	// Likewise enc before the field count: an encrypted form may carry
	// other fields, and must be refused as unsupported, not as malformed.
	if len(tok) < 3 || !strings.HasPrefix(tok[2], "enc=") {
		return h, nil, fmt.Errorf("%w: enc field missing", ErrMalformed)
	}
	if tok[2] != "enc="+EncNone {
		return h, nil, ErrUnsupportedEncoding
	}
	h.Enc = EncNone
	if len(tok) != 7 {
		return h, nil, fmt.Errorf("%w: expected 7 space-separated fields, got %d", ErrMalformed, len(tok))
	}

	var ok bool
	if h.MediaType, ok = cutField(tok[3], "type="); !ok {
		return h, nil, fmt.Errorf("%w: type field missing", ErrMalformed)
	}
	if err := checkMediaType(h.MediaType); err != nil {
		return h, nil, err
	}
	if h.Name, ok = cutField(tok[4], "name="); !ok {
		return h, nil, fmt.Errorf("%w: name field missing", ErrMalformed)
	}
	if err := checkName(h.Name); err != nil {
		return h, nil, err
	}

	sizeStr, ok := cutField(tok[5], "size=")
	if !ok {
		return h, nil, fmt.Errorf("%w: size field missing", ErrMalformed)
	}
	// ParseUint rejects signs, spaces and non-digits. It accepts leading
	// zeros, which the canonical comparison below refuses.
	n, err := strconv.ParseUint(sizeStr, 10, 32)
	if err != nil {
		return h, nil, fmt.Errorf("%w: size is not a decimal integer", ErrMalformed)
	}
	if n > MaxContentBytes {
		return h, nil, fmt.Errorf("%w: declared size %d, the limit is %d", ErrTooLarge, n, MaxContentBytes)
	}
	h.Size = int(n)

	digStr, ok := cutField(tok[6], "sha256=")
	if !ok || len(digStr) != hex.EncodedLen(sha256.Size) {
		return h, nil, fmt.Errorf("%w: sha256 field missing or not %d hex digits", ErrMalformed, hex.EncodedLen(sha256.Size))
	}
	dig, err := hex.DecodeString(digStr)
	if err != nil {
		return h, nil, fmt.Errorf("%w: sha256 is not hex", ErrMalformed)
	}
	copy(h.SHA256[:], dig)

	// One byte form per envelope: the header must be exactly what Encode
	// writes for these fields (catches leading zeros and uppercase hex, and
	// anything the field checks above miss).
	if h.line() != line+"\n" {
		return h, nil, ErrNonCanonical
	}

	switch {
	case len(content) < h.Size:
		return h, nil, fmt.Errorf("%w: declared %d bytes, got %d", ErrSizeMismatch, h.Size, len(content))
	case len(content) > h.Size:
		return h, nil, fmt.Errorf("%w: declared %d bytes, got %d", ErrTrailingBytes, h.Size, len(content))
	}
	// A plain content digest compared with the declared one. Not a MAC, not
	// secret, so no constant-time comparison is needed (invariant 9: no
	// construction is built here, stdlib crypto/sha256 only).
	if sha256.Sum256(content) != h.SHA256 {
		return h, nil, ErrDigestMismatch
	}
	return h, append([]byte(nil), content...), nil
}

// cutField returns tok without its "key=" prefix.
func cutField(tok, key string) (string, bool) {
	if !strings.HasPrefix(tok, key) {
		return "", false
	}
	return tok[len(key):], true
}

// checkMediaType accepts lowercase type "/" subtype, each an RFC 6838
// restricted-name of 1..127 bytes: first byte [a-z0-9], then
// [a-z0-9!#$&^_.+-]. No parameters, no whitespace, no uppercase — media types
// are case-insensitive, so lowercase-only is what gives one byte form.
func checkMediaType(s string) error {
	typ, sub, found := strings.Cut(s, "/")
	if !found || !restrictedName(typ) || !restrictedName(sub) {
		return fmt.Errorf("%w: want lowercase type/subtype per RFC 6838, no parameters, at most %d bytes", ErrInvalidMediaType, MaxMediaTypeBytes)
	}
	return nil
}

func restrictedName(s string) bool {
	if len(s) == 0 || len(s) > 127 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case i > 0 && strings.IndexByte("!#$&^_.+-", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// checkName enforces ART-1 RULING_FILENAME at the envelope level: ASCII
// [A-Za-z0-9._-], 1..MaxNameBytes bytes, no leading '.' (which also excludes
// "." and ".."). The allow-list has no space, '=' or LF, which is what keeps
// the header line unambiguous.
//
// This is the envelope's own check, defined locally. The filesystem boundary
// — choosing the target path, O_EXCL, atomic rename — is ART-13
// (client/artifact/fs.go). If ART-13 exports a validator for the same rule,
// this should call it rather than keep a second copy.
func checkName(s string) error {
	bad := len(s) == 0 || len(s) > MaxNameBytes || s[0] == '.'
	for i := 0; !bad && i < len(s); i++ {
		c := s[i]
		bad = !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-')
	}
	if bad {
		return fmt.Errorf("%w: want 1..%d bytes of [A-Za-z0-9._-], not starting with '.'", ErrInvalidName, MaxNameBytes)
	}
	return nil
}
