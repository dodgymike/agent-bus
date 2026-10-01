// Package artifact encodes and decodes the inline artifact envelope: the body
// of an ordinary signed direct message that carries one file.
//
// This is Phase 1 of the ART epic as ruled by the operator on 2026-10-01
// (ART-1, DECISIONS.md). The bus does not know a message is an artifact: it
// stores, signs, relays, deduplicates, retains and ACKs the envelope exactly
// as it does any other message body. There is no server change.
//
// # Identity
//
// An artifact has no id of its own. Its identity is the message id the BUS
// mints when the envelope is sent (invariant 1), and ACK/NACK correlation uses
// that message id. The envelope deliberately carries no transfer id, sequence
// number or sender field: the sender and recipient are the fully-qualified
// ids on the message itself (invariant 2), and a second copy inside the body
// would be an unauthenticated claim that could disagree with them.
//
// # Format (v1)
//
// One header line, then the raw content bytes:
//
//	agent-bus-artifact v=1 enc=none type=<media-type> name=<filename> size=<n> sha256=<64 lowercase hex>\n<n content bytes>
//
// The encoding is canonical: every envelope has exactly one byte form, and
// Decode refuses anything Encode would not have produced. See envelope.go
// for the exact field rules and PROTOCOL.md section 15 for the published
// specification.
//
// # What the envelope does and does not protect
//
//   - enc is always "none". Content is plaintext to every bus on the path and
//     at rest; transport is protected by mTLS only. A receiver refuses any
//     other enc value, so a future encrypted form is never read as plaintext.
//   - The SHA-256 digest (crypto/sha256, stdlib) detects truncation and
//     corruption of the content against the header. It is NOT a MAC and
//     authenticates nothing: anyone who can alter the content can recompute
//     the digest. Authenticity comes from the message signature, which
//     recipients cannot yet verify (INVARIANTS.md "Enforcement status").
//   - The filename is advisory metadata. Decode checks that it is in the
//     ruled ASCII allow-list so the header stays unambiguous, but writing the
//     file safely to disk is the receiver's job (ART-13), and the receiver
//     must never use the name as a path.
//
// This package must not import anything under internal/ (see package client):
// it is public so an agent can embed it (invariant 7).
package artifact
