package migrations

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/anhanavn/cohivela/internal/platform/errs"
	"github.com/anhanavn/cohivela/internal/platform/postgres/postgrestest"
)

func TestCompareVersions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		have, want []int64
		rule       string // "" means current
		haveV      string
	}{
		{"current", []int64{1, 2, 3}, []int64{1, 2, 3}, "", ""},
		{"empty database", nil, []int64{1, 2}, "schema_behind", "0"},
		{"one pending", []int64{1, 2}, []int64{1, 2, 3}, "schema_behind", "2"},
		{"gap", []int64{1, 3}, []int64{1, 2, 3}, "schema_behind", "3"},
		{"newer database", []int64{1, 2, 3, 4}, []int64{1, 2, 3}, "schema_ahead", "4"},
		{"unknown and pending", []int64{1, 5}, []int64{1, 2}, "schema_ahead", "5"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := compareVersions("op", tt.have, tt.want)
			if tt.rule == "" {
				if err != nil {
					t.Fatalf("compareVersions = %v, want nil", err)
				}
				return
			}
			e, ok := errors.AsType[*errs.Error](err)
			if !ok || e.Kind != errs.Unavailable || e.Detail["rule"] != tt.rule || e.Detail["have"] != tt.haveV ||
				e.Detail["want"] != last(tt.want) {
				t.Errorf("compareVersions = %v, want unavailable rule=%s have=%s want=%s", err, tt.rule, tt.haveV, last(tt.want))
			}
		})
	}
}

func TestReadErrorMeansBehindWhenTheTableIsMissingOrUnreadable(t *testing.T) {
	t.Parallel()
	want := []int64{1, 2, 3}
	for code, rule := range map[string]string{"42P01": "schema_behind", "42501": "schema_behind", "57P01": ""} {
		t.Run(code, func(t *testing.T) {
			t.Parallel()
			err := readError("op", fmt.Errorf("read: %w", &pgconn.PgError{Code: code, Message: "canary"}), want)
			e, ok := errors.AsType[*errs.Error](err)
			if !ok || e.Kind != errs.Unavailable || e.Detail["sqlstate"] != code || e.Detail["rule"] != rule {
				t.Fatalf("readError(%s) = %v, want unavailable sqlstate=%s rule=%q", code, err, code, rule)
			}
			if rule != "" && (e.Detail["have"] != "0" || e.Detail["want"] != "3") {
				t.Errorf("detail = %v, want have=0 want=3", e.Detail)
			}
			if strings.Contains(e.Message(), "canary") {
				t.Errorf("message %q carries PostgreSQL text", e.Message())
			}
		})
	}
}

func TestEmbeddedVersionsAreTheFileNumbers(t *testing.T) {
	t.Parallel()
	got, err := embeddedVersions()
	if err != nil {
		t.Fatal(err)
	}
	names := embeddedFiles(t)
	if len(got) != len(names) || got[0] != 1 || got[len(got)-1] != int64(len(names)) {
		t.Errorf("embeddedVersions = %v, want 1..%d", got, len(names))
	}
}

// TestIntegrationCheckCurrentAsApplicationRole relies on `make test-db` having
// migrated the test database: the application role can read the version table.
func TestIntegrationCheckCurrentAsApplicationRole(t *testing.T) {
	t.Parallel()
	pool := postgrestest.Pool(t, postgrestest.URL(t))
	if err := CheckCurrent(postgrestest.Context(t), pool); err != nil {
		t.Errorf("CheckCurrent = %v, want nil", err)
	}
}

// TestIntegrationAppliedVersionsReadsTheLatestRowPerVersion runs the query on
// one owner connection against a temporary goose_db_version, which shadows
// the real one for that session only: goose records a migration rolled back
// by a newer row with is_applied = false.
func TestIntegrationAppliedVersionsReadsTheLatestRowPerVersion(t *testing.T) {
	t.Parallel()
	pool := postgrestest.Pool(t, postgrestest.OwnerURL(t))
	ctx := postgrestest.Context(t)
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	defer func() { _, _ = conn.Exec(ctx, "DROP TABLE IF EXISTS pg_temp.goose_db_version") }()
	if _, err := conn.Exec(ctx, `CREATE TEMPORARY TABLE goose_db_version (
		id integer PRIMARY KEY, version_id bigint NOT NULL, is_applied boolean NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO goose_db_version (id, version_id, is_applied) VALUES
		(1, 0, true), (2, 1, true), (3, 2, true), (4, 3, true), (5, 3, false), (6, 2, false), (7, 2, true)`); err != nil {
		t.Fatal(err)
	}
	got, err := appliedVersions(ctx, conn)
	if err != nil || !slices.Equal(got, []int64{1, 2}) {
		t.Errorf("appliedVersions = %v, %v, want [1 2]: 3 was rolled back, 2 re-applied, 0 is goose's own", got, err)
	}
}
