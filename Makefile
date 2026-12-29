GO ?= go
BINARY := bin/azure-elastic-scheduler
TARGET_OS ?= $(shell $(GO) env GOOS)
TARGET_ARCH ?= $(shell $(GO) env GOARCH)
VERSION ?= dev

.PHONY: build package package-template test vet fmt fmt-check check clean

build:
	mkdir -p bin
	$(GO) build -trimpath -o $(BINARY) ./cmd/azure-elastic-scheduler

package:
	GO="$(GO)" bash scripts/package.sh "$(TARGET_OS)" "$(TARGET_ARCH)" "$(VERSION)" deployment

package-template:
	GO="$(GO)" bash scripts/package.sh "$(TARGET_OS)" "$(TARGET_ARCH)" "$(VERSION)" template

test:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

fmt-check:
	@test -z "$$(gofmt -l $$(find cmd internal pkg -name '*.go' -type f))" || (echo 'Run make fmt'; exit 1)

check: fmt-check vet test build

clean:
	rm -rf bin dist
