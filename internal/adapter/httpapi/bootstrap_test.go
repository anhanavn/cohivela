package httpapi

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"github.com/anhanavn/cohivela/internal/adapter/httpapi/httpapitest"
	"github.com/anhanavn/cohivela/internal/app"
	"github.com/anhanavn/cohivela/internal/platform/config"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
	"github.com/anhanavn/cohivela/internal/tenancy"
)

// TestIntegrationTheFirstHumanOfANewWorkspaceLogsInWithoutALink is the bootstrap
// of 09 §9.3: the workspace is created with its first human's identity and
// nothing else is linked, yet an ID token of that identity reaches /me, while
// the same issuer's token for another subject does not.
func TestIntegrationTheFirstHumanOfANewWorkspaceLogsInWithoutALink(t *testing.T) {
	t.Parallel()
	ctx := postgrestest.Context(t)
	svc, err := app.New(ctx, config.Config{DatabaseURL: postgrestest.URL(t)})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(svc.Close)
	iss, clk := httpapitest.NewIssuer(t), newManualClock()
	const subject = "first-human-subject-" + oidcCanary
	res, err := svc.Tenancy.CreateWorkspace(ctx, tenancy.CreateWorkspaceInput{
		Slug: "ws-" + uuid.NewString(), Name: "Bootstrap test", FirstHumanHandle: "ada",
		FirstHumanIssuer: iss.URL(), FirstHumanSubject: subject,
	})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{svc: svc, ws: res.Workspace, human: tenancy.Actor{WorkspaceID: res.Workspace.ID, PrincipalID: res.FirstHuman.ID, Kind: tenancy.KindHuman}}
	srv, _ := f.idServer(t, iss, clk)

	resp, body := get(t, srv, "/v1/workspaces/"+f.ws.Slug+"/me", idToken(iss, clk, subject))
	if resp.StatusCode != 200 {
		t.Fatalf("GET /me with the first human's ID token = %d %s, want 200", resp.StatusCode, body)
	}
	var me struct {
		Schema    string `json:"schema"`
		Workspace string `json:"workspace"`
		Principal struct {
			ID     string `json:"id"`
			Kind   string `json:"kind"`
			Handle string `json:"handle"`
		} `json:"principal"`
	}
	if err := json.Unmarshal([]byte(body), &me); err != nil || me.Schema != "cohivela.me.v1" || me.Workspace != f.ws.Slug ||
		me.Principal.ID != res.FirstHuman.ID.String() || me.Principal.Kind != "human" || me.Principal.Handle != "ada" {
		t.Errorf("GET /me = %s (%v), want the first human of the new workspace", body, err)
	}

	if resp, body := get(t, srv, "/v1/workspaces/"+f.ws.Slug+"/me", idToken(iss, clk, "another-"+oidcCanary)); resp.StatusCode != 401 {
		t.Errorf("GET /me with another subject = %d %s, want 401", resp.StatusCode, body)
	}
}
