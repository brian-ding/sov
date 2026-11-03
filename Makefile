VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: build test run fmt vet docker clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/sov ./cmd/sov

test:
	go test ./...

run:
	go run ./cmd/sov -config config.yaml

fmt:
	gofmt -w .

vet:
	go vet ./...

docker:
	docker compose build

clean:
	rm -rf bin
