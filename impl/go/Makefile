# Static linux/amd64 build. Pure Go (no cgo), so it cross-compiles from anywhere.
BINARY  := bin/ciabot
DIST    := dist
ASSET   := ciabot-linux-amd64
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build dist updater test vet fmt clean

build:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o $(BINARY) ./cmd/ciabot

# Release assets: the binary under its release name plus a sha256sum-format checksum.
dist: build
	mkdir -p $(DIST)
	cp $(BINARY) $(DIST)/$(ASSET)
	cd $(DIST) && sha256sum $(ASSET) > $(ASSET).sha256

# The host-side updater for signed pull deploys (deploy/PULL-DEPLOY.md). Not part of the release:
# the maintainer builds and installs it once.
updater:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/ciabot-updater ./cmd/ciabot-updater

test:
	go test ./...

vet:
	go vet ./...

fmt:
	gofmt -l -w .

clean:
	rm -rf bin $(DIST)
