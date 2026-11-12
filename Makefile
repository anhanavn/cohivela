# Developer entry points. Run `make <target>` from the repository root.

# Load local settings from .env if it exists (it is gitignored).
-include .env
export COHIVELA_DATABASE_URL COHIVELA_TEST_DATABASE_URL

.PHONY: db-up db-down db-reset fmt fmt-check vet test test-db build check

db-up:
	docker compose up -d --wait

db-down:
	docker compose down

# Destroys all local database data, then starts fresh (init scripts run again).
db-reset:
	docker compose down -v
	docker compose up -d --wait

fmt:
	gofmt -w .

fmt-check:
	@test -z "$$(gofmt -l .)" || (echo "Run 'make fmt'. Unformatted files:"; gofmt -l .; exit 1)

vet:
	go vet ./...

# Unit tests only: the test database URL is cleared so database tests skip and
# `make check` does not depend on a running database. `make test-db` runs them.
test:
	COHIVELA_TEST_DATABASE_URL= go test ./...

# Database tests must run, never silently skip. -race guards pgxpool's background goroutines.
test-db:
	COHIVELA_REQUIRE_DB=1 go test -race -count=1 ./...

build:
	go build -o bin/cohivela ./cmd/cohivela

check: fmt-check vet test