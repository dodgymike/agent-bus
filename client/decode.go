package client

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// strictEnvelope is implemented by response types whose required top-level
// fields must be PRESENT in the JSON, not merely non-zero after decoding.
//
// Why this exists: encoding/json zero-values a missing field, so a missing
// `messages` and an empty `messages: []` decode identically and no later check
// can tell them apart. For a message batch the two mean different things — an
// empty batch is the ordinary steady state of a quiet bus, while a batch with
// no `messages` field at all is not a batch response — so the distinction must
// be made at the moment of decoding, before the information is gone.
type strictEnvelope interface {
	// requiredResponseFields names the JSON object keys that must be present
	// in the response body for the value to be considered well-formed.
	requiredResponseFields() []string
}

// decodeStrict decodes a single JSON value into out, rejecting unknown fields,
// trailing data after the value, and — for strictEnvelope values — a missing
// required field.
//
// It is the ONLY way a 2xx response body is decoded (transport.go). A plain
// json.Unmarshal here would silently ignore every field the bus sends that this
// package does not model, and zero-value every field the bus forgot to send;
// both are exactly the failures this package must fail closed on, because the
// bus on the other end is not trusted to produce the shape the caller expects.
func decodeStrict(body []byte, out interface{}) error {
	if env, ok := out.(strictEnvelope); ok {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(body, &fields); err != nil {
			return err
		}
		for _, name := range env.requiredResponseFields() {
			if _, present := fields[name]; !present {
				return fmt.Errorf("missing required field %q", name)
			}
		}
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return err
	}

	// A decoder reads exactly one value and ignores whatever follows; a plain
	// json.Unmarshal refuses trailing non-whitespace. Preserve that refusal
	// rather than silently accepting a body that carries a second value.
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		if err == nil {
			err = fmt.Errorf("unexpected data after the top-level JSON value")
		}
		return err
	}
	return nil
}

// requiredResponseFields pins the fields a well-formed message batch must
// carry. `rejected` is deliberately not required: it is absent on a current
// bus and on an empty batch, so its absence proves nothing.
func (Batch) requiredResponseFields() []string {
	return []string{"messages", "cursor"}
}

// requiredResponseFields pins the field a well-formed roster listing must
// carry. `count` is deliberately not required: it is derived locally, never
// taken from the wire, so a bus that omits it is not malformed.
func (AgentList) requiredResponseFields() []string {
	return []string{"agents"}
}
