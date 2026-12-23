#!/bin/sh
set -e

mode="${1:-fast}"
if [ $# -gt 0 ]; then
	shift
fi
if [ $# -eq 0 ]; then
	set -- ./...
fi

check_gofmt() {
	unfmt=$(git ls-files '*.go' | grep -v '^bdkwallet/bdkgo/' | xargs gofmt -l)
	if [ -n "$unfmt" ]; then
		echo "Unformatted Go files:"
		echo "$unfmt"
		exit 1
	fi
}

run_pr_inner() {
	GOFLAGS=-buildvcs=false go test -short -race -count=1 "$@"
	golangci-lint run
	check_gofmt
}

case "$mode" in
fast)
	CGO_ENABLED=0 GOFLAGS=-buildvcs=false go test -count=1 -run TestArchBoundary .
	CGO_ENABLED=0 GOFLAGS=-buildvcs=false go vet "$@"
	CGO_ENABLED=0 GOFLAGS=-buildvcs=false go test -short -count=1 "$@"
	;;
pr)
	if command -v gcc >/dev/null 2>&1 && command -v golangci-lint >/dev/null 2>&1; then
		run_pr_inner "$@"
	else
		GOMODCACHE="$(go env GOMODCACHE)" nix develop --command sh "$0" _pr-inner "$@"
	fi
	;;
_pr-inner)
	run_pr_inner "$@"
	;;
*)
	echo "Usage: $0 {fast|pr} [packages...]" >&2
	exit 2
	;;
esac
