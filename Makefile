.PHONY: all build test lint clean

BINARY_NAME=bin/wormhole

all: build test

build:
	@mkdir -p bin
	CGO_ENABLED=0 go build -v -o $(BINARY_NAME) ./cmd/wormhole

test:
	go test -v ./...

lint:
	go vet ./...

clean:
	rm -rf bin
