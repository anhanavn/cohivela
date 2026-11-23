# Developer entry points. Run `make <target>` from the repository root.

# Load local settings from .env if it exists (it is gitignored).
-include .env
export COHIVELA_DATABASE_URL COHIVELA_TEST_DATABASE_URL COHIVELA_MIGRATE_DATABASE_URL COHIVELA_TEST_MIGRATE_DATABASE_URL

.PHONY: db-up db-down db-reset migrate fmt fmt-check vet test test-unit test-db test-integration test-e2e migrate-test build check

db-up:
	docker compose up -d --wait

db-down:
	docker compose down

# Destroys all local database data, then starts fresh (init scripts run again).
db-reset:
	docker compose down -v
	docker compose up -d --wait

# Applies pending migrations to the development database with the owner role.
migrate:
	go run ./cmd/cohivela migrate up

fmt:
	gofmt -w .

fmt-check:
	@test -z "$$(gofmt -l .)" || (echo "Run 'make fmt'. Unformatted files:"; gofmt -l .; exit 1)

vet:
	go vet ./...

# Unit tests only: the test database URLs are cleared so database tests skip and
# `make check` does not depend on a running database. `make test-db` runs them.
test:
	COHIVELA_TEST_DATABASE_URL= COHIVELA_TEST_MIGRATE_DATABASE_URL= go test ./...

test-unit: test

# Flags for every target that runs database tests. The packages share one test
# database with max_connections 100, and go test's defaults for -p (packages run
# at once) and -parallel (tests per package) are the CPU count, so a machine with
# more CPUs runs more at once and can be refused with SQLSTATE 53300. Fixed values
# bound how many packages and tests run at once. They do not bound a pool: pgxpool's
# maximum, max(4, NumCPU), still grows with the CPU count, which matters only to a
# test that holds many connections at once; none does today.
DB_TEST_FLAGS := -p 4 -parallel 4

# Database tests must run, never silently skip. -race guards pgxpool's background goroutines.
# The test database is migrated first with the owner role; the tests then connect
# as the application role. An unset owner URL fails here instead of skipping.
# Recipe lines that expand a URL start with @ so make never prints a password.
test-db:
	@test -n "$(COHIVELA_TEST_MIGRATE_DATABASE_URL)" || (echo "COHIVELA_TEST_MIGRATE_DATABASE_URL is not set; copy .env.example to .env"; exit 2)
	@echo "cohivela migrate up (test database, owner role)"
	@COHIVELA_MIGRATE_DATABASE_URL="$(COHIVELA_TEST_MIGRATE_DATABASE_URL)" go run ./cmd/cohivela migrate up
	COHIVELA_REQUIRE_DB=1 go test -race -count=1 $(DB_TEST_FLAGS) ./...

# Module integration tests only (internal/...), then the end-to-end scenario
# only (test/e2e). Both migrate the test database first, like test-db.
migrate-test:
	@test -n "$(COHIVELA_TEST_MIGRATE_DATABASE_URL)" || (echo "COHIVELA_TEST_MIGRATE_DATABASE_URL is not set; copy .env.example to .env"; exit 2)
	@echo "cohivela migrate up (test database, owner role)"
	@COHIVELA_MIGRATE_DATABASE_URL="$(COHIVELA_TEST_MIGRATE_DATABASE_URL)" go run ./cmd/cohivela migrate up

test-integration: migrate-test
	COHIVELA_REQUIRE_DB=1 go test -race -count=1 $(DB_TEST_FLAGS) ./internal/... ./cmd/...

test-e2e: migrate-test
	COHIVELA_REQUIRE_DB=1 go test -race -count=1 $(DB_TEST_FLAGS) ./test/e2e/...

build:
	go build -o bin/cohivela ./cmd/cohivela

check: fmt-check vet test