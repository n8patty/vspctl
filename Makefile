BINARY  := vspctl
VERSION := 1.0.0
COMMIT  := $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/n8patty/vspctl/internal/cli.Version=$(VERSION) -X github.com/n8patty/vspctl/internal/cli.Commit=$(COMMIT)

.PHONY: build test race vet bench clean install

build:
	go build -trimpath -ldflags "$(LDFLAGS)" -o $(BINARY) ./cmd/vspctl

test:
	go test -v ./...

race:
	go test -race ./...

vet:
	go vet ./...

bench:
	go test -bench=. -benchmem ./...

install: build
	install -m 0755 $(BINARY) /usr/local/bin/$(BINARY)

clean:
	rm -f $(BINARY)
