VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)

.PHONY: build mac linux test run clean

build:            ## build for this machine
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/gethost ./cmd/gethost

mac:              ## build for Apple silicon (Mac mini M4 / M4 Pro)
	CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o bin/gethost-darwin-arm64 ./cmd/gethost

linux:            ## build Linux binaries for remote servers / containers
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "$(LDFLAGS)" -o bin/gethost-linux-amd64 ./cmd/gethost
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -ldflags "$(LDFLAGS)" -o bin/gethost-linux-arm64 ./cmd/gethost

test:
	go vet ./...
	go test ./...

run: build
	./bin/gethost -data ./.dev-data

clean:
	rm -rf bin .dev-data
