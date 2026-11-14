.PHONY: help env build run test lint fmt tidy up down logs health

help: ## List targets
	@grep -E '^[a-z]+:.*##' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-8s %s\n", $$1, $$2}'

env: ## Create .env from .env.example (won't overwrite)
	@test -f .env || cp .env.example .env

build: ## Build the gateway binary into bin/
	go build -o bin/gateway ./cmd/gateway

run: env ## Run the gateway on your Mac (start deps with `make up` first)
	set -a && . ./.env && set +a && go run ./cmd/gateway

test: ## Run unit tests with the race detector
	go test -race ./...

lint: ## Check formatting and run go vet
	@test -z "$$(gofmt -l .)" || (echo "These files need gofmt:"; gofmt -l .; exit 1)
	go vet ./...

fmt: ## Format all Go files
	gofmt -w .

tidy: ## Sync go.mod/go.sum with imports
	go mod tidy

up: env ## Build and start the full stack in Docker
	docker compose up -d --build

down: ## Stop the stack (data volumes are kept)
	docker compose down

logs: ## Follow gateway logs
	docker compose logs -f gateway

health: ## Call the gateway health endpoint
	@curl -s localhost:8080/health; echo
