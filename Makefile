BINARY_UNI       := jerboa
BINARY_UNID      := jerboad
BUILD_DIR        := dist
VERSION          ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
LDFLAGS          := -ldflags="-s -w -X main.version=$(VERSION)"
BUILDFLAGS       := -trimpath $(LDFLAGS)

.PHONY: build build-cli build-daemon kernel test test-integration test-kernel lint tidy-check e2e smoke coverage clean

# build-cli and build-daemon are separate targets so `make -j2 build` compiles
# both binaries in parallel.
build: build-cli build-daemon

build-cli:
	go build $(BUILDFLAGS) -o $(BUILD_DIR)/$(BINARY_UNI)  ./cmd/jerboa

build-daemon:
	go build $(BUILDFLAGS) -o $(BUILD_DIR)/$(BINARY_UNID) ./cmd/jerboad

kernel:
	$(MAKE) -C kernel all

test:
	go test $(shell go list ./... | grep -v '/kernel/') -race -coverprofile=coverage.out -covermode=atomic

test-integration:
	scripts/run-kvm-tests.sh integration ./tests/integration -test.timeout 10m

test-kernel:
	$(MAKE) -C kernel/tools vdsogen
	python3 tests/guest/test_vdsogen.py $(if $(OUTDIR),$(OUTDIR),$(CURDIR)/kernel/output)/tools/bin/vdsogen
	python3 tests/host/pagecache_eligible/run.py
	sh tests/host/virtio_net_gso/run.sh
	sh tests/host/virtio_balloon_report/run.sh
	@command -v ent >/dev/null || { echo "Fourmilab ent is required (macOS: brew install ent)"; exit 1; }
	$(MAKE) -C kernel/test/unit test
	python3 scripts/test-kernel-host-network.py $(if $(OUTDIR),$(OUTDIR),$(CURDIR)/kernel/output)/test/unit/bin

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
	$(MAKE) -C kernel clean
