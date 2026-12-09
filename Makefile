MODULE := samuelks.com/switchyard
GOIMPORTS := go tool goimports -local $(MODULE)
GOFILES = $(shell find . -name '*.go' -not -path './.git/*')

.PHONY: all build test lint fmt fix check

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
