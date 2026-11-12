// Package hashing computes the two hash forms of
// architecture/07-cross-cutting.md §7.5. Every hash starts with a versioned
// domain tag and a newline, so two kinds of content never share a hash input.
//
// Changing what a struct passed to Sum contains, or how it encodes, changes
// every hash of that kind: it needs a new tag version, and the golden vectors
// in the tests catch an accidental change (TEST-UNIT-04).
package hashing

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
)

// Sum returns SHA-256(tag + "\n" + canonical JSON of v), the form of content
// hashes and request hashes. v is a dedicated struct without maps; fields
// encode in struct order, HTML characters are not escaped, and the encoder's
// trailing newline is not part of the input.
//
// Sum panics if v cannot be encoded: v is always a struct the caller defines,
// so a failure is a programming error, not an input error.
func Sum(tag string, v any) [32]byte {
	var body bytes.Buffer
	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(fmt.Sprintf("hashing.Sum(%s): %v", tag, err))
	}
	h := sha256.New()
	h.Write([]byte(tag + "\n"))
	h.Write(bytes.TrimSuffix(body.Bytes(), []byte("\n")))
	return [32]byte(h.Sum(nil))
}

// Raw returns SHA-256(tag + "\n" + parts...), with no separators added: the
// caller passes them, as the change fingerprint of §7.5 specifies.
func Raw(tag string, parts ...[]byte) [32]byte {
	h := sha256.New()
	h.Write([]byte(tag + "\n"))
	for _, p := range parts {
		h.Write(p)
	}
	return [32]byte(h.Sum(nil))
}
