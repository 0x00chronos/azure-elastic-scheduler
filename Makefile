GO ?= go
BINARY := bin/azure-elastic-scheduler

.PHONY: build test vet fmt fmt-check check clean

build:
	mkdir -p bin
	$(GO) build -trimpath -o $(BINARY) ./cmd/azure-elastic-scheduler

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
	rm -rf bin
