GO ?= go
NPM ?= npm
VERSION ?= dev
BIN_DIR ?= bin

.PHONY: build web test vet race linux-amd64 linux-arm64 cross clean

web:
	cd web && $(NPM) ci && $(NPM) run typecheck && $(NPM) run build

build: web
	CGO_ENABLED=0 $(GO) build -tags webui -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN_DIR)/workbuddy ./cmd/gateway

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

race:
	$(GO) test -race ./...

linux-amd64: web
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build -tags webui -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN_DIR)/workbuddy-linux-amd64 ./cmd/gateway

linux-arm64: web
	mkdir -p $(BIN_DIR)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -tags webui -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BIN_DIR)/workbuddy-linux-arm64 ./cmd/gateway

cross: linux-amd64 linux-arm64

clean:
	rm -rf $(BIN_DIR) web/dist
