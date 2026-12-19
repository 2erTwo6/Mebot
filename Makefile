CARGO ?= cargo
VERSION ?= 0.1.0
BIN := bin/mebot

.PHONY: all build test fmt fmt-check clippy run clean

all: fmt-check clippy test build

build:
	MEBOT_VERSION=$(VERSION) $(CARGO) build --release
	@mkdir -p bin
	cp target/release/mebot $(BIN)

test:
	$(CARGO) test

fmt:
	$(CARGO) fmt --all

fmt-check:
	$(CARGO) fmt --all -- --check

clippy:
	$(CARGO) clippy --all-targets

run: build
	./$(BIN) -config mebot.yaml

clean:
	$(CARGO) clean
	rm -rf bin
