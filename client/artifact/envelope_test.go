package artifact_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/dodgymike/agent-bus/client"
	"github.com/dodgymike/agent-bus/client/artifact"
)

// mustEncode encodes or fails the test.
func mustEncode(t *testing.T, mediaType, name string, content []byte) []byte {
	t.Helper()
	b, err := artifact.Encode(mediaType, name, content)
	if err != nil {
		t.Fatalf("Encode(%q, %q, %d bytes): %v", mediaType, name, len(content), err)
	}
	return b
}

// rawEnvelope builds an envelope by hand, bypassing Encode, so the decoder can
// be fed headers Encode would never produce.
func rawEnvelope(header string, content []byte) []byte {
	return append([]byte(header), content...)
}

func digestHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// TestArtifactManifestCanonicalAndBounded is the ART-2 proof. It pins the v1
// byte layout, the bounds, and the decoder's refusal of every non-canonical
// or inconsistent form.
func TestArtifactManifestCanonicalAndBounded(t *testing.T) {
	content := []byte("diff --git a/x b/x\n+hello\n")
	dh := digestHex(content)

	t.Run("golden_v1_layout", func(t *testing.T) {
		got := mustEncode(t, "text/x-diff", "fix-1.patch", content)
		want := "agent-bus-artifact v=1 enc=none type=text/x-diff name=fix-1.patch size=26 sha256=" + dh + "\n" + string(content)
		if string(got) != want {
			t.Fatalf("v1 layout changed:\n got %q\nwant %q", got, want)
		}
	})

	t.Run("round_trip_and_deterministic", func(t *testing.T) {
		a := mustEncode(t, "application/octet-stream", "blob.bin", content)
		b := mustEncode(t, "application/octet-stream", "blob.bin", content)
		if !bytes.Equal(a, b) {
			t.Fatal("Encode is not deterministic")
		}
		h, c, err := artifact.Decode(a)
		if err != nil {
			t.Fatalf("Decode: %v", err)
		}
		if h.Version != artifact.Version || h.Enc != artifact.EncNone || h.MediaType != "application/octet-stream" ||
			h.Name != "blob.bin" || h.Size != len(content) || h.SHA256 != sha256.Sum256(content) {
			t.Fatalf("decoded header wrong: %+v", h)
		}
		if !bytes.Equal(c, content) {
			t.Fatal("decoded content differs")
		}
		// Decode must not alias the caller's buffer.
		a[len(a)-1] ^= 0xff
		if !bytes.Equal(c, content) {
			t.Fatal("decoded content aliases the input buffer")
		}
	})

	t.Run("empty_content", func(t *testing.T) {
		env := mustEncode(t, "text/plain", "empty.txt", nil)
		h, c, err := artifact.Decode(env)
		if err != nil || h.Size != 0 || len(c) != 0 {
			t.Fatalf("empty artifact: h=%+v len=%d err=%v", h, len(c), err)
		}
	})

	t.Run("bounds", func(t *testing.T) {
		if artifact.MaxEnvelopeBytes != client.MaxBodyBytes {
			t.Fatalf("MaxEnvelopeBytes %d != client.MaxBodyBytes %d", artifact.MaxEnvelopeBytes, client.MaxBodyBytes)
		}
		hdrCap, contentCap := artifact.MaxHeaderBytes, artifact.MaxContentBytes
		if hdrCap != 1024 || contentCap != 64512 {
			t.Fatalf("ruled bounds drifted (ART-1 RULING_SIZES): header=%d content=%d", hdrCap, contentCap)
		}
		// Largest legal header plus largest legal content fits in one body.
		longType := strings.Repeat("a", 127) + "/" + strings.Repeat("b", 127)
		if len(longType) != artifact.MaxMediaTypeBytes {
			t.Fatalf("longest media type is %d bytes, MaxMediaTypeBytes is %d", len(longType), artifact.MaxMediaTypeBytes)
		}
		longName := strings.Repeat("n", artifact.MaxNameBytes)
		big := bytes.Repeat([]byte{0xA5}, artifact.MaxContentBytes)
		env := mustEncode(t, longType, longName, big)
		if len(env) > artifact.MaxEnvelopeBytes {
			t.Fatalf("max envelope is %d bytes > %d", len(env), artifact.MaxEnvelopeBytes)
		}
		hdrLen := bytes.IndexByte(env, '\n') + 1
		if hdrLen > artifact.MaxHeaderBytes {
			t.Fatalf("max header is %d bytes > %d", hdrLen, artifact.MaxHeaderBytes)
		}
		if _, _, err := artifact.Decode(env); err != nil {
			t.Fatalf("max envelope does not decode: %v", err)
		}
		if _, err := artifact.Encode("text/plain", "x", make([]byte, artifact.MaxContentBytes+1)); !errors.Is(err, artifact.ErrTooLarge) {
			t.Fatalf("oversize content: err=%v, want ErrTooLarge", err)
		}
	})

	t.Run("encode_refuses_names", func(t *testing.T) {
		for _, n := range []string{"", ".", "..", ".hidden", "a/b", `a\b`, "a b", "a\nb", "a=b", "a\x00b", "café",
			strings.Repeat("n", artifact.MaxNameBytes+1)} {
			if _, err := artifact.Encode("text/plain", n, content); !errors.Is(err, artifact.ErrInvalidName) {
				t.Errorf("name %q: err=%v, want ErrInvalidName", n, err)
			}
		}
		for _, n := range []string{"a", "A-Z_0.9", "x..y", "trailing.", strings.Repeat("n", artifact.MaxNameBytes)} {
			if _, err := artifact.Encode("text/plain", n, content); err != nil {
				t.Errorf("name %q refused: %v", n, err)
			}
		}
	})

	t.Run("encode_refuses_media_types", func(t *testing.T) {
		for _, m := range []string{"", "text", "text/", "/plain", "text/plain; charset=utf-8", "Text/Plain",
			"text/pl ain", "text/plain/x", "-x/y", "x/-y", "text/café", "a/" + strings.Repeat("b", 128),
			strings.Repeat("a", 128) + "/b"} {
			if _, err := artifact.Encode(m, "x", content); !errors.Is(err, artifact.ErrInvalidMediaType) {
				t.Errorf("media type %q: err=%v, want ErrInvalidMediaType", m, err)
			}
		}
		for _, m := range []string{"text/plain", "application/vnd.git-bundle", "text/x-diff", "application/x.y+z"} {
			if _, err := artifact.Encode(m, "x", content); err != nil {
				t.Errorf("media type %q refused: %v", m, err)
			}
		}
	})

	t.Run("decode_refuses", func(t *testing.T) {
		pre := "agent-bus-artifact v=1 enc=none type=text/x-diff name=fix-1.patch "
		ok := pre + "size=26 sha256=" + dh + "\n"
		tooLongType := "a/" + strings.Repeat("b", 2000)
		cases := []struct {
			name string
			env  []byte
			want error
		}{
			{"empty_body", nil, artifact.ErrNotArtifact},
			{"plain_message", []byte("hello there\n"), artifact.ErrNotArtifact},
			{"magic_prefix_only", []byte("agent-bus-artifactX v=1\n"), artifact.ErrNotArtifact},
			{"no_newline_within_cap", bytes.Repeat([]byte("agent-bus-artifact "), 100), artifact.ErrHeaderTooLarge},
			{"header_over_cap", rawEnvelope("agent-bus-artifact v=1 enc=none type="+tooLongType+" name=x size=0 sha256="+digestHex(nil)+"\n", nil), artifact.ErrHeaderTooLarge},
			{"envelope_over_body_cap", rawEnvelope(ok, make([]byte, artifact.MaxEnvelopeBytes)), artifact.ErrTooLarge},
			{"unknown_version", rawEnvelope(strings.Replace(ok, "v=1", "v=2", 1), content), artifact.ErrUnknownVersion},
			{"padded_version", rawEnvelope(strings.Replace(ok, "v=1", "v=01", 1), content), artifact.ErrUnknownVersion},
			{"version_missing", rawEnvelope(strings.Replace(ok, "v=1 ", "", 1), content), artifact.ErrUnknownVersion},
			{"enc_aes", rawEnvelope(strings.Replace(ok, "enc=none", "enc=aes", 1), content), artifact.ErrUnsupportedEncoding},
			{"enc_upper", rawEnvelope(strings.Replace(ok, "enc=none", "enc=NONE", 1), content), artifact.ErrUnsupportedEncoding},
			{"upper_hex_digest", rawEnvelope(pre+"size=26 sha256="+strings.ToUpper(dh)+"\n", content), artifact.ErrNonCanonical},
			{"leading_zero_size", rawEnvelope(pre+"size=026 sha256="+dh+"\n", content), artifact.ErrNonCanonical},
			{"plus_size", rawEnvelope(pre+"size=+26 sha256="+dh+"\n", content), artifact.ErrMalformed},
			{"crlf", rawEnvelope(pre+"size=26 sha256="+dh+"\r\n", content), artifact.ErrMalformed},
			{"double_space", rawEnvelope(strings.Replace(ok, " name=", "  name=", 1), content), artifact.ErrMalformed},
			{"fields_reordered", rawEnvelope("agent-bus-artifact v=1 enc=none name=fix-1.patch type=text/x-diff size=26 sha256="+dh+"\n", content), artifact.ErrMalformed},
			{"extra_field", rawEnvelope(pre+"size=26 sha256="+dh+" base=abc\n", content), artifact.ErrMalformed},
			{"short_digest", rawEnvelope(pre+"size=26 sha256="+dh[:62]+"\n", content), artifact.ErrMalformed},
			{"bad_name", rawEnvelope(strings.Replace(ok, "name=fix-1.patch", "name=..", 1), content), artifact.ErrInvalidName},
			{"bad_media_type", rawEnvelope(strings.Replace(ok, "type=text/x-diff", "type=Text/X-Diff", 1), content), artifact.ErrInvalidMediaType},
			{"declared_over_content_cap", rawEnvelope(pre+"size=64513 sha256="+dh+"\n", content), artifact.ErrTooLarge},
			{"truncated", rawEnvelope(ok, content[:25]), artifact.ErrSizeMismatch},
			{"trailing_bytes", rawEnvelope(ok, append(append([]byte{}, content...), '\n')), artifact.ErrTrailingBytes},
			{"digest_mismatch", rawEnvelope(ok, append([]byte("X"), content[1:]...)), artifact.ErrDigestMismatch},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h, c, err := artifact.Decode(tc.env)
				if !errors.Is(err, tc.want) {
					t.Fatalf("err=%v, want %v", err, tc.want)
				}
				if c != nil || h != (artifact.Header{}) {
					t.Fatalf("refused envelope returned data: h=%+v len=%d", h, len(c))
				}
			})
		}
	})

	// Canonicality: any byte string Decode accepts is exactly what Encode
	// produces for the decoded fields. Exercised over every single-byte
	// substitution, deletion and insertion in a valid header.
	t.Run("one_byte_form_per_envelope", func(t *testing.T) {
		base := mustEncode(t, "text/x-diff", "fix-1.patch", content)
		hdrLen := bytes.IndexByte(base, '\n') + 1
		subs := []byte{0, ' ', '\n', '\r', '0', '1', '9', 'a', 'A', 'f', 'F', '=', '/', '.', '-', '+', 0xff}
		checked := 0
		check := func(m []byte) {
			h, c, err := artifact.Decode(m)
			if err != nil {
				return
			}
			checked++
			re, err := artifact.Encode(h.MediaType, h.Name, c)
			if err != nil {
				t.Fatalf("accepted %q but cannot re-encode: %v", m, err)
			}
			if !bytes.Equal(re, m) {
				t.Fatalf("accepted a non-canonical form:\n got %q\n canonical %q", m, re)
			}
		}
		for i := 0; i < hdrLen; i++ {
			for _, s := range subs {
				m := append([]byte{}, base...)
				m[i] = s
				check(m)
				check(append(append(append([]byte{}, base[:i]...), s), base[i:]...))
			}
			check(append(append([]byte{}, base[:i]...), base[i+1:]...))
		}
		if checked == 0 {
			t.Fatal("no mutation decoded; the property was not exercised")
		}
	})
}

// FuzzDecode asserts the canonical-form property on arbitrary input: whatever
// Decode accepts, Encode reproduces byte for byte.
func FuzzDecode(f *testing.F) {
	f.Add([]byte("agent-bus-artifact v=1 enc=none type=text/plain name=a size=0 sha256=" + digestHex(nil) + "\n"))
	f.Add([]byte("hello"))
	f.Fuzz(func(t *testing.T, b []byte) {
		h, c, err := artifact.Decode(b)
		if err != nil {
			return
		}
		re, err := artifact.Encode(h.MediaType, h.Name, c)
		if err != nil || !bytes.Equal(re, b) {
			t.Fatalf("accepted non-canonical input %q (re-encode %q, err %v)", b, re, err)
		}
	})
}
