package hashing

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

type sample struct {
	Title string   `json:"title"`
	Items []string `json:"items"`
	Count int      `json:"count"`
}

// TestSumIsTaggedCanonicalJSON pins the exact input: tag, newline, compact
// JSON in struct order, no HTML escaping, no trailing newline.
func TestSumIsTaggedCanonicalJSON(t *testing.T) {
	t.Parallel()
	v := sample{Title: "a<b>&c é", Items: []string{"z", "a"}, Count: 2}
	want := sha256.Sum256([]byte("cohivela.test.v1\n" + `{"title":"a<b>&c é","items":["z","a"],"count":2}`))
	if got := Sum("cohivela.test.v1", v); got != want {
		t.Errorf("Sum = %x, want %x", got, want)
	}
}

func TestSumDependsOnTagAndContent(t *testing.T) {
	t.Parallel()
	v := sample{Title: "x"}
	if Sum("cohivela.a.v1", v) == Sum("cohivela.b.v1", v) {
		t.Error("different tags gave the same hash")
	}
	if Sum("cohivela.a.v1", v) == Sum("cohivela.a.v1", sample{Title: "y"}) {
		t.Error("different content gave the same hash")
	}
}

// TestGoldenVectors fixes hashes so an encoder or library change cannot alter
// them silently (TEST-UNIT-04). The values were computed independently with
// `shasum -a 256` over the literal input bytes.
func TestGoldenVectors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		got  [32]byte
		want string
	}{
		{"Sum", Sum("cohivela.test.v1", sample{Title: "a<b>&c é", Items: []string{"z", "a"}, Count: 2}),
			"c9e34b09f72c0700245c0c6bf411af637239d7767dc63f0acb6974d497dbd16e"},
		// encoding/json escapes U+2028 and U+2029 even without HTML escaping.
		{"Sum with line and paragraph separators", Sum("cohivela.test.v1", sample{Title: "a\u2028b\u2029c"}),
			"9ec9302eeb0580139d42176a74b223c3ca6dc40b4e0a2cee8353a3d1a8e00d0f"},
		{"Raw", Raw("cohivela.revalidation.v1", []byte("contract:reserve-ip"), []byte("\n"), make([]byte, 32), make([]byte, 32)),
			"93bf52e07aea9bf2edfe75651bfe602d008c1cff4778f7d2d5364eb65d027155"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := hex.EncodeToString(tt.got[:]); got != tt.want {
				t.Errorf("%s = %s, want %s", tt.name, got, tt.want)
			}
		})
	}
}
