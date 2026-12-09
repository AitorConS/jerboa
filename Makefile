BINARY_UNI       := jerboa
BINARY_UNID      := jerboad
BUILD_DIR        := dist
VERSION          ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
LDFLAGS          := -ldflags="-s -w -X main.version=$(VERSION)"
BUILDFLAGS       := -trimpath $(LDFLAGS)

.PHONY: build build-cli build-daemon test lint tidy-check e2e smoke coverage clean

# build-cli and build-daemon are separate targets so `make -j2 build` compiles
# both binaries in parallel.
build: build-cli build-daemon

build-cli:
	go build $(BUILDFLAGS) -o $(BUILD_DIR)/$(BINARY_UNI)  ./cmd/jerboa

build-daemon:
	go build $(BUILDFLAGS) -o $(BUILD_DIR)/$(BINARY_UNID) ./cmd/jerboad

test:
	go test ./... -race -coverprofile=coverage.out -covermode=atomic

lint:
	golangci-lint run ./...

tidy-check:
	go mod tidy
	git diff --exit-code go.mod go.sum || (echo "go.mod/go.sum out of sync — commit the result of 'go mod tidy'" && exit 1)

e2e:
	scripts/run-e2e.sh -test.timeout 30m

smoke:
	go build $(LDFLAGS) -o $(BUILD_DIR)/$(BINARY_UNI) ./cmd/jerboa
	go build $(LDFLAGS) -o $(BUILD_DIR)/jerboa-smoke ./cmd/jerboa-smoke
	./$(BUILD_DIR)/jerboa-smoke --jerboa ./$(BUILD_DIR)/$(BINARY_UNI)

coverage: test
	go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report: coverage.html"

clean:
	rm -rf $(BUILD_DIR) coverage.out coverage.html
