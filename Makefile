.PHONY: build build-server build-frontend deploy-build deploy run test test-integration vet lint check hooks swagger

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
SERVER_OUT ?= hephaestus

build:
	go build ./...

build-server:
	go build -ldflags "-X main.version=$(VERSION)" -o $(SERVER_OUT) ./cmd/hephaestus

build-frontend:
	npm --prefix frontend ci
	npm --prefix frontend run build

# deploy-build builds outside the blue/green flow; scripts/deploy.sh builds
# the server into the target slot itself.
deploy-build: build-server build-frontend

deploy:
	./scripts/deploy.sh

run:
	go run ./cmd/hephaestus

vet:
	go vet ./...

# Requires golangci-lint v1.64 or newer
# (go install github.com/golangci/golangci-lint/cmd/golangci-lint@v1.64.8).
lint:
	golangci-lint run ./...

# The full pre-commit gate.
check: vet lint
	go test -race ./...

# Installs the versioned hooks in .githooks/ by pointing git at them.
# Run once per clone.
hooks:
	git config core.hooksPath .githooks
	@echo "Git hooks installed (core.hooksPath=.githooks)."

test:
	go test ./...

# Requires HEPHAESTUS_TEST_POSTGRES_DSN to point at a real Postgres
# instance; Postgres-gated tests are skipped otherwise. This runs the whole
# suite so every gated test, not only TestIntegration*, sees the database.
# -p 1 is required: every package shares the one database, so migrating it
# concurrently from several test binaries makes them fail against each other.
test-integration:
	go test -p 1 ./...

# Regenerates docs/swagger from the @-annotations in internal/server and
# cmd/hephaestus/main.go. Requires the swag CLI (go install
# github.com/swaggo/swag/cmd/swag@v1.16.6, the version CI uses).
swagger:
	swag init -g cmd/hephaestus/main.go -o docs/swagger --parseDependency --parseInternal
