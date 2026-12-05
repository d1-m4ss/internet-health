.PHONY: sync-web test build
sync-web:
	cp ../src/index.html internal/web/index.html
test: sync-web
	go vet ./... && go test ./...
build: sync-web
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/internet-health ./cmd/internet-health
