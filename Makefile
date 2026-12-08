.PHONY: build run check test fmt

build:
	go build -trimpath -ldflags="-s -w" -o intern .

run: build
	@set -eu; \
	./intern daemon & \
	pid=$$!; \
	trap 'kill $$pid 2>/dev/null || true; wait $$pid 2>/dev/null || true' EXIT INT TERM; \
	i=0; \
	while ! ./intern status >/dev/null 2>&1; do \
		kill -0 $$pid 2>/dev/null || wait $$pid; \
		i=$$((i + 1)); \
		if [ $$i -ge 50 ]; then echo "intern daemon did not become ready" >&2; exit 1; fi; \
		sleep 0.1; \
	done; \
	env -u INTERN_IRVC_TOKEN ./intern acp $(ACP_ARGS)

check:
	gofmt -l . | awk 'length > 0 { print; err = 1 } END { exit err }'
	go vet ./...
	go test -race ./...

test:
	go test ./...

fmt:
	gofmt -w .
