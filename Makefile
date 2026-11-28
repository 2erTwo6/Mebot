GO ?= $(shell command -v go 2>/dev/null || echo $(CURDIR)/.toolchain/go/bin/go)
BIN := bin/mebot
VERSION ?= 0.1.0

.PHONY: all build test vet fmt run clean race

all: fmt vet test build

build:
	@mkdir -p bin
	$(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o $(BIN) ./cmd/mebot

test:
	$(GO) test ./...

race:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

run: build
	./$(BIN) -config mebot.yaml

clean:
	rm -rf bin
