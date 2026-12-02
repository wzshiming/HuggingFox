GO ?= go
PNPM ?= pnpm

.PHONY: build build-darwin run test

build:
	$(PNPM) build
	$(GO) build -o bin/huggingfox ./cmd/huggingfox

# Native macOS binaries, with the web UI embedded; run Spaces on the Mac with -spaces-runner host.
build-darwin:
	$(PNPM) build
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 $(GO) build -o bin/huggingfox-darwin-arm64 ./cmd/huggingfox
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 $(GO) build -o bin/huggingfox-darwin-amd64 ./cmd/huggingfox

run: build
	./bin/huggingfox

test:
	$(GO) test ./...
	$(PNPM) test
