include config.mk

export CGO_ENABLED = 0

.PHONY: all build run test race interop fmt lint vuln clean install uninstall

all: build

build:
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(APP) ./cmd/$(APP)

run:
	$(GO) run ./cmd/$(APP) $(ARGS)

test:
	$(GO) test -v ./...

# The race detector needs CGO, and a C compiler.
race:
	CGO_ENABLED=1 $(GO) test -race -count=1 ./...

# Transfers in both directions against the reference Python client. See the README.
interop:
	WORMHOLE_PY="$(WORMHOLE_PY)" $(GO) test -tags interop -count=1 -v ./internal/interop

fmt:
	$(GO) fmt ./...

lint:
	$(GO) vet ./...
	$(GO) vet -tags interop ./internal/interop
	$(GO) tool staticcheck ./...

vuln:
	$(GO) tool govulncheck ./...

clean:
	rm -rf bin

# Not a build as well, which `sudo make install` would do as root.
install:
	install -Dm755 bin/$(APP) $(DESTDIR)$(PREFIX)/bin/$(APP)

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/$(APP)
