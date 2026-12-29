package archtest

import (
	"slices"
	"testing"
)

// The expected violations are written out, so that a rule that is dropped or
// loosened by mistake fails here.
func TestCheck(t *testing.T) {
	t.Parallel()

	file := func(name string, imports ...string) source { return source{name, imports} }
	// edge is one file with one import that must be reported under rule.
	type edge struct{ rule, file, imported string }
	forbidden := []edge{
		{"GO-LAYOUT-05", "internal/platform/ids/ids.go", "internal/tenancy"},
		{"GO-LAYOUT-05", "internal/platform/ids/ids.go", "internal/adapter/wire"},
		{"GO-LAYOUT-05", "internal/platform/ids/ids.go", "internal/app"},
		{"GO-LAYOUT-05", "internal/platform/postgres/postgrestest/x.go", "internal/tenancy"},
		{"GO-LAYOUT-05", "internal/platform/ids/ids_test.go", "internal/tenancy"},
		{"GO-LAYOUT-06", "internal/task/task.go", "internal/adapter/wire"},
		{"GO-LAYOUT-06", "internal/task/task.go", "internal/app"},
		{"GO-LAYOUT-06", "internal/task/task.go", "cmd/cohivela"},
		{"GO-LAYOUT-07", "internal/task/task.go", "net/http"},
		{"GO-LAYOUT-07", "internal/task/task_test.go", "net/http/httptest"},
		{"GO-LAYOUT-07", "internal/app/app.go", "github.com/modelcontextprotocol/go-sdk/mcp"},
		{"GO-LAYOUT-07", "cmd/cohivela/main.go", "net/http"},
		{"GO-LAYOUT-08", "internal/tenancy/service.go", "internal/task"},
		{"GO-LAYOUT-08", "internal/task/service.go", "internal/decision"},
		{"GO-LAYOUT-08", "internal/decision/service.go", "internal/validity"},
		{"GO-LAYOUT-08", "internal/validity/service.go", "internal/task"},
		{"GO-LAYOUT-08", "internal/validity/service.go", "internal/brief"},
		{"GO-LAYOUT-09", "internal/adapter/cli/cli.go", "internal/platform/postgres"},
		{"GO-LAYOUT-09", "internal/adapter/wire/wire_test.go", "internal/platform/idempotency"},
		{"GO-LAYOUT-12", "internal/platform/postgres/postgres.go", "internal/platform/postgres/postgrestest"},
		{"GO-LAYOUT-12", "cmd/cohivela/main.go", "internal/tenancy/tenancytest"},
		{"GO-LAYOUT-13", "internal/adapter/client/client.go", "internal/app"},
		{"GO-LAYOUT-13", "internal/adapter/login/flow.go", "internal/adapter/httpapi"},
		{"GO-LAYOUT-13", "internal/adapter/mcp/mcp.go", "internal/app"},
		{"GO-LAYOUT-13", "internal/adapter/client/client.go", "internal/tenancy"},
		{"GO-LAYOUT-13", "internal/adapter/login/flow.go", "internal/task"},
		{"GO-LAYOUT-13", "internal/adapter/mcp/mcp.go", "internal/decision"},
		{"GO-LAYOUT-13", "internal/adapter/mcp/mcp.go", "internal/adapter/login"},
		{"GO-LAYOUT-13", "internal/adapter/client/client.go", "internal/adapter/login"},
		{"GO-LAYOUT-13", "internal/adapter/login/flow.go", "internal/adapter/client"},
		{"GO-LAYOUT-13", "internal/adapter/cli/cli.go", "github.com/coreos/go-oidc/v3/oidc"},
		{"GO-LAYOUT-13", "internal/adapter/httpapi/oidc.go", "golang.org/x/oauth2"},
		{"GO-LAYOUT-13", "internal/adapter/mcp/mcp.go", "internal/adapter/cli"},
	}
	for _, e := range forbidden {
		t.Run(e.rule+" "+e.file+" imports "+e.imported, func(t *testing.T) {
			t.Parallel()

			want := []violation{{e.rule, e.file, e.imported}}
			if got := check([]source{file(e.file, e.imported)}); !slices.Equal(got, want) {
				t.Errorf("check = %v, want %v", got, want)
			}
		})
	}

	tests := []struct {
		name  string
		files []source
		want  []violation
	}{
		{
			name: "allowed edges of each layer pass",
			files: []source{
				file("cmd/cohivela/main.go", "internal/adapter/cli", "internal/platform/config"),
				file("internal/platform/postgres/tx.go", "internal/platform/errs"),
				file("internal/task/service.go", "internal/tenancy", "internal/platform/postgres", "internal/platform/idempotency"),
				file("internal/validity/service.go", "internal/decision", "internal/tenancy"),
				file("internal/brief/service.go", "internal/task", "internal/decision", "internal/validity", "internal/tenancy"),
				file("internal/app/app.go", "internal/brief", "internal/platform/postgres"),
				file("internal/adapter/cli/cli.go", "internal/app", "internal/adapter/login", "internal/adapter/client", "internal/adapter/httpapi"),
				file("internal/adapter/httpapi/oidc.go", "net/http", "github.com/coreos/go-oidc/v3/oidc"),
				file("internal/adapter/login/flow.go", "internal/tenancy", "golang.org/x/oauth2", "github.com/coreos/go-oidc/v3/oidc"),
				file("internal/adapter/mcp/mcp.go", "internal/adapter/client", "internal/tenancy", "github.com/modelcontextprotocol/go-sdk/mcp"),
				file("internal/adapter/client/client.go", "internal/adapter/wire", "net/http"),
			},
		},
		{
			name: "a test file and a helper may import helpers and their own package",
			files: []source{
				file("internal/platform/clock/clock_test.go", "internal/platform/clock", "internal/tenancy/tenancytest"),
				file("internal/adapter/client/client_test.go", "internal/adapter/httpapi/httpapitest", "internal/platform/postgres/postgrestest"),
				file("internal/tenancy/tenancytest/tenancytest.go", "internal/tenancy", "internal/platform/postgres/postgrestest"),
			},
		},
		{
			name: "a test file may import adapter/login",
			files: []source{
				file("internal/adapter/client/client_test.go", "internal/adapter/login"),
			},
		},
		{
			name:  "an unclassified package fails",
			files: []source{file("internal/search/search.go", "internal/app")},
			want:  []violation{{"TEST-ARCH-02", "internal/search/search.go", ""}},
		},
		{
			name:  "a test helper of an unclassified package fails",
			files: []source{file("internal/search/searchtest/x.go")},
			want:  []violation{{"TEST-ARCH-02", "internal/search/searchtest/x.go", ""}},
		},
		{
			name: "a client reaches the server through another package",
			files: []source{
				file("internal/adapter/client/client.go", "internal/adapter/wire"),
				file("internal/adapter/wire/wire.go", "internal/app"),
			},
			want: []violation{{"GO-LAYOUT-13", "internal/adapter/wire/wire.go", "internal/app"}},
		},
		{
			name: "mcp reaches the CLI and through it the stored login",
			files: []source{
				file("internal/adapter/mcp/mcp.go", "internal/adapter/wire"),
				file("internal/adapter/wire/wire.go", "internal/adapter/cli"),
				file("internal/adapter/cli/cli.go", "internal/adapter/login"),
			},
			want: []violation{
				{"GO-LAYOUT-13", "internal/adapter/wire/wire.go", "internal/adapter/cli"},
				{"GO-LAYOUT-13", "internal/adapter/cli/cli.go", "internal/adapter/login"},
			},
		},
		{
			name: "login reaches the server through another package",
			files: []source{
				file("internal/adapter/login/flow.go", "internal/adapter/wire"),
				file("internal/adapter/wire/wire.go", "internal/app"),
			},
			want: []violation{{"GO-LAYOUT-13", "internal/adapter/wire/wire.go", "internal/app"}},
		},
		{
			name: "the closure ignores test files",
			files: []source{
				file("internal/adapter/client/client.go", "internal/adapter/wire"),
				file("internal/adapter/wire/wire_test.go", "internal/adapter/login"),
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := check(tt.files); !slices.Equal(got, tt.want) {
				t.Errorf("check = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAClassifiedPackageWithoutFilesIsMissingUnlessItIsNotBuilt(t *testing.T) {
	t.Parallel()

	got := missing([]source{{file: "internal/tenancy/tenancy.go"}})
	for pkg, want := range map[string]bool{
		"internal/task":        true,
		"internal/tenancy":     false,
		"internal/adapter/mcp": false,
	} {
		if slices.Contains(got, pkg) != want {
			t.Errorf("missing contains %s = %t, want %t", pkg, !want, want)
		}
	}
}
