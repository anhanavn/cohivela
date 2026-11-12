package ids

import "testing"

func TestUUIDv7IsVersion7AndUnique(t *testing.T) {
	t.Parallel()
	var g Generator = UUIDv7{}
	seen := map[string]bool{}
	for range 1000 {
		id := g.New()
		if id.Version() != 7 {
			t.Fatalf("version = %d, want 7", id.Version())
		}
		if seen[id.String()] {
			t.Fatalf("duplicate id %s", id)
		}
		seen[id.String()] = true
	}
}
