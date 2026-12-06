BINARY_NAME := 9router-go
export GOTOOLCHAIN ?= local
export GOEXPERIMENT ?= jsonv2
# Central version. Resolution order:
#   1. VERSION= passed in — the release workflow passes VERSION=$(git tag), so
#      a tagged build always wins.
#   2. version.json — written by the release job; the fallback for a local build
#      that has not exported a version.
#   3. git describe — developer checkouts with no version.json yet.
#
# The VERSION *file* is deliberately NOT read here. It sat at 1.8.17 for 13
# releases because the release job only commits version.json, so reading it
# first made every local `make build` report 1.8.17 while the deployed binary
# reported 1.8.30. version.json is now the file on disk that the pipeline
# actually maintains; bump-version.sh keeps it in step for manual releases.
VERSION ?= $(shell (cat version.json 2>/dev/null | grep -o '"latestVersion": *"[^"]*"' | cut -d'"' -f4) || git describe --tags --always 2>/dev/null || echo "1.0.0")
PORT ?= 20128
DATA_DIR ?= $(HOME)/.9router
RTK ?=
CAVEMAN ?=
PONYTAIL ?=
AUTO_UPDATE ?= false

# Local builds can keep the pair in adcode.build.env (gitignored) instead of the
# environment: it is read here so `make build|cross` bakes it automatically.
-include adcode.build.env

# ADCODE_GOOGLE_CLIENT_ID / ADCODE_GOOGLE_CLIENT_SECRET are optional build inputs:
# when set they are baked into the binary with -X, so a released build works on a
# host that cannot carry environment (a managed instance). Source stays clean —
# the pair cannot be committed to a public repository.
ADCODE_GOOGLE_LDFLAGS := $(if $(ADCODE_GOOGLE_CLIENT_ID),-X '9router/proxy/internal/providers.adCodeGoogleClientIDDefault=$(ADCODE_GOOGLE_CLIENT_ID)') $(if $(ADCODE_GOOGLE_CLIENT_SECRET),-X '9router/proxy/internal/providers.adCodeGoogleClientSecretDefault=$(ADCODE_GOOGLE_CLIENT_SECRET)')

LDFLAGS := -s -w -X '9router/proxy/internal/updater.CurrentVersion=$(VERSION)' $(ADCODE_GOOGLE_LDFLAGS)

.PHONY: build run dev version update test test-short vet bench bench-go cross mitm-enable mitm-disable mitm-status docker docker-build clean help

## build — compile binary with version embedding
build:
	go build -ldflags="$(LDFLAGS)" -o $(BINARY_NAME) ./cmd/9router-go/

## run — start proxy (PORT=20128)
run: build
	PORT=$(PORT) DATA_DIR=$(DATA_DIR) ./$(BINARY_NAME) $(if $(RTK),--rtk=$(RTK)) $(if $(CAVEMAN),--caveman=$(CAVEMAN)) $(if $(PONYTAIL),--ponytail=$(PONYTAIL)) --auto-update=$(AUTO_UPDATE)

## dev — start with go run (auto-rebuild)
dev:
	PORT=$(PORT) DATA_DIR=$(DATA_DIR) go run -ldflags="$(LDFLAGS)" ./cmd/9router-go/ $(if $(RTK),--rtk=$(RTK)) $(if $(CAVEMAN),--caveman=$(CAVEMAN)) $(if $(PONYTAIL),--ponytail=$(PONYTAIL)) --auto-update=$(AUTO_UPDATE)

## version — display binary version info
version: build
	./$(BINARY_NAME) version

## update — check and install binary self-update
update: build
	./$(BINARY_NAME) update

## test — run all unit tests
test:
	go test ./... -v

## test-short — run tests (quiet)
test-short:
	go test ./...

## vet — run go vet static analysis
vet:
	go vet ./...

## bench — run bash comparison benchmark
bench: build
	bash benchmark/run_comparison.sh

## bench-go — run native Go high-throughput benchmark
bench-go:
	go run ./benchmark/runner.go

## cross — cross-compile Linux/macOS/Windows release binaries
#
# cgo must be off here. With it on, the arm64 and darwin targets need a C cross
# toolchain the runner does not have, and the failure is opaque:
#   # runtime/cgo
#   gcc_arm64.S:52: error: unknown use of instruction mnemonic without a size suffix
# Every dependency is pure Go (modernc.org/sqlite), so a static build is correct.
cross: export CGO_ENABLED := 0
cross:
	GOOS=linux GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(BINARY_NAME)-linux-amd64 ./cmd/9router-go/
	GOOS=linux GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o $(BINARY_NAME)-linux-arm64 ./cmd/9router-go/
	GOOS=darwin GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(BINARY_NAME)-darwin-amd64 ./cmd/9router-go/
	GOOS=darwin GOARCH=arm64 go build -ldflags="$(LDFLAGS)" -o $(BINARY_NAME)-darwin-arm64 ./cmd/9router-go/
	GOOS=windows GOARCH=amd64 go build -ldflags="$(LDFLAGS)" -o $(BINARY_NAME)-windows-amd64.exe ./cmd/9router-go/
	@ls -lh $(BINARY_NAME)-*

## mitm-enable — start MITM proxy
mitm-enable: build
	./$(BINARY_NAME) mitm enable

## mitm-disable — stop MITM proxy
mitm-disable: build
	./$(BINARY_NAME) mitm disable

## mitm-status — check MITM proxy status
mitm-status: build
	./$(BINARY_NAME) mitm status

## docker — docker compose up
docker:
	docker compose up -d

## docker-build — build Docker image only
docker-build:
	docker build -t $(BINARY_NAME) .

## clean — remove build artifacts
clean:
	rm -f $(BINARY_NAME) $(BINARY_NAME)-*

## help — show targets
help:
	@echo "9router-go — Makefile targets:"
	@grep -E '^## ' Makefile | sed 's/## /  make /' | sed 's/ — /  /'
	@echo ""
	@echo "Options:"
	@echo "  make run PORT=3000 VERSION=1.1.0"
	@echo "  make run DATA_DIR=/path/to/data"
	@echo "  make run CAVEMAN=true PONYTAIL=true AUTO_UPDATE=true"
	@echo "  make run RTK=false"
