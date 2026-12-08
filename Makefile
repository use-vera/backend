# Local settings; CI and deploys set their own.
-include .env
export

MIGRATIONS := db/migrations

.PHONY: up down keys migrate migrate-down migrate-status sqlc run worker test test-integration check

up: ## Start local Postgres and Redis
	docker compose up -d --wait

down: ## Stop them (data is kept)
	docker compose down

keys: ## Print a fresh set of secrets for one environment
	go run ./cmd/keygen

migrate: ## Apply database migrations (Vera's, then the job queue's)
	go run ./cmd/migrate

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

test: ## Unit tests
	go test -race ./...

test-integration: ## Tests that need the local Postgres (make up && make migrate first)
	go test -race -tags=integration ./...

check: ## What CI runs
	test -z "$$(gofmt -l .)"
	go vet ./...
	go test -race ./...
