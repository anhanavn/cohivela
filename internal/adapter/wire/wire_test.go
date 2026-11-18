package wire

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/tenancy"
)

// TestWorkspaceCreatedDocument pins the bytes of cohivela.workspace.v1: the
// document of a workspace without a first identity is what it was before the
// identity existed, and first_human_identity, an additive field, is present
// only when one was linked (GO-CLI-04).
func TestWorkspaceCreatedDocument(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 1, 2, 3, 4, 5, 123456000, time.UTC)
	ws := uuid.MustParse("0198a000-0000-7000-8000-000000000001")
	human := uuid.MustParse("0198a000-0000-7000-8000-000000000002")
	result := tenancy.CreateWorkspaceResult{
		Workspace:  tenancy.Workspace{ID: ws, Slug: "payments", Name: "Payments", CreatedAt: at},
		FirstHuman: tenancy.Principal{WorkspaceID: ws, ID: human, Kind: tenancy.KindHuman, Handle: "lead", DisplayName: "Lead", CreatedAt: at},
	}
	withIdentity := result
	withIdentity.FirstHumanIdentity = &tenancy.Identity{WorkspaceID: ws, PrincipalID: human, Issuer: "https://idp.example.com", Subject: "sub-1&<>", CreatedBy: human, CreatedAt: at}

	const base = `{"schema":"cohivela.workspace.v1","id":"0198a000-0000-7000-8000-000000000001","slug":"payments","name":"Payments",` +
		`"created_at":"2026-01-02T03:04:05.123456Z","first_human":{"id":"0198a000-0000-7000-8000-000000000002","kind":"human","handle":"lead",` +
		`"display_name":"Lead","disabled_at":null,"created_at":"2026-01-02T03:04:05.123456Z"}`
	tests := []struct {
		name   string
		result tenancy.CreateWorkspaceResult
		want   string
	}{
		{"without an identity the document has no first_human_identity", result, base + `}`},
		{"with an identity it ends with first_human_identity of issuer and subject only", withIdentity,
			base + `,"first_human_identity":{"issuer":"https://idp.example.com","subject":"sub-1\u0026\u003c\u003e"}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := json.Marshal(NewWorkspaceCreated(tt.result))
			if err != nil || string(got) != tt.want {
				t.Errorf("document = %s (%v), want %s", got, err, tt.want)
			}
		})
	}
}
