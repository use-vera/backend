# Local settings; CI and deploys set their own.
-include .env
export

MIGRATIONS := db/migrations

# The integration tests' own database, so test runs never leave data in the
# one the app uses.
TEST_DATABASE_URL ?= postgres://vera:vera@localhost:5544/vera_test?sslmode=disable

.PHONY: up down keys migrate migrate-test migrate-down migrate-status sqlc run worker admin test test-integration check

up: ## Start local Postgres and Redis
	docker compose up -d --wait

down: ## Stop them (data is kept)
	docker compose down

keys: ## Print a fresh set of secrets for one environment
	go run ./cmd/keygen

migrate: ## Apply database migrations (Vera's, then the job queue's)
	go run ./cmd/migrate

migrate-test: ## Apply migrations to the integration tests' own database (vera_test)
	docker compose exec -T postgres psql -U vera -d vera -tc "SELECT 1 FROM pg_database WHERE datname = 'vera_test'" | grep -q 1 \
		|| docker compose exec -T postgres psql -U vera -d vera -c "CREATE DATABASE vera_test OWNER vera"
	DATABASE_URL="$(TEST_DATABASE_URL)" go run ./cmd/migrate

migrate-down: ## Roll back the last migration
	go tool goose -dir $(MIGRATIONS) postgres "$(DATABASE_URL)" down

migrate-status:
	go tool goose -dir $(MIGRATIONS) postgres "$(DATABASE_URL)" status

sqlc: ## Regenerate typed query code after changing db/queries or db/migrations
	go tool sqlc generate

run: ## Run the API
	go run ./cmd/api

worker: ## Run the background worker
	go run ./cmd/worker

admin: ## Who may use the admin: make admin DO="grant ada@example.com" (or revoke, unlimited, limited, or list)
	go run ./cmd/admin $(or $(DO),list)

test: ## Unit tests
	go test -race ./...

test-integration: ## Tests that need the local Postgres, in vera_test (make up && make migrate-test first)
	go test -race -tags=integration ./...

check: ## What CI runs
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test -race ./...
