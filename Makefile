.PHONY: build check test fmt

build:
	go build -trimpath -ldflags="-s -w" -o intern .

check:
	gofmt -l . | awk 'length > 0 { print; err = 1 } END { exit err }'
	go vet ./...
	go test -race ./...

test:
	go test ./...

fmt:
	gofmt -w .
