BINARY := comic-opds
VERSION := 0.1.0
LDFLAGS := -s -w -X main.version=$(VERSION)
GO := $(shell command -v go 2>/dev/null || ([ -x /usr/local/go/bin/go ] && echo /usr/local/go/bin/go) || echo $(HOME)/.local/go/bin/go)

.PHONY: build build-rpi4 build-rpi4-arm32 test clean

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(BINARY) ./cmd/comic-opds

# Raspberry Pi 4 running 64-bit OS (aarch64)
build-rpi4:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(BINARY)-linux-arm64 ./cmd/comic-opds

# Raspberry Pi 4 running 32-bit OS (armv7l)
build-rpi4-arm32:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 $(GO) build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(BINARY)-linux-armv7 ./cmd/comic-opds

test:
	$(GO) test -v ./...

clean:
	rm -rf dist
