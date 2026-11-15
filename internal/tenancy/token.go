package tenancy

import (
	"crypto/subtle"
	"encoding/base32"
	"strings"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/hashing"
)

// TokenHashTag versions the stored hash of a token secret
// (architecture/09-server-mode.md §9.3), the third hash form beside §7.5's.
const TokenHashTag = "cohivela.token.v1"

const tokenPrefix = "chv_"

// b32 is lower-case base32 without padding; decoding goes through FormatToken
// again, so only the canonical spelling is accepted.
var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// FormatToken spells a token: chv_<id>_<secret>, both base32, lower case.
func FormatToken(id uuid.UUID, secret [32]byte) string {
	return tokenPrefix + strings.ToLower(b32.EncodeToString(id[:])) + "_" + strings.ToLower(b32.EncodeToString(secret[:]))
}

// ParseToken reads a token strictly: anything that FormatToken would not
// produce from the decoded parts is rejected.
func ParseToken(s string) (id uuid.UUID, secret [32]byte, ok bool) {
	rest, found := strings.CutPrefix(s, tokenPrefix)
	if !found {
		return uuid.Nil, secret, false
	}
	idText, secretText, found := strings.Cut(rest, "_")
	if !found {
		return uuid.Nil, secret, false
	}
	idBytes, err1 := b32.DecodeString(strings.ToUpper(idText))
	secretBytes, err2 := b32.DecodeString(strings.ToUpper(secretText))
	if err1 != nil || err2 != nil || len(idBytes) != 16 || len(secretBytes) != 32 {
		return uuid.Nil, secret, false
	}
	id, secret = uuid.UUID(idBytes), [32]byte(secretBytes)
	if FormatToken(id, secret) != s {
		return uuid.Nil, [32]byte{}, false
	}
	return id, secret, true
}

// TokenHash is what the database stores for a secret.
func TokenHash(secret [32]byte) [32]byte { return hashing.Raw(TokenHashTag, secret[:]) }

// sameHash compares in constant time.
func sameHash(a, b [32]byte) bool { return subtle.ConstantTimeCompare(a[:], b[:]) == 1 }
