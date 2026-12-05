include config.mk

.PHONY: all build run build-all release-binaries test fmt fmt-check lint ci install uninstall clean

SRC = $(shell find cmd internal -type f 2>/dev/null) go.mod go.sum config.mk

all: build

build: bin/$(APP)

# Real file target so `sudo make install` and PKGBUILD package() copy without rebuilding.
bin/$(APP): $(SRC)
	@mkdir -p bin
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o $@ ./cmd/$(APP)

run:
	$(GO) run ./cmd/$(APP)

build-all:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o bin/$(APP)-linux-amd64 ./cmd/$(APP)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o bin/$(APP)-linux-arm64 ./cmd/$(APP)

release-binaries:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/$(APP)-linux-amd64 ./cmd/$(APP)
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/$(APP)-linux-arm64 ./cmd/$(APP)
	(cd dist && sha256sum $(APP)-linux-amd64 $(APP)-linux-arm64 > SHA256SUMS)

test:
	$(GO) test -race -count=1 ./...

fmt:
	$(GO) fmt ./...

fmt-check:
	@unformatted=$$(gofmt -l .); if [ -n "$$unformatted" ]; then echo "Unformatted Go files:"; echo "$$unformatted"; exit 1; fi

lint:
	$(GO) vet ./...
	$(GO) tool staticcheck ./...

ci: fmt-check lint test build

install: bin/$(APP)
	install -Dm755 bin/$(APP) $(DESTDIR)$(PREFIX)/bin/$(APP)

uninstall:
	rm -f $(DESTDIR)$(PREFIX)/bin/$(APP)

clean:
	rm -rf bin dist
