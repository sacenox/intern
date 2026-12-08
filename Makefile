.PHONY: build run check test fmt

build:
	go build -trimpath -ldflags="-s -w" -o intern .

run: build
	./intern acp $(ACP_ARGS)

check:
	gofmt -l . | awk 'length > 0 { print; err = 1 } END { exit err }'
	go vet ./...
	go test -race ./...

test:
	go test ./...

fmt:
	gofmt -w .
