package task

import (
	"encoding/hex"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/platform/hashing"
)

// TestRequestHashGoldenVectors fixes the request hashes of this module's
// idempotent operations (TEST-UNIT-04). The values were computed with
// `shasum -a 256` over tag, newline and the literal JSON; a change to a
// request struct needs a new tag version.
func TestRequestHashGoldenVectors(t *testing.T) {
	t.Parallel()
	id := uuid.MustParse("01890000-0000-7000-8000-000000000001")
	tests := []struct {
		name string
		got  [32]byte
		want string
	}{
		{"task.create", hashing.Sum(tagCreate, createRequest{Title: "Reserve IPs", Objective: "O", Kind: KindEngineering, OwnerID: id}),
			"f0889debb82f377033f303ed399fd68b4e86c55a6b84ba91e674e4175aa25799"},
		{"task.add_subject", hashing.Sum(tagAddSubject, addSubjectRequest{TaskID: id, SubjectKey: "contract:reserve-ip"}),
			"708194d63288b44bef63cc113da1787a46431906a4166636e07023091c9043e6"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hex.EncodeToString(tt.got[:]); got != tt.want {
				t.Errorf("request hash = %s, want %s", got, tt.want)
			}
		})
	}
}
