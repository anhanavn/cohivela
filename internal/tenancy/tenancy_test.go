package tenancy

import "testing"

func TestKindValid(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		kind Kind
		want bool
	}{
		{name: "human is valid", kind: KindHuman, want: true},
		{name: "agent is valid", kind: KindAgent, want: true},
		{name: "service is valid", kind: KindService, want: true},
		{name: "empty kind is invalid", kind: "", want: false},
		{name: "capitalized kind is invalid", kind: "Human", want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := tt.kind.Valid(); got != tt.want {
				t.Errorf("Kind(%q).Valid() = %v, want %v", tt.kind, got, tt.want)
			}
		})
	}
}
