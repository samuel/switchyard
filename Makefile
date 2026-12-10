MODULE := samuelks.com/switchyard
GOIMPORTS := go tool goimports -local $(MODULE)
# Generated protobuf code is left as buf writes it; CI checks it matches.
GOFILES = $(shell find . -name '*.go' -not -name '*.pb.go' -not -path './.git/*')
BUF := go run github.com/bufbuild/buf/cmd/buf@v1.76.0

.PHONY: all build test lint fmt fix check generate proto-lint

all: fmt fix lint test build

build:
	go build -o bin/ ./cmd/...

test:
	go test -race ./...

lint:
	golangci-lint run ./...

fmt:
	$(GOIMPORTS) -w $(GOFILES)

fix:
	go fix ./...

# check reports formatting and fix issues without rewriting anything.
check:
	@out="$$($(GOIMPORTS) -l $(GOFILES))"; \
	if [ -n "$$out" ]; then echo "goimports needed:"; echo "$$out"; exit 1; fi
	go fix -diff ./...

# generate regenerates internal/rpc/pb from proto/.
generate:
	$(BUF) generate

proto-lint:
	$(BUF) lint
