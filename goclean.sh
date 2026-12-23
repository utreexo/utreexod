#!/bin/bash
# Run automatic checks across the Go module:
# 1. gofmt
# 2. go test -short -race (with rpctest and bdkwallet tags)
# 3. golangci-lint

set -ex

unformatted=$(git ls-files '*.go' | grep -v '^bdkwallet/bdkgo/' | xargs gofmt -l)
if [ -n "$unformatted" ]; then
	echo "Unformatted Go files:"
	echo "$unformatted"
	exit 1
fi

go test -short -race -timeout=20m -tags="rpctest bdkwallet" ./...

# Automatic checks
golangci-lint run
