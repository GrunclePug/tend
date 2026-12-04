include config.mk

.PHONY: all build build-all release-binaries install test lint fmt clean

all: build

build:
	CGO_ENABLED=0 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o bin/tend ./cmd/tend

build-all:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o bin/tend-linux-amd64 ./cmd/tend
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o bin/tend-linux-arm64 ./cmd/tend

release-binaries:
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/tend-linux-amd64 ./cmd/tend
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build $(GOFLAGS) -ldflags "$(LDFLAGS)" -o dist/tend-linux-arm64 ./cmd/tend
	(cd dist && sha256sum tend-linux-amd64 tend-linux-arm64 > SHA256SUMS)

install: build
	install -Dm755 bin/tend $(DESTDIR)$(PREFIX)/bin/tend

test:
	$(GO) test -race -count=1 ./...

lint:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

clean:
	rm -rf bin dist
