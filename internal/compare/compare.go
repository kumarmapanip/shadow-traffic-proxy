// Package compare performs semantic comparison of JSON documents.
package compare

import (
	"bytes"
	"encoding/json"
)

// Equal reports whether a and b encode the same JSON value. Object key
// order and insignificant whitespace are ignored; array order and number
// formatting are significant (1 and 1.0 compare different).
func Equal(a, b json.RawMessage) bool {
	ca, err := canonical(a)
	if err != nil {
		return false
	}
	cb, err := canonical(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

// canonical decodes raw and re-encodes it so equivalent documents produce
// identical bytes: encoding/json sorts map keys, and UseNumber preserves
// number literals exactly (no float64 precision loss on large integers).
func canonical(raw json.RawMessage) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}
