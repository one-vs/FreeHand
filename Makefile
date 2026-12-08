.PHONY: check build ci vet lint test release

# The steps CI runs on every system (.github/workflows/ci.yml); `make ci` runs
# the same ones here. The race detector runs on Linux.
ifeq ($(OS),Windows_NT)
HOSTOS := Windows
else
HOSTOS := $(shell uname -s)
endif
RACE ?= $(if $(filter Linux,$(HOSTOS)),-race,)
STATICCHECK ?= staticcheck

ci: vet lint test

vet:
	go vet ./...

lint:
	$(STATICCHECK) ./...

test:
	go test $(RACE) ./...

# Binaries for every released system and their SHA256SUMS in dist/release.
release:
	go run ./scripts/release -o dist/release

check:
	go vet ./...
	staticcheck ./...
	go test -race ./...
build:
	go build -trimpath -ldflags="-s -w" -o dist/ ./cmd/...
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/freehand-linux ./cmd/freehand
