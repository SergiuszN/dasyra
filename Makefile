.PHONY: build test lint run bench up down

build: ## Build the bot
	go build -o bin/dasyra ./cmd/dasyra

test: ## Unit tests with the race detector
	go test -race ./...

lint:
	gofmt -l . && go vet ./...

run: build ## Local run with long polling, env from .env, SearXNG and the browser from `make up`
	set -a; . ./.env; set +a; SEARXNG_URL=$${SEARXNG_URL:-http://localhost:8888} \
		BROWSER_URL=$${BROWSER_URL:-http://localhost:9222} BROWSER_PROXY=$${BROWSER_PROXY:-host.docker.internal:8081} \
		BROWSER_PROXY_LISTEN=$${BROWSER_PROXY_LISTEN:-127.0.0.1:8081} ./bin/dasyra poll

bench: build ## Prompt scenarios, env from .env when present; pass flags in BENCH_ARGS
	set -a; if [ -f .env ]; then . ./.env; fi; set +a; ./bin/dasyra bench $(BENCH_ARGS)

up: ## Local SearXNG on :8888 and the headless browser on :9222
	docker compose up -d

down:
	docker compose down --remove-orphans
