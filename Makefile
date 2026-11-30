.DEFAULT_GOAL := help
BINARY := bin/meliora-inbox
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.Version=$(VERSION)

.PHONY: help
help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-12s\033[0m %s\n", $$1, $$2}'

.PHONY: run
run: ## Run with the memory backend and a development secret
	INBOX_BACKEND=memory INBOX_SHARED_SECRET=dev-secret-change-me \
		go run -ldflags "$(LDFLAGS)" .

.PHONY: serve
serve: ## Run with .env loaded (Upstash)
	@test -f .env || { echo "copy .env.example to .env first"; exit 1; }
	set -a; . ./.env; set +a; go run -ldflags "$(LDFLAGS)" .

.PHONY: build
build: ## Build the binary into bin/
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) .

.PHONY: test
test: ## Run the test suite
	go test ./...

.PHONY: test-race
test-race: ## Run the test suite with the race detector
	go test -race ./...

.PHONY: vet
vet: ## Run go vet
	go vet ./...

.PHONY: fmt
fmt: ## Format the tree
	gofmt -w .

.PHONY: check
check: fmt vet test ## Format, vet and test

.PHONY: docker
docker: ## Build the container image
	docker build --build-arg VERSION=$(VERSION) -t meliora-inbox:$(VERSION) .

.PHONY: smoke
smoke: ## Start the service and check both health endpoints
	@INBOX_BACKEND=memory PORT=8099 go run . & pid=$$!; \
	sleep 2; \
	curl -fsS localhost:8099/healthz >/dev/null && echo "healthz ok"; \
	curl -fsS localhost:8099/readyz >/dev/null && echo "readyz ok"; \
	kill $$pid

.PHONY: clean
clean: ## Remove build output
	rm -rf bin
